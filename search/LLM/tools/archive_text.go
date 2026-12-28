package tools

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// Texts and lesson markup for the public reading tools (get_lesson_outline, read_text, find_in_text); design in
// docs/mcp-server.md, "Texts and lesson markup". The text is the doc2html of a public file (what the site shows,
// human-approved); a lesson without one falls back to the words archive-stt heard. archive-stt adds chapters,
// speakers and times when its paragraph indexes are those of the text: they count the <p> of doc2html.

const (
	archiveTextCacheTTL      = time.Hour
	archiveTextCacheMaxBytes = 32 << 20
	archiveSTTCacheTTL       = 10 * time.Minute
	archiveSTTCacheMaxBytes  = 8 << 20

	archiveTextSourceTranscript = "transcript"
	archiveTextSourceText       = "text"
	archiveTextSourceHeard      = "speech_recognition"
)

var (
	archiveHTMLParagraph = regexp.MustCompile(`(?is)<p\b[^>]*>(.*?)</p>`) // as archive-stt's TranscriptParagraphs
	archiveHTMLHeading   = regexp.MustCompile(`(?is)<h[1-6]\b[^>]*>(.*?)</h[1-6]>`)
	archiveHTMLTag       = regexp.MustCompile(`<[^>]+>`)
)

// ArchiveDocuments fetches a document file as the site shows it (archive-unzip doc2html).
type ArchiveDocuments interface {
	Doc2HTML(ctx context.Context, fileUID string) (string, error)
}

// ArchiveLessonMarkup reads archive-stt; *integration.ArchiveSTT implements it.
type ArchiveLessonMarkup interface {
	Markup(ctx context.Context, uid string) (*integration.STTMarkup, error)
	Annotations(ctx context.Context, uid string) ([]integration.STTAnnotation, error)
	Find(ctx context.Context, uid, language, phrase string, limit int) (*integration.STTFound, error)
	Segments(ctx context.Context, uid, language string) (*integration.STTSegments, error)
}

// archiveTextReader is shared by the three reading tools: unit lookups with access checks, documents, markup, and
// their caches.
type archiveTextReader struct {
	db     *sql.DB
	docs   ArchiveDocuments
	stt    ArchiveLessonMarkup // nil: no markup
	links  SiteLinks
	titles semanticSearchUnitLoader // source titles as a path ("Author > Book > Part")

	docCache *archiveCache
	sttCache *archiveCache

	// unitLoader and fileLoader default to SQL; tests replace them.
	unitLoader func(ctx context.Context, uid, language string) (*archiveTextUnit, error)
	fileLoader func(ctx context.Context, uid string) ([]archiveTextFile, error)
}

func newArchiveTextReader(db *sql.DB, docs ArchiveDocuments, stt ArchiveLessonMarkup, links SiteLinks) *archiveTextReader {
	r := &archiveTextReader{
		db:       db,
		docs:     docs,
		stt:      stt,
		links:    links,
		titles:   &sqlSemanticSearchUnitLoader{db: db},
		docCache: newArchiveCache(archiveTextCacheMaxBytes, archiveTextCacheTTL),
		sttCache: newArchiveCache(archiveSTTCacheMaxBytes, archiveSTTCacheTTL),
	}
	r.unitLoader = r.loadUnitSQL
	r.fileLoader = r.loadFilesSQL
	return r
}

// archiveTextUnit is a public unit with what the reading tools show about it.
type archiveTextUnit struct {
	Meta        archiveUnitMeta
	Title       string
	Collections []archiveCollectionMeta
	Lecturers   []llm.ReasoningSearchLecturer
}

type archiveTextFile struct {
	UID        string
	Language   string
	Name       string
	InsertType string
}

// archiveTextBlock is a paragraph (P: index of its <p> in doc2html, or of the heard paragraph) or a heading (P -1).
type archiveTextBlock struct {
	P       int
	Heading bool
	Text    string
}

