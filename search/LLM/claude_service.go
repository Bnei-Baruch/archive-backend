package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultClaudeAPIBaseURL = "https://api.anthropic.com/v1"
const claudeAPIVersion = "2023-06-01"

type ClaudeService struct {
	*BaseLLMService
	sessions *ChatReasoningSessionStore
}

type ClaudeMessageRequest struct {
	Model        string               `json:"model"`
	System       []ClaudeContentBlock `json:"system,omitempty"`
	Messages     []ClaudeMessage      `json:"messages"`
	MaxTokens    *int                 `json:"max_tokens,omitempty"`
	Tools        []ClaudeTool         `json:"tools,omitempty"`
	Stream       bool                 `json:"stream"`
	OutputConfig *ClaudeOutputConfig  `json:"output_config,omitempty"`
	CacheControl *ClaudeCacheControl  `json:"cache_control,omitempty"`
}

type ClaudeOutputConfig struct {
	Effort string              `json:"effort,omitempty"`
	Format *ClaudeOutputFormat `json:"format,omitempty"`
}

// ClaudeOutputFormat is native structured output: the API constrains the response to the JSON schema.
type ClaudeOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type ClaudeCacheControl struct {
	Type string `json:"type"`
}

type ClaudeMessage struct {
	Role    string               `json:"role"`
	Content []ClaudeContentBlock `json:"content"`
}

type ClaudeContentBlock struct {
	Type         string              `json:"type"`
	Text         string              `json:"text,omitempty"`
	ID           string              `json:"id,omitempty"`
	Name         string              `json:"name,omitempty"`
	Input        json.RawMessage     `json:"input,omitempty"`
	ToolUseID    string              `json:"tool_use_id,omitempty"`
	Content      string              `json:"content,omitempty"`
	IsError      bool                `json:"is_error,omitempty"`
	CacheControl *ClaudeCacheControl `json:"cache_control,omitempty"`
	Thinking     *string             `json:"thinking,omitempty"`
	Signature    string              `json:"signature,omitempty"`
	Data         string              `json:"data,omitempty"`
}

type ClaudeTool struct {
	Name         string              `json:"name"`
	Description  string              `json:"description,omitempty"`
	InputSchema  interface{}         `json:"input_schema"`
	CacheControl *ClaudeCacheControl `json:"cache_control,omitempty"`
}

type ClaudeMessageResponse struct {
	ID         string               `json:"id"`
	Type       string               `json:"type"`
	Role       string               `json:"role"`
	Content    []ClaudeContentBlock `json:"content"`
	StopReason string               `json:"stop_reason"`
	Usage      *ClaudeUsage         `json:"usage,omitempty"`
}

type ClaudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

var _ Service = (*ClaudeService)(nil)

func NewClaudeService(token string) *ClaudeService {
	return NewClaudeServiceWithOptions(token, nil, nil, "")
}

func NewClaudeServiceWithOptions(token string, pricing []ModelPricing, sessions *ChatReasoningSessionStore, apiBaseURL string) *ClaudeService {
	return &ClaudeService{BaseLLMService: newBaseLLMService(token, pricing, normalizeClaudeAPIBaseURL(apiBaseURL)), sessions: sessions}
}

func (s *ClaudeService) GetStructuredOutput(ctx context.Context, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, _ *string, reasoningEffort *string, output interface{}) error {
	msg, usageTotals, err := s.getChatResponseWithUsage(ctx, model, maxTokens, messages, &jsonSchema, reasoningEffort, false)
	if usageTotals.TotalTokens > 0 {
		log.Printf("Claude GetStructuredOutput total tokens: %d", usageTotals.TotalTokens)
	}
	if err != nil {
		return err
	}
	if err := validateJSONRequiredTopLevelFields(msg.Content, jsonSchema); err != nil {
		return err
	}
	if err := unmarshalLLMJSONContent(msg.Content, output); err != nil {
		log.Printf("Deserialization failed for schema '%s': %v\nContent: %s", jsonSchema, err, msg.Content)
		return err
	}
	return nil
}

