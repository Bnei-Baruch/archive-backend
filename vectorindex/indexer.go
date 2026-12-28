package vectorindex

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/Sirupsen/logrus"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

// TextSource is archive-unzip's doc2text and pdf2text (integration.DefaultAssetsService).
type TextSource interface {
	Doc2Text(ctx context.Context, uid string) (string, error)
	PDF2Text(ctx context.Context, uid string) (string, error)
}

// Options of one indexing run.
type Options struct {
	Collection     string
	TargetWords    int
	MaxWords       int
	STTLanguages   []string // languages archive-stt marks up: their docs are cut by its segments when it has them
	MaxReplayShare float64  // a segment mostly playing an earlier lesson (its text is that lesson's) is skipped
	Workers        int
	EmbedBatch     int
	DryRun         bool   // cut and count, no embeddings and no writes
	Dump           string // with DryRun: the chunks as JSON lines
	DumpDocs       bool   // with Dump: the documents uncut instead (paragraphs, archive-stt segments at their largest), for chunking probes
	NoHeader       bool   // embed the chunk alone, without the unit and chapter titles above it (see embedInput)
	Progress       string // done docs, "doc_id\tversion"; a doc whose version did not change is skipped
}

// Indexer cuts, embeds and writes documents.
type Indexer struct {
	Opt    Options
	Assets TextSource
	STT    *STT // nil: paragraph windows only
	Embed  *Embedder
	Qdrant *Qdrant

	mu    sync.Mutex
	done  map[string]string
	model string
	pf    *os.File
	dump  *json.Encoder
	stats Stats
}

// Stats of a run.
type Stats struct {
	Docs, Skipped, Empty, Failed int
	BySegments, ByParagraphs     int
	Chunks, Words                int
	ReplaySkipped, Split         int
	WordsHist                    map[string]int
}

func (ix *Indexer) Stats() Stats {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.stats
}

// Model is the embedding model the service reported.
func (ix *Indexer) Model() string {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.model
}

func (ix *Indexer) open() error {
	ix.done = map[string]string{}
	ix.stats.WordsHist = map[string]int{}
	if ix.Opt.Progress != "" && !ix.Opt.DryRun {
		if f, err := os.Open(ix.Opt.Progress); err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if parts := strings.SplitN(sc.Text(), "\t", 2); len(parts) == 2 {
					ix.done[parts[0]] = parts[1]
				}
			}
			f.Close()
		}
		f, err := os.OpenFile(ix.Opt.Progress, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		ix.pf = f
	}
	if ix.Opt.Dump != "" {
		f, err := os.Create(ix.Opt.Dump)
		if err != nil {
			return err
		}
		ix.dump = json.NewEncoder(f)
		ix.dump.SetEscapeHTML(false)
	}
	return nil
}

// Run indexes docs with Opt.Workers workers; it stops early only when ctx is canceled.
func (ix *Indexer) Run(ctx context.Context, docs []Doc) error {
	if err := ix.open(); err != nil {
		return err
	}
	if ix.pf != nil {
		defer ix.pf.Close()
	}
	jobs := make(chan Doc)
	var wg sync.WaitGroup
	workers := ix.Opt.Workers
	if workers < 1 {
		workers = 1
	}
	start, last := time.Now(), time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range jobs {
				if err := ix.doc(ctx, d); err != nil {
					if ctx.Err() != nil {
						return
					}
					log.Warnf("vector-index: %s %s %s: %v", d.UnitUID, d.Language, d.FileUID, err)
					ix.mu.Lock()
					ix.stats.Failed++
					ix.mu.Unlock()
				}
			}
		}()
	}
loop:
	for i, d := range docs {
		select {
		case <-ctx.Done():
			break loop
		case jobs <- d:
		}
		if time.Since(last) > time.Minute {
			last = time.Now()
			s := ix.Stats()
			el := time.Since(start).Seconds()
			log.Infof("vector-index: %d/%d docs, %d chunks (%.1f/s), %d skipped, %d failed", i+1, len(docs),
				s.Chunks, float64(s.Chunks)/el, s.Skipped, s.Failed)
		}
	}
	close(jobs)
	wg.Wait()
	return ctx.Err()
}

// draft is a chunk with its payload, before embedding.
type draft struct {
	chunk   Chunk
	payload map[string]interface{}
}

