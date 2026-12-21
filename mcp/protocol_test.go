package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type fakeTool struct {
	name    string
	execute func(ctx context.Context, arguments json.RawMessage) (string, error)
}

func (t *fakeTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        t.name,
		Title:       "Fake " + t.name,
		Description: "fake " + t.name,
		Parameters:  map[string]interface{}{"type": "object", "properties": map[string]interface{}{}, "additionalProperties": false},
	}
}

func (t *fakeTool) UsageExplanation() string { return "" }

func (t *fakeTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	return t.execute(ctx, arguments)
}

func newTestServer(t *testing.T, opts Options, tools ...llm.ReasoningTool) *Server {
	t.Helper()
	opts.Info = ServerInfo{Name: "test", Version: "1.0"}
	opts.Tools = tools
	server, err := NewServer(opts)
	require.NoError(t, err)
	return server
}

func call(t *testing.T, server *Server, message string) map[string]interface{} {
	t.Helper()
	body := server.Handle(context.Background(), []byte(message))
	require.NotNil(t, body)
	var response map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &response))
	return response
}

func toolText(t *testing.T, response map[string]interface{}) (string, bool) {
	t.Helper()
	result := response["result"].(map[string]interface{})
	content := result["content"].([]interface{})
	require.Len(t, content, 1)
	item := content[0].(map[string]interface{})
	require.Equal(t, "text", item["type"])
	return item["text"].(string), result["isError"].(bool)
}

