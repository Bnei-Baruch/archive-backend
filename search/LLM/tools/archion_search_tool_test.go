package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type archionServiceFunc func(ctx context.Context, request integration.ArchionSearchRequest) ([]integration.ArchionPassage, error)

func (f archionServiceFunc) Search(ctx context.Context, request integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
	return f(ctx, request)
}

// archionToolForTest treats every passage as public.
func archionToolForTest(question string, service archionServiceFunc) *ArchionSearchTool {
	tool := NewArchionSearchTool(service, nil, question)
	tool.publicTexts = func(_ context.Context, passages []integration.ArchionPassage) (map[archionText]bool, error) {
		texts := map[archionText]bool{}
		for _, passage := range passages {
			texts[archionText{mdbUID: passage.MDBUID, language: passage.Language}] = true
		}
		return texts, nil
	}
	return tool
}

func executeArchionSearch(t *testing.T, tool *ArchionSearchTool, arguments string) (archionSearchToolResult, error) {
	payload, err := tool.Execute(context.Background(), json.RawMessage(arguments))
	result := archionSearchToolResult{}
	if err == nil {
		require.NoError(t, json.Unmarshal([]byte(payload), &result))
	}
	return result, err
}

func TestArchionSearchToolRequest(t *testing.T) {
	var request integration.ArchionSearchRequest
	tool := archionToolForTest("Рав говорил: «Нет иного, кроме Него». Где это?", func(_ context.Context, r integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		request = r
		return []integration.ArchionPassage{{MDBUID: "unituid1", Language: "ru", ResultType: "units", Text: "текст"}}, nil
	})
	result, err := executeArchionSearch(t, tool, `{
		"dense_query": "Человек ищет, что значит, что всё приходит от одной силы",
		"exact_terms": ["точка в сердце", "нет иного кроме него", "иного, кроме Не", "Творец", " "],
		"language": "ru", "result_type": "units", "date_from": "2019-01-01", "date_to": "2020-01-01"
	}`)
	require.NoError(t, err)
	require.Equal(t, integration.ArchionSearchRequest{
		DenseQuery: "Человек ищет, что значит, что всё приходит от одной силы",
		// Phrases stay only when they are the visitor's own words, regardless of case and punctuation.
		ExactTerms: []string{"нет иного кроме него", "Творец"},
		Language:   "ru", ResultType: "units", DateFrom: "2019-01-01", DateTo: "2020-01-01",
		Limit: archionSearchPassages, MethodVersion: archionSearchMethodVersion,
	}, request)
	require.Equal(t, "текст", result.Results[0].Text)
}

func TestArchionSearchToolHidesClosedTexts(t *testing.T) {
	tool := archionToolForTest("q", func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		return []integration.ArchionPassage{
			{MDBUID: "public-u", Language: "he", ResultType: "units", Text: "public"},
			{MDBUID: "public-u", Language: "ru", ResultType: "units", Text: "no public text in this language"},
			{MDBUID: "closed-u", Language: "he", ResultType: "units", Text: "closed"},
			{MDBUID: "1-100", Language: "ru", ResultType: "posts", Text: "post"},
			{MDBUID: "1-101", Language: "ru", ResultType: "posts", Text: "filtered post"},
		}, nil
	})
	tool.publicTexts = func(context.Context, []integration.ArchionPassage) (map[archionText]bool, error) {
		return map[archionText]bool{{"public-u", "he"}: true, {"1-100", ""}: true}, nil
	}
	result, err := executeArchionSearch(t, tool, `{"dense_query":"d","language":"he"}`)
	require.NoError(t, err)
	require.Len(t, result.Results, 2)
	require.Equal(t, "public", result.Results[0].Text)
	require.Equal(t, "post", result.Results[1].Text)
	_, _, found := tool.Quote("closed-u", "closed")
	require.False(t, found, "a closed text must not be quoted even if the model names it")

	tool.publicTexts = func(context.Context, []integration.ArchionPassage) (map[archionText]bool, error) {
		return nil, errors.New("database is down")
	}
	result, err = executeArchionSearch(t, tool, `{"dense_query":"d","language":"he"}`)
	require.NoError(t, err)
	require.Empty(t, result.Results, "nothing may be shown when access can not be checked")
	require.Contains(t, result.Message, "not available")
	require.Len(t, tool.passages["public-u"], 1)

	tool.passages = map[string][]integration.ArchionPassage{}
	_, err = executeArchionSearch(t, tool, `{"dense_query":"d","language":"he"}`)
	require.EqualError(t, err, "archion_search: failed to check access: database is down")
}

