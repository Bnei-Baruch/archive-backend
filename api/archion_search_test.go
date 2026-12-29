package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/gin-gonic/gin.v1"

	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type archionTestService func(ctx context.Context, request integration.ArchionSearchRequest) ([]integration.ArchionPassage, error)

func (f archionTestService) Search(ctx context.Context, request integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
	return f(ctx, request)
}

// archionTestDB is a database that answers the access check: UID and language of every public text.
type archionTestDB [][2]string

func (d archionTestDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d archionTestDB) Driver() driver.Driver                        { return nil }
func (d archionTestDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unexpected") }
func (d archionTestDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unexpected") }
func (d archionTestDB) Close() error                                 { return nil }
func (d archionTestDB) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &archionTestRows{texts: d}, nil
}

type archionTestRows struct{ texts archionTestDB }

func (r *archionTestRows) Columns() []string { return []string{"uid", "language"} }
func (r *archionTestRows) Close() error      { return nil }
func (r *archionTestRows) Next(row []driver.Value) error {
	if len(r.texts) == 0 {
		return io.EOF
	}
	row[0], row[1] = r.texts[0][0], r.texts[0][1]
	r.texts = r.texts[1:]
	return nil
}

// archionTestServer runs the search with the real Claude service. The model on the other side is a server that gives
// the prepared answers in turn. It returns the requests that the model got.
func archionTestServer(t *testing.T, archion archionTestService, db archionTestDB, modelAnswers ...string) (http.Handler, *llm.Runtime, *[]string) {
	asked := []string{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		asked = append(asked, string(body))
		if len(asked) > len(modelAnswers) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"secret provider details"}}`)
			return
		}
		_, _ = io.WriteString(w, modelAnswers[len(asked)-1])
	}))
	t.Cleanup(model.Close)
	sessions := llm.NewChatReasoningSessionStore(time.Minute)
	t.Cleanup(func() { _ = sessions.Close() })
	pricing := []llm.ModelPricing{{Model: "test-model", InputPer1MTokensUSD: 1, OutputPer1MTokensUSD: 2}}
	runtime := &llm.Runtime{
		Services:      map[string]llm.Service{llm.ProviderClaude: llm.NewClaudeServiceWithOptions("test-token", pricing, sessions, model.URL)},
		RunGuard:      llm.NewReasoningRunGuard(),
		Archion:       archion,
		ArchionConfig: &llm.ArchionSearchConfig{Provider: llm.ProviderClaude, Model: "test-model", MaxTokens: 1000, MaxIterations: 10, Timeout: 10 * time.Second},
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("LLM_RUNTIME", runtime)
		c.Set("MDB_DB", sql.OpenDB(db))
	})
	router.GET("/search", SearchHandler)
	return router, runtime, &asked
}

func archionTestToolCall(arguments string) string {
	return fmt.Sprintf(`{"content":[{"type":"tool_use","id":"call-1","name":"archion_search","input":%s}],"stop_reason":"tool_use","usage":{"input_tokens":1000,"output_tokens":100}}`, arguments)
}

func archionTestAnswer(answer string) string {
	text, _ := json.Marshal(answer)
	return fmt.Sprintf(`{"content":[{"type":"text","text":%s}],"stop_reason":"end_turn","usage":{"input_tokens":2000,"output_tokens":200}}`, text)
}

func getArchionSearch(router http.Handler, query string, params string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/search?provider=archion&q="+url.QueryEscape(query)+params, nil))
	return response
}

func TestArchionSearch(t *testing.T) {
	var searched integration.ArchionSearchRequest
	router, _, asked := archionTestServer(t,
		func(_ context.Context, request integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
			searched = request
			return []integration.ArchionPassage{
				{MDBUID: "unituid1", ResultType: "units", Language: "ru", Title: "Название урока", Text: "Начало. Любовь <больше> страха & сомнений. Конец."},
				{MDBUID: "sourceu1", ResultType: "sources", Language: "he", Title: "Статья", FullTitle: "Автор > Книга <1> & 2 > Статья", Text: "אהבת הבריות. עוד משפט."},
				{MDBUID: "7-100", ResultType: "posts", Language: "ru", Title: "Запись", Text: "Запись о любви."},
				{MDBUID: "closedu1", ResultType: "units", Language: "ru", FullTitle: "Закрытый урок", Text: "Закрытый текст."},
			}, nil
		},
		archionTestDB{{"unituid1", "ru"}, {"sourceu1", "he"}, {"7-100", ""}},
		archionTestToolCall(`{"dense_query":"Человек ищет любовь, которая сильнее страха","language":"ru"}`),
		archionTestAnswer(`{"note":"Нашлось не всё.","results":[
			{"mdb_uid":"unituid1","quote":"Любовь <больше> страха & сомнений.","reason":"О любви и страхе."},
			{"mdb_uid":"closedu1","quote":"Закрытый текст.","reason":"Модель не могла этого видеть."},
			{"mdb_uid":"unituid1","quote":"Конец.","reason":"Повтор."},
			{"mdb_uid":"sourceu1","quote":"אהבת הבריות.","reason":"Первоисточник."},
			{"mdb_uid":"7-100","quote":"Запись о любви.","reason":"Не поместилось на страницу."}
		]}`))
	response := getArchionSearch(router, "  Любовь сильнее \"страха\"? ", "&language=ru&page_no=1&page_size=2&sort_by=relevance&deb=true")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	var body struct {
		Language     string `json:"language"`
		SearchResult struct {
			Hits struct {
				Total int
				Hits  []struct {
					Score     float64 `json:"_score"`
					Index     string  `json:"_index"`
					Type      string  `json:"_type"`
					Highlight map[string][]string
					Source    map[string]string `json:"_source"`
				}
			}
		} `json:"search_result"`
		Meta map[string]interface{}
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Equal(t, "ru", body.Language)
	hits := body.SearchResult.Hits
	require.Equal(t, 2, hits.Total)
	require.Len(t, hits.Hits, 2)
	require.Equal(t, "prod_results_ru", hits.Hits[0].Index)
	require.Equal(t, "result", hits.Hits[0].Type)
	require.Equal(t, map[string][]string{"content": {"Любовь &lt;больше&gt; страха &amp; сомнений."}}, hits.Hits[0].Highlight)
	require.Equal(t, map[string]string{"mdb_uid": "unituid1", "result_type": "units", "reason": "О любви и страхе."}, hits.Hits[0].Source)
	require.Equal(t, "prod_results_he", hits.Hits[1].Index)
	require.Equal(t, map[string]string{"mdb_uid": "sourceu1", "result_type": "sources", "title": "Автор > Книга &lt;1> &amp; 2 > Статья", "reason": "Первоисточник."}, hits.Hits[1].Source)
	require.Greater(t, hits.Hits[0].Score, hits.Hits[1].Score)
	require.Equal(t, "Нашлось не всё.", body.Meta["note"])
	require.InDelta(t, 0.0036, body.Meta["cost_usd"], 1e-9)
	require.Contains(t, body.Meta, "took_ms")
	require.NotContains(t, response.Body.String(), "Закрытый")

	require.Equal(t, "Человек ищет любовь, которая сильнее страха", searched.DenseQuery)
	require.Len(t, *asked, 2)
	require.Contains(t, (*asked)[0], `"text":"Любовь сильнее \"страха\"?\n\nSite language: Russian"`, "the model must get the visitor's own words")
	require.Contains(t, (*asked)[0], "You find passages in the archive")
	require.Contains(t, (*asked)[1], "Начало. Любовь")
	require.Contains(t, (*asked)[1], "Название урока")
	require.NotContains(t, (*asked)[1], "Закрытый", "the model must not see closed texts")
}

func TestArchionSearchSiteLanguage(t *testing.T) {
	for _, tc := range []struct {
		query, siteLanguage string
		want                string
	}{
		{"Arvut", "ru", `Arvut\n\nSite language: Russian"`},
		{"613", "ua", `613\n\nSite language: Ukrainian"`},
		{"envy of friends", "he", `envy of friends\n\nSite language: Hebrew"`},
		{"how to forgive father", "he", `"how to forgive father"`},
		{"1 2 3 4", "ru", `1 2 3 4\n\nSite language: Russian"`},
		{"страх", "ua", `страх\n\nSite language: Ukrainian"`},
		{"душа", "bg", `душа\n\nSite language: Bulgarian"`},
		{"страх", "he", `"страх"`},
		{"как простить своего отца", "ua", `"как простить своего отца"`},
		{"שמחה", "ru", `"שמחה"`},
	} {
		router, _, asked := archionTestServer(t, nil, nil)
		getArchionSearch(router, tc.query, "&language="+tc.siteLanguage)
		require.Len(t, *asked, 1)
		require.Contains(t, (*asked)[0], tc.want)
	}
}

