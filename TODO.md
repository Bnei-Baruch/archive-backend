# TODO

## Semantic index (staging)

- [x] `archive_chunks_v3` (embedded with header) built on staging 2026-12-25 13:36–19:46 UTC (image `gh_60`):
      1,598,495 points, green; 28 docs failed on doc2text (23×404, 4×500, 1×503), 171 empty.
- [ ] PDFs (163, skipped with `--no-pdf`): raise `uwsgi_read_timeout` for `/assets/api` in the archive-docker nginx
      (default 60 s; scanned PDFs take ~10 min of OCR), then the same command without `--no-pdf` and with
      `--workers 1` (same progress file: done documents are skipped). Without the raised
      timeout OCR blocks both assets_api uwsgi workers and every `doc2text` gets 504.
- [ ] Re-run the failed documents of the run (not in the progress file): the same command again.
- [x] Staging MCP switched to the local vectordb `archive_chunks_v3` on 2026-12-27 (`.env` backup `.env.bak-2026-12-27`).
- [ ] Gold set on the full v3 index (`misc/search_gold`, staging only): confirm the header gain seen on the probes.
- [ ] Remove the old volumes `archive-docker_qdrant_data` / `_snapshots` (1.3 GB) — needs the user's OK.
- [ ] Snapshot of the old v2 (`vectordb_snapshots`, 11.8 GB): delete once v3 is confirmed.
- [ ] archive-unzip PR #37 (cached `.doc` without `.docx`, pdf2text encodings): review/merge by its owners, then prod.
      Staging runs the branch (`gh_11`); its CI also moved the `assets_api:latest` tag.
- [ ] `vector-index`'s PDF probe exits on a 504 (slow OCR) as if pdf2text were missing: treat a timeout as slow,
      not absent.

## Embedding probes (`misc/embedding_probes`)

- [ ] Grade the 269 ungraded (query, unit) pairs of round 1 (gold set rules): the gold pool came from base-like
      chunks, so other variants are under-scored; re-score sizes and overlap after.
- [ ] Round 2: header variants (title only / with context / context length), multi-level (unit summary / segment /
      paragraph), bge-m3 sparse + dense, doc2query, late chunking.
- [ ] `seg_whole` / long windows again after raising the embedding service limit (`EMBEDDINGS_MAX_TOKENS` 1024 → 8192).
- [ ] Do tweets clutter `semantic_search` results? Check on the gold set; maybe exclude them by default.
- [ ] Optional `is_original` payload (original vs translation, `set_payload` from MDB, no re-embedding) and a boost
      or filter in `semantic_search`; count chunks whose script does not match their `language`.
