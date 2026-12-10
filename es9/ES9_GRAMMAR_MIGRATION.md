# ES9 Grammar / Intent Migration Design (G1–G4)

Companion to `ES9_SEARCH_MIGRATION.md`. Covers porting the grammar/intent search
path from ES6 to ES9 so `use-es9=true` no longer delegates to ES6.

## Guiding principle

Mirror the results migration: **minimal, API-level porting — do not rewrite the
~1.3k LOC of grammar logic.** Keep request-building (olivere) and all grammar
logic intact; change only the ES-client execution points and add index + compare
tooling. The response side is already engine-neutral (`fromOlivereResponses`
returns the shared `*SearchResult` types).

## Current state (why it still hits ES6)

Two independent reasons:

1. **Code**: the 3 grammar ES-touchpoints all use the ES6 olivere client `e.esc`:
   - `SuggestGrammarsV2`   — `search/grammar_v2_engine.go:34` (msearch), `:63` convert
   - `SearchGrammarsV2`    — `search/grammar_v2_engine.go:215` (msearch), `:246` convert
   - `filterSearch`        — `search/grammar_v2_engine.go:1114` (msearch), `:1130` convert
     (called by `SearchByFilterIntents`)

   `ES9Engine` embeds `*ESEngine`; these methods are promoted, so they run on ES6.
   Go has no virtual dispatch through embedding — inside a promoted `*ESEngine`
   method, `e.esc` is always the ES6 client.

2. **Data**: ES9 has **no grammar indices**. ES6 has `prod_grammars_{lang}_*`
   (`en`: ~18.9k percolator + 20.6k master + 20.6k likutim per language). ES9 has
   none, so even ported code would have nothing to query.

Live evidence: with `use-es9=true`, a search leaves ES6 `prod_grammars_*` /
`prod_results_*` counters climbing only via this delegated path.

---

## G1 — ES9 grammar indexer  *(prerequisite)*

Port `IndexGrammars` (`search/grammar_v2_index.go:151`) to ES9. The doc-building
logic (cross-iteration over variable values, percolator query construction at
`:235`–`:293`) is **reused verbatim** — it already serializes the percolator query
to JSON via `percolatorQuery.Source()`.

Changes (API-level only):
- Drop the ES6 mapping type: remove `.Type("grammars")` (`:187`, `:293`).
- `DeleteGrammarIndex` / `CreateGrammarIndex` → ES9 create with an ES9 grammar
  mapping via `es9/common` (reuse `ES9Manager.CreateIndexIfNotExists` + alias).
- olivere `BulkService` (`:162`, `:298`) → ES9 bulk (`esc9`). Grammar volume is
  small (~20k docs/lang), so a straight bulk loop suffices — the full
  producer/consumer `es9/indexing/pipeline.go` is optional, not required.

ES9 grammar mapping (new, under `es9/data/mappings/grammars/` or generated):
- Adapt `data/es/mappings/grammars/grammars-{lang}.json` to ES9: **typeless**,
  field `query` as `percolator`, `grammar_rule.rules_suggest` as `completion`,
  and the same language analyzers used by results (`es9/indexing/mappings.go`).

CLI: add `es9index --type grammars` (or `es9grammar-index`), mirroring
`cmd/index.go:136` (`MakeGrammarsV2`) + `:140` (`IndexGrammars`) but against `esc9`.

Serving alias: align the ES9 alias to `GrammarIndexNameForServing(language)`
(what the search side queries — `search/grammar_query.go:72`).

### Alignment with ES6 (hard requirement)

ES9 grammars must be a faithful copy of ES6 grammars, not a redesign — so the
G4 compare is apples-to-apples and search behaves identically. Match ES6 on:
- **Doc structure**: identical `GrammarRuleWithPercolatorQuery` shape
  (`Query` percolator source + `GrammarRule`: `HitType`, `Intent`, `Rules`,
  `RulesSuggest`, `Variables`, `Values`) — reuse the same Go structs.
- **Index/alias naming**: the ES9 serving alias resolves to the same
  `GrammarIndexNameForServing(language)` the search side already expects.
- **Field semantics**: `query`→percolator, `rules_suggest`→completion, and the
  same per-language analyzers (hunspell/ICU/stemmers) as ES6 grammars.
- **Content**: same grammar files (`MakeGrammarsV2`) × same variable values,
  filtered by the same `GrammarVariablesMatch(..., cache)` — so the ES9 index
  holds the same rules/percolators as ES6 for a given data snapshot.

The only intended differences are the ES6→ES9 API fixes (typeless mapping, ES9
client/bulk, percolator/completion mapping form).

### Refresh model — batch rebuild, incremental deferred

Grammars depend on **both** static files (grammar patterns, variables) **and**
MDB-derived data (source/program/convention/holiday variable values validated
against the cache). But ES6 never maintains them incrementally: there is **no
NATS/events integration** (confirmed — `events/` has zero grammar references);
the index is rebuilt whole via the dedicated `index grammars` command
(delete → create → bulk → alias swap, atomic).

