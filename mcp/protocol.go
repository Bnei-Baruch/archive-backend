// Package mcp serves archive tools to external AI agents over the Model Context Protocol (MCP).
//
// It is a minimal, stateless implementation of the protocol: JSON-RPC 2.0 messages with the lifecycle
// (initialize, ping) and tools (tools/list, tools/call) methods, served over Streamable HTTP with plain JSON
// responses. The protocol layer (Server) does not depend on the transport, so stdio or the official SDK can
// replace the transport later. See docs/mcp-server.md.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	log "github.com/Sirupsen/logrus"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// Protocol versions this server speaks, newest first.
var SupportedProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// LatestProtocolVersion is offered to clients asking for an unsupported version.
var LatestProtocolVersion = SupportedProtocolVersions[0]

// JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

const (
	defaultMaxResultBytes = 40000
	defaultCallTimeout    = 60 * time.Second
)

// Request is a JSON-RPC request or, without an id, a notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is a JSON-RPC response: exactly one of Result and Error is set.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC error object.
type Error struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

// ServerInfo identifies the server to clients.
type ServerInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// Options configure a Server.
type Options struct {
	Info ServerInfo
	// Instructions tell the model what the server is and how to use its tools; sent on initialize.
	Instructions string
	Tools        []llm.ReasoningTool
	// MaxResultBytes caps one tool output (default 40,000); larger outputs are shortened like reasoning tool outputs.
	MaxResultBytes int
	// CallTimeout bounds one tool call (default 60s).
	CallTimeout time.Duration
	// LogArguments logs tool call arguments (search queries). Off by default.
	LogArguments bool
	// ToolLimits are extra limits of expensive tools, by tool name (the per-request IP limit of the transport
	// applies to every call anyway).
	ToolLimits map[string]ToolLimit
	// Prompts are templates a user picks in the client (a menu or a slash command); the client's model runs them.
	Prompts []Prompt
}

// Prompt is an MCP prompt: Render builds the user message from the arguments, the required ones present.
type Prompt struct {
	Name        string
	Title       string
	Description string
	Arguments   []PromptArgument
	Render      func(arguments map[string]string) string
}

type PromptArgument struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// maxPromptArgumentRunes caps one prompt argument.
const maxPromptArgumentRunes = 2000

// ToolLimit limits one tool: calls per client IP per minute (the IP comes from WithClientIP; calls without one share
// a single key) and calls running at once in this process. Zero disables a part. A call over a limit gets a
// rate_limited tool error, so the model can wait or use another tool.
type ToolLimit struct {
	CallsPerMinute int
	Concurrent     int
}

type clientIPKey struct{}

// WithClientIP stores the caller's IP for per-tool limits.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip)
}

func clientIPFrom(ctx context.Context) string {
	if ip, ok := ctx.Value(clientIPKey{}).(string); ok && ip != "" {
		return ip
	}
	return "unknown"
}

// toolSlotWait is how long a call waits for a free slot of a tool with a concurrency limit.
var toolSlotWait = 5 * time.Second

// Server dispatches MCP messages to tools. It keeps no per-client state.
type Server struct {
	opts     Options
	prompts  map[string]Prompt
	tools    map[string]llm.ReasoningTool
	order    []string
	limiters map[string]*ipRateLimiter
	slots    map[string]chan struct{}
}

