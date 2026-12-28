package vectorindex

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/lib/pq"
	"golang.org/x/text/unicode/norm"
	"jaytaylor.com/html2text"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/mdb"
)

// Doc is one document to index: a public transcript file of a public unit (doc/docx, or a PDF where the unit has
// no doc/docx in that language), (FileUID empty until the segments name the media file) a unit archive-stt marked
// up from its sound only, or a blog post or tweet (Text set; UnitUID and FileUID are its doc id, "post:..." or
// "tweet:...", so semantic_search groups and access-checks it on its own).
type Doc struct {
	UnitUID        string
	FileUID        string
	Language       string
	ContentType    string
	Date           string // yyyy-MM-dd or ""
	Title          string
	CollectionUIDs []string
	Untranscribed  bool
	Format         string                 // "pdf": the text comes from pdf2text, not doc2text
	Text           string                 // blog posts and tweets: the text itself, from MDB
	Extra          map[string]interface{} // more payload: blog_id, wp_id, blog_name; twitter_id, twitter_username
}

// Blog posts and tweets are not content units; their doc ids say what they are.
const (
	BlogDocPrefix  = "post:"
	TweetDocPrefix = "tweet:"
)

// Scope narrows the corpus. Empty fields are not applied.
type Scope struct {
	UnitUIDs     []string
	Languages    []string
	ContentTypes []string
	Since        string // yyyy-MM-dd: units or files created since
	Limit        int
}

// excludedTypes are never indexed: no text of their own, or not part of the searchable archive.
var excludedTypes = []string{consts.CT_LELO_MIKUD, consts.CT_PUBLICATION, consts.CT_SONG, consts.CT_BOOK,
	consts.CT_BLOG_POST, consts.CT_UNKNOWN}

func typeIDs(names []string) []int64 {
	var ids []int64
	for _, n := range names {
		if ct, ok := mdb.CONTENT_TYPE_REGISTRY.ByName[n]; ok {
			ids = append(ids, ct.ID)
		}
	}
	return ids
}

// unitColumns: uid, type, film date, title in $lang (fallback he, en), public collections.
const unitColumns = `
    cu.uid, cu.type_id, COALESCE(substr(cu.properties->>'film_date', 1, 10), ''),
    COALESCE(NULLIF(i.name, ''), NULLIF(ihe.name, ''), NULLIF(ien.name, ''), ''),
    COALESCE((SELECT array_agg(c.uid ORDER BY c.uid) FROM collections_content_units ccu
              JOIN collections c ON c.id = ccu.collection_id
              WHERE ccu.content_unit_id = cu.id AND c.secure = 0 AND c.published IS TRUE), '{}')`

const unitJoins = `
    LEFT JOIN content_unit_i18n i ON i.content_unit_id = cu.id AND i.language = %s
    LEFT JOIN content_unit_i18n ihe ON ihe.content_unit_id = cu.id AND ihe.language = 'he'
    LEFT JOIN content_unit_i18n ien ON ien.content_unit_id = cu.id AND ien.language = 'en'`

func unitWhere(s Scope, args *[]interface{}) string {
	add := func(v interface{}) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}
	w := []string{"cu.secure = 0", "cu.published IS TRUE", "cu.type_id <> ALL(" + add(pq.Int64Array(typeIDs(excludedTypes))) + ")"}
	if len(s.UnitUIDs) > 0 {
		w = append(w, "cu.uid = ANY("+add(pq.StringArray(s.UnitUIDs))+")")
	}
	if len(s.ContentTypes) > 0 {
		w = append(w, "cu.type_id = ANY("+add(pq.Int64Array(typeIDs(s.ContentTypes)))+")")
	}
	return strings.Join(w, " AND ")
}

// Transcripts lists the public transcript files (doc/docx, as the Elasticsearch index takes them) of public units,
// newest first.
func Transcripts(ctx context.Context, db *sql.DB, s Scope) ([]Doc, error) {
	var args []interface{}
	where := unitWhere(s, &args)
	add := func(v interface{}) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	where += ` AND f.secure = 0 AND f.published IS TRUE AND f.removed_at IS NULL AND f.name ~ '\.docx?$'
    AND f.name NOT LIKE '%tzitutim.do%' AND f.name NOT LIKE '%quotation.do%' AND f.language NOT IN ('zz', 'xx')`
	if len(s.Languages) > 0 {
		where += " AND f.language = ANY(" + add(pq.StringArray(s.Languages)) + ")"
	}
	if s.Since != "" {
		p := add(s.Since)
		where += " AND (cu.created_at >= " + p + "::date OR f.created_at >= " + p + "::date)"
	}
	q := `SELECT DISTINCT ON (cu.id, f.language) f.uid, f.language,` + unitColumns + `
FROM files f JOIN content_units cu ON cu.id = f.content_unit_id` + fmt.Sprintf(unitJoins, "f.language") + `
WHERE ` + where + `
ORDER BY cu.id, f.language, f.created_at DESC`
	q = `SELECT * FROM (` + q + `) t ORDER BY 5 DESC, 3`
	if s.Limit > 0 {
		q += " LIMIT " + add(s.Limit)
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("transcripts: %w", err)
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var d Doc
		var typeID int64
		var cols pq.StringArray
		if err := rows.Scan(&d.FileUID, &d.Language, &d.UnitUID, &typeID, &d.Date, &d.Title, &cols); err != nil {
			return nil, err
		}
		d.ContentType, d.CollectionUIDs = typeName(typeID), cols
		out = append(out, d)
	}
	return out, rows.Err()
}

