# Public archive MCP server (design)

**Status:** step 1 implemented (protocol, transport, `search`, `get_units`); see [Implementation](#implementation).
Branch `mcp-server`.

**Goal:** a public, read-only MCP endpoint that users add as a connector to their own AI clients (Claude, ChatGPT,
Cursor, other MCP clients) to search and read the archive.

**Why:** this is the only legitimate way to use a user's chat subscription. The model runs in their client and on
their plan, our backend serves tools only, and we pay no LLM cost. Third-party apps cannot use claude.ai / ChatGPT
subscription logins, so BYO subscription inside our UI is not an option. BYOK via OpenRouter OAuth would be a
separate task.

Not the same as the internal Qdrant MCP for index exploration in
[semantic-search-tool.md](semantic-search-tool.md#later--to-think-about): that one is a developer tool on the
internal network.

### Who uses it

MCP tools are configured in the client in advance (a connector); a model cannot attach an MCP server by itself
while browsing. So the audience is users and developers who added the connector. Crawlers and agents that only
fetch pages of the site are a separate task (`llms.txt`, server-side HTML, markdown versions of pages); `llms.txt`
and a public "Use with AI" page should point to this server.

## Architecture

Decision: a separate command in this repository, `archive-backend mcp`, deployed as its own service (variant "C").

- One code base for tool logic and access checks, shared with reasoning search: no copies of the public/published
  rules, lecturer lookup, ES output filtering, or doc2text loading.
- Own process, port, and container: bot traffic does not load the site's `server`, and it scales separately.
- Stateless: no MCP sessions are stored, so instances scale by adding replicas.
- The MCP code lives in its own package (`mcp/`) with no dependency on `api/`, so it can later move to a separate
  service that calls archive-backend over HTTP.
- Does not depend on `llm.enabled`: no LLM runs on our side. Gate it with `[mcp]` config.

```
MCP clients ──HTTPS──> nginx/ingress ──> archive-backend mcp (N stateless instances)
                                            ├─> MDB read-only replica
                                            ├─> Elasticsearch
                                            ├─> Qdrant (ai-trns read-only proxy) + embeddings (ai-trns)
                                            └─> assets / doc2text
```

### Dependencies

| Component | Used for | Notes |
|---|---|---|
| MDB read-only replica | metadata, access checks, lecturers, source tree, `list_units` | Replication lag can hide a unit ES already returns; acceptable. |
| Elasticsearch | `search` | Read only; the existing ETL (`events`) keeps the index fresh. |
| Qdrant | `semantic_search` | Via the read-only ai-trns proxy. |
| Embedding service (bge-m3, ai-trns) | query vectors for `semantic_search` | Every semantic call hits it; MCP limits protect it. |
| Assets / doc2text | `read_text`, `find_in_text` | Existing document cache (32 MiB, 1 h TTL). |
| In-process `CACHE`, `TOKENS_CACHE`, `VARIABLES` | required by `ESEngine` | Warmed at start like `server`. |

Not needed: NATS, LLM providers and keys, CMS, feed service. Check that `common.Init()` can start without them, or
add a lighter init for `mcp`.

Around the service: TLS termination and correct `X-Forwarded-For` at the proxy (per-IP limits depend on it),
`Origin` validation (required by the MCP spec against DNS rebinding), logs and metrics per tool (calls, latency,
errors; decide whether query text is logged), a `[mcp]` config section (bind address, limits, enabled tools,
response size cap, allowed origins), and the site/CDN base URLs for links.

## Protocol

MCP is JSON-RPC 2.0 with a fixed set of methods. Transport: Streamable HTTP, one endpoint (`POST /mcp`).

- Start with a minimal implementation of our own; move to the official Go SDK
  (`github.com/modelcontextprotocol/go-sdk`) later. The SDK needs `go 1.23+` in `go.mod`; raising the directive
  past 1.22 changes `for` loop variable semantics for the whole module, so it is a separate change with its own
  tests.
- Keep the protocol layer independent of the transport so stdio (`archive-backend mcp --stdio`) is a small
  addition, and so the SDK swap replaces only that layer.
- Methods: `initialize` (protocol version negotiation, `capabilities.tools`, `serverInfo`, `instructions`),
  `notifications/initialized` (HTTP 202), `ping`, `tools/list`, `tools/call`. Unknown methods: `-32601`.
- Plain JSON responses, no SSE. `GET /mcp` returns 405. No `Mcp-Session-Id`. Validate `MCP-Protocol-Version`
  and `Origin`.
- Errors: protocol errors are JSON-RPC errors. Tool argument/usage mistakes (`llm.RecoverableToolError`) are a
  normal result with `isError: true` and guidance, so the model can correct itself. Infrastructure failures are
  `isError: true` with a generic message; details go to the log only.
- Later: `resources/*` (units and sources by URI, e.g. `kmedia://unit/{uid}`) and `prompts/*`.

Layers:

```
HTTP (gin)        POST /mcp, Origin, rate limit, body size limit, protocol version
mcp/protocol      JSON-RPC parsing, method dispatch, error codes
mcp/tools         adapter: llm.ReasoningTool -> MCP tool (Definition -> inputSchema, Execute -> content/isError)
tools             existing and new tools in search/LLM/tools/
data access       ESEngine, Qdrant client, SQL with access checks, caches
```

## Tools

A wrapper over ES, Qdrant, and MDB, not raw access. Raw SQL / ES DSL would bypass the public/published checks,
allow expensive queries, force agents to learn the internal schema, and turn the schema and index mapping into a
public API. The wrapper must not narrow what agents can do: composable primitives, typed filters, batches,
pagination everywhere, and links between objects in every response.

Common rules:

- Every object has `uid` and `type`; the same uid is accepted by the other tools.
- Every object has `url`: a kabbalahmedia.info link in the requested language.
- Typed filters with `enum` values in the schema, not a free-form filter map described in text.
- Pagination through `cursor` / `next_cursor`; `language` with fallback, and the language actually returned.
- Annotations `readOnlyHint: true`, `openWorldHint: false`.
- The response size cap is configurable in `[mcp]`.
- New tools (`list_units`, `read_text`, `find_in_text`) are shared with the reasoning-search agent from the start.

| # | Tool | Parameters | Based on |
|---|---|---|---|
| 1 | `search`: lexical search, exact quotes, names, filters | `query`, `exact_phrase`, `result_types[]`, `content_types[]`, `sources[]`, `persons[]`, `tags[]`, `collection`, `start_date`, `end_date`, `language`, `sort_by`, `cursor`, `size` | `elasticsearch_search` with a new typed schema. Returns everything the ES index holds (`consts.ES_ALL_RESULT_TYPES`): units, sources, collections, tags, blog posts, tweets; every hit carries its `type`. `result_types[]` narrows it; default is all. The index holds only public published data, so no type needs hiding. Units also carry their collections as metadata |
| 2 | `semantic_search`: search by meaning, paraphrases, cross-language | `query`, `language`, `content_types[]`, `collection`, `start_date`, `end_date`, `size` | `semantic_search`; registered only when `[vector].enabled` |
| 3 | `get_units`: unit details in a batch | `uids[]` (≤ 20), `language`, `include_files` | `get_content_unit` extended to batches: title, description, type, date, duration, collections, sources, tags, lecturers, languages with text and media; with `include_files`, public CDN links to media and documents (mp3/mp4/pdf/docx) |
| 4 | `list_units`: deterministic listing by filters, no query text | `content_types[]`, `collection`, `source`, `tag`, `person`, `start_date`, `end_date`, `has_text_in_language`, `sort` (newest/oldest), `cursor`, `limit` (≤ 50) | new SQL; replaces `get_content_units_by_collection` |
| 5 | `list_collections`: daily lessons, programs, conventions | `content_type`, `uid`, `start_date`, `end_date`, `name_contains`, `cursor`, `limit` | `get_collections` plus date and name filters |
| 6 | `browse_library`: the library tree | `node` (empty: authors and books; author code: its books; source uid: children with `has_children`), `language` | merges `get_available_books`, `get_sources_by_author`, `get_sources_by_source` |
| 6a | `list_posts`: blog posts and tweets by date | `kind` (`blog_post` / `tweet`), `language`, `start_date`, `end_date`, `cursor`, `limit`; newest first | new, on the queries of `handleBlogPosts` / `handleTweets` (`api/handlers.go`) |
| 7 | `read_text`: source, transcript, or blog post text, paged | `uid` (source, unit, or `post:` id, detected), `language`, `offset`, `max_chars` (≤ ~20k); returns `text`, `total_chars`, `next_offset`, `language`, `available_languages` | new, on the document loaders of `ai_tools.go` (access checks, doc2text, cache) |
| 8 | `find_in_text`: locate passages in a long text without reading it all | `uid`, `language`, `query` (words or phrase), `max_matches`; returns fragments with `offset` for `read_text` | new, lexical match over the cached text |

### Blog posts and tweets

They are content but not MDB content units: separate tables without a UID, already indexed in ES as result types
`posts` and `tweets`, and served by `GET /posts`, `GET /posts/:blog/:id`, `GET /tweets`.

| | Blog posts (`blog_posts`, `blogs`) | Tweets (`twitter_tweets`, `twitter_users`) |
|---|---|---|
| Text | full `content` (WordPress HTML) and `title` in MDB; strip HTML for the model | `full_text` in MDB, short |
| Date | `posted_at` | `tweet_at` |
| Language | from the blog (`laitman-ru`, `laitman-com`, `laitman-es`, `laitman-co-il`), mapping already in `es/blog_index.go` and `api/reasoning_search_metadata.go` | from the Twitter user, mapping in `es/tweeter_index.go` |
| Visibility | only `filtered = false`, as the API and the ES index do | no flag; all rows are public |
| ES id (`mdb_uid`) | `{blog_id}-{wp_id}` | `twitter_id` |
| Model-facing id | `post:{blog_id}-{wp_id}` | `tweet:{twitter_id}` |
| Link | own site page `/{lang}/publications/blog/{blog name}/{wp_id}` (see [Links](#links)) | no page on the site: `https://twitter.com/{username}/status/{twitter_id}` |
| Full text in MCP | excerpt in `search` / `list_posts`, full text through `read_text` / `find_in_text` (from MDB, no doc2text) | full text inline in `search` / `list_posts` |

The `post:` / `tweet:` prefixes keep ids unambiguous next to 8-character unit and source UIDs. `get_units` stays
units-only.

`read_text` + `find_in_text` replace `query_source_ai` / `query_transcript_ai`, which call our paid reader model
and are not exposed.

Not tools: persons (Laitman, Rabash) and author codes go into `instructions`; tags only for holidays for now (the
current human tags are not reliable), as an `enum` in `search`. A `list_topics` tool comes when tags are fixed.

## Links

Every object carries `url`, an absolute `https://kabbalahmedia.info/{lang}/...` link. The frontend
(`kmedia-mdb`) is the source of truth: `canonicalLink` in `src/helpers/links.js`, routes in
`src/route/routes.jsx`. Port its rules to one Go helper and keep it in step with the frontend.

- `{lang}` is a UI language: `he, en, ru, es, ar, de, ua, it, tr, cs, bg, pt` (Ukrainian is `ua`). Always emit
  it: a prefix-less URL redirects by cookie / Accept-Language and is not stable. Fallback `en`.
- The content language is a query parameter, separate from `{lang}`: `language=` on unit pages,
  `source_language=` on sources and likutim.

| Object | Pattern |
|---|---|
| Unit: ARTICLE | `/publications/articles/cu/{uid}` |
| Unit: LIKUTIM | `/likutim/{uid}` |
| Unit in an event collection (CONGRESS, HOLIDAY, PICNIC, UNITY_DAY, PUBLIC_EVENTS) | `/events/cu/{uid}` |
| Unit in a LESSONS_SERIES collection | `/lessons/series/cu/{uid}` |
| Unit in a DAILY_LESSON collection | `{prefix by unit type}{uid}?c={collection uid}` |
| Unit in a SONGS collection | `/music/{collection uid}/cu/{uid}` |
| Other units, by type | LESSON_PART, LECTURE, VIRTUAL_LESSON, WOMEN_LESSON, BLOG_POST, KTAIM_NIVCHARIM: `/lessons/cu/{uid}`; VIDEO_PROGRAM_CHAPTER, CLIP: `/programs/cu/{uid}`; EVENT_PART, FULL_LESSON, FRIENDS_GATHERING, MEAL: `/events/cu/{uid}` |
| Unit without a page (CHILDREN_LESSON, PUBLICATION, KITEI_MAKOR, RESEARCH_MATERIAL, UNKNOWN, ...) | no `url`; never emit the home page as a link |
| Collection | DAILY_LESSON, SPECIAL_LESSON: `/lessons/daily/c/{uid}`; VIRTUAL_LESSONS: `/lessons/virtual/c/{uid}`; LECTURE_SERIES: `/lessons/lectures/c/{uid}`; WOMEN_LESSONS: `/lessons/women/c/{uid}`; LESSONS_SERIES: `/lessons/series/c/{uid}`; VIDEO_PROGRAM, CLIPS: `/programs/c/{uid}`; ARTICLES: `/publications/articles/c/{uid}`; FRIENDS_GATHERINGS, MEALS, CONGRESS, PUBLIC_EVENTS, HOLIDAY, PICNIC, UNITY_DAY: `/events/c/{uid}`; SONGS: `/music/c/{uid}`; others: no `url` |
| Source | `/sources/{uid}` (+ `?source_language={lang}`); a non-leaf uid opens its first leaf |
| Tag | `/topics/{uid}` |
| Blog post | `/publications/blog/{blogs.name}/{wp_id}`, e.g. `/ru/publications/blog/laitman-ru/12345` |
| Tweet | external `https://twitter.com/{username}/status/{twitter_id}` |
| Person | `/persons/{slug}` only for authors ar, bs, ml, rb, rh (`ari`, `baal-hasulam`, `michael-laitman`, `rabash`, `rashbi`) |

Choosing the unit's canonical collection, as in the frontend (`canonicalCollectionImpl`, `src/helpers/utils.jsx`):
the only collection; else, with a DAILY_LESSON and an event collection, the event when the unit's `film_date` is
inside the event dates, otherwise the daily lesson; else the first collection.

Passage deep links (later, for `find_in_text` / highlights): `srchstart=<first words>&srchend=<last
words>&highlightAll=true`, plus `activeTab=transcription&autoPlay=0` for video units
(`src/components/Search/highlightLink.js`).

Frontend quirks not to copy blindly: FULL_LESSON maps to `/events/cu/` (probably unintended; check with the
frontend); for daily lessons the frontend links the first non-preparation unit instead of the collection page
(`/lessons/daily/c/{uid}` is a valid route and simpler for us); its blog id to name map is hard-coded, while we
read `blogs.name`.

## Safety and limits

- No auth: only public, published content. Per-IP rate limit with its own counters, similar to `RunGuard`;
  request body size and time limits. Counters are per instance; a shared store (Redis) only if needed.
- Propagate request cancellation to SQL, ES, Qdrant, and doc2text.
- Same model-facing output filtering as the reasoning tools: no internal ES IDs, routing, or timings, and no DB or
  upstream error details.
- **TODO:** `read_text` is unlimited for now, which allows downloading the whole library. Decide on per-document /
  per-IP volume limits after watching real usage.
- **TODO:** decide whether query text is logged (search analytics vs privacy).

## Steps

1. Done: protocol layer and `archive-backend mcp` command with `[mcp]` config; `search` and `get_units`; Origin
   check, per-IP rate limit, body and output limits, call timeout, call logging; tests. Still to do for this step:
   connect from Claude Desktop / Claude Code and MCP Inspector.
2. `list_units`, `list_collections`, `browse_library`, `list_posts`, `semantic_search`.
3. `read_text`, `find_in_text`, shared with the reasoning agent.
4. Metrics.
5. Refine the `instructions` text (search strategy, languages, content types, persons) from
   `search/LLM/prompts.go`; public setup page; `llms.txt` pointer (frontend task).
6. Later: resources and prompts; stdio transport; official SDK after the Go upgrade.

## Implementation

| Part | Where |
|---|---|
| Command, HTTP server, `/health` | `cmd/mcp.go` |
| Init without the LLM runtime | `common.InitDataStores` (`common/common.go`) |
| JSON-RPC and MCP methods | `mcp/protocol.go` |
| Streamable HTTP transport: Origin, CORS, protocol version header, body limit, client IP, rate limit | `mcp/http.go` |
| Server `instructions` | `mcp/instructions.go` |
| Tool set builder | `NewPublicArchiveTools` in `search/LLM/tools/manager.go` |
| `search` | `search/LLM/tools/archive_search_tool.go`, on the core of `elasticsearch_search` (`ElasticsearchSearchTool.run`) |
| `get_units` | `search/LLM/tools/archive_units_tool.go` |
| Batched MDB lookups with access checks | `search/LLM/tools/archive_metadata.go` |
| Page links | `search/LLM/tools/site_links.go` |

Run and try it:

```
archive-backend mcp --bind_address 127.0.0.1:8090
curl -s localhost:8090/mcp -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"ערבות","size":3}}}'
claude mcp add --transport http kabbalahmedia http://127.0.0.1:8090/mcp   # Claude Code
```

Decisions made while implementing:

- Tool errors: argument mistakes are `isError: true` results with the `wrong_tool_usage` JSON of the reasoning
  tools; failures, panics, and timeouts are `isError: true` with a generic message, details only in the log. An
  unknown tool is the JSON-RPC error `-32602`.
- Protocol versions 2025-11-25, 2025-06-18, 2025-03-26, 2024-11-05; batches are accepted (older versions allow
  them). Notifications get HTTP 202. `GET` and `DELETE` get 405.
- Requests without an `Origin` header (non-browser clients) are allowed; with one, it must be in
  `mcp.allowed-origins`.
- `search` pages through `cursor`, which is the next offset; at most 15 results per page, as `elasticsearch_search`.
- `language` in `search` is a hint: the search language is detected from the query with the hint, and the
  language sets titles, lecturer names, and links. Without it, the detected search language is used. (In
  `elasticsearch_search`, an explicit language fixes the language order and narrows a Hebrew query asked with
  `ru` to almost nothing.)
- Grammar intents (index `intent-source`, `intent-tag`) become the source or topic they name; a holiday landing
  page becomes its topic; other landing pages and grouped lesson series are site navigation and are skipped.
  Intents take places on a page, so a page can hold fewer results than `size`.
- When `result_types` asks only for blog posts and tweets, `search` also filters by content type `BLOG_POST` /
  `R_TWEET`; otherwise intents fill the page and no post is left.
- Results are checked against MDB: units and collections that are not public, and filtered blog posts, are
  dropped. Titles come from MDB in the requested language; source titles stay as indexed (their path).
- `get_units` lists text and media languages; `include_files` adds public video, audio, text, subtitles, sheets
  and presentations (not images) with CDN links, optionally only in `file_languages`.