func NewServer(opts Options) (*Server, error) {
	if opts.Info.Name == "" || opts.Info.Version == "" {
		return nil, fmt.Errorf("mcp: server name and version are required")
	}
	if opts.MaxResultBytes <= 0 {
		opts.MaxResultBytes = defaultMaxResultBytes
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = defaultCallTimeout
	}
	s := &Server{opts: opts, tools: map[string]llm.ReasoningTool{}, limiters: map[string]*ipRateLimiter{}, slots: map[string]chan struct{}{},
		prompts: map[string]Prompt{}}
	for _, prompt := range opts.Prompts {
		if prompt.Name == "" || prompt.Render == nil {
			return nil, fmt.Errorf("mcp: prompt %q without a name or a renderer", prompt.Name)
		}
		if _, exists := s.prompts[prompt.Name]; exists {
			return nil, fmt.Errorf("mcp: duplicate prompt %q", prompt.Name)
		}
		s.prompts[prompt.Name] = prompt
	}
	for name, limit := range opts.ToolLimits {
		if limit.CallsPerMinute > 0 {
			s.limiters[name] = newIPRateLimiter(limit.CallsPerMinute, time.Minute)
		}
		if limit.Concurrent > 0 {
			s.slots[name] = make(chan struct{}, limit.Concurrent)
		}
	}
	for _, tool := range opts.Tools {
		if tool == nil {
			return nil, fmt.Errorf("mcp: nil tool")
		}
		definition := tool.Definition()
		name := definition.Name
		if name == "" {
			return nil, fmt.Errorf("mcp: tool without a name")
		}
		// Connector directories require a title on every tool.
		if strings.TrimSpace(definition.Title) == "" {
			return nil, fmt.Errorf("mcp: tool %q without a title", name)
		}
		if _, exists := s.tools[name]; exists {
			return nil, fmt.Errorf("mcp: duplicate tool %q", name)
		}
		s.tools[name] = tool
		s.order = append(s.order, name)
	}
	return s, nil
}

// Handle processes one message body: a single JSON-RPC message or a batch (an array, accepted from clients of
// protocol versions that still allow batches). It returns the response body, or nil when nothing is to be sent
// back (only notifications).
func (s *Server) Handle(ctx context.Context, body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return marshalResponse(errorResponse(nil, CodeParseError, "Parse error"))
		}
		if len(batch) == 0 {
			return marshalResponse(errorResponse(nil, CodeInvalidRequest, "Invalid Request: empty batch"))
		}
		responses := []*Response{}
		for _, message := range batch {
			if response := s.handleMessage(ctx, message); response != nil {
				responses = append(responses, response)
			}
		}
		if len(responses) == 0 {
			return nil
		}
		encoded, err := json.Marshal(responses)
		if err != nil {
			return marshalResponse(errorResponse(nil, CodeInternalError, "Internal error"))
		}
		return encoded
	}
	response := s.handleMessage(ctx, trimmed)
	if response == nil {
		return nil
	}
	return marshalResponse(response)
}

func (s *Server) handleMessage(ctx context.Context, raw json.RawMessage) *Response {
	var request Request
	if err := json.Unmarshal(raw, &request); err != nil {
		var probe interface{}
		if json.Unmarshal(raw, &probe) != nil {
			return errorResponse(nil, CodeParseError, "Parse error")
		}
		return errorResponse(nil, CodeInvalidRequest, "Invalid Request")
	}
	isNotification := len(request.ID) == 0
	if request.JSONRPC != "2.0" || request.Method == "" || (!isNotification && !validID(request.ID)) {
		if isNotification {
			return errorResponse(nil, CodeInvalidRequest, "Invalid Request")
		}
		return errorResponse(request.ID, CodeInvalidRequest, "Invalid Request")
	}
	if isNotification {
		// notifications/initialized, notifications/cancelled, ...: nothing to answer, nothing to track.
		return nil
	}

	var (
		result interface{}
		rpcErr *Error
	)
	switch request.Method {
	case "initialize":
		result, rpcErr = s.initialize(request.Params)
	case "ping":
		result = struct{}{}
	case "tools/list":
		result = s.listTools()
	case "tools/call":
		result, rpcErr = s.callTool(ctx, request.Params)
	case "prompts/list":
		result = s.listPrompts()
	case "prompts/get":
		result, rpcErr = s.getPrompt(request.Params)
	default:
		rpcErr = &Error{Code: CodeMethodNotFound, Message: "Method not found: " + request.Method}
	}
	if rpcErr != nil {
		return &Response{JSONRPC: "2.0", ID: request.ID, Error: rpcErr}
	}
	return &Response{JSONRPC: "2.0", ID: request.ID, Result: result}
}