func (s *ClaudeService) GetStructuredOutputWithDebugInfo(ctx context.Context, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, _ *string, reasoningEffort *string, debug bool, output interface{}) (*ReasoningSearchDebugInfo, error) {
	msg, usageTotals, err := s.getChatResponseWithUsage(ctx, model, maxTokens, messages, &jsonSchema, reasoningEffort, debug)
	if usageTotals.TotalTokens > 0 {
		log.Printf("Claude GetStructuredOutputWithDebugInfo total tokens: %d", usageTotals.TotalTokens)
	}
	if err != nil {
		return nil, err
	}
	if err := validateJSONRequiredTopLevelFields(msg.Content, jsonSchema); err != nil {
		return nil, err
	}
	if err := unmarshalLLMJSONContent(msg.Content, output); err != nil {
		log.Printf("Deserialization failed for schema '%s': %v\nContent: %s", jsonSchema, err, msg.Content)
		return nil, err
	}
	return s.buildReasoningDebugInfo(model, reasoningEffort, usageTotals), nil
}

func (s *ClaudeService) GetChatResponse(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, _ *string, _ *float64, jsonSchema *string, reasoningEffort *string) (*LLMBotMessage, error) {
	msg, usageTotals, err := s.getChatResponseWithUsage(ctx, model, maxTokens, messages, jsonSchema, reasoningEffort, false)
	if usageTotals.TotalTokens > 0 {
		log.Printf("Claude GetChatResponse total tokens: %d", usageTotals.TotalTokens)
	}
	return msg, err
}

func (s *ClaudeService) GetChatResponseWithDebugInfo(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, _ *string, _ *float64, jsonSchema *string, reasoningEffort *string, debug bool) (*LLMBotMessage, *ReasoningSearchDebugInfo, error) {
	msg, usageTotals, err := s.getChatResponseWithUsage(ctx, model, maxTokens, messages, jsonSchema, reasoningEffort, debug)
	if usageTotals.TotalTokens > 0 {
		log.Printf("Claude GetChatResponseWithDebugInfo total tokens: %d", usageTotals.TotalTokens)
	}
	if err != nil {
		return nil, nil, err
	}
	return msg, s.buildReasoningDebugInfo(model, reasoningEffort, usageTotals), nil
}

func (s *ClaudeService) GetReasoningResponseWithTools(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, tools []ToolCall, toolHandlers map[string]ToolHandler, _ *string, reasoningEffort *string, deb bool, maxIterations int) (*LLMBotMessage, error) {
	msg, _, _, _, _, _, err := s.getReasoningResponseWithTools(ctx, "GetReasoningResponseWithTools", nil, model, maxTokens, messages, tools, toolHandlers, nil, nil, reasoningEffort, deb, maxIterations, "")
	return msg, err
}