ES9 mirrors this exactly: a full-rebuild command (`es9index --type grammars`),
run on the same cadence as the ES6 grammar rebuild (deploys / periodic / after
data changes). **Incremental grammar indexing is out of scope now** — it is not
a parity requirement (ES6 lacks it). If needed later, it can be added as a
follow-up (analogous to results task #8), without changing G1–G4.

Risks: percolator field mapping in ES9; completion suggester mapping; analyzer
parity with ES6 (hunspell/ICU).

---

## G2 — Port intent detection (executor injection, minimal change)

Rather than duplicating the 3 grammar methods as `*ES9Engine` overrides (as was
done for tweets/series), **inject the msearch executor** so the shared code routes
to the right client without touching the logic.

Add to `ESEngine` a field:
```go
// executes olivere search requests, returns shared results; default = ES6 impl
msearchExec func(ctx context.Context, reqs []*elastic.SearchRequest, indices []string, preference string) ([]*SearchResult, error)
```
- `NewESEngine` sets it to the ES6 impl: `e.esc.MultiSearch().Add(reqs...).Do()`
  → `fromOlivereResponses(...)` (the exact code already at the 3 sites; `indices`
  ignored — olivere derives them from each request's header).
- `NewES9Engine` overrides `inner.msearchExec` with an **ES9 executor**: for each
  request, `body := req.Body()` (exported, returns the serialized query JSON),
  pair it with `indices[i]`, build the NDJSON `{index, preference}\n{body}`, call
  the existing `es9Msearch` → returns `[]*SearchResult`.

Then change the 3 call sites to build a parallel `indices` slice next to the
requests (each is already inside a `for language := range query.LanguageOrder`
loop, so `GrammarIndexNameForServing(language)` is known at append time) and call
`e.msearchExec(ctx, requests, indices, preference)`, deleting the inline
`MultiSearch/Do/fromOlivereResponses` blocks. All olivere request-building
(grammar_query.go) stays untouched. **Percolator and completion suggester carry
automatically** because olivere serializes them via `Body()` to standard JSON
(`percolate`, `suggest`) that ES9 accepts — no manual query porting.

Why injection over overrides: keeps a single copy of the grammar logic, avoids
3 near-duplicate `*ES9Engine` methods, and sidesteps Go's no-dispatch-through-
embedding limitation.

Spike result (confirmed against olivere elastic.v6):
- `SearchRequest.Body() (string, error)` is **exported** and returns the full
  serialized body (calls `SearchSource.Source()` internally). ✅
- `SearchRequest.header()` is **unexported** and there is no `Indices()` getter —
  the index/preference cannot be read back from a request. Hence the executor
  takes `indices` + `preference` explicitly (the call sites already have both). ✅
- Still to confirm at G2 impl time: ES9 accepts the serialized `percolate` query
  and `completion` suggester bodies (very likely — both supported in ES9).

---

## G3 — SearchByFilterIntents on ES9  *(mostly falls out of G2)*

`filterSearch` (`:1114`) also goes through `MultiSearch`, so G2's executor change
routes it to ES9 with no extra code. Its requests come from
`NewFilteredResultsSearchRequest` → `NewResultsSearchRequests`
(`search/grammar_query.go:118`), i.e. the **results** search builder. Those target
`results_*`, which already exist in ES9.

Remaining task: confirm the olivere-built results requests serialize to bodies
equivalent to the native ES9 results bodies (`NewESResultsSearchBodies` in
`es_query.go`) — same filters/scoring. If they match, G3 is validation-only.

---

## G4 — Compare / validation tooling

Two complementary tools, modeled on the existing results tooling:

1. **Index compare** (`compare/` package, like `compare/content_units.go` driven by
   `cmd/compare.go`): compare `grammars_{lang}` between ES6 and ES9 — doc counts
   per language/intent and sampled `GrammarRuleWithPercolatorQuery` docs.

2. **Intent compare** (new `compare-grammar` cmd, modeled on
   `cmd/compare_search.go` + `search/search_compare.go`): for a query set (reuse
   the `data/search/*.recall.csv` recall lists), run intent detection on both
   engines and diff the **detected intents** (type, value, score) rather than full
   hits. This directly targets the grammar path, which full-search compare only
   exercises indirectly (via `intent-*` synthetic hits).

Success criteria: with `use-es9=true`, ES6 `prod_grammars_*` **and**
`prod_results_*` search counters stay flat during a search, and detected intents
match ES6 within tolerance across the recall set.

---

## Sequencing & effort

1. **G1** — mapping + indexer port + `es9index --type grammars`; run it, verify
   `grammars_{lang}` populated in ES9. *(medium)*
2. **G2** — `msearchExec` field + ES9 executor + 3 call-site edits. *(small)*
3. **G3** — verify results-request parity; likely validation-only. *(tiny)*
4. **G4** — index + intent compare commands; run against recall sets. *(medium)*
5. Flip: drop the ES6 grammar delegation once G4 passes.

Key risks: percolator/completion mappings + analyzer parity in ES9 (G1); olivere
`Source()` serialization carrying index+percolator cleanly (G2).
