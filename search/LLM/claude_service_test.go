package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestClaudeReasoningCachesSystemToolsAndHistoryAcrossIterations(t *testing.T) {
	sessions := NewChatReasoningSessionStore(time.Minute)
	defer sessions.Close()
	service := NewClaudeServiceWithOptions("test-token", nil, sessions, "https://claude.test")
	requests := []ClaudeMessageRequest{}
	service.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var request ClaudeMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		requests = append(requests, request)
		if request.CacheControl == nil || request.CacheControl.Type != "ephemeral" {
			t.Fatalf("expected automatic conversation caching on every iteration: %#v", request.CacheControl)
		}
		if len(request.System) != 1 || request.System[0].Type != "text" || request.System[0].CacheControl == nil || request.System[0].CacheControl.Type != "ephemeral" {
			t.Fatalf("expected cacheable system text block, got %#v", request.System)
		}
		if !strings.Contains(request.System[0].Text, "Stable instructions") {
			t.Fatal("system instructions were lost")
		}
		for _, message := range request.Messages {
			for _, block := range message.Content {
				if block.CacheControl != nil {
					t.Fatalf("automatic caching must not mutate conversation blocks: %#v", block)
				}
			}
		}
		usage := &ClaudeUsage{InputTokens: 10, OutputTokens: 5}
		content := []ClaudeContentBlock{{Type: "text", Text: `{"answer":"done"}`}}
		if len(requests) <= 2 {
			if len(request.Tools) != 2 || request.Tools[0].CacheControl != nil || request.Tools[1].CacheControl == nil || request.Tools[1].CacheControl.Type != "ephemeral" {
				t.Fatalf("expected breakpoint only on last tool: %#v", request.Tools)
			}
			content = []ClaudeContentBlock{{Type: "tool_use", ID: "call-lookup", Name: "lookup", Input: json.RawMessage(`{}`)}}
			if len(requests) == 1 {
				usage.CacheCreationInputTokens = 100
			} else {
				usage.CacheReadInputTokens = 100
				if !reflect.DeepEqual(request.System, requests[0].System) || !reflect.DeepEqual(request.Tools, requests[0].Tools) {
					t.Fatal("tool/system cache prefix changed between iterations")
				}
				if len(request.Messages) != 3 {
					t.Fatalf("expected user, assistant tool call, and tool result; got %d messages", len(request.Messages))
				}
			}
		} else if len(request.Tools) != 0 {
			t.Fatal("final iteration must still disable tools")
		}
		body := mustJSON(t, ClaudeMessageResponse{Content: content, Usage: usage})
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	schema := `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`
	output := struct {
		ReasoningSearchResponse `json:"-"`
		Answer                  string `json:"answer"`
	}{}
	_, err := service.GetReasoningStructuredOutputWithToolsForSession(context.Background(), nil, nil, schema, "claude-test-model", nil,
		[]LLMBotMessage{{Role: "system", Content: "Stable instructions"}, {Role: "user", Content: "Variable query"}},
		[]ToolCall{
			{Type: "function", Function: map[string]interface{}{"name": "lookup"}},
			{Type: "function", Function: map[string]interface{}{"name": "other_lookup"}},
		},
		map[string]ToolHandler{"lookup": func(context.Context, json.RawMessage) (string, error) { return `{"hits":[]}`, nil }},
		nil, nil, nil, nil, true, 3, &output)
	if err != nil {
		t.Fatal(err)
	}
	if output.Answer != "done" || len(requests) != 3 {
		t.Fatalf("unexpected final answer or iteration count: answer=%q requests=%d", output.Answer, len(requests))
	}
	if output.Debug == nil || output.Debug.CacheWriteTokens != 100 || output.Debug.CachedInputTokens != 100 || output.Debug.UncachedInputTokens != 30 || output.Debug.TotalTokens != 245 {
		t.Fatalf("cache usage was not preserved in final debug output: %#v", output.Debug)
	}
}

