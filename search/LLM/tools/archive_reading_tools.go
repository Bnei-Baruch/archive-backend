package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	archiveOutlineToolName = "get_lesson_outline"
	archiveReadTextName    = "read_text"
	archiveFindInTextName  = "find_in_text"

	archiveReadDefaultChars = 12000
	archiveReadMinChars     = 2000
	archiveReadMaxChars     = 20000
	archiveFindDefault      = 5
	archiveFindMax          = 20
	archiveFindMaxQuery     = 200
	archiveFindContextRunes = 150
	archiveOutlineTitleRune = 200
)

var archiveChapterTypes = map[string]string{
	"reading":    "a source read aloud",
	"commentary": "the Rav after a reading",
	"qa":         "a student's question and the answers",
	"other":      "opening, announcements",
}

var archiveSpeakerLabels = map[string]string{
	"rav": "Rav", "rabash": "Rabash", "reader": "Reader", "student": "Student", "host1": "Host 1", "host2": "Host 2",
}

func archiveSpeaker(code *string) string {
	if code == nil || *code == "" {
		return ""
	}
	if label, ok := archiveSpeakerLabels[*code]; ok {
		return label
	}
	return *code
}

// ArchiveReadingTools builds get_lesson_outline, read_text and find_in_text on one shared reader.
func ArchiveReadingTools(db *sql.DB, docs ArchiveDocuments, stt ArchiveLessonMarkup, links SiteLinks) []llm.ReasoningTool {
	reader := newArchiveTextReader(db, docs, stt, links)
	return []llm.ReasoningTool{
		&ArchiveLessonOutlineTool{reader: reader},
		&ArchiveReadTextTool{reader: reader},
		&ArchiveFindInTextTool{reader: reader},
	}
}

func archiveLanguageProperty(description string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": description}
}

// ---------------------------------------------------------------------------------------------------------------
// get_lesson_outline

type ArchiveLessonOutlineTool struct{ reader *archiveTextReader }

type archiveOutlineChapter struct {
	N           int      `json:"n"`
	Type        string   `json:"type"`
	Title       string   `json:"title,omitempty"`
	Start       string   `json:"start"`
	End         string   `json:"end"`
	Paragraphs  [2]int   `json:"paragraphs"`
	Speakers    []string `json:"speakers,omitempty"`
	Annotations []int64  `json:"annotations,omitempty"`
	URL         string   `json:"url,omitempty"`
}