func (s *ClaudeService) GetReasoningStructuredOutputWithToolsForSession(ctx context.Context, sessionID *string, progressSessionID *string, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, tools []ToolCall, toolHandlers map[string]ToolHandler, firstIterationTools []ToolCall, firstIterationToolHandlers map[string]ToolHandler, _ *string, reasoningEffort *string, deb bool, maxIterations int, output interface{}) (string, error) {
	if s.sessions == nil {
		return "", errors.New("reasoning sessions are not enabled")
	}

	effectiveSessionID := ""
	effectiveProgressSessionID := ""
	effectiveModel := model
	effectiveReasoningEffort := reasoningEffort
	effectiveMessages := append([]LLMBotMessage(nil), messages...)
	priorHistory := []LLMBotMessage{}
	if sessionID != nil && strings.TrimSpace(*sessionID) != "" {
		session, err := s.sessions.Get(strings.TrimSpace(*sessionID))
		if err != nil {
			return "", err
		}
		instructions, currentConversation, err := splitInstructionsAndConversation(messages)
		if err != nil {
			return "", err
		}
		effectiveSessionID = session.ID
		effectiveModel = session.Model
		effectiveReasoningEffort = nil
		if session.ReasoningEffort != "" {
			effort := session.ReasoningEffort
			effectiveReasoningEffort = &effort
		}
		effectiveMessages = []LLMBotMessage{{Role: "system", Content: instructions}}
		if len(session.History) > 0 {
			effectiveMessages = append(effectiveMessages, session.History...)
			priorHistory = append(priorHistory, session.History...)
		}
		effectiveMessages = append(effectiveMessages, currentConversation...)
	}
	if progressSessionID != nil && strings.TrimSpace(*progressSessionID) != "" {
		effectiveProgressSessionID = strings.TrimSpace(*progressSessionID)
	}

	msg, reasoningSteps, usageTotals, reasoningIterations, usedTools, toolDebug, err := s.getReasoningResponseWithTools(ctx, "GetReasoningStructuredOutputWithToolsForSession", &jsonSchema, effectiveModel, maxTokens, effectiveMessages, tools, toolHandlers, firstIterationTools, firstIterationToolHandlers, effectiveReasoningEffort, deb, maxIterations, effectiveProgressSessionID)
	if err != nil {
		if s.progress != nil && effectiveProgressSessionID != "" {
			s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
		}
		return "", err
	}
	if err := validateJSONRequiredTopLevelFields(msg.Content, jsonSchema); err != nil {
		if s.progress != nil && effectiveProgressSessionID != "" {
			s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
		}
		return "", err
	}
	if err := unmarshalLLMJSONContent(msg.Content, output); err != nil {
		log.Printf("Deserialization failed for schema '%s': %v\nContent: %s", jsonSchema, err, msg.Content)
		if s.progress != nil && effectiveProgressSessionID != "" {
			s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
		}
		return "", err
	}
	if deb && len(reasoningSteps) > 0 {
		if setter, ok := output.(reasoningStepsSetter); ok {
			setter.SetReasoningSteps(reasoningSteps)
		}
	}
	totalTokens := usageTotals.TotalTokens
	if toolDebug != nil {
		totalTokens += toolDebug.TotalTokens
	}
	if setter, ok := output.(reasoningProcessStatsSetter); ok {
		setter.SetReasoningProcessStats(totalTokens, reasoningIterations)
	}
	if setter, ok := output.(reasoningUsedToolsSetter); ok {
		setter.SetUsedTools(usedTools)
	}
	if deb {
		if setter, ok := output.(reasoningDebugInfoSetter); ok {
			debugInfo := s.buildReasoningDebugInfo(effectiveModel, effectiveReasoningEffort, usageTotals)
			debugInfo.MainModelUsage = debugInfo.UsageBreakdown()
			debugInfo.AIToolsUsage = toolDebug.UsageBreakdown()
			debugInfo.Add(toolDebug)
			setter.SetReasoningDebugInfo(debugInfo)
		}
	}

	_, currentConversation, err := splitInstructionsAndConversation(messages)
	if err != nil {
		if s.progress != nil && effectiveProgressSessionID != "" {
			s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
		}
		return "", err
	}
	newHistory := append(priorHistory, sessionConversationMessages(currentConversation)...)
	newHistory = append(newHistory, *msg)
	if effectiveSessionID == "" {
		storedReasoningEffort := ""
		if effectiveReasoningEffort != nil {
			storedReasoningEffort = *effectiveReasoningEffort
		}
		effectiveSessionID, err = s.sessions.Create(newHistory, effectiveModel, storedReasoningEffort)
		if err != nil {
			if s.progress != nil && effectiveProgressSessionID != "" {
				s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
			}
			return "", err
		}
	} else if err := s.sessions.Update(effectiveSessionID, newHistory); err != nil {
		if s.progress != nil && effectiveProgressSessionID != "" {
			s.progress.Fail(effectiveProgressSessionID, reasoningIterations)
		}
		return "", err
	}
	return effectiveSessionID, nil
}

func (s *ClaudeService) ReserveReasoningSession(ctx context.Context, model string, reasoningEffort *string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.sessions == nil {
		return "", errors.New("reasoning sessions are not enabled")
	}
	storedReasoningEffort := ""
	if reasoningEffort != nil {
		storedReasoningEffort = *reasoningEffort
	}
	return s.sessions.CreateReserved(model, storedReasoningEffort)
}

func (s *ClaudeService) RefreshReasoningSession(sessionID string) error {
	if s.sessions == nil {
		return errors.New("reasoning sessions are not enabled")
	}
	return s.sessions.Refresh(strings.TrimSpace(sessionID))
}

func (s *ClaudeService) GetEmbeddings(ctx context.Context, content string) ([]float64, error) {
	return nil, errors.New("claude embeddings are not implemented")
}

func (s *ClaudeService) Close() error {
	if s.sessions == nil {
		return nil
	}
	return s.sessions.Close()
}