func (ix *Indexer) doc(ctx context.Context, d Doc) error {
	if ix.Opt.DumpDocs {
		return ix.dumpDoc(ctx, d)
	}
	if !ix.bySegments(d) && d.Text == "" { // known without fetching the text
		ix.mu.Lock()
		seen := ix.done[d.FileUID] == "paragraphs"
		ix.mu.Unlock()
		if seen {
			ix.count(func(s *Stats) { s.Skipped++ })
			return nil
		}
	}
	drafts, version, docID, err := ix.cut(ctx, d)
	if err != nil {
		return err
	}
	if docID == "" { // untranscribed and archive-stt has no markup any more
		ix.count(func(s *Stats) { s.Empty++ })
		return nil
	}
	ix.mu.Lock()
	seen := ix.done[docID] == version
	ix.mu.Unlock()
	if seen {
		ix.count(func(s *Stats) { s.Skipped++ })
		return nil
	}
	if len(drafts) == 0 {
		ix.count(func(s *Stats) { s.Empty++ })
		return nil
	}
	if ix.Opt.DryRun {
		ix.record(d, drafts, version, docID)
		return nil
	}
	drafts, vectors, err := ix.embedAll(ctx, drafts)
	if err != nil {
		return err
	}
	model := ix.Model()
	points := make([]Point, len(drafts))
	for i, dr := range drafts {
		p := dr.payload
		p["chunk_no"], p["p_start"], p["p_end"], p["words"], p["text"] = i, dr.chunk.PStart, dr.chunk.PEnd, dr.chunk.Words, dr.chunk.Text
		p["embedding_model"] = model
		points[i] = Point{ID: pointID(docID, i), Vector: vectors[i], Payload: p}
	}
	if err := ix.Qdrant.ReplaceDoc(ctx, ix.Opt.Collection, docID, points); err != nil {
		return err
	}
	ix.record(d, drafts, version, docID)
	return nil
}

func (ix *Indexer) count(f func(*Stats)) {
	ix.mu.Lock()
	f(&ix.stats)
	ix.mu.Unlock()
}

func (ix *Indexer) record(d Doc, drafts []draft, version, docID string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.stats.Docs++
	if strings.HasPrefix(version, "segments") {
		ix.stats.BySegments++
	} else {
		ix.stats.ByParagraphs++
	}
	for i, dr := range drafts {
		ix.stats.Chunks++
		ix.stats.Words += dr.chunk.Words
		ix.stats.WordsHist[bucket(dr.chunk.Words)]++
		if ix.dump != nil {
			_ = ix.dump.Encode(map[string]interface{}{"doc_id": docID, "chunk_no": i, "words": dr.chunk.Words,
				"payload": dr.payload, "text": dr.chunk.Text})
		}
	}
	ix.done[docID] = version
	if ix.pf != nil {
		fmt.Fprintf(ix.pf, "%s\t%s\n", docID, version)
	}
}

func bucket(n int) string {
	for _, b := range []int{50, 100, 200, 300, 450, 600} {
		if n <= b {
			return fmt.Sprintf("<=%d", b)
		}
	}
	return ">600"
}

// cut is the doc's chunks, the version they are of ("paragraphs" or "segments@<rev>") and the doc id the points
// are keyed by (the transcript's or, without one, the media file's uid).
func (ix *Indexer) cut(ctx context.Context, d Doc) ([]draft, string, string, error) {
	if ix.bySegments(d) {
		seg, err := ix.STT.Segments(ctx, d.UnitUID, d.Language, ix.Opt.TargetWords, ix.Opt.MaxWords)
		if err != nil {
			return nil, "", "", err
		}
		usable := seg != nil && (d.Untranscribed || seg.Source == "transcript" && seg.Transcript != nil && seg.Transcript.FileUID == d.FileUID)
		if usable {
			docID := d.FileUID
			if d.Untranscribed {
				docID = seg.Media.FileUID
			}
			if docID == "" {
				return nil, "", "", nil
			}
			return ix.segmentDrafts(d, seg, docID), fmt.Sprintf("segments@%d", seg.Rev), docID, nil
		}
		if d.Untranscribed {
			return nil, "", "", nil
		}
	}
	text, version := d.Text, "paragraphs"
	switch {
	case text != "":
		// blog posts and tweets: their text is in MDB and can be edited; a new version is indexed again
		sum := md5.Sum([]byte(text))
		version = fmt.Sprintf("text@%x", sum[:4])
	case d.Format == "pdf":
		var err error
		if text, err = ix.Assets.PDF2Text(ctx, d.FileUID); err != nil {
			return nil, "", "", fmt.Errorf("pdf2text: %w", err)
		}
		text = squeezeSpaces(text)
	default:
		var err error
		if text, err = ix.Assets.Doc2Text(ctx, d.FileUID); err != nil {
			return nil, "", "", fmt.Errorf("doc2text: %w", err)
		}
	}
	var out []draft
	for _, c := range ParagraphChunks(Paragraphs(text), ix.Opt.TargetWords, ix.Opt.MaxWords) {
		out = append(out, draft{c, basePayload(d, d.FileUID, "paragraphs")})
	}
	return out, version, d.FileUID, nil
}