type archiveOutlineAnnotation struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Start       string `json:"start"`
	End         string `json:"end"`
	Chapter     int    `json:"chapter,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
}

type archiveOutlineReplay struct {
	Kind  string      `json:"kind"`
	Start string      `json:"start"`
	End   string      `json:"end"`
	From  *archiveRef `json:"from,omitempty"`
}

type archiveOutlineOutput struct {
	UID               string                        `json:"uid"`
	Title             string                        `json:"title"`
	ContentType       string                        `json:"content_type"`
	Date              string                        `json:"date,omitempty"`
	Duration          string                        `json:"duration,omitempty"`
	Lecturers         []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	URL               string                        `json:"url,omitempty"`
	Markup            bool                          `json:"markup"`
	MarkupUnavailable bool                          `json:"markup_unavailable,omitempty"`
	OutlineLanguage   string                        `json:"outline_language,omitempty"`
	TextSource        string                        `json:"text_source"`
	TextLanguages     []string                      `json:"text_languages"`
	Chapters          []archiveOutlineChapter       `json:"chapters"`
	Annotations       []archiveOutlineAnnotation    `json:"annotations,omitempty"`
	Replays           []archiveOutlineReplay        `json:"replays,omitempty"`
	ChapterTypes      map[string]string             `json:"chapter_types,omitempty"`
}

func (t *ArchiveLessonOutlineTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:  archiveOutlineToolName,
		Title: "Lesson outline",
		Description: "Structure of a lesson or talk: its chapters (reading of a source, commentary, question and " +
			"answer) with times, speakers and the question or the reading announced, annotations such as drawings and " +
			"clips, and the earlier lessons it replays; each chapter links to its moment in the recording. Gives what " +
			"is needed to read one chapter of a long lesson with read_text instead of the whole text. Lessons without " +
			"markup return their details and text languages only.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"uid":      map[string]interface{}{"type": "string", "description": "Content unit uid of the lesson."},
				"language": archiveLanguageProperty("Language of titles, annotation texts and links (he, en, ru, es, ...). Chapter titles are in the lesson's language."),
			},
			"required":             []string{"uid"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveLessonOutlineTool) UsageExplanation() string { return t.Definition().Description }

func (t *ArchiveLessonOutlineTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	var args struct {
		UID      string `json:"uid"`
		Language string `json:"language"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveOutlineToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call get_lesson_outline with {"uid":"..."}.`)
	}
	r := t.reader
	uid := strings.TrimSpace(args.UID)
	ui := strings.ToLower(strings.TrimSpace(args.Language))
	if uid == "" {
		return "", llm.NewRecoverableToolError(archiveOutlineToolName, "uid is required", archiveTextNotFoundGuidance)
	}
	unit, err := r.unitLoader(ctx, uid, normalizePostgreSQLToolLanguage(ui))
	if err != nil {
		return "", err
	}
	if unit == nil {
		return "", archiveTextNotFound(archiveOutlineToolName, uid)
	}
	files, err := r.fileLoader(ctx, uid)
	if err != nil {
		return "", err
	}
	out := archiveOutlineOutput{
		UID:         uid,
		Title:       unit.Title,
		ContentType: unit.Meta.ContentType,
		Date:        dateOnly(unit.Meta.FilmDate),
		Lecturers:   unit.Lecturers,
		Chapters:    []archiveOutlineChapter{},
	}
	if unit.Meta.Duration > 0 {
		out.Duration = ClockTime(unit.Meta.Duration)
	}
	var markup *integration.STTMarkup
	if archiveUnitKind(unit.Meta.ContentType) == "lesson" {
		markup, out.MarkupUnavailable = r.markup(ctx, uid)
	}
	out.TextLanguages = archiveTextLanguages(files, markup)
	if out.TextLanguages == nil {
		out.TextLanguages = []string{}
	}
	textLanguage := firstNonEmpty(unit.Meta.OriginalLanguage, consts.LANG_HEBREW)
	if markup != nil {
		textLanguage = markup.Language
	}
	pageURL := r.pageURL(unit, firstNonEmpty(ui, textLanguage), "")
	out.URL = pageURL
	out.TextSource = "none"
	for _, f := range files {
		if f.Language == textLanguage {
			out.TextSource = archiveTextSourceTranscript
		}
	}
	if out.TextSource == "none" && markup != nil && markup.Transcript == nil && archiveMarkupHasText(markup) {
		out.TextSource = archiveTextSourceHeard
	}
	if out.TextSource == "none" && len(files) > 0 {
		out.TextSource = archiveTextSourceTranscript
	}
	if markup == nil {
		return marshalToolResult(out)
	}
	if out.Duration == "" && markup.Media.DurationS > 0 {
		out.Duration = ClockTime(markup.Media.DurationS)
	}
	out.Markup = true
	out.OutlineLanguage = markup.Language
	out.ChapterTypes = archiveChapterTypes

	annotations, failed := r.annotations(ctx, uid)
	out.MarkupUnavailable = out.MarkupUnavailable || failed
	for i, c := range markup.Chapters {
		chapter := archiveOutlineChapter{
			N:          i + 1,
			Type:       c.Type,
			Title:      truncateRunes(c.Title, archiveOutlineTitleRune),
			Start:      ClockTime(c.Start),
			End:        ClockTime(c.End),
			Paragraphs: [2]int{c.PStart, c.PEnd},
			Speakers:   archiveChapterSpeakers(markup, c),
			URL:        WithMediaTime(pageURL, floatPtr(c.Start), floatPtr(c.End)),
		}
		for _, a := range annotations {
			if a.Start >= c.Start && a.Start < c.End {
				chapter.Annotations = append(chapter.Annotations, a.ID)
			}
		}
		out.Chapters = append(out.Chapters, chapter)
	}
	for _, a := range annotations {
		title, description := archiveAnnotationText(a, ui)
		out.Annotations = append(out.Annotations, archiveOutlineAnnotation{
			ID:          a.ID,
			Kind:        a.Kind,
			Start:       ClockTime(a.Start),
			End:         ClockTime(a.End),
			Chapter:     archiveChapterAt(markup, a.Start),
			Title:       title,
			Description: truncateRunes(description, 500),
			URL:         WithMediaTime(pageURL, floatPtr(a.Start), floatPtr(a.End)),
		})
	}
	if segments, failed := r.segments(ctx, uid, markup.Language); segments != nil {
		out.Replays, err = t.replays(ctx, segments, ui)
		if err != nil {
			return "", err
		}
	} else if failed {
		out.MarkupUnavailable = true
	}
	return marshalToolResult(out)
}

// replays joins the segments that play an earlier lesson into spans, each with the public lesson it plays.
func (t *ArchiveLessonOutlineTool) replays(ctx context.Context, segments *integration.STTSegments, ui string) ([]archiveOutlineReplay, error) {
	type span struct {
		kind, source string
		start, end   float64
	}
	var spans []span
	for _, s := range segments.Segments {
		for _, r := range s.Replay {
			if r.Share < 0.5 {
				continue
			}
			if n := len(spans); n > 0 && spans[n-1].kind == r.Kind && spans[n-1].source == r.Source && s.Start <= spans[n-1].end+1 {
				spans[n-1].end = s.End
				continue
			}
			spans = append(spans, span{kind: r.Kind, source: r.Source, start: s.Start, end: s.End})
		}
	}
	var out []archiveOutlineReplay
	from := map[string]*archiveRef{}
	for _, s := range spans {
		replay := archiveOutlineReplay{Kind: s.kind, Start: ClockTime(s.start), End: ClockTime(s.end)}
		if s.source != "" {
			ref, seen := from[s.source]
			if !seen {
				unit, err := t.reader.unitLoader(ctx, s.source, normalizePostgreSQLToolLanguage(ui))
				if err != nil {
					return nil, err
				}
				if unit != nil {
					ref = &archiveRef{UID: unit.Meta.UID, Title: unit.Title, ContentType: unit.Meta.ContentType,
						Date: dateOnly(unit.Meta.FilmDate), URL: t.reader.pageURL(unit, firstNonEmpty(ui, consts.LANG_HEBREW), "")}
				}
				from[s.source] = ref
			}
			replay.From = ref
		}
		out = append(out, replay)
	}
	return out, nil
}

func archiveChapterSpeakers(markup *integration.STTMarkup, c integration.STTChapter) []string {
	var speakers []string
	for _, p := range markup.Paragraphs {
		if p.I < c.PStart || p.I > c.PEnd {
			continue
		}
		if label := archiveSpeaker(p.Speaker); label != "" && !containsString(speakers, label) {
			speakers = append(speakers, label)
		}
	}
	return speakers
}

// archiveChapterAt is the number of the chapter at a time, 0 if none.
func archiveChapterAt(markup *integration.STTMarkup, at float64) int {
	for i, c := range markup.Chapters {
		if at >= c.Start && at < c.End {
			return i + 1
		}
	}
	return 0
}

// archiveChapterOf is the number of the chapter holding a paragraph, 0 if none.
func archiveChapterOf(markup *integration.STTMarkup, p int) int {
	for i, c := range markup.Chapters {
		if p >= c.PStart && p <= c.PEnd {
			return i + 1
		}
	}
	return 0
}

func archiveAnnotationText(a integration.STTAnnotation, language string) (string, string) {
	for _, l := range []string{language, consts.LANG_ENGLISH, consts.LANG_HEBREW} {
		if text, ok := a.Texts[l]; ok && (text.Title != "" || text.Description != "") {
			return text.Title, text.Description
		}
	}
	keys := make([]string, 0, len(a.Texts))
	for k := range a.Texts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if text := a.Texts[k]; text.Title != "" || text.Description != "" {
			return text.Title, text.Description
		}
	}
	return "", ""
}

func floatPtr(v float64) *float64 { return &v }

// ---------------------------------------------------------------------------------------------------------------
// read_text

type ArchiveReadTextTool struct{ reader *archiveTextReader }

type archiveReadRange struct {
	Paragraphs [2]int `json:"paragraphs"`
	Chapters   []int  `json:"chapters,omitempty"`
	Start      string `json:"start,omitempty"`
	End        string `json:"end,omitempty"`
}

type archiveChapterRef struct {
	N     int    `json:"n"`
	Type  string `json:"type"`
	Start string `json:"start"`
	End   string `json:"end"`
	URL   string `json:"url,omitempty"`
}

type archiveReadNext struct {
	FromParagraph int `json:"from_paragraph"`
	Chapter       int `json:"chapter,omitempty"`
}

type archiveReadTextOutput struct {
	UID                string              `json:"uid"`
	Kind               string              `json:"kind"`
	Title              string              `json:"title"`
	URL                string              `json:"url,omitempty"`
	Language           string              `json:"language"`
	AvailableLanguages []string            `json:"available_languages"`
	TextSource         string              `json:"text_source"`
	Markup             bool                `json:"markup"`
	MarkupUnavailable  bool                `json:"markup_unavailable,omitempty"`
	Range              archiveReadRange    `json:"range"`
	TotalParagraphs    int                 `json:"total_paragraphs"`
	Chapters           []archiveChapterRef `json:"chapters,omitempty"`
	Text               string              `json:"text"`
	Next               *archiveReadNext    `json:"next,omitempty"`
}

func (t *ArchiveReadTextTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:  archiveReadTextName,
		Title: "Read text",
		Description: "Text of a lesson transcript, a library source or an article, in pages. Lessons with markup can " +
			"be read by chapter or by time; their text has chapter headings, times and speakers. Paragraphs are " +
			"numbered [¶n] for continuing and for find_in_text. text_source says whether the text is an approved " +
			"transcript or text, or automatic speech recognition, which can contain errors.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"uid":      map[string]interface{}{"type": "string", "description": "Content unit or library source uid."},
				"language": archiveLanguageProperty("Text language (he, en, ru, es, ...). Default: the lesson's language or the original. A missing language is an error that lists the available ones."),
				"chapter":  map[string]interface{}{"type": "integer", "minimum": 1, "description": "Chapter number from get_lesson_outline (lessons with markup)."},
				"start":    map[string]interface{}{"type": "string", "description": "Start time of a range in the recording, e.g. 10:41, 1:02:05 or 641 (seconds); lessons with markup."},
				"end":      map[string]interface{}{"type": "string", "description": "End time of the range; default: to the end."},
				"from_paragraph": map[string]interface{}{"type": "integer", "minimum": 0,
					"description": "Paragraph to start from: next.from_paragraph of the previous page, or a paragraph number from find_in_text or semantic_search."},
				"max_chars": map[string]interface{}{"type": "integer", "minimum": archiveReadMinChars, "maximum": archiveReadMaxChars,
					"description": fmt.Sprintf("Page size in characters, default %d.", archiveReadDefaultChars)},
			},
			"required":             []string{"uid"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveReadTextTool) UsageExplanation() string { return t.Definition().Description }

type archiveReadTextArgs struct {
	UID           string `json:"uid"`
	Language      string `json:"language"`
	Chapter       *int   `json:"chapter"`
	Start         string `json:"start"`
	End           string `json:"end"`
	FromParagraph *int   `json:"from_paragraph"`
	MaxChars      int    `json:"max_chars"`
}

func (t *ArchiveReadTextTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	var args archiveReadTextArgs
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveReadTextName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call read_text with {"uid":"..."}.`)
	}
	modes := 0
	if args.Chapter != nil {
		modes++
	}
	if strings.TrimSpace(args.Start) != "" || strings.TrimSpace(args.End) != "" {
		modes++
	}
	if args.FromParagraph != nil {
		modes++
	}
	if modes > 1 {
		return "", llm.NewRecoverableToolError(archiveReadTextName, "wrong_tool_usage: chapter, start/end and from_paragraph exclude each other", "Pass only one of them.")
	}
	maxChars := args.MaxChars
	if maxChars <= 0 {
		maxChars = archiveReadDefaultChars
	}
	if maxChars < archiveReadMinChars {
		maxChars = archiveReadMinChars
	}
	if maxChars > archiveReadMaxChars {
		maxChars = archiveReadMaxChars
	}
	text, err := t.reader.text(ctx, archiveReadTextName, args.UID, args.Language, args.Language)
	if err != nil {
		return "", err
	}
	if text.Paragraphs == 0 {
		return "", llm.NewRecoverableToolError(archiveReadTextName, "no_text: the text is empty", "Try another language.")
	}
	from, to := 0, text.Paragraphs-1
	aligned := text.Aligned && text.Markup != nil
	switch {
	case args.Chapter != nil:
		if !aligned {
			return "", llm.NewRecoverableToolError(archiveReadTextName, "wrong_tool_usage: this text has no chapters", "Read it by from_paragraph.")
		}
		n := *args.Chapter
		if n < 1 || n > len(text.Markup.Chapters) {
			return "", llm.NewRecoverableToolError(archiveReadTextName, fmt.Sprintf("wrong_tool_usage: chapter %d does not exist; the lesson has %d", n, len(text.Markup.Chapters)), "Use a chapter number from get_lesson_outline.")
		}
		c := text.Markup.Chapters[n-1]
		from, to = c.PStart, c.PEnd
	case modes == 1 && args.FromParagraph == nil:
		if !aligned {
			return "", llm.NewRecoverableToolError(archiveReadTextName, "wrong_tool_usage: this text has no times", "Read it by from_paragraph.")
		}
		start, end, err := archiveTimeRange(args.Start, args.End)
		if err != nil {
			return "", err
		}
		from, to = -1, -1
		for _, p := range text.Markup.Paragraphs {
			if p.End > start && (end <= 0 || p.Start < end) {
				if from < 0 || p.I < from {
					from = p.I
				}
				if p.I > to {
					to = p.I
				}
			}
		}
		if from < 0 {
			return "", llm.NewRecoverableToolError(archiveReadTextName, "wrong_tool_usage: no text in that time range", "Check the times against get_lesson_outline.")
		}
	case args.FromParagraph != nil:
		from = *args.FromParagraph
		if from >= text.Paragraphs {
			return "", llm.NewRecoverableToolError(archiveReadTextName, fmt.Sprintf("wrong_tool_usage: from_paragraph %d is past the end (%d paragraphs)", from, text.Paragraphs), "Start from a smaller paragraph number.")
		}
	}

	var annotations []integration.STTAnnotation
	if aligned && text.Kind == "lesson" {
		var failed bool
		annotations, failed = t.reader.annotations(ctx, text.Unit.Meta.UID)
		text.MarkupUnavailable = text.MarkupUnavailable || failed
	}
	rendered := renderArchiveText(text, from, to, maxChars, annotations, args.Language)
	out := archiveReadTextOutput{
		UID:                text.Unit.Meta.UID,
		Kind:               text.Kind,
		Title:              text.Unit.Title,
		URL:                text.PageURL,
		Language:           text.Language,
		AvailableLanguages: text.AvailableLanguages,
		TextSource:         text.Source,
		Markup:             aligned,
		MarkupUnavailable:  text.MarkupUnavailable,
		Range:              archiveReadRange{Paragraphs: [2]int{rendered.first, rendered.last}},
		TotalParagraphs:    text.Paragraphs,
		Text:               rendered.text,
	}
	if text.Kind == "lesson" {
		out.URL = withQuery(text.PageURL, map[string][]string{"activeTab": {"transcription"}, "autoPlay": {"0"}})
	}
	if aligned {
		times := archiveParagraphTimes(text.Markup)
		if p, ok := times[rendered.first]; ok {
			out.Range.Start = ClockTime(p.Start)
		}
		if p, ok := times[rendered.last]; ok {
			out.Range.End = ClockTime(p.End)
		}
		for _, n := range rendered.chapters {
			c := text.Markup.Chapters[n-1]
			out.Range.Chapters = append(out.Range.Chapters, n)
			out.Chapters = append(out.Chapters, archiveChapterRef{N: n, Type: c.Type, Start: ClockTime(c.Start), End: ClockTime(c.End),
				URL: WithMediaTime(text.PageURL, floatPtr(c.Start), floatPtr(c.End))})
		}
	}
	if rendered.last < text.Paragraphs-1 {
		out.Next = &archiveReadNext{FromParagraph: rendered.last + 1}
		if aligned {
			out.Next.Chapter = archiveChapterOf(text.Markup, rendered.last+1)
		}
	}
	return marshalToolResult(out)
}