func (s *ClaudeService) getChatResponseWithUsage(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, jsonSchema *string, reasoningEffort *string, logRawBody bool) (*LLMBotMessage, LLMUsageTotals, error) {
	usageTotals := LLMUsageTotals{}
	outputConfig, err := claudeOutputConfig(model, reasoningEffort)
	if err != nil {
		return nil, usageTotals, err
	}
	if maxTokens == nil || *maxTokens <= 0 {
		limit := defaultReasoningSearchMaxTokens
		maxTokens = &limit
	}
	system, anthropicMessages, err := normalizeClaudeMessages(messages)
	if err != nil {
		return nil, usageTotals, err
	}
	if jsonSchema != nil {
		system = appendStructuredOutputInstruction(system, jsonSchema)
		outputConfig = withClaudeOutputFormat(outputConfig, model, *jsonSchema)
	}
	req := ClaudeMessageRequest{Model: model, Messages: anthropicMessages, MaxTokens: maxTokens, OutputConfig: outputConfig, Stream: false}
	if system != "" {
		req.System = []ClaudeContentBlock{{Type: "text", Text: system, CacheControl: &ClaudeCacheControl{Type: "ephemeral"}}}
	}
	var resp ClaudeMessageResponse
	if err := callClaudeAPI(ctx, s.client, s.token, req, s.apiBaseURL+"/messages", &resp, logRawBody); err != nil {
		return nil, usageTotals, err
	}
	usageTotals.AddTotals(claudeUsageTotals(resp.Usage))
	if resp.StopReason == "max_tokens" {
		return nil, usageTotals, errors.New("Claude reached max_tokens (including thinking); increase max-output-tokens or lower effort")
	}
	msg := claudeResponseToLLMMessage(&resp)
	if strings.TrimSpace(msg.Content) == "" {
		return nil, usageTotals, errors.New("claude returned empty assistant output")
	}
	return msg, usageTotals, nil
}