func TestInitializeNegotiatesVersion(t *testing.T) {
	server := newTestServer(t, Options{Instructions: "use the tools"})

	response := call(t, server, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`)
	result := response["result"].(map[string]interface{})
	require.Equal(t, "2025-03-26", result["protocolVersion"])
	require.Equal(t, "use the tools", result["instructions"])
	require.Equal(t, map[string]interface{}{"listChanged": false}, result["capabilities"].(map[string]interface{})["tools"])
	require.Equal(t, "test", result["serverInfo"].(map[string]interface{})["name"])

	response = call(t, server, `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	require.Equal(t, "a", response["id"])
	require.Equal(t, LatestProtocolVersion, response["result"].(map[string]interface{})["protocolVersion"])
}

func TestNotificationsGetNoResponse(t *testing.T) {
	server := newTestServer(t, Options{})
	require.Nil(t, server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	require.Nil(t, server.Handle(context.Background(), []byte(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`)))
}

func TestPingAndProtocolErrors(t *testing.T) {
	server := newTestServer(t, Options{})

	response := call(t, server, `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	require.Equal(t, float64(7), response["id"])
	require.Equal(t, map[string]interface{}{}, response["result"])

	cases := []struct {
		message string
		code    float64
	}{
		{`{oops`, CodeParseError},
		{`"text"`, CodeInvalidRequest},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, CodeInvalidRequest},
		{`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, CodeMethodNotFound},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"missing"}}`, CodeInvalidParams},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, CodeInvalidParams},
		{`[]`, CodeInvalidRequest},
	}
	for _, tc := range cases {
		response := call(t, server, tc.message)
		require.Nil(t, response["result"], tc.message)
		require.Equal(t, tc.code, response["error"].(map[string]interface{})["code"], tc.message)
	}
}

func TestBatchAnswersRequestsOnly(t *testing.T) {
	server := newTestServer(t, Options{})
	body := server.Handle(context.Background(), []byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"nope"}]`))
	var responses []map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &responses))
	require.Len(t, responses, 2)
	require.Equal(t, float64(1), responses[0]["id"])
	require.Equal(t, float64(CodeMethodNotFound), responses[1]["error"].(map[string]interface{})["code"])
}

func TestToolsListIsReadOnly(t *testing.T) {
	server := newTestServer(t, Options{}, &fakeTool{name: "b"}, &fakeTool{name: "a"})
	response := call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := response["result"].(map[string]interface{})["tools"].([]interface{})
	require.Len(t, tools, 2)
	first := tools[0].(map[string]interface{})
	require.Equal(t, "b", first["name"])
	require.Equal(t, "Fake b", first["title"])
	require.Equal(t, "fake b", first["description"])
	require.Equal(t, "object", first["inputSchema"].(map[string]interface{})["type"])
	require.Equal(t, true, first["annotations"].(map[string]interface{})["readOnlyHint"])
	annotations := first["annotations"].(map[string]interface{})
	require.Equal(t, false, annotations["destructiveHint"])
	require.Equal(t, false, annotations["openWorldHint"])
	require.Equal(t, "Fake b", annotations["title"])
}

func TestToolWithoutTitleIsRejected(t *testing.T) {
	_, err := NewServer(Options{Info: ServerInfo{Name: "x", Version: "1"}, Tools: []llm.ReasoningTool{&untitledTool{fakeTool{name: "a"}}}})
	require.Error(t, err)
}

type untitledTool struct{ fakeTool }

func (t *untitledTool) Definition() llm.ReasoningToolDefinition {
	definition := t.fakeTool.Definition()
	definition.Title = ""
	return definition
}

func TestDuplicateToolNamesAreRejected(t *testing.T) {
	_, err := NewServer(Options{Info: ServerInfo{Name: "x", Version: "1"}, Tools: []llm.ReasoningTool{&fakeTool{name: "a"}, &fakeTool{name: "a"}}})
	require.Error(t, err)
}

func TestToolCallOutcomes(t *testing.T) {
	var gotArguments string
	tools := []llm.ReasoningTool{
		&fakeTool{name: "ok", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			gotArguments = string(arguments)
			return `{"results":[1,2,3]}`, nil
		}},
		&fakeTool{name: "usage", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			return "", llm.NewRecoverableToolError("usage", "bad value", "fix it")
		}},
		&fakeTool{name: "broken", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			return "", errors.New("pq: password authentication failed for user mdb")
		}},
		&fakeTool{name: "panics", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			panic("boom")
		}},
		&fakeTool{name: "slow", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}},
	}
	server := newTestServer(t, Options{CallTimeout: 20 * time.Millisecond}, tools...)

	text, isError := toolText(t, call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ok"}}`))
	require.False(t, isError)
	require.Equal(t, `{"results":[1,2,3]}`, text)
	require.Equal(t, "{}", gotArguments)

	text, isError = toolText(t, call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"usage","arguments":{"x":1}}}`))
	require.True(t, isError)
	require.Contains(t, text, `"wrong_tool_usage"`)
	require.Contains(t, text, "fix it")

	for _, name := range []string{"broken", "panics"} {
		text, isError = toolText(t, call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`"}}`))
		require.True(t, isError)
		require.Contains(t, text, "tool_failed")
		require.NotContains(t, text, "password")
		require.NotContains(t, text, "boom")
	}

	text, isError = toolText(t, call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`))
	require.True(t, isError)
	require.Contains(t, text, "timeout")
}

func TestToolOutputIsCapped(t *testing.T) {
	items := make([]string, 200)
	for i := range items {
		items[i] = strings.Repeat("x", 100)
	}
	big, _ := json.Marshal(map[string]interface{}{"results": items})
	server := newTestServer(t, Options{MaxResultBytes: 2000}, &fakeTool{name: "big", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
		return string(big), nil
	}})
	text, isError := toolText(t, call(t, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"big"}}`))
	require.False(t, isError)
	require.LessOrEqual(t, len(text), 2000)
	require.Contains(t, text, "truncation_note")
}

func callAs(t *testing.T, server *Server, ip, message string) map[string]interface{} {
	t.Helper()
	body := server.Handle(WithClientIP(context.Background(), ip), []byte(message))
	var response map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &response))
	return response
}

func TestToolLimitCountsCallsPerClientIP(t *testing.T) {
	ok := func(ctx context.Context, arguments json.RawMessage) (string, error) { return "{}", nil }
	server := newTestServer(t, Options{ToolLimits: map[string]ToolLimit{"slow": {CallsPerMinute: 2}}},
		&fakeTool{name: "slow", execute: ok}, &fakeTool{name: "fast", execute: ok})
	callSlow := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`
	for i := 0; i < 2; i++ {
		_, isError := toolText(t, callAs(t, server, "1.1.1.1", callSlow))
		require.False(t, isError)
	}
	text, isError := toolText(t, callAs(t, server, "1.1.1.1", callSlow))
	require.True(t, isError)
	require.Contains(t, text, "rate_limited")
	// Another client and other tools are not affected.
	_, isError = toolText(t, callAs(t, server, "2.2.2.2", callSlow))
	require.False(t, isError)
	_, isError = toolText(t, callAs(t, server, "1.1.1.1", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fast"}}`))
	require.False(t, isError)
}