// archiveTimeRange parses start/end; end 0 means to the end.
func archiveTimeRange(startText, endText string) (float64, float64, error) {
	start, err := parseArchiveTime(startText)
	if err != nil {
		return 0, 0, err
	}
	end := 0.0
	if strings.TrimSpace(endText) != "" {
		if end, err = parseArchiveTime(endText); err != nil {
			return 0, 0, err
		}
		if end <= start {
			return 0, 0, llm.NewRecoverableToolError(archiveReadTextName, "wrong_tool_usage: end is not after start", "Give an end time after the start.")
		}
	}
	return start, end, nil
}

var archiveHumanTime = regexp.MustCompile(`^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$`)

// parseArchiveTime reads 10:41, 1:02:05, 10m41s or seconds.
func parseArchiveTime(value string) (float64, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	bad := llm.NewRecoverableToolError(archiveReadTextName, fmt.Sprintf("wrong_tool_usage: time %q is not understood", value), "Use 10:41, 1:02:05, 10m41s or seconds.")
	if value == "" {
		return 0, nil
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds >= 0 {
		return seconds, nil
	}
	if strings.Contains(value, ":") {
		total := 0
		parts := strings.Split(value, ":")
		if len(parts) > 3 {
			return 0, bad
		}
		for _, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 {
				return 0, bad
			}
			total = total*60 + n
		}
		return float64(total), nil
	}
	if m := archiveHumanTime.FindStringSubmatch(value); m != nil && value != "" {
		total := 0
		for i, unit := range []int{3600, 60, 1} {
			if m[i+1] != "" {
				n, _ := strconv.Atoi(m[i+1])
				total += n * unit
			}
		}
		return float64(total), nil
	}
	return 0, bad
}