// bidiMarks are the direction marks pdftotext and OCR put around Hebrew runs: invisible, noise for embeddings.
var bidiMarks = strings.NewReplacer("\u200e", "", "\u200f", "", "\u202a", "", "\u202b", "", "\u202c", "", "\u202d", "", "\u202e", "", "\ufffd", "")

// Largest segments archive-stt cuts (its limits): for probes that cut or join segments themselves.
const (
	dumpSegmentTarget = 1000
	dumpSegmentMax    = 2000
)

// dumpDoc writes one document uncut: its payload, its text's paragraphs (not for lessons heard only) and its
// archive-stt segments when it has markup on this very text.
func (ix *Indexer) dumpDoc(ctx context.Context, d Doc) error {
	out := map[string]interface{}{}
	docID := d.FileUID
	if ix.bySegments(d) {
		seg, err := ix.STT.Segments(ctx, d.UnitUID, d.Language, dumpSegmentTarget, dumpSegmentMax)
		if err != nil {
			return err
		}
		if seg != nil && (d.Untranscribed || seg.Source == "transcript" && seg.Transcript != nil && seg.Transcript.FileUID == d.FileUID) {
			if d.Untranscribed {
				docID = seg.Media.FileUID
			}
			out["segments"], out["segments_rev"], out["segments_source"] = seg.Segments, seg.Rev, seg.Source
		}
	}
	if docID == "" {
		ix.count(func(s *Stats) { s.Empty++ })
		return nil
	}
	if !d.Untranscribed {
		text := d.Text
		var err error
		switch {
		case text != "":
		case d.Format == "pdf":
			if text, err = ix.Assets.PDF2Text(ctx, d.FileUID); err != nil {
				return fmt.Errorf("pdf2text: %w", err)
			}
			text = squeezeSpaces(text)
		default:
			if text, err = ix.Assets.Doc2Text(ctx, d.FileUID); err != nil {
				return fmt.Errorf("doc2text: %w", err)
			}
		}
		out["paragraphs"] = Paragraphs(text)
	}
	out["doc_id"], out["payload"] = docID, basePayload(d, docID, "")
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.stats.Docs++
	if _, ok := out["segments"]; ok {
		ix.stats.BySegments++
	} else {
		ix.stats.ByParagraphs++
	}
	return ix.dump.Encode(out)
}

// Words of a chapter's context (the question asked, the passage read) put above its chunks for the embedding.
const headerContextWords = 60

// embedInput is what is embedded for a chunk: the unit's title, the chapter's title and its context above the text,
// as a reader sees them (misc/embedding_probes, variant header: nDCG@10 0.658 against 0.624 for the text alone).
// The stored text stays the chunk alone. Blog posts (their text starts with the title) and tweets are embedded as is.
func (ix *Indexer) embedInput(dr draft) string {
	p := dr.payload
	if ix.Opt.NoHeader || p["content_type"] == consts.CT_BLOG_POST || p["content_type"] == consts.SCT_TWEET {
		return dr.chunk.Text
	}
	var lines []string
	for _, k := range []string{"title", "segment_title"} {
		if s, _ := p[k].(string); strings.TrimSpace(s) != "" {
			lines = append(lines, strings.TrimSpace(s))
		}
	}
	ctx := ""
	switch c := p["context"].(type) {
	case *string:
		if c != nil {
			ctx = *c
		}
	case string:
		ctx = c
	}
	if ws := strings.Fields(ctx); len(ws) > headerContextWords {
		lines = append(lines, strings.Join(ws[:headerContextWords], " ")+" …")
	} else if len(ws) > 0 {
		lines = append(lines, strings.Join(ws, " "))
	}
	if len(lines) == 0 {
		return dr.chunk.Text
	}
	p["embed_header"] = true
	return strings.Join(lines, "\n") + "\n\n" + dr.chunk.Text
}

