# Vector index (`archive-backend vector-index`)

Builds the Qdrant collection that the `semantic_search` reasoning tool searches (see `semantic-search-tool.md`).
Code: `vectorindex/` and `cmd/vector_index.go`.

## Corpus

- **Transcripts**: every public transcript file (doc/docx, as the Elasticsearch index takes them: not `tzitutim` /
  `quotation`, not `zz`/`xx`) of a public unit (`secure = 0`, published, file not removed). One file per unit
  and language. Unit types without text of their own are skipped (`LELO_MIKUD`, `PUBLICATION`, `SONG`, `BOOK`,
  `BLOG_POST`, `UNKNOWN`). Sources, Kitei Makor, Likutim and articles are included, as in v1.
- **PDFs** where a unit has no doc/docx in that language (mostly SOURCE), the same public rules, through
  archive-unzip's `pdf2text` (pdftotext, OCR when that gives nothing usable); runs of spaces are folded.
  `--no-pdf` skips them; the command checks `pdf2text` on one file before it starts.
- **Blog posts** (`blog_posts`, not `filtered`, as Elasticsearch takes them) and **tweets** (`twitter_tweets`):
  their text is in MDB: title and content without HTML, links, `*` marks, NFKC-normalized (tweets use "bold"
  math letters). Language by blog / account, as in `es/blog_index.go` and `es/tweeter_index.go`. Their
  `unit_uid` = `file_uid` = `doc_id` is `post:<blog_id>-<wp_id>` (the MCP ids) or `tweet:<twitter_id>`; `content_type`
  `BLOG_POST` / `R_TWEET`; date `posted_at` / `tweet_at`; payload also `blog_id`, `wp_id`, `blog_name` or
  `twitter_id`, `twitter_username`. Their version in `--progress` is `text@<hash>`: an edited post is indexed
  again. `--no-blogs`, `--no-tweets` skip them.
- **Lessons heard only**: the units archive-stt marked up without a transcript (`GET /cus?lang=`), from their
  heard words. `file_uid` / `doc_id` is the media file's.

## Chunking

- **By meaning**: a doc in `--stt-languages` (default `he`) whose unit has archive-stt markup *on this very
  transcript* (`GET /cus/{uid}/segments`) is cut by its segments: chapters, one student's questions in a row,
  commentary on one reading, longer ones cut into windows (rules in archive-stt `TASK-segments.md`).
- **Paragraph windows**: everything else. The same rules: about `--target-words` (300); the whole document when
  it fits in `--max-words` (450); one paragraph of overlap where it fits; a paragraph over max cut by words; a
  short tail joined to the window before.
- A chunk the embedding service rejects as over 1024 tokens is cut in two and sent again.
- A lesson segment playing an earlier lesson (`replay`) for at least `--max-replay-share` (0.8) of its time is
  skipped: its text is that lesson's.
- **What is embedded**: the chunk with the unit's title, the chapter's title and its context (the question, the
  passage read; first 60 words) above it, as a reader sees them. The stored `text` stays the chunk alone; points
  embedded so carry `embed_header: true`. Blog posts (their text starts with the title) and tweets are embedded as
  they are. Chosen on the chunking probes (`misc/embedding_probes`): nDCG@10 0.658 against 0.624 for the text alone,
  best on English and Spanish questions; larger windows, small windows, no overlap and half overlap did not beat
  the sizes above. `--no-header` embeds the text alone (collections built before 2026-12-25). The progress file
  does not record this: a collection with the other choice needs a new collection and a new progress file.

## Payload

v1's fields, so `semantic_search` works unchanged: `unit_uid`, `file_uid`, `language`, `content_type`, `date`,
`title`, `collection_uids`, `chunk_no`, `p_start`, `p_end`, `text`, `embedding_model`. Also:

| Field | | |
|---|---|---|
| `doc_id` | keyword | the points of one document, replaced together |
| `format` | | `pdf` for PDFs |
| `chunking` | keyword | `segments` / `paragraphs` |
| `words` | | chunk size |
| `embed_header` | | `true`: embedded with the titles and context above the text (see Chunking) |
| `chapter_type` | keyword | segments: `reading` / `commentary` / `qa` / `other` |
| `speakers`, `speaker` | keyword / text | segments: roles (`rav`, `rabash`, `student`, …); `speaker` joined, for the tool |
| `segment_title`, `titles`, `context` | | the question(s); the reading a commentary or qa follows |
| `start`, `end`, `part`, `parts`, `rev`, `source`, `segment_no` | | seconds in the media; markup revision; `transcript` / `audio` |
| `annotation_kinds` | keyword | `clip`, `drawing`, … overlapping the segment (accepted only) |
| `clip_uids` | keyword | MDB clips cut from this part of the lesson |
| `annotations` | | `{id, kind, origin, start, end, share}` |
| `replay_of`, `replay_share` | keyword / | the earlier lessons played here |

Indexed: `doc_id`, `unit_uid`, `file_uid`, `language`, `content_type`, `collection_uids`, `date`, `chunking`,
`chapter_type`, `speakers`, `annotation_kinds`, `clip_uids`, `replay_of`.

## Running

```
archive-backend vector-index --dry-run --limit 200 --dump chunks.jsonl     # sizes, no services but MDB/doc2text
archive-backend vector-index --collection archive_chunks_v2                # everything; resumable
archive-backend vector-index --collection archive_chunks_v2 --since 2026-12-01
```

It checks first that archive-stt serves `/segments`: only archive-stt's own JSON 404 means "no markup"; any
other 404 (an older archive-stt) is an error, or every lesson heard only would be left out without a word.

Needs MDB, doc2text (`assets_service.url`), `[vector-index]` (or `[vector]`) embedding and Qdrant URLs and
keys, and optionally `archive-stt-url`. The collection is created on first write (cosine, on-disk vectors, int8
quantization in RAM, as v1). It refuses `[vector].collection` and what that alias points to: switch the alias
after an A/B.

`--progress` (default `vector-index-progress.tsv`) lists done documents with their version (`paragraphs` or
`segments@<rev>`). A re-run skips them, unless the markup changed: a doc whose segments have a new revision, or
that got markup since, is replaced (its old points deleted by `doc_id`). Run it again after archive-stt
re-segments lessons. Ctrl+C stops after the documents in progress.

Known gap: a lesson indexed from its heard words that later gets a transcript keeps both until its media-file
`doc_id` points are deleted.