func archiveParagraphTimes(markup *integration.STTMarkup) map[int]integration.STTParagraph {
	times := make(map[int]integration.STTParagraph, len(markup.Paragraphs))
	for _, p := range markup.Paragraphs {
		times[p.I] = p
	}
	return times
}

type archiveRendered struct {
	text        string
	first, last int
	chapters    []int
}

// renderArchiveText renders paragraphs from..to as a document within maxChars: chapter headings with times, and
// [¶n · time · speaker] for lessons with markup; [¶n] and the document's headings otherwise. Empty paragraphs are
// skipped but keep their numbers.
func renderArchiveText(text *archiveText, from, to, maxChars int, annotations []integration.STTAnnotation, language string) archiveRendered {
	aligned := text.Aligned && text.Markup != nil
	var times map[int]integration.STTParagraph
	annotationsAt := map[int][]integration.STTAnnotation{}
	if aligned {
		times = archiveParagraphTimes(text.Markup)
		paragraphs := append([]integration.STTParagraph(nil), text.Markup.Paragraphs...)
		sort.Slice(paragraphs, func(i, j int) bool { return paragraphs[i].Start < paragraphs[j].Start })
		for _, a := range annotations {
			at := -1
			for _, p := range paragraphs {
				if p.Start <= a.Start {
					at = p.I
				}
			}
			if at >= 0 {
				annotationsAt[at] = append(annotationsAt[at], a)
			}
		}
	}
	var b strings.Builder
	used := 0 // runes written
	out := archiveRendered{first: -1, last: from - 1}
	if text.Source == archiveTextSourceHeard {
		notice := "(automatic speech recognition: the words can contain errors)\n"
		b.WriteString(notice)
		used += utf8.RuneCountInString(notice)
	}
	rendered := false // a paragraph with text was written
	pendingHeading := ""
	chapter := 0
	for _, block := range text.Blocks {
		if block.Heading {
			if !aligned {
				pendingHeading = block.Text
			}
			continue
		}
		if block.P < from {
			pendingHeading = ""
			continue
		}
		if block.P > to {
			break
		}
		if block.Text == "" {
			// Empty paragraphs keep their numbers but take no room.
			if out.first < 0 {
				out.first = block.P
			}
			out.last = block.P
			continue
		}
		var lines []string
		if aligned {
			if n := archiveChapterOf(text.Markup, block.P); n != 0 && n != chapter {
				c := text.Markup.Chapters[n-1]
				heading := fmt.Sprintf("## %d · %s · %s–%s", n, c.Type, ClockTime(c.Start), ClockTime(c.End))
				if title := strings.TrimSpace(c.Title); title != "" {
					heading += " — " + truncateRunes(title, archiveOutlineTitleRune)
				}
				if !rendered && block.P > c.PStart {
					heading += " (continued)"
				}
				lines = append(lines, heading)
				chapter = n
			}
			label := fmt.Sprintf("¶%d", block.P)
			if p, ok := times[block.P]; ok {
				label += " · " + ClockTime(p.Start)
				if speaker := archiveSpeaker(p.Speaker); speaker != "" {
					label += " · " + speaker
				}
			}
			lines = append(lines, "["+label+"] "+block.Text)
			for _, a := range annotationsAt[block.P] {
				title, description := archiveAnnotationText(a, language)
				line := fmt.Sprintf("[%s %s–%s", a.Kind, ClockTime(a.Start), ClockTime(a.End))
				if title != "" {
					line += ": " + title
				}
				if description != "" {
					line += " — " + truncateRunes(description, 300)
				}
				lines = append(lines, line+"]")
			}
		} else {
			if pendingHeading != "" {
				lines = append(lines, "## "+pendingHeading)
			}
			lines = append(lines, fmt.Sprintf("[¶%d] %s", block.P, block.Text))
		}
		pendingHeading = ""
		chunk := strings.Join(lines, "\n") + "\n"
		size := utf8.RuneCountInString(chunk)
		if used+size > maxChars {
			if rendered {
				break
			}
			// A single paragraph longer than the page is cut.
			chunk = truncateRunes(chunk, maxChars-used-2) + "\n"
			size = utf8.RuneCountInString(chunk)
		}
		b.WriteString(chunk)
		used += size
		rendered = true
		if out.first < 0 {
			out.first = block.P
		}
		out.last = block.P
		if aligned && chapter != 0 && !containsInt(out.chapters, chapter) {
			out.chapters = append(out.chapters, chapter)
		}
	}
	if out.first < 0 {
		out.first = from
	}
	out.text = strings.TrimRight(b.String(), "\n")
	return out
}

