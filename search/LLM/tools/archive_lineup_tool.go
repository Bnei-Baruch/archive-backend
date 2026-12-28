package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// workshop_lineup collects the parts of a short workshop on a topic: clips to open with, and questions that were
// asked in real workshops, word for word from the transcripts. No model runs here and nothing is written: the
// client's model (or the user) picks one clip and one question.

const (
	archiveLineupToolName        = "workshop_lineup"
	archiveLineupDefaultMinutes  = 15
	archiveLineupMinMinutes      = 5
	archiveLineupMaxMinutes      = 60
	archiveLineupMinClipSeconds  = 30
	archiveLineupClips           = 5
	archiveLineupQuestions       = 6
	archiveLineupPerUnit         = 2 // questions of one lesson
	archiveLineupClipPool        = 20
	archiveLineupTexts           = 12 // transcripts opened per language
	archiveLineupParallel        = 6
	archiveLineupMinQuestionRune = 15
	archiveLineupMaxQuestionRune = 600
)

// archiveWorkshopWords is how transcripts of a language name a workshop. Other languages use the Hebrew ones.
var archiveWorkshopWords = map[string]string{
	consts.LANG_HEBREW: "סדנה", consts.LANG_RUSSIAN: "семинар", consts.LANG_ENGLISH: "workshop",
}

type ArchiveLineupTool struct {
	gather   llm.ReasoningTool // ArchiveGatherTool
	units    llm.ReasoningTool // ArchiveUnitsTool
	embedder llm.TextEmbedder  // nil: questions keep the order of the search
	text     func(ctx context.Context, uid, language, uiLanguage string) (*archiveText, error)
}

func NewArchiveLineupTool(db *sql.DB, docs ArchiveDocuments, links SiteLinks, gather, units llm.ReasoningTool, embedder llm.TextEmbedder) *ArchiveLineupTool {
	reader := newArchiveTextReader(db, docs, nil, links) // no markup: only the paragraphs are needed
	return &ArchiveLineupTool{gather: gather, units: units, embedder: embedder,
		text: func(ctx context.Context, uid, language, uiLanguage string) (*archiveText, error) {
			return reader.text(ctx, archiveLineupToolName, uid, language, uiLanguage)
		}}
}

type archiveLineupArgs struct {
	Topic       string `json:"topic"`
	HebrewTopic string `json:"hebrew_topic"`
	Minutes     int    `json:"minutes"`
	Language    string `json:"language"`
}

type archiveLineupClip struct {
	UID             string                        `json:"uid"`
	Title           string                        `json:"title"`
	Description     string                        `json:"description,omitempty"`
	Date            string                        `json:"date,omitempty"`
	Duration        string                        `json:"duration"`
	WorkshopMinutes int                           `json:"workshop_minutes"`
	MediaLanguages  []string                      `json:"media_languages,omitempty"`
	Lecturers       []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	URL             string                        `json:"url"`
}

type archiveLineupQuestion struct {
	Text        string `json:"text"`
	Language    string `json:"language"`
	UID         string `json:"uid"`
	Title       string `json:"title"`
	ContentType string `json:"content_type,omitempty"`
	Date        string `json:"date,omitempty"`
	URL         string `json:"url"`

	similarity float64
}

type archiveLineupOutput struct {
	Topic     string                  `json:"topic"`
	Minutes   int                     `json:"minutes"`
	Clips     []archiveLineupClip     `json:"clips"`
	Questions []archiveLineupQuestion `json:"questions"`
	Notes     []string                `json:"notes,omitempty"`
}

func (t *ArchiveLineupTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:  archiveLineupToolName,
		Title: "Workshop lineup",
		Description: "Parts for a short workshop (lineup) on a topic: one clip to watch and one question to discuss in " +
			"the ten. Returns several short clips, each with the minutes it leaves for the workshop, and several " +
			"questions that were asked in real workshops, word for word from the lesson transcripts, with links. A " +
			"lineup is one clip and one question that fit each other. Some clips may be songs or off the topic. The " +
			"questions are quotes: a translated or newly written question is not from the archive.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"topic": map[string]interface{}{"type": "string", "description": "Topic of the workshop, in the user's words."},
				"hebrew_topic": map[string]interface{}{"type": "string",
					"description": "The topic in Hebrew, when topic is in another language: most workshops and clips are in Hebrew."},
				"minutes": map[string]interface{}{"type": "integer", "minimum": archiveLineupMinMinutes, "maximum": archiveLineupMaxMinutes,
					"description": fmt.Sprintf("Length of the whole lineup, default %d. The clip takes at most a third.", archiveLineupDefaultMinutes)},
				"language": archiveLanguageProperty("Language of the workshop (he, en, ru, es, ...): clips and questions in it come first."),
			},
			"required":             []string{"topic"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveLineupTool) UsageExplanation() string { return t.Definition().Description }

