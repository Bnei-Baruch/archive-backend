// Rapid classifier on a fixed gold pool: sends every query's pooled candidates through the same classifier call
// as rapid reasoning search (system prompt, JSON schema, batches of 20, one retry on invalid JSON, one re-ask
// for skipped candidates; provider/model/effort/tokens from config.toml [llm] and the provider section) and
// writes the labels to <run>/rank/rapid_labels.json for misc/search_gold/rank.py.
//
// It needs no ES or MDB: candidates are built from pool.json the way the pipeline builds them — site search hits
// carry their highlights as search_highlights, Qdrant hits carry their passage as semantic_search lookup evidence.
// Mirrors the unexported pieces of api/reasoning_search.go (candidate input, output language); keep in sync.
// Paid LLM calls (one classifier pass over the whole pool).
//
//	go run ./misc/search_gold/rapid misc/search_gold/data/runs/2026-12-16 [query_id,...]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/text/language/display"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	"github.com/Bnei-Baruch/archive-backend/utils"
)

const (
	batchSize = 20 // reasoningSearchRapidClassificationBatchSize
	attempts  = 2  // reasoningSearchRapidClassificationAttempts
)

type foundBy struct {
	Rank    int     `json:"rank"`
	Score   float64 `json:"score"`
	Passage string  `json:"passage"`
}

type poolCandidate struct {
	ResultType  string             `json:"result_type"`
	UID         string             `json:"uid"`
	Title       string             `json:"title"`
	ContentType string             `json:"content_type"`
	Language    string             `json:"language"`
	Date        string             `json:"date"`
	FoundBy     map[string]foundBy `json:"found_by"`
}

type poolQuery struct {
	Query struct {
		ID       string `json:"id"`
		Language string `json:"language"`
		Query    string `json:"query"`
	} `json:"query"`
	Candidates []poolCandidate `json:"candidates"`
}

// candidateInput mirrors api.reasoningSearchCandidateInput.
type candidateInput struct {
	MDBUID           string                              `json:"mdb_uid"`
	ResultType       string                              `json:"result_type"`
	Title            string                              `json:"title"`
	ContentType      string                              `json:"content_type"`
	Date             string                              `json:"date,omitempty"`
	OriginalLanguage string                              `json:"original_language,omitempty"`
	SearchHighlights []string                            `json:"search_highlights,omitempty"`
	IsGroupingResult bool                                `json:"is_grouping_result"`
	LookupEvidence   []llm.ReasoningSearchResultEvidence `json:"lookup_evidence,omitempty"`
}

type label struct {
	Relevance string `json:"relevance"`
	Reason    string `json:"reason,omitempty"`
	Returned  bool   `json:"returned"` // false: the classifier left it out, fallback not_relevant
}

func outputLanguageName(code string) string {
	if tag, ok := utils.MDB_TO_GO[code]; ok {
		return display.English.Tags().Name(tag)
	}
	return display.English.Tags().Name(utils.MDB_TO_GO[consts.DEFAULT_UI_LANGUAGE])
}

