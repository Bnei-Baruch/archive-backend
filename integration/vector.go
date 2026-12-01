package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Clients for semantic search: an OpenAI-compatible embeddings endpoint and Qdrant's query API
// (directly or through the read-only ai-trns proxy). Both are safe for concurrent use.

const maxVectorResponseBytes = 16 << 20

// VectorServiceError is a non-2xx answer from the embeddings service or Qdrant.
// Message is the upstream error text (OpenAI {"error":{...}}, Qdrant {"status":{"error":...}}
// or proxy {"detail":...}); it is meant for logs, not for API clients.
type VectorServiceError struct {
	Service    string
	StatusCode int
	Code       string
	Message    string
}

func (e *VectorServiceError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: HTTP %d (%s): %s", e.Service, e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Service, e.StatusCode, e.Message)
}

type EmbeddingClient struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

// NewEmbeddingClient: baseURL is the OpenAI-style base ending with /v1 (".../v1/embeddings" is appended).
func NewEmbeddingClient(baseURL string, apiKey string, model string, timeout time.Duration) *EmbeddingClient {
	return &EmbeddingClient{
		endpoint: strings.TrimRight(baseURL, "/") + "/embeddings",
		apiKey:   apiKey,
		model:    model,
		client:   &http.Client{Timeout: timeout},
	}
}

type embeddingRequest struct {
	Input          []string `json:"input"`
	Model          string   `json:"model"`
	EncodingFormat string   `json:"encoding_format"`
}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Model string `json:"model"`
}

// Embed returns one vector per input, in input order, and the model id reported by the service
// (e.g. "BAAI/bge-m3@5617a9f6").
func (c *EmbeddingClient) Embed(ctx context.Context, inputs []string) ([][]float32, string, error) {
	if len(inputs) == 0 {
		return nil, "", nil
	}
	var resp embeddingResponse
	if err := c.postJSON(ctx, c.endpoint, embeddingRequest{Input: inputs, Model: c.model, EncodingFormat: "float"}, &resp); err != nil {
		return nil, "", err
	}
	vectors := make([][]float32, len(inputs))
	for _, item := range resp.Data {
		if item.Index < 0 || item.Index >= len(inputs) {
			return nil, "", fmt.Errorf("embeddings: response index %d out of range for %d inputs", item.Index, len(inputs))
		}
		vectors[item.Index] = item.Embedding
	}
	for i, vector := range vectors {
		if len(vector) == 0 {
			return nil, "", fmt.Errorf("embeddings: no vector for input %d", i)
		}
	}
	return vectors, resp.Model, nil
}

func (c *EmbeddingClient) postJSON(ctx context.Context, endpoint string, body interface{}, out interface{}) error {
	return doVectorJSON(ctx, c.client, "embeddings", http.MethodPost, endpoint, c.apiKey, body, out)
}

// VectorFilter narrows a vector query by chunk payload. Empty fields are not applied.
type VectorFilter struct {
	Language      string
	ContentTypes  []string
	CollectionUID string
	// DateFrom / DateTo are yyyy-MM-dd, inclusive; they need a datetime payload index on "date".
	DateFrom string
	DateTo   string
}

type VectorQuery struct {
	Vector    []float32
	Filter    VectorFilter
	GroupBy   string
	Limit     int
	GroupSize int
}

type VectorHit struct {
	Score   float64                `json:"score"`
	Payload map[string]interface{} `json:"payload"`
}

type VectorGroup struct {
	ID   interface{} `json:"id"`
	Hits []VectorHit `json:"hits"`
}

type QdrantClient struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewQdrantClient: baseURL is Qdrant itself (http://host:6333) or the ai-trns proxy prefix
// (https://.../ai-trns/qdrant); "/collections/..." is appended. The key is sent as a Bearer token,
// which both Qdrant and the ai-trns proxy accept.
func NewQdrantClient(baseURL string, apiKey string, timeout time.Duration) *QdrantClient {
	return &QdrantClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{Timeout: timeout},
	}
}

type qdrantGroupsResponse struct {
	Result struct {
		Groups []VectorGroup `json:"groups"`
	} `json:"result"`
}

// QueryGroups runs POST /collections/{collection}/points/query/groups.
func (c *QdrantClient) QueryGroups(ctx context.Context, collection string, q VectorQuery) ([]VectorGroup, error) {
	body := map[string]interface{}{
		"query":        q.Vector,
		"group_by":     q.GroupBy,
		"limit":        q.Limit,
		"group_size":   q.GroupSize,
		"with_payload": true,
		"params": map[string]interface{}{
			"quantization": map[string]interface{}{"rescore": true, "oversampling": 2.0},
		},
	}
	if filter := qdrantFilter(q.Filter); filter != nil {
		body["filter"] = filter
	}
	endpoint := fmt.Sprintf("%s/collections/%s/points/query/groups", c.baseURL, url.PathEscape(collection))
	var resp qdrantGroupsResponse
	if err := doVectorJSON(ctx, c.client, "qdrant", http.MethodPost, endpoint, c.apiKey, body, &resp); err != nil {
		return nil, err
	}
	return resp.Result.Groups, nil
}

func qdrantFilter(f VectorFilter) map[string]interface{} {
	must := []interface{}{}
	if f.Language != "" {
		must = append(must, map[string]interface{}{"key": "language", "match": map[string]interface{}{"value": f.Language}})
	}
	if len(f.ContentTypes) > 0 {
		must = append(must, map[string]interface{}{"key": "content_type", "match": map[string]interface{}{"any": f.ContentTypes}})
	}
	if f.CollectionUID != "" {
		must = append(must, map[string]interface{}{"key": "collection_uids", "match": map[string]interface{}{"value": f.CollectionUID}})
	}
	if f.DateFrom != "" || f.DateTo != "" {
		dateRange := map[string]interface{}{}
		if f.DateFrom != "" {
			dateRange["gte"] = f.DateFrom + "T00:00:00Z"
		}
		if f.DateTo != "" {
			dateRange["lte"] = f.DateTo + "T23:59:59Z"
		}
		must = append(must, map[string]interface{}{"key": "date", "range": dateRange})
	}
	if len(must) == 0 {
		return nil
	}
	return map[string]interface{}{"must": must}
}

func doVectorJSON(ctx context.Context, client *http.Client, service string, method string, endpoint string, apiKey string, body interface{}, out interface{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: marshal request: %w", service, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("%s: build request: %w", service, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", service, err)
	}
	defer resp.Body.Close()
	raw, err := ioutil.ReadAll(io.LimitReader(resp.Body, maxVectorResponseBytes))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", service, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseVectorServiceError(service, resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: decode response: %w", service, err)
	}
	return nil
}

func parseVectorServiceError(service string, status int, raw []byte) *VectorServiceError {
	e := &VectorServiceError{Service: service, StatusCode: status}
	var body struct {
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
		Status *struct {
			Error string `json:"error"`
		} `json:"status"`
		Detail interface{} `json:"detail"`
	}
	if json.Unmarshal(raw, &body) == nil {
		switch {
		case body.Error != nil:
			e.Message, e.Code = body.Error.Message, body.Error.Code
		case body.Status != nil && body.Status.Error != "":
			e.Message = body.Status.Error
		case body.Detail != nil:
			e.Message = fmt.Sprint(body.Detail)
		}
	}
	if e.Message == "" {
		text := strings.TrimSpace(string(raw))
		if len(text) > 300 {
			text = text[:300]
		}
		e.Message = text
	}
	return e
}
