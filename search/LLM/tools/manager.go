package tools

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type AppScopedManagerDeps struct {
	DB            *sql.DB
	AssetsService integration.AssetsService
	// AIQueryService is the shared provider client instance used by the AI query tools.
	AIQueryService llm.Service
	// AIQueryConfig is the per-call reader-model config passed to that service
	// (model, effort, max tokens) for query_source_ai/query_transcript_ai.
	AIQueryConfig                *llm.AIToolsConfig
	NewElasticsearchSearchEngine ElasticsearchSearchEngineFactory
	TimeoutForHighlight          time.Duration
	PostgreSQLToolCacheTTL       *time.Duration
	// SemanticSearch is optional: nil ([vector] disabled) means the semantic_search tool is not registered.
	SemanticSearch *llm.SemanticSearchConfig
	// Embeddings is the app-scoped embeddings client for SemanticSearch; built from its config when nil.
	Embeddings *integration.EmbeddingClient
}

func NewAppScopedManager(deps AppScopedManagerDeps) (*llm.ReasoningToolManager, error) {
	if deps.DB == nil {
		return nil, fmt.Errorf("app-scoped reasoning tool manager: db is nil")
	}
	if deps.AssetsService == nil {
		return nil, fmt.Errorf("app-scoped reasoning tool manager: assets service is nil")
	}
	if deps.AIQueryService == nil {
		return nil, fmt.Errorf("app-scoped reasoning tool manager: ai query service is nil")
	}
	if deps.AIQueryConfig == nil {
		return nil, fmt.Errorf("app-scoped reasoning tool manager: ai query config is nil")
	}
	if deps.NewElasticsearchSearchEngine == nil {
		return nil, fmt.Errorf("app-scoped reasoning tool manager: elasticsearch engine factory is nil")
	}

	postgreSQLToolCacheTTL := defaultPostgreSQLToolCacheTTL
	if deps.PostgreSQLToolCacheTTL != nil {
		postgreSQLToolCacheTTL = *deps.PostgreSQLToolCacheTTL
	}

	sourceLookup := newAISourceDocumentLoader(deps.DB, deps.AssetsService)
	transcriptLookup := newAITranscriptDocumentLoader(deps.DB, deps.AssetsService)
	elasticsearchTool := NewElasticsearchSearchToolWithFactory(deps.NewElasticsearchSearchEngine, deps.TimeoutForHighlight)
	elasticsearchTool.db = deps.DB

	tools := []llm.ReasoningTool{
		NewQuerySourceAITool(sourceLookup, deps.AIQueryService, deps.AIQueryConfig),
		NewQueryTranscriptAITool(transcriptLookup, deps.AIQueryService, deps.AIQueryConfig),
		NewGetAvailableBooksTool(deps.DB, postgreSQLToolCacheTTL),
		NewGetSourcesByAuthorTool(deps.DB, postgreSQLToolCacheTTL),
		NewGetSourcesBySourceTool(deps.DB, postgreSQLToolCacheTTL),
		NewGetCollectionsTool(deps.DB, postgreSQLToolCacheTTL),
		NewGetContentUnitTool(deps.DB, postgreSQLToolCacheTTL),
		NewGetContentUnitsByCollectionTool(deps.DB, postgreSQLToolCacheTTL),
		elasticsearchTool,
	}
	if cfg := deps.SemanticSearch; cfg != nil {
		embeddings := deps.Embeddings
		if embeddings == nil {
			embeddings = integration.NewEmbeddingClient(cfg.EmbeddingURL, cfg.EmbeddingAPIKey, cfg.EmbeddingModel, cfg.Timeout)
		}
		tools = append(tools, NewSemanticSearchTool(
			embeddings,
			integration.NewQdrantClient(cfg.QdrantURL, cfg.QdrantAPIKey, cfg.Timeout),
			deps.DB,
			cfg.Collection,
		))
	}
	return llm.NewReasoningToolManager(tools...)
}

// PublicArchiveToolsDeps are the dependencies of the public archive tools served to external agents (MCP).
type PublicArchiveToolsDeps struct {
	DB                  *sql.DB
	NewSearchEngine     ArchiveSearchEngineFactory
	TimeoutForHighlight time.Duration
	// SiteURL is the base of object page links; empty means DefaultSiteURL.
	SiteURL string
	// SemanticSearch is optional: nil ([vector] disabled) leaves semantic_search out.
	SemanticSearch *llm.SemanticSearchConfig
	// Embeddings is the embeddings client for SemanticSearch; built from its config when nil.
	Embeddings *integration.EmbeddingClient
	// Documents serves texts (doc2html) for the reading tools; nil leaves them out.
	Documents ArchiveDocuments
	// LessonMarkup is archive-stt for chapters, speakers, times and annotations; nil reads texts without them.
	LessonMarkup ArchiveLessonMarkup
}

// NewPublicArchiveTools builds the read-only tools for external agents. They need no LLM: no paid reader model.
func NewPublicArchiveTools(deps PublicArchiveToolsDeps) ([]llm.ReasoningTool, error) {
	if deps.DB == nil {
		return nil, fmt.Errorf("public archive tools: db is nil")
	}
	if deps.NewSearchEngine == nil {
		return nil, fmt.Errorf("public archive tools: search engine factory is nil")
	}
	links := SiteLinks{BaseURL: deps.SiteURL}
	tools := []llm.ReasoningTool{
		NewArchiveSearchTool(deps.DB, deps.NewSearchEngine, deps.TimeoutForHighlight, links),
	}
	search := tools[0]
	var semantic llm.ReasoningTool
	var embedder llm.TextEmbedder
	if deps.SemanticSearch != nil {
		tool := newPublicSemanticSearch(deps.SemanticSearch, deps.Embeddings, deps.DB, links)
		semantic, embedder = tool, tool.core.embedder
		tools = append(tools, tool)
	}
	// gather merges search and semantic_search; listed first, as the start of research.
	gather := NewArchiveGatherTool(deps.DB, search, semantic, embedder)
	units := NewArchiveUnitsTool(deps.DB, links)
	tools = append([]llm.ReasoningTool{gather}, tools...)
	tools = append(tools, units)
	if deps.Documents != nil {
		tools = append(tools, ArchiveReadingTools(deps.DB, deps.Documents, deps.LessonMarkup, links)...)
		tools = append(tools, NewArchiveLineupTool(deps.DB, deps.Documents, links, gather, units, embedder))
	}
	return tools, nil
}
