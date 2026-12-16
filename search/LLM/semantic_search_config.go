package llm

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/viper"
)

const (
	defaultSemanticSearchEmbeddingModel = "bge-m3"
	defaultSemanticSearchTimeout        = 10 * time.Second
)

// SemanticSearchConfig configures the semantic_search reasoning tool: an OpenAI-compatible embeddings endpoint
// and a Qdrant query endpoint (Qdrant itself or the read-only ai-trns proxy). See docs/semantic-search-tool.md.
type SemanticSearchConfig struct {
	EmbeddingURL    string
	EmbeddingAPIKey string
	EmbeddingModel  string
	QdrantURL       string
	QdrantAPIKey    string
	Collection      string
	Timeout         time.Duration
	// RapidSemanticSort: also use the embeddings endpoint to order rapid results inside a classifier label
	// (vector.rapid-semantic-sort, default true).
	RapidSemanticSort bool
}

// SemanticSearchConfigFromConfig returns nil when [vector] is not enabled, so no clients are built and no
// credentials are required.
func SemanticSearchConfigFromConfig() (*SemanticSearchConfig, error) {
	if !viper.GetBool("vector.enabled") {
		return nil, nil
	}
	cfg := &SemanticSearchConfig{
		EmbeddingURL:      strings.TrimSpace(viper.GetString("vector.embedding-url")),
		EmbeddingAPIKey:   strings.TrimSpace(viper.GetString("vector.embedding-api-key")),
		EmbeddingModel:    strings.TrimSpace(viper.GetString("vector.embedding-model")),
		QdrantURL:         strings.TrimSpace(viper.GetString("vector.qdrant-url")),
		QdrantAPIKey:      strings.TrimSpace(viper.GetString("vector.qdrant-api-key")),
		Collection:        strings.TrimSpace(viper.GetString("vector.collection")),
		Timeout:           viper.GetDuration("vector.timeout"),
		RapidSemanticSort: true,
	}
	if viper.IsSet("vector.rapid-semantic-sort") {
		cfg.RapidSemanticSort = viper.GetBool("vector.rapid-semantic-sort")
	}
	if cfg.EmbeddingModel == "" {
		cfg.EmbeddingModel = defaultSemanticSearchEmbeddingModel
	}
	if cfg.QdrantAPIKey == "" {
		// Through the ai-trns API one service key serves both endpoints.
		cfg.QdrantAPIKey = cfg.EmbeddingAPIKey
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultSemanticSearchTimeout
	}
	if err := validateSemanticSearchURL("vector.embedding-url", cfg.EmbeddingURL); err != nil {
		return nil, err
	}
	if err := validateSemanticSearchURL("vector.qdrant-url", cfg.QdrantURL); err != nil {
		return nil, err
	}
	if cfg.Collection == "" {
		return nil, fmt.Errorf("vector.collection is required when vector.enabled=true")
	}
	return cfg, nil
}

func validateSemanticSearchURL(key string, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required when vector.enabled=true", key)
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s must be an http(s) URL, got %q", key, value)
	}
	return nil
}