func containsInt(values []int, value int) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------------------------
// find_in_text

type ArchiveFindInTextTool struct{ reader *archiveTextReader }

type archiveFindMatch struct {
	Paragraph int     `json:"paragraph"`
	Chapter   int     `json:"chapter,omitempty"`
	Start     string  `json:"start,omitempty"`
	End       string  `json:"end,omitempty"`
	Score     float64 `json:"score"`
	Exact     bool    `json:"exact"`
	Context   string  `json:"context"`
	URL       string  `json:"url,omitempty"`
	TextURL   string  `json:"text_url,omitempty"`
}

type archiveFindOutput struct {
	UID               string             `json:"uid"`
	Title             string             `json:"title"`
	Query             string             `json:"query"`
	Language          string             `json:"language"`
	TextSource        string             `json:"text_source"`
	MarkupUnavailable bool               `json:"markup_unavailable,omitempty"`
	Matches           []archiveFindMatch `json:"matches"`
	TotalMatches      int                `json:"total_matches"`
}

func (t *ArchiveFindInTextTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:  archiveFindInTextName,
		Title: "Find in text",
		Description: "Find where words or a phrase occur in one lesson, source or article, without reading it all. " +
			"Returns matches with their paragraph (for read_text from_paragraph), chapter, time in the recording when " +
			"known, a short context, and links that open the place on the site. In Hebrew lessons with markup it also " +
			"finds approximate matches in the recognized speech.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"uid":      map[string]interface{}{"type": "string", "description": "Content unit or library source uid."},
				"query":    map[string]interface{}{"type": "string", "description": fmt.Sprintf("Words or a phrase, up to %d characters, in the text's language.", archiveFindMaxQuery)},
				"language": archiveLanguageProperty("Text language (he, en, ru, ...). Default as read_text."),
				"max_matches": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": archiveFindMax,
					"description": fmt.Sprintf("Default %d.", archiveFindDefault)},
			},
			"required":             []string{"uid", "query"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveFindInTextTool) UsageExplanation() string { return t.Definition().Description }

