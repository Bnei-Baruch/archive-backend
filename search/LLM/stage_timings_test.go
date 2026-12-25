package llm

import (
	"context"
	"testing"
	"time"
)

func TestStageTimings(t *testing.T) {
	RecordStage(context.Background(), "ignored", time.Second) // no collector: no-op

	ctx, timings := WithStageTimings(context.Background())
	RecordStage(ctx, "search.es", 300*time.Millisecond)
	RecordStage(ctx, "semantic.embed", 200*time.Millisecond)
	RecordStage(ctx, "search.es", 500*time.Millisecond)

	want := "search.es=2x/max 500ms/sum 800ms semantic.embed=200ms"
	if got := timings.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	var empty *StageTimings
	if empty.String() != "" {
		t.Fatal("nil timings must format empty")
	}
}
