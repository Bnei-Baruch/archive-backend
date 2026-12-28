package tools

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/lib/pq"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

// Batched MDB lookups for the public archive tools (search, get_units). Every query keeps the public/published
// checks: a unit or collection that is not public is absent from the result, and callers drop it.

type archiveUnitMeta struct {
	ID               int64
	UID              string
	ContentType      string
	Title            string
	Description      string
	FilmDate         string
	OriginalLanguage string
	Duration         float64
}

type archiveCollectionMeta struct {
	ID          int64
	UID         string
	ContentType string
	Title       string
	FilmDate    string
	StartDate   string
	EndDate     string
}

type archiveNamedRef struct {
	UID   string
	Title string
}

type archiveFileMeta struct {
	UID      string
	Name     string
	Type     string
	Language string
	MimeType string
	Size     int64
	Duration float64
}

type archiveBlogPostKey struct {
	BlogID int64
	WPID   int64
}

type archiveBlogPostMeta struct {
	BlogID   int64
	WPID     int64
	BlogName string
	Title    string
	Content  string
	PostedAt string
}

type archiveTweetMeta struct {
	TwitterID string
	UserID    int64
	Username  string
	Text      string
	TweetAt   string
}

// i18nName selects a localized column with the requested language, then English, then Hebrew.
func i18nName(table, idColumn, column, idExpr, languageParam string) string {
	return fmt.Sprintf(`COALESCE(
	(SELECT NULLIF(BTRIM(%[3]s), '') FROM %[1]s WHERE %[2]s = %[4]s AND language = %[5]s),
	(SELECT NULLIF(BTRIM(%[3]s), '') FROM %[1]s WHERE %[2]s = %[4]s AND language = 'en'),
	(SELECT NULLIF(BTRIM(%[3]s), '') FROM %[1]s WHERE %[2]s = %[4]s AND language = 'he'),
	'')`, table, idColumn, column, idExpr, languageParam)
}