// validID accepts the ids MCP allows: a string or a number (not null).
func validID(id json.RawMessage) bool {
	var value interface{}
	if err := json.Unmarshal(id, &value); err != nil {
		return false
	}
	switch value.(type) {
	case string, float64:
		return true
	}
	return false
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
	ClientInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

type initializeResult struct {
	ProtocolVersion string                 `json:"protocolVersion"`
	Capabilities    map[string]interface{} `json:"capabilities"`
	ServerInfo      ServerInfo             `json:"serverInfo"`
	Instructions    string                 `json:"instructions,omitempty"`
}

func (s *Server) initialize(params json.RawMessage) (interface{}, *Error) {
	var p initializeParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &Error{Code: CodeInvalidParams, Message: "Invalid params"}
		}
	}
	version := LatestProtocolVersion
	if IsSupportedProtocolVersion(p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	log.Infof("mcp: initialize client=%q client_version=%q protocol=%q", p.ClientInfo.Name, p.ClientInfo.Version, version)
	return initializeResult{
		ProtocolVersion: version,
		Capabilities:    s.capabilities(),
		ServerInfo:      s.opts.Info,
		Instructions:    s.opts.Instructions,
	}, nil
}

func (s *Server) capabilities() map[string]interface{} {
	capabilities := map[string]interface{}{"tools": map[string]interface{}{"listChanged": false}}
	if len(s.opts.Prompts) > 0 {
		capabilities["prompts"] = map[string]interface{}{"listChanged": false}
	}
	return capabilities
}

type promptDescription struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

func (s *Server) listPrompts() interface{} {
	prompts := make([]promptDescription, 0, len(s.opts.Prompts))
	for _, p := range s.opts.Prompts {
		prompts = append(prompts, promptDescription{Name: p.Name, Title: p.Title, Description: p.Description, Arguments: p.Arguments})
	}
	return map[string]interface{}{"prompts": prompts}
}

type getPromptParams struct {
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments"`
}

type promptMessage struct {
	Role    string      `json:"role"`
	Content textContent `json:"content"`
}

func (s *Server) getPrompt(params json.RawMessage) (interface{}, *Error) {
	var p getPromptParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &Error{Code: CodeInvalidParams, Message: "Invalid params"}
	}
	prompt, ok := s.prompts[p.Name]
	if !ok {
		return nil, &Error{Code: CodeInvalidParams, Message: "Unknown prompt: " + p.Name}
	}
	arguments := map[string]string{}
	for _, argument := range prompt.Arguments {
		value := strings.TrimSpace(p.Arguments[argument.Name])
		if value == "" && argument.Required {
			return nil, &Error{Code: CodeInvalidParams, Message: "Missing required argument: " + argument.Name}
		}
		if utf8.RuneCountInString(value) > maxPromptArgumentRunes {
			return nil, &Error{Code: CodeInvalidParams, Message: fmt.Sprintf("Argument %s is longer than %d characters", argument.Name, maxPromptArgumentRunes)}
		}
		arguments[argument.Name] = value
	}
	return map[string]interface{}{
		"description": prompt.Description,
		"messages":    []promptMessage{{Role: "user", Content: textContent{Type: "text", Text: prompt.Render(arguments)}}},
	}, nil
}

// IsSupportedProtocolVersion reports whether the server speaks the given protocol version.
func IsSupportedProtocolVersion(version string) bool {
	for _, supported := range SupportedProtocolVersions {
		if version == supported {
			return true
		}
	}
	return false
}

type toolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

