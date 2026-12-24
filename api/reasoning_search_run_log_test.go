package api

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	log "github.com/Sirupsen/logrus"
	"github.com/stretchr/testify/require"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func captureReasoningSearchRunLog(t *testing.T, write func()) reasoningSearchRunLog {
	t.Helper()
	var buffer bytes.Buffer
	log.SetOutput(&buffer)
	defer log.SetOutput(os.Stderr)
	write()
	output := buffer.String()
	start := strings.Index(output, reasoningSearchRunLogPrefix)
	require.GreaterOrEqual(t, start, 0, "no run log in %q", output)
	// logrus text format quotes the message; unquote it before parsing the JSON payload.
	message := output[start:]
	if end := strings.Index(message, "\n"); end >= 0 {
		message = message[:end]
	}
	message = strings.TrimSuffix(strings.TrimSpace(message), `"`)
	message = strings.ReplaceAll(message, `\"`, `"`)
	var entry reasoningSearchRunLog
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(message, reasoningSearchRunLogPrefix)), &entry), message)
	return entry
}

func TestReasoningSearchRunLogRecordsQueryAndResults(t *testing.T) {
	workflow := llm.NewReasoningWorkflowSessionStore(time.Minute)
	defer workflow.Close()
	id, err := workflow.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{})
	require.NoError(t, err)
	require.NoError(t, workflow.SetRapid(id, true))
	results := []llm.ReasoningSearchResult{{MDBUID: "u1", ContentType: "LESSON_PART", ResultType: "units", Relevance: "highly_relevant", Title: strings.Repeat("т", 400)}}
	for i := 0; i < reasoningSearchRunLogMaxResults+5; i++ {
		results = append(results, llm.ReasoningSearchResult{MDBUID: "x"})
	}
	response := llm.ReasoningSearchResponse{Query: "что такое ло лишма", UsedTokens: 1234, ReasoningIterations: 2, UsedTools: []string{"semantic_search"}, Results: results}
	require.NoError(t, workflow.SetResponseSnapshot(id, &response))

	entry := captureReasoningSearchRunLog(t, func() {
		logReasoningSearchRun(&llm.Runtime{Workflow: workflow}, ReasoningSearchRequest{Query: "что такое ло лишма", UILanguage: "ru"}, id, "run", time.Now(), nil)
	})

	require.Equal(t, id, entry.SessionID)
	require.Equal(t, "что такое ло лишма", entry.Query)
	require.Equal(t, "ru", entry.UILanguage)
	require.True(t, entry.Rapid)
	require.False(t, entry.Followup)
	require.Equal(t, llm.ReasoningProgressStateCompleted, entry.Outcome)
	require.Equal(t, 1234, entry.UsedTokens)
	require.Equal(t, []string{"semantic_search"}, entry.UsedTools)
	require.Equal(t, len(results), entry.ResultsCount)
	require.Len(t, entry.Results, reasoningSearchRunLogMaxResults)
	require.Equal(t, "u1", entry.Results[0].MDBUID)
	require.Equal(t, "highly_relevant", entry.Results[0].Relevance)
	require.Equal(t, reasoningSearchRunLogMaxTitleRunes+1, len([]rune(entry.Results[0].Title)))
}

func TestReasoningSearchRunLogRecordsFailureWithoutSnapshot(t *testing.T) {
	workflow := llm.NewReasoningWorkflowSessionStore(time.Minute)
	defer workflow.Close()
	id, err := workflow.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{})
	require.NoError(t, err)
	sessionID := "previous"

	entry := captureReasoningSearchRunLog(t, func() {
		logReasoningSearchRun(&llm.Runtime{Workflow: workflow}, ReasoningSearchRequest{Query: "q", SessionID: &sessionID}, id, "run", time.Now(), context.DeadlineExceeded)
	})

	require.Equal(t, "timeout", entry.Outcome)
	require.True(t, entry.Followup)
	require.Zero(t, entry.ResultsCount)
	require.Empty(t, entry.Results)
}
