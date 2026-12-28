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
| Assets / doc2html | `read_text`, `find_in_text` | Own cache per file (32 MiB, 1 h TTL). |
| archive-stt public API | lesson chapters, speakers, times, annotations, replays, `/find` | Optional; failures give `markup_unavailable: true`. |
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

| # | Tool | Parameters | Based on |
|---|---|---|---|
| 1 | `search`: lexical search, exact quotes, names, filters | `query`, `exact_phrase`, `result_types[]`, `content_types[]`, `sources[]`, `persons[]`, `tags[]`, `collection`, `start_date`, `end_date`, `language`, `sort_by`, `cursor`, `size` | `elasticsearch_search` with a new typed schema. Returns everything the ES index holds (`consts.ES_ALL_RESULT_TYPES`): units, sources, collections, tags, blog posts, tweets; every hit carries its `type`. `result_types[]` narrows it; default is all. The index holds only public published data, so no type needs hiding. Units also carry their collections as metadata |
| 2 | `semantic_search`: search by meaning, paraphrases, cross-language | `query`, `language` (titles, links), `passage_language` (filter), `content_types[]` (indexed types only), `collection`, `start_date`, `end_date`, `size` | Done: the `semantic_search` core; registered only when `[vector].enabled`. One best passage per unit with its time (segments), chapter type, speakers, annotation kinds, and a link that highlights the passage (`srchstart`/`srchend`) and seeks the recording (`sstart`/`send`) |
| 2a | `gather`: regular search for several wordings + semantic search, merged and ordered without a model | `query`, `alternative_queries[]` (≤ 6), `semantic`, the filters of `search`, `size` (≤ 30) | Done (2026-12-21): runs `search` per wording (15 each) and `semantic_search` in parallel, merges by uid (`found_by`, highlights, the semantic passage), orders the first 60 by bge-m3 similarity of the query and title + passage/highlights, then the backend tie-breakers (`search/LLM/candidate_ranking.go`, moved from `api/`). The client's model judges. A failed search leaves a note; it fails only when every call failed. Semantic is skipped for filters it cannot honor (sources, persons, tags, several collections). Gold set (40 queries): nDCG@10 0.77 vs 0.41 for `search` alone; alternatives did not help on average (`misc/search_gold/README.md`) |
| 3 | `get_units`: unit details in a batch | `uids[]` (≤ 20), `language`, `include_files` | `get_content_unit` extended to batches: title, description, type, date, duration, collections, sources, tags, lecturers, languages with text and media; with `include_files`, public CDN links to media and documents (mp3/mp4/pdf/docx) |
| 4 | `list_units`: deterministic listing by filters, no query text | `content_types[]`, `collection`, `source`, `tag`, `person`, `start_date`, `end_date`, `has_text_in_language`, `sort` (newest/oldest), `cursor`, `limit` (≤ 50) | new SQL; replaces `get_content_units_by_collection` |
| 5 | `list_collections`: daily lessons, programs, conventions | `content_type`, `uid`, `start_date`, `end_date`, `name_contains`, `cursor`, `limit` | `get_collections` plus date and name filters |
| 6 | `browse_library`: the library tree | `node` (empty: authors and books; author code: its books; source uid: children with `has_children`), `language` | merges `get_available_books`, `get_sources_by_author`, `get_sources_by_source` |
| 6a | `list_posts`: blog posts and tweets by date | `kind` (`blog_post` / `tweet`), `language`, `start_date`, `end_date`, `cursor`, `limit`; newest first | new, on the queries of `handleBlogPosts` / `handleTweets` (`api/handlers.go`) |
| 7 | `read_text` (done, see [Texts and lesson markup](#texts-and-lesson-markup-2026-12-20)): source, transcript, or blog post text, paged | `uid` (source, unit, or `post:` id, detected), `language`, `offset`, `max_chars` (≤ ~20k); returns `text`, `total_chars`, `next_offset`, `language`, `available_languages` | new, on the document loaders of `ai_tools.go` (access checks, doc2text, cache) |
| 8 | `find_in_text` (done, with `get_lesson_outline`): locate passages in a long text without reading it all | `uid`, `language`, `query` (words or phrase), `max_matches`; returns fragments with `offset` for `read_text` | new, lexical match over the cached text |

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
- Per-tool limits on top of the per-request IP limit (`mcp.ToolLimits`): `semantic_search` 20 calls per IP per
  minute and 4 at once per process (`mcp.semantic-search-per-minute`, `mcp.semantic-search-concurrent`), since every
  call embeds the query on the shared GPU host. A refused call is a `rate_limited` tool error, not an HTTP error.
- Open questions (reading volume limits, query logging): see [next-steps.md](next-steps.md).

## Texts and lesson markup (2026-12-20)

Implemented as designed below, with these decisions: the default text language is the markup's, then the original,
then he/en/ru; a time range takes every paragraph that overlaps it; `find_in_text` asks archive-stt `/find` in
Hebrew lessons with markup and falls back to the lexical search when it finds nothing; the lexical search matches
the whole phrase first (`exact: true`), then paragraphs holding every word cut to a crude stem (word minus its last
letters), so inflected forms match; if a markup paragraph index lies past the file's last `<p>` (the file changed),
the text is read without markup. archive-stt answers are cached 10 minutes, doc2html one hour per file
(32 MiB). Config: `mcp.archive-stt-url` (empty disables markup), `mcp.archive-stt-timeout` (5 s); texts come from
`assets_service.url`.

Three tools replace rows 7–8 of the tools table: `get_lesson_outline`, `read_text`, `find_in_text`. The model's
path: `search` / `semantic_search` → `get_lesson_outline` (what is in a lesson) → `read_text` of a chapter or
`find_in_text` (where X is said) → an answer with links.

### Common rules

- Covers content units with a transcript or markup (lessons, programs), library sources, and articles; blog posts
  (`post:` ids) come later.
- Every call first checks in MDB that the unit or source is public and published and the file public, published, and
  not removed. archive-stt data is used only after that check. Not public and not existing look the same.
- Times are `10:41` / `1:02:05` in text and fields, `10m41s` in links.
- Annotations: `readOnlyHint`, `idempotentHint` true; `destructiveHint`, `openWorldHint` false.

### Data sources

| What | From | When |
|---|---|---|
| Lesson text | `doc2html` of the transcript file (archive-unzip), tags stripped, one paragraph per `<p>` | A docx exists. With Hebrew markup, the file of the markup (`markup.transcript.file_uid`), so paragraph indexes match |
| Lesson text without a transcript | archive-stt `/cus/{uid}/markup`: paragraphs with `text` (`run.source = "audio"`) | No docx, markup exists |
| Chapters, speakers, paragraph times | archive-stt `/markup` | Hebrew only for now |
| Word time, place of a phrase | archive-stt `/find`, `/timecode` | `find_in_text` |
| Annotations (clips, drawings, ...) | archive-stt `/annotations`, `accepted` only; texts in the requested language with fallback | Outline; markers in the text |
| Replays of earlier lessons | archive-stt `/segments` (`replay`) | Outline |
| Source or article text | `doc2html` (`<h*>` become `##` headings); open: or `doc2text` | Always |
| Title, date, collection, lecturers | MDB, as `get_units` | Always |

- `doc2html`, not `doc2text`, for lessons: markup indexes count the `<p>` of `doc2html`, and kmedia shows that HTML, so
  `srchstart` offsets are exact. `doc2text` joins docx paragraphs, empty ones included, and does not match.
- Choice among several docx of one language: drop `tzitutim` / `quotation`; then `insert_type` tamlil → akladot →
  other → none; then `created_at DESC`; then name (as commit f47e97c8 of `upgrade-elastic`). The current loaders
  take an arbitrary one (`LIMIT 1` without order).
- Caches: texts in the document cache (32 MiB, 1 h); markup, annotations and segments 10 min (archive-stt caches 5).
- archive-stt failure (5 s timeout, 5xx): the text without markup and `markup_unavailable: true`, not an error.

### `get_lesson_outline` — "Lesson outline"

Description: "Structure of a lesson or talk: chapters (reading, commentary, question and answer) with times,
speakers, the question or the reading announced, annotations such as drawings and clips, and the earlier lessons it
replays. Each chapter has a link to its moment in the video. Use it before reading a long lesson."

Input: `uid` (required), `language` (site language enum; links and annotation texts; chapters stay Hebrew for now).

```json
{
  "uid": "5JBUHZoo", "title": "...", "content_type": "LESSON_PART", "date": "2026-11-23", "duration": "1:18:30",
  "lecturers": ["Michael Laitman"], "url": "https://kabbalahmedia.info/ru/lessons/cu/5JBUHZoo",
  "markup": true, "outline_language": "he", "text_source": "transcript", "text_languages": ["he", "ru", "en"],
  "chapters": [
    {"n": 2, "type": "reading", "title": "...", "start": "0:28", "end": "10:41", "paragraphs": [1, 1],
     "speakers": ["reader"], "url": "...?sstart=28s&send=10m41s"},
    {"n": 3, "type": "qa", "title": "...", "start": "10:41", "end": "16:31", "paragraphs": [2, 10],
     "speakers": ["student", "rav"], "annotations": [1], "url": "..."}
  ],
  "annotations": [{"id": 1, "kind": "drawing", "start": "11:40", "end": "12:30", "chapter": 3,
                   "title": "...", "description": "...", "url": "...?sstart=11m40s&send=12m30s"}],
  "replays": [{"start": "0:28", "end": "41:00", "kind": "recorded",
               "from": {"uid": "...", "title": "...", "date": "2004-05-13", "url": "..."}}],
  "chapter_types": {"reading": "a source read aloud", "commentary": "the Rav after a reading",
                    "qa": "a student's question and the answers", "other": "opening, announcements"}
}
```

Without markup: `markup: false`, `chapters: []`, the metadata and `text_languages`; not an error. Long titles (a
question, a reader's announcement) are cut to ~200 characters, as in the markup.

### `read_text` — "Read text"

Description: "Text of a lesson transcript, a library source or an article, in pages. Lessons with markup can be read
by chapter or by time; their text has chapter headings, times and speakers. Says whether the text is an approved
transcript or automatic speech recognition, which can contain errors."

| Input | Type | |
|---|---|---|
| `uid` | string, required | unit or source; the kind is detected |
| `language` | enum | default: the original language. Missing language: `language_unavailable` with `available_languages`, no silent substitution |
| `chapter` | integer ≥ 1 | outline chapter (markup only) |
| `start`, `end` | string (`10:41`, `10m41s`, seconds) | time range (markup only) |
| `from_paragraph` | integer ≥ 0 | continue reading: `next.from_paragraph` |
| `max_chars` | integer 2000–20000, default 12000 | page size; cut at a paragraph boundary, an oversized paragraph at a sentence |

Only one of `chapter`, `start`/`end`, `from_paragraph`; none reads from the start.

```json
{
  "uid": "5JBUHZoo", "kind": "lesson", "title": "...",
  "url": "https://kabbalahmedia.info/he/lessons/cu/5JBUHZoo?activeTab=transcription&autoPlay=0",
  "language": "he", "available_languages": ["he", "ru", "en"], "text_source": "transcript", "markup": true,
  "range": {"paragraphs": [2, 10], "total_paragraphs": 104, "chapters": [3], "start": "10:41", "end": "16:31"},
  "chapters": [{"n": 3, "type": "qa", "start": "10:41", "end": "16:31", "url": "...?sstart=10m41s&send=16m31s"}],
  "text": "## 3 · qa · 10:41–16:31\n[¶2 · 10:41 · Student] ...\n[¶3 · 11:02 · Rav] ...\n[drawing 11:40–12:30: \"...\" — ...]\n...",
  "next": {"from_paragraph": 11, "chapter": 4},
  "total_chars": 84000
}
```

Text form:
- Lesson with markup: `## n · type · time` per chapter, then `[¶i · time · speaker] text`; annotation markers in
  brackets at their time; a replay as a line under the chapter heading, `(recorded lesson 2004-05-13 plays)`.
- Lesson without markup or not Hebrew: `[¶i] text`, `markup: false`.
- Speech recognition: `text_source: "speech_recognition"` and one warning line at the top of the page.
- Source or article: `##` section headings, `[¶i] text`, the source page link (`?source_language=`).
- `¶i` lets the model continue and tie a passage to a link; shorter than one JSON object per paragraph.

### `find_in_text` — "Find in text"

Description: "Find where words or a phrase occur in one lesson, source or article, without reading it all. Returns
matches with their paragraph, chapter, time in the recording when known, a short context and a link that opens the
place on the site."

Input: `uid` (required), `query` (1–200 characters, required), `language`, `max_matches` (1–20, default 5).

```json
{
  "uid": "5JBUHZoo", "query": "...", "language": "he", "text_source": "transcript",
  "matches": [{"paragraph": 7, "chapter": 3, "start": "13:05", "end": "13:12", "score": 1.0, "exact": true,
               "context": "... ~300 characters around the match ...",
               "url": "...?sstart=13m5s&send=13m12s",
               "text_url": "...?activeTab=transcription&autoPlay=0&srchstart=<words>:$:<offset>&srchend=<words>:$:<offset>"}],
  "total_matches": 3
}
```

- Hebrew lesson with markup: archive-stt `/find` (the transcript, else fuzzy over the recognized words; time,
  paragraph, chapter, score).
- Otherwise: lexical over the cached text with normalization (niqqud, punctuation, case, `ё`); all query words
  within a window, the exact phrase ranked first; no time, `text_url` only.
- No match is `matches: []`, not an error.

### `workshop_lineup` — "Workshop lineup" (2026-12-23)

A lineup is a short workshop: one clip to watch and one question to discuss in the ten, 15 minutes by default. The
tool gives the parts (`search/LLM/tools/archive_lineup_tool.go`), the client's model or the user picks one of each.
Principle: the archive collects real material with links and writes nothing; no model runs here.

- Input: `topic` (required), `hebrew_topic`, `minutes` (5–60, default 15), `language`.
- Clips: `gather` over `CLIP`, 30 seconds to a third of the time, those with media in `language` first; at most 5,
  each with the minutes it leaves for the workshop.
- Questions: up to 6, word for word from transcripts. `gather` for "סדנה / семинар / workshop + topic", 12 transcripts
  per language, then the marks of the transcripts: a paragraph "סדנה" (the question follows), "Вопрос семинара: ..."
  (the question itself), "Семинар (04:56-07:41)" (the question is in the paragraph before). Ordered by embedding
  similarity to the topic. The language of the lineup, then Hebrew.
- Limits: `mcp.workshop-lineup-per-minute` (5), `mcp.workshop-lineup-concurrent` (2).

### Links (kmedia)

- Media time: `sstart=` / `send=` in `1h2m3s` form (`toHumanReadableTime`, `src/helpers/time.js`).
- Text place: `srchstart=<first words>:$:<offset>&srchend=<last words>:$:<offset>` (`OFFSET_TEXT_SEPARATOR`; offset
  in the page text without HTML, used to choose among repeated matches), plus `activeTab=transcription&autoPlay=0`
  on video units. Search links use 4 words, the page selection 5.

### Errors

| Case | Result |
|---|---|
| Unknown or not public uid | `not_found` |
| No text in the language | `language_unavailable`, `available_languages` |
| No text at all (no docx, no markup) | `no_text`, the page link |
| Bad chapter or time, conflicting parameters | `wrong_tool_usage` with guidance |
| doc2html or DB failure | generic message, details in the log |

### Open

See [next-steps.md](next-steps.md).

## Connector registration

Checked 2026-12-20 against official pages. Recheck before submitting; the rules change often.

### Which clients can use it

| Client | Users add it by URL | Public directory |
|---|---|---|
| Claude (web, desktop; mobile uses connectors added on the web) | Every plan; Free allows one custom connector; on Team/Enterprise only owners add it ([help](https://support.claude.com/en/articles/11175166)) | Connectors Directory, no-auth allowed for public data |
| ChatGPT | Web only, Developer mode. Official page names Business/Enterprise/Edu; Plus/Pro unclear ([help](https://help.openai.com/en/articles/12584461-developer-mode-and-mcp-apps-in-chatgpt)) | Plugin directory, `auth: "none"` allowed |
| Mistral Le Chat | All plans, Free included ([docs](https://docs.mistral.ai/le-chat/knowledge-integrations/connectors/mcp-connectors)) | Curated, no public submission found |
| Gemini app | Personal accounts, US, 18+, English only ([help](https://support.google.com/gemini/answer/17209137)) | None found |
| Perplexity | Personal accounts, web; plans unclear (Pro and up per third parties) | "Connector proposal" form, not read |
| Grok | grok.com/connectors → Custom ([docs](https://docs.x.ai/grok/connectors)) | None found |
| Microsoft Copilot (consumer) | No | — |
| Claude Code, Cursor, VS Code, Gemini CLI | Yes (developers) | — |

### Claude Connectors Directory

Portal: https://claude.ai/directory/manage (a paid account). Docs:
[submission](https://claude.com/docs/connectors/building/submission),
[review criteria](https://claude.com/docs/connectors/building/review-criteria),
[directory policy](https://support.claude.com/en/articles/13145358-anthropic-software-directory-policy).

- Remote HTTPS on port 443, reachable from the internet (calls come from Anthropic's cloud; if filtering by IP,
  allow [Anthropic's ranges](https://platform.claude.com/docs/en/api/ip-addresses)). The domain should match ours.
- Every tool: a `title` and `readOnlyHint` (or `destructiveHint`); names ≤ 64 characters. Descriptions describe the
  tool only: no instructions to Claude, no calls to other tools, no promotion.
- Errors must be meaningful (no bare "Internal Server Error"); responses reasonably sized.
- Collect no more conversation data than the tool needs (relates to `log-arguments`).
- Listing: name (≤ 100), one-liner (≤ 200), description (≤ 2000), 1–5 categories, icon, permanent slug,
  documentation URL (public by the publish date), privacy policy URL, support contact, company info.
- Confirm every tool was tested in MCP Inspector or as a custom connector.
- Automated scan approves as "Community", then we publish; Anthropic may raise it to a human "Verified" review.
  No SLA. Contact: mcp-review@anthropic.com.

### ChatGPT plugin directory

Portal: https://platform.openai.com/plugins. Docs:
[submission](https://developers.openai.com/apps-sdk/deploy/submission),
[guidelines](https://developers.openai.com/apps-sdk/app-submission-guidelines).

- Identity verification of the publisher (individual or organization).
- ZIP with `plugin.json`, `auth: "none"`. No UI widgets required.
- Website, support, privacy policy and terms of service URLs.
- `readOnlyHint`, `destructiveHint`, `openWorldHint` each an explicit boolean (tools without `readOnlyHint` need
  user confirmation on every call).
- 5 positive and 3 negative test cases, a demo video, release notes; content suitable for 13+, no ads.
- Review result by email, appeals possible, no timeline.

### What we still need

- Server: tool `title`s; a production URL on our domain; recheck error messages against the review rule.
- Organization: privacy policy and terms of service covering the MCP endpoint (decide query logging first), public
  documentation page, support contact, icon; for ChatGPT, publisher verification, test cases and a demo video.

## Steps

1. Done: protocol layer and `archive-backend mcp` command with `[mcp]` config; `search` and `get_units`; Origin
   check, per-IP rate limit, body and output limits, call timeout, call logging; tests. Still to do for this step:
   connect from Claude Desktop / Claude Code and MCP Inspector.
2. `semantic_search`: done (2026-12-20), tested live against `archive_chunks_v2` on stt. For a public deployment:
   an ai-trns service key for archive-backend (`AI_TRNS_API_KEYS` in `/home/ai-trns/ai-trns-api.env` on ai-tools,
   `archive_chunks_v2` in `AI_TRNS_QDRANT_COLLECTIONS`), passed to the MCP container as `VECTOR_EMBEDDING_API_KEY`;
   `[vector]` URLs of the ai-trns proxy. Then `list_units`, `list_collections`, `browse_library`, `list_posts`.
3. `get_lesson_outline`, `read_text`, `find_in_text`: done for MCP (2026-12-20), tested live on mObxsTqw,
   psv75zqT, a speech-recognition-only program, and a Zohar source. Still to do: blog posts; per-IP reading
   volume limit. Not shared with the reasoning agent: MCP runs on the user's model and tokens, the reasoning
   search on ours; the two stay separate.
4. Metrics.
5. Done (2026-12-21): the knowledge of the archive and the search strategy of the site's AI search moved to
   `search/LLM/archive_knowledge.go`, shared by both. The reasoning prompts are composed of them byte for byte
   (`TestReasoningSearchPromptsUnchanged` pins their hashes), so the site's search did not change. MCP sends the
   archive knowledge in `instructions` and offers two prompts (`prompts/list`, `prompts/get`): `research`
   (question, language) with the steps, strategy, query types and relevance labels; `study_lesson` (uid, focus,
   language). Runs on the user's model and tokens. Still to do: public setup page; `llms.txt` pointer (frontend
   task).
6. Later: resources and prompts; stdio transport; official SDK after the Go upgrade.

## Implementation

| Part | Where |
|---|---|
| Command, HTTP server, `/health` | `cmd/mcp.go` |
| Init without the LLM runtime | `common.InitDataStores` (`common/common.go`) |
| JSON-RPC and MCP methods | `mcp/protocol.go` |
| Streamable HTTP transport: Origin, CORS, protocol version header, body limit, client IP, rate limit | `mcp/http.go` |
| Server `instructions`, prompts `research` and `study_lesson` | `mcp/instructions.go`; shared knowledge in `search/LLM/archive_knowledge.go` |
| `prompts/list`, `prompts/get` | `mcp/protocol.go` |
| `gather` | `search/LLM/tools/archive_gather_tool.go`; model-free ordering in `search/LLM/candidate_ranking.go`; limits `mcp.gather-per-minute` (10), `mcp.gather-concurrent` (4) |
| Tool set builder | `NewPublicArchiveTools` in `search/LLM/tools/manager.go` |
| `search` | `search/LLM/tools/archive_search_tool.go`, on the core of `elasticsearch_search` (`ElasticsearchSearchTool.run`) |
| `get_units` | `search/LLM/tools/archive_units_tool.go` |
| `semantic_search` | `search/LLM/tools/archive_semantic_search_tool.go`, on the core of the reasoning tool (`SemanticSearchTool.run`) |
| `get_lesson_outline`, `read_text`, `find_in_text` | `search/LLM/tools/archive_reading_tools.go`; texts, markup, caches in `archive_text.go` |
| archive-stt client, doc2html | `integration/archive_stt.go`, `DefaultAssetsService.Doc2HTML` in `integration/assets_service.go` |
| Per-tool limits | `ToolLimits` in `mcp/protocol.go`; client IP passed by `mcp/http.go` (`WithClientIP`) |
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
