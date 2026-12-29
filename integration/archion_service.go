package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// The service itself gives up on a search after 30 seconds and returns an error.
	archionRequestTimeout = 35 * time.Second
	// Only a failure that comes back quickly is worth a second try.
	archionQuickFailure     = 5 * time.Second
	archionMaxResponseBytes = 4 << 20
)

// ArchionService searches Archion, a semantic index of the archive: lessons, articles, sources and
// blog posts cut into passages. It returns passages and does not know access rights, so callers must
// check that a passage is still public before using it.
type ArchionService interface {
	Search(ctx context.Context, request ArchionSearchRequest) ([]ArchionPassage, error)
}

type ArchionSearchRequest struct {
	DenseQuery    string   `json:"dense_query"`
	ExactTerms    []string `json:"exact_terms,omitempty"`
	Language      string   `json:"language,omitempty"`
	ResultType    string   `json:"result_type,omitempty"`
	DateFrom      string   `json:"date_from,omitempty"`
	DateTo        string   `json:"date_to,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	MethodVersion string   `json:"method_version,omitempty"`
}

type ArchionPassage struct {
	MDBUID        string `json:"mdb_uid"`
	ResultType    string `json:"result_type"`
	ContentType   string `json:"content_type,omitempty"`
	Title         string `json:"title,omitempty"`
	FullTitle     string `json:"full_title,omitempty"` // with the parents: "author > book > article"; most units have none
	EffectiveDate string `json:"effective_date,omitempty"`
	Language      string `json:"language"`
	ChunkIndex    int    `json:"chunk_index"`
	TotalChunks   int    `json:"total_chunks"`
	Text          string `json:"chunk_text"`
}

// ArchionError is an error answer of the service. Message of a 400 is written for the model that built the query.
type ArchionError struct {
	StatusCode int    `json:"-"`
	RetryAfter string `json:"-"` // seconds, set when the limit of searches is reached
	Code       string `json:"code"`
	Message    string `json:"error"`
}

func (e *ArchionError) Error() string {
	return fmt.Sprintf("archion: status=%d code=%q: %s", e.StatusCode, e.Code, e.Message)
}

type DefaultArchionService struct {
	client *http.Client
	url    string
	token  string
}

func NewArchionService(url string, token string) (ArchionService, error) {
	url, token = strings.TrimSpace(url), strings.TrimSpace(token)
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") || token == "" {
		return nil, errors.New("archion.url (a full address, with https://) and archion.token are required")
	}
	return &DefaultArchionService{url: url, token: token, client: &http.Client{Timeout: archionRequestTimeout}}, nil
}

func (s *DefaultArchionService) Search(ctx context.Context, request ArchionSearchRequest) ([]ArchionPassage, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("json.Marshal: %w", err)
	}
	started := time.Now()
	passages, err := s.post(ctx, body)
	if err != nil && isArchionOutage(err) && time.Since(started) < archionQuickFailure {
		passages, err = s.post(ctx, body)
	}
	return passages, err
}

func (s *DefaultArchionService) post(ctx context.Context, body []byte) ([]ArchionPassage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("http.NewRequestWithContext: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "archive-backend")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client.Do: %w", err)
	}
	defer resp.Body.Close()

	decoder := json.NewDecoder(io.LimitReader(resp.Body, archionMaxResponseBytes))
	if resp.StatusCode != http.StatusOK {
		failure := &ArchionError{}
		// A proxy on the way can answer with HTML. The status is all we need then.
		_ = decoder.Decode(failure)
		failure.StatusCode, failure.RetryAfter = resp.StatusCode, resp.Header.Get("Retry-After")
		return nil, failure
	}
	var payload struct {
		Results []ArchionPassage `json:"results"`
	}
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("archion: invalid response: %w", err)
	}
	return payload.Results, nil
}

// isArchionOutage tells a failure of the service or the network from a refusal (4xx), which will not change on a retry.
func isArchionOutage(err error) bool {
	var failure *ArchionError
	return !errors.As(err, &failure) || failure.StatusCode >= http.StatusInternalServerError
}