func TestArchionSearchToolLimitsSearches(t *testing.T) {
	searches := 0
	tool := archionToolForTest("q", func(_ context.Context, r integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		if r.Language == "xx" {
			return nil, &integration.ArchionError{StatusCode: http.StatusBadRequest, Code: "bad_request", Message: "language: use one of he, ru, en"}
		}
		searches++
		return []integration.ArchionPassage{}, nil
	})
	for _, arguments := range []string{`{"dense_query":" ","language":"ru"}`, `{"dense_query":"d","language":"xx"}`, `{"dense_query":5}`} {
		for i := 0; i <= archionSearchMaxSearches; i++ {
			_, err := executeArchionSearch(t, tool, arguments)
			var recoverable *llm.RecoverableToolError
			require.True(t, errors.As(err, &recoverable), "the model must be able to correct %s: %v", arguments, err)
		}
	}
	_, err := executeArchionSearch(t, tool, `{"dense_query":"d","language":"xx"}`)
	require.Contains(t, err.Error(), "language: use one of he, ru, en")

	for i := 0; i < archionSearchMaxSearches; i++ {
		result, err := executeArchionSearch(t, tool, `{"dense_query":"d","language":"ru"}`)
		require.NoError(t, err)
		require.Empty(t, result.Message)
		require.NotNil(t, result.Results, "the model must get an empty list, not null")
	}
	result, err := executeArchionSearch(t, tool, `{"dense_query":"d","language":"ru"}`)
	require.NoError(t, err)
	require.Contains(t, result.Message, "No searches left")
	require.Equal(t, archionSearchMaxSearches, searches)
}

func TestArchionSearchToolOutage(t *testing.T) {
	outage := &integration.ArchionError{StatusCode: http.StatusBadGateway}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	down := true
	tool := archionToolForTest("q", func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		if down {
			return nil, outage
		}
		return []integration.ArchionPassage{{MDBUID: "unituid1", Language: "ru", Text: "текст"}}, nil
	})
	arguments := json.RawMessage(`{"dense_query":"d","language":"ru"}`)

	_, err := tool.Execute(ctx, arguments)
	require.Equal(t, outage, err, "there is nothing to answer with")
	down = false
	_, err = tool.Execute(ctx, arguments)
	require.NoError(t, err)
	down = true
	payload, err := tool.Execute(ctx, arguments)
	require.NoError(t, err)
	require.Contains(t, payload, "Answer with the passages you already have")
	cancel()
	_, err = tool.Execute(ctx, arguments)
	require.Error(t, err, "a canceled search must stop the run")
}

// The outcome must not depend on which of two parallel searches ends first.
func TestArchionSearchToolOutageOfOneInParallel(t *testing.T) {
	outage := &integration.ArchionError{StatusCode: http.StatusBadGateway}
	for _, secondFails := range []bool{false, true} {
		started, firstFailed := make(chan struct{}), make(chan struct{})
		tool := archionToolForTest("q", func(_ context.Context, r integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
			if r.DenseQuery == "first" {
				<-started
				return nil, outage
			}
			close(started)
			<-firstFailed
			if secondFails {
				return nil, outage
			}
			return []integration.ArchionPassage{{MDBUID: "unituid1", Language: "ru", Text: "текст"}}, nil
		})
		second := make(chan error, 1)
		go func() {
			_, err := tool.Execute(context.Background(), json.RawMessage(`{"dense_query":"second","language":"ru"}`))
			second <- err
		}()
		<-started
		payload, err := tool.Execute(context.Background(), json.RawMessage(`{"dense_query":"first","language":"ru"}`))
		require.NoError(t, err, "the other search may still find something")
		require.Contains(t, payload, "The search is not available now")
		close(firstFailed)
		if secondFails {
			require.Equal(t, outage, <-second, "there is nothing to answer with")
			continue
		}
		require.NoError(t, <-second)
		require.Len(t, tool.passages["unituid1"], 1)
	}
}

