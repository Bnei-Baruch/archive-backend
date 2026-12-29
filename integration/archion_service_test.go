package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// archionTestServer answers with the given statuses and bodies in turn and records what it was asked.
func archionTestServer(t *testing.T, answers ...func(w http.ResponseWriter)) (ArchionService, *[]*http.Request, *[]string) {
	requests, bodies := []*http.Request{}, []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		requests, bodies = append(requests, r), append(bodies, string(body))
		require.LessOrEqual(t, len(requests), len(answers), "unexpected extra request")
		answers[len(requests)-1](w)
	}))
	t.Cleanup(server.Close)
	service, err := NewArchionService(server.URL+"/api/v1/search", "test-token")
	require.NoError(t, err)
	return service, &requests, &bodies
}

func archionTestAnswer(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestNewArchionServiceRequiresURLAndToken(t *testing.T) {
	for _, config := range [][2]string{{"", "token"}, {"https://archion.test", " "}, {"archion.test/search", "token"}} {
		_, err := NewArchionService(config[0], config[1])
		require.Error(t, err)
	}
}

func TestArchionSearchRequestAndAnswer(t *testing.T) {
	service, requests, bodies := archionTestServer(t, archionTestAnswer(http.StatusOK, `{"results":[
		{"chunk_text":"текст","mdb_uid":"unituid1","title":"Урок","full_title":"","language":"ru","result_type":"units","content_type":"LESSON_PART","is_original":true,"effective_date":"2020-01-02","chunk_index":3,"total_chunks":9,"score":0.5,"media_url":null},
		{"chunk_text":"מקור","mdb_uid":"sourceu1","title":"ב","full_title":"א > ב","language":"he","result_type":"sources","content_type":null,"effective_date":null,"chunk_index":0,"total_chunks":1}
	],"meta":{"took_ms":12}}`))
	passages, err := service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "вопрос", Language: "ru", Limit: 20})
	require.NoError(t, err)
	require.Equal(t, []ArchionPassage{
		{MDBUID: "unituid1", ResultType: "units", ContentType: "LESSON_PART", Title: "Урок", EffectiveDate: "2020-01-02", Language: "ru", ChunkIndex: 3, TotalChunks: 9, Text: "текст"},
		{MDBUID: "sourceu1", ResultType: "sources", Title: "ב", FullTitle: "א > ב", Language: "he", TotalChunks: 1, Text: "מקור"},
	}, passages)

	request := (*requests)[0]
	require.Equal(t, http.MethodPost, request.Method)
	require.Equal(t, "/api/v1/search", request.URL.Path)
	require.Equal(t, "Bearer test-token", request.Header.Get("Authorization"))
	require.Equal(t, "application/json", request.Header.Get("Content-Type"))
	// The service rejects empty and unknown fields, so optional ones must be left out.
	require.JSONEq(t, `{"dense_query":"вопрос","language":"ru","limit":20}`, (*bodies)[0])
}

func TestArchionSearchRetriesOnlyOutages(t *testing.T) {
	found := archionTestAnswer(http.StatusOK, `{"results":[]}`)
	for _, tc := range []struct {
		name     string
		first    func(w http.ResponseWriter)
		requests int
	}{
		{"server-error", archionTestAnswer(http.StatusInternalServerError, `{"status":"error","code":"search_failed","error":"search failed"}`), 2},
		{"proxy-page", archionTestAnswer(http.StatusBadGateway, `<html>Bad gateway</html>`), 2},
		{"broken-connection", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, 2},
		{"bad-request", archionTestAnswer(http.StatusBadRequest, `{"status":"error","code":"bad_request","error":"language: wrong"}`), 1},
		{"rate-limited", archionTestAnswer(http.StatusTooManyRequests, `{"status":"error","code":"rate_limited","error":"later"}`), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, requests, _ := archionTestServer(t, tc.first, found)
			_, err := service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "q"})
			require.Len(t, *requests, tc.requests)
			if tc.requests == 2 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestArchionSearchErrors(t *testing.T) {
	service, _, _ := archionTestServer(t, archionTestAnswer(http.StatusBadRequest, `{"status":"error","code":"bad_request","error":"language: wrong"}`))
	_, err := service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "q"})
	var failure *ArchionError
	require.True(t, errors.As(err, &failure))
	require.Equal(t, ArchionError{StatusCode: http.StatusBadRequest, Code: "bad_request", Message: "language: wrong"}, *failure)

	service, _, _ = archionTestServer(t, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err = service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "q"})
	require.True(t, errors.As(err, &failure))
	require.Equal(t, ArchionError{StatusCode: http.StatusTooManyRequests, RetryAfter: "3600"}, *failure)

	page := archionTestAnswer(http.StatusServiceUnavailable, `<html>secret page</html>`)
	service, _, _ = archionTestServer(t, page, page)
	_, err = service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "q"})
	require.True(t, errors.As(err, &failure))
	require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
	require.NotContains(t, err.Error(), "secret page")

	endless := archionTestAnswer(http.StatusOK, `{"results":[{"chunk_text":"`+strings.Repeat("a", archionMaxResponseBytes)+`"}]}`)
	service, _, _ = archionTestServer(t, endless, endless)
	_, err = service.Search(context.Background(), ArchionSearchRequest{DenseQuery: "q"})
	require.Error(t, err)
	require.Less(t, len(err.Error()), 200)
}

func TestArchionSearchHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	service, requests, _ := archionTestServer(t, func(http.ResponseWriter) { cancel(); panic(http.ErrAbortHandler) })
	_, err := service.Search(ctx, ArchionSearchRequest{DenseQuery: "q"})
	require.Error(t, err)
	require.Len(t, *requests, 1, "a canceled search must not be repeated")
	require.NotContains(t, err.Error(), "test-token")
}
