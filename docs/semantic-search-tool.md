# Semantic Search Tool for Reasoning Search (design draft)

Status: the tool is implemented behind `[vector].enabled=false` (see [Implementation](#implementation)); the
embedding service and the production index are not deployed yet.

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
   Blog posts and tweets are indexed with `unit_uid` `post:{blog_id}-{wp_id}` / `tweet:{twitter_id}` (see
   `vector-index.md`): a post must still be shown (`blog_posts.filtered` false), a tweet must still exist. They are
   returned with Elasticsearch's ids and result types (`{blog_id}-{wp_id}` / `posts`, `twitter_id` / `tweets`), as
   the candidate pool and `api/reasoning_search_metadata.go` know them; the public tool gives them the `post:` /
   `tweet:` ids and links of its `search`.
5. Report candidates with `llm.ReportReasoningPartialResults`: `MDBUID`, `ResultType`, `ContentType`, `Title`, `Date`,
   with empty `Highlights`. Report the best matched chunk text as evidence with `llm.ReportReasoningResultEvidence`
   only: the rapid classifier reads both highlights and evidence, and display highlights are built from evidence (see
   [Candidate pool and deduplication](#candidate-pool-and-deduplication)).
6. Return compact JSON to the model: uid, title, content type, date, language, score, chunk snippet(s), and for
   lesson chunks the chapter type (`reading` / `commentary` / `qa`), speaker, and `start`/`end` seconds.

Because lesson chunks carry media time (see [Chunking](#chunking-with-archive-stt)), a hit can point to the exact
moment in the lesson, not only to the lesson as a whole.

Conventions to keep (see `AGENTS.md`):

- Bad arguments → `llm.NewRecoverableToolError` so the model can correct itself. Vector DB / embedding outages are
  normal errors.
- Propagate the run `ctx` to the embedding call, vector DB call, and SQL. Cancellation is an error, not retry guidance.
- Never expose raw provider or database errors to clients when `deb=false`.

## Where it runs in the agent loop

Only inside the tool. The loop (`getReasoningResponseWithTools` and its per-provider equivalents) does not know about
embeddings or Qdrant:

```
LLM iteration → function_call semantic_search{...}   (possibly in parallel with elasticsearch_search)
  ExecuteReasoningToolExecutions (search/LLM/reasoning_tools.go)
    SemanticSearchTool.Execute(ctx, args)
      1. embedding service: query → vector
      2. VectorSearcher (Qdrant): vector + filters → chunks with payload, grouped by unit
      3. MDB: access re-check by uid
      4. ReportReasoningPartialResults / ReportReasoningResultEvidence → session candidate pool
      5. JSON back to the model
```

Drafts, `finish-now`, the rapid classifier, final enrichment, and highlights work on the candidate pool, not on
Qdrant. Optional later call sites use the same tool handler: the rapid bootstrap search
(`api/reasoning_search.go`, next to the ES bootstrap) and planner-selected first-iteration tools.

Clients are built once in `common.initLLMRuntime` when `[vector].enabled=true` and passed through
`AppScopedManagerDeps`, like the other app-scoped dependencies.

## Candidate pool and deduplication

Elasticsearch and semantic search are separate tools; the model decides which to call (or both). Their results meet
only in the session candidate pool. Scores are not mixed: ES `_score` (BM25) and cosine similarity are not
comparable; ranking is done by the model, or by the rapid classifier and backend tie-breakers.

Known issue to handle: `ReasoningWorkflowSessionStore.AddPartialResults` keeps the **first** entry per `mdb_uid` and
drops later ones entirely. If ES reported a lesson first, a later semantic hit in the same lesson would lose its
chunk highlight. Fix: report the chunk text as lookup evidence (`ReportReasoningResultEvidence`), the same
mechanism AI reader tools use. The evidence reaches final highlights and also triggers rapid reclassification of
that candidate. ES behavior stays unchanged.

A single hybrid tool (ES + vector with reciprocal rank fusion) is an alternative. It is deferred: it removes the
model's choice between exact and semantic search, doubles the cost of every call, and couples the ES tool's
filters/grammars with the vector store. Revisit if logs show the model nearly always calls both tools.

## Embedding service and Qdrant access (ai-trns)

Agreed with ai-trns (contract v1.1, 2026-12-01; draft, not deployed yet). Source of truth: ai-trns
`TASK-embeddings.md` on its branch `feature/embeddings`.

- **Embedding service** (ai-trns, `python -m ai_trns.embeddings.service`) runs on the GPU host next to the Qdrant
  stand: `BAAI/bge-m3` pinned to a Hugging Face revision, fp16, kept loaded, offline (a model change is a deliberate
  step plus a reindex).
- **archive-backend** reaches both through the public ai-trns API (internal addresses are not reachable from the
  backend hosts); rollout goes to staging first:
  - `POST <ai-trns>/v1/embeddings` — OpenAI-compatible, proxied to the embedding service;
  - `POST <ai-trns>/qdrant/collections/{name}/points/query/groups`, `.../points/query`, `GET .../collections/{name}` —
    read-only Qdrant pass-through; collection allowlist (also checked in `lookup_from` / `with_lookup`); the Qdrant
    key stays server-side.
  - Auth: named ai-trns service key (`Authorization: Bearer` or `X-API-Key`), delivered out of band.
- **Indexer** calls the embedding service and Qdrant directly inside the network with its own keys. Same service and
  model, so vectors are identical.

Embeddings contract:

- Request `{"input": str | [str], "model": "bge-m3", "encoding_format": "float" | "base64", "truncate": false}`.
- Response: OpenAI shape, `data` in input order, 1024-dim L2-normalized float32 (Cosine/Dot), `model` =
  `BAAI/bge-m3@<revision>` — record it next to the index.
- Limits → 400 (no silent truncation): ≤ 256 inputs, ≤ 1024 tokens per input, no empty strings; body ≤ 16 MB → 413.
- Errors on `/v1/*` are OpenAI-shaped (`{"error": {message, type, code}}`), including proxy 502/503/504; CUDA OOM →
  503 (retryable). On `/qdrant/*` proxy errors are `{"detail": ...}`, Qdrant's own 4xx/5xx pass through.
- Upstream timeouts in the proxy: 30 s embeddings, 10 s Qdrant; the backend sets shorter per-call timeouts via `ctx`.
  `Server-Timing: upstream;dur=…, total;dur=…` on responses.
- Query latency under indexing: the GPU lock is taken per internal sub-batch of 16, and short requests (≤ 4 inputs)
  get the next slot.
- Measured on the GPU host (2026-12-01, service live for the indexer; API proxy not deployed yet): bulk batches of
  256 ~80 chunks/s, ~41k tokens/s (median chunk 526 tokens; GPU shared with another service) → ~3.5 h for ~1 M
  chunks; single query p50 14 ms idle, p50 175 ms / p95 217 ms while bulk indexing runs; VRAM 1.2 GB idle,
  2.15 GB peak. The indexer should send `encoding_format=base64` (float JSON is slower and costs CPU that delays
  queries).
- Network cost from outside: ~0.35 s for the first call (TLS), ~0.19 s per call on a reused connection (measured
  from a dev machine). A `semantic_search` call makes two calls (embed + query); keep HTTP connections alive.

## Vector store abstraction

Keep the vector database behind a small interface in the tool, like `ElasticsearchSearchEngine` today:

```go
type VectorSearcher interface {
	QueryGroups(ctx context.Context, vector []float32, filter VectorFilter, groupBy string, limit int, groupSize int) ([]VectorGroup, error)
}
```

The Qdrant implementation uses plain REST over `net/http` (the official Go client is gRPC-based and would force a
Go/gRPC upgrade beyond the module's `go 1.16`). Tests use an `httptest` stub.

### Elasticsearch upgrade as an alternative

Elasticsearch 8.x/9.x supports `dense_vector` kNN with quantization, filtered kNN, and hybrid BM25 + kNN in one
query, so with a modern ES a separate vector database would not be strictly necessary. Check licensing for the
features we would rely on (retriever-based RRF, in-cluster inference on ML nodes); OpenSearch offers k-NN and hybrid
search under Apache 2.0.

The project runs ES 6 with `olivere/elastic.v6`. Upgrading means migrating through 7.x with full reindexing, a new Go
client, rewriting the queries in `search/` (grammars, intents, typo suggest, highlights, multi-search), and
re-validating regular site search. That is a separate project. Decision: build on Qdrant now; if ES is upgraded
later for other reasons, move vectors there by swapping the `VectorSearcher` implementation. The tool contract does
not change.

## Integration points in existing code

| Place | Change |
| --- | --- |
| `search/LLM/tools/manager.go` | Optional dependency; register the tool only when `[vector]` is configured and enabled. |
| `common/common.go` | Build the vector DB client and embedding service inside `initLLMRuntime`. |
| `search/LLM/reasoning_workflow_sessions.go` / tool code | Semantic chunk text goes to the pool as lookup evidence so it is not lost when ES reported the same unit first. |
| `search/LLM/reasoning_progress.go` | Progress label for `semantic_search`. |
| `api/reasoning_search.go` (rapid bootstrap) | Optionally seed rapid gather with ES **and** semantic search in parallel. |
| `api/reasoning_search.go` (planned tools) | Planned-query injection currently special-cases `elasticsearch_search`; add the same for `semantic_search`. |
| `search/LLM/prompts.go`, tool `UsageExplanation()` | When to prefer which tool: exact phrases/names/numbers/dates → ES; meaning/paraphrase → semantic; ambiguous → both. |
| `search/LLM/service.go` | `GetEmbeddings` exists but uses a hard-coded model; make the embedding model configurable, or use a dedicated embedding client. |

## Indexing pipeline

The main body of work, independent of the agent.

### Corpus size

Measured on 2026-12-01 from the archive-unzip text cache (see below) matched against an MDB snapshot from
2025-03-20:

| | Files | Characters |
| --- | --- | --- |
| Cached texts total | 80,133 | 1.37 B |
| Indexable by current ES rules (public, published, docx, not `KITEI_MAKOR`/quotations) | 66,092 | 1.10 B |
| Not indexable (secure, removed, excluded types) | 2,714 | 0.10 B |
| Newer than the MDB snapshot (status unknown) | 11,327 | 0.18 B |

- The ES indexer set in that snapshot is 70,889 files; 93% of them already have cached text.
- About 70% of the text is `LESSON_PART` (Hebrew ~400 M chars, Russian ~230 M, English ~120 M).
  Sources and articles are short (a few thousand characters each).
- Expect roughly **1.2-1.3 B characters ≈ 300-400 M tokens ≈ 0.8-1 M chunks** of ~500 tokens.
- Qdrant footprint at 1024 dimensions: ~4 GB float32 vectors on disk, ~1 GB in RAM with int8 quantization plus HNSW,
  2-3 GB of chunk payload on disk.

### Text source

archive-unzip (`assets_api`) caches every `doc2text` result on disk as
`<BASE_DIR>/doc2html/<uid[:2]>/<uid>/<uid>.txt`, where `uid` is the MDB **file** UID and `BASE_DIR` is
`/assets/generated` on the shared `assets` Docker volume. Since the ES indexer already calls `doc2text` for every
transcript, a bulk indexer can read these files directly instead of making ~70k HTTP calls, falling back to
`doc2text` for missing files.

The cache also contains texts that must not be indexed. **Always filter by current MDB** (same rules as
`es/content_units_index.go` and `es/index_data.go`), never index the cache directory as-is.

### Chunking with archive-stt

Lessons are chunked along the structure that archive-stt (`GET /cus/{uid}/markup`) already produces, instead of
fixed token windows:

- **Chapters** — `reading` (source reading; `title` is the reader's announcement), `commentary` (Rav after the
  reading), `qa` (student question and answer; `title` is the question), `other`. A chapter is a natural semantic
  unit and maps directly to user intents ("where Rav explains…", "a question about…").
- **Paragraphs** — with `speaker` (`rav` / `reader` / `student`) and `start`/`end` seconds.
- **Payload additions** for lesson chunks: `chapter_type`, `chapter_title`, `speaker`, `start`, `end`,
  `segmentation_rev`. Re-chunk a lesson when its current segmentation revision changes.

Content without archive-stt markup (sources, articles, lessons not yet processed) falls back to windows of whole
non-empty paragraphs over the cached text.

#### Facts from archive-stt (snapshot 2026-12-01)

- **Coverage is small today.** Hebrew only, no translations. Current revisions: 17,351 `CLIP` (all audio, ~2.8 min
  each) and only 66 `LESSON_PART` (21 from a transcript, 45 audio-only). A running batch marks up ~17k Hebrew
  lesson parts (days with peimot excerpts), newest first, at ~16x realtime: roughly five weeks. No batch is planned
  yet for all ~31k lesson parts with transcripts.
- `source=audio` is common even when a transcript exists somewhere (another language, or added later). A lesson stays
  audio-based until `POST /cus/{uid}/rebuild`; nothing re-checks automatically.
- **Sizes differ by source** (small sample, rough):
  - transcript-based: median 116 paragraphs and 32 chapters per lesson; chapter median 31 s, p90 120 s. Transcripts
    mark many `שאלה:` / `תלמיד:` turns, so `qa` chapters are short and numerous;
  - audio-based: median 30 paragraphs and 6 chapters; chapter median 122 s, p90 647 s.

#### Chunking rules

- **Merge** adjacent chapters of the same type up to ~500 tokens (transcript-based lessons have many tiny chapters).
- **Split** long chapters into windows of whole paragraphs (~500 tokens, one-paragraph overlap), mostly needed for
  audio-based lessons.
- A merged chunk keeps the type, the first chapter's title, and the time span from the first start to the last end.

#### Getting the text

- `source=transcript`: `paragraphs[].i` and `chapters[].p_start/p_end` index `<p>` elements of the `doc2html` of
  `transcript.file_uid` (pandoc), matched with `(?is)<p\b[^>]*>(.*?)</p>` over the whole HTML. Fetch that
  `doc2html` and slice `<p>[p_start..p_end]` — exact by definition.
- The cached `doc2text` `.txt` does **not** line up 1:1: it has many empty lines absent from the HTML, the HTML has
  an empty `<p>` for the logo image, and pandoc footnotes add extra `<p>`. Do not map indices through `.txt` lines.
- `source=audio`: `i` indexes a diarization paragraph; the served `GET /cus/{uid}/markup` fills paragraph text from
  the recognized words. `GET /cus/{uid}/content?lang=` serves the same as plain text (paragraphs separated by an
  empty line) for units listed by `GET /cus?lang=`.
- Use the public read-only API only. archive-stt's data directory, SQLite DB, and `align/` files are internal and
  not a contract; there is no bulk export endpoint.

#### Change detection

No events or `since=` endpoint yet. A new current revision appears when a run finishes or on `rebuild` (rare).
For now poll `GET /cus/{uid}/markup` and compare `segmentation.rev` and `segmentation.created`. A
`GET /segmentations?since=` endpoint has been proposed to archive-stt but is not confirmed.

#### Reuse

archive-stt annotations (`GET /annotations`, `GET /cus/{uid}/annotations`) place clips and peimot excerpts on lesson
time spans with Hebrew titles and descriptions. They can serve as chunk metadata or as ready-made high-quality
chunks. `/cus/{uid}/locate` and `/find` map text back to a time span.

### Pipeline

- **Payload per chunk:** `unit_uid`, `file_uid`, `language`, `content_type`, `collection_uids`, `date`, `chunk_no`,
  `text`, plus the lesson fields above.
- **Embeddings:** a multilingual model (Hebrew, Russian, English, and other archive languages). Index and query must
  use the same model; changing the model means a full reindex.
- **Command:** a separate CLI command next to `index` for full builds.
- **Incremental updates:** consume the same NATS events as `events/` so publish/unpublish/removal stay in sync, and
  re-chunk lessons when archive-stt writes a new segmentation revision.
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

- archive-stt lesson coverage is small today (66 lesson parts): index lessons without markup by paragraph windows
  first and re-chunk them as markup arrives, or wait for the running batch?
- Whether to request a markup batch for all ~31k lesson parts with transcripts (archive-stt's call).
- A `since=` endpoint in archive-stt for change detection instead of polling.
- Fetching ~70k `doc2html` files for exact paragraph slicing vs. reading cached text (load on archive-unzip).
- Embedding model: hosted API (simple, paid indexing) vs self-hosted on GPU (free, needs capacity).
- Production host and TLS.
- Whether rapid bootstrap should always include semantic search or only when ES returns weak results.

## Implementation

| File | |
| --- | --- |
| `integration/vector.go` | `EmbeddingClient` (OpenAI `/v1/embeddings`) and `QdrantClient` (`points/query/groups`, direct or via the ai-trns proxy); key sent as `Authorization: Bearer`; upstream errors parsed from OpenAI / Qdrant / proxy shapes into `VectorServiceError`. |
| `search/LLM/semantic_search_config.go` | `[vector]` config; `nil` when disabled. |
| `search/LLM/tools/semantic_search_tool.go` | The tool: args validation (recoverable errors), embed → `QueryGroups` (group by `unit_uid`, 2 passages per unit, default 10 / max 20 units) → MDB access re-check of units **and** source files → candidate pool + lookup evidence → JSON for the model. |
| `search/LLM/tools/manager.go`, `common/common.go` | Registered only when `[vector].enabled=true`. |

Behavior notes:

- An embedding or Qdrant outage does not fail the run: the tool returns `error` + guidance to continue with
  `elasticsearch_search`; upstream details go to logs only. Cancellation is returned as an error.
- Model-facing output shows the best passage per unit, cut to 700 characters. Evidence keeps only the best passage,
  cut to 600 characters; pool highlights stay empty. The second fetched passage is used only for duplicate
  detection. This keeps the rapid classifier input close to an ES candidate (A/B 2026-12-02: semantic candidates
  had ~2× the classifier tokens with 2 × 1,500 characters in both highlights and evidence).
- The tool reports progress signals like ES (`lesson` / `source` / `program` / `text`).

Index requirements the tool relies on (for the indexer):

- payload: `unit_uid`, `text`, `language`, `content_type`, optional `file_uid` (enables the file access check),
  `p_start` / `p_end`, and for archive-stt chunks `start` / `end` / `chapter_type` / `speaker`;
- payload indexes: keyword on `unit_uid`, `language`, `content_type`, `collection_uids` (array); **datetime** on
  `date` (the trial collection used keyword, which does not support the date range filter);
- `collection_uids` must be filled for the `collection_uid` filter to work.

Tests: `go test ./integration ./search/LLM/...` (no network, no GPU).

## Later / to think about

- **Qdrant MCP server for exploration** (not for the site agent): a read-only MCP server over the trial collection,
  connected to Claude Code / Claude Desktop, to evaluate chunking and model quality interactively. It must embed
  queries with the same model as the index (check whether `mcp-server-qdrant` can; otherwise a tiny read-only MCP
  over the embedding service), have writes disabled, and stay on the internal network. Not a substitute for the
  `semantic_search` tool: calls through MCP bypass the candidate pool, access re-checks, grouping, cancellation,
  and progress reporting, and provider-side MCP works only for some providers and needs an internet-reachable
  server.
- **Public archive MCP server for end users**: separate task, see [mcp-server.md](mcp-server.md).
- **Read-only Qdrant key for the ai-trns proxy**: set `service.read_only_api_key` in the Qdrant config (needs a
  short Qdrant restart) and switch the proxy to it, so the proxy cannot write even if its own route allowlist
  is bypassed. Today the proxy blocks writes itself (upserts return 404) but holds the full-access key.
- **Duplicates in rapid results** (deferred 2026-12-16, take them from the markup later): on the search gold set
  (`misc/search_gold`) about 9% of top-10 slots repeat a result shown above: KITEI_MAKOR excerpt sheets repeated
  on consecutive days, LIKUTIM quoting the same excerpts, rebroadcast Rabash lessons ("מוקלט מתאריך …"), a clip
  and the program it was cut from. MDB does not link them (no derivations, no shared files). Embedding similarity
  is unsafe (≥0.95 merges Shamati 7 and 8); 8-gram overlap of the shown passage ≥0.85 catches 78% of the pairs the
  graders marked, but dropping or demoting them gave only +0.01–0.02 nDCG@10 (grader-marked duplicates scored
  once). Better: duplicate / same-text links from the archive-stt markup, then collapse or group them.
- **Merge title-only chunks**: short chunks that contain only a heading (for example "Baal HaSulam - What Is the
  Exaltedness of the Creator?") rank high and add noise; merge any chunk under ~60 tokens into its neighbour,
  not only the last one.
- **Index files newer than the MDB dump** (~11k) from a fresh dump; the indexer resumes and skips finished files.

## Suggested first steps

1. Implement the tool against a stubbed vector client with tests (schema, filters, grouping, access re-check,
   partial-result reporting), behind `vector.enabled=false`.
2. Index a small slice into the experimental Qdrant instance: the lesson parts that already have archive-stt markup
   (merged/split chapter chunks) plus a set of lessons chunked by paragraph windows, and compare the two. Measure
   embedding throughput on the target GPU.
3. Run the evaluation above before investing in full indexing and incremental sync.