func TestClaudeStructuredOutputCachesSystemPrefix(t *testing.T) {
	service := NewClaudeServiceWithOptions("test-token", nil, nil, "https://claude.test")
	service.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var request ClaudeMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if len(request.System) != 1 || request.System[0].CacheControl == nil || request.System[0].CacheControl.Type != "ephemeral" {
			t.Fatalf("expected system cache breakpoint: %#v", request.System)
		}
		if request.CacheControl != nil {
			t.Fatal("one-shot calls must retain prefix-only caching")
		}
		if len(request.Tools) != 0 || len(request.Messages) != 1 || request.Messages[0].Content[0].Text != "Variable query" || request.Messages[0].Content[0].CacheControl != nil {
			t.Fatalf("expected uncached user query following system prefix: %#v", request)
		}
		body := mustJSON(t, ClaudeMessageResponse{Content: []ClaudeContentBlock{{Type: "text", Text: `{"answer":"done"}`}}})
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	output := struct {
		Answer string `json:"answer"`
	}{}
	err := service.GetStructuredOutput(context.Background(), `{"required":["answer"]}`, "claude-test-model", nil,
		[]LLMBotMessage{{Role: "system", Content: "Stable instructions"}, {Role: "user", Content: "Variable query"}}, nil, nil, &output)
	if err != nil || output.Answer != "done" {
		t.Fatalf("unexpected structured output: answer=%q err=%v", output.Answer, err)
	}
}

