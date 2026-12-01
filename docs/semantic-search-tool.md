# Semantic Search Tool for Reasoning Search (design draft)

Status: proposal. Nothing here is implemented yet.

## Goal

Add a vector-database search tool, `semantic_search`, to the reasoning-search agent **alongside** the existing
`elasticsearch_search` tool. Elasticsearch stays: regular site search depends on it, and it is the better tool for
exact citations, names, lesson numbers, dates, and collection filters.

The vector tool targets what lexical search misses: paraphrases, synonyms, idioms, and "where does Rav talk about…"
questions phrased in the user's own words. Today the planning stage compensates by inventing
`alternative_queries` for Elasticsearch (see `search/LLM/prompts.go`); semantic search addresses that gap directly.

The agent chooses between tools by itself: both are described in the system prompt, and the model may call them in
parallel within one iteration. Both feed the same candidate pool, so drafts, rapid classification, highlights, and
final enrichment work unchanged.

## Why it fits the current architecture

- A tool is the three-method `llm.ReasoningTool` interface (`search/LLM/reasoning_tools.go`):
  `Definition()`, `UsageExplanation()`, `Execute(ctx, args)`.
- Tools are registered once in the app-scoped builder `search/LLM/tools/manager.go`.
- The agent loop, bounded parallel tool execution, recoverable tool errors, progress reporting, drafts, and the
  rapid classifier are tool-agnostic.
- Candidates enter the shared pool through `llm.ReportReasoningPartialResults(ctx, results)`
  (`search/LLM/request_state.go`). Anything reported there is visible to drafts, rapid previews, and the final
  response enrichment.

## Tool contract

Name: `semantic_search`. Strict JSON schema (`additionalProperties: false`).

| Argument | Type | Notes |
| --- | --- | --- |
| `query` | string, required | Natural-language query; embedded as-is. |
| `language` | string | Restrict chunks to one language. |
| `content_types` | string[] | Same content-type vocabulary as `elasticsearch_search` filters. |
| `collection_uid` | string | Restrict to one collection/program. |
| `date_from`, `date_to` | string (YYYY-MM-DD) | Unit date range. |
| `size` | int | Units to return; default ~10, hard cap ~20. |

`Execute` steps:

1. Embed `query` with the **same** model used at indexing time.
2. Query the vector DB for top-K chunks (K > `size`) with metadata filters.
3. Group chunks by `unit_uid`; keep the best score and the 1-2 best chunks per unit.
4. Re-check access in PostgreSQL with the existing public/published rules (`secure = 0`, `published`, file
   `removed_at IS NULL`). The index may lag behind MDB; non-public units must never leak.
5. Report candidates with `llm.ReportReasoningPartialResults`: `MDBUID`, `ResultType`, `ContentType`, `Title`, `Date`,
   and `Highlights` built from the matched chunk text (escaped like other highlights).
6. Return compact JSON to the model: uid, title, content type, date, language, score, chunk snippet(s).

Conventions to keep (see `AGENTS.md`):

- Bad arguments → `llm.NewRecoverableToolError` so the model can correct itself. Vector DB / embedding outages are
  normal errors.
- Propagate the run `ctx` to the embedding call, vector DB call, and SQL. Cancellation is an error, not retry guidance.
- Never expose raw provider or database errors to clients when `deb=false`.

## Integration points in existing code

| Place | Change |
| --- | --- |
| `search/LLM/tools/manager.go` | Optional dependency; register the tool only when `[vector]` is configured and enabled. |
| `common/common.go` | Build the vector DB client and embedding service inside `initLLMRuntime`. |
| `search/LLM/reasoning_progress.go` | Progress label for `semantic_search`. |
| `api/reasoning_search.go` (rapid bootstrap) | Optionally seed rapid gather with ES **and** semantic search in parallel. |
| `api/reasoning_search.go` (planned tools) | Planned-query injection currently special-cases `elasticsearch_search`; add the same for `semantic_search`. |
| `search/LLM/prompts.go`, tool `UsageExplanation()` | When to prefer which tool: exact phrases/names/numbers/dates → ES; meaning/paraphrase → semantic; ambiguous → both. |
| `search/LLM/service.go` | `GetEmbeddings` exists but uses a hard-coded model; make the embedding model configurable, or use a dedicated embedding client. |

## Indexing pipeline

The main body of work, independent of the agent:

- **Corpus, phase 1:** lesson transcripts and source texts (via the existing doc2text path in
  `integration/AssetsService`).
- **Chunking:** a few hundred tokens per chunk with overlap. Payload per chunk:
  `unit_uid`, `file_uid`, `language`, `content_type`, `collection_uids`, `date`, `chunk_no`, `text`.
- **Embeddings:** a multilingual model (Hebrew, Russian, English, and other archive languages). Index and query must
  use the same model; changing the model means a full reindex.
- **Command:** a separate CLI command next to `index` for full builds.
- **Incremental updates:** consume the same NATS events as `events/` so publish/unpublish/removal stay in sync.
- **Quantization:** scalar (int8) quantization keeps RAM low; original vectors can stay on disk.

## Vector database

Qdrant is the current choice: good payload filtering, single static binary, gRPC/REST, Go client.

An experimental Qdrant instance runs on an internal host for prototyping (API key required, internal network only,
no TLS). Connection details are kept out of this public repository. It is **not** production: the host is shared
with ML workloads and has no redundancy. Production needs a dedicated host and TLS (or a TLS-terminating proxy).

## Proposed configuration (sketch)

```toml
[vector]
enabled=false            # tool is registered only when true
url=""                   # Qdrant URL
api-key=""               # Qdrant API key
collection="archive_chunks"
embedding-provider=""    # e.g. local service or an API provider
embedding-model=""
search-max-size=20
```

Follow the existing pattern: keys and validation live in `search/LLM/service_factory.go` and
`config.sample.toml`; disabled means no client is created and no credentials are required.

## Evaluation

1. Collect real queries where reasoning search is weak today or spends many iterations.
2. Run each with and without `semantic_search` (`deb=true`, or `misc/reasoning_search_stress.py`).
3. Compare result quality, `reasoning_iterations`, tokens/cost, and latency.
4. Check `used_tools` to see whether the model actually picks the new tool and when.

## Open questions

- Corpus size per language (number of transcripts/sources) → index size and indexing time.
- Embedding model: hosted API (simple, paid indexing) vs self-hosted on GPU (free, needs capacity).
- Production host and TLS.
- Whether rapid bootstrap should always include semantic search or only when ES returns weak results.

## Suggested first steps

1. Implement the tool against a stubbed vector client with tests (schema, filters, grouping, access re-check,
   partial-result reporting), behind `vector.enabled=false`.
2. Index a small slice of transcripts into the experimental Qdrant instance.
3. Run the evaluation above before investing in full indexing and incremental sync.