func loadArchiveUnits(ctx context.Context, db *sql.DB, uids []string, language string) (map[string]archiveUnitMeta, error) {
	ret := map[string]archiveUnitMeta{}
	if len(uids) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT cu.id, cu.uid, COALESCE(ct.name, ''),
	`+i18nName("content_unit_i18n", "content_unit_id", "name", "cu.id", "$2")+`,
	`+i18nName("content_unit_i18n", "content_unit_id", "description", "cu.id", "$2")+`,
	COALESCE(cu.properties->>'film_date', ''),
	COALESCE(cu.properties->>'original_language', ''),
	COALESCE(NULLIF(cu.properties->>'duration', ''), '0')::double precision
FROM content_units cu
LEFT JOIN content_types ct ON ct.id = cu.type_id
WHERE cu.uid = ANY($1) AND cu.secure = $3 AND cu.published IS TRUE`, pq.Array(uids), language, consts.SEC_PUBLIC)
	if err != nil {
		return nil, fmt.Errorf("content units lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m archiveUnitMeta
		if err := rows.Scan(&m.ID, &m.UID, &m.ContentType, &m.Title, &m.Description, &m.FilmDate, &m.OriginalLanguage, &m.Duration); err != nil {
			return nil, fmt.Errorf("content units scan failed: %w", err)
		}
		ret[m.UID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("content units rows failed: %w", err)
	}
	return ret, nil
}

const archiveCollectionColumns = `c.id, c.uid, COALESCE(ct.name, ''), %s,
	COALESCE(c.properties->>'film_date', ''),
	COALESCE(c.properties->>'start_date', ''),
	COALESCE(c.properties->>'end_date', '')`

func scanArchiveCollection(rows *sql.Rows, extra ...interface{}) (archiveCollectionMeta, error) {
	var m archiveCollectionMeta
	dest := append(extra, &m.ID, &m.UID, &m.ContentType, &m.Title, &m.FilmDate, &m.StartDate, &m.EndDate)
	err := rows.Scan(dest...)
	return m, err
}

// loadArchiveUnitCollections returns the public collections of each unit (by unit id), in collection order.
func loadArchiveUnitCollections(ctx context.Context, db *sql.DB, unitIDs []int64, language string) (map[int64][]archiveCollectionMeta, error) {
	ret := map[int64][]archiveCollectionMeta{}
	if len(unitIDs) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT ccu.content_unit_id, `+fmt.Sprintf(archiveCollectionColumns, i18nName("collection_i18n", "collection_id", "name", "c.id", "$2"))+`
FROM collections_content_units ccu
JOIN collections c ON c.id = ccu.collection_id
LEFT JOIN content_types ct ON ct.id = c.type_id
WHERE ccu.content_unit_id = ANY($1) AND c.secure = $3 AND c.published IS TRUE
ORDER BY ccu.content_unit_id, c.id`, pq.Array(unitIDs), language, consts.SEC_PUBLIC)
	if err != nil {
		return nil, fmt.Errorf("unit collections lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var unitID int64
		m, err := scanArchiveCollection(rows, &unitID)
		if err != nil {
			return nil, fmt.Errorf("unit collections scan failed: %w", err)
		}
		ret[unitID] = append(ret[unitID], m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unit collections rows failed: %w", err)
	}
	return ret, nil
}

func loadArchiveCollections(ctx context.Context, db *sql.DB, uids []string, language string) (map[string]archiveCollectionMeta, error) {
	ret := map[string]archiveCollectionMeta{}
	if len(uids) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT `+fmt.Sprintf(archiveCollectionColumns, i18nName("collection_i18n", "collection_id", "name", "c.id", "$2"))+`
FROM collections c
LEFT JOIN content_types ct ON ct.id = c.type_id
WHERE c.uid = ANY($1) AND c.secure = $3 AND c.published IS TRUE`, pq.Array(uids), language, consts.SEC_PUBLIC)
	if err != nil {
		return nil, fmt.Errorf("collections lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanArchiveCollection(rows)
		if err != nil {
			return nil, fmt.Errorf("collections scan failed: %w", err)
		}
		ret[m.UID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("collections rows failed: %w", err)
	}
	return ret, nil
}

func loadArchiveUnitSources(ctx context.Context, db *sql.DB, unitIDs []int64, language string) (map[int64][]archiveNamedRef, error) {
	return loadArchiveUnitRefs(ctx, db, `
SELECT cus.content_unit_id, s.uid, `+i18nName("source_i18n", "source_id", "name", "s.id", "$2")+`
FROM content_units_sources cus
JOIN sources s ON s.id = cus.source_id
WHERE cus.content_unit_id = ANY($1)
ORDER BY cus.content_unit_id, s.id`, unitIDs, language, "unit sources")
}

func loadArchiveUnitTags(ctx context.Context, db *sql.DB, unitIDs []int64, language string) (map[int64][]archiveNamedRef, error) {
	return loadArchiveUnitRefs(ctx, db, `
SELECT cut.content_unit_id, t.uid, `+i18nName("tag_i18n", "tag_id", "label", "t.id", "$2")+`
FROM content_units_tags cut
JOIN tags t ON t.id = cut.tag_id
WHERE cut.content_unit_id = ANY($1)
ORDER BY cut.content_unit_id, t.id`, unitIDs, language, "unit tags")
}

func loadArchiveUnitRefs(ctx context.Context, db *sql.DB, query string, unitIDs []int64, language string, what string) (map[int64][]archiveNamedRef, error) {
	ret := map[int64][]archiveNamedRef{}
	if len(unitIDs) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, query, pq.Array(unitIDs), language)
	if err != nil {
		return nil, fmt.Errorf("%s lookup failed: %w", what, err)
	}
	defer rows.Close()
	for rows.Next() {
		var unitID int64
		var ref archiveNamedRef
		if err := rows.Scan(&unitID, &ref.UID, &ref.Title); err != nil {
			return nil, fmt.Errorf("%s scan failed: %w", what, err)
		}
		ret[unitID] = append(ret[unitID], ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s rows failed: %w", what, err)
	}
	return ret, nil
}

// archivePublicFileTypes are the file types worth linking; images and banners are not.
var archivePublicFileTypes = []string{"video", "audio", "text", "subtitles", "sheet", "presentation"}

// loadArchiveUnitFiles returns the public files of each unit (by unit id). languages, when not empty, keeps only
// files in those languages.
func loadArchiveUnitFiles(ctx context.Context, db *sql.DB, unitIDs []int64, languages []string) (map[int64][]archiveFileMeta, error) {
	ret := map[int64][]archiveFileMeta{}
	if len(unitIDs) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT f.content_unit_id, f.uid, f.name, f.type, COALESCE(f.language, ''), COALESCE(f.mime_type, ''), f.size,
	COALESCE(NULLIF(f.properties->>'duration', ''), '0')::double precision
FROM files f
WHERE f.content_unit_id = ANY($1) AND f.secure = $2 AND f.published IS TRUE AND f.removed_at IS NULL
	AND f.type = ANY($3) AND (cardinality($4::text[]) = 0 OR f.language = ANY($4))
ORDER BY f.content_unit_id, f.language, f.type, f.id`, pq.Array(unitIDs), consts.SEC_PUBLIC, pq.Array(archivePublicFileTypes), pq.Array(languages))
	if err != nil {
		return nil, fmt.Errorf("unit files lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var unitID int64
		var f archiveFileMeta
		if err := rows.Scan(&unitID, &f.UID, &f.Name, &f.Type, &f.Language, &f.MimeType, &f.Size, &f.Duration); err != nil {
			return nil, fmt.Errorf("unit files scan failed: %w", err)
		}
		f.Language = strings.TrimSpace(f.Language)
		ret[unitID] = append(ret[unitID], f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unit files rows failed: %w", err)
	}
	return ret, nil
}

// loadArchiveUnitLanguages returns, per unit id, the languages of its public text files and of its media files.
func loadArchiveUnitLanguages(ctx context.Context, db *sql.DB, unitIDs []int64) (text map[int64][]string, media map[int64][]string, err error) {
	text, media = map[int64][]string{}, map[int64][]string{}
	if len(unitIDs) == 0 {
		return text, media, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT f.content_unit_id, f.type, f.language
FROM files f
WHERE f.content_unit_id = ANY($1) AND f.secure = $2 AND f.published IS TRUE AND f.removed_at IS NULL
	AND f.type IN ('text', 'audio', 'video') AND COALESCE(f.language, '') <> ''
ORDER BY f.content_unit_id, f.type, f.language`, pq.Array(unitIDs), consts.SEC_PUBLIC)
	if err != nil {
		return nil, nil, fmt.Errorf("unit languages lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var unitID int64
		var fileType, language string
		if err := rows.Scan(&unitID, &fileType, &language); err != nil {
			return nil, nil, fmt.Errorf("unit languages scan failed: %w", err)
		}
		language = strings.TrimSpace(language)
		if fileType == "text" {
			text[unitID] = appendUniqueStrings(text[unitID], language)
		} else {
			media[unitID] = appendUniqueStrings(media[unitID], language)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("unit languages rows failed: %w", err)
	}
	return text, media, nil
}

// parseArchiveBlogPostID parses an Elasticsearch blog post id "{blog_id}-{wp_id}".
func parseArchiveBlogPostID(id string) (archiveBlogPostKey, bool) {
	parts := strings.SplitN(strings.TrimSpace(id), "-", 2)
	if len(parts) != 2 {
		return archiveBlogPostKey{}, false
	}
	blogID, err1 := strconv.ParseInt(parts[0], 10, 64)
	wpID, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || blogID <= 0 || wpID <= 0 {
		return archiveBlogPostKey{}, false
	}
	return archiveBlogPostKey{BlogID: blogID, WPID: wpID}, true
}

// loadArchiveBlogPosts returns visible (not filtered) blog posts by key. withContent loads the full HTML content.
func loadArchiveBlogPosts(ctx context.Context, db *sql.DB, keys []archiveBlogPostKey, withContent bool) (map[archiveBlogPostKey]archiveBlogPostMeta, error) {
	ret := map[archiveBlogPostKey]archiveBlogPostMeta{}
	if len(keys) == 0 {
		return ret, nil
	}
	blogIDs := make([]int64, len(keys))
	wpIDs := make([]int64, len(keys))
	for i, key := range keys {
		blogIDs[i], wpIDs[i] = key.BlogID, key.WPID
	}
	content := "''"
	if withContent {
		content = "p.content"
	}
	rows, err := db.QueryContext(ctx, `
SELECT p.blog_id, p.wp_id, b.name, p.title, `+content+`, to_char(p.posted_at, 'YYYY-MM-DD')
FROM blog_posts p
JOIN blogs b ON b.id = p.blog_id
JOIN unnest($1::bigint[], $2::bigint[]) AS k(blog_id, wp_id) ON k.blog_id = p.blog_id AND k.wp_id = p.wp_id
WHERE p.filtered IS FALSE`, pq.Array(blogIDs), pq.Array(wpIDs))
	if err != nil {
		return nil, fmt.Errorf("blog posts lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m archiveBlogPostMeta
		if err := rows.Scan(&m.BlogID, &m.WPID, &m.BlogName, &m.Title, &m.Content, &m.PostedAt); err != nil {
			return nil, fmt.Errorf("blog posts scan failed: %w", err)
		}
		ret[archiveBlogPostKey{BlogID: m.BlogID, WPID: m.WPID}] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("blog posts rows failed: %w", err)
	}
	return ret, nil
}

func loadArchiveTweets(ctx context.Context, db *sql.DB, twitterIDs []string) (map[string]archiveTweetMeta, error) {
	ret := map[string]archiveTweetMeta{}
	if len(twitterIDs) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT t.twitter_id, t.user_id, u.username, t.full_text, to_char(t.tweet_at, 'YYYY-MM-DD')
FROM twitter_tweets t
JOIN twitter_users u ON u.id = t.user_id
WHERE t.twitter_id = ANY($1)`, pq.Array(twitterIDs))
	if err != nil {
		return nil, fmt.Errorf("tweets lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m archiveTweetMeta
		if err := rows.Scan(&m.TwitterID, &m.UserID, &m.Username, &m.Text, &m.TweetAt); err != nil {
			return nil, fmt.Errorf("tweets scan failed: %w", err)
		}
		ret[m.TwitterID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tweets rows failed: %w", err)
	}
	return ret, nil
}

// blogLanguage is the language of a blog's posts (as in api/reasoning_search_metadata.go).
func blogLanguage(blogName string) string {
	switch strings.TrimSpace(blogName) {
	case "laitman-ru":
		return consts.LANG_RUSSIAN
	case "laitman-es":
		return consts.LANG_SPANISH
	case "laitman-co-il":
		return consts.LANG_HEBREW
	case "laitman-com":
		return consts.LANG_ENGLISH
	}
	return ""
}

// tweetLanguage is the language of a Twitter account's tweets (as in es/tweeter_index.go).
func tweetLanguage(userID int64) string {
	switch userID {
	case 1:
		return consts.LANG_RUSSIAN
	case 2:
		return consts.LANG_HEBREW
	case 3:
		return consts.LANG_ENGLISH
	case 4:
		return consts.LANG_SPANISH
	}
	return ""
}

// loadArchiveTagTitles returns localized topic labels by tag uid.
func loadArchiveTagTitles(ctx context.Context, db *sql.DB, uids []string, language string) (map[string]string, error) {
	ret := map[string]string{}
	if len(uids) == 0 {
		return ret, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT t.uid, `+i18nName("tag_i18n", "tag_id", "label", "t.id", "$2")+`
FROM tags t
WHERE t.uid = ANY($1)`, pq.Array(uids), language)
	if err != nil {
		return nil, fmt.Errorf("tags lookup failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uid, title string
		if err := rows.Scan(&uid, &title); err != nil {
			return nil, fmt.Errorf("tags scan failed: %w", err)
		}
		ret[uid] = title
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tags rows failed: %w", err)
	}
	return ret, nil
}
