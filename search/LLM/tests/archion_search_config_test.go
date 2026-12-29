package tests

import (
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func TestArchionSearchConfigFromConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]interface{}
		want   *llm.ArchionSearchConfig
		err    string
	}{
		{name: "disabled", config: map[string]interface{}{"claude.archion-search-model": "claude-haiku-5-5"}},
		{
			name:   "defaults",
			config: map[string]interface{}{"llm.archion-search-enabled": true, "llm.provider": "claude", "claude.archion-search-model": "claude-haiku-5-5"},
			want:   &llm.ArchionSearchConfig{Provider: "claude", Model: "claude-haiku-5-5", MaxTokens: 16000, MaxIterations: 10, Timeout: 90 * time.Second},
		},
		{
			name: "everything-set",
			config: map[string]interface{}{
				"llm.archion-search-enabled": true, "llm.provider": "openai", "llm.archion-search-provider": " Claude ", "llm.archion-search-timeout": "45s",
				"claude.archion-search-model": "claude-haiku-5-5", "claude.archion-search-effort": "high",
				"claude.archion-search-max-output-tokens": 9000, "claude.archion-search-max-iterations": 5,
			},
			want: &llm.ArchionSearchConfig{Provider: "claude", Model: "claude-haiku-5-5", Effort: "high", MaxTokens: 9000, MaxIterations: 5, Timeout: 45 * time.Second},
		},
		{
			name:   "low-effort-where-it-is-required",
			config: map[string]interface{}{"llm.archion-search-enabled": true, "llm.provider": "zai", "zai.archion-search-model": "glm-5"},
			want:   &llm.ArchionSearchConfig{Provider: "zai", Model: "glm-5", Effort: "low", MaxTokens: 16000, MaxIterations: 10, Timeout: 90 * time.Second},
		},
		{
			name:   "no-model",
			config: map[string]interface{}{"llm.archion-search-enabled": true, "llm.provider": "claude"},
			err:    "claude.archion-search-model is empty",
		},
		{
			name:   "wrong-effort",
			config: map[string]interface{}{"llm.archion-search-enabled": true, "llm.provider": "claude", "claude.archion-search-model": "claude-haiku-5-5", "claude.archion-search-effort": "huge"},
			err:    `claude.archion-search-effort: unsupported Claude reasoning effort "huge"`,
		},
		{
			name:   "timeout-without-a-unit",
			config: map[string]interface{}{"llm.archion-search-enabled": true, "llm.provider": "claude", "claude.archion-search-model": "claude-haiku-5-5", "llm.archion-search-timeout": 90},
			err:    "llm.archion-search-timeout needs a unit",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(viper.Reset)
			for key, value := range tc.config {
				viper.Set(key, value)
			}
			config, err := llm.ArchionSearchConfigFromConfig()
			if tc.err != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, config)
		})
	}
}
