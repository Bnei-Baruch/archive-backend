package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ArchiveSTT is a client of archive-stt's public read API (lesson markup: chapters, speakers, times, annotations).
// Reads need no key. A lesson without markup is (nil, nil), not an error.
type ArchiveSTT struct {
	base   string
	client *http.Client
}

func NewArchiveSTT(baseURL string, timeout time.Duration) *ArchiveSTT {
	return &ArchiveSTT{base: strings.TrimRight(strings.TrimSpace(baseURL), "/"), client: &http.Client{Timeout: timeout}}
}

// STTMarkup is GET /cus/{uid}/markup: the current segmentation of the lesson.
type STTMarkup struct {
	UID              string `json:"uid"`
	OriginalLanguage string `json:"original_language"`
	Language         string `json:"language"`
	Media            struct {
		FileUID   string  `json:"file_uid"`
		DurationS float64 `json:"duration_s"`
	} `json:"media"`
	Transcript *struct {
		FileUID string `json:"file_uid"`
	} `json:"transcript"`
	Run struct {
		Source string `json:"source"` // transcript | audio
	} `json:"run"`
	Segmentation struct {
		Rev int `json:"rev"`
	} `json:"segmentation"`
	Paragraphs []STTParagraph `json:"paragraphs"`
	Chapters   []STTChapter   `json:"chapters"`
}

// STTParagraph: I is the index of the <p> of the transcript's doc2html, or of the heard paragraph (with Text) when
// the markup was built from the audio.
type STTParagraph struct {
	I       int     `json:"i"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Speaker *string `json:"speaker"`
	Text    *string `json:"text"`
}

type STTChapter struct {
	Type   string  `json:"type"`
	Title  string  `json:"title"`
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	PStart int     `json:"p_start"`
	PEnd   int     `json:"p_end"`
}

// STTAnnotation is an accepted annotation of a lesson (clip, drawing, ...) with its texts by language.
type STTAnnotation struct {
	ID     int64                        `json:"id"`
	Kind   string                       `json:"kind"`
	Start  float64                      `json:"start"`
	End    float64                      `json:"end"`
	Origin *string                      `json:"origin"`
	Texts  map[string]STTAnnotationText `json:"texts"`
}

type STTAnnotationText struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// STTFound is GET /cus/{uid}/find: where a phrase is said, the best first.
type STTFound struct {
	Language string           `json:"language"`
	Results  []STTFoundPhrase `json:"results"`
}

type STTFoundPhrase struct {
	Start     float64       `json:"start"`
	End       float64       `json:"end"`
	Score     float64       `json:"score"`
	Source    string        `json:"source"` // transcript | audio
	Context   string        `json:"context"`
	P         *int          `json:"p"`
	Paragraph *STTParagraph `json:"paragraph"`
	Chapter   *STTChapter   `json:"chapter"`
}

// STTSegments is GET /cus/{uid}/segments, only what the replays of earlier lessons need.
type STTSegments struct {
	Segments []struct {
		Start  float64 `json:"start"`
		End    float64 `json:"end"`
		Replay []struct {
			Kind   string  `json:"kind"`
			Source string  `json:"source"`
			Share  float64 `json:"share"`
		} `json:"replay"`
	} `json:"segments"`
}

// STTError is a failed archive-stt call; the body stays in logs.
type STTError struct {
	Status int
	Body   string
}

func (e *STTError) Error() string {
	return fmt.Sprintf("archive-stt: status %d: %s", e.Status, e.Body)
}

func (c *ArchiveSTT) Markup(ctx context.Context, uid string) (*STTMarkup, error) {
	var out STTMarkup
	found, err := c.get(ctx, "/cus/"+url.PathEscape(uid)+"/markup", nil, &out)
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// Annotations are the accepted annotations of a lesson (the public ones).
func (c *ArchiveSTT) Annotations(ctx context.Context, uid string) ([]STTAnnotation, error) {
	var out []STTAnnotation
	if _, err := c.get(ctx, "/cus/"+url.PathEscape(uid)+"/annotations", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *ArchiveSTT) Find(ctx context.Context, uid, language, phrase string, limit int) (*STTFound, error) {
	var out STTFound
	query := url.Values{"q": {phrase}, "limit": {strconv.Itoa(limit)}}
	if language != "" {
		query.Set("lang", language)
	}
	found, err := c.get(ctx, "/cus/"+url.PathEscape(uid)+"/find", query, &out)
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

func (c *ArchiveSTT) Segments(ctx context.Context, uid, language string) (*STTSegments, error) {
	var out STTSegments
	query := url.Values{}
	if language != "" {
		query.Set("lang", language)
	}
	found, err := c.get(ctx, "/cus/"+url.PathEscape(uid)+"/segments", query, &out)
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// get decodes a JSON answer into out; false without an error on 404.
func (c *ArchiveSTT) get(ctx context.Context, path string, query url.Values, out interface{}) (bool, error) {
	if c == nil || c.base == "" {
		return false, fmt.Errorf("archive-stt: not configured")
	}
	endpoint := c.base + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("archive-stt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := ioutil.ReadAll(io.LimitReader(resp.Body, 512))
		return false, &STTError{Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return false, fmt.Errorf("archive-stt: decode %s: %w", path, err)
	}
	return true, nil
}