func TestArchionSearchSourceWithoutParents(t *testing.T) {
	router, _, _ := archionTestServer(t,
		func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
			return []integration.ArchionPassage{{MDBUID: "sourceu1", ResultType: "sources", Language: "he", Title: "Статья", Text: "אהבת הבריות."}}, nil
		},
		archionTestDB{{"sourceu1", "he"}},
		archionTestToolCall(`{"dense_query":"מה זאת אהבת הבריות","language":"he"}`),
		archionTestAnswer(`{"note":"","results":[{"mdb_uid":"sourceu1","quote":"אהבת הבריות.","reason":"Первоисточник."}]}`))
	response := getArchionSearch(router, "אהבת הבריות", "&language=he")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"title":"Статья"`)
}

// The last iteration goes without tools, and Claude models with preserved thinking may reject a request whose tools have
// changed. Even a clumsy run has to finish before it.
func TestArchionSearchKeepsToolsInEveryRequest(t *testing.T) {
	searches := 0
	search := archionTestToolCall(`{"dense_query":"Человек ищет любовь","language":"ru"}`)
	router, _, asked := archionTestServer(t,
		func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
			searches++
			return []integration.ArchionPassage{{MDBUID: "unituid1", ResultType: "units", Language: "ru", Text: "Любовь."}}, nil
		},
		archionTestDB{{"unituid1", "ru"}},
		search, search, search, search, search, archionTestAnswer("Вот что нашлось."),
		archionTestAnswer(`{"note":"","results":[{"mdb_uid":"unituid1","quote":"Любовь.","reason":"О любви."}]}`))
	response := getArchionSearch(router, "Любовь", "&language=ru")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "О любви.")
	require.Equal(t, 4, searches)
	require.Len(t, *asked, 7)
	for _, request := range *asked {
		require.Contains(t, request, `"tools":[`)
	}
}

func TestArchionSearchNothingFound(t *testing.T) {
	router, _, _ := archionTestServer(t, func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		return nil, nil
	}, nil, archionTestToolCall(`{"dense_query":"d","language":"en"}`), archionTestAnswer(`{"results":[],"note":"Nothing was found."}`))
	response := getArchionSearch(router, "something", "&language=en")
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"hits":{"total":0,"max_score":null,"hits":[]}`)
	require.Contains(t, response.Body.String(), `"note":"Nothing was found."`)
	require.NotContains(t, response.Body.String(), "cost_usd")
}

