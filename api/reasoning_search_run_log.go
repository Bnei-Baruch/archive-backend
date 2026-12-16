package api

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	log "github.com/Sirupsen/logrus"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	reasoningSearchRunLogPrefix         = "Reasoning Search run log: "
	reasoningSearchRunLogMaxResults     = 30
	reasoningSearchRunLogMaxTitleRunes  = 150
	reasoningSearchRunLogMaxSummaryRune = 500
)

// reasoningSearchRunLog is one log line per finished run: what the user asked and what they got back. It is
// written for offline analysis of queries and results (grep the prefix in the server logs / Loki).
// Client IP and other personal data are intentionally left out.
type reasoningSearchRunLog struct {
	SessionID          string                        `json:"session_id"`
	Source             string                        `json:"source"` // run, cache
	Query              string                        `json:"query"`
	UILanguage         string                        `json:"ui_language,omitempty"`
	Rapid              bool                          `json:"rapid"`
	Followup           bool                          `json:"followup"`
	FollowupsUsed      int                           `json:"followups_used,omitempty"`
	Outcome            string                        `json:"outcome"` // completed, failed, canceled, timeout
	DurationMS         int64                         `json:"duration_ms"`
	FinalizedFromDraft bool                          `json:"finalized_from_draft,omitempty"`
	NoResults          bool                          `json:"no_results,omitempty"`
	Iterations         int                           `json:"iterations,omitempty"`
	UsedTools          []string                      `json:"used_tools,omitempty"`
	UsedTokens         int                           `json:"used_tokens,omitempty"`
	EstimatedCostUSD   float64                       `json:"estimated_cost_usd,omitempty"`
	ResultsCount       int                           `json:"results_count"`
	Results            []reasoningSearchRunLogResult `json:"results,omitempty"`
	Summary            string                        `json:"summary,omitempty"`
}

type reasoningSearchRunLogResult struct {
	MDBUID      string `json:"mdb_uid"`
	ContentType string `json:"content_type,omitempty"`
	ResultType  string `json:"result_type,omitempty"`
	Relevance   string `json:"relevance,omitempty"`
	Title       string `json:"title,omitempty"`
}

// logReasoningSearchRun logs the outcome of a run from the stored response snapshot. It never fails the run.
func logReasoningSearchRun(runtime *llm.Runtime, r ReasoningSearchRequest, sessionID string, source string, started time.Time, runErr error) {
	entry := reasoningSearchRunLog{
		SessionID:  sessionID,
		Source:     source,
		Query:      r.Query,
		UILanguage: r.UILanguage,
		Rapid:      r.IsRapid,
		Followup:   r.SessionID != nil,
		Outcome:    reasoningSearchRunOutcome(runErr),
		DurationMS: time.Since(started).Milliseconds(),
	}
	if runtime != nil && runtime.Workflow != nil {
		if session, err := runtime.Workflow.Get(sessionID); err == nil {
			entry.Rapid = session.Rapid
			entry.FinalizedFromDraft = session.FinalizedFromDraft
			if entry.FinalizedFromDraft {
				entry.Outcome = llm.ReasoningProgressStateCompleted
			}
			if len(session.ResponseSnapshotJSON) != 0 {
				var response llm.ReasoningSearchResponse
				if err := json.Unmarshal(session.ResponseSnapshotJSON, &response); err == nil {
					fillReasoningSearchRunLog(&entry, &response)
				}
			}
		}
	}
	line, err := json.Marshal(entry)
	if err != nil {
		log.Warnf("Reasoning Search run log marshal failed session=%s: %v", sessionID, err)
		return
	}
	log.Info(reasoningSearchRunLogPrefix + string(line))
}

func fillReasoningSearchRunLog(entry *reasoningSearchRunLog, response *llm.ReasoningSearchResponse) {
	entry.NoResults = response.NoResults
	entry.FollowupsUsed = response.FollowupsUsed
	entry.Iterations = response.ReasoningIterations
	entry.UsedTools = response.UsedTools
	entry.UsedTokens = response.UsedTokens
	if response.Debug != nil {
		entry.EstimatedCostUSD = response.Debug.EstimatedCostUSD
	}
	if response.Summary != nil {
		entry.Summary = truncateReasoningSearchRunLogText(*response.Summary, reasoningSearchRunLogMaxSummaryRune)
	}
	entry.ResultsCount = len(response.Results)
	for i, result := range response.Results {
		if i >= reasoningSearchRunLogMaxResults {
			break
		}
		entry.Results = append(entry.Results, reasoningSearchRunLogResult{
			MDBUID:      result.MDBUID,
			ContentType: result.ContentType,
			ResultType:  result.ResultType,
			Relevance:   result.Relevance,
			Title:       truncateReasoningSearchRunLogText(result.Title, reasoningSearchRunLogMaxTitleRunes),
		})
	}
}

func reasoningSearchRunOutcome(err error) string {
	switch {
	case err == nil:
		return llm.ReasoningProgressStateCompleted
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case isReasoningSearchCancellation(err):
		return llm.ReasoningProgressStateCanceled
	default:
		return llm.ReasoningProgressStateFailed
	}
}

func truncateReasoningSearchRunLogText(value string, maxRunes int) string {
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxRunes]) + "…"
}