// Units is the public units among uids (archive-stt's lessons without a transcript), as docs in lang.
func Units(ctx context.Context, db *sql.DB, uids []string, lang string, s Scope) ([]Doc, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	s.UnitUIDs = intersect(uids, s.UnitUIDs)
	if len(s.UnitUIDs) == 0 {
		return nil, nil
	}
	args := []interface{}{lang}
	where := unitWhere(s, &args)
	if s.Since != "" {
		args = append(args, s.Since)
		where += fmt.Sprintf(" AND cu.created_at >= $%d::date", len(args))
	}
	q := `SELECT` + unitColumns + ` FROM content_units cu` + fmt.Sprintf(unitJoins, "$1") + ` WHERE ` + where +
		` ORDER BY 3 DESC, 1`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("units: %w", err)
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		d := Doc{Language: lang, Untranscribed: true}
		var typeID int64
		var cols pq.StringArray
		if err := rows.Scan(&d.UnitUID, &typeID, &d.Date, &d.Title, &cols); err != nil {
			return nil, err
		}
		d.ContentType, d.CollectionUIDs = typeName(typeID), cols
		out = append(out, d)
	}
	return out, rows.Err()
}

// PDFs lists the public PDF files of public units that have no doc/docx transcript in that language (those are
// indexed from the doc/docx), newest first: one per unit and language.
func PDFs(ctx context.Context, db *sql.DB, s Scope) ([]Doc, error) {
	var args []interface{}
	where := unitWhere(s, &args)
	add := func(v interface{}) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	where += ` AND f.secure = 0 AND f.published IS TRUE AND f.removed_at IS NULL AND f.name ~* '\.pdf$'
    AND f.language NOT IN ('zz', 'xx')
    AND NOT EXISTS (SELECT 1 FROM files d WHERE d.content_unit_id = cu.id AND d.language = f.language
        AND d.secure = 0 AND d.published IS TRUE AND d.removed_at IS NULL AND d.name ~ '\.docx?$')`
	if len(s.Languages) > 0 {
		where += " AND f.language = ANY(" + add(pq.StringArray(s.Languages)) + ")"
	}
	if s.Since != "" {
		p := add(s.Since)
		where += " AND (cu.created_at >= " + p + "::date OR f.created_at >= " + p + "::date)"
	}
	q := `SELECT DISTINCT ON (cu.id, f.language) f.uid, f.language,` + unitColumns + `
FROM files f JOIN content_units cu ON cu.id = f.content_unit_id` + fmt.Sprintf(unitJoins, "f.language") + `
WHERE ` + where + `
ORDER BY cu.id, f.language, f.created_at DESC`
	q = `SELECT * FROM (` + q + `) t ORDER BY 5 DESC, 3`
	if s.Limit > 0 {
		q += " LIMIT " + add(s.Limit)
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("pdfs: %w", err)
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		d := Doc{Format: "pdf"}
		var typeID int64
		var cols pq.StringArray
		if err := rows.Scan(&d.FileUID, &d.Language, &d.UnitUID, &typeID, &d.Date, &d.Title, &cols); err != nil {
			return nil, err
		}
		d.ContentType, d.CollectionUIDs = typeName(typeID), cols
		out = append(out, d)
	}
	return out, rows.Err()
}

// blogLanguages and tweetLanguages are es/blog_index.go's and es/tweeter_index.go's: the language of a blog and
// of a Twitter account.
var (
	blogLanguages  = map[int64]string{1: consts.LANG_RUSSIAN, 2: consts.LANG_ENGLISH, 3: consts.LANG_SPANISH, 4: consts.LANG_HEBREW}
	tweetLanguages = map[int64]string{1: consts.LANG_RUSSIAN, 2: consts.LANG_HEBREW, 3: consts.LANG_ENGLISH, 4: consts.LANG_SPANISH}
)

// wanted: the scope admits this kind (content type, language); blog posts and tweets have no units to pick by uid.
func (s Scope) wanted(contentType, lang string) bool {
	if len(s.UnitUIDs) > 0 || lang == "" {
		return false
	}
	if len(s.ContentTypes) > 0 && !containsFold(s.ContentTypes, contentType) {
		return false
	}
	return len(s.Languages) == 0 || containsFold(s.Languages, lang)
}