// archiveText is the text of a unit in one language, with the markup when its paragraph indexes are the text's.
type archiveText struct {
	Unit               *archiveTextUnit
	Kind               string // lesson | source | article | text
	Language           string
	AvailableLanguages []string
	Source             string // transcript | text | speech_recognition
	Blocks             []archiveTextBlock
	Paragraphs         int // <p> count; paragraph indexes are 0..Paragraphs-1
	Markup             *integration.STTMarkup
	Aligned            bool // Markup paragraph indexes are those of Blocks
	MarkupUnavailable  bool
	PageURL            string
}

const archiveTextNotFoundGuidance = "Check the uid: use a content unit or library source uid from search, semantic_search or get_units."

func archiveTextNotFound(tool, uid string) error {
	return llm.NewRecoverableToolError(tool, fmt.Sprintf("not_found: no public unit or source %q", uid), archiveTextNotFoundGuidance)
}

func (r *archiveTextReader) loadUnitSQL(ctx context.Context, uid, language string) (*archiveTextUnit, error) {
	if r.db == nil {
		return nil, fmt.Errorf("reading tools: db is nil")
	}
	units, err := loadArchiveUnits(ctx, r.db, []string{uid}, language)
	if err != nil {
		return nil, err
	}
	meta, ok := units[uid]
	if !ok {
		return nil, nil
	}
	unit := &archiveTextUnit{Meta: meta, Title: meta.Title}
	if meta.ContentType == consts.CT_SOURCE {
		titled, err := r.titles.LoadPublicUnits(ctx, []string{uid}, language)
		if err != nil {
			return nil, err
		}
		unit.Title = firstNonEmpty(titled[uid].Name, meta.Title)
		return unit, nil
	}
	collections, err := loadArchiveUnitCollections(ctx, r.db, []int64{meta.ID}, language)
	if err != nil {
		return nil, err
	}
	unit.Collections = collections[meta.ID]
	lecturers, err := loadContentUnitLecturers(ctx, r.db, []string{uid}, language)
	if err != nil {
		return nil, err
	}
	unit.Lecturers = lecturers[uid]
	return unit, nil
}

// archiveTextFilesQuery lists the public document files of a public unit, the preferred file of each language first:
// tamlil (the edited transcript), then akladot, then other insert types, then none; the newest first.
const archiveTextFilesQuery = `
SELECT f.uid, f.language, f.name, COALESCE(f.properties->>'insert_type', '')
FROM files f
JOIN content_units cu ON cu.id = f.content_unit_id
WHERE cu.uid = $1
  AND cu.secure = $2 AND cu.published IS TRUE
  AND f.secure = $2 AND f.published IS TRUE AND f.removed_at IS NULL
  AND f.name ~* '\.docx?$'
  AND f.name NOT LIKE '%tzitutim.do%'
  AND f.name NOT LIKE '%quotation.do%'
  AND f.language NOT IN ('zz', 'xx')
ORDER BY f.language,
  CASE COALESCE(f.properties->>'insert_type', '')
    WHEN 'tamlil' THEN 1
    WHEN 'akladot' THEN 2
    WHEN '' THEN 4
    ELSE 3
  END,
  f.created_at DESC,
  f.name`