type toolDescription struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema interface{}     `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

func (s *Server) listTools() interface{} {
	tools := make([]toolDescription, 0, len(s.order))
	for _, name := range s.order {
		definition := s.tools[name].Definition()
		schema := definition.Parameters
		if schema == nil {
			schema = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
		}
		tools = append(tools, toolDescription{
			Name:        definition.Name,
			Title:       definition.Title,
			Description: definition.Description,
			InputSchema: schema,
			// Every archive tool only reads public data of the archive. The title is repeated in the annotations for
			// clients of protocol versions before Tool.title (2025-06-18).
			Annotations: toolAnnotations{Title: definition.Title, ReadOnlyHint: true, IdempotentHint: true},
		})
	}
	return map[string]interface{}{"tools": tools}
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

func toolResult(text string, isError bool) callToolResult {
	return callToolResult{Content: []textContent{{Type: "text", Text: text}}, IsError: isError}
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) (interface{}, *Error) {
	var p callToolParams
	if len(params) == 0 || json.Unmarshal(params, &p) != nil || p.Name == "" {
		return nil, &Error{Code: CodeInvalidParams, Message: "Invalid params: tools/call needs a tool name"}
	}
	tool, ok := s.tools[p.Name]
	if !ok {
		return nil, &Error{Code: CodeInvalidParams, Message: "Unknown tool: " + p.Name}
	}
	arguments := p.Arguments
	if len(bytes.TrimSpace(arguments)) == 0 || string(bytes.TrimSpace(arguments)) == "null" {
		arguments = json.RawMessage("{}")
	}

	callCtx, cancel := context.WithTimeout(ctx, s.opts.CallTimeout)
	defer cancel()
	callCtx, timings := llm.WithStageTimings(callCtx)
	started := time.Now()
	limited, release := s.acquire(callCtx, p.Name)
	var output string
	var err error
	if limited == "" {
		output, err = s.execute(callCtx, tool, arguments)
		release()
	}
	duration := time.Since(started)

	outcome := "ok"
	var result callToolResult
	switch {
	case limited != "":
		outcome = "rate_limited"
		result = toolResult(limited, true)
	case err == nil:
		result = toolResult(llm.LimitToolResultSize(p.Name, output, s.opts.MaxResultBytes), false)
	case isRecoverable(err):
		outcome = "usage_error"
		text, _ := llm.RecoverableToolErrorResult(err)
		result = toolResult(text, true)
	case callCtx.Err() != nil && ctx.Err() == nil:
		outcome = "timeout"
		result = toolResult(errorText("timeout", "The tool took too long. Try a narrower request."), true)
	case ctx.Err() != nil:
		outcome = "canceled"
		result = toolResult(errorText("canceled", "The request was canceled."), true)
	default:
		// Infrastructure failure: details stay in the log, never in the response.
		outcome = "failure"
		log.Errorf("mcp: tool %s failed: %v", p.Name, err)
		result = toolResult(errorText("tool_failed", "The tool failed on the server. Try again later."), true)
	}
	stages := ""
	if s := timings.String(); s != "" {
		stages = " stages=[" + s + "]"
	}
	if s.opts.LogArguments {
		log.Infof("mcp: tools/call name=%s outcome=%s duration=%s%s arguments=%s", p.Name, outcome, duration.Round(time.Millisecond), stages, string(arguments))
	} else {
		log.Infof("mcp: tools/call name=%s outcome=%s duration=%s%s", p.Name, outcome, duration.Round(time.Millisecond), stages)
	}
	return result, nil
}

// acquire applies the tool's limits. It returns the error text of a refused call, or a release function to call
// when the tool is done.
func (s *Server) acquire(ctx context.Context, name string) (string, func()) {
	if limiter := s.limiters[name]; limiter != nil {
		if ok, retryAfter := limiter.allow(clientIPFrom(ctx), time.Now()); !ok {
			seconds := int(retryAfter.Seconds()) + 1
			return errorText("rate_limited", fmt.Sprintf("Too many %s calls; try again in %d seconds, or use another tool meanwhile.", name, seconds)), nil
		}
	}
	slots := s.slots[name]
	if slots == nil {
		return "", func() {}
	}
	timer := time.NewTimer(toolSlotWait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return "", func() { <-slots }
	case <-timer.C:
		return errorText("rate_limited", fmt.Sprintf("%s is busy; try again shortly, or use another tool meanwhile.", name)), nil
	case <-ctx.Done():
		return errorText("canceled", "The request was canceled."), nil
	}
}

// execute runs a tool and turns a panic into an error.
func (s *Server) execute(ctx context.Context, tool llm.ReasoningTool, arguments json.RawMessage) (output string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("mcp: tool %s panic: %v\n%s", tool.Definition().Name, recovered, debug.Stack())
			output, err = "", fmt.Errorf("tool panic")
		}
	}()
	return tool.Execute(ctx, arguments)
}

func isRecoverable(err error) bool {
	var recoverable *llm.RecoverableToolError
	return errors.As(err, &recoverable)
}

func errorText(code, message string) string {
	encoded, _ := llm.MarshalModelJSON(map[string]interface{}{"error": code, "message": message})
	return string(encoded)
}

func errorResponse(id json.RawMessage, code int, message string) *Response {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Response{JSONRPC: "2.0", ID: id, Error: &Error{Code: code, Message: message}}
}

func marshalResponse(response *Response) []byte {
	if len(response.ID) == 0 {
		response.ID = json.RawMessage("null")
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		encoded, _ = json.Marshal(errorResponse(response.ID, CodeInternalError, "Internal error"))
	}
	return encoded
}
