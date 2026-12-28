# Grading rules: question set (`data/queries.json`)

The rules the grading subagents (Opus) followed for run 2026-12-16 and for the e2e and MCP grades on these queries.
For the legacy set (short, navigational queries) see `grading_rules_legacy.md`.

Archive: kabbalahmedia.info (Bnei Baruch): lessons of Rav Michael Laitman, Baal HaSulam and Rabash texts, blog
posts, articles, clips.

Each todo line is one candidate for a query: `query_id`, `query` (a real user search), `result_type`, `uid`, `title`,
`content_type`, `language`, `date`, `passages` (text the search engines matched; may be empty).

Grade how well the candidate serves the person who typed the query, judging by title, metadata and passages:

- **2** — answers the question directly: the candidate is substantially about exactly what was asked.
- **1** — on topic but partial: related subject, touches the question, a general text where the answer is only
  implied, or the right topic from a different angle.
- **0** — off topic: shares words or a loose association only, or a different question.

Rules:

- Judge meaning only; ignore the candidate's language (a Hebrew passage for a Russian query can still be 2).
- Query ids starting with `ct` are exact titles of Rabash articles. For them: 2 = that article itself or a
  lesson/text specifically on that article; 1 = discusses the same idea without being that article (including topic
  lessons or compilations that only quote an excerpt from it); 0 = otherwise.
- No passages: judge from title and metadata and be conservative (no 2 unless the title itself clearly matches).
- Grade each candidate independently; several 2s per query are fine. If two candidates carry the same text (a lesson
  and its re-publication), grade each on its own and write "duplicate of <uid>" in the note.
- Uncertain cases may be looked up with the staging MCP tools (`get_units`, `search`); never production.

Output: one JSON line per todo line, same order, nothing else in the file; then append the file to
`data/labels.jsonl` (last line wins for a key):

```json
{"query_id": "...", "result_type": "...", "uid": "...", "grade": 0, "grader": "opus-subagent", "at": "YYYY-MM-DD", "note": "<= 15 words, English, why"}
```

Check at the end that every (query_id, result_type, uid) of the todo file has exactly one line.