func (t *ArchiveFindInTextTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	var args struct {
		UID        string `json:"uid"`
		Query      string `json:"query"`
		Language   string `json:"language"`
		MaxMatches int    `json:"max_matches"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveFindInTextName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call find_in_text with {"uid":"...","query":"..."}.`)
	}
	query := strings.Join(strings.Fields(args.Query), " ")
	if query == "" || utf8.RuneCountInString(query) > archiveFindMaxQuery {
		return "", llm.NewRecoverableToolError(archiveFindInTextName, fmt.Sprintf("query is required, up to %d characters", archiveFindMaxQuery), "Give the words or the phrase to find.")
	}
	max := args.MaxMatches
	if max <= 0 {
		max = archiveFindDefault
	}
	if max > archiveFindMax {
		max = archiveFindMax
	}
	text, err := t.reader.text(ctx, archiveFindInTextName, args.UID, args.Language, args.Language)
	if err != nil {
		return "", err
	}
	out := archiveFindOutput{
		UID: text.Unit.Meta.UID, Title: text.Unit.Title, Query: query, Language: text.Language,
		TextSource: text.Source, MarkupUnavailable: text.MarkupUnavailable, Matches: []archiveFindMatch{},
	}
	aligned := text.Aligned && text.Markup != nil
	if aligned && t.reader.stt != nil && text.Language == consts.LANG_HEBREW {
		found, err := t.reader.stt.Find(ctx, text.Unit.Meta.UID, text.Language, query, max)
		if err != nil {
			logArchiveSTTFailure("find", text.Unit.Meta.UID, err)
			out.MarkupUnavailable = true
		} else if found != nil && len(found.Results) > 0 {
			for _, r := range found.Results {
				out.Matches = append(out.Matches, t.sttMatch(text, query, r))
			}
			out.TotalMatches = len(out.Matches)
			return marshalToolResult(out)
		}
		// Nothing heard: the lexical search below also matches parts of words.
	}
	matches := findArchiveText(text, query)
	out.TotalMatches = len(matches)
	if len(matches) > max {
		matches = matches[:max]
	}
	out.Matches = matches
	return marshalToolResult(out)
}

