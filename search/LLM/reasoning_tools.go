package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/spf13/viper"
)

type ReasoningToolDefinition struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Parameters  interface{} `json:"parameters,omitempty"`
	// Title is the human-readable name shown by MCP clients (required for the public tools there). It is not part of
	// model provider requests.
	Title string `json:"-"`
}

type ReasoningTool interface {
	Definition() ReasoningToolDefinition
	UsageExplanation() string
	Execute(ctx context.Context, arguments json.RawMessage) (string, error)
}

type ReasoningToolExecution struct {
	Name      string
	Arguments json.RawMessage
}

type ReasoningToolExecutionResult struct {
	Output  string
	Skipped bool // True when this tool call was not executed because the per-iteration limit was reached.
}

type ReasoningToolManager struct {
	toolsByName map[string]ReasoningTool
	order       []string
}

func NewReasoningToolManager(tools ...ReasoningTool) (*ReasoningToolManager, error) {
	manager := &ReasoningToolManager{
		toolsByName: map[string]ReasoningTool{},
		order:       []string{},
	}
	for _, tool := range tools {
		if err := manager.Register(tool); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

func (m *ReasoningToolManager) Register(tool ReasoningTool) error {
	if tool == nil {
		return fmt.Errorf("tool cannot be nil")
	}

	definition := tool.Definition()
	if definition.Name == "" {
		return fmt.Errorf("tool name cannot be empty")
	}
	if _, exists := m.toolsByName[definition.Name]; exists {
		return fmt.Errorf("tool '%s' already registered", definition.Name)
	}

	m.toolsByName[definition.Name] = tool
	m.order = append(m.order, definition.Name)
	return nil
}

func (m *ReasoningToolManager) Definitions() []ReasoningToolDefinition {
	definitions := make([]ReasoningToolDefinition, 0, len(m.order))
	for _, name := range m.order {
		definitions = append(definitions, m.toolsByName[name].Definition())
	}
	return definitions
}

func (m *ReasoningToolManager) ToolCalls() []ToolCall {
	definitions := m.Definitions()
	ret := make([]ToolCall, 0, len(definitions))
	for _, definition := range definitions {
		function := map[string]interface{}{
			"name": definition.Name,
		}
		if definition.Description != "" {
			function["description"] = definition.Description
		}
		if definition.Parameters != nil {
			function["parameters"] = definition.Parameters
		}
		ret = append(ret, ToolCall{
			Type:     "function",
			Function: function,
		})
	}
	return ret
}

func (m *ReasoningToolManager) ToolHandlers() map[string]ToolHandler {
	handlers := map[string]ToolHandler{}
	for _, name := range m.order {
		tool := m.toolsByName[name]
		handlers[name] = wrapReasoningToolHandler(name, tool.Execute)
	}
	return handlers
}

func (m *ReasoningToolManager) Tools() []ReasoningTool {
	tools := make([]ReasoningTool, 0, len(m.order))
	for _, name := range m.order {
		tools = append(tools, m.toolsByName[name])
	}
	return tools
}

func (m *ReasoningToolManager) Len() int {
	return len(m.order)
}

const plannedReasoningToolNamePrefix = "planned__"

func MakePlannedReasoningToolName(base string, index int) string {
	return fmt.Sprintf("%s%s__%d", plannedReasoningToolNamePrefix, base, index)
}

func CanonicalReasoningToolName(name string) string {
	if !strings.HasPrefix(name, plannedReasoningToolNamePrefix) {
		return name
	}
	rest := strings.TrimPrefix(name, plannedReasoningToolNamePrefix)
	if idx := strings.Index(rest, "__"); idx > 0 {
		return rest[:idx]
	}
	return name
}

func ResolveReasoningToolHandler(name string, currentHandlers map[string]ToolHandler, plannedHandlers map[string]ToolHandler) (ToolHandler, bool) {
	if handler, ok := currentHandlers[name]; ok {
		return wrapReasoningToolHandler(name, handler), true
	}
	if !strings.HasPrefix(name, plannedReasoningToolNamePrefix) {
		return nil, false
	}
	handler, ok := plannedHandlers[name] // In case the model is not on his first iteration but still asks for the tool definded by the 'planning' stage, resolve it from the planned handlers.
	if !ok {
		return nil, false
	}
	return wrapReasoningToolHandler(name, handler), true
}

func wrapReasoningToolHandler(name string, handler ToolHandler) ToolHandler {
	return func(ctx context.Context, arguments json.RawMessage) (string, error) {
		result, err := handler(ctx, arguments)
		if err != nil {
			if recoverableResult, ok := RecoverableToolErrorResult(err); ok {
				return recoverableResult, nil
			}
			return result, err
		}
		return sanitizeReasoningToolResult(name, result), nil
	}
}

// RecoverableToolErrorResult turns a RecoverableToolError (possibly wrapped) into the JSON the model reads to
// correct its call. ok is false for any other error.
func RecoverableToolErrorResult(err error) (string, bool) {
	var recoverable *RecoverableToolError
	if !errors.As(err, &recoverable) {
		return "", false
	}
	payload := map[string]interface{}{
		"error":           "wrong_tool_usage",
		"retry_suggested": true,
		"message":         recoverable.Message,
	}
	if recoverable.Tool != "" {
		payload["tool"] = recoverable.Tool
	}
	if recoverable.Guidance != "" {
		payload["guidance"] = recoverable.Guidance
	}
	encoded, marshalErr := MarshalModelJSON(payload)
	if marshalErr != nil {
		return "", false
	}
	return string(encoded), true
}

// LimitToolResultSize caps a tool output at limit bytes the same way reasoning tool outputs are capped: the last
// items of the largest JSON list are dropped with a truncation note, or the output is replaced by a retryable
// tool_output_too_large error.
func LimitToolResultSize(name string, result string, limit int) string {
	return limitReasoningToolResultSize(name, result, limit)
}

const (
	parallelReasoningToolConcurrency           = 4
	defaultReasoningSearchMaxToolsPerIteration = 30
)

// Execute tool calls in parallel when the model emits them as one batch.
// Results are written back by input index so provider messages keep the
// same order as the original tool calls.
func ExecuteReasoningToolExecutions(ctx context.Context, calls []ReasoningToolExecution, currentHandlers map[string]ToolHandler, plannedHandlers map[string]ToolHandler) ([]ReasoningToolExecutionResult, error) {
	results := make([]ReasoningToolExecutionResult, len(calls))
	if len(calls) == 0 {
		return results, nil
	}
	maxTools := viper.GetInt("llm.reasoning-search-max-tools-per-iteration")
	if maxTools <= 0 {
		maxTools = defaultReasoningSearchMaxToolsPerIteration
	}
	if len(calls) > maxTools {
		skippedCalls := calls[maxTools:]
		skippedNames := make([]string, 0, len(skippedCalls))
		skippedDebug := make([]ReasoningSearchSkippedToolCallDebug, 0, len(skippedCalls))
		for _, call := range skippedCalls {
			skippedNames = append(skippedNames, call.Name)
			skippedDebug = append(skippedDebug, ReasoningSearchSkippedToolCallDebug{
				Name:   call.Name,
				Params: string(call.Arguments),
			})
		}
		log.Printf("LLM reasoning tool call limit exceeded: total=%d limit=%d skipped=%d tools=%s", len(calls), maxTools, len(skippedCalls), strings.Join(skippedNames, ","))
		AddToolDebugInfo(ctx, &ReasoningSearchDebugInfo{SkippedToolCalls: skippedDebug})

		limitResult := fmt.Sprintf(`{"error":"tool_call_limit_reached","message":"Only the first %d tool calls were executed in this iteration."}`, maxTools)
		for i := maxTools; i < len(calls); i++ {
			results[i] = ReasoningToolExecutionResult{Output: limitResult, Skipped: true}
		}
		calls = calls[:maxTools]
	}
	if len(calls) == 1 {
		output, err := executeReasoningToolExecution(ctx, calls[0], currentHandlers, plannedHandlers)
		if err != nil {
			return nil, err
		}
		results[0] = ReasoningToolExecutionResult{Output: output}
		return results, nil
	}

	sem := make(chan struct{}, parallelReasoningToolConcurrency)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	setErr := func(err error) {
		if err != nil {
			once.Do(func() { firstErr = err })
		}
	}

	for i := range calls {
		if err := ctx.Err(); err != nil {
			setErr(err)
			break
		}
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				setErr(ctx.Err())
				return
			}
			output, err := executeReasoningToolExecution(ctx, calls[i], currentHandlers, plannedHandlers)
			if err != nil {
				setErr(err)
				return
			}
			results[i] = ReasoningToolExecutionResult{Output: output}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

func executeReasoningToolExecution(ctx context.Context, call ReasoningToolExecution, currentHandlers map[string]ToolHandler, plannedHandlers map[string]ToolHandler) (output string, err error) {
	// Recovery must run in the goroutine executing the tool, including parallel workers.
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("LLM tool panic tool=%q: %v\n%s", call.Name, recovered, debug.Stack())
			output = ""
			err = fmt.Errorf("tool '%s' execution failed: panic: %v", call.Name, recovered)
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	done, ok := TrackReasoningRunWorker(ctx)
	if !ok {
		return "", ctx.Err()
	}
	defer done()
	handler, ok := ResolveReasoningToolHandler(call.Name, currentHandlers, plannedHandlers)
	if !ok {
		payload := map[string]interface{}{
			"error":           "wrong_tool_usage",
			"retry_suggested": true,
			"tool":            call.Name,
			"message":         fmt.Sprintf("tool '%s' is not available in this step", call.Name),
			"guidance":        "Use only the tools that were provided in the current tool list. For source navigation use get_sources_by_source, for collections use get_collections or get_content_units_by_collection, and for concrete content units use get_content_unit.",
		}
		recoverableResult, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		return string(recoverableResult), nil
	}
	args := call.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	result, err := handler(ctx, args)
	if err != nil {
		return "", fmt.Errorf("tool '%s' execution failed: %w", call.Name, err)
	}
	return result, nil
}

func sanitizeReasoningToolResult(name string, result string) string {
	if CanonicalReasoningToolName(name) == "elasticsearch_search" {
		result = compactElasticsearchToolResult(result)
	}
	return limitReasoningToolResultSize(name, result, maxReasoningToolResultBytes)
}

func removeElasticsearchInternalKeys(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for _, key := range []string{
			"_id", "_index", "_type", "_uid", "_routing", "_parent", "_version",
			"_scroll_id", "_explanation", "_nested", "sort", "took", "profile", "execution_time_log",
		} {
			delete(typed, key)
		}
		// Shard failures warn that results may be incomplete; keep those warnings.
		shards, _ := typed["_shards"].(map[string]interface{})
		failed, _ := shards["failed"].(float64)
		if failed <= 0 {
			delete(typed, "_shards")
		}
		for key, child := range typed {
			switch key {
			case "_source", "fields", "highlight", "aggregations", "suggest":
				// Data fields may share names with ES metadata; leave their contents untouched.
				continue
			default:
				removeElasticsearchInternalKeys(child)
			}
		}
	case []interface{}:
		for _, child := range typed {
			removeElasticsearchInternalKeys(child)
		}
	}
}