func TestArchionSearchToolRunsInParallel(t *testing.T) {
	tool := archionToolForTest("q", func(_ context.Context, r integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		return []integration.ArchionPassage{{MDBUID: "unituid1", Language: "ru", Text: r.DenseQuery}}, nil
	})
	wg := sync.WaitGroup{}
	for i := 0; i < 2*archionSearchMaxSearches; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = tool.Execute(context.Background(), json.RawMessage(`{"dense_query":"d","language":"ru"}`))
		}()
	}
	wg.Wait()
	require.Len(t, tool.passages["unituid1"], archionSearchMaxSearches)
}

func TestArchionSearchToolQuote(t *testing.T) {
	const first = "Человек приходит в группу. Он не чувствует товарищей.  Постепенно это меняется.\nИ тогда он видит себя."
	const second = "Во втором отрывке говорят о другом. Здесь нет ничего общего с первым."
	const third = "Начало третьего. Говорят, что неправда, что Творец сердится на человека. «Страх — это не враг: он показывает, где не хватает связи»."
	long := "Начало. " + strings.Repeat("Длинное предложение без особого смысла. ", 40)
	passages := []integration.ArchionPassage{
		{MDBUID: "unituid1", Language: "ru", ChunkIndex: 1, Text: first},
		{MDBUID: "unituid1", Language: "ru", ChunkIndex: 2, Text: second},
		{MDBUID: "unituid1", Language: "ru", ChunkIndex: 3, Text: third},
		{MDBUID: "longuid1", Language: "ru", Text: long},
		{MDBUID: "nostops1", Language: "ru", Text: "Это желание, т. е. " + strings.Repeat("стремление насладиться, ", 40)},
		// The same letters with vowel marks in two different orders.
		{MDBUID: "hebrewu1", Language: "he", Text: "אָהַבְתָּ לְרֵעֲךָ"},
	}
	tool := archionToolForTest("q", func(context.Context, integration.ArchionSearchRequest) ([]integration.ArchionPassage, error) {
		return passages, nil
	})
	_, err := executeArchionSearch(t, tool, `{"dense_query":"d","language":"ru"}`)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, uid, quote, want string
		chunk                  int
	}{
		{"exact", "unituid1", "Он не чувствует товарищей. Постепенно это меняется. И тогда", "Он не чувствует товарищей. Постепенно это меняется. И тогда", 1},
		{"second-passage", "unituid1", "Здесь нет ничего общего с первым.", "Здесь нет ничего общего с первым.", 2},
		{"lost-sentence", "unituid1", "Он не чувствует товарищей. И тогда он видит себя.", "Он не чувствует товарищей. Постепенно это меняется. И тогда он видит себя.", 1},
		{"lost-words-in-second-passage", "unituid1", "Во втором отрывке говорят о другом, а не о первом.", second, 2},
		{"other-punctuation", "unituid1", "Страх - это не враг, он показывает, где не хватает связи", "«Страх — это не враг: он показывает, где не хватает связи».", 3},
		{"other-first-word", "unituid1", "Страхи это не враг. Он показывает, где не хватает связи.", "«Страх — это не враг: он показывает, где не хватает связи».", 3},
		{"part-of-a-word", "unituid1", "правда, что Творец сердится на человека.", strings.TrimPrefix(third, "Начало третьего. Говорят, что "), 3},
		{"few-common-words", "unituid1", "Говорят, что это пройдёт", strings.Join(strings.Fields(first), " "), 1},
		{"made-up", "unituid1", "Таких слов в архиве нет совсем", strings.Join(strings.Fields(first), " "), 1},
		{"empty", "unituid1", " ", strings.Join(strings.Fields(first), " "), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passage, quote, ok := tool.Quote(tc.uid, tc.quote)
			require.True(t, ok)
			require.Equal(t, tc.want, quote)
			require.Equal(t, tc.chunk, passage.ChunkIndex)
		})
	}

	_, quote, ok := tool.Quote("longuid1", "Таких слов нет")
	require.True(t, ok)
	require.LessOrEqual(t, len([]rune(quote)), archionSearchMaxQuoteRunes)
	require.True(t, strings.HasSuffix(quote, "смысла."), quote)
	require.True(t, strings.HasPrefix(quote, "Начало. Длинное"), quote)

	_, quote, ok = tool.Quote("nostops1", "Таких слов нет")
	require.True(t, ok)
	require.Greater(t, len([]rune(quote)), archionSearchMaxQuoteRunes/2, "a full stop near the beginning is not a good place to cut")
	require.True(t, strings.HasSuffix(quote, " насладиться,"), quote)

	_, quote, ok = tool.Quote("hebrewu1", "אהבת לרעך")
	require.True(t, ok)
	require.Equal(t, "אָהַבְתָּ לְרֵעֲךָ", quote, "a quote without vowel marks is the same quote")

	_, _, ok = tool.Quote("unknown1", "Человек приходит в группу.")
	require.False(t, ok)
}