func (t *ArchiveFindInTextTool) sttMatch(text *archiveText, query string, r integration.STTFoundPhrase) archiveFindMatch {
	match := archiveFindMatch{
		Paragraph: -1,
		Start:     ClockTime(r.Start),
		End:       ClockTime(r.End),
		Score:     roundScore(r.Score),
		Exact:     r.Score >= 0.999,
		Context:   r.Context,
		URL:       WithMediaTime(text.PageURL, floatPtr(r.Start), floatPtr(r.End)),
	}
	switch {
	case r.P != nil:
		match.Paragraph = *r.P
	case r.Paragraph != nil:
		match.Paragraph = r.Paragraph.I
	}
	if match.Paragraph >= 0 {
		match.Chapter = archiveChapterOf(text.Markup, match.Paragraph)
	} else {
		match.Chapter = archiveChapterAt(text.Markup, r.Start)
	}
	if r.Source == archiveTextSourceTranscript {
		match.TextURL = WithTextPlace(text.PageURL, text.Unit.Meta.ContentType, query)
	}
	return match
}

func roundScore(v float64) float64 {
	return float64(int(v*1000+0.5)) / 1000
}

// findArchiveText is a lexical search in the text: the whole phrase first (score 1), then paragraphs that hold
// every word (score 0.7), in text order.
func findArchiveText(text *archiveText, query string) []archiveFindMatch {
	phrase := normalizeArchiveText(query)
	words := strings.Fields(phrase)
	if len(words) == 0 {
		return nil
	}
	stems := make([]string, len(words))
	for i, w := range words {
		stems[i] = archiveWordStem(w)
	}
	var times map[int]integration.STTParagraph
	if text.Aligned && text.Markup != nil {
		times = archiveParagraphTimes(text.Markup)
	}
	var exact, partial []archiveFindMatch
	for _, block := range text.Blocks {
		if block.Heading || block.Text == "" {
			continue
		}
		normalized := normalizeArchiveText(block.Text)
		isExact := strings.Contains(normalized, phrase)
		if !isExact {
			all := true
			for _, w := range stems {
				if !strings.Contains(normalized, w) {
					all = false
					break
				}
			}
			if !all {
				continue
			}
		}
		match := archiveFindMatch{Paragraph: block.P, Exact: isExact, Score: 0.7, Context: archiveContext(block.Text, stems[0])}
		if isExact {
			match.Context = archiveContext(block.Text, phrase)
		}
		if isExact {
			match.Score = 1
			match.TextURL = WithTextPlace(text.PageURL, text.Unit.Meta.ContentType, query)
		} else {
			match.TextURL = WithTextPlace(text.PageURL, text.Unit.Meta.ContentType, block.Text)
		}
		if p, ok := times[block.P]; ok {
			match.Start, match.End = ClockTime(p.Start), ClockTime(p.End)
			match.URL = WithMediaTime(text.PageURL, floatPtr(p.Start), floatPtr(p.End))
			match.Chapter = archiveChapterOf(text.Markup, block.P)
		}
		if isExact {
			exact = append(exact, match)
		} else {
			partial = append(partial, match)
		}
	}
	return append(exact, partial...)
}

