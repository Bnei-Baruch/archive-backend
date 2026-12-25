package vectorindex

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func para(n int, w string) string {
	return strings.TrimSpace(strings.Repeat(w+" ", n))
}

func spans(cs []Chunk) [][3]int {
	out := make([][3]int, len(cs))
	for i, c := range cs {
		out[i] = [3]int{c.PStart, c.PEnd, c.Words}
	}
	return out
}

func eq(t *testing.T, got, want interface{}) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParagraphChunks(t *testing.T) {
	// fits in max: one chunk
	eq(t, spans(ParagraphChunks([]string{para(200, "a"), "", para(200, "b")}, 300, 450)), [][3]int{{0, 2, 400}})
	// windows: the overlap paragraph is kept only where it fits in target with the next one
	eq(t, spans(ParagraphChunks([]string{para(100, "a"), para(100, "b"), para(100, "c"), para(250, "d"), para(100, "e")}, 300, 450)),
		[][3]int{{0, 2, 300}, {3, 3, 250}, {4, 4, 100}})
	eq(t, spans(ParagraphChunks([]string{para(150, "a"), para(100, "b"), para(150, "c"), para(150, "d"), para(150, "e")}, 300, 450)),
		[][3]int{{0, 1, 250}, {1, 2, 250}, {2, 3, 300}, {3, 4, 300}})
	// a tail under 60 words joins the window before when they fit in max
	eq(t, spans(ParagraphChunks([]string{para(300, "a"), para(280, "b"), para(40, "c")}, 300, 450)),
		[][3]int{{0, 0, 300}, {1, 2, 320}})
	// a paragraph over max is cut by words into equal parts of one paragraph number
	eq(t, spans(ParagraphChunks([]string{para(1000, "a")}, 300, 450)),
		[][3]int{{0, 0, 250}, {0, 0, 250}, {0, 0, 250}, {0, 0, 250}})
	eq(t, len(ParagraphChunks(Paragraphs(" \n\n "), 300, 450)), 0)
	eq(t, Paragraphs("a\n\n b \r\nc"), []string{"a", "b", "c"})
}

func TestHalves(t *testing.T) {
	a, b := halves(Chunk{Text: para(100, "a") + "\n" + para(10, "b") + "\n" + para(100, "c"), Words: 210, PStart: 3, PEnd: 5})
	eq(t, []int{a.Words, b.Words, a.PStart, b.PEnd}, []int{100, 110, 3, 5})
	a, b = halves(Chunk{Text: para(9, "x"), Words: 9})
	eq(t, []int{a.Words, b.Words}, []int{4, 5})
}

func vec(v ...float32) string {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return base64.StdEncoding.EncodeToString(b)
}

type fakeServices struct {
	mu       sync.Mutex
	inputs   [][]string
	deleted  []string
	upserted []Point
	assets   map[string]string
	pdfs     map[string]string
	sttPaths []string
}

func (f *fakeServices) Doc2Text(ctx context.Context, uid string) (string, error) {
	return f.assets[uid], nil
}

func (f *fakeServices) PDF2Text(ctx context.Context, uid string) (string, error) {
	return f.pdfs[uid], nil
}