func TestClaudeReasoningSessionFailureProgress(t *testing.T) {
	for _, tc := range []struct {
		name          string
		content       string
		expireSession bool
		wantError     bool
	}{
		{name: "invalid JSON", content: `not JSON`, wantError: true},
		{name: "missing required field", content: `{}`, wantError: true},
		{name: "decoding error", content: `{"answer":123}`, wantError: true},
		{name: "session update error", content: `{"answer":"done"}`, expireSession: true, wantError: true},
		{name: "success", content: `{"answer":"done"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := NewChatReasoningSessionStore(time.Minute)
			defer sessions.Close()
			progress := NewReasoningProgressStore(time.Minute)
			defer progress.Close()
			progressID := "workflow-session"
			progress.Reserve(progressID)
			sessionID, err := sessions.CreateReserved("claude-test-model", "")
			if err != nil {
				t.Fatal(err)
			}
			service := NewClaudeServiceWithOptions("test-token", nil, sessions, "https://claude.test")
			service.progress = progress
			requests := 0
			service.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				content := []ClaudeContentBlock{{Type: "text", Text: tc.content}}
				if requests == 1 {
					content = []ClaudeContentBlock{{Type: "tool_use", ID: "call-lookup", Name: "lookup", Input: json.RawMessage(`{}`)}}
				} else if tc.expireSession {
					sessions.mu.Lock()
					sessions.sessions[sessionID].ExpiresAt = time.Now().Add(-time.Second)
					sessions.mu.Unlock()
				}
				body := mustJSON(t, ClaudeMessageResponse{Content: content})
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
			})}
			output := struct {
				Answer string `json:"answer"`
			}{}
			_, err = service.GetReasoningStructuredOutputWithToolsForSession(context.Background(), &sessionID, &progressID,
				`{"type":"object","required":["answer"]}`, "claude-test-model", nil,
				[]LLMBotMessage{{Role: "system", Content: "Use archive tools"}, {Role: "user", Content: "Search the archive"}},
				[]ToolCall{{Type: "function", Function: map[string]interface{}{"name": "lookup"}}},
				map[string]ToolHandler{"lookup": func(context.Context, json.RawMessage) (string, error) { return `{}`, nil }},
				nil, nil, nil, nil, false, 2, &output)
			if (err != nil) != tc.wantError {
				t.Fatalf("unexpected error: %v", err)
			}
			status, err := progress.Get(progressID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError {
				if status.State != ReasoningProgressStateFailed || !status.Done || status.Error != ReasoningProgressFailureMessage {
					t.Fatalf("expected generic terminal failure, got %#v", status)
				}
			} else if status.State == ReasoningProgressStateFailed || status.Done || output.Answer != "done" {
				t.Fatalf("successful provider call must not mark progress failed or complete: %#v", status)
			}
		})
	}
}

func TestClaudeStructuredOutputUsesNativeFormatForSupportedModels(t *testing.T) {
	service := NewClaudeServiceWithOptions("test-token", nil, nil, "https://claude.test")
	var request ClaudeMessageRequest
	service.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		request = ClaudeMessageRequest{}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		body, _ := json.Marshal(ClaudeMessageResponse{Content: []ClaudeContentBlock{{Type: "text", Text: `{"results":[]}`}}, Usage: &ClaudeUsage{InputTokens: 1, OutputTokens: 1}})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	schema := ReasoningSearchRapidClassificationResponseJSONSchema
	var output struct {
		Results []json.RawMessage `json:"results"`
	}

	if err := service.GetStructuredOutput(context.Background(), schema, "claude-haiku-5-5", nil, []LLMBotMessage{{Role: "system", Content: "Classify."}, {Role: "user", Content: "q"}}, nil, nil, &output); err != nil {
		t.Fatal(err)
	}
	if request.OutputConfig == nil || request.OutputConfig.Format == nil || request.OutputConfig.Format.Type != "json_schema" || request.OutputConfig.Effort != "" {
		t.Fatalf("expected native json_schema format without effort, got %#v", request.OutputConfig)
	}
	if !strings.Contains(request.System[0].Text, "JSON Schema") {
		t.Fatal("prompt instruction should stay as a fallback description")
	}

	effort := "low"
	if err := service.GetStructuredOutput(context.Background(), schema, "claude-haiku-5-5", nil, []LLMBotMessage{{Role: "system", Content: "Classify."}, {Role: "user", Content: "q"}}, nil, &effort, &output); err != nil {
		t.Fatal(err)
	}
	if request.OutputConfig == nil || request.OutputConfig.Effort != "low" || request.OutputConfig.Format == nil {
		t.Fatalf("expected effort and format together, got %#v", request.OutputConfig)
	}

	if err := service.GetStructuredOutput(context.Background(), schema, "claude-3-5-haiku-latest", nil, []LLMBotMessage{{Role: "system", Content: "Classify."}, {Role: "user", Content: "q"}}, nil, nil, &output); err != nil {
		t.Fatal(err)
	}
	if request.OutputConfig != nil {
		t.Fatalf("unsupported model must not get output_config.format: %#v", request.OutputConfig)
	}
}

func TestClaudeStructuredOutputSchemaIsStrict(t *testing.T) {
	planning, ok := claudeStructuredOutputSchema(GenerateReasoningSearchPlanningResponseJSONSchema(nil))
	if !ok || strings.Contains(string(planning), "maxItems") {
		t.Fatalf("planning schema should be strict without maxItems: ok=%v %s", ok, planning)
	}
	for name, schema := range map[string]string{
		"gather":         ReasoningSearchRapidGatherResponseJSONSchema,
		"classification": ReasoningSearchRapidClassificationResponseJSONSchema,
		"finalizer":      ReasoningSearchRapidFinalizerResponseJSONSchema,
		"verification":   GenerateReasoningSearchVerificationResponseJSONSchema(),
	} {
		if _, ok := claudeStructuredOutputSchema(schema); !ok {
			t.Errorf("%s schema should convert to a strict schema", name)
		}
	}
	if response, err := GenerateReasoningSearchResponseJSONSchemaForLanguage("English"); err != nil {
		t.Fatal(err)
	} else if strict, ok := claudeStructuredOutputSchema(response); ok && strings.Contains(string(strict), `"additionalProperties":true`) {
		t.Fatalf("strict response schema must not keep open objects: %s", strict)
	}

	added, ok := claudeStructuredOutputSchema(`{"type":"object","properties":{"a":{"type":"string","maxLength":5}},"required":["a"]}`)
	if !ok || !strings.Contains(string(added), `"additionalProperties":false`) || strings.Contains(string(added), "maxLength") {
		t.Fatalf("expected additionalProperties false added and maxLength removed: %s", added)
	}
	for _, schema := range []string{
		`{"type":"object"}`,
		`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true}`,
		`{"type":"object","properties":{"a":{"oneOf":[{"type":"string"},{"type":"integer"}]}}}`,
		`{"type":"object","properties":{"a":{"$ref":"#/$defs/x"}}}`,
	} {
		if _, ok := claudeStructuredOutputSchema(schema); ok {
			t.Errorf("schema should fall back to prompt instruction: %s", schema)
		}
	}
}

func TestInvalidStructuredOutputIsMarkedForRetry(t *testing.T) {
	var output map[string]interface{}
	for _, content := range []string{"```json\n{\"results\":[]}\n```", `{"reason":"שיעור מהרב"ש"}`} {
		err := unmarshalLLMJSONContent(content, &output)
		if !IsInvalidStructuredOutput(err) {
			t.Fatalf("expected invalid structured output for %q, got %v", content, err)
		}
	}
	if err := validateJSONRequiredTopLevelFields(`{}`, ReasoningSearchRapidClassificationResponseJSONSchema); !IsInvalidStructuredOutput(err) {
		t.Fatalf("missing required field should be retryable, got %v", err)
	}
}

func TestClaudeStructuredOutputSchemaKeepsPropertyOrder(t *testing.T) {
	schema, ok := claudeStructuredOutputSchema(ReasoningSearchRapidClassificationResponseJSONSchema)
	if !ok {
		t.Fatal("classifier schema must be strict")
	}
	text := string(schema)
	if !(strings.Index(text, `"mdb_uid"`) < strings.Index(text, `"relevance"`) && strings.Index(text, `"relevance"`) < strings.Index(text, `"reason"`)) {
		t.Fatalf("property order changed: %s", text)
	}
}