func TestToolLimitCapsConcurrentCalls(t *testing.T) {
	previous := toolSlotWait
	toolSlotWait = 50 * time.Millisecond
	defer func() { toolSlotWait = previous }()
	started, release := make(chan struct{}), make(chan struct{})
	blocking := &fakeTool{name: "slow", execute: func(ctx context.Context, arguments json.RawMessage) (string, error) {
		started <- struct{}{}
		<-release
		return "{}", nil
	}}
	server := newTestServer(t, Options{ToolLimits: map[string]ToolLimit{"slow": {Concurrent: 1}}}, blocking)
	message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`
	done := make(chan map[string]interface{})
	go func() { done <- callAs(t, server, "1.1.1.1", message) }()
	<-started
	text, isError := toolText(t, callAs(t, server, "2.2.2.2", message))
	require.True(t, isError)
	require.Contains(t, text, "busy")
	close(release)
	_, isError = toolText(t, <-done)
	require.False(t, isError)
	// The slot is free again.
	blocking.execute = func(ctx context.Context, arguments json.RawMessage) (string, error) { return "{}", nil }
	_, isError = toolText(t, callAs(t, server, "2.2.2.2", message))
	require.False(t, isError)
}

func TestPrompts(t *testing.T) {
	server, err := NewServer(Options{Info: ServerInfo{Name: "t", Version: "1"}, Instructions: DefaultInstructions, Prompts: ArchivePrompts()})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, params string) map[string]interface{} {
		t.Helper()
		var response map[string]interface{}
		body := server.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		if err := json.Unmarshal(body, &response); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return response
	}
	init := call("initialize", `{"protocolVersion":"2025-06-18"}`)["result"].(map[string]interface{})
	if _, ok := init["capabilities"].(map[string]interface{})["prompts"]; !ok {
		t.Fatalf("no prompts capability: %v", init)
	}
	if !strings.Contains(init["instructions"].(string), "Shamati (source_id=qMUUn22b)") {
		t.Fatal("instructions lack the archive knowledge")
	}
	list := call("prompts/list", `{}`)["result"].(map[string]interface{})["prompts"].([]interface{})
	if len(list) != 2 || list[0].(map[string]interface{})["name"] != "research" {
		t.Fatalf("prompts = %v", list)
	}
	got := call("prompts/get", `{"name":"research","arguments":{"question":"what is the ten?","language":"ru"}}`)["result"].(map[string]interface{})
	text := got["messages"].([]interface{})[0].(map[string]interface{})["content"].(map[string]interface{})["text"].(string)
	for _, want := range []string{"what is the ten?", "Answer in this language: ru", "highly_relevant", "A phrase from a lesson transcript", "result_types [\"source\"]"} {
		if !strings.Contains(text, want) {
			t.Errorf("research prompt lacks %q", want)
		}
	}
	for _, params := range []string{`{"name":"research","arguments":{}}`, `{"name":"nope"}`, `{"name":"research","arguments":{"question":"` + strings.Repeat("x", 2001) + `"}}`} {
		if e := call("prompts/get", params)["error"]; e == nil || e.(map[string]interface{})["code"].(float64) != CodeInvalidParams {
			t.Errorf("%s: error = %v", params, e)
		}
	}
	focus := call("prompts/get", `{"name":"study_lesson","arguments":{"uid":"mObxsTqw","focus":"freedom"}}`)["result"].(map[string]interface{})
	if text := focus["messages"].([]interface{})[0].(map[string]interface{})["content"].(map[string]interface{})["text"].(string); !strings.Contains(text, "says about: freedom") {
		t.Errorf("study_lesson prompt:\n%s", text)
	}
	if _, err := NewServer(Options{Info: ServerInfo{Name: "t", Version: "1"}, Prompts: []Prompt{{Name: "a"}}}); err == nil {
		t.Error("a prompt without a renderer is accepted")
	}
}
