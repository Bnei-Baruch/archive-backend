package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type fakeDocuments map[string]string

func (d fakeDocuments) Doc2HTML(_ context.Context, fileUID string) (string, error) {
	if body, ok := d[fileUID]; ok {
		return body, nil
	}
	return "", errors.New("not found")
}

type fakeLessonMarkup struct {
	markup      *integration.STTMarkup
	annotations []integration.STTAnnotation
	found       *integration.STTFound
	err         error
}

func (f *fakeLessonMarkup) Markup(context.Context, string) (*integration.STTMarkup, error) {
	return f.markup, f.err
}
func (f *fakeLessonMarkup) Annotations(context.Context, string) ([]integration.STTAnnotation, error) {
	return f.annotations, f.err
}
func (f *fakeLessonMarkup) Find(context.Context, string, string, string, int) (*integration.STTFound, error) {
	return f.found, f.err
}
func (f *fakeLessonMarkup) Segments(context.Context, string, string) (*integration.STTSegments, error) {
	return nil, f.err
}

func strPtr(v string) *string { return &v }

// A lesson: Hebrew transcript aligned with the markup (paragraph 0 is empty), and a Russian text.
const lessonHTML = `<html><body><p>  </p><h2>Title &amp; date</h2><p>Reader: <b>reading</b> the article</p>` +
	`<p>Rav: freedom of choice is in the environment</p><p>Student: a question</p><p>Rav: an answer</p></body></html>`

func newLessonTestReader(stt *fakeLessonMarkup) []llm.ReasoningTool {
	tools := ArchiveReadingTools(nil, fakeDocuments{
		"heFile": lessonHTML,
		"ruFile": `<p>Свобода выбора – в окружении.</p><p>Второй абзац о свободе выбора.</p>`,
	}, stt, SiteLinks{})
	reader := tools[0].(*ArchiveLessonOutlineTool).reader
	reader.unitLoader = func(_ context.Context, uid, _ string) (*archiveTextUnit, error) {
		if uid != "lesson01" {
			return nil, nil
		}
		return &archiveTextUnit{Meta: archiveUnitMeta{UID: uid, ContentType: consts.CT_LESSON_PART, Title: "Freedom",
			OriginalLanguage: "he", Duration: 600, FilmDate: "2022-12-09T00:00:00Z"}, Title: "Freedom"}, nil
	}
	reader.fileLoader = func(context.Context, string) ([]archiveTextFile, error) {
		return []archiveTextFile{{UID: "heFile", Language: "he"}, {UID: "ruFile", Language: "ru"}}, nil
	}
	return tools
}

func lessonMarkup() *fakeLessonMarkup {
	markup := &integration.STTMarkup{UID: "lesson01", Language: "he"}
	markup.Transcript = &struct {
		FileUID string `json:"file_uid"`
	}{FileUID: "heFile"}
	markup.Paragraphs = []integration.STTParagraph{
		{I: 1, Start: 0, End: 60, Speaker: strPtr("reader")},
		{I: 2, Start: 60, End: 200, Speaker: strPtr("rav")},
		{I: 3, Start: 200, End: 230, Speaker: strPtr("student")},
		{I: 4, Start: 230, End: 300, Speaker: strPtr("rav")},
	}
	markup.Chapters = []integration.STTChapter{
		{Type: "reading", Title: "The article", Start: 0, End: 60, PStart: 0, PEnd: 1},
		{Type: "commentary", Start: 60, End: 200, PStart: 2, PEnd: 2},
		{Type: "qa", Title: "a question", Start: 200, End: 300, PStart: 3, PEnd: 4},
	}
	return &fakeLessonMarkup{markup: markup, annotations: []integration.STTAnnotation{
		{ID: 7, Kind: "drawing", Start: 70, End: 90, Texts: map[string]integration.STTAnnotationText{"en": {Title: "Two lines"}}},
	}}
}

