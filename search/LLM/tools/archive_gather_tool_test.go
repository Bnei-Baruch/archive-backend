package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// fakeJSONTool answers Execute by the "query" argument.
type fakeJSONTool struct {
	name    string
	answers map[string]interface{}
	err     error
	mu      sync.Mutex
	calls   []string
}

func (f *fakeJSONTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{Name: f.name, Title: f.name, Parameters: map[string]interface{}{
		"type": "object", "properties": map[string]interface{}{"language": map[string]interface{}{"type": "string"}},
	}}
}
func (f *fakeJSONTool) UsageExplanation() string { return "" }
func (f *fakeJSONTool) Execute(_ context.Context, arguments json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(arguments, &args)
	f.mu.Lock()
	f.calls = append(f.calls, args.Query)
	f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	out, _ := json.Marshal(f.answers[args.Query])
	return string(out), nil
}

// fakeEmbedder gives each text a vector by its first word: "query" is [1 0], "close" [1 0.1], other [0 1].
type fakeEmbedder struct{ err error }

func (f fakeEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	out := make([][]float32, len(inputs))
	for i, text := range inputs {
		switch {
		case strings.HasPrefix(text, "query"):
			out[i] = []float32{1, 0}
		case strings.Contains(text, "close"):
			out[i] = []float32{1, 0.1}
		default:
			out[i] = []float32{0, 1}
		}
	}
	return out, "m", nil
}

func gatherFixture(embedder llm.TextEmbedder) (*ArchiveGatherTool, *fakeJSONTool, *fakeJSONTool) {
	search := &fakeJSONTool{name: "search", answers: map[string]interface{}{
		"query words": archiveSearchOutput{Results: []archiveSearchItem{
			{Type: "content_unit", UID: "far00001", Title: "far lesson", Highlights: []string{"far"}},
			{Type: "content_unit", UID: "close001", Title: "close lesson", Highlights: []string{"close match"}},
		}},
		"other words": archiveSearchOutput{Results: []archiveSearchItem{
			{Type: "content_unit", UID: "far00001", Title: "far lesson"},
			{Type: "source", UID: "src00001", Title: "a source"},
		}},
	}}
	semantic := &fakeJSONTool{name: "semantic_search", answers: map[string]interface{}{
		"query words": archiveSemanticOutput{Results: []archiveSemanticItem{
			{Type: "content_unit", UID: "close001", Title: "close lesson", Passage: archiveSemanticPassage{Text: "close passage", Start: "1:00"}},
		}},
	}}
	tool := NewArchiveGatherTool(nil, search, semantic, embedder)
	tool.features = nil
	return tool, search, semantic
}

