package vectorindex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// httpError is a non-2xx answer.
type httpError struct {
	Service string
	Status  int
	Body    string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.Service, e.Status, e.Body)
}

// retryable: rate limits, gateway errors, CUDA OOM (503).
func (e *httpError) retryable() bool {
	return e.Status == 429 || e.Status == 502 || e.Status == 503 || e.Status == 504
}

func doJSON(ctx context.Context, client *http.Client, service, method, endpoint string, header http.Header, body, out interface{}) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<uint(attempt)) * time.Second):
			}
			if s, ok := rd.(*bytes.Reader); ok {
				_, _ = s.Seek(0, io.SeekStart)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, rd)
		if err != nil {
			return err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = fmt.Errorf("%s: %w", service, err)
			continue
		}
		raw, err := ioutil.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			last = fmt.Errorf("%s: read: %w", service, err)
			continue
		}
		if resp.StatusCode >= 300 {
			b := string(raw)
			if len(b) > 500 {
				b = b[:500]
			}
			he := &httpError{service, resp.StatusCode, b}
			if he.retryable() {
				last = he
				continue
			}
			return he
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%s: decode: %w", service, err)
		}
		return nil
	}
	return last
}

// Embedder calls the ai-trns embedding service (OpenAI-compatible /v1/embeddings) with base64 vectors.
type Embedder struct {
	endpoint string
	model    string
	header   http.Header
	client   *http.Client
}

func NewEmbedder(baseURL, apiKey, model string, timeout time.Duration) *Embedder {
	h := http.Header{}
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return &Embedder{endpoint: trimSlash(baseURL) + "/embeddings", model: model, header: h,
		client: &http.Client{Timeout: timeout}}
}

// tooLong is the service's 400 for an input over its token limit: "input[3] has 1100 tokens, at most 1024 ...".
var tooLong = regexp.MustCompile(`input\[(\d+)\] has \d+ tokens`)

// TooLongError says which input exceeded the model's token limit.
type TooLongError struct{ Index int }

func (e *TooLongError) Error() string {
	return fmt.Sprintf("embeddings: input %d is too long", e.Index)
}

// Embed returns one vector per input, in order, and the model id the service reports (BAAI/bge-m3@<revision>).
func (e *Embedder) Embed(ctx context.Context, inputs []string) ([][]float32, string, error) {
	var resp struct {
		Data []struct {
			Index     int    `json:"index"`
			Embedding string `json:"embedding"`
		} `json:"data"`
		Model string `json:"model"`
	}
	err := doJSON(ctx, e.client, "embeddings", http.MethodPost, e.endpoint, e.header,
		map[string]interface{}{"input": inputs, "model": e.model, "encoding_format": "base64"}, &resp)
	if he, ok := err.(*httpError); ok && he.Status == 400 {
		if m := tooLong.FindStringSubmatch(he.Body); m != nil {
			i, _ := strconv.Atoi(m[1])
			return nil, "", &TooLongError{i}
		}
	}
	if err != nil {
		return nil, "", err
	}
	out := make([][]float32, len(inputs))
	for _, d := range resp.Data {
		if d.Index < 0 || d.Index >= len(inputs) {
			return nil, "", fmt.Errorf("embeddings: index %d out of range", d.Index)
		}
		raw, err := base64.StdEncoding.DecodeString(d.Embedding)
		if err != nil || len(raw)%4 != 0 {
			return nil, "", fmt.Errorf("embeddings: bad base64 vector %d", d.Index)
		}
		v := make([]float32, len(raw)/4)
		for j := range v {
			v[j] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*j:]))
		}
		out[d.Index] = v
	}
	for i, v := range out {
		if len(v) == 0 {
			return nil, "", fmt.Errorf("embeddings: no vector for input %d", i)
		}
	}
	return out, resp.Model, nil
}

// Qdrant writes the collection (the indexer talks to Qdrant directly: the ai-trns proxy is read-only).
type Qdrant struct {
	base   string
	header http.Header
	client *http.Client
}