func TestArchionSearchRejectsWithoutAskingTheModel(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		code        int
		contains    string
	}{
		{"unknown-provider", "provider=other&q=love", http.StatusBadRequest, `"code":"unknown_provider"`},
		{"no-query", "provider=archion&language=ru", http.StatusBadRequest, `"code":"bad_request"`},
		{"too-long", "provider=archion&q=" + strings.Repeat("a", 5000), http.StatusBadRequest, `"max_characters"`},
		{"filters", "provider=archion&q=love+author:bs", http.StatusBadRequest, "does not support filters"},
		{"page-zero", "provider=archion&q=love&page_no=0", http.StatusBadRequest, "page_no expects a positive number"},
		{"page-size", "provider=archion&q=love&page_size=many", http.StatusBadRequest, "page_size expects a positive number"},
		{"next-page", "provider=archion&q=love&page_no=2", http.StatusOK, `"total":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _, asked := archionTestServer(t, nil, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/search?"+tc.query, nil))
			require.Equal(t, tc.code, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), tc.contains)
			require.Empty(t, *asked)
		})
	}
}

func TestArchionSearchIsOptIn(t *testing.T) {
	router, runtime, _ := archionTestServer(t, nil, nil)
	runtime.Archion, runtime.ArchionConfig = nil, nil
	response := getArchionSearch(router, "love", "")
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), `"code":"unknown_provider"`)

	// Without provider the regular search answers, here with its own check of an empty query.
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/search?q=", nil))
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.NotContains(t, response.Body.String(), "code")
}

func TestArchionSearchFailures(t *testing.T) {
	search := archionTestToolCall(`{"dense_query":"d","language":"en"}`)
	outage := func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		return nil, &integration.ArchionError{StatusCode: http.StatusBadGateway, Message: "secret service details"}
	}
	hangs := func(ctx context.Context, _ integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	for _, tc := range []struct {
		name    string
		archion archionTestService
		answers []string
	}{
		{"model", nil, nil},
		{"service", outage, []string{search}},
		{"timeout", hangs, []string{search}},
		{"not-json", func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
			return nil, nil
		}, []string{search, archionTestAnswer("secret words")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, runtime, _ := archionTestServer(t, tc.archion, nil, tc.answers...)
			runtime.ArchionConfig.Timeout = 300 * time.Millisecond
			response := getArchionSearch(router, "love", "&deb=true")
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.JSONEq(t, `{"status":"error","code":"search_failed","error":"search failed"}`, response.Body.String())
		})
	}
}

func TestArchionSearchLimitOfTheIndex(t *testing.T) {
	search := archionTestToolCall(`{"dense_query":"d","language":"en"}`)
	for _, allowed := range []int{0, 1} { // the limit can be reached in the middle of a question
		t.Run(fmt.Sprintf("after-%d", allowed), func(t *testing.T) {
			searches := 0
			router, _, asked := archionTestServer(t, func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
				searches++
				if searches > allowed {
					return nil, &integration.ArchionError{StatusCode: http.StatusTooManyRequests, RetryAfter: "3600", Message: "secret service details"}
				}
				return []integration.ArchionPassage{{MDBUID: "unituid1", ResultType: "units", Language: "en", Text: "Love is a law."}}, nil
			}, archionTestDB{{"unituid1", "en"}}, search, search, archionTestAnswer(`{"results":[{"mdb_uid":"unituid1","quote":"Love is a law.","reason":"r"}],"note":""}`))
			response := getArchionSearch(router, "love", "")
			require.Equal(t, http.StatusTooManyRequests, response.Code)
			require.Equal(t, "3600", response.Header().Get("Retry-After"))
			require.JSONEq(t, `{"status":"error","code":"search_limit_reached","error":"too many searches, try again later"}`, response.Body.String())
			require.Len(t, *asked, allowed+1, "the model must not be asked again")
		})
	}
}

func TestArchionSearchReleasesRunSlots(t *testing.T) {
	router, _, asked := archionTestServer(t, nil, nil) // the model fails every time
	const moreThanRunSlots = 40
	for i := 0; i < moreThanRunSlots; i++ {
		require.Equal(t, http.StatusInternalServerError, getArchionSearch(router, "love", "").Code)
	}
	require.Len(t, *asked, moreThanRunSlots)
}

func TestArchionSearchStopsWhenTheVisitorLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	router, _, asked := archionTestServer(t, func(ctx context.Context, _ integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil, archionTestToolCall(`{"dense_query":"d","language":"en"}`))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/search?provider=archion&q=love", nil).WithContext(ctx))
	require.Equal(t, 499, response.Code)
	require.Len(t, *asked, 1, "the model must not be asked again")
}
