package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestEmbedSendsOpenAIRequestAndRestoresInputOrder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ai-trns/v1/embeddings" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("unexpected Authorization header %q", got)
		}
		var body embeddingRequest
		raw, _ := ioutil.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("bad request body: %v", err)
		}
		if body.Model != "bge-m3" || body.EncodingFormat != "float" || !reflect.DeepEqual(body.Input, []string{"a", "b"}) {
			t.Errorf("unexpected request body %+v", body)
		}
		// Out of order on purpose: the client must order by index.
		w.Write([]byte(`{"object":"list","model":"BAAI/bge-m3@5617a9f6","data":[
			{"object":"embedding","index":1,"embedding":[0.2,0.3]},
			{"object":"embedding","index":0,"embedding":[0.0,0.1]}]}`))
	}))
	defer server.Close()

	client := NewEmbeddingClient(server.URL+"/ai-trns/v1/", "secret", "bge-m3", time.Second)
	vectors, model, err := client.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if model != "BAAI/bge-m3@5617a9f6" {
		t.Fatalf("unexpected model %q", model)
	}
	if !reflect.DeepEqual(vectors, [][]float32{{0.0, 0.1}, {0.2, 0.3}}) {
		t.Fatalf("unexpected vectors %v", vectors)
	}
}

func TestEmbedFailsWhenAVectorIsMissing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1]}]}`))
	}))
	defer server.Close()

	_, _, err := NewEmbeddingClient(server.URL+"/v1", "", "bge-m3", time.Second).Embed(context.Background(), []string{"a", "b"})
	if err == nil {
		t.Fatal("expected an error for a missing vector")
	}
}

func TestVectorServiceErrorsKeepUpstreamMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		message string
		code    string
	}{
		"openai":  {400, `{"error":{"message":"input 0 has 1300 tokens","type":"invalid_request_error","code":"input_too_long"}}`, "input 0 has 1300 tokens", "input_too_long"},
		"proxy":   {504, `{"detail":"upstream timeout"}`, "upstream timeout", ""},
		"qdrant":  {400, `{"status":{"error":"Bad request: Index required"},"time":0.1}`, "Bad request: Index required", ""},
		"no json": {502, `bad gateway`, "bad gateway", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()

			_, _, err := NewEmbeddingClient(server.URL+"/v1", "", "bge-m3", time.Second).Embed(context.Background(), []string{"a"})
			var serviceErr *VectorServiceError
			if !errors.As(err, &serviceErr) {
				t.Fatalf("expected VectorServiceError, got %v", err)
			}
			if serviceErr.StatusCode != tc.status || serviceErr.Message != tc.message || serviceErr.Code != tc.code {
				t.Fatalf("unexpected error %+v", serviceErr)
			}
		})
	}
}

func TestQueryGroupsBuildsFilterAndParsesGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ai-trns/qdrant/collections/archive_chunks/points/query/groups" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("unexpected Authorization header %q", got)
		}
		var body map[string]interface{}
		raw, _ := ioutil.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("bad request body: %v", err)
		}
		if body["group_by"] != "unit_uid" || body["limit"] != float64(5) || body["group_size"] != float64(2) || body["with_payload"] != true {
			t.Errorf("unexpected query fields %v", body)
		}
		wantFilter := map[string]interface{}{"must": []interface{}{
			map[string]interface{}{"key": "language", "match": map[string]interface{}{"value": "he"}},
			map[string]interface{}{"key": "content_type", "match": map[string]interface{}{"any": []interface{}{"LESSON_PART"}}},
			map[string]interface{}{"key": "collection_uids", "match": map[string]interface{}{"value": "col1"}},
			map[string]interface{}{"key": "date", "range": map[string]interface{}{"gte": "2020-01-01T00:00:00Z", "lte": "2020-12-31T23:59:59Z"}},
		}}
		if !reflect.DeepEqual(body["filter"], wantFilter) {
			t.Errorf("unexpected filter %v", body["filter"])
		}
		w.Write([]byte(`{"status":"ok","result":{"groups":[{"id":"u1","hits":[{"id":7,"score":0.73,"payload":{"unit_uid":"u1","text":"t"}}]}]}}`))
	}))
	defer server.Close()

	groups, err := NewQdrantClient(server.URL+"/ai-trns/qdrant", "key", time.Second).QueryGroups(context.Background(), "archive_chunks", VectorQuery{
		Vector:    []float32{0.1, 0.2},
		Filter:    VectorFilter{Language: "he", ContentTypes: []string{"LESSON_PART"}, CollectionUID: "col1", DateFrom: "2020-01-01", DateTo: "2020-12-31"},
		GroupBy:   "unit_uid",
		Limit:     5,
		GroupSize: 2,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(groups) != 1 || len(groups[0].Hits) != 1 || groups[0].Hits[0].Score != 0.73 || groups[0].Hits[0].Payload["unit_uid"] != "u1" {
		t.Fatalf("unexpected groups %+v", groups)
	}
}

func TestQueryGroupsOmitsEmptyFilter(t *testing.T) {
	if filter := qdrantFilter(VectorFilter{}); filter != nil {
		t.Fatalf("expected no filter, got %v", filter)
	}
}

func TestVectorClientsHonorContextCancellation(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := NewEmbeddingClient(server.URL+"/v1", "", "bge-m3", 10*time.Second).Embed(ctx, []string{"a"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