func NewQdrant(baseURL, apiKey string, timeout time.Duration) *Qdrant {
	h := http.Header{}
	if apiKey != "" {
		h.Set("api-key", apiKey)
	}
	return &Qdrant{base: trimSlash(baseURL), header: h, client: &http.Client{Timeout: timeout}}
}

func (q *Qdrant) call(ctx context.Context, method, path string, body, out interface{}) error {
	return doJSON(ctx, q.client, "qdrant", method, q.base+path, q.header, body, out)
}

// keyword and datetime payload indexes: the semantic_search filters and the segment metadata.
var payloadIndexes = [][2]string{
	{"doc_id", "keyword"}, {"unit_uid", "keyword"}, {"file_uid", "keyword"}, {"language", "keyword"}, {"content_type", "keyword"},
	{"collection_uids", "keyword"}, {"date", "datetime"}, {"chunking", "keyword"},
	{"chapter_type", "keyword"}, {"speakers", "keyword"}, {"annotation_kinds", "keyword"},
	{"clip_uids", "keyword"}, {"replay_of", "keyword"},
}

// EnsureCollection creates the collection unless it exists (cosine, on-disk vectors with int8 quantization in RAM,
// as v1) and its payload indexes (an existing index is left as is).
func (q *Qdrant) EnsureCollection(ctx context.Context, name string, dim int) (bool, error) {
	created := false
	err := q.call(ctx, http.MethodGet, "/collections/"+url.PathEscape(name), nil, nil)
	if he, ok := err.(*httpError); ok && he.Status == 404 {
		if err := q.call(ctx, http.MethodPut, "/collections/"+url.PathEscape(name), map[string]interface{}{
			"vectors":             map[string]interface{}{"size": dim, "distance": "Cosine", "on_disk": true},
			"quantization_config": map[string]interface{}{"scalar": map[string]interface{}{"type": "int8", "quantile": 0.99, "always_ram": true}},
			"on_disk_payload":     true,
		}, nil); err != nil {
			return false, err
		}
		created = true
	} else if err != nil {
		return false, err
	}
	for _, f := range payloadIndexes {
		if err := q.call(ctx, http.MethodPut, "/collections/"+url.PathEscape(name)+"/index?wait=true",
			map[string]interface{}{"field_name": f[0], "field_schema": f[1]}, nil); err != nil {
			return created, err
		}
	}
	return created, nil
}

// Aliases is alias -> collection.
func (q *Qdrant) Aliases(ctx context.Context) (map[string]string, error) {
	var resp struct {
		Result struct {
			Aliases []struct {
				Alias      string `json:"alias_name"`
				Collection string `json:"collection_name"`
			} `json:"aliases"`
		} `json:"result"`
	}
	if err := q.call(ctx, http.MethodGet, "/aliases", nil, &resp); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, a := range resp.Result.Aliases {
		out[a.Alias] = a.Collection
	}
	return out, nil
}

// Point is one chunk with its vector.
type Point struct {
	ID      uint64                 `json:"id"`
	Vector  []float32              `json:"vector"`
	Payload map[string]interface{} `json:"payload"`
}

// ReplaceDoc deletes the points of a document (key: its doc_id) and upserts its new ones; a re-indexed document
// may have fewer chunks than before.
func (q *Qdrant) ReplaceDoc(ctx context.Context, collection, docID string, points []Point) error {
	path := "/collections/" + url.PathEscape(collection) + "/points"
	if err := q.call(ctx, http.MethodPost, path+"/delete?wait=true", map[string]interface{}{
		"filter": map[string]interface{}{"must": []interface{}{
			map[string]interface{}{"key": "doc_id", "match": map[string]interface{}{"value": docID}}}},
	}, nil); err != nil {
		return err
	}
	for s := 0; s < len(points); s += 128 {
		e := s + 128
		if e > len(points) {
			e = len(points)
		}
		if err := q.call(ctx, http.MethodPut, path+"?wait=true", map[string]interface{}{"points": points[s:e]}, nil); err != nil {
			return err
		}
	}
	return nil
}