func (s *ClaudeService) getReasoningResponseWithTools(ctx context.Context, methodName string, jsonSchema *string, model string, maxTokens *int, messages []LLMBotMessage, tools []ToolCall, toolHandlers map[string]ToolHandler, firstIterationTools []ToolCall, firstIterationToolHandlers map[string]ToolHandler, reasoningEffort *string, deb bool, maxIterations int, progressSessionID string) (*LLMBotMessage, []ReasoningSearchReasoningStep, LLMUsageTotals, int, []string, *ReasoningSearchDebugInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	usageTotals := LLMUsageTotals{}
	outputConfig, err := claudeOutputConfig(model, reasoningEffort)
	if err != nil {
		return nil, nil, usageTotals, 0, nil, nil, err
	}
	if maxTokens == nil || *maxTokens <= 0 {
		limit := defaultReasoningSearchMaxTokens
		maxTokens = &limit
	}
	iterations := 0
	usedTools := []string{}
	usedToolsSet := map[string]bool{}
	defer func() {
		if usageTotals.TotalTokens > 0 {
			log.Printf("Claude %s total tokens: %d", methodName, usageTotals.TotalTokens)
		}
	}()
	reasoningSteps := []ReasoningSearchReasoningStep{}
	if len(tools) == 0 {
		return nil, nil, LLMUsageTotals{}, 0, nil, nil, errors.New("tools must contain at least one tool definition")
	}
	if len(toolHandlers) == 0 {
		return nil, nil, LLMUsageTotals{}, 0, nil, nil, errors.New("toolHandlers must contain at least one handler")
	}
	if maxIterations <= 0 {
		maxIterations = 8
	}

	system, anthropicMessages, err := normalizeClaudeMessages(messages)
	if err != nil {
		return nil, nil, LLMUsageTotals{}, 0, nil, nil, err
	}
	firstSystem, firstMessages := system, anthropicMessages
	if len(firstIterationTools) > 0 {
		firstIterationMessages := WithFirstIterationReasoningSearchSystemMessage(messages, firstIterationTools)
		firstSystem, firstMessages, err = normalizeClaudeMessages(firstIterationMessages)
		if err != nil {
			return nil, nil, LLMUsageTotals{}, 0, nil, nil, err
		}
	}
	if jsonSchema != nil {
		system = appendStructuredOutputInstruction(system, jsonSchema)
		if len(firstIterationTools) > 0 {
			firstSystem = appendStructuredOutputInstruction(firstSystem, jsonSchema)
		}
	}
	reasoningCtx := ContextWithReasoningToolState(ContextWithDeb(ctx, deb), s.progress, progressSessionID)

	// TODO: Extract shared loop/session orchestration behind provider adapters,
	// alongside table-driven config in service_factory.go. Until then, keep retries,
	// JSON recovery, and progress changes consistent across all provider loops,
	// preserving intentional protocol differences.
	for i := 0; i < maxIterations; i++ {
		stepStarted := time.Now()
		isFinalIteration := i == maxIterations-1
		currentIteration := i + 1
		isNearFinish := false
		if err := ctx.Err(); err != nil {
			return nil, reasoningSteps, usageTotals, iterations, usedTools, ToolDebugInfoFromContext(reasoningCtx), err
		}
		if s.progress != nil && progressSessionID != "" {
			isNearFinish = s.progress.IsNearFinish(progressSessionID, currentIteration, maxIterations)
			s.progress.Thinking(progressSessionID, currentIteration, isNearFinish)
		}
		currentSystem, currentMessages := system, anthropicMessages
		currentTools, currentHandlers := tools, toolHandlers
		if i == 0 && len(firstIterationTools) > 0 {
			currentSystem, currentMessages = firstSystem, firstMessages
			currentTools, currentHandlers = firstIterationTools, firstIterationToolHandlers
		}
		if isFinalIteration {
			currentTools, currentHandlers = nil, nil
			currentMessages = append([]ClaudeMessage{}, currentMessages...)
			currentMessages = append(currentMessages, ClaudeMessage{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: finalReasoningIterationInstruction}}})
		}

		// Automatic caching moves the breakpoint forward through tool results and follow-ups.
		req := ClaudeMessageRequest{Model: model, Messages: currentMessages, MaxTokens: maxTokens, Tools: claudeTools(currentTools), OutputConfig: outputConfig, CacheControl: &ClaudeCacheControl{Type: "ephemeral"}, Stream: false}
		if currentSystem != "" {
			req.System = []ClaudeContentBlock{{Type: "text", Text: currentSystem, CacheControl: &ClaudeCacheControl{Type: "ephemeral"}}}
		}
		var resp ClaudeMessageResponse
		if err := callClaudeAPI(ctx, s.client, s.token, req, s.apiBaseURL+"/messages", &resp, deb); err != nil {
			return nil, nil, LLMUsageTotals{}, 0, nil, nil, err
		}
		iterations = i + 1
		stepUsage := claudeUsageTotals(resp.Usage)
		usageTotals.AddTotals(stepUsage)
		if resp.StopReason == "max_tokens" {
			return nil, reasoningSteps, usageTotals, iterations, usedTools, ToolDebugInfoFromContext(reasoningCtx), errors.New("Claude reached max_tokens (including thinking); increase max-output-tokens or lower effort")
		}
		msg := claudeResponseToLLMMessage(&resp)
		stepThoughts := ""

		if len(msg.ToolCalls) == 0 {
			if strings.TrimSpace(msg.Content) == "" {
				return nil, nil, LLMUsageTotals{}, 0, nil, nil, errors.New("claude returned empty assistant output")
			}
			if len(usedTools) == 0 {
				anthropicMessages = append(anthropicMessages, claudeAssistantMessage(msg), ClaudeMessage{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: "Use the available archive search tools before giving final results. Do not invent or use example result IDs."}}})
				reasoningSteps = appendReasoningStepIfDebug(reasoningSteps, deb, i+1, stepThoughts, nil, stepUsage, stepStarted)
				continue
			}
			if jsonSchema != nil {
				if err := validateJSONRequiredTopLevelFields(msg.Content, *jsonSchema); err != nil {
					anthropicMessages = append(anthropicMessages, claudeAssistantMessage(msg), ClaudeMessage{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: fmt.Sprintf("The previous response is invalid: %v. Return only a complete JSON object that matches the required schema, using the archive results already found. Do not return an empty object.", err)}}})
					reasoningSteps = appendReasoningStepIfDebug(reasoningSteps, deb, i+1, stepThoughts, nil, stepUsage, stepStarted)
					if isFinalIteration {
						return nil, nil, LLMUsageTotals{}, 0, nil, nil, err
					}
					continue
				}
			}
			reasoningSteps = appendReasoningStepIfDebug(reasoningSteps, deb, i+1, stepThoughts, nil, stepUsage, stepStarted)
			return msg, reasoningSteps, usageTotals, iterations, usedTools, ToolDebugInfoFromContext(reasoningCtx), nil
		}

		anthropicMessages = append(anthropicMessages, claudeAssistantMessage(msg))
		stepToolCalls := []ReasoningSearchReasoningToolCall{}
		toolExecutions := make([]ReasoningToolExecution, 0, len(msg.ToolCalls))
		for _, toolCall := range msg.ToolCalls {
			canonicalToolName := CanonicalReasoningToolName(toolCall.Function.Name)
			if !usedToolsSet[canonicalToolName] {
				usedTools = append(usedTools, canonicalToolName)
				usedToolsSet[canonicalToolName] = true
			}
			rawArgs := json.RawMessage(toolCall.Function.Arguments)
			if len(rawArgs) == 0 {
				rawArgs = json.RawMessage("{}")
			}
			if deb {
				stepToolCalls = append(stepToolCalls, reasoningToolCallDebug(toolCall.Function.Name, rawArgs))
			}
			if s.progress != nil && progressSessionID != "" {
				s.progress.RunningTool(progressSessionID, i+1, canonicalToolName)
			}
			toolExecutions = append(toolExecutions, ReasoningToolExecution{Name: toolCall.Function.Name, Arguments: rawArgs})
		}
		toolResults, err := ExecuteReasoningToolExecutions(reasoningCtx, toolExecutions, currentHandlers, firstIterationToolHandlers)
		if err != nil {
			return nil, nil, LLMUsageTotals{}, 0, nil, nil, err
		}
		anthropicMessages = append(anthropicMessages, claudeToolResultMessage(msg.ToolCalls, toolResults))
		reasoningSteps = appendReasoningStepIfDebug(reasoningSteps, deb, i+1, stepThoughts, stepToolCalls, stepUsage, stepStarted)
	}
	return nil, reasoningSteps, LLMUsageTotals{}, 0, nil, ToolDebugInfoFromContext(reasoningCtx), &MaxReasoningIterationsError{MaxIterations: maxIterations}
}

