package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/search"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	"github.com/stretchr/testify/require"
)

type lecturerSearchEngine struct {
	ElasticsearchSearchEngine
	result *search.QueryResult
}

func (e *lecturerSearchEngine) DoSearch(context.Context, search.Query, string, int, int, string, bool, bool, bool, bool, time.Duration) (*search.QueryResult, error) {
	return e.result, nil
}

func TestElasticsearchSearchKeepsHitsWhenLecturerLookupFails(t *testing.T) {
	db, err := sql.Open("postgres", "")
	require.NoError(t, err)
	require.NoError(t, db.Close()) // Force a lookup error without a database server.
	result := elasticsearchSearchQueryResultWithHits(elasticsearchSearchTestHit{
		MDBUID: "public01", ResultType: consts.ES_RESULT_TYPE_UNITS, ContentType: consts.CT_LESSON_PART,
	})
	tool := NewElasticsearchSearchTool(&lecturerSearchEngine{result: result}, time.Second)
	tool.db = db
	workflow := llm.NewReasoningWorkflowSessionStore(time.Minute)
	defer workflow.Close()
	id, err := workflow.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{})
	require.NoError(t, err)
	ctx := llm.ContextWithReasoningDraftState(context.Background(), workflow, id, nil)
	output, err := tool.Execute(ctx, json.RawMessage(`{"query":"screen","language":"en"}`))
	require.NoError(t, err)
	var payload elasticsearchSearchToolResult
	require.NoError(t, json.Unmarshal([]byte(output), &payload))
	require.Len(t, payload.Result.SearchResult.Hits.Hits, 1)
	require.Empty(t, payload.LecturersByUID)
	require.Empty(t, payload.Error)
	require.NotContains(t, output, "database is closed")
	session, err := workflow.Get(id)
	require.NoError(t, err)
	require.Len(t, session.PartialResults, 1)
	require.Equal(t, "public01", session.PartialResults[0].MDBUID)
	require.Empty(t, session.PartialResults[0].Lecturers)
}

