package mcp

import (
	"strings"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// The knowledge of the archive and the search strategy are those of the site's AI search (search/LLM/
// archive_knowledge.go); the client's model runs them here, on the user's tokens. Those texts name parameters of the
// site's search tool; archiveParameterNote translates them.
const archiveParameterNote = `In these notes, "result_type sources" means search with result_types ["source"]; collection_id and source_id
are uids to pass to search as collection and sources.`

// DefaultInstructions are sent to clients on initialize: what the archive is and how to use its tools.
const DefaultInstructions = `Kabbalah Media archive (kabbalahmedia.info, Bnei Baruch): lessons, talks, TV programs, clips, conventions
and events of Dr. Michael Laitman; texts of Baal HaSulam, Rabash, the Ari, the Zohar and others; articles, blog posts
and tweets. Content is in many languages; Hebrew is the original language of most lessons and texts, with
translations (some machine-made) into Russian, English, Spanish and others.

How to search:
- gather starts research: it runs search and semantic_search for the query (and its alternative wordings, if
  given) at once, and returns one list without duplicates, ordered by closeness to the query. Judge its
  candidates yourself.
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

For a workshop lineup (one clip and one question for the ten), call workshop_lineup, then offer one clip and one
question that fit each other, both with links and the timing. Its questions were asked in real workshops: keep their
words; say so when you translate one or write your own.

When answering, cite the url of each item you use, so the user can open it on the site. Lecturers are given only
when known; do not infer them from titles or from the author of a studied text.
The research prompt of this server holds the full search strategy.

About the archive (` + archiveParameterNote + `)

` + llm.ArchiveDomainKnowledge

// ArchivePrompts are the prompts of the public archive server.
func ArchivePrompts() []Prompt {
	return []Prompt{
		{
			Name:        "research",
			Title:       "Research in the Kabbalah archive",
			Description: "Search the archive in depth for a question or topic, read the best lessons and texts, and answer with links.",
			Arguments: []PromptArgument{
				{Name: "question", Title: "Question or topic", Description: "What to find: a question, a topic, a quote, a program or a book.", Required: true},
				{Name: "language", Title: "Answer language", Description: "Language of the answer, e.g. en, he, ru. Default: the language of the question."},
			},
			Render: renderResearchPrompt,
		},
		{
			Name:        "study_lesson",
			Title:       "Study a lesson",
			Description: "Go through one lesson by its chapters: what is read, explained and asked, with links to the moments.",
			Arguments: []PromptArgument{
				{Name: "uid", Title: "Lesson uid or link", Description: "Content unit uid, or a kabbalahmedia.info link of the lesson.", Required: true},
				{Name: "focus", Title: "Focus", Description: "Optional: a question or topic to look for in the lesson."},
				{Name: "language", Title: "Answer language", Description: "Language of the answer. Default: the language of the user."},
			},
			Render: renderStudyLessonPrompt,
		},
	}
}

func answerLanguage(language string) string {
	if language == "" {
		return "Answer in the language of the question."
	}
	return "Answer in this language: " + language + ". Pass it as language to the tools too."
}

func renderResearchPrompt(args map[string]string) string {
	var b strings.Builder
	b.WriteString("Research this in the Kabbalah Media archive and answer with sources:\n\n")
	b.WriteString(args["question"])
	b.WriteString("\n\n" + answerLanguage(args["language"]) + "\n\n")
	b.WriteString(`Steps:
1. Work out what is asked: the type of content (lesson, program, source, article, convention), author, program,
   dates; the plausible readings of idioms and Kabbalah terms in their context.
2. Call gather with the user's request as query, first without alternative_queries; narrow with filters. Add
   alternative_queries only for what the query itself cannot find: the Hebrew term of a translated concept, the
   exact title of an article or a program, another reading of an ambiguous idiom. Single-word synonyms bring
   keyword matches off the topic. Use search or semantic_search afterwards for what gather missed (another
   filter, the next page, an exact phrase).
3. Judge each candidate by its title, highlights and passages:
` + llm.ArchiveRelevanceLabels + `- not_relevant: off topic; leave it out.
4. Read before answering: for a lesson, get_lesson_outline, then read_text of the chapter that answers, or
   find_in_text for where it is said; for a source or an article, find_in_text or read_text.
5. Answer: the most relevant items first, each with its url (the chapter or passage link when there is one), its
   date, and why it fits. Quote only text you read; mark quotes of speech recognition as approximate. Do not give
   the words of a lesson as those of the author of the text studied in it. If the archive holds nothing relevant,
   say so.

How to search well:
`)
	b.WriteString(llm.ArchiveSearchStrategy)
	b.WriteString("\nCommon kinds of queries:\n")
	b.WriteString(llm.ArchiveQueryTypes)
	b.WriteString("\n" + archiveParameterNote + "\n")
	return b.String()
}

func renderStudyLessonPrompt(args map[string]string) string {
	var b strings.Builder
	b.WriteString("Study this lesson of the Kabbalah Media archive: " + args["uid"] + "\n")
	b.WriteString("(If it is a link, its uid is the 8 characters after /cu/.)\n\n")
	b.WriteString(answerLanguage(args["language"]) + "\n\n")
	b.WriteString(`1. Call get_lesson_outline: the chapters (a source read aloud, commentary, questions and answers), their times,
   speakers, drawings, and earlier lessons it replays.
`)
	if focus := args["focus"]; focus != "" {
		b.WriteString("2. Find what the lesson says about: " + focus + "\n")
		b.WriteString(`   Pick the chapters whose titles or questions touch it, and use find_in_text for the words; read those chapters
   with read_text.
3. Answer with what is said there, quoting briefly, each point with the link to its moment (the chapter or match
   url). Say so if the lesson does not discuss it.
`)
	} else {
		b.WriteString(`2. Read the chapters with read_text, one chapter or a few at a time, following next.from_paragraph.
3. Give an overview by chapters: what is read, the main points of the explanation, each question and the gist of
   the answer, with the time link of each chapter.
`)
	}
	b.WriteString(`Without markup (no chapters), read the text in pages. The source read aloud is its author's words; the
explanation is the lecturer's (given in lecturers when known).
`)
	return b.String()
}