func (f *fakeServices) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input          []string `json:"input"`
			EncodingFormat string   `json:"encoding_format"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.inputs = append(f.inputs, req.Input)
		f.mu.Unlock()
		for i, in := range req.Input {
			if len(strings.Fields(in)) > 300 {
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"error":{"message":"input[%d] has 1100 tokens, at most 1024 (truncate=false)"}}`, i)
				return
			}
		}
		var data []map[string]interface{}
		for i := range req.Input {
			data = append(data, map[string]interface{}{"index": i, "embedding": vec(1, float32(i))})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": data, "model": "BAAI/bge-m3@test"})
	})
	mux.HandleFunc("/collections/v2/points/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Filter struct {
				Must []struct {
					Match struct {
						Value string `json:"value"`
					} `json:"match"`
				} `json:"must"`
			} `json:"filter"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.deleted = append(f.deleted, req.Filter.Must[0].Match.Value)
		f.mu.Unlock()
		fmt.Fprint(w, `{"result":{},"status":"ok"}`)
	})
	mux.HandleFunc("/collections/v2/points", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Points []Point }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.upserted = append(f.upserted, req.Points...)
		f.mu.Unlock()
		fmt.Fprint(w, `{"result":{},"status":"ok"}`)
	})
	mux.HandleFunc("/cus/Lesson01/segments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lang") != "he" || r.URL.Query().Get("target_words") != "300" {
			t.Errorf("segments query %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"uid":"Lesson01","language":"he","rev":3,"source":"transcript","transcript":{"file_uid":"TrHe0001"},
		 "media":{"file_uid":"Audio001"},"segments":[
		 {"n":0,"type":"qa","title":"Q1","titles":["Q1","Q2"],"context":"Reading","start":10,"end":70,"p_start":4,"p_end":7,
		  "speakers":["student","rav"],"words":120,"part":1,"parts":1,"text":"q1\nq2\nanswer",
		  "annotations":[{"id":5,"kind":"clip","origin":"mdb:Clip0001","start":0,"end":80,"share":1},{"id":6,"kind":"drawing","origin":"mdb:Zip/pic01","start":30,"end":31,"share":0.02}]},
		 {"n":1,"type":"commentary","title":"","context":null,"start":70,"end":90,"p_start":8,"p_end":8,"speakers":["rav"],"words":40,
		  "part":1,"parts":1,"text":"played","annotations":[],"replay":[{"kind":"recorded","source":"Earlier1","share":0.9}]}]}`)
	})
	mux.HandleFunc("/cus/Heard001/segments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"uid":"Heard001","language":"he","rev":1,"source":"audio","transcript":null,"media":{"file_uid":"Audio002"},
		 "segments":[{"n":0,"type":"other","title":"","start":0,"end":5,"p_start":0,"p_end":0,"speakers":["rav"],"words":2,"part":1,"parts":1,"text":"heard words","annotations":[]}]}`)
	})
	mux.HandleFunc("/cus/", func(w http.ResponseWriter, r *http.Request) { // other lessons: archive-stt's "no markup"
		f.mu.Lock()
		f.sttPaths = append(f.sttPaths, r.URL.Path)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"detail":"no markup for this lesson (in this language, of this revision)"}`)
	})
	return mux
}