// archiveWordStem drops the last letters of a long word so that inflected forms match (свобода / свободы,
// חברים / חבר): a crude stem for a lexical search over one document.
func archiveWordStem(word string) string {
	runes := []rune(word)
	switch {
	case len(runes) >= 6:
		return string(runes[:len(runes)-2])
	case len(runes) == 5:
		return string(runes[:4])
	default:
		return word
	}
}

// normalizeArchiveText lowercases and drops Hebrew points and punctuation, so a query matches the text with or
// without niqqud.
func normalizeArchiveText(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		switch {
		case r >= 0x0591 && r <= 0x05C7 && r != 0x05BE:
			continue
		case r == 'ё':
			b.WriteRune('е')
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// archiveContext is a window of the paragraph around the first occurrence of word (normalized).
func archiveContext(text, word string) string {
	runes := []rune(text)
	if len(runes) <= 2*archiveFindContextRunes {
		return text
	}
	// The normalized letters with their positions in the original, points and punctuation left out.
	var letters []rune
	var positions []int
	space := true
	for i, r := range runes {
		lower := unicode.ToLower(r)
		switch {
		case lower >= 0x0591 && lower <= 0x05C7 && lower != 0x05BE:
			continue
		case lower == 'ё':
			lower = 'е'
		}
		if unicode.IsLetter(lower) || unicode.IsDigit(lower) {
			letters, positions, space = append(letters, lower), append(positions, i), false
		} else if !space {
			letters, positions, space = append(letters, ' '), append(positions, i), true
		}
	}
	at := 0
	if i := strings.Index(string(letters), word); i >= 0 {
		at = positions[utf8.RuneCountInString(string(letters)[:i])]
	}
	start, end := at-archiveFindContextRunes, at+archiveFindContextRunes
	if start < 0 {
		start, end = 0, 2*archiveFindContextRunes
	}
	if end > len(runes) {
		start, end = len(runes)-2*archiveFindContextRunes, len(runes)
	}
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out += "…"
	}
	return out
}
