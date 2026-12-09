package llm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompactElasticsearchToolResult(t *testing.T) {
	raw := `{"query":{"term":"Shamati <1> & more","filters":null},"from":0,"size":15,
		"result":{"typo_suggest":null,"language":"en","search_result":{"aggregations":null,"timed_out":false,
		"hits":{"total":22,"max_score":10.39650520771712,"hits":[{
			"_score":8.41232724216512,"fields":null,"inner_hits":null,
			"_source":{"mdb_uid":"uid-1","title":"Baal HaSulam > Shamati > 1. There Is None Else","full_title":"",
				"filter_values":null,"typed_uids":null,"title_suggest":{"input":null,"weight":0}},
			"highlight":{
				"title":["Baal HaSulam > <em>Shamati</em> > 1. There Is None Else"],
				"content":["<em>There</em> <em>is</em> none", "second"],
				"content.language":["There <em>is</em> none", "third"]
			}}]}}}}`
	compacted := compactElasticsearchToolResult(raw)

	require.NotContains(t, compacted, "\\u003c")
	require.NotContains(t, compacted, "<em>")
	require.NotContains(t, compacted, "null")
	require.NotContains(t, compacted, "title_suggest")
	require.NotContains(t, compacted, `"full_title"`)
	require.Contains(t, compacted, `"term":"Shamati <1> & more"`)
	require.Contains(t, compacted, `"from":0`)
	require.Contains(t, compacted, `"timed_out":false`)

	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(compacted), &payload))
	hits := payload["result"].(map[string]interface{})["search_result"].(map[string]interface{})["hits"].(map[string]interface{})
	require.Equal(t, 10.397, hits["max_score"])
	hit := hits["hits"].([]interface{})[0].(map[string]interface{})
	require.Equal(t, 8.412, hit["_score"])
	require.Equal(t, map[string]interface{}{
		"content": []interface{}{"There is none", "second", "third"},
	}, hit["highlight"])
	require.Equal(t, "Baal HaSulam > Shamati > 1. There Is None Else", hit["_source"].(map[string]interface{})["title"])
}

func TestCompactElasticsearchToolResultKeepsNonJSON(t *testing.T) {
	require.Equal(t, "not json", compactElasticsearchToolResult("not json"))
}

func TestLimitReasoningToolResultSizeDropsLastItemsOfLargestList(t *testing.T) {
	items := []interface{}{}
	for i := 0; i < 50; i++ {
		items = append(items, map[string]interface{}{"uid": fmt.Sprintf("uid-%02d", i), "text": strings.Repeat("x", 200)})
	}
	raw, err := MarshalModelJSON(map[string]interface{}{"author": "bs", "tags": []interface{}{"a", "b"}, "items": items})
	require.NoError(t, err)
	require.Equal(t, string(raw), limitReasoningToolResultSize("tool", string(raw), len(raw)))

	limited := limitReasoningToolResultSize("tool", string(raw), 3000)
	require.LessOrEqual(t, len(limited), 3000)
	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(limited), &payload))
	kept := payload["items"].([]interface{})
	require.NotEmpty(t, kept)
	require.Less(t, len(kept), 50)
	require.Equal(t, "uid-00", kept[0].(map[string]interface{})["uid"])
	require.Equal(t, float64(50-len(kept)), payload["truncated_items"])
	require.Contains(t, payload["truncation_note"], "omitted")
	require.Equal(t, []interface{}{"a", "b"}, payload["tags"])
	require.Equal(t, "bs", payload["author"])
}

func TestLimitReasoningToolResultSizeReplacesUnshrinkableOutput(t *testing.T) {
	raw, err := MarshalModelJSON(map[string]interface{}{"text": strings.Repeat("x", 5000)})
	require.NoError(t, err)
	limited := limitReasoningToolResultSize("tool", string(raw), 1000)
	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(limited), &payload))
	require.Equal(t, "tool_output_too_large", payload["error"])
	require.Equal(t, true, payload["retry_suggested"])

	text := limitReasoningToolResultSize("tool", strings.Repeat("ш", 1000), 101)
	require.True(t, strings.HasPrefix(text, strings.Repeat("ш", 50)+"\n[output truncated"))
}