func (t *ArchiveLineupTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	var args archiveLineupArgs
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveLineupToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call workshop_lineup with {"topic":"..."}.`)
	}
	args.Topic, args.HebrewTopic = strings.TrimSpace(args.Topic), strings.TrimSpace(args.HebrewTopic)
	args.Language = strings.ToLower(strings.TrimSpace(args.Language))
	if args.Topic == "" {
		return "", llm.NewRecoverableToolError(archiveLineupToolName, "topic is required", "Give the topic of the workshop.")
	}
	if args.Minutes == 0 {
		args.Minutes = archiveLineupDefaultMinutes
	}
	if args.Minutes < archiveLineupMinMinutes || args.Minutes > archiveLineupMaxMinutes {
		return "", llm.NewRecoverableToolError(archiveLineupToolName, fmt.Sprintf("minutes must be %d-%d", archiveLineupMinMinutes, archiveLineupMaxMinutes), "Give the length of the whole lineup in minutes.")
	}

	out := archiveLineupOutput{Topic: args.Topic, Minutes: args.Minutes, Clips: []archiveLineupClip{}, Questions: []archiveLineupQuestion{}}
	var clipsErr, questionsErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer recoverArchiveLineup(&clipsErr)
		out.Clips, clipsErr = t.clips(ctx, args)
	}()
	go func() {
		defer wg.Done()
		defer recoverArchiveLineup(&questionsErr)
		out.Questions, questionsErr = t.questions(ctx, args)
	}()
	wg.Wait()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if clipsErr != nil && questionsErr != nil {
		return "", clipsErr
	}
	for _, part := range []struct {
		name  string
		err   error
		empty bool
	}{{"clips", clipsErr, len(out.Clips) == 0}, {"workshop questions", questionsErr, len(out.Questions) == 0}} {
		if part.err != nil {
			log.Printf("workshop_lineup: %s: %v", part.name, part.err)
			out.Notes = append(out.Notes, "the search for "+part.name+" failed; try again later")
		} else if part.empty {
			out.Notes = append(out.Notes, "no "+part.name+" found on this topic; try a broader topic, or give hebrew_topic")
		}
	}
	return marshalToolResult(out)
}

func recoverArchiveLineup(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("workshop_lineup: panic: %v", r)
	}
}

func (t *ArchiveLineupTool) runGather(ctx context.Context, args archiveGatherArgs) ([]archiveGatherItem, error) {
	var out archiveGatherOutput
	if err := executeArchiveTool(ctx, t.gather, args, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// executeArchiveTool calls another public tool and decodes its output.
func executeArchiveTool(ctx context.Context, tool llm.ReasoningTool, args, out interface{}) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	text, err := tool.Execute(ctx, raw)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), out)
}

// clips are the closest clips that take at most a third of the time; those in the language first.
func (t *ArchiveLineupTool) clips(ctx context.Context, args archiveLineupArgs) ([]archiveLineupClip, error) {
	search := archiveGatherArgs{Query: args.Topic, ContentTypes: []string{consts.CT_CLIP}, Language: args.Language, Size: archiveLineupClipPool}
	if args.HebrewTopic != "" {
		search.AlternativeQueries = []string{args.HebrewTopic}
	}
	found, err := t.runGather(ctx, search)
	clips := []archiveLineupClip{}
	if err != nil || len(found) == 0 {
		return clips, err
	}
	uids := make([]string, 0, len(found))
	for _, item := range found {
		if item.Type == archiveResultTypeContentUnit {
			uids = append(uids, item.UID)
		}
	}
	if len(uids) == 0 {
		return clips, nil
	}
	var details archiveUnitsOutput
	if err := executeArchiveTool(ctx, t.units, archiveUnitsArgs{UIDs: uids, Language: args.Language}, &details); err != nil {
		return clips, err
	}
	var other []archiveLineupClip
	for _, unit := range details.Units {
		if unit.Duration < archiveLineupMinClipSeconds || unit.Duration > float64(args.Minutes*60/3) {
			continue
		}
		clip := archiveLineupClip{
			UID: unit.UID, Title: unit.Title, Description: truncateRunes(unit.Description, archiveGatherTextRunes),
			Date: unit.Date, Duration: ClockTime(unit.Duration), WorkshopMinutes: (args.Minutes*60 - int(unit.Duration)) / 60,
			MediaLanguages: unit.MediaLanguages, Lecturers: unit.Lecturers, URL: unit.URL,
		}
		if args.Language == "" || containsString(unit.MediaLanguages, args.Language) {
			clips = append(clips, clip)
		} else {
			other = append(other, clip)
		}
	}
	clips = append(clips, other...)
	if len(clips) > archiveLineupClips {
		clips = clips[:archiveLineupClips]
	}
	return clips, nil
}

// questions are the closest questions of real workshops: in the language of the lineup, then the Hebrew ones.
func (t *ArchiveLineupTool) questions(ctx context.Context, args archiveLineupArgs) ([]archiveLineupQuestion, error) {
	type search struct{ topic, language string }
	var searches []search
	if _, ok := archiveWorkshopWords[args.Language]; ok {
		topic := args.Topic
		if args.Language == consts.LANG_HEBREW {
			topic = firstNonEmpty(args.HebrewTopic, args.Topic)
		}
		searches = append(searches, search{topic, args.Language})
	}
	if args.Language != consts.LANG_HEBREW {
		searches = append(searches, search{firstNonEmpty(args.HebrewTopic, args.Topic), consts.LANG_HEBREW})
	}

	ret := []archiveLineupQuestion{}
	failed := 0
	var firstErr error
	for _, s := range searches {
		found, err := t.languageQuestions(ctx, s.topic, s.language, args.Language)
		if err != nil {
			if ctx.Err() != nil {
				return ret, ctx.Err()
			}
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("workshop_lineup: questions in %s: %v", s.language, err)
			continue
		}
		ret = append(ret, found...)
	}
	if failed == len(searches) {
		return ret, firstErr
	}
	// Keep both languages.
	if len(ret) > archiveLineupQuestions {
		ret = balanceArchiveLineup(ret, archiveLineupQuestions)
	}
	return ret, nil
}

// balanceArchiveLineup cuts the list to size, taking the languages in turn and keeping their order.
func balanceArchiveLineup(questions []archiveLineupQuestion, size int) []archiveLineupQuestion {
	var order []string
	byLanguage := map[string][]archiveLineupQuestion{}
	for _, q := range questions {
		if _, ok := byLanguage[q.Language]; !ok {
			order = append(order, q.Language)
		}
		byLanguage[q.Language] = append(byLanguage[q.Language], q)
	}
	take := map[string]int{}
	for taken := 0; taken < size && taken < len(questions); {
		for _, language := range order {
			if taken < size && take[language] < len(byLanguage[language]) {
				take[language]++
				taken++
			}
		}
	}
	ret := make([]archiveLineupQuestion, 0, size)
	for _, language := range order {
		ret = append(ret, byLanguage[language][:take[language]]...)
	}
	return ret
}

func (t *ArchiveLineupTool) languageQuestions(ctx context.Context, topic, language, uiLanguage string) ([]archiveLineupQuestion, error) {
	units, err := t.runGather(ctx, archiveGatherArgs{Query: archiveWorkshopWords[language] + " " + topic,
		ResultTypes: []string{archiveResultTypeContentUnit}, Language: language, Size: archiveGatherMaxSize})
	if err != nil {
		return nil, err
	}
	// Units found by their words hold the workshop word itself: open them first.
	sort.SliceStable(units, func(i, j int) bool {
		return containsString(units[i].FoundBy, "0") && !containsString(units[j].FoundBy, "0")
	})
	if len(units) > archiveLineupTexts {
		units = units[:archiveLineupTexts]
	}
	found := make([][]archiveLineupQuestion, len(units))
	slots := make(chan struct{}, archiveLineupParallel)
	var wg sync.WaitGroup
	for i, unit := range units {
		wg.Add(1)
		go func(i int, unit archiveGatherItem) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			var err error
			defer func() {
				var recoverable *llm.RecoverableToolError
				if err != nil && ctx.Err() == nil && !errors.As(err, &recoverable) {
					log.Printf("workshop_lineup: text of %s: %v", unit.UID, err)
				}
			}()
			defer recoverArchiveLineup(&err)
			var text *archiveText
			if text, err = t.text(ctx, unit.UID, language, uiLanguage); err != nil {
				return // no text in this language, or the file cannot be read: the others are enough
			}
			for _, question := range archiveWorkshopQuestions(text.Blocks) {
				found[i] = append(found[i], archiveLineupQuestion{
					Text: question, Language: language, UID: unit.UID, Title: firstNonEmpty(text.Unit.Title, unit.Title),
					ContentType: unit.ContentType, Date: unit.Date, URL: WithTextPlace(text.PageURL, unit.ContentType, question),
				})
			}
		}(i, unit)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var questions []archiveLineupQuestion
	seen := map[string]bool{}
	for _, list := range found {
		for _, q := range list {
			if key := normalizeArchiveText(q.Text); !seen[key] {
				seen[key] = true
				questions = append(questions, q)
			}
		}
	}
	t.rank(ctx, topic, questions)
	ret := []archiveLineupQuestion{}
	perUnit := map[string]int{}
	for _, q := range questions {
		if perUnit[q.UID]++; perUnit[q.UID] <= archiveLineupPerUnit && len(ret) < archiveLineupQuestions {
			ret = append(ret, q)
		}
	}
	return ret, nil
}

// rank orders the questions by their embedding similarity to the topic, best effort.
func (t *ArchiveLineupTool) rank(ctx context.Context, topic string, questions []archiveLineupQuestion) {
	if t.embedder == nil || len(questions) < 2 {
		return
	}
	texts := []string{topic}
	for _, q := range questions {
		texts = append(texts, q.Text)
	}
	vectors, _, err := t.embedder.Embed(ctx, texts)
	if err != nil || len(vectors) != len(texts) {
		log.Printf("workshop_lineup: embeddings failed: %v", err)
		return
	}
	for i := range questions {
		questions[i].similarity = llm.CosineSimilarity(vectors[0], vectors[i+1])
	}
	sort.SliceStable(questions, func(i, j int) bool { return questions[i].similarity > questions[j].similarity })
}

var (
	// "סדנה" alone in a paragraph: the question follows, up to a "*" paragraph.
	archiveWorkshopHeading = regexp.MustCompile(`^סדנה\s*\d*\s*[:.]?$`)
	// "Вопрос семинара: ..." holds the question itself.
	archiveWorkshopLabel = regexp.MustCompile(`(?i)^(?:вопрос (?:для )?семинара|workshop question|שאלה לסדנה|שאלת הסדנה)\s*:\s*(.+)$`)
	// "Семинар (04:56-07:41)" stands where the workshop took place: the question is asked just before it.
	archiveWorkshopPlace = regexp.MustCompile(`(?i)^(?:семинар|workshop)\s*:?\s*\([\d:]+(?:\s*[-–]\s*[\d:]+)?\)\s*\.?$`)
	// "М. Лайтман: (04:37) " before the words.
	archiveSpeechPrefix = regexp.MustCompile(`^(?:[^:?!]{1,40}:\s*)?(?:\([\d:]+\)\s*)?`)
	// " (10:12)" after them.
	archiveSpeechSuffix = regexp.MustCompile(`\s*\([\d:]+\)$`)
	archiveSeparator    = regexp.MustCompile(`^[*\s]+$`)
)

// archiveWorkshopQuestions takes the workshop questions out of a transcript, word for word.
func archiveWorkshopQuestions(blocks []archiveTextBlock) []string {
	var paragraphs []string
	for _, b := range blocks {
		if text := strings.TrimSpace(b.Text); text != "" {
			paragraphs = append(paragraphs, text)
		}
	}
	var ret []string
	add := func(text string) {
		text = archiveSpeechSuffix.ReplaceAllString(text, "")
		if n := len([]rune(text)); n >= archiveLineupMinQuestionRune && n <= archiveLineupMaxQuestionRune {
			ret = append(ret, text)
		}
	}
	for i, p := range paragraphs {
		switch {
		case archiveWorkshopLabel.MatchString(p):
			add(strings.TrimSpace(archiveWorkshopLabel.FindStringSubmatch(p)[1]))
		case archiveWorkshopHeading.MatchString(p):
			if i+1 < len(paragraphs) && !archiveSeparator.MatchString(paragraphs[i+1]) {
				add(paragraphs[i+1])
			}
		case archiveWorkshopPlace.MatchString(p):
			if i > 0 && !archiveWorkshopLabel.MatchString(paragraphs[i-1]) {
				add(archiveLastQuestion(strings.TrimSpace(archiveSpeechPrefix.ReplaceAllString(paragraphs[i-1], ""))))
			}
		}
	}
	return ret
}

// archiveLastQuestion is the end of a speech from its last question on, with the sentences before it that fit; ""
// when nothing is asked.
func archiveLastQuestion(speech string) string {
	if !strings.Contains(speech, "?") {
		return ""
	}
	if len([]rune(speech)) <= archiveLineupMaxQuestionRune/2 {
		return speech
	}
	end := strings.LastIndex(speech, "?") + 1
	head := speech[:end]
	start := end
	// Go back sentence by sentence while the fragment stays short.
	for start > 0 {
		cut := strings.LastIndexAny(strings.TrimRight(head[:start], " .?!…"), ".?!…")
		next := 0
		if cut >= 0 {
			next = cut + 1
			for next < start && !isRuneStart(head[next]) {
				next++
			}
		}
		if start != end && len([]rune(head[next:])) > archiveLineupMaxQuestionRune/2 {
			break
		}
		start = next
	}
	return strings.TrimSpace(head[start:])
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