func normalizeClaudeMessages(messages []LLMBotMessage) (string, []ClaudeMessage, error) {
	systemParts := []string{}
	ret := []ClaudeMessage{}
	for _, message := range messages {
		role := message.Role
		if role == "developer" {
			role = "system"
		}
		switch role {
		case "system":
			systemParts = append(systemParts, message.Content)
		case "user":
			ret = append(ret, ClaudeMessage{Role: "user", Content: []ClaudeContentBlock{{Type: "text", Text: message.Content}}})
		case "assistant":
			ret = append(ret, claudeAssistantMessage(&message))
		case "tool":
			if message.ToolCallID == "" {
				return "", nil, errors.New("tool message is missing tool_call_id")
			}
			ret = append(ret, ClaudeMessage{Role: "user", Content: []ClaudeContentBlock{{Type: "tool_result", ToolUseID: message.ToolCallID, Content: message.Content}}})
		default:
			return "", nil, fmt.Errorf("unsupported message role for Claude: %s", message.Role)
		}
	}
	if len(systemParts) == 0 {
		return "", nil, errors.New("must include a system message")
	}
	return strings.Join(systemParts, "\n\n"), ret, nil
}

func claudeAssistantMessage(message *LLMBotMessage) ClaudeMessage {
	if len(message.claudeContent) > 0 {
		return ClaudeMessage{Role: "assistant", Content: message.claudeContent}
	}
	blocks := []ClaudeContentBlock{}
	if strings.TrimSpace(message.Content) != "" {
		blocks = append(blocks, ClaudeContentBlock{Type: "text", Text: message.Content})
	}
	for _, toolCall := range message.ToolCalls {
		args := strings.TrimSpace(toolCall.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		blocks = append(blocks, ClaudeContentBlock{Type: "tool_use", ID: toolCall.ID, Name: toolCall.Function.Name, Input: json.RawMessage(args)})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, ClaudeContentBlock{Type: "text", Text: ""})
	}
	return ClaudeMessage{Role: "assistant", Content: blocks}
}

func claudeToolResultMessage(toolCalls []MessageToolCall, results []ReasoningToolExecutionResult) ClaudeMessage {
	blocks := make([]ClaudeContentBlock, 0, len(toolCalls))
	for i, toolCall := range toolCalls {
		content := ""
		if i < len(results) {
			content = results[i].Output
		}
		blocks = append(blocks, ClaudeContentBlock{Type: "tool_result", ToolUseID: toolCall.ID, Content: content})
	}
	return ClaudeMessage{Role: "user", Content: blocks}
}

func claudeResponseToLLMMessage(resp *ClaudeMessageResponse) *LLMBotMessage {
	texts := []string{}
	toolCalls := []MessageToolCall{}
	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		case "tool_use":
			args := compactToolCallArguments(block.Input)
			toolCalls = append(toolCalls, MessageToolCall{ID: block.ID, Type: "function", Function: ToolCallFunction{Name: block.Name, Arguments: args}})
		}
	}
	return &LLMBotMessage{Role: "assistant", Content: strings.Join(texts, "\n"), ToolCalls: toolCalls, claudeContent: resp.Content}
}