func TestIndexer(t *testing.T) {
	f := &fakeServices{assets: map[string]string{
		"TrRu0001": para(200, "а") + "\n" + para(200, "б") + "\n" + para(200, "в"),
		"TrHe0002": para(400, "x") + "\n" + para(400, "y"), // no markup: paragraph windows of 400 words, too long for the fake model
	}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	progress := filepath.Join(t.TempDir(), "progress.tsv")
	newIx := func() *Indexer {
		return &Indexer{
			Opt: Options{Collection: "v2", TargetWords: 300, MaxWords: 450, STTLanguages: []string{"he"},
				MaxReplayShare: 0.8, Workers: 2, EmbedBatch: 64, Progress: progress},
			Assets: f, STT: NewSTT(srv.URL, 0), Embed: NewEmbedder(srv.URL+"/v1", "k", "bge-m3", 0), Qdrant: NewQdrant(srv.URL, "k", 0),
		}
	}
	docs := []Doc{
		{UnitUID: "Lesson01", FileUID: "TrHe0001", Language: "he", ContentType: "LESSON_PART", Date: "2026-12-01", Title: "Lesson", CollectionUIDs: []string{"Coll0001"}},
		{UnitUID: "Lesson02", FileUID: "TrRu0001", Language: "ru", ContentType: "LESSON_PART", Title: "Урок"},
		{UnitUID: "Lesson03", FileUID: "TrHe0002", Language: "he", ContentType: "ARTICLE"},
		{UnitUID: "Heard001", Language: "he", ContentType: "LESSON_PART", Untranscribed: true},
		{UnitUID: "Heard002", Language: "he", Untranscribed: true}, // no markup any more
	}
	ix := newIx()
	if err := ix.Run(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	s := ix.Stats()
	eq(t, []int{s.Docs, s.BySegments, s.ByParagraphs, s.Empty, s.Failed, s.ReplaySkipped, s.Split}, []int{4, 2, 2, 1, 0, 1, 2})
	eq(t, ix.Model(), "BAAI/bge-m3@test")

	byDoc := map[string][]Point{}
	for _, p := range f.upserted {
		id := p.Payload["doc_id"].(string)
		byDoc[id] = append(byDoc[id], p)
	}
	eq(t, len(byDoc["TrHe0001"]), 1) // the replayed segment is left out
	qa := byDoc["TrHe0001"][0].Payload
	eq(t, []interface{}{qa["chunking"], qa["rev"], qa["chapter_type"], qa["speaker"], qa["context"], qa["start"], qa["p_start"], qa["text"]},
		[]interface{}{"segments", 3.0, "qa", "student, rav", "Reading", 10.0, 4.0, "q1\nq2\nanswer"})
	eq(t, []interface{}{qa["annotation_kinds"], qa["clip_uids"], qa["date"], qa["collection_uids"], qa["embedding_model"]},
		[]interface{}{[]interface{}{"clip", "drawing"}, []interface{}{"Clip0001"}, "2026-12-01T00:00:00Z", []interface{}{"Coll0001"}, "BAAI/bge-m3@test"})
	eq(t, len(byDoc["TrRu0001"]), 3) // 200 words each: no two fit in 300
	eq(t, byDoc["TrRu0001"][0].Payload["chunking"], "paragraphs")
	eq(t, len(byDoc["TrHe0002"]), 4) // each 400-word window cut in two on the too-long answer
	eq(t, len(byDoc["Audio002"]), 1)
	h := byDoc["Audio002"][0].Payload
	eq(t, []interface{}{h["unit_uid"], h["file_uid"], h["source"], h["text"]}, []interface{}{"Heard001", "Audio002", "audio", "heard words"})
	if len(f.deleted) != 4 {
		t.Fatalf("deleted %v", f.deleted)
	}

	raw, _ := ioutil.ReadFile(progress)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	eq(t, len(lines), 4)

	// a second run skips what did not change, without fetching it
	f.upserted, f.deleted, f.assets = nil, nil, nil
	ix = newIx()
	if err := ix.Run(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	s = ix.Stats()
	eq(t, []int{s.Docs, s.Skipped, s.Failed, len(f.upserted)}, []int{0, 4, 0, 0})
}

func TestDryRunDump(t *testing.T) {
	f := &fakeServices{assets: map[string]string{"TrEn0001": "one\ntwo"}}
	dump := filepath.Join(t.TempDir(), "chunks.jsonl")
	ix := &Indexer{Opt: Options{TargetWords: 300, MaxWords: 450, Workers: 1, DryRun: true, Dump: dump}, Assets: f}
	if err := ix.Run(context.Background(), []Doc{{UnitUID: "U1", FileUID: "TrEn0001", Language: "en"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := ioutil.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]interface{}
	_ = json.Unmarshal(raw, &c)
	eq(t, []interface{}{c["doc_id"], c["text"], c["words"]}, []interface{}{"TrEn0001", "one\ntwo", 2.0})
	if _, err := os.Stat("vector-index-progress.tsv"); err == nil {
		t.Fatal("a dry run must not write progress")
	}
}

func TestSegmentsNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/cus/NoMarkup/segments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"detail":"no markup for this lesson (in this language, of this revision)"}`)
	})
	srv := httptest.NewServer(mux) // any other path: the router's plain "404 page not found"
	defer srv.Close()
	stt := NewSTT(srv.URL, 5*time.Second)

	seg, err := stt.Segments(context.Background(), "NoMarkup", "he", 300, 450)
	if err != nil || seg != nil {
		t.Fatalf("no markup: want nil, nil; got %v, %v", seg, err)
	}
	if _, err := stt.Segments(context.Background(), "OldServer", "he", 300, 450); err == nil {
		t.Fatal("a 404 without archive-stt's detail must be an error, not \"no markup\"")
	}
}

func TestIndexerPDFBlogsTweets(t *testing.T) {
	f := &fakeServices{pdfs: map[string]string{"Pdf00001": "First    line   of\n\n   a  page   "}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	progress := filepath.Join(t.TempDir(), "progress.tsv")
	newIx := func() *Indexer {
		return &Indexer{
			Opt: Options{Collection: "v2", TargetWords: 300, MaxWords: 450, STTLanguages: []string{"he"},
				Workers: 1, EmbedBatch: 64, Progress: progress},
			Assets: f, STT: NewSTT(srv.URL, 0), Embed: NewEmbedder(srv.URL+"/v1", "k", "bge-m3", 0), Qdrant: NewQdrant(srv.URL, "k", 0),
		}
	}
	blog := Doc{UnitUID: "post:4-77", FileUID: "post:4-77", Language: "he", ContentType: "BLOG_POST", Date: "2020-05-01",
		Title: "Title", Text: "Title\nbody", Extra: map[string]interface{}{"blog_id": int64(4), "wp_id": int64(77), "blog_name": "laitman-co-il"}}
	docs := []Doc{
		{UnitUID: "Source01", FileUID: "Pdf00001", Language: "he", ContentType: "SOURCE", Format: "pdf"},
		blog,
		{UnitUID: "tweet:123", FileUID: "tweet:123", Language: "en", ContentType: "R_TWEET", Text: "a tweet",
			Extra: map[string]interface{}{"twitter_id": "123", "twitter_username": "laitman"}},
	}
	ix := newIx()
	if err := ix.Run(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	s := ix.Stats()
	eq(t, []int{s.Docs, s.BySegments, s.ByParagraphs, s.Failed}, []int{3, 0, 3, 0})
	if len(f.sttPaths) != 0 {
		t.Fatalf("PDFs, blog posts and tweets have no archive-stt markup; asked %v", f.sttPaths)
	}
	byDoc := map[string]map[string]interface{}{}
	for _, p := range f.upserted {
		byDoc[p.Payload["doc_id"].(string)] = p.Payload
	}
	pdf := byDoc["Pdf00001"]
	eq(t, []interface{}{pdf["text"], pdf["format"], pdf["unit_uid"]}, []interface{}{"First line of\na page", "pdf", "Source01"})
	b := byDoc["post:4-77"]
	eq(t, []interface{}{b["unit_uid"], b["file_uid"], b["content_type"], b["text"], b["blog_name"], b["wp_id"], b["date"]},
		[]interface{}{"post:4-77", "post:4-77", "BLOG_POST", "Title\nbody", "laitman-co-il", 77.0, "2020-05-01T00:00:00Z"})
	tw := byDoc["tweet:123"]
	eq(t, []interface{}{tw["content_type"], tw["twitter_username"], tw["date"]}, []interface{}{"R_TWEET", "laitman", nil})

	// unchanged: skipped; an edited post is indexed again
	f.upserted = nil
	blog.Text = "Title\nedited body"
	docs[1] = blog
	ix = newIx()
	if err := ix.Run(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	s = ix.Stats()
	eq(t, []int{s.Docs, s.Skipped, len(f.upserted)}, []int{1, 2, 1})
	eq(t, f.upserted[0].Payload["text"], "Title\nedited body")
}

func TestCleanPostText(t *testing.T) {
	eq(t, cleanPostText("Title\n*528.04 ( https://x.com/a.jpg ) Question:*  Why?  https://t.co/abc\n𝗪𝗲 𝗻𝗲𝗲𝗱"),
		"Title\n528.04 Question: Why?\nWe need")
}

func TestSqueezeSpaces(t *testing.T) {
	eq(t, squeezeSpaces("\u200fשאלה:   לאיזה\u200e  דרגה\n  \ufffd \n"), "שאלה: לאיזה דרגה\n\n")
}

func TestDumpDocs(t *testing.T) {
	f := &fakeServices{assets: map[string]string{"TrEn0001": "one\n\ntwo"}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	dump := filepath.Join(t.TempDir(), "docs.jsonl")
	ix := &Indexer{Opt: Options{TargetWords: 300, MaxWords: 450, STTLanguages: []string{"he"}, Workers: 1, DryRun: true, Dump: dump, DumpDocs: true},
		Assets: f, STT: NewSTT(srv.URL, 0)}
	docs := []Doc{
		{UnitUID: "U1", FileUID: "TrEn0001", Language: "en", ContentType: "LESSON_PART"},
		{UnitUID: "Heard001", Language: "he", ContentType: "LESSON_PART", Untranscribed: true},
		{UnitUID: "post:4-77", FileUID: "post:4-77", Language: "he", ContentType: "BLOG_POST", Text: "Title\nbody"},
	}
	if err := ix.Run(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	raw, err := ioutil.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]interface{}{}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var d map[string]interface{}
		if err := json.Unmarshal([]byte(l), &d); err != nil {
			t.Fatal(err)
		}
		byID[d["doc_id"].(string)] = d
	}
	eq(t, len(byID), 3)
	eq(t, byID["TrEn0001"]["paragraphs"], []interface{}{"one", "two"})
	heard := byID["Audio002"] // the media file's id, as the indexer keys it
	eq(t, []interface{}{heard["segments_source"], heard["paragraphs"], heard["payload"].(map[string]interface{})["unit_uid"]}, []interface{}{"audio", nil, "Heard001"})
	eq(t, len(heard["segments"].([]interface{})), 1)
	eq(t, byID["post:4-77"]["paragraphs"], []interface{}{"Title", "body"})
	if strings.Contains(strings.Join(f.sttPaths, " "), "post:") {
		t.Fatalf("blog posts have no markup: %v", f.sttPaths)
	}
	s := ix.Stats()
	eq(t, []int{s.Docs, s.BySegments, s.ByParagraphs}, []int{3, 1, 2})
}

func TestEmbedInput(t *testing.T) {
	ix := &Indexer{}
	long := strings.TrimSpace(strings.Repeat("w ", 70))
	seg := draft{Chunk{Text: "answer"}, map[string]interface{}{"content_type": "LESSON_PART", "title": "Lesson", "segment_title": "Q1", "context": &long}}
	eq(t, ix.embedInput(seg), "Lesson\nQ1\n"+strings.TrimSpace(strings.Repeat("w ", 60))+" …\n\nanswer")
	eq(t, seg.payload["embed_header"], true)
	eq(t, seg.chunk.Text, "answer") // the stored text stays the chunk alone

	var none *string
	para := draft{Chunk{Text: "text"}, map[string]interface{}{"content_type": "ARTICLE", "title": " Article ", "segment_title": "", "context": none}}
	eq(t, ix.embedInput(para), "Article\n\ntext")
	untitled := draft{Chunk{Text: "text"}, map[string]interface{}{"content_type": "SOURCE", "title": ""}}
	eq(t, ix.embedInput(untitled), "text")
	eq(t, untitled.payload["embed_header"], nil)

	for _, ct := range []string{"BLOG_POST", "R_TWEET"} {
		eq(t, ix.embedInput(draft{Chunk{Text: "Title\nbody"}, map[string]interface{}{"content_type": ct, "title": "Title"}}), "Title\nbody")
	}
	ix.Opt.NoHeader = true
	eq(t, ix.embedInput(draft{Chunk{Text: "text"}, map[string]interface{}{"content_type": "ARTICLE", "title": "Article"}}), "text")
}
