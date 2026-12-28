# Next steps

## Languages and media (2026-12-22)

- **Embedding quality**: check and improve the embeddings' quality, especially for Hebrew.
- **Qdrant across languages**: decide when `semantic_search` should search in other languages than the query's,
  and how to show a passage found in another language.
- **Results in another language** (in general, not only Qdrant): how to show what was found in a language other
  than the user's.
- **Clip links for media**: a tool that returns a link to a clip (a part of a lesson's video/audio).
- **Embedded media in LLM clients**: find out whether web and app LLM clients can show embedded HTML, and how
  to show audio, video and PDF there. Research: `docs/mcp-media.md` (MCP Apps, kmedia `?embed=1` player).

## MCP server: limits and logging

- **`read_text` volume limits**: `read_text` is unlimited for now, which allows downloading the whole library.
  Decide on per-document / per-IP volume limits after watching real usage.
- **Query logging**: decide whether query text is logged (search analytics vs privacy).

## MCP server: texts and lesson markup

- Outline and times in other languages: when archive-stt markup has translations.
- Blog posts in `read_text`.
- Sources: `doc2html` everywhere (headings, page-matching offsets) or `doc2text`.
