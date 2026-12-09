package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
)

// maxReasoningToolResultBytes caps one model-facing tool output. Outputs above it are shortened by dropping the
// last items of the largest list. It keeps a few parallel calls well below the long-context price tier of models
// that charge more above a per-request input size.
const maxReasoningToolResultBytes = 40000

// MarshalModelJSON marshals a model-facing value without HTML escaping: "<", ">" and "&" stay as they are instead of
// <-style escapes that cost several tokens each.
func MarshalModelJSON(value interface{}) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}

// compactElasticsearchToolResult removes ES metadata and repeated or empty data from the model-facing output.
// User-facing results and highlights are built from the search result before this point and are not affected.
func compactElasticsearchToolResult(result string) string {
	var payload interface{}
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		return result
	}
	removeElasticsearchInternalKeys(payload)
	compactElasticsearchHits(payload)
	payload, _ = pruneEmptyJSONValues(payload)
	compacted, err := MarshalModelJSON(payload)
	if err != nil {
		return result
	}
	return string(compacted)
}

var elasticsearchHighlightMarkupReplacer = strings.NewReplacer("<em>", "", "</em>", "")

func compactElasticsearchHits(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for _, key := range []string{"_score", "max_score"} {
			if score, ok := typed[key].(float64); ok {
				typed[key] = math.Round(score*1000) / 1000
			}
		}
		if _, ok := typed["highlight"]; ok {
			compactElasticsearchHighlights(typed)
		}
		if source, ok := typed["_source"].(map[string]interface{}); ok {
			delete(source, "title_suggest") // autocomplete input, not content
		}
		for key, child := range typed {
			switch key {
			case "_source", "fields", "highlight", "aggregations", "suggest":
				continue
			default:
				compactElasticsearchHits(child)
			}
		}
	case []interface{}:
		for _, child := range typed {
			compactElasticsearchHits(child)
		}
	}
}

// compactElasticsearchHighlights strips match markup, merges language-analyzed variants (content.language) into the
// base field (content), and drops fragments repeated across fields or equal to the title or description.
func compactElasticsearchHighlights(hit map[string]interface{}) {
	highlight, ok := hit["highlight"].(map[string]interface{})
	if !ok {
		return
	}
	seen := map[string]bool{}
	if source, ok := hit["_source"].(map[string]interface{}); ok {
		for _, key := range []string{"title", "full_title", "description"} {
			if text, ok := source[key].(string); ok && strings.TrimSpace(text) != "" {
				seen[strings.TrimSpace(text)] = true
			}
		}
	}
	keys := make([]string, 0, len(highlight))
	for key := range highlight {
		keys = append(keys, key)
	}
	sort.Strings(keys) // base fields sort before their ".language" variants
	compacted := map[string]interface{}{}
	for _, key := range keys {
		fragments, ok := highlight[key].([]interface{})
		if !ok {
			compacted[key] = highlight[key]
			continue
		}
		field := strings.TrimSuffix(key, ".language")
		kept, _ := compacted[field].([]interface{})
		for _, fragment := range fragments {
			text, ok := fragment.(string)
			if !ok {
				kept = append(kept, fragment)
				continue
			}
			text = strings.TrimSpace(elasticsearchHighlightMarkupReplacer.Replace(text))
			if text == "" || seen[text] {
				continue
			}
			seen[text] = true
			kept = append(kept, text)
		}
		if len(kept) > 0 {
			compacted[field] = kept
		}
	}
	hit["highlight"] = compacted
}

// pruneEmptyJSONValues drops nulls, empty strings, and empty objects/arrays; they carry no data for the model.
func pruneEmptyJSONValues(value interface{}) (interface{}, bool) {
	switch typed := value.(type) {
	case nil:
		return nil, false
	case string:
		return typed, typed != ""
	case map[string]interface{}:
		for key, child := range typed {
			pruned, keep := pruneEmptyJSONValues(child)
			if keep {
				typed[key] = pruned
			} else {
				delete(typed, key)
			}
		}
		return typed, len(typed) > 0
	case []interface{}:
		kept := typed[:0]
		for _, child := range typed {
			if pruned, keep := pruneEmptyJSONValues(child); keep {
				kept = append(kept, pruned)
			}
		}
		return kept, len(kept) > 0
	default:
		return value, true
	}
}

// limitReasoningToolResultSize shortens an oversized tool output. For JSON it drops the last items of the largest
// list (lowest-ranked hits, longest listings) until the output fits, and tells the model how to get the rest.
func limitReasoningToolResultSize(name string, result string, limit int) string {
	if limit <= 0 || len(result) <= limit {
		return result
	}
	var payload interface{}
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		log.Printf("LLM reasoning tool output truncated tool=%q bytes=%d limit=%d", name, len(result), limit)
		return strings.ToValidUTF8(result[:limit], "") + "\n[output truncated: too large; narrow the request]"
	}
	omitted := 0
	for {
		if object, ok := payload.(map[string]interface{}); ok && omitted > 0 {
			object["truncated_items"] = omitted
			object["truncation_note"] = fmt.Sprintf("The output was too large: the last %d items of its longest list were omitted. Narrow the request (smaller size or limit, more filters, or the next page with from) to see more.", omitted)
		}
		encoded, err := MarshalModelJSON(payload)
		if err != nil {
			break
		}
		if len(encoded) <= limit {
			log.Printf("LLM reasoning tool output truncated tool=%q bytes=%d limit=%d omitted_items=%d", name, len(result), limit, omitted)
			return string(encoded)
		}
		largest := largestJSONArray(payload, func(items []interface{}) { payload = items })
		if largest == nil {
			break
		}
		largest.set(largest.items[:len(largest.items)-1])
		omitted++
	}
	log.Printf("LLM reasoning tool output replaced: too large tool=%q bytes=%d limit=%d", name, len(result), limit)
	replacement, _ := MarshalModelJSON(map[string]interface{}{
		"error":           "tool_output_too_large",
		"retry_suggested": true,
		"tool":            name,
		"guidance":        "The output was too large to return. Repeat the call with a narrower request: smaller size or limit, more filters, or a more specific query.",
	})
	return string(replacement)
}

type jsonArrayRef struct {
	items []interface{}
	size  int
	set   func([]interface{})
}

// largestJSONArray finds the array with at least two items that has the largest encoded size.
func largestJSONArray(value interface{}, set func([]interface{})) *jsonArrayRef {
	var best *jsonArrayRef
	consider := func(candidate *jsonArrayRef) {
		if candidate != nil && (best == nil || candidate.size > best.size) {
			best = candidate
		}
	}
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			key := key
			consider(largestJSONArray(child, func(items []interface{}) { typed[key] = items }))
		}
	case []interface{}:
		if set != nil && len(typed) >= 2 {
			encoded, err := MarshalModelJSON(typed)
			if err == nil {
				consider(&jsonArrayRef{items: typed, size: len(encoded), set: set})
			}
		}
		for i, child := range typed {
			i := i
			consider(largestJSONArray(child, func(items []interface{}) { typed[i] = items }))
		}
	}
	return best
}
