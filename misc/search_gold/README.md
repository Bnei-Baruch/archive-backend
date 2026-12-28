# Search gold set

A fixed set of real queries with graded candidates, to measure search by stage:

- **candidate search (recall):** which share of the known good results each source finds (Qdrant — the current
  collection, one source: v1 and v2 differ only in data —, site ES search; later the reasoning pool);
- **ranking:** how a ranker (rapid classifier, reranker) orders a fixed pool against the grades;
- **end to end:** nDCG@10 / answers in the top 10 of the final result.

The index is still growing (audio-only lessons are being added to Qdrant, segments come after archive-stt #11),
so the set is built to be **re-collected**: every collection is a dated run with a manifest, and grades live
outside the runs, so a new run only needs grades for candidates that were not graded before.

Two query sets: `data/queries.json` (40 questions, the semantic side) and `data/queries_legacy.json` (100 short,
mostly navigational searches with the 2021 human expectations). Grades of both are in one file, `data/labels.jsonl`.

In git: scripts, both query sets, `data/labels.jsonl`, the grading rules (`grading_rules_questions.md`,
`grading_rules_legacy.md`), and per run `manifest.json`, `pool.json`, `rank/` (ranker scores, rapid classifier
labels, metrics — the baseline to compare against), raw source dumps (`raw/`) and end-to-end outputs (`e2e*/`, what
each search showed: re-score without running it again). Kept local (gitignored): `todo*.jsonl`, `pool.md`
(re-render it) and the subagents' working files (`data/parts/`; their grades are all in `data/labels.jsonl`).
Source material (Chronicles exports, server logs) is never added; addresses and keys stay in config.toml / the
environment.

## Quick start

**Never send eval queries to production** (`https://kabbalahmedia.info/backend`): use a local server or staging.
The runs of 2026-12-16 and 2026-12-23 took the site search from prod once; their dumps are in git, re-use them.

Environment (needed for Qdrant collection, `dense` and `e2e.py todo`; the rest runs without it), either in
`config.toml [vector]` (addresses, model) or as variables:

```bash
export VECTOR_EMBEDDING_URL=...       # OpenAI-compatible /embeddings of bge-m3
export VECTOR_QDRANT_URL=...
export VECTOR_EMBEDDING_API_KEY=...
export VECTOR_QDRANT_API_KEY=...      # defaults to the embedding key
```

What to run, by what you changed (commands from `misc/search_gold`; details in the sections below):

| changed | run | compare with |
|---|---|---|
| the vector index (new collection, segments) or site search | `gold.py collect` into a new dated run, `gold.py pool`, `gold.py todo`, grade, `rank.py` | `gold.py compare` with the last run; `rank/metrics.json` |
| ranking of a fixed pool (reranker, sort) | `rank.py <run> --rankers ...` (no grading needed: the pool is graded) | the table `rank.py` prints |
| the AI search (backend code, prompts, models) | `e2e.py run <run> --name <variant> --base http://localhost:8080 [--queries data/queries_legacy.json]`, `e2e.py todo`, grade, `e2e.py score` | earlier `e2e/<name>/` of the same run |
| the MCP tools | `mcp_eval.py <run> --base <local or staging>/mcp`, then as above | `e2e/mcp-*/` |
| nothing, just look | `e2e.py score <run>`, `rank.py <run>`, `legacy_e2e_compare.py` | — |

Grading: `todo.jsonl` lines → Opus subagents with `grading_rules_questions.md` (question set) or
`grading_rules_legacy.md` (legacy set), ~150 lines per subagent → append their output to `data/labels.jsonl`.
Only results never graded before need grades, so a repeat run is cheap.

## Files

| path | what |
|---|---|
| `chronicles_questions.py` | step 0: question-like site searches from the Chronicles export (archive-analytics) |
| `gold.py` | steps 1–4: collect, pool, render, todo; compare two runs |
| `rank.py` | ranking eval on a graded pool: qdrant/rrf/dense/reranker/rapid/rapid_dense/oracle → nDCG@10, P@10, MRR, success@3 |
| `legacy.py` | the 2021 human recall set (`data/search/*.recall.csv`) as a second query set: sample, expectations → uids, labels |
| `data/queries_legacy.json` | 100 legacy queries (he 34, ru 33, en 33) with their parsed human expectations (`expected`) |
| `grading_rules_legacy.md` | rules the grading subagents follow on the legacy set (shown bucket, MCP lookups for unsure cases) |
| `legacy_e2e_compare.py` | pool rankers vs e2e runs on the legacy set under one ideal |
| `grading_rules_questions.md` | rules the grading subagents follow on the question set |
| `data/labels_legacy_human.jsonl` | the human expectations as grade-2 labels (`human-2021`; 3 queries `claude-from-2021-text`) |
| `e2e.py` | end to end: rapid reasoning search through the API of any backend, grade what is shown, score |
| `mcp_eval.py` | public MCP tools (`search`, `gather` variants) over the gold queries, saved in the e2e format |
| `data/mcp_alternatives.json` | alternative wordings for `gather`, written as a client model would, without the grades |
| `rapid/main.go` | the rapid classifier (same prompt, schema, batches as the backend) over a pool; paid, ~$0.11 per run |
| `data/queries.json` | the query set (id, kind idea/exact, language, query, source) |
| `data/runs/<date>/manifest.json` | when, git commit, sources and their state (Qdrant points per collection), notes |
| `data/runs/<date>/raw/<source>/<query_id>.json` | step 1: raw ranked hits per source |
| `data/runs/<date>/pool.json` | step 2: union per query, deduplicated by (result_type, uid), with every source/rank/score/passage |
| `data/runs/<date>/pool.md` | step 3: readable view; grades or NEW |
| `data/runs/<date>/todo.jsonl` | step 4: candidates without a grade |
| `data/labels.jsonl` | grades, one line per (query_id, result_type, uid): `grade` 0/1/2, `grader`, `at`, optional `note`; last line wins |

Grades: **2** answers the question directly, **1** on topic but partial, **0** off topic.

## How the current set was built (2026-12-16)

1. **Queries** (`data/queries.json`, 40): Chronicles site searches 2025-10-01 … 2026-10-01, first page, no bots
   (`chronicles_questions.py` on `/Volumes/Data/archive-analytics-data/search-year`).
   - question-like = ≥4 words or a question word; minus autocomplete picks (`… > …`), minus Rabash article titles
     that read as questions, minus filters and fragments → 7.6k distinct free questions (~3% of searches);
   - hand-picked from a random sample per query language: 10 he, 10 ru, 10 en, 5 es (incl. some with no results
     in site search); plus 5 frequent Rabash titles as exact-search controls (`kind=exact`). Typos kept.
2. **Collect** (`gold.py collect`): per query, top 15 from each source:
   - `archive_chunks_v1`, `archive_chunks_v2`: bge-m3 embedding of the query, Qdrant `query/groups` by
     `unit_uid`, best passage per unit, **no language filter**;
   - `site_search`: `GET https://kabbalahmedia.info/backend/search?q=…&language=<query language>&page_no=1&page_size=15`
     (production regular search; excludes LIKUTIM; groups like `tweets_many` are expanded, same rank).
3. **Pool / render / todo** as above. Run `2026-12-16`: 1,318 candidates, 17–59 per query (median 35).
   v1 ∩ v2 ≈ 7 of 15 units; site search ∩ vector ≈ 0.8 — the sources are largely complementary.
4. **Grades**: all 1,318 candidates graded by Opus subagents (pilot of 5 queries, then depth 5, then the rest), meaning
   only, candidate language ignored; one correction by review (`grader=claude-review`). 328 grade-2 results; every
   query has at least one. Working files of the subagents are in `data/parts/`.
5. **Sources from now on**: Qdrant is one source (`archive_chunks_v2`, the default of `collect`); v1 differs only in
   data. Its candidates in run 2026-12-16 stay in the pool as extra known results (shown as `qdrant-v1`).

## Update

```bash
source ~/.archive-backend.env               # Qdrant / embedding keys; addresses come from config.toml [vector]
R=misc/search_gold/data/runs/$(date +%F)
python3 misc/search_gold/gold.py collect misc/search_gold/data/queries.json $R --note "what changed"
python3 misc/search_gold/gold.py pool   $R
python3 misc/search_gold/gold.py todo   $R     # only new candidates need grades
# grade todo.jsonl (rules: grading_rules_questions.md) → append lines to data/labels.jsonl
python3 misc/search_gold/gold.py render $R
python3 misc/search_gold/gold.py compare misc/search_gold/data/runs/2026-12-16 $R
```

`--sources` picks sources (e.g. only `archive_chunks_v2`), `--only` picks query ids, `--site` the backend of
`site_search` (default prod: pass a local or staging backend, or collect only `archive_chunks_v2`); re-running a source in a
run overwrites its raw files and updates its manifest entry.

## Ranking eval (run 2026-12-16)

```bash
source ~/.archive-backend.env
go run ./misc/search_gold/rapid misc/search_gold/data/runs/2026-12-16          # only if labels are missing (paid)
KMP_DUPLICATE_LIB_OK=TRUE python3 misc/search_gold/rank.py misc/search_gold/data/runs/2026-12-16
```

nDCG@10 / grade-2 share in the top 10, 40 queries: qdrant order 0.62 / 0.33; rrf(qdrant, es) 0.64 / 0.33;
dense (bge-m3 over title + passage) 0.77 / 0.45; reranker bge-v2-m3 0.75 / 0.40; rapid classifier with the backend
tie-breakers 0.74 / 0.42; **rapid label + dense inside a label 0.81 / 0.48**; oracle 1.00 / 0.67. The classifier puts
143 of 328 grade-2 results into `relevant` together with 378 grade-1 ones; inside a label the backend orders by
type/date/language, which is where it loses. Caveat: graders saw the same passages the dense/reranker scores use.

## End to end (e2e.py)

Runs the real rapid reasoning search (`/search/reasoning/start` → `/status` → `/result`) for gold queries against
any backend and scores **what the user sees** (the visible `results`, top 10) with the same grades. Outputs go to
`<run>/e2e/<name>/<query_id>.json` (in git); new grades go to `data/labels.jsonl` as usual.

```bash
R=misc/search_gold/data/runs/2026-12-16
IDS=che01,che02,che03,che04,che05,ct01

# 1. one run per backend / variant (--name is the column in the table; --deb only on a local server: adds cost)
python3 misc/search_gold/e2e.py run $R --name branch --base http://localhost:8080 --ids $IDS --deb
python3 misc/search_gold/e2e.py run $R --name master --base http://localhost:8080 --ids $IDS   # e.g. master built in a worktree
#    not production: the existing e2e/prod/ outputs were a one-off
#    already saved queries are skipped; --force re-runs them; for a repeat run use another name (branch-2)

# 2. shown results without a grade → <run>/e2e/todo.jsonl, with the unit's best Qdrant passage for the query
source ~/.archive-backend.env
python3 misc/search_gold/e2e.py todo $R          # --depth 10 by default

# 3. grade todo.jsonl (Opus subagents, grading_rules_questions.md or grading_rules_legacy.md) and append the lines to data/labels.jsonl

# 4. table: nDCG@10, share of grade 2 / grade ≥1 in the top 10, results shown, still ungraded, seconds
python3 misc/search_gold/e2e.py score $R
```

Notes:
- `score` compares only queries present in every `e2e/<name>/`; ungraded results count as 0, so grade first.
  The nDCG ideal is all grades known for the query (gold pool + e2e grades).
- Local branch vs master: build master in a worktree (`git worktree add <dir> origin/master`, copy `config.toml`,
  `go build`), run each server on :8080 in turn with the same local ES/MDB — the difference is then the code only.
  Prod differs in data too (local ES/MDB are a staging copy).
- Results vary between runs: compare several runs per variant before concluding. Grader-marked duplicates
  (the same quote in several LIKUTIM) each count as a good result (see docs/semantic-search-tool.md, duplicates).
- First comparison (2026-12-16, 15 he queries: che01–10 + ct01–05, two runs per variant, local ES/MDB):
  branch (semantic_search + semantic sort) nDCG@10 0.77 / 0.73, master 0.69 / 0.64; mean per-query gain +0.09
  (bootstrap 95% CI +0.02…+0.14), better on 13 of 15 queries, larger on exact titles (+0.13) than on questions
  (+0.06); run-to-run noise ±0.09 per query. Branch ~$0.008 / 26 s per search, master ~$0.011 / 29 s.
  One branch search failed (gather hit Claude max_tokens with effort high, scored 0).
  Check the logs for `semantic_search: vector query failed`: a missing collection/alias turns the tool into a soft
  no-op (the first branch run of that day was such a run).

## Public MCP tools (mcp_eval.py, 2026-12-21)

The tools external agents get (`archive-backend mcp`), scored like e2e: `mcp_eval.py` writes
`<run>/e2e/mcp-*/<query_id>.json`, then `e2e.py todo` / grading / `e2e.py score --names mcp-search,...`.

```bash
# local MCP with high limits (copy config.toml, add [mcp] gather-per-minute=10000, requests-per-minute=10000)
archive-backend mcp -c <config> --bind_address 127.0.0.1:8091
python3 misc/search_gold/mcp_eval.py misc/search_gold/data/runs/2026-12-16 --base http://127.0.0.1:8091/mcp
```

40 queries, local ES (staging copy) and Qdrant `archive_chunks_v2`, 343 new grades (Opus subagents, same rules;
compilations quoting a ct* article stay 1):

| variant | nDCG@10 | P2@10 | P1@10 | seconds |
|---|---|---|---|---|
| `search`, the query alone | 0.41 | 0.18 | 0.45 | 2 |
| `gather`, the query alone | **0.77** | **0.44** | 0.88 | 2 |
| `gather` + 3 alternative wordings | 0.74 | 0.39 | 0.89 | 6 |
| `gather` + alternatives, no semantic_search | 0.65 | 0.25 | 0.87 | 7 |

On the 15 he queries of the e2e comparison: `gather` 0.77, the branch's rapid reasoning search 0.77 / 0.72, master
0.69 / 0.64 — without a model on our side, in 2 s instead of 26. Alternatives helped on 10 queries and hurt on 19:
single-word synonyms (e.g. "greed") bring keyword matches off the topic (economy posts) whose highlights score as
close as semantic passages; they helped where a Hebrew term or an exact title is needed (che06, ces05, ct02). The
research prompt and the `gather` description now ask for the query alone first and alternatives only for such
cases. Not tried yet: ranking candidates found only by an alternative lower (wait for real MCP logs).


## Legacy human set (legacy.py, 2026-12-23)

The question set covers ~3% of site searches. The 2021 recall set (`data/search/<lang>.recall.csv`, used by
`archive-backend eval`) holds the rest: short, frequent, mostly navigational queries ("542", "שמעתי 30", "new life",
"פסח"), weighted by frequency, grouped in buckets, with up to five results people expected. It only lists positives,
so it is used here as anchors in a graded pool, not as the whole judgment.

```bash
source ~/.archive-backend.env
R=misc/search_gold/data/runs/2026-12-23-legacy
python3 misc/search_gold/legacy.py select           # round robin over buckets by weight, 34/33/33 per he/ru/en
python3 misc/search_gold/legacy.py verify           # every expected uid against the public API (prod: done once, re-use)
python3 misc/search_gold/gold.py collect misc/search_gold/data/queries_legacy.json $R
python3 misc/search_gold/legacy.py expected $R      # expectations as a pool source (human_2021)
python3 misc/search_gold/gold.py pool $R && python3 misc/search_gold/gold.py todo $R
# grade (Opus subagents, rules in grading_rules_legacy.md: the query's bucket is shown, candidates blind)
python3 misc/search_gold/legacy.py labels           # human expectations -> labels_legacy_human.jsonl
KMP_DUPLICATE_LIB_OK=TRUE python3 misc/search_gold/rank.py $R --rankers es,qdrant,rrf,dense,oracle
```

- Expectations: 174 for 100 queries, 147 resolved from URLs (source, unit, collection, `?source=` → source,
  `?topic=` → tag, site section → landing page), all still published; 26 were text or other sites, 5 of them resolved
  by hand. 152 labels. 23 queries have no expectation (graded by the model only).
- Pool: ES (prod site search) + Qdrant `archive_chunks_v2`, top 15 each, plus the expectations no source returned
  (`human_2021`, 53): they count in the nDCG ideal, no ranker gets them. `gold.py collect` now keeps grammar
  landing-page hits as `landing_pages:<name>`. 2,850 candidates, all graded (`opus-subagent-legacy`), 3 untitled
  collections re-graded after looking them up.
- The model against the people (blind): of 152 expectations the model gave 2 to 101, 1 to 40, 0 to 11. Almost all
  differences are 1 vs 2 on broad targets (holidays/library/conventions landing pages, a whole series for
  "series + topic", a volume of a book). Final labels: the human grade wins (51 lines `human-2021` after the model's).
- 13 queries have no grade-2 result among what the sources found (mostly English: sviva tova, "pdf", "italiano",
  "lc", "wondrous wisdom", a Russian blog radio version on laitman.ru): no right answer in the archive, MRR 0 for every
  ranker, oracle 0.87.

| ranker | nDCG@10 | P2@10 | P1@10 | MRR@10 | success@3 |
|---|---|---|---|---|---|
| es (site search) | **0.77** | 0.30 | 0.73 | **0.74** | **0.79** |
| qdrant | 0.24 | 0.07 | 0.37 | 0.12 | 0.17 |
| rrf(qdrant, es) | 0.60 | 0.23 | 0.58 | 0.61 | 0.76 |
| dense (title + passage) | 0.60 | 0.22 | 0.67 | 0.46 | 0.53 |
| oracle | 0.91 | 0.36 | 0.84 | 0.87 | 0.87 |

The reverse of the question set (dense 0.77, ES 0.41 there): on short and navigational queries the vector search and
dense re-ranking are weak (they return passages, not the named program, collection, source or section), and fusing
them with ES costs 0.17 nDCG. A ranker for both kinds needs to know the query kind, or to keep ES's grammar/intent
hits on top. English is the weakest language (ES 0.71, MRR 0.59).

### AI search and MCP on the legacy set (2026-12-24)

```bash
python3 e2e.py run $R --name prod --base <backend> --queries data/queries_legacy.json --max-wait 360   # was prod, once: do not repeat
python3 mcp_eval.py $R --base https://staging-archive.kabbalahmedia.info/mcp --variants mcp-search --queries data/queries_legacy.json --pause 0.6
python3 mcp_eval.py $R --base https://staging-archive.kabbalahmedia.info/mcp --variants mcp-gather --queries data/queries_legacy.json --pause 6.5
python3 e2e.py todo $R --queries data/queries_legacy.json     # 608 ungraded shown results, graded opus-subagent-legacy-e2e
python3 legacy_e2e_compare.py
```

The prod run was a one-off: from now on do not send eval queries to prod, use staging or a local server. Prod rapid
answered 95 of 100 (one process died on a dropped connection); median 304 s, 13 runs 960–1130 s: the runs hit the
five-minute run deadline (on 12-16 rapid took ~26 s), so the prod numbers may be of cut-short runs.
MCP on staging: search median 0.5 s, gather 1.4 s.

95 queries, one ideal for all (every graded result of the query, pool and e2e):

| | es | dense | oracle | prod rapid | mcp search | mcp gather |
|---|---|---|---|---|---|---|
| nDCG@10 | **0.74** | 0.58 | 0.88 | 0.66 | 0.67 | 0.61 |
| P2@10 | 0.29 | 0.21 | 0.35 | 0.23 | 0.24 | 0.21 |
| MRR@10 | **0.75** | 0.46 | 0.87 | 0.44 | 0.64 | 0.47 |
| success@3 | **0.79** | 0.53 | 0.87 | 0.53 | 0.69 | 0.56 |

On navigational queries the site search (ES with grammar/intent hits) is best; AI rapid finds as much (P2 ≈ ES)
but puts the named thing low (MRR 0.44): its sort is relevance label, then type/evidence/date, not "the named
collection/section first". gather (fusion with semantic) is below plain MCP search, as dense is below ES. English is
the weakest everywhere (prod MRR 0.32).