func claudeOutputConfig(model string, reasoningEffort *string) (*ClaudeOutputConfig, error) {
	if reasoningEffort == nil || strings.TrimSpace(*reasoningEffort) == "" {
		return nil, nil // Leave the provider's default effort unchanged.
	}
	effort := strings.TrimSpace(*reasoningEffort)
	model = strings.ToLower(strings.TrimSpace(model))
	modern := strings.HasPrefix(model, "claude-opus-5") || strings.HasPrefix(model, "claude-sonnet-5") || strings.HasPrefix(model, "claude-haiku-5") || strings.HasPrefix(model, "claude-fable-5") || strings.HasPrefix(model, "claude-mythos-5") || strings.HasPrefix(model, "claude-opus-4-7") || strings.HasPrefix(model, "claude-opus-4-8")
	legacy := strings.HasPrefix(model, "claude-opus-4-6") || strings.HasPrefix(model, "claude-sonnet-4-6") || strings.HasPrefix(model, "claude-opus-4-5")
	if !modern && !legacy {
		return nil, fmt.Errorf("reasoning effort is not supported for Claude model %q", model)
	}
	switch effort {
	case "low", "medium", "high":
	case "xhigh":
		if !modern {
			return nil, fmt.Errorf("reasoning effort xhigh is not supported for Claude model %q", model)
		}
	case "max":
		if strings.HasPrefix(model, "claude-opus-4-5") {
			return nil, fmt.Errorf("reasoning effort max is not supported for Claude model %q", model)
		}
	default:
		return nil, fmt.Errorf("unsupported Claude reasoning effort %q; use low, medium, high, xhigh, or max where supported", effort)
	}
	return &ClaudeOutputConfig{Effort: effort}, nil
}

// withClaudeOutputFormat adds native structured output for one-shot JSON calls when the model supports it and the
// schema can be expressed strictly. Otherwise the prompt instruction alone stays, as before.
func withClaudeOutputFormat(config *ClaudeOutputConfig, model string, jsonSchema string) *ClaudeOutputConfig {
	if !claudeSupportsStructuredOutputs(model) {
		return config
	}
	schema, ok := claudeStructuredOutputSchema(jsonSchema)
	if !ok {
		log.Printf("Claude structured output: schema not expressible as a strict JSON schema, using prompt instruction only")
		return config
	}
	if config == nil {
		config = &ClaudeOutputConfig{}
	} else {
		copied := *config
		config = &copied
	}
	config.Format = &ClaudeOutputFormat{Type: "json_schema", Schema: schema}
	return config
}

func claudeSupportsStructuredOutputs(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range []string{
		"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5", "claude-haiku-5",
		"claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-opus-4-5", "claude-sonnet-4-6", "claude-haiku-4-5",
	} {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// Keywords the structured-output API does not accept. They are removed from the schema sent as output_config.format
// and stay in the prompt instruction, so the model still sees them.
var claudeUnsupportedSchemaKeywords = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "pattern", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties",
}

// claudeStructuredOutputSchema returns the schema in the strict form the API requires: unsupported keywords removed
// and additionalProperties false on every object. It reports false for schemas that cannot be made strict without
// changing their meaning (free-form objects, open additionalProperties, recursion via $ref).
func claudeStructuredOutputSchema(jsonSchema string) (json.RawMessage, bool) {
	var schema interface{}
	if err := json.Unmarshal([]byte(jsonSchema), &schema); err != nil {
		return nil, false
	}
	original, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	if !strictClaudeSchemaNode(schema) {
		return nil, false
	}
	payload, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	// Re-marshaling sorts object keys, and the model writes properties in schema order. Send the original text
	// when nothing had to change, so e.g. relevance stays before reason.
	if bytes.Equal(original, payload) {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, []byte(jsonSchema)); err == nil {
			return compacted.Bytes(), true
		}
	}
	return payload, true
}

