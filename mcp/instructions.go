package mcp

// DefaultInstructions are sent to clients on initialize: what the archive is and how to use its tools.
const DefaultInstructions = `Kabbalah Media archive (kabbalahmedia.info, Bnei Baruch): lessons, talks, TV programs, clips, conventions
and events of Dr. Michael Laitman; texts of Baal HaSulam, Rabash, the Ari, the Zohar and others; articles, blog posts
and tweets. Content is in many languages; Hebrew is the original language of most lessons and texts, with
translations (some machine-made) into Russian, English, Spanish and others.

How to search:
- search is lexical. Try several wordings, synonyms, singular and plural, and the Hebrew term next to a translation.
  Use exact_phrase for quotes. Filter by content_types, dates, sources, collections, persons, or topics to narrow.
- Results have a type (content_unit, source, collection, tag, blog_post, tweet) and a uid. Use uids of collections,
  sources and tags as filters of the next search; use get_units for the details of content units.
- A daily lesson is a collection of lesson parts (LESSON_PART); conventions and holidays are collections too.
- Persons filter: abcdefgh is Dr. Michael Laitman, KxApZ4pI is Rabash (original recordings).
- Pass language to get titles and links in the user's language; it also ranks content in that language first.
- semantic_search (when offered) finds passages by meaning, across languages and paraphrases.

How to read:
- get_lesson_outline shows what a lesson holds: chapters (reading, commentary, questions), times, speakers, drawings.
- read_text reads a lesson transcript, a source or an article in pages; read one chapter or time range of a long
  lesson rather than all of it. find_in_text finds where words are said or written in one text.
- text_source speech_recognition means automatic recognition: quote it with care.

When answering, cite the url of each item you use, so the user can open it on the site. Lecturers are given only
when known; do not infer them from titles or from the author of a studied text.`
