package tools

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func lineupBlocks(paragraphs ...string) []archiveTextBlock {
	var blocks []archiveTextBlock
	for i, p := range paragraphs {
		blocks = append(blocks, archiveTextBlock{P: i, Text: p})
	}
	return blocks
}

func TestArchiveWorkshopQuestions(t *testing.T) {
	long := strings.Repeat("Это длинное вступление перед вопросом. ", 20)
	for name, c := range map[string]struct {
		paragraphs []string
		want       []string
	}{
		"hebrew heading": {[]string{"קטע", "סדנה", "איך להרגיל עצמו להכניס בלבו תמיד אהבת חברים?", "*", "שאלה: אחרת?"},
			[]string{"איך להרגיל עצמו להכניס בלבו תמיד אהבת חברים?"}},
		"heading without a question": {[]string{"סדנה", "*", "המשך השיעור"}, nil},
		"the word in a sentence":     {[]string{"היום תהיה סדנה גדולה בנושא", "ואז נמשיך ללמוד יחד?"}, nil},
		"label": {[]string{"Вопрос семинара: Как нам вытащить душу из эгоизма?", "Вопрос для семинара: Почему важна десятка?"},
			[]string{"Как нам вытащить душу из эгоизма?", "Почему важна десятка?"}},
		"place": {[]string{"М. Лайтман: (04:37) С помощью каких действий я покупаю сердце товарища? (04:50)", "Семинар (04:56-07:41)", "М. Лайтман: Хорошо."},
			[]string{"С помощью каких действий я покупаю сердце товарища?"}},
		"place after a label is one question": {[]string{"Вопрос семинара: Почему важна десятка?", "Семинар: (20:55-26:03)"}, []string{"Почему важна десятка?"}},
		"place after no question":             {[]string{"М. Лайтман: Давайте обсудим это между собой.", "Семинар (04:56-07:41)"}, nil},
		"end of a long speech": {[]string{long + "Что такое десятка? Как к ней прийти? Пожалуйста, начинайте.", "Семинар (1:04:56-1:07:41)"},
			[]string{strings.TrimSpace(strings.Repeat("Это длинное вступление перед вопросом. ", 6)) + " Что такое десятка? Как к ней прийти?"}},
	} {
		if got := archiveWorkshopQuestions(lineupBlocks(c.paragraphs...)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

func lineupFixture() (*ArchiveLineupTool, *fakeJSONTool, *fakeJSONTool) {
	unit := func(uid string) archiveGatherItem {
		return archiveGatherItem{Type: archiveResultTypeContentUnit, UID: uid, Title: uid, ContentType: consts.CT_LESSON_PART, FoundBy: []string{"0"}}
	}
	gather := &fakeJSONTool{name: "gather", answers: map[string]interface{}{
		"query topic":         archiveGatherOutput{Results: []archiveGatherItem{unit("long0001"), unit("heonly01"), unit("ru000001"), unit("tiny0001")}},
		"семинар query topic": archiveGatherOutput{Results: []archiveGatherItem{unit("lessonRu"), unit("notext01")}},
		"סדנה נושא":           archiveGatherOutput{Results: []archiveGatherItem{unit("lessonHe")}},
	}}
	units := &fakeJSONTool{name: "get_units", answers: map[string]interface{}{"": archiveUnitsOutput{Units: []archiveUnit{
		{UID: "long0001", Duration: 301, MediaLanguages: []string{"he", "ru"}},
		{UID: "heonly01", Duration: 60, MediaLanguages: []string{"he"}},
		{UID: "ru000001", Duration: 200, MediaLanguages: []string{"he", "ru"}},
		{UID: "tiny0001", Duration: 10, MediaLanguages: []string{"he", "ru"}},
	}}}}
	texts := map[string][]archiveTextBlock{
		"lessonRu": lineupBlocks("Вопрос семинара: Это какой-то другой вопрос?", "Вопрос семинара: Это close вопрос про десятку?",
			"Вопрос семинара: Это close вопрос про десятку?", "Вопрос семинара: Третий вопрос того же урока?"),
		"lessonHe": lineupBlocks("סדנה", "איך מגיעים לאהבת חברים?"),
	}
	tool := &ArchiveLineupTool{gather: gather, units: units, embedder: fakeEmbedder{},
		text: func(_ context.Context, uid, language, _ string) (*archiveText, error) {
			blocks, ok := texts[uid]
			if !ok {
				return nil, llm.NewRecoverableToolError(archiveLineupToolName, "no_text", "")
			}
			return &archiveText{Unit: &archiveTextUnit{Title: "lesson"}, Language: language, Blocks: blocks, PageURL: "https://x/" + uid}, nil
		}}
	return tool, gather, units
}

func runLineup(t *testing.T, tool *ArchiveLineupTool, args string) archiveLineupOutput {
	t.Helper()
	text, err := tool.Execute(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("workshop_lineup(%s): %v", args, err)
	}
	var out archiveLineupOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLineup(t *testing.T) {
	tool, _, _ := lineupFixture()
	out := runLineup(t, tool, `{"topic":"query topic","hebrew_topic":"נושא","language":"ru"}`)
	// Too long (over a third of 15 minutes) and too short clips are out; the one with Russian media is first.
	if len(out.Clips) != 2 || out.Clips[0].UID != "ru000001" || out.Clips[1].UID != "heonly01" || out.Clips[0].WorkshopMinutes != 11 {
		t.Fatalf("clips = %+v", out.Clips)
	}
	// Closest first, no repeats, at most two of a lesson, Hebrew after the language of the lineup.
	if len(out.Questions) != 3 || !strings.Contains(out.Questions[0].Text, "close") || out.Questions[1].Language != "ru" ||
		out.Questions[2].Text != "איך מגיעים לאהבת חברים?" || !strings.HasPrefix(out.Questions[0].URL, "https://x/lessonRu") {
		t.Fatalf("questions = %+v", out.Questions)
	}
	if len(out.Notes) != 0 {
		t.Fatalf("notes = %v", out.Notes)
	}
}

func TestLineupKeepsOnePartWhenTheOtherFails(t *testing.T) {
	tool, gather, units := lineupFixture()
	units.err = errors.New("db is down")
	out := runLineup(t, tool, `{"topic":"query topic","hebrew_topic":"נושא","language":"ru"}`)
	if len(out.Clips) != 0 || len(out.Questions) == 0 || len(out.Notes) != 1 || strings.Contains(out.Notes[0], "db is down") {
		t.Fatalf("output = %+v", out)
	}
	gather.err = errors.New("elastic is down")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"topic":"query topic"}`)); err == nil || isRecoverable(err) {
		t.Fatalf("both failed: %v", err)
	}
}

func TestLineupArgumentErrors(t *testing.T) {
	tool, _, _ := lineupFixture()
	for _, args := range []string{`{"topic":" "}`, `{"topic":"t","minutes":2}`, `{"topic":"t","minutes":90}`, `[]`} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(args)); !isRecoverable(err) {
			t.Errorf("%s: %v", args, err)
		}
	}
}
