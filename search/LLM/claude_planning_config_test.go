package llm

import (
	"testing"

	"github.com/spf13/viper"
)

func TestClaudePlanningMaxTokensDefaultLeavesRoomForThinking(t *testing.T) {
	keys := []string{"claude.reasoning-search-planning-model", "claude.reasoning-search-model",
		"claude.reasoning-search-planning-effort", "claude.reasoning-search-planning-max-output-tokens"}
	for _, key := range keys {
		viper.Set(key, nil)
	}
	t.Cleanup(func() {
		for _, key := range keys {
			viper.Set(key, nil)
		}
	})
	viper.Set("claude.reasoning-search-model", "claude-haiku-5-5")

	cfg, err := reasoningSearchPlanningConfigFromProvider(ProviderClaude, "high")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTokens != defaultClaudeReasoningSearchPlanningMaxTokens {
		t.Fatalf("default planning max tokens = %d, want %d", cfg.MaxTokens, defaultClaudeReasoningSearchPlanningMaxTokens)
	}

	viper.Set("claude.reasoning-search-planning-max-output-tokens", 3000)
	cfg, err = reasoningSearchPlanningConfigFromProvider(ProviderClaude, "high")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTokens != 3000 {
		t.Fatalf("configured planning max tokens = %d, want 3000", cfg.MaxTokens)
	}
}