func runGather(t *testing.T, tool *ArchiveGatherTool, args string) archiveGatherOutput {
	t.Helper()
	text, err := tool.Execute(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("gather(%s): %v", args, err)
	}
	var out archiveGatherOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGatherMergesAndRanksBySimilarity(t *testing.T) {
	tool, _, _ := gatherFixture(fakeEmbedder{})
	out := runGather(t, tool, `{"query":"query words","alternative_queries":["other words","Query  Words"]}`)
	if len(out.Queries) != 2 || out.TotalCandidates != 3 || out.Ranking != "similarity" {
		t.Fatalf("output = %+v", out)
	}
	first := out.Results[0]
	if first.UID != "close001" || first.Passage == nil || first.Passage.Text != "close passage" || first.Similarity == nil ||
		strings.Join(first.FoundBy, ",") != "0,semantic" {
		t.Fatalf("first = %+v", first)
	}
	for _, r := range out.Results {
		if r.UID == "far00001" && strings.Join(r.FoundBy, ",") != "0,1" {
			t.Errorf("far found_by = %v", r.FoundBy)
		}
	}
}

func TestGatherWithoutEmbeddingsKeepsLexicalOrder(t *testing.T) {
	tool, _, _ := gatherFixture(fakeEmbedder{err: errors.New("down")})
	out := runGather(t, tool, `{"query":"query words","alternative_queries":["other words"]}`)
	// Found by two lists each at the top: the semantic passage (lookup evidence) breaks the tie; one list is last.
	if out.Ranking != "lexical" || out.Results[0].UID != "close001" || out.Results[2].UID != "src00001" || len(out.Notes) == 0 {
		t.Fatalf("output = %+v", out)
	}
	if out.Results[0].Similarity != nil {
		t.Error("similarity without embeddings")
	}
}

func TestGatherSkipsSemanticForUnsupportedFilters(t *testing.T) {
	tool, _, semantic := gatherFixture(nil)
	out := runGather(t, tool, `{"query":"query words","persons":["abcdefgh"]}`)
	if len(semantic.calls) != 0 || len(out.Notes) == 0 || !strings.Contains(out.Notes[0], "semantic search skipped") {
		t.Fatalf("semantic calls %v, notes %v", semantic.calls, out.Notes)
	}
	out = runGather(t, tool, `{"query":"query words","semantic":false}`)
	if len(semantic.calls) != 0 || len(out.Notes) != 0 {
		t.Fatalf("semantic=false: calls %v, notes %v", semantic.calls, out.Notes)
	}
}

func TestGatherArgumentErrors(t *testing.T) {
	tool, search, _ := gatherFixture(nil)
	for _, args := range []string{`{"query":" "}`, `{"query":"q","alternative_queries":["1","2","3","4","5","6","7"]}`} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(args)); !isRecoverable(err) {
			t.Errorf("%s: %v", args, err)
		}
	}
	search.err = llm.NewRecoverableToolError("search", "bad date", "use YYYY-MM-DD")
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"query words","start_date":"x"}`))
	var recoverable *llm.RecoverableToolError
	if !errors.As(err, &recoverable) || recoverable.Tool != "gather" || recoverable.Message != "bad date" {
		t.Fatalf("error = %v", err)
	}
}

func TestGatherSchemaIsStrictAndTakesSearchFilters(t *testing.T) {
	tool, _, _ := gatherFixture(nil)
	def := tool.Definition()
	params := def.Parameters.(map[string]interface{})
	if def.Title == "" || params["additionalProperties"] != false {
		t.Fatalf("definition = %+v", def)
	}
	if _, ok := params["properties"].(map[string]interface{})["language"]; !ok {
		t.Error("search filters are not offered")
	}
}

type failingTool struct{ fakeJSONTool }

func (f *failingTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "", errors.New("no Elasticsearch node available")
}

func TestGatherKeepsSemanticResultsWhenSearchFails(t *testing.T) {
	tool, _, _ := gatherFixture(fakeEmbedder{})
	tool.search = &failingTool{fakeJSONTool{name: "search"}}
	out := runGather(t, tool, `{"query":"query words"}`)
	if len(out.Results) != 1 || out.Results[0].UID != "close001" || len(out.Notes) != 1 {
		t.Fatalf("output = %+v", out)
	}
	tool.semantic = nil
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"query words"}`)); err == nil || isRecoverable(err) {
		t.Fatalf("every call failed: %v", err)
	}
}

func TestGatherSemanticTypesFollowResultTypes(t *testing.T) {
	tool, _, _ := gatherFixture(nil)
	cases := []struct {
		resultTypes, contentTypes, want []string
		skipped                         bool
	}{
		{resultTypes: []string{"blog_post"}, want: []string{"BLOG_POST"}},
		{resultTypes: []string{"tweet", "source"}, want: []string{"SOURCE", "R_TWEET"}},
		{resultTypes: []string{"collection"}, skipped: true},
		{resultTypes: []string{"blog_post"}, contentTypes: []string{"LESSON_PART"}, skipped: true},
		{resultTypes: []string{"content_unit", "blog_post"}, contentTypes: []string{"LESSON_PART", "BLOG_POST"}, want: []string{"LESSON_PART", "BLOG_POST"}},
	}
	for _, c := range cases {
		got, note := tool.semanticArgs(archiveGatherArgs{Query: "q", ResultTypes: c.resultTypes, ContentTypes: c.contentTypes})
		if c.skipped {
			if got != nil || note == "" {
				t.Fatalf("%v %v: want skipped, got %+v", c.resultTypes, c.contentTypes, got)
			}
			continue
		}
		if got == nil || strings.Join(got.ContentTypes, ",") != strings.Join(c.want, ",") {
			t.Fatalf("%v %v: got %+v (%s), want %v", c.resultTypes, c.contentTypes, got, note, c.want)
		}
	}
	got, _ := tool.semanticArgs(archiveGatherArgs{Query: "q", ResultTypes: []string{"content_unit"}})
	if containsString(got.ContentTypes, "SOURCE") || containsString(got.ContentTypes, "BLOG_POST") || containsString(got.ContentTypes, "R_TWEET") || len(got.ContentTypes) == 0 {
		t.Fatalf("content units: %v", got.ContentTypes)
	}
}