func TestElasticsearchSearchLecturersUsePublicUnitsAndLecturerRole(t *testing.T) {
	dsn := os.Getenv("REASONING_TOOLS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set REASONING_TOOLS_TEST_POSTGRES_DSN to test lecturer metadata")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	// All fixtures stay on one connection and never modify persistent tables.
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = db.ExecContext(ctx, `
CREATE TEMP TABLE content_units (id bigint, uid char(8), secure smallint, published boolean);
CREATE TEMP TABLE content_units_persons (content_unit_id bigint, person_id bigint, role_id bigint);
CREATE TEMP TABLE content_role_types (id bigint, name text);
CREATE TEMP TABLE persons (id bigint, uid char(8));
CREATE TEMP TABLE person_i18n (person_id bigint, language text, name text);
INSERT INTO content_units VALUES
    (1, 'public01', 0, TRUE), (2, 'secure01', 1, TRUE), (3, 'hidden01', 0, FALSE),
    (4, 'nonlect1', 0, TRUE), (5, 'unknown1', 0, TRUE), (6, 'hebrew01', 0, TRUE);
INSERT INTO content_role_types VALUES (7, 'LECTURER'), (8, 'TRANSLATOR');
INSERT INTO persons VALUES (1, 'lectr001'), (2, 'person02'), (3, 'lectr003'), (4, 'lectr004'), (5, 'lectr005');
INSERT INTO person_i18n VALUES
    (1, 'en', 'Michael Laitman'), (1, 'he', 'Laitman Hebrew'),
    (2, 'en', 'Not the lecturer'), (3, 'en', 'English fallback'),
    (4, 'he', 'Hebrew fallback'), (5, 'he', ' '), (5, 'en', NULL);
INSERT INTO content_units_persons VALUES
    (1, 1, 7), (1, 1, 7), (1, 2, 8), (1, 3, 7),
    (2, 1, 7), (3, 1, 7), (4, 2, 8), (5, 5, 7), (6, 4, 7);`)
	require.NoError(t, err)
	hits := []elasticsearchSearchTestHit{}
	for _, uid := range []string{"public01", "secure01", "hidden01", "nonlect1", "unknown1", "hebrew01", "missing1"} {
		hits = append(hits, elasticsearchSearchTestHit{MDBUID: uid, ResultType: consts.ES_RESULT_TYPE_UNITS, ContentType: consts.CT_LESSON_PART})
	}
	tool := NewElasticsearchSearchTool(&lecturerSearchEngine{result: elasticsearchSearchQueryResultWithHits(hits...)}, time.Second)
	tool.db = db
	workflow := llm.NewReasoningWorkflowSessionStore(time.Minute)
	defer workflow.Close()
	id, err := workflow.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{})
	require.NoError(t, err)
	ctx = llm.ContextWithReasoningDraftState(ctx, workflow, id, nil)
	for _, language := range []string{"he", "fr"} {
		output, err := tool.Execute(ctx, json.RawMessage(`{"query":"screen","language":"`+language+`"}`))
		require.NoError(t, err)
		var payload elasticsearchSearchToolResult
		require.NoError(t, json.Unmarshal([]byte(output), &payload))
		name := "Michael Laitman"
		if language == "he" {
			name = "Laitman Hebrew"
		}
		require.Equal(t, map[string][]llm.ReasoningSearchLecturer{
			"public01": {{UID: "lectr001", Name: name}, {UID: "lectr003", Name: "English fallback"}},
			"hebrew01": {{UID: "lectr004", Name: "Hebrew fallback"}},
		}, payload.LecturersByUID)
	}
	session, err := workflow.Get(id)
	require.NoError(t, err)
	require.Equal(t, "Laitman Hebrew", session.PartialResults[0].Lecturers[0].Name)
	session.PartialResults[0].Lecturers[0].Name = "Changed copy"
	current, err := workflow.Get(id)
	require.NoError(t, err)
	require.Equal(t, "Laitman Hebrew", current.PartialResults[0].Lecturers[0].Name)
	t.Run("postgresql-unit-tools", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `
ALTER TABLE content_units ADD COLUMN type_id bigint, ADD COLUMN properties jsonb, ADD COLUMN created_at timestamp;
CREATE TEMP TABLE content_types (id bigint, name text);
CREATE TEMP TABLE content_unit_i18n (content_unit_id bigint, language text, name text, description text);
CREATE TEMP TABLE collections (id bigint, uid char(8), type_id bigint, properties jsonb, secure smallint, published boolean);
CREATE TEMP TABLE collection_i18n (collection_id bigint, language text, name text, description text);
CREATE TEMP TABLE collections_content_units (collection_id bigint, content_unit_id bigint, name text, position int);
INSERT INTO collections VALUES (1, 'collect1', NULL, '{}', 0, TRUE);
INSERT INTO collections_content_units VALUES (1, 1, '', 1), (1, 2, '', 2), (1, 3, '', 3);`)
		require.NoError(t, err)
		unit, err := loadContentUnitToolResult(ctx, db, "public01", "he")
		require.NoError(t, err)
		require.Equal(t, current.PartialResults[0].Lecturers, unit.Lecturers)
		collectionTool := NewGetContentUnitsByCollectionTool(db, time.Minute)
		output, err := collectionTool.Execute(ctx, json.RawMessage(`{"collection_id":"collect1","language":"he"}`))
		require.NoError(t, err)
		var payload contentUnitsByCollectionToolResult
		require.NoError(t, json.Unmarshal([]byte(output), &payload))
		require.Len(t, payload.Items, 1)
		require.Equal(t, "public01", payload.Items[0].UID)
		require.Equal(t, unit.Lecturers, payload.Items[0].Lecturers)
		_, err = db.ExecContext(ctx, "ALTER TABLE persons RENAME COLUMN uid TO unavailable_uid")
		require.NoError(t, err)
		defer func() {
			_, err := db.ExecContext(ctx, "ALTER TABLE persons RENAME COLUMN unavailable_uid TO uid")
			require.NoError(t, err)
		}()
		unit, err = loadContentUnitToolResult(ctx, db, "public01", "he")
		require.NoError(t, err)
		require.Equal(t, "public01", unit.UID)
		require.Empty(t, unit.Lecturers)
		output, err = NewGetContentUnitsByCollectionTool(db, 0).Execute(ctx, json.RawMessage(`{"collection_id":"collect1","language":"he"}`))
		require.NoError(t, err)
		var withoutLecturers contentUnitsByCollectionToolResult
		require.NoError(t, json.Unmarshal([]byte(output), &withoutLecturers))
		require.Len(t, withoutLecturers.Items, 1)
		require.Equal(t, "public01", withoutLecturers.Items[0].UID)
		require.Empty(t, withoutLecturers.Items[0].Lecturers)
	})
	t.Run("cancel-in-flight-enrichment", func(t *testing.T) {
		connection, err := db.Conn(ctx)
		require.NoError(t, err)
		defer connection.Close()
		lookupCtx, cancelLookup := context.WithCancel(ctx)
		defer cancelLookup()
		done := make(chan error, 1)
		waits := db.Stats().WaitCount
		go func() {
			_, err := tool.Execute(lookupCtx, json.RawMessage(`{"query":"screen","language":"en"}`))
			done <- err
		}()
		require.Eventually(t, func() bool { return db.Stats().WaitCount > waits }, time.Second, time.Millisecond)
		cancelLookup()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("lecturer enrichment did not stop after cancellation")
		}
	})
	cancel()
	_, err = loadContentUnitLecturers(ctx, db, []string{"public01"}, "en")
	require.True(t, errors.Is(err, context.Canceled))
}