func callTool(t *testing.T, tool llm.ReasoningTool, args string) map[string]interface{} {
	t.Helper()
	out, err := tool.Execute(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s(%s): %v", tool.Definition().Name, args, err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	return result
}

func TestParseArchiveHTMLCountsParagraphsAsArchiveSTT(t *testing.T) {
	blocks, paragraphs := parseArchiveHTML(lessonHTML)
	if paragraphs != 5 {
		t.Fatalf("paragraphs = %d, want 5 (the empty one counted)", paragraphs)
	}
	if !blocks[1].Heading || blocks[1].Text != "Title & date" || blocks[2].P != 1 || blocks[2].Text != "Reader: reading the article" {
		t.Fatalf("blocks = %+v", blocks)
	}
}

func TestLessonOutline(t *testing.T) {
	tools := newLessonTestReader(lessonMarkup())
	out := callTool(t, tools[0], `{"uid":"lesson01","language":"en"}`)
	chapters := out["chapters"].([]interface{})
	if len(chapters) != 3 || out["markup"] != true || out["text_source"] != "transcript" {
		t.Fatalf("outline = %v", out)
	}
	second := chapters[1].(map[string]interface{})
	if second["start"] != "1:00" || second["end"] != "3:20" || !strings.Contains(second["url"].(string), "sstart=1m") {
		t.Fatalf("chapter 2 = %v", second)
	}
	if ids := second["annotations"].([]interface{}); len(ids) != 1 || ids[0].(float64) != 7 {
		t.Fatalf("chapter 2 annotations = %v", second["annotations"])
	}
	annotation := out["annotations"].([]interface{})[0].(map[string]interface{})
	if annotation["title"] != "Two lines" || annotation["chapter"].(float64) != 2 {
		t.Fatalf("annotation = %v", annotation)
	}
}

func TestLessonOutlineWithoutArchiveSTT(t *testing.T) {
	tools := newLessonTestReader(&fakeLessonMarkup{err: errors.New("down")})
	out := callTool(t, tools[0], `{"uid":"lesson01"}`)
	if out["markup"] != false || out["markup_unavailable"] != true || len(out["chapters"].([]interface{})) != 0 {
		t.Fatalf("outline = %v", out)
	}
}

func TestReadTextByChapterAndTime(t *testing.T) {
	tools := newLessonTestReader(lessonMarkup())
	out := callTool(t, tools[1], `{"uid":"lesson01","chapter":2}`)
	text := out["text"].(string)
	if !strings.Contains(text, "## 2 · commentary · 1:00–3:20") || !strings.Contains(text, "[¶2 · 1:00 · Rav] Rav: freedom") ||
		!strings.Contains(text, "[drawing 1:10–1:30: Two lines]") || strings.Contains(text, "¶3") {
		t.Fatalf("chapter 2 text:\n%s", text)
	}
	if next := out["next"].(map[string]interface{}); next["from_paragraph"].(float64) != 3 || next["chapter"].(float64) != 3 {
		t.Fatalf("next = %v", out["next"])
	}
	out = callTool(t, tools[1], `{"uid":"lesson01","start":"3:30","end":"5:00"}`)
	if r := out["range"].(map[string]interface{})["paragraphs"].([]interface{}); r[0].(float64) != 3 || r[1].(float64) != 4 {
		t.Fatalf("time range = %v", out["range"])
	}
	if !strings.Contains(out["text"].(string), "## 3 · qa · 3:20–5:00 — a question") {
		t.Fatalf("time range text:\n%s", out["text"])
	}
}

func TestReadTextOtherLanguageHasNoMarkup(t *testing.T) {
	tools := newLessonTestReader(lessonMarkup())
	out := callTool(t, tools[1], `{"uid":"lesson01","language":"ru"}`)
	if out["markup"] != false || out["text"] != "[¶0] Свобода выбора – в окружении.\n[¶1] Второй абзац о свободе выбора." {
		t.Fatalf("ru = %v", out)
	}
	if _, err := tools[1].Execute(context.Background(), json.RawMessage(`{"uid":"lesson01","language":"ru","chapter":1}`)); !isRecoverable(err) {
		t.Fatalf("chapter without markup: %v", err)
	}
}

func TestReadTextErrors(t *testing.T) {
	tools := newLessonTestReader(lessonMarkup())
	for _, args := range []string{
		`{"uid":"nope"}`,
		`{"uid":"lesson01","language":"fr"}`,
		`{"uid":"lesson01","chapter":9}`,
		`{"uid":"lesson01","chapter":1,"from_paragraph":2}`,
		`{"uid":"lesson01","from_paragraph":50}`,
		`{"uid":"lesson01","start":"soon"}`,
	} {
		_, err := tools[1].Execute(context.Background(), json.RawMessage(args))
		if !isRecoverable(err) {
			t.Errorf("%s: want a recoverable error, got %v", args, err)
		}
	}
	_, err := tools[1].Execute(context.Background(), json.RawMessage(`{"uid":"lesson01","language":"fr"}`))
	if !strings.Contains(err.Error(), "available: he, ru") {
		t.Errorf("language error does not list the languages: %v", err)
	}
}

func isRecoverable(err error) bool {
	var recoverable *llm.RecoverableToolError
	return errors.As(err, &recoverable)
}

func TestReadTextPages(t *testing.T) {
	text := &archiveText{Unit: &archiveTextUnit{}, Source: archiveTextSourceText}
	for i := 0; i < 10; i++ {
		text.Blocks = append(text.Blocks, archiveTextBlock{P: i, Text: strings.Repeat("א", 450)})
	}
	text.Paragraphs = 10
	page := renderArchiveText(text, 0, 9, 2000, nil, "")
	if page.first != 0 || page.last != 3 {
		t.Fatalf("page = %d..%d, want 0..3", page.first, page.last)
	}
	long := &archiveText{Unit: &archiveTextUnit{}, Blocks: []archiveTextBlock{{P: 0, Text: strings.Repeat("x", 5000)}}, Paragraphs: 1}
	if page := renderArchiveText(long, 0, 0, 2000, nil, ""); page.last != 0 || len([]rune(page.text)) > 2000 {
		t.Fatalf("a long paragraph is not cut: last %d, %d runes", page.last, len([]rune(page.text)))
	}
}

func TestFindInText(t *testing.T) {
	stt := lessonMarkup()
	p := 2
	stt.found = &integration.STTFound{Results: []integration.STTFoundPhrase{{Start: 65, End: 68, Score: 0.82, Source: "audio", Context: "freedom of choice", P: &p}}}
	tools := newLessonTestReader(stt)
	out := callTool(t, tools[2], `{"uid":"lesson01","query":"freedom of choice"}`)
	match := out["matches"].([]interface{})[0].(map[string]interface{})
	if match["paragraph"].(float64) != 2 || match["chapter"].(float64) != 2 || match["start"] != "1:05" || match["exact"] != false ||
		!strings.Contains(match["url"].(string), "sstart=1m5s") {
		t.Fatalf("archive-stt match = %v", match)
	}

	out = callTool(t, tools[2], `{"uid":"lesson01","query":"свобода выбора","language":"ru"}`)
	matches := out["matches"].([]interface{})
	if len(matches) != 2 || out["total_matches"].(float64) != 2 {
		t.Fatalf("ru matches = %v", out)
	}
	if first := matches[0].(map[string]interface{}); first["paragraph"].(float64) != 0 || first["exact"] != true ||
		!strings.Contains(first["text_url"].(string), "srchstart=") {
		t.Fatalf("exact match is not first: %v", matches)
	}
}

func TestNormalizeArchiveTextDropsNiqqud(t *testing.T) {
	if got := normalizeArchiveText("חֹפֶשׁ, הַבְּחִירָה!"); got != "חפש הבחירה" {
		t.Fatalf("normalized = %q", got)
	}
	if got := archiveContext(strings.Repeat("a ", 200)+"הַבְּחִירָה"+strings.Repeat(" b", 200), "הבחירה"); !strings.Contains(got, "הַבְּחִירָה") {
		t.Fatalf("context misses the word: %q", got)
	}
}

func TestParseArchiveTime(t *testing.T) {
	for in, want := range map[string]float64{"641": 641, "10:41": 641, "1:02:05": 3725, "10m41s": 641, "1h": 3600} {
		if got, err := parseArchiveTime(in); err != nil || got != want {
			t.Errorf("parseArchiveTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}

func TestReadingToolsHaveStrictSchemasAndTitles(t *testing.T) {
	for _, tool := range newLessonTestReader(lessonMarkup()) {
		def := tool.Definition()
		if def.Title == "" || def.Parameters.(map[string]interface{})["additionalProperties"] != false {
			t.Errorf("%s: title %q, schema %v", def.Name, def.Title, def.Parameters)
		}
	}
}