func TestArchionSearchInstruction(t *testing.T) {
	instruction := NewArchionSearchTool(nil, nil, "q").UsageExplanation()
	require.NotContains(t, instruction, "{{")
	require.Contains(t, instruction, "Today is "+time.Now().Format("2006-01-02"))
	require.Contains(t, instruction, archionSearchToolName)
	require.Contains(t, instruction, "Site language")
}

func TestArchionPublicTexts(t *testing.T) {
	dsn := os.Getenv("REASONING_TOOLS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set REASONING_TOOLS_TEST_POSTGRES_DSN to run PostgreSQL Archion access tests")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	// Keep temporary fixtures on one connection; persistent tables are never changed.
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, `
CREATE TEMP TABLE content_units (id bigint, uid char(8), secure smallint, published boolean);
CREATE TEMP TABLE files (content_unit_id bigint, secure smallint, published boolean, removed_at timestamptz, type varchar(16), name varchar(255), language char(2));
CREATE TEMP TABLE blog_posts (blog_id bigint, wp_id bigint, filtered boolean);
INSERT INTO content_units VALUES
    (1, 'publicu1', 0, TRUE), (2, 'secureu1', 1, TRUE), (3, 'hiddenu1', 0, FALSE), (4, 'closedf1', 0, TRUE), (5, 'notasked', 0, TRUE), (6, 'onlypdf1', 0, TRUE);
INSERT INTO files VALUES
    (1, 0, TRUE, NULL, 'text', 'lesson.docx', 'he'), (1, 0, TRUE, NULL, 'text', 'lesson.doc', 'he'),
    (1, 0, TRUE, NULL, 'audio', 'lesson.mp3', 'ru'), (1, 0, TRUE, NULL, 'text', 'no_language.docx', NULL),
    (2, 0, TRUE, NULL, 'text', 'lesson.docx', 'he'),
    (3, 0, TRUE, NULL, 'text', 'lesson.docx', 'he'),
    (4, 1, TRUE, NULL, 'text', 'secure.docx', 'he'), (4, 0, FALSE, NULL, 'text', 'hidden.docx', 'ru'),
    (4, 0, TRUE, now(), 'text', 'removed.docx', 'en'), (4, 0, TRUE, NULL, 'text', 'x_tzitutim.docx', 'es'),
    (4, 0, TRUE, NULL, 'text', 'x_quotation.docx', 'de'),
    (5, 0, TRUE, NULL, 'text', 'lesson.docx', 'he'),
    (6, 0, TRUE, now(), 'text', 'lesson.docx', 'he'), (6, 0, TRUE, NULL, 'text', 'drawing.pdf', 'he');
INSERT INTO blog_posts VALUES (1, 100, FALSE), (1, 101, TRUE), (2, 100, FALSE), (12, 3456789, FALSE);`)
	require.NoError(t, err)

	load := newArchionPublicTextsLoader(db)
	passages := []integration.ArchionPassage{
		{MDBUID: "publicu1", ResultType: "units"}, {MDBUID: "secureu1", ResultType: "units"}, {MDBUID: "hiddenu1", ResultType: "sources"},
		{MDBUID: "closedf1", ResultType: "units"}, {MDBUID: "missing1", ResultType: "units"}, {MDBUID: "onlypdf1", ResultType: "units"},
		{MDBUID: "1-100", ResultType: "posts"}, {MDBUID: "1-101", ResultType: "posts"}, {MDBUID: "12-3456789", ResultType: "posts"}, {MDBUID: "broken", ResultType: "posts"},
	}
	texts, err := load(ctx, passages)
	require.NoError(t, err)
	require.Equal(t, map[archionText]bool{{"publicu1", "he"}: true, {"1-100", ""}: true, {"12-3456789", ""}: true}, texts)

	for name, only := range map[string][]integration.ArchionPassage{"units": passages[:1], "posts": passages[6:7], "broken": passages[9:]} {
		texts, err = load(ctx, only)
		require.NoError(t, err, name)
		require.Len(t, texts, map[string]int{"units": 1, "posts": 1, "broken": 0}[name], name)
	}
}
