package llm

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func setSemanticSearchTestConfig(t *testing.T, values map[string]interface{}) {
	t.Helper()
	keys := []string{"vector.enabled", "vector.embedding-url", "vector.embedding-api-key", "vector.embedding-model",
		"vector.qdrant-url", "vector.qdrant-api-key", "vector.collection", "vector.timeout"}
	for _, key := range keys {
		viper.Set(key, nil)
	}
	for key, value := range values {
		viper.Set(key, value)
	}
	t.Cleanup(func() {
		for _, key := range keys {
			viper.Set(key, nil)
		}
	})
}

func TestSemanticSearchConfigDisabledNeedsNothing(t *testing.T) {
	setSemanticSearchTestConfig(t, map[string]interface{}{"vector.enabled": false})
	cfg, err := SemanticSearchConfigFromConfig()
	if err != nil || cfg != nil {
		t.Fatalf("expected nil config without error, got %+v, %v", cfg, err)
	}
}

func TestSemanticSearchConfigDefaultsAndSharedKey(t *testing.T) {
	setSemanticSearchTestConfig(t, map[string]interface{}{
		"vector.enabled":           true,
		"vector.embedding-url":     "https://example.org/ai-trns/v1",
		"vector.embedding-api-key": "k",
		"vector.qdrant-url":        "https://example.org/ai-trns/qdrant",
		"vector.collection":        "archive_chunks",
	})
	cfg, err := SemanticSearchConfigFromConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EmbeddingModel != "bge-m3" || cfg.QdrantAPIKey != "k" || cfg.Timeout != 10*time.Second {
		t.Fatalf("unexpected defaults %+v", cfg)
	}
}

func TestSemanticSearchConfigValidation(t *testing.T) {
	base := map[string]interface{}{
		"vector.enabled":       true,
		"vector.embedding-url": "https://example.org/v1",
		"vector.qdrant-url":    "http://qdrant:6333",
		"vector.collection":    "c",
	}
	for name, tc := range map[string]struct {
		key, value, want string
	}{
		"missing embedding url": {"vector.embedding-url", "", "vector.embedding-url is required"},
		"bad qdrant url":        {"vector.qdrant-url", "qdrant:6333", "vector.qdrant-url must be an http(s) URL"},
		"missing collection":    {"vector.collection", "", "vector.collection is required"},
	} {
		t.Run(name, func(t *testing.T) {
			values := map[string]interface{}{}
			for k, v := range base {
				values[k] = v
			}
			values[tc.key] = tc.value
			setSemanticSearchTestConfig(t, values)
			_, err := SemanticSearchConfigFromConfig()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}