// BlogPosts lists the blog posts the site shows (not filtered, as the Elasticsearch index takes them), newest
// first, as text: the title, then the content without HTML.
func BlogPosts(ctx context.Context, db *sql.DB, s Scope) ([]Doc, error) {
	var args []interface{}
	where := "NOT p.filtered"
	if s.Since != "" {
		args = append(args, s.Since)
		where += fmt.Sprintf(" AND (p.posted_at >= $%[1]d::date OR p.created_at >= $%[1]d::date)", len(args))
	}
	q := `SELECT p.blog_id, p.wp_id, COALESCE(b.name, ''), p.title, p.content, p.posted_at
FROM blog_posts p LEFT JOIN blogs b ON b.id = p.blog_id WHERE ` + where + ` ORDER BY p.posted_at DESC, p.id`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("blog posts: %w", err)
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var blogID, wpID int64
		var blogName, title, content string
		var posted time.Time
		if err := rows.Scan(&blogID, &wpID, &blogName, &title, &content, &posted); err != nil {
			return nil, err
		}
		lang := blogLanguages[blogID]
		if !s.wanted(consts.CT_BLOG_POST, lang) {
			continue
		}
		title = strings.TrimSpace(html.UnescapeString(title))
		body, err := html2text.FromString(content, html2text.Options{OmitLinks: true})
		if err != nil {
			body = content
		}
		text := cleanPostText(title + "\n" + html.UnescapeString(body))
		id := fmt.Sprintf("%s%d-%d", BlogDocPrefix, blogID, wpID)
		out = append(out, Doc{UnitUID: id, FileUID: id, Language: lang, ContentType: consts.CT_BLOG_POST,
			Date: posted.UTC().Format("2006-01-02"), Title: title, Text: text,
			Extra: map[string]interface{}{"blog_id": blogID, "wp_id": wpID, "blog_name": blogName}})
		if s.Limit > 0 && len(out) >= s.Limit {
			break
		}
	}
	return out, rows.Err()
}

var (
	postLink     = regexp.MustCompile(`\(\s*https?://[^)\s]*\s*\)|https?://\S+`)
	postSpaces   = regexp.MustCompile(`[ \t]+`)
	postEmphasis = strings.NewReplacer("*", "")
)

// cleanPostText is a blog post's or tweet's text for embedding: without links (html2text keeps image links as
// "( https://... )" even with OmitLinks) and its *emphasis* marks, NFKC-normalized (tweets write in "bold" math
// letters, which the embedding model does not read as words).
func cleanPostText(text string) string {
	text = norm.NFKC.String(postEmphasis.Replace(postLink.ReplaceAllString(text, "")))
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(postSpaces.ReplaceAllString(l, " "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// Tweets lists all tweets (as the Elasticsearch index takes them), newest first; links are cut from the text.
func Tweets(ctx context.Context, db *sql.DB, s Scope) ([]Doc, error) {
	var args []interface{}
	where := "TRUE"
	if s.Since != "" {
		args = append(args, s.Since)
		where = fmt.Sprintf("(t.tweet_at >= $%[1]d::date OR t.created_at >= $%[1]d::date)", len(args))
	}
	q := `SELECT t.user_id, t.twitter_id, COALESCE(u.username, ''), t.full_text, t.tweet_at
FROM twitter_tweets t LEFT JOIN twitter_users u ON u.id = t.user_id WHERE ` + where + ` ORDER BY t.tweet_at DESC, t.id`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("tweets: %w", err)
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var userID int64
		var twitterID, username, text string
		var at time.Time
		if err := rows.Scan(&userID, &twitterID, &username, &text, &at); err != nil {
			return nil, err
		}
		lang := tweetLanguages[userID]
		if !s.wanted(consts.SCT_TWEET, lang) {
			continue
		}
		text = cleanPostText(html.UnescapeString(text))
		if text == "" {
			continue
		}
		id := TweetDocPrefix + twitterID
		out = append(out, Doc{UnitUID: id, FileUID: id, Language: lang, ContentType: consts.SCT_TWEET,
			Date: at.UTC().Format("2006-01-02"), Text: text,
			Extra: map[string]interface{}{"twitter_id": twitterID, "twitter_username": username}})
		if s.Limit > 0 && len(out) >= s.Limit {
			break
		}
	}
	return out, rows.Err()
}

func containsFold(xs []string, x string) bool {
	for _, v := range xs {
		if strings.EqualFold(v, x) {
			return true
		}
	}
	return false
}

func typeName(id int64) string {
	if ct, ok := mdb.CONTENT_TYPE_REGISTRY.ByID[id]; ok {
		return ct.Name
	}
	return ""
}

// intersect is a ∩ b, or a when b is empty.
func intersect(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	var out []string
	for _, x := range a {
		if in[x] {
			out = append(out, x)
		}
	}
	return out
}
