# Grading rules: legacy query set (site searches, mostly short / navigational)

Archive: kabbalahmedia.info (Bnei Baruch): lessons, TV programs, clips, conventions/events, library sources (Baal
HaSulam, Rabash, the Zohar, ...), articles, blog posts, tweets, topics (tags), collections (program series, lesson
series, conventions), site sections (landing pages).

Each todo line is one search result candidate for a query: `query`, `query_language`, `bucket` (the query's intent
category, written by the site's search team, in Hebrew/English; use it to understand what the query is after),
`result_type` (units = a lesson/program episode/clip/article…, collections, sources = library text or book node,
tags = topic page, posts = blog post, tweets, landing_pages = a section of the site, e.g. meals, virtual_lessons,
conventions), `title`, `content_type`, `language`, `date`, `passages` (text the search matched, may be empty).

Grade what a user who typed this query on the site wanted:

- **2** — what the user most likely wanted. Navigational query (names a program, series, book, article, section,
  person, event): the named thing itself — its collection, source, topic page, landing page — or, if the query
  names one item (an episode number, an article number), that item. Topical query (a concept, a theme): a result
  centrally about it (the main source text on it, its topic page, a lesson/program/article whose subject it is).
- **1** — related but partial: one episode/part of the wanted series when the query names the whole series; a
  sibling item (wrong number, wrong part); a result that treats the topic but is not mainly about it; the right
  thing in a much less useful form.
- **0** — off topic, or it only shares a word with the query (e.g. "סעודות" matched by "three meals" in a Zohar
  passage when the user wants the site's meals section), or a different item with a similar name.

Judge meaning, not language: a result in another language than the query's is graded by its content (do not lower
it for language). Typos and transliterations in the query are normal (e.g. "sviva tova", "шамати").

If title and passage are not enough to decide (e.g. query "542" and an episode title without its number), you may
look the uid up with the arch-staging MCP tools (`get_units` for units; `search` with the uid's title); do this only
for uncertain cases, not for every line. If still unsure, choose the lower grade and say so in the note.

Output: one JSON line per todo line, same order, nothing else in the file:
{"query_id": "...", "result_type": "...", "uid": "...", "grade": 0|1|2, "grader": "opus-subagent-legacy", "at": "2026-12-23", "note": "short reason, English, <= 15 words"}
Every todo line must get exactly one output line (check the count at the end).