func (r *archiveTextReader) loadFilesSQL(ctx context.Context, uid string) ([]archiveTextFile, error) {
	rows, err := r.db.QueryContext(ctx, archiveTextFilesQuery, uid, consts.SEC_PUBLIC)
	if err != nil {
		return nil, fmt.Errorf("text files lookup failed: %w", err)
	}
	defer rows.Close()
	var files []archiveTextFile
	for rows.Next() {
		var f archiveTextFile
		if err := rows.Scan(&f.UID, &f.Language, &f.Name, &f.InsertType); err != nil {
			return nil, fmt.Errorf("text files scan failed: %w", err)
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// unitKind names what a unit is for the reader.
func archiveUnitKind(contentType string) string {
	switch {
	case videoUnitTypes[contentType]:
		return "lesson"
	case contentType == consts.CT_SOURCE:
		return "source"
	case contentType == consts.CT_ARTICLE:
		return "article"
	default:
		return "text"
	}
}

// pageURL links the unit page in the UI language, the text in its language.
func (r *archiveTextReader) pageURL(unit *archiveTextUnit, uiLanguage, textLanguage string) string {
	if unit.Meta.ContentType == consts.CT_SOURCE {
		return r.links.Source(uiLanguage, unit.Meta.UID, textLanguage)
	}
	_, link := archiveUnitCollectionsAndURL(r.links, uiLanguage, unit.Meta, unit.Collections, textLanguage)
	return link
}

// markup returns the lesson's archive-stt markup (nil without one); unavailable when archive-stt failed.
func (r *archiveTextReader) markup(ctx context.Context, uid string) (markup *integration.STTMarkup, unavailable bool) {
	if r.stt == nil {
		return nil, false
	}
	key := "markup:" + uid
	if cached, ok := r.sttCache.get(key); ok {
		markup, _ = cached.(*integration.STTMarkup)
		return markup, false
	}
	markup, err := r.stt.Markup(ctx, uid)
	if err != nil {
		llm.LogIfDeb(ctx, "reading tools: archive-stt markup %s: %v", uid, err)
		logArchiveSTTFailure("markup", uid, err)
		return nil, true
	}
	size := 64
	if markup != nil {
		size += len(markup.Paragraphs)*64 + len(markup.Chapters)*256
		for _, p := range markup.Paragraphs {
			if p.Text != nil {
				size += len(*p.Text)
			}
		}
	}
	r.sttCache.set(key, markup, size)
	return markup, false
}

func (r *archiveTextReader) annotations(ctx context.Context, uid string) ([]integration.STTAnnotation, bool) {
	if r.stt == nil {
		return nil, false
	}
	key := "annotations:" + uid
	if cached, ok := r.sttCache.get(key); ok {
		annotations, _ := cached.([]integration.STTAnnotation)
		return annotations, false
	}
	annotations, err := r.stt.Annotations(ctx, uid)
	if err != nil {
		logArchiveSTTFailure("annotations", uid, err)
		return nil, true
	}
	size := 64
	for _, a := range annotations {
		size += 128
		for _, text := range a.Texts {
			size += len(text.Title) + len(text.Description)
		}
	}
	r.sttCache.set(key, annotations, size)
	return annotations, false
}

func (r *archiveTextReader) segments(ctx context.Context, uid, language string) (*integration.STTSegments, bool) {
	if r.stt == nil {
		return nil, false
	}
	key := "segments:" + uid + "|" + language
	if cached, ok := r.sttCache.get(key); ok {
		segments, _ := cached.(*integration.STTSegments)
		return segments, false
	}
	segments, err := r.stt.Segments(ctx, uid, language)
	if err != nil {
		logArchiveSTTFailure("segments", uid, err)
		return nil, true
	}
	size := 64
	if segments != nil {
		size += len(segments.Segments) * 96
	}
	r.sttCache.set(key, segments, size)
	return segments, false
}

func logArchiveSTTFailure(what, uid string, err error) {
	// Details stay in the server log; tools answer without the markup.
	log.Printf("reading tools: archive-stt %s of %s failed: %v", what, uid, err)
}

// document returns the paragraphs and headings of a file's doc2html, cached per file.
func (r *archiveTextReader) document(ctx context.Context, fileUID string) ([]archiveTextBlock, int, error) {
	if cached, ok := r.docCache.get(fileUID); ok {
		doc := cached.(archiveParsedDocument)
		return doc.blocks, doc.paragraphs, nil
	}
	if r.docs == nil {
		return nil, 0, fmt.Errorf("reading tools: document service is not configured")
	}
	body, err := r.docs.Doc2HTML(ctx, fileUID)
	if err != nil {
		return nil, 0, fmt.Errorf("doc2html %s: %w", fileUID, err)
	}
	blocks, paragraphs := parseArchiveHTML(body)
	size := 128
	for _, b := range blocks {
		size += len(b.Text) + 32
	}
	r.docCache.set(fileUID, archiveParsedDocument{blocks: blocks, paragraphs: paragraphs}, size)
	return blocks, paragraphs, nil
}

type archiveParsedDocument struct {
	blocks     []archiveTextBlock
	paragraphs int
}

// parseArchiveHTML returns the paragraphs (every <p>, empty ones counted, as archive-stt counts them) and the
// headings between them, in document order.
func parseArchiveHTML(body string) ([]archiveTextBlock, int) {
	type located struct {
		start, end int
		block      archiveTextBlock
	}
	var items []located
	paragraphs := archiveHTMLParagraph.FindAllStringSubmatchIndex(body, -1)
	for i, m := range paragraphs {
		items = append(items, located{m[0], m[1], archiveTextBlock{P: i, Text: archiveHTMLText(body[m[2]:m[3]])}})
	}
	for _, m := range archiveHTMLHeading.FindAllStringSubmatchIndex(body, -1) {
		text := archiveHTMLText(body[m[2]:m[3]])
		if text == "" {
			continue
		}
		inside := false
		for _, p := range paragraphs {
			if m[0] >= p[0] && m[0] < p[1] {
				inside = true
				break
			}
		}
		if !inside {
			items = append(items, located{m[0], m[1], archiveTextBlock{P: -1, Heading: true, Text: text}})
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].start < items[j].start })
	blocks := make([]archiveTextBlock, 0, len(items))
	for _, item := range items {
		blocks = append(blocks, item.block)
	}
	return blocks, len(paragraphs)
}

func archiveHTMLText(fragment string) string {
	return strings.Join(strings.Fields(html.UnescapeString(archiveHTMLTag.ReplaceAllString(fragment, " "))), " ")
}

// archiveTextLanguages lists the languages with a text: the document files', and the markup's when it was built from
// the audio (heard words) without a file in that language.
func archiveTextLanguages(files []archiveTextFile, markup *integration.STTMarkup) []string {
	seen := map[string]bool{}
	var languages []string
	for _, f := range files {
		if !seen[f.Language] {
			seen[f.Language] = true
			languages = append(languages, f.Language)
		}
	}
	if markup != nil && markup.Transcript == nil && markup.Language != "" && !seen[markup.Language] && archiveMarkupHasText(markup) {
		languages = append(languages, markup.Language)
	}
	sortStringsByPreference(languages, []string{consts.LANG_HEBREW, consts.LANG_ENGLISH, consts.LANG_RUSSIAN})
	return languages
}

func archiveMarkupHasText(markup *integration.STTMarkup) bool {
	for _, p := range markup.Paragraphs {
		if p.Text != nil && strings.TrimSpace(*p.Text) != "" {
			return true
		}
	}
	return false
}

// text loads a unit's text in language ("" picks the default: the markup's, the original, then he / en / ru).
func (r *archiveTextReader) text(ctx context.Context, tool, uid, language, uiLanguage string) (*archiveText, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return nil, llm.NewRecoverableToolError(tool, "uid is required", archiveTextNotFoundGuidance)
	}
	unit, err := r.unitLoader(ctx, uid, normalizePostgreSQLToolLanguage(firstNonEmpty(uiLanguage, language)))
	if err != nil {
		return nil, err
	}
	if unit == nil {
		return nil, archiveTextNotFound(tool, uid)
	}
	files, err := r.fileLoader(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := &archiveText{Unit: unit, Kind: archiveUnitKind(unit.Meta.ContentType)}
	if out.Kind == "lesson" {
		out.Markup, out.MarkupUnavailable = r.markup(ctx, uid)
	}
	out.AvailableLanguages = archiveTextLanguages(files, out.Markup)
	if len(out.AvailableLanguages) == 0 {
		return nil, llm.NewRecoverableToolError(tool, fmt.Sprintf("no_text: unit %q has no public text", uid),
			"This unit has no text (only media). Use get_units for its details and page link.")
	}

	language = strings.ToLower(strings.TrimSpace(language))
	if language != "" {
		if !containsString(out.AvailableLanguages, language) {
			return nil, llm.NewRecoverableToolError(tool, fmt.Sprintf("language_unavailable: no %s text; available: %s", language, strings.Join(out.AvailableLanguages, ", ")),
				"Call again with one of the available languages.")
		}
	} else {
		candidates := []string{unit.Meta.OriginalLanguage, consts.LANG_HEBREW, consts.LANG_ENGLISH, consts.LANG_RUSSIAN}
		if out.Markup != nil {
			candidates = append([]string{out.Markup.Language}, candidates...)
		}
		for _, candidate := range candidates {
			if candidate != "" && containsString(out.AvailableLanguages, candidate) {
				language = candidate
				break
			}
		}
		if language == "" {
			language = out.AvailableLanguages[0]
		}
	}
	out.Language = language
	if uiLanguage == "" && normalizePostgreSQLToolLanguage(language) != normalizePostgreSQLToolLanguage("") {
		// Titles in the text's language when no other was asked for.
		if titled, err := r.unitLoader(ctx, uid, normalizePostgreSQLToolLanguage(language)); err != nil {
			return nil, err
		} else if titled != nil {
			out.Unit, unit = titled, titled
		}
	}
	out.PageURL = r.pageURL(unit, firstNonEmpty(uiLanguage, language), language)

	var file *archiveTextFile
	for i := range files {
		if files[i].Language == language {
			file = &files[i]
			break
		}
	}
	markupHere := out.Markup != nil && out.Markup.Language == language
	if markupHere && out.Markup.Transcript != nil {
		// The markup's paragraphs are those of its transcript file: read that one when it is still public.
		for i := range files {
			if files[i].Language == language && files[i].UID == out.Markup.Transcript.FileUID {
				file, out.Aligned = &files[i], true
				break
			}
		}
	}
	switch {
	case file != nil:
		out.Blocks, out.Paragraphs, err = r.document(ctx, file.UID)
		if err != nil {
			return nil, err
		}
		out.Source = archiveTextSourceText
		if out.Kind == "lesson" {
			out.Source = archiveTextSourceTranscript
		}
		if out.Aligned && maxMarkupParagraph(out.Markup) >= out.Paragraphs {
			// The file changed after the markup was built: its indexes no longer fit.
			out.Aligned = false
		}
	case markupHere && out.Markup.Transcript == nil:
		for _, p := range out.Markup.Paragraphs {
			text := ""
			if p.Text != nil {
				text = strings.Join(strings.Fields(*p.Text), " ")
			}
			out.Blocks = append(out.Blocks, archiveTextBlock{P: p.I, Text: text})
			if p.I+1 > out.Paragraphs {
				out.Paragraphs = p.I + 1
			}
		}
		out.Source, out.Aligned = archiveTextSourceHeard, true
	default:
		return nil, llm.NewRecoverableToolError(tool, fmt.Sprintf("no_text: no %s text", language), "Call again with another language.")
	}
	if !out.Aligned && !markupHere {
		// Markup of another language: chapters and times do not fit this text.
		out.Markup = nil
	}
	return out, nil
}

func maxMarkupParagraph(markup *integration.STTMarkup) int {
	max := -1
	for _, p := range markup.Paragraphs {
		if p.I > max {
			max = p.I
		}
	}
	return max
}

// archiveCache is a byte-bounded cache with a TTL; when full it evicts arbitrary entries.
type archiveCache struct {
	mu       sync.Mutex
	maxBytes int
	ttl      time.Duration
	bytes    int
	items    map[string]archiveCacheItem
}

type archiveCacheItem struct {
	value   interface{}
	size    int
	expires time.Time
}

func newArchiveCache(maxBytes int, ttl time.Duration) *archiveCache {
	return &archiveCache{maxBytes: maxBytes, ttl: ttl, items: map[string]archiveCacheItem{}}
}

func (c *archiveCache) get(key string) (interface{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(item.expires) {
		c.bytes -= item.size
		delete(c.items, key)
		return nil, false
	}
	return item.value, true
}

func (c *archiveCache) set(key string, value interface{}, size int) {
	size += len(key)
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		c.bytes -= old.size
		delete(c.items, key)
	}
	for k, item := range c.items {
		if c.bytes+size <= c.maxBytes {
			break
		}
		c.bytes -= item.size
		delete(c.items, k)
	}
	c.items[key] = archiveCacheItem{value: value, size: size, expires: time.Now().Add(c.ttl)}
	c.bytes += size
}