func strictClaudeSchemaNode(node interface{}) bool {
	schema, ok := node.(map[string]interface{})
	if !ok {
		return false
	}
	if _, ok := schema["$ref"]; ok {
		return false
	}
	for _, keyword := range claudeUnsupportedSchemaKeywords {
		delete(schema, keyword)
	}
	if claudeSchemaHasType(schema, "object") {
		properties, hasProperties := schema["properties"].(map[string]interface{})
		if !hasProperties || len(properties) == 0 {
			return false
		}
		if additional, ok := schema["additionalProperties"]; ok && additional != false {
			return false
		}
		schema["additionalProperties"] = false
		for _, property := range properties {
			if !strictClaudeSchemaNode(property) {
				return false
			}
		}
	}
	if items, ok := schema["items"]; ok && !strictClaudeSchemaNode(items) {
		return false
	}
	if _, ok := schema["oneOf"]; ok {
		return false // not supported by structured outputs; anyOf is
	}
	for _, keyword := range []string{"anyOf", "allOf"} {
		if variants, ok := schema[keyword].([]interface{}); ok {
			for _, variant := range variants {
				if !strictClaudeSchemaNode(variant) {
					return false
				}
			}
		}
	}
	return true
}

func claudeSchemaHasType(schema map[string]interface{}, want string) bool {
	switch value := schema["type"].(type) {
	case string:
		return value == want
	case []interface{}:
		for _, item := range value {
			if item == want {
				return true
			}
		}
	}
	return false
}

func claudeTools(tools []ToolCall) []ClaudeTool {
	ret := make([]ClaudeTool, 0, len(tools))
	for _, tool := range tools {
		function, ok := tool.Function.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := function["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		description, _ := function["description"].(string)
		inputSchema := function["parameters"]
		if inputSchema == nil {
			inputSchema = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
		}
		ret = append(ret, ClaudeTool{Name: name, Description: description, InputSchema: inputSchema})
	}
	if len(ret) > 0 {
		// Tool definitions precede system content in Anthropic's cached prefix.
		ret[len(ret)-1].CacheControl = &ClaudeCacheControl{Type: "ephemeral"}
	}
	return ret
}

func claudeUsageTotals(usage *ClaudeUsage) LLMUsageTotals {
	if usage == nil {
		return LLMUsageTotals{}
	}
	inputTokens := usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens
	totals := LLMUsageTotals{InputTokens: inputTokens, CachedInputTokens: usage.CacheReadInputTokens, CacheWriteTokens: usage.CacheCreationInputTokens, OutputTokens: usage.OutputTokens, TotalTokens: inputTokens + usage.OutputTokens}
	// Context-tier prices apply to each request, not the sum of a tool loop.
	totals.requests = []LLMUsageTotals{totals}
	return totals
}

func callClaudeAPI(ctx context.Context, client *http.Client, token string, data interface{}, endpoint string, result interface{}, logRawBody bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(jsonBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", claudeAPIVersion)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("x-api-key", token)
	}
	if client == nil {
		client = &http.Client{Timeout: defaultLLMHTTPRequestTimeout}
	}
	startedAt := time.Now()
	log.Printf("LLM API request start endpoint=%s", endpoint)
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("LLM API request error endpoint=%s elapsed=%s err=%v", endpoint, time.Since(startedAt), err)
		return err
	}
	defer resp.Body.Close()
	log.Printf("LLM API response endpoint=%s status=%d elapsed=%s", endpoint, resp.StatusCode, time.Since(startedAt))
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %v", err)
	}
	if logRawBody {
		log.Printf("%sLLM API raw response endpoint=%s body=%s%s", rawResponseLogColor, endpoint, string(bodyBytes), rawResponseLogReset)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP error %d: %s", resp.StatusCode, string(bodyBytes))
	}
	if err := json.Unmarshal(bodyBytes, result); err != nil {
		return fmt.Errorf("json.Unmarshal error: %v\nResponse: %s", err, string(bodyBytes))
	}
	return nil
}

func normalizeClaudeAPIBaseURL(apiBaseURL string) string {
	apiBaseURL = strings.TrimSpace(apiBaseURL)
	if apiBaseURL == "" {
		return defaultClaudeAPIBaseURL
	}
	apiBaseURL = strings.TrimRight(apiBaseURL, "/")
	if strings.HasSuffix(apiBaseURL, "/messages") {
		apiBaseURL = strings.TrimSuffix(apiBaseURL, "/messages")
	}
	apiBaseURL = strings.TrimRight(apiBaseURL, "/")
	parsed, err := url.Parse(apiBaseURL)
	if err == nil && strings.Trim(parsed.Path, "/") == "" {
		return apiBaseURL + "/v1"
	}
	return apiBaseURL
}