// STT reads archive-stt's public API: lessons cut by meaning, and the lessons without a transcript.
type STT struct {
	base   string
	client *http.Client
}

func NewSTT(baseURL string, timeout time.Duration) *STT {
	return &STT{base: trimSlash(baseURL), client: &http.Client{Timeout: timeout}}
}

// Segments is archive-stt's GET /cus/{uid}/segments.
type Segments struct {
	UID        string `json:"uid"`
	Language   string `json:"language"`
	Rev        int    `json:"rev"`
	Source     string `json:"source"` // transcript | audio
	Transcript *struct {
		FileUID string `json:"file_uid"`
	} `json:"transcript"`
	Media struct {
		FileUID string `json:"file_uid"`
	} `json:"media"`
	Segments []Segment `json:"segments"`
}

type Segment struct {
	N           int                 `json:"n"`
	Type        string              `json:"type"`
	Title       string              `json:"title"`
	Titles      []string            `json:"titles"`
	Context     *string             `json:"context"`
	Start       float64             `json:"start"`
	End         float64             `json:"end"`
	PStart      int                 `json:"p_start"`
	PEnd        int                 `json:"p_end"`
	Speakers    []string            `json:"speakers"`
	Words       int                 `json:"words"`
	Part        int                 `json:"part"`
	Parts       int                 `json:"parts"`
	Text        string              `json:"text"`
	Annotations []SegmentAnnotation `json:"annotations"`
	Replay      []SegmentReplay     `json:"replay"`
}

type SegmentAnnotation struct {
	ID     int64   `json:"id"`
	Kind   string  `json:"kind"`
	Origin *string `json:"origin"`
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Share  float64 `json:"share"`
}

type SegmentReplay struct {
	Kind   string  `json:"kind"`
	Source string  `json:"source"`
	Share  float64 `json:"share"`
}

// Segments is the lesson cut by meaning in lang; nil without markup in that language (archive-stt's JSON 404).
// Any other 404 (an archive-stt without /segments answers its router's plain "404 page not found") is an error:
// taken for "no markup", it would leave every lesson heard only out of the index without a word.
func (s *STT) Segments(ctx context.Context, uid, lang string, target, max int) (*Segments, error) {
	q := url.Values{"lang": {lang}, "target_words": {strconv.Itoa(target)}, "max_words": {strconv.Itoa(max)}}
	var out Segments
	err := doJSON(ctx, s.client, "archive-stt", http.MethodGet, s.base+"/cus/"+url.PathEscape(uid)+"/segments?"+q.Encode(), nil, nil, &out)
	if he, ok := err.(*httpError); ok && he.Status == 404 {
		if isNoMarkup(he.Body) {
			return nil, nil
		}
		return nil, fmt.Errorf("archive-stt: GET /cus/{uid}/segments: 404 %q: is this archive-stt older than /segments?", he.Body)
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// isNoMarkup: archive-stt's own 404, {"detail": "..."}, not a missing route.
func isNoMarkup(body string) bool {
	var v struct {
		Detail *string `json:"detail"`
	}
	return json.Unmarshal([]byte(body), &v) == nil && v.Detail != nil
}

// Untranscribed is GET /cus?lang=: the units whose markup has no transcript (heard words only).
func (s *STT) Untranscribed(ctx context.Context, lang string) ([]string, error) {
	var out []struct {
		UID string `json:"uid"`
	}
	if err := doJSON(ctx, s.client, "archive-stt", http.MethodGet, s.base+"/cus?lang="+url.QueryEscape(lang), nil, nil, &out); err != nil {
		return nil, err
	}
	uids := make([]string, len(out))
	for i, u := range out {
		uids[i] = u.UID
	}
	return uids, nil
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
