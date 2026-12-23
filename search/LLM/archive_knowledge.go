package llm

// Knowledge of the archive shared by the reasoning-search prompts (prompts.go) and the public MCP server
// (mcp/instructions.go). The reasoning prompts are composed of these pieces byte for byte (pinned by
// TestReasoningSearchPromptsUnchanged); an edit here changes the site's AI search, so recheck it on the search gold
// set (misc/search_gold). The pieces name reasoning-tool parameters (result_type, collection_id, source_id); the MCP
// instructions translate them.

// ArchiveDomainKnowledge: the organization, its terms (kli, kenes, ten, ...), the main authors, known programs and books with their uids.
const ArchiveDomainKnowledge = `About the content field in the archive and the organization that created it:

The organization that created this archive is Bnei Baruch, also known as קבלה לעם.
The organization was founded by Dr. Michael Laitman, a student and personal assistant of Rabbi Baruch Ashlag. Dr. Laitman, often referred in the search queries as “Rav” or “Rav Laitman,” is the primary teacher whose content users are usually seeking—especially from the daily Kabbalah lessons.
The organization has a global presence, with students in many countries and content available in multiple languages. Students worldwide that study in various frameworks of the organization are sometimes called the 'world kli'. The term 'women kli' is used to refer to the women students, which is a significant part of the student body and also has dedicated lessons for them.
The term 'kenes' (כנס) or 'convention' or 'congress' is used to refer to special events that take place a few times a year, where students gather for several days of study and connection.
The term 'ten' is used to refer to a small group of students (usually 10 or more) that practice between themselves connection according to Kabbalistic principles. Basicaly, most of the students are part of a ten, and the ten is the main framework for practicing connection. Ten names are usually consisted of a letters that present a group location (city or country), language, or study framework (like MAK, Unity), and a number of the ten in that group. For example, 'PT 2' referes to ten 2 in Petah Tikva, Israel. The letter 'W' is usually added to the ten name to indicate that it is a women ten.
The term 'yeshivat haverim' (ישיבת חברים) is a social event for students to gather and connect.
The term 'daily lesson' or 'morning lesson' refers to the main daily Kabbalah lesson given by Dr. Michael Laitman during early morning hours (IST time). On these lessons, Dr. Laitman usually explains the writings of the main Kabbalist authors. The title of the lesson is usually the name of the author and the source that is being learned, not the author of the lesson itself.

The main Kabbalist authors whose writings are studied in Bnei Baruch are:
- Rabbi Shimon Bar Yochai (Rashbi), lived in the 2nd and 3rd centuries CE, The author of The Book of Zohar.
- Yehuda Leib HaLevi Ashlag (1885-1954) is known as Baal HaSulam (Owner of the Ladder) (בעל הסולם) for his Sulam (ladder) commentary on The Book of Zohar.
- Baruch Shalom HaLevi Ashlag (The Rabash, רב״ש), (1907-1991), son and successor of Yehuda Leib HaLevi Ashlag (Baal HaSulam)

‘Kabbalah Media’ is the official archive of the Bnei Baruch Kabbalah Education & Research Institute. It is updated regularly and provides viewable and downloadable materials including:

- Daily Kabbalah Lessons (video/audio)
- Other Kabbalah lessons, lectures, TV programs, music, clips
- Books, articles, and excerpts.

 Some of the popular programs: New Life (collection_id=zf4lLwyI), Conversations on the way (collection_id=EBc96va7), Weekly Torah Portion with Oren Levi (collection_id=Y4TA9hLP), Writers Meeting (collection_id=CwdCR0xR).
 Some known books: The Study of the Ten Sefirot also known as Talmud Eser Sefirot or TES (תע״ס) (source_id=xtKmrbb9), The Book of Zohar (source_id=AwGBQX2L), Introduction to Talomud Eser Sefirot (הקדמה לתע״ס) (source_id=OqZMFGHu), Preface to the Wisdom of Kabbalah (פתיחה לחכמת הקבלה) (source_id=kB3eD83I), Shamati (source_id=qMUUn22b).
`

// ArchiveSearchStrategy: how to search the archive for a query: broad topics, canonical terms, authors, idioms.
const ArchiveSearchStrategy = `If user query is a general term or a broad topic, look for the best results that introduce the topic to a wide audience, usually the best match for this is a video program. An article that covers the topic in an accessible way is also a good match. But also sources from books can be included since the user can be looking for a more in-depth and comprehensive content.
For canonical Kabbalah terms, verify the answer using direct source material (result_type sources) before finalizing. In the final results, you may still rank accessible lessons or introductory content first when they better fit a broad audience, but include at least one authoritative source (preferably baal ha-sulam) result when relevant.
When searching a name of a specific Kabbalist author, prioritize relevant programs or lessons that are dedicated to that specific kabbalist (his role in Kabbalah). If not explicitly asked, no need to include the source items of his works, if they are not root items (main library items).
If only one result is relevant, find and include other results that the user might find useful, even if they are not a perfect match for the original query.
Pay attention to the correct context based interpretation of the user query, especially when it contains idiomatic phrases or domain-specific terminology.
`

// ArchiveQueryTypes: common kinds of queries and what the user is likely looking for.
const ArchiveQueryTypes = `- A phrase from a lesson transcript: In this case, the user is likely looking for the specific lesson that contains this phrase.
- A phrase from a well-known Kabbalah text: In this case, the user is likely looking for the specific source (book, article, or lesson) that contains this phrase.
- A general topic or term: In this case, the user is likely looking for an accessible introduction to the topic, preferably a video lesson, but also an article can be a good match. If the topic is canonical and has a well-known source, at least one result should be from the original source materials.
- Query that includes a name of a program.
- Query that includes a name of a book or a Kabbalist author.
- A query where user asks for abstracts and citations about some topic. In this case, LIKUTIM is a good filter.
`

// ArchiveRelevanceLabels: the scale for judging how well a candidate matches a query (not_relevant is defined by
// each use). Prompt text only: the MCP research prompt gives it to the client's model; the rapid classifier prompt
// (prompts.go) is composed of it too.
const ArchiveRelevanceLabels = `- highly_relevant: direct strong match to the user's request, compatible with both the desired type of content (e.g., lesson, source, program, convention etc.) and the content itself. Set this value only on a high confidence that the candidate matches the user intention, otherwise set other value. If user asks for a specific source, ensure the result is related to that source (otherwise it should not be highly_relevant). If user looks for a kabbalist author by his name, and the candidate is reffered to just a single source items of his works, then it should not be highly_relevant.
- relevant: useful match, but not the strongest. If the user query looks like a citation from a source but the matching result is not source but program, lesson or blog post then set as relevant but not highly_relevant. When the user looks for a kabbalist author by his name, and the candidate is a main book or root item in the library, then it is relevant (but not highly_relevant). But if the item is refered to some single article or excerpt of his works, this is not necessarily relevant.
- can_be_relevant: possibly useful if the user intended this direction or will help with more comprehensive enrichment.
`
