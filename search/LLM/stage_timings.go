package llm

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// StageTimings collects how long the stages of one tool call took (Elasticsearch, embeddings, SQL, ...), for the
// call's log line. Tools record into the context; without timings in the context recording does nothing.
type StageTimings struct {
	mu      sync.Mutex
	entries []stageTiming
}

type stageTiming struct {
	name  string
	count int
	total time.Duration
	max   time.Duration
}

type stageTimingsKey struct{}

// WithStageTimings returns a context that collects stage timings, and the collector.
func WithStageTimings(ctx context.Context) (context.Context, *StageTimings) {
	timings := &StageTimings{}
	return context.WithValue(ctx, stageTimingsKey{}, timings), timings
}

// RecordStage adds one run of a stage. Stages run in parallel (the searches of gather) are summed under one name.
func RecordStage(ctx context.Context, name string, duration time.Duration) {
	if ctx == nil {
		return
	}
	timings, _ := ctx.Value(stageTimingsKey{}).(*StageTimings)
	if timings == nil {
		return
	}
	timings.mu.Lock()
	defer timings.mu.Unlock()
	for i := range timings.entries {
		if timings.entries[i].name == name {
			timings.entries[i].count++
			timings.entries[i].total += duration
			if duration > timings.entries[i].max {
				timings.entries[i].max = duration
			}
			return
		}
	}
	timings.entries = append(timings.entries, stageTiming{name: name, count: 1, total: duration, max: duration})
}

// StageSince records the time since started; use as defer llm.StageSince(ctx, "name", time.Now()).
func StageSince(ctx context.Context, name string, started time.Time) {
	RecordStage(ctx, name, time.Since(started))
}

// String formats the stages in the order they first finished: name=12ms, or name=3x/max 40ms/sum 90ms for a stage
// run several times.
func (t *StageTimings) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	parts := make([]string, 0, len(t.entries))
	for _, e := range t.entries {
		if e.count == 1 {
			parts = append(parts, fmt.Sprintf("%s=%s", e.name, e.total.Round(time.Millisecond)))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%dx/max %s/sum %s", e.name, e.count, e.max.Round(time.Millisecond), e.total.Round(time.Millisecond)))
	}
	return strings.Join(parts, " ")
}