// squeezeSpaces folds the runs of spaces pdftotext -layout puts between columns and words, without direction marks.
func squeezeSpaces(text string) string {
	lines := strings.Split(bidiMarks.Replace(text), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

// bySegments: archive-stt may have the doc cut by meaning.
// bySegments: archive-stt may have markup for this doc (a lesson transcript or a lesson heard only in its
// languages); PDFs, blog posts and tweets have none.
func (ix *Indexer) bySegments(d Doc) bool {
	return ix.STT != nil && d.Format == "" && d.Text == "" && contains(ix.Opt.STTLanguages, d.Language)
}

func basePayload(d Doc, docID, chunking string) map[string]interface{} {
	var date interface{}
	if d.Date != "" {
		date = d.Date + "T00:00:00Z"
	}
	cols := d.CollectionUIDs
	if cols == nil {
		cols = []string{}
	}
	p := map[string]interface{}{
		"doc_id": docID, "unit_uid": d.UnitUID, "file_uid": docID, "language": d.Language,
		"content_type": d.ContentType, "date": date, "title": d.Title, "collection_uids": cols, "chunking": chunking,
	}
	if d.Format != "" {
		p["format"] = d.Format
	}
	for k, v := range d.Extra {
		p[k] = v
	}
	return p
}

func (ix *Indexer) segmentDrafts(d Doc, seg *Segments, docID string) []draft {
	var out []draft
	for _, s := range seg.Segments {
		if strings.TrimSpace(s.Text) == "" {
			continue
		}
		replayShare, replayOf := 0.0, []string{}
		for _, r := range s.Replay {
			replayShare += r.Share
			if r.Source != "" && !contains(replayOf, r.Source) {
				replayOf = append(replayOf, r.Source)
			}
		}
		if ix.Opt.MaxReplayShare > 0 && replayShare >= ix.Opt.MaxReplayShare {
			ix.count(func(st *Stats) { st.ReplaySkipped++ })
			continue
		}
		p := basePayload(d, docID, "segments")
		kinds, clips, anns := []string{}, []string{}, []map[string]interface{}{}
		for _, a := range s.Annotations {
			if !contains(kinds, a.Kind) {
				kinds = append(kinds, a.Kind)
			}
			origin := ""
			if a.Origin != nil {
				origin = *a.Origin
			}
			if a.Kind == "clip" && strings.HasPrefix(origin, "mdb:") {
				clips = append(clips, strings.TrimPrefix(origin, "mdb:"))
			}
			anns = append(anns, map[string]interface{}{"id": a.ID, "kind": a.Kind, "origin": origin,
				"start": a.Start, "end": a.End, "share": a.Share})
		}
		sort.Strings(kinds)
		speakers := s.Speakers
		if speakers == nil {
			speakers = []string{}
		}
		p["rev"], p["source"], p["segment_no"] = seg.Rev, seg.Source, s.N
		p["chapter_type"], p["speakers"], p["speaker"] = s.Type, speakers, strings.Join(speakers, ", ")
		p["segment_title"], p["titles"], p["context"] = s.Title, s.Titles, s.Context
		p["start"], p["end"], p["part"], p["parts"] = s.Start, s.End, s.Part, s.Parts
		p["annotation_kinds"], p["clip_uids"], p["annotations"] = kinds, clips, anns
		p["replay_of"], p["replay_share"] = replayOf, round2(replayShare)
		out = append(out, draft{Chunk{Text: s.Text, Words: s.Words, PStart: s.PStart, PEnd: s.PEnd}, p})
	}
	return out
}

// embedAll embeds the drafts in batches; a chunk the service finds too long is cut in two (same payload) and the
// batch is sent again.
func (ix *Indexer) embedAll(ctx context.Context, drafts []draft) ([]draft, [][]float32, error) {
	batch := ix.Opt.EmbedBatch
	if batch < 1 {
		batch = 64
	}
	var vectors [][]float32
	for s := 0; s < len(drafts); {
		e := s + batch
		if e > len(drafts) {
			e = len(drafts)
		}
		texts := make([]string, e-s)
		for i := range texts {
			texts[i] = ix.embedInput(drafts[s+i])
		}
		vs, model, err := ix.Embed.Embed(ctx, texts)
		if tl, ok := err.(*TooLongError); ok && tl.Index < len(texts) {
			i := s + tl.Index
			if drafts[i].chunk.Words < 2 {
				return nil, nil, err
			}
			a, b := halves(drafts[i].chunk)
			pa, pb := copyMap(drafts[i].payload), copyMap(drafts[i].payload)
			drafts = append(drafts[:i], append([]draft{{a, pa}, {b, pb}}, drafts[i+1:]...)...)
			ix.count(func(st *Stats) { st.Split++ })
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		ix.mu.Lock()
		if ix.model == "" {
			ix.model = model
		}
		changed := ix.model != model
		ix.mu.Unlock()
		if changed {
			return nil, nil, fmt.Errorf("embedding model changed mid-run: %s -> %s", ix.Model(), model)
		}
		vectors = append(vectors, vs...)
		s = e
	}
	return drafts, vectors, nil
}

func copyMap(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// pointID is stable per (doc, chunk): a re-run upserts the same points.
func pointID(docID string, n int) uint64 {
	sum := md5.Sum([]byte(fmt.Sprintf("%s:%d", docID, n)))
	return binary.BigEndian.Uint64(sum[:8]) >> 4 // 60 bits, as v1's 15 hex digits
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}