func buildInput(q poolQuery, c poolCandidate) candidateInput {
	in := candidateInput{MDBUID: c.UID, ResultType: c.ResultType, Title: c.Title, ContentType: c.ContentType,
		Date: c.Date, OriginalLanguage: c.Language}
	if in.ContentType == "" {
		in.ContentType = c.ResultType
	}
	if f, ok := c.FoundBy["site_search"]; ok && f.Passage != "" {
		for _, frag := range strings.Split(f.Passage, " … ") {
			if frag = strings.TrimSpace(frag); frag != "" {
				in.SearchHighlights = append(in.SearchHighlights, frag)
			}
		}
	}
	for _, s := range []string{"archive_chunks_v2", "archive_chunks_v1"} {
		if f, ok := c.FoundBy[s]; ok && f.Passage != "" {
			in.LookupEvidence = []llm.ReasoningSearchResultEvidence{{ToolName: "semantic_search",
				DocumentType: "content_unit", DocumentID: c.UID, Query: q.Query.Query, Content: f.Passage}}
			break
		}
	}
	return in
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: rapid <run_dir> [query_id,...]")
		os.Exit(2)
	}
	run := os.Args[1]
	only := map[string]bool{}
	if len(os.Args) > 2 {
		for _, id := range strings.Split(os.Args[2], ",") {
			only[id] = true
		}
	}
	utils.Must(utils.InitConfig("", ""))
	rc, err := llm.ReasoningSearchRapidConfigFromConfig()
	utils.Must(err)
	stage := rc.Classifier
	service, err := llm.NewServiceForProviderWithProgress(stage.Provider, nil)
	utils.Must(err)

	raw, err := os.ReadFile(filepath.Join(run, "pool.json"))
	utils.Must(err)
	var pool struct {
		Queries []poolQuery `json:"queries"`
	}
	utils.Must(json.Unmarshal(raw, &pool))

	outPath := filepath.Join(run, "rank", "rapid_labels.json")
	out := map[string]interface{}{}
	if b, err := os.ReadFile(outPath); err == nil {
		utils.Must(json.Unmarshal(b, &out))
	}
	labels, _ := out["labels"].(map[string]interface{})
	if labels == nil {
		labels = map[string]interface{}{}
	}
	usage, _ := out["usage"].(map[string]interface{})
	if usage == nil {
		usage = map[string]interface{}{}
	}

	for _, q := range pool.Queries {
		if (len(only) > 0 && !only[q.Query.ID]) || (len(only) == 0 && labels[q.Query.ID] != nil) {
			continue
		}
		system := llm.AppendReasoningSearchOutputLanguage(
			fmt.Sprintf(llm.ReasoningSearchRapidClassificationInstructionMask, llm.GeneralReasoningSearchBaseInstruction),
			outputLanguageName(q.Query.Language))
		qLabels := map[string]label{}
		var inTok, outTok, calls int
		var cost float64
		classify := func(cands []poolCandidate) []llm.ReasoningSearchRapidClassification {
			inputs := make([]candidateInput, 0, len(cands))
			for _, c := range cands {
				inputs = append(inputs, buildInput(q, c))
			}
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			utils.Must(enc.Encode(map[string]interface{}{"query": q.Query.Query, "results": inputs}))
			key := llm.BuildShardedPromptCacheKey(fmt.Sprintf("gold-rapid-classifier:m=%s:e=%s", stage.Model, stage.Effort), q.Query.ID)
			var resp struct {
				Results []llm.ReasoningSearchRapidClassification `json:"results"`
			}
			for attempt := 1; attempt <= attempts; attempt++ {
				resp.Results = nil
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				debug, err := service.GetStructuredOutputWithDebugInfo(ctx, llm.ReasoningSearchRapidClassificationResponseJSONSchema,
					stage.Model, &stage.MaxTokens, []llm.LLMBotMessage{{Role: "system", Content: system},
						{Role: "user", Content: strings.TrimSpace(buf.String())}}, &key, &stage.Effort, true, &resp)
				cancel()
				calls++
				if debug != nil {
					u := debug.MainModelUsage
					if u == nil {
						u = debug.UsageBreakdown()
					}
					if u != nil {
						inTok += u.InputTokens
						outTok += u.OutputTokens
						cost += u.EstimatedCostUSD
					}
				}
				if err == nil {
					break
				}
				if !llm.IsInvalidStructuredOutput(err) || attempt == attempts {
					fmt.Fprintf(os.Stderr, "%s: classifier error: %v\n", q.Query.ID, err)
					return nil
				}
			}
			return resp.Results
		}
		for start := 0; start < len(q.Candidates); start += batchSize {
			end := start + batchSize
			if end > len(q.Candidates) {
				end = len(q.Candidates)
			}
			batch := q.Candidates[start:end]
			byUID := map[string]poolCandidate{}
			for _, c := range batch {
				byUID[c.UID] = c
			}
			got := classify(batch)
			seen := map[string]bool{}
			for _, r := range got {
				seen[strings.TrimSpace(r.MDBUID)] = true
			}
			skipped := []poolCandidate{}
			for _, c := range batch {
				if !seen[c.UID] {
					skipped = append(skipped, c)
				}
			}
			if len(skipped) > 0 {
				got = append(got, classify(skipped)...)
			}
			for _, r := range got {
				uid := strings.TrimSpace(r.MDBUID)
				c, ok := byUID[uid]
				rel := strings.ToLower(strings.TrimSpace(r.Relevance))
				if !ok || rel == "" {
					continue
				}
				qLabels[c.ResultType+":"+uid] = label{Relevance: rel, Reason: r.Reason, Returned: true}
			}
			for _, c := range batch {
				if _, ok := qLabels[c.ResultType+":"+c.UID]; !ok {
					qLabels[c.ResultType+":"+c.UID] = label{Relevance: "not_relevant"}
				}
			}
		}
		labels[q.Query.ID] = qLabels
		usage[q.Query.ID] = map[string]interface{}{"calls": calls, "input_tokens": inTok, "output_tokens": outTok, "cost_usd": cost}
		fmt.Printf("%s: %d candidates, %d calls, in %d out %d tokens, $%.4f\n", q.Query.ID, len(q.Candidates), calls, inTok, outTok, cost)
		out["labels"], out["usage"] = labels, usage
		out["classifier"] = map[string]interface{}{"provider": stage.Provider, "model": stage.Model, "effort": stage.Effort,
			"max_tokens": stage.MaxTokens, "batch_size": batchSize}
		b, _ := json.MarshalIndent(out, "", " ")
		utils.Must(os.MkdirAll(filepath.Dir(outPath), 0o755))
		utils.Must(os.WriteFile(outPath, b, 0o644))
	}
}
