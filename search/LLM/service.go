package llm

import "context"

// Service defines a provider-agnostic LLM contract used by the backend.
// Implementations may target OpenAI or any other LLM vendor.
// Methods marked reserved are intentionally retained for upcoming features.
// TODO: Add tests for each reserved method with its first production caller.
type Service interface {
	// GetStructuredOutput is reserved for upcoming standalone structured-output features.
	GetStructuredOutput(ctx context.Context, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, promptCacheKey *string, reasoningEffort *string, output interface{}) error
	// GetStructuredOutputWithDebugInfo returns structured output plus token/cost debug info.
	// Use debug=false for stats only; use debug=true to additionally enable raw response logging.
	GetStructuredOutputWithDebugInfo(ctx context.Context, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, promptCacheKey *string, reasoningEffort *string, debug bool, output interface{}) (*ReasoningSearchDebugInfo, error)
	// GetChatResponse is reserved for upcoming chatbot features.
	GetChatResponse(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, promptCacheKey *string, frequencyPenalty *float64, jsonSchema *string, reasoningEffort *string) (*LLMBotMessage, error)
	// GetChatResponseWithDebugInfo is reserved for upcoming chatbot features with usage/debug info.
	// It keeps raw-response logging available for chat-completions based calls.
	// Use debug=false for stats only; use debug=true to additionally enable raw response logging.
	GetChatResponseWithDebugInfo(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, promptCacheKey *string, frequencyPenalty *float64, jsonSchema *string, reasoningEffort *string, debug bool) (*LLMBotMessage, *ReasoningSearchDebugInfo, error)
	// GetReasoningResponseWithTools is reserved for upcoming tool-enabled chatbot features.
	GetReasoningResponseWithTools(ctx context.Context, model string, maxTokens *int, messages []LLMBotMessage, tools []ToolCall, toolHandlers map[string]ToolHandler, promptCacheKey *string, reasoningEffort *string, deb bool, maxIterations int) (*LLMBotMessage, error)
	GetReasoningStructuredOutputWithToolsForSession(ctx context.Context, sessionID *string, progressSessionID *string, jsonSchema string, model string, maxTokens *int, messages []LLMBotMessage, tools []ToolCall, toolHandlers map[string]ToolHandler, firstIterationTools []ToolCall, firstIterationToolHandlers map[string]ToolHandler, promptCacheKey *string, reasoningEffort *string, deb bool, maxIterations int, output interface{}) (string, error)
	// ReserveReasoningSession is used by /search/reasoning/start to pre-allocate
	// provider-session state before the first actual reasoning call. It returns the
	// provider session id to persist in workflow state, but does not call the provider API yet.
	ReserveReasoningSession(ctx context.Context, model string, reasoningEffort *string) (string, error)
	// GetEmbeddings is reserved for a future vector index.
	GetEmbeddings(ctx context.Context, content string) ([]float64, error)
}

type ReasoningSessionRefresher interface {
	// RefreshReasoningSession extends the provider-side continuation state TTL.
	// The public API workflow session is refreshed separately by the workflow store.
	RefreshReasoningSession(sessionID string) error
}

type Runtime struct {
	Tools          *ReasoningToolManager
	Progress       *ReasoningProgressStore
	Workflow       *ReasoningWorkflowSessionStore
	Cancellations  *ReasoningCancellationStore
	RunGuard       *ReasoningRunGuard
	ReasoningCache *ReasoningSearchCacheStore
	Services       map[string]Service
	AIToolsConfig  *AIToolsConfig
	DraftConfig    *ReasoningSearchDraftConfig
	RapidConfig    *ReasoningSearchRapidConfig
	// RapidEmbedder is optional (nil unless [vector] is enabled with rapid-semantic-sort): the rapid classifier
	// stores a query–candidate similarity per candidate, which orders results inside one relevance label.
	RapidEmbedder TextEmbedder
}

// TextEmbedder returns one vector per input, in input order (integration.EmbeddingClient).
type TextEmbedder interface {
	Embed(ctx context.Context, inputs []string) ([][]float32, string, error)
}
