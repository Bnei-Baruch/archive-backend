# Embedding probes

Which cut of the archive's texts finds best by meaning: the same sub-corpus is cut in several ways, each cut is
embedded (bge-m3) into its own Qdrant collection `probe_<variant>`, and every collection is scored on the 40
questions of the search gold set (`../search_gold`). The winning cut then moves into `vectorindex` (Go); the
experimental cuts stay here.

## Sub-corpus

`data/gold_units.txt`: the 1,361 content units graded for the 40 questions (`../search_gold/data/labels.jsonl`,
result type units). `data/distractor_units.txt`: 4,125 random public units of the same content types, three per
graded unit (MDB, `setseed(0.24)`), with a public text or audio file. Every document of these units in every
language goes in, as in the real index; blog posts and tweets do not (they are short: no cutting question).

Because the corpus is closed, an ungraded result is almost always a distractor, i.e. irrelevant: the scores need no
new grades. `ungraded10` (ungraded units in a top 10) watches that: it should stay near the share of distractors.
Absolute numbers are higher than on the full index (fewer competitors); compare variants with each other only.

## Data

Made on staging (it sees MDB, archive-stt and the assets; no GPU used), with a build of this branch:

```bash
archive-backend vector-index --dry-run --dump /probe/docs.jsonl --dump-docs --uids units.txt --progress /probe/none.tsv
archive-backend vector-index --dry-run --dump /probe/chunks.jsonl --uids units.txt --progress /probe/none2.tsv
```

`docs.jsonl`: each document uncut: `payload`, `paragraphs` (texts), `segments` (archive-stt markup, segments at
their largest: target 1000 / max 2000 words, with type, title, context, speakers, replay). `chunks.jsonl`: the
production chunks of the same documents (variant `base`). Both are large and stay out of git (`data/*.jsonl`).

## Running

On stt (the embedding service and the experimental Qdrant are there; standard library Python):

```bash
export EMBED_URL=http://127.0.0.1:8767/v1/embeddings EMBED_KEY=... QDRANT_URL=http://<stt>:6333 QDRANT_KEY=...
python3 probe.py build base            # one collection per variant, rebuilt from scratch
python3 probe.py eval base header seg_whole
python3 probe.py report
```

The GPU is shared with the production index: run builds when no full re-index is going on.

## Variants

| variant | what changes |
|---|---|
| `base` | the production chunks as they are indexed now |
| `base_py` | this script's port of the production cut (check: should score as `base`) |
| `header` | production cut, unit title + chapter title + context (question, passage read) above each chunk for the embedding |
| `seg_whole` | an archive-stt segment whole, never cut (only the service's token limit cuts it: the halves are averaged) |
| `small` | windows of 100/150 words inside segments (small-to-big: find by small, show the segment) |
| `w700`, `w1000` | larger windows inside segments, 500/700 and 700/1000 words |
| `ov_none` | production sizes, no overlap: windows end to end (production repeats ~19% of words: one paragraph) |
| `ov_half` | production sizes, each window overlaps half of the one before (paragraph-aligned) |

The service takes at most 1,024 tokens (`EMBEDDINGS_MAX_TOKENS`); an input over it is embedded in halves whose
vectors are averaged, so `seg_whole` and `w1000` are partly averages until the limit is raised (bge-m3 takes 8,192).

Next round, after the first: several levels in one collection (unit summary / segment / paragraph, combined at query
time), bge-m3 sparse + dense, questions generated per segment (doc2query), late chunking.

## Metrics

Per question, results grouped by unit (best chunk per unit), as `gold.py` collects Qdrant: nDCG@10 (gains 0/1/2,
`rank.py`'s formula, ideal over the graded units present in the corpus), recall@10 and @50 of units graded 1 or 2,
MRR of the first unit graded 2. `report` prints them overall and nDCG@10 by question language.

## Results

`results/<variant>.build.json` (points, mean words, time) and `results/<variant>.eval.json` (summary, by language,
per question with its top 10).
