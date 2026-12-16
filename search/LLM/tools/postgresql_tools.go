package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	defaultPostgreSQLToolLimit    = 25
	maxPostgreSQLToolLimit        = 100
	defaultPostgreSQLToolCacheTTL = 3 * time.Hour
	maxPostgreSQLToolCacheBytes   = 8 * 1024 * 1024
)

const authorMetadataByMDBIDQuery = `
SELECT
	a.id,
	a.code,
	COALESCE(
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = $1),
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'en'),
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'he'),
		a.name,
		''
	) AS name,
	COALESCE(
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = $1),
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = 'en'),
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = 'he'),
		a.full_name,
		''
	) AS full_name
FROM authors a
WHERE a.id = $2
LIMIT 1`

const authorMetadataByCodeQuery = `
SELECT
	a.id,
	a.code,
	COALESCE(
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = $1),
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'en'),
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'he'),
		a.name,
		''
	) AS name,
	COALESCE(
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = $1),
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = 'en'),
		(SELECT full_name FROM author_i18n WHERE author_id = a.id AND language = 'he'),
		a.full_name,
		''
	) AS full_name
FROM authors a
WHERE a.code = $2
LIMIT 1`

const sourcesByAuthorQuery = `
SELECT
	s.id,
	s.uid,
	COALESCE(parent.uid, '') AS parent_uid,
	COALESCE(st.name, '') AS source_type,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = $1),
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'en'),
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'he'),
		''
	) AS name,
	COALESCE(
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = $1),
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = 'en'),
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = 'he'),
		''
	) AS description,
	COALESCE(s.properties->>'year', '') AS year,
	COALESCE(s.properties->>'number', '') AS number,
	COALESCE(s.position, 0) AS position
FROM authors_sources aus
INNER JOIN sources s ON s.id = aus.source_id
LEFT JOIN sources parent ON parent.id = s.parent_id
LEFT JOIN source_types st ON st.id = s.type_id
WHERE aus.author_id = $2
  AND (
    EXISTS (
      SELECT 1
      FROM content_units cu
      WHERE cu.uid = s.uid
        AND cu.secure = $3
        AND cu.published IS TRUE
    )
    OR EXISTS (
      SELECT 1
      FROM sources child
      WHERE child.parent_id = s.id
    )
  )
ORDER BY s.parent_id NULLS FIRST, s.position ASC, s.id ASC
LIMIT $4`

const sourceSelectQuery = `
SELECT
	s.id,
	s.uid,
	COALESCE(parent.uid, '') AS parent_uid,
	COALESCE(st.name, '') AS source_type,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = $1),
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'en'),
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'he'),
		''
	) AS name,
	COALESCE(
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = $1),
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = 'en'),
		(SELECT description FROM source_i18n WHERE source_id = s.id AND language = 'he'),
		''
	) AS description,
	COALESCE(s.properties->>'year', '') AS year,
	COALESCE(s.properties->>'number', '') AS number,
	COALESCE(s.position, 0) AS position,
	EXISTS (
		SELECT 1
		FROM sources child
		WHERE child.parent_id = s.id
	) AS has_children
FROM sources s
LEFT JOIN sources parent ON parent.id = s.parent_id
LEFT JOIN source_types st ON st.id = s.type_id
`

const sourceByMDBIDQuery = sourceSelectQuery + `
WHERE s.id = $2
LIMIT 1`

const sourceByUIDQuery = sourceSelectQuery + `
WHERE s.uid = $2
LIMIT 1`

const sourcesBySourceQuery = sourceSelectQuery + `
WHERE s.parent_id = $2
  AND (
    EXISTS (
      SELECT 1
      FROM content_units cu
      WHERE cu.uid = s.uid
        AND cu.secure = $3
        AND cu.published IS TRUE
    )
    OR EXISTS (
      SELECT 1
      FROM sources child
      WHERE child.parent_id = s.id
    )
  )
ORDER BY s.position ASC, s.id ASC
LIMIT $4`

const availableBooksQuery = `
SELECT
	a.code AS author_code,
	COALESCE(
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'en'),
		a.name,
		''
	) AS author_name_en,
	COALESCE(
		(SELECT name FROM author_i18n WHERE author_id = a.id AND language = 'he'),
		a.name,
		''
	) AS author_name_he,
	s.uid AS source_uid,
	COALESCE(parent.uid, '') AS parent_uid,
	COALESCE(grandparent.uid, '') AS grandparent_uid,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'en'),
		''
	) AS source_name_en,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = s.id AND language = 'he'),
		''
	) AS source_name_he,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = parent.id AND language = 'en'),
		''
	) AS parent_name_en,
	COALESCE(
		(SELECT name FROM source_i18n WHERE source_id = parent.id AND language = 'he'),
		''
	) AS parent_name_he
FROM authors a
INNER JOIN authors_sources aus ON aus.author_id = a.id
INNER JOIN sources s ON s.id = aus.source_id
LEFT JOIN sources parent ON parent.id = s.parent_id
LEFT JOIN sources grandparent ON grandparent.id = parent.parent_id
WHERE (
	EXISTS (
		SELECT 1
		FROM content_units cu
		WHERE cu.uid = s.uid
		  AND cu.secure = $1
		  AND cu.published IS TRUE
	)
	OR EXISTS (
		SELECT 1
		FROM sources child
		WHERE child.parent_id = s.id
	)
)
ORDER BY a.id ASC, s.parent_id NULLS FIRST, s.position ASC, s.id ASC`

const collectionsSelectQuery = `
SELECT
	c.id,
	c.uid,
	COALESCE(ct.name, '') AS content_type,
	COALESCE(
		(SELECT name FROM collection_i18n WHERE collection_id = c.id AND language = $1),
		(SELECT name FROM collection_i18n WHERE collection_id = c.id AND language = 'en'),
		(SELECT name FROM collection_i18n WHERE collection_id = c.id AND language = 'he'),
		''
	) AS name,
	COALESCE(
		(SELECT description FROM collection_i18n WHERE collection_id = c.id AND language = $1),
		(SELECT description FROM collection_i18n WHERE collection_id = c.id AND language = 'en'),
		(SELECT description FROM collection_i18n WHERE collection_id = c.id AND language = 'he'),
		''
	) AS description,
	COALESCE(c.properties->>'film_date', '') AS film_date,
	COALESCE(c.properties->>'start_date', '') AS start_date,
	COALESCE(c.properties->>'end_date', '') AS end_date,
	COALESCE(c.properties->>'source', '') AS source_id,
	COALESCE(c.properties->>'number', '') AS number,
	(
		SELECT COUNT(*)
		FROM collections_content_units ccu
		INNER JOIN content_units cu ON cu.id = ccu.content_unit_id
		WHERE ccu.collection_id = c.id
		  AND cu.secure = $2
		  AND cu.published IS TRUE
	) AS content_units_count
FROM collections c
LEFT JOIN content_types ct ON ct.id = c.type_id
`

const collectionByMDBIDQuery = collectionsSelectQuery + `
WHERE c.secure = $2
  AND c.published IS TRUE
  AND c.id = $3
LIMIT 1`

const collectionByUIDQuery = collectionsSelectQuery + `
WHERE c.secure = $2
  AND c.published IS TRUE
  AND c.uid = $3
LIMIT 1`

const contentUnitsByCollectionQuery = `
SELECT
	cu.id,
	cu.uid,
	COALESCE(ct.name, '') AS content_type,
	COALESCE(
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = $1),
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'en'),
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'he'),
		''
	) AS name,
	COALESCE(
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = $1),
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'en'),
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'he'),
		''
	) AS description,
	ccu.name AS name_in_collection,
	ccu.position,
	COALESCE(cu.properties->>'film_date', '') AS film_date,
	COALESCE(cu.properties->>'original_language', '') AS original_language,
	COALESCE(NULLIF(cu.properties->>'duration', ''), '0')::double precision AS duration
FROM collections_content_units ccu
INNER JOIN content_units cu ON cu.id = ccu.content_unit_id
INNER JOIN collections c ON c.id = ccu.collection_id
LEFT JOIN content_types ct ON ct.id = cu.type_id
WHERE ccu.collection_id = $2
  AND c.secure = $3
  AND c.published IS TRUE
  AND cu.secure = $3
  AND cu.published IS TRUE
ORDER BY ccu.position ASC, COALESCE(NULLIF(cu.properties->>'film_date', '')::date, cu.created_at::date) DESC, cu.created_at DESC
LIMIT $4`

const collectionUIDsByContentUnitMDBIDQuery = `
SELECT DISTINCT c.uid
FROM collections c
INNER JOIN collections_content_units ccu ON c.id = ccu.collection_id
INNER JOIN content_units cu ON cu.id = ccu.content_unit_id
WHERE c.secure = $1
  AND c.published IS TRUE
  AND cu.secure = $1
  AND cu.published IS TRUE
  AND cu.id = $2
ORDER BY c.uid ASC
LIMIT 5`

const collectionUIDsByContentUnitUIDQuery = `
SELECT DISTINCT c.uid
FROM collections c
INNER JOIN collections_content_units ccu ON c.id = ccu.collection_id
INNER JOIN content_units cu ON cu.id = ccu.content_unit_id
WHERE c.secure = $1
  AND c.published IS TRUE
  AND cu.secure = $1
  AND cu.published IS TRUE
  AND cu.uid = $2
ORDER BY c.uid ASC
LIMIT 5`

const contentUnitSelectQuery = `
SELECT
	cu.id,
	cu.uid,
	COALESCE(ct.name, '') AS content_type,
	COALESCE(
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = $1),
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'en'),
		(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'he'),
		''
	) AS name,
	COALESCE(
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = $1),
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'en'),
		(SELECT description FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'he'),
		''
	) AS description,
	COALESCE(cu.properties->>'film_date', '') AS film_date,
	COALESCE(cu.properties->>'original_language', '') AS original_language,
	COALESCE(NULLIF(cu.properties->>'duration', ''), '0')::double precision AS duration
FROM content_units cu
LEFT JOIN content_types ct ON ct.id = cu.type_id
`

const contentUnitByMDBIDQuery = contentUnitSelectQuery + `
WHERE cu.secure = $2
  AND cu.published IS TRUE
  AND cu.id = $3
LIMIT 1`

const contentUnitByUIDQuery = contentUnitSelectQuery + `
WHERE cu.secure = $2
  AND cu.published IS TRUE
  AND cu.uid = $3
LIMIT 1`

const collectionsByContentUnitQuery = collectionsSelectQuery + `
INNER JOIN collections_content_units ccu ON ccu.collection_id = c.id
WHERE c.secure = $2
  AND c.published IS TRUE
  AND ccu.content_unit_id = $3
ORDER BY ccu.position ASC
LIMIT 10`

const sourcesByContentUnitQuery = sourceSelectQuery + `
INNER JOIN content_units_sources cus ON cus.source_id = s.id
WHERE cus.content_unit_id = $2
ORDER BY s.parent_id NULLS FIRST, s.position ASC, s.id ASC
LIMIT 20`

const tagsByContentUnitQuery = `
SELECT
	t.id,
	t.uid,
	COALESCE(parent.uid, '') AS parent_uid,
	COALESCE(
		(SELECT label FROM tag_i18n WHERE tag_id = t.id AND language = $1),
		(SELECT label FROM tag_i18n WHERE tag_id = t.id AND language = 'en'),
		(SELECT label FROM tag_i18n WHERE tag_id = t.id AND language = 'he'),
		''
	) AS label
FROM tags t
LEFT JOIN tags parent ON parent.id = t.parent_id
INNER JOIN content_units_tags cut ON cut.tag_id = t.id
WHERE cut.content_unit_id = $2
ORDER BY t.id ASC
LIMIT 20`

type GetSourcesByAuthorTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type GetAvailableBooksTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type GetSourcesBySourceTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type GetCollectionsTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type GetContentUnitTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type GetContentUnitsByCollectionTool struct {
	db    *sql.DB
	cache *postgreSQLToolCache
}

type postgreSQLToolCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	items    map[string]postgreSQLToolCacheItem
	bytes    int
	maxBytes int
}

type postgreSQLToolCacheItem struct {
	value     string
	expiresAt time.Time
	sizeBytes int
}

type postgreSQLToolRecoverableResult struct {
	Error                  string   `json:"error,omitempty"`
	RetrySuggested         bool     `json:"retry_suggested,omitempty"`
	Guidance               string   `json:"guidance,omitempty"`
	SuggestedCollectionIDs []string `json:"suggested_collection_ids,omitempty"`
}

type getSourcesByAuthorArgs struct {
	AuthorID string `json:"author_id,omitempty"`
	Language string `json:"language,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

type availableBookToolItem struct {
	AuthorID string `json:"author_id"`
	AuthorEN string `json:"author_en"`
	AuthorHE string `json:"author_he"`
	SourceID string `json:"source_id"`
	SourceEN string `json:"source_en"`
	SourceHE string `json:"source_he"`
}

type availableBooksToolResult struct {
	ReturnedCount int                     `json:"returned_count"`
	Items         []availableBookToolItem `json:"items"`
}

type availableBookCandidate struct {
	AuthorID       string
	AuthorEN       string
	AuthorHE       string
	SourceID       string
	ParentUID      string
	GrandparentUID string
	SourceEN       string
	SourceHE       string
	ParentEN       string
	ParentHE       string
}

type getSourcesBySourceArgs struct {
	SourceID string `json:"source_id,omitempty"`
	Language string `json:"language,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

type getCollectionsArgs struct {
	CollectionID string `json:"collection_id,omitempty"`
	ContentType  string `json:"content_type,omitempty"`
	Language     string `json:"language,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

type getContentUnitsByCollectionArgs struct {
	CollectionID  string `json:"collection_id,omitempty"`
	ContentUnitID string `json:"content_unit_id,omitempty"`
	Language      string `json:"language,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

type getContentUnitArgs struct {
	ContentUnitID string `json:"content_unit_id,omitempty"`
	Language      string `json:"language,omitempty"`
}

type authorToolResult struct {
	MDBID    int64  `json:"mdb_id"`
	Code     string `json:"code"`
	Name     string `json:"name,omitempty"`
	FullName string `json:"full_name,omitempty"`
}

type sourceToolResult struct {
	MDBID       int64  `json:"mdb_id"`
	UID         string `json:"uid"`
	ParentUID   string `json:"parent_uid,omitempty"`
	Type        string `json:"type,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Year        string `json:"year,omitempty"`
	Number      string `json:"number,omitempty"`
	Position    int    `json:"position"`
}

type sourcesByAuthorToolResult struct {
	Author        *authorToolResult  `json:"author,omitempty"`
	ReturnedCount int                `json:"returned_count"`
	Items         []sourceToolResult `json:"items"`
}

type sourceNodeToolResult struct {
	MDBID       int64  `json:"mdb_id"`
	UID         string `json:"uid"`
	ParentUID   string `json:"parent_uid,omitempty"`
	Type        string `json:"type,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Year        string `json:"year,omitempty"`
	Number      string `json:"number,omitempty"`
	Position    int    `json:"position"`
	HasChildren bool   `json:"has_children"`
}

type sourcesBySourceToolResult struct {
	Source        *sourceNodeToolResult  `json:"source,omitempty"`
	ReturnedCount int                    `json:"returned_count"`
	Items         []sourceNodeToolResult `json:"items"`
}

type collectionToolResult struct {
	MDBID             int64  `json:"mdb_id"`
	UID               string `json:"uid"`
	ContentType       string `json:"content_type,omitempty"`
	Name              string `json:"name,omitempty"`
	Description       string `json:"description,omitempty"`
	FilmDate          string `json:"film_date,omitempty"`
	StartDate         string `json:"start_date,omitempty"`
	EndDate           string `json:"end_date,omitempty"`
	SourceID          string `json:"source_id,omitempty"`
	Number            string `json:"number,omitempty"`
	ContentUnitsCount int64  `json:"content_units_count"`
}

type collectionsToolResult struct {
	ReturnedCount int                    `json:"returned_count"`
	Items         []collectionToolResult `json:"items"`
}

type contentUnitToolResult struct {
	MDBID            int64                         `json:"mdb_id"`
	UID              string                        `json:"uid"`
	ContentType      string                        `json:"content_type,omitempty"`
	Name             string                        `json:"name,omitempty"`
	Description      string                        `json:"description,omitempty"`
	NameInCollection string                        `json:"name_in_collection,omitempty"`
	Position         int                           `json:"position"`
	FilmDate         string                        `json:"film_date,omitempty"`
	OriginalLanguage string                        `json:"original_language,omitempty"`
	Lecturers        []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	Duration         float64                       `json:"duration,omitempty"`
}

type contentUnitsByCollectionToolResult struct {
	Collection    *collectionToolResult   `json:"collection,omitempty"`
	ReturnedCount int                     `json:"returned_count"`
	Items         []contentUnitToolResult `json:"items"`
}

type tagToolResult struct {
	MDBID     int64  `json:"mdb_id"`
	UID       string `json:"uid"`
	ParentUID string `json:"parent_uid,omitempty"`
	Label     string `json:"label,omitempty"`
}

type contentUnitLookupToolResult struct {
	ContentUnit contentUnitToolResult  `json:"content_unit"`
	Collections []collectionToolResult `json:"collections,omitempty"`
	Sources     []sourceNodeToolResult `json:"sources,omitempty"`
	Tags        []tagToolResult        `json:"tags,omitempty"`
}

func NewGetSourcesByAuthorTool(db *sql.DB, cacheTTL time.Duration) *GetSourcesByAuthorTool {
	return &GetSourcesByAuthorTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func NewGetAvailableBooksTool(db *sql.DB, cacheTTL time.Duration) *GetAvailableBooksTool {
	return &GetAvailableBooksTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func NewGetSourcesBySourceTool(db *sql.DB, cacheTTL time.Duration) *GetSourcesBySourceTool {
	return &GetSourcesBySourceTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func NewGetCollectionsTool(db *sql.DB, cacheTTL time.Duration) *GetCollectionsTool {
	return &GetCollectionsTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func NewGetContentUnitTool(db *sql.DB, cacheTTL time.Duration) *GetContentUnitTool {
	return &GetContentUnitTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func NewGetContentUnitsByCollectionTool(db *sql.DB, cacheTTL time.Duration) *GetContentUnitsByCollectionTool {
	return &GetContentUnitsByCollectionTool{db: db, cache: newPostgreSQLToolCache(cacheTTL)}
}

func (t *GetSourcesByAuthorTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_sources_by_author",
		Description: "Return sources linked to an author from PostgreSQL by author_id.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"author_id": map[string]interface{}{
					"type":        "string",
					"description": "Author identifier (code or numeric MDB id).",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred UI language for names and descriptions.",
				},
				"limit": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of sources to return.",
				},
			},
			"required":             []string{"author_id"},
			"additionalProperties": false,
		},
	}
}

func (t *GetAvailableBooksTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_available_books",
		Description: "Return top-level books under authors from PostgreSQL. This tool does not accept arguments.",
		Parameters: map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{},
			"additionalProperties": false,
		},
	}
}

func (t *GetSourcesByAuthorTool) UsageExplanation() string {
	return `Tool: get_sources_by_author
This tool allows you to retrieve structured metadata about sources (library items) linked to a specific author from PostgreSQL.
The available author codes are:
"vk" -	"various"
"bs" -	"Baal HaSulam"
"rb" -	"Rabash"
"ml" -	"Michael Laitman"
"bb" -	"Bnei Baruch"
"mr" -	"Moshe Rabbenu"
"rh" -	"Rashbi"
"ar" -	"Ari"
"rl" -	"Ramchal"
"ag" -	"Agra"
Arguments:
- author_id: required. Author code (like "bs") or numeric MDB id.
- language: optional language for localized names and descriptions (e.g., "en", "he").
- limit: optional maximum number of rows.
Behavior:
- Returns JSON with the resolved author and a list of public published sources in the library linked to that author.
- Each returned item uid can be used directly as a source filter value in elasticsearch_search or as source_id input to get_sources_by_source.`
}

func (t *GetAvailableBooksTool) UsageExplanation() string {
	return `Tool: get_available_books
Use this tool when you need top-level author->books discovery before building a source filter for elasticsearch_search.
This tool is backed by PostgreSQL and returns top-level books under authors, not a cached static list.
If the author is already known, prefer get_sources_by_author first. Use get_available_books mainly when the relevant book/article root under an author is still unknown or ambiguous.
Use this tool to find the relevant source id first, and then use get_sources_by_source to drill deeper and get the concrete child source ids.
Arguments:
- none. Do not pass arguments.
Behavior:
- Returns structured JSON items with author_id, author_en, author_he, source_id, source_en, and source_he.
- source_id values can be used as source_id input to get_sources_by_source or as source filter values in elasticsearch_search.`
}

func (t *GetSourcesBySourceTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_sources_by_source",
		Description: "Return direct child sources of a source from PostgreSQL by source_id.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"source_id": map[string]interface{}{
					"type":        "string",
					"description": "Source identifier (UID or numeric MDB id).",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred UI language for names and descriptions.",
				},
				"limit": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of child sources to return.",
				},
			},
			"required":             []string{"source_id"},
			"additionalProperties": false,
		},
	}
}

func (t *GetSourcesBySourceTool) UsageExplanation() string {
	return `Tool: get_sources_by_source
This tool allows you to retrieve direct child sources (library items) of a specific source from PostgreSQL.
Use it after you already know a book/source id and need to drill down to more concrete child sources for source filtering.
Arguments:
- source_id: required. Source UID or numeric MDB id.
- language: optional language for localized names and descriptions (e.g., "en", "he").
- limit: optional maximum number of rows.
Behavior:
- Returns JSON with the resolved source and a list of direct child sources.
- Child items include has_children so you can decide whether to drill deeper again or use the uid directly in elasticsearch_search filters.`
}

func (t *GetAvailableBooksTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(arguments))
	if trimmed != "" && trimmed != "null" && trimmed != "{}" {
		return "", llm.NewRecoverableToolError("get_available_books", "this tool does not accept arguments", "Call get_available_books with an empty JSON object.")
	}
	if t.db == nil {
		return "", fmt.Errorf("get_available_books: db is nil")
	}
	if cached, ok := t.cache.get("get_available_books"); ok {
		llm.LogIfDeb(ctx, "get_available_books: cache hit")
		llm.LogIfDeb(ctx, "get_available_books: output=%s", cached)
		reportCachedAvailableBooksPartialResults(ctx, cached)
		return cached, nil
	}

	rows, err := t.db.QueryContext(ctx, availableBooksQuery, consts.SEC_PUBLIC)
	if err != nil {
		return "", fmt.Errorf("get_available_books: query failed: %w", err)
	}
	defer rows.Close()

	candidates := make([]availableBookCandidate, 0)
	linkedUIDsByAuthor := map[string]map[string]struct{}{}
	for rows.Next() {
		candidate := availableBookCandidate{}
		if err := rows.Scan(
			&candidate.AuthorID,
			&candidate.AuthorEN,
			&candidate.AuthorHE,
			&candidate.SourceID,
			&candidate.ParentUID,
			&candidate.GrandparentUID,
			&candidate.SourceEN,
			&candidate.SourceHE,
			&candidate.ParentEN,
			&candidate.ParentHE,
		); err != nil {
			return "", fmt.Errorf("get_available_books: rows.Scan failed: %w", err)
		}
		candidates = append(candidates, candidate)
		if linkedUIDsByAuthor[candidate.AuthorID] == nil {
			linkedUIDsByAuthor[candidate.AuthorID] = map[string]struct{}{}
		}
		linkedUIDsByAuthor[candidate.AuthorID][candidate.SourceID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("get_available_books: rows iteration failed: %w", err)
	}

	items := make([]availableBookToolItem, 0)
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		if !shouldIncludeAvailableBook(candidate, linkedUIDsByAuthor[candidate.AuthorID]) {
			continue
		}
		key := candidate.AuthorID + "|" + candidate.SourceID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, availableBookToolItem{
			AuthorID: candidate.AuthorID,
			AuthorEN: candidate.AuthorEN,
			AuthorHE: candidate.AuthorHE,
			SourceID: candidate.SourceID,
			SourceEN: candidate.SourceEN,
			SourceHE: candidate.SourceHE,
		})
	}

	result, err := marshalToolResult(availableBooksToolResult{
		ReturnedCount: len(items),
		Items:         items,
	})
	if err != nil {
		return "", err
	}
	if len(items) > 0 {
		t.cache.set("get_available_books", result)
	}
	reportAvailableBookPartialResults(ctx, items)
	llm.LogIfDeb(ctx, "get_available_books: returning count=%d", len(items))
	llm.LogIfDeb(ctx, "get_available_books: output=%s", result)
	return result, nil
}

func (t *GetCollectionsTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_collections",
		Description: "Return public collections from PostgreSQL, optionally filtered by collection_id or content_type.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"collection_id": map[string]interface{}{
					"type":        "string",
					"description": "Collection identifier (UID or numeric MDB id).",
				},
				"content_type": map[string]interface{}{
					"type":        "string",
					"description": "Optional collection content type name filter.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred UI language for names and descriptions.",
				},
				"limit": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of collections to return.",
				},
			},
			"additionalProperties": false,
		},
	}
}

func (t *GetCollectionsTool) UsageExplanation() string {
	return `Tool: get_collections
This tool allows you to retrieve structured metadata about public collections from PostgreSQL.
Collections are groups of related content units. Each daily lesson is a collection, a TV series (program) is also a collection, and there are also collections for conventions and special events.
Use this tool when you already know the collection id or when you need collections of a specific content type.
Once you identify the relevant collection, prefer elasticsearch_search with collection filter when you still need query-based ranking, matching highlights, or the best matching concrete item inside the collection. Use get_content_units_by_collection only when you need to browse or list the collection members themselves.
Available content types filter values: ARTICLES, BOOKS, CHILDREN_LESSONS, CLIPS, CONGRESS, DAILY_LESSON, FRIENDS_GATHERINGS, HOLIDAY, LECTURE_SERIES, LESSONS_SERIES, MEALS, PICNIC, SONGS, SPECIAL_LESSON, UNITY_DAY, VIDEO_PROGRAM, VIRTUAL_LESSONS, WOMEN_LESSONS.
To retrieve all TV series (programs), use content_type = VIDEO_PROGRAM without collection_id. To retrieve a specific daily lesson, use its collection_id.
Arguments:
- collection_id: optional exact lookup by collection UID or numeric MDB id.
- content_type: optional collection content type filter.
- language: optional UI language for localized names and descriptions.
- limit: optional maximum number of rows.
Behavior:
- Returns JSON with matching public published collections and their public content unit counts.`
}

func (t *GetContentUnitsByCollectionTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_content_units_by_collection",
		Description: "Return public content units that belong to a collection from PostgreSQL by collection_id, or suggest parent collections for a content_unit_id.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"collection_id": map[string]interface{}{
					"type":        "string",
					"description": "Collection identifier (UID or numeric MDB id).",
				},
				"content_unit_id": map[string]interface{}{
					"type":        "string",
					"description": "Optional content unit identifier used only to discover suggested parent collection ids when collection_id is unknown.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred UI language for names and descriptions.",
				},
				"limit": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of content units to return.",
				},
			},
			"additionalProperties": false,
		},
	}
}

func (t *GetContentUnitTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        "get_content_unit",
		Description: "Return one public content unit from PostgreSQL by content_unit_id. Do not use for collections, blog posts or source/library ids.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"content_unit_id": map[string]interface{}{
					"type":        "string",
					"description": "Content unit identifier (UID or numeric MDB id).",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred UI language for names and descriptions.",
				},
			},
			"required":             []string{"content_unit_id"},
			"additionalProperties": false,
		},
	}
}

func (t *GetContentUnitTool) UsageExplanation() string {
	return `Tool: get_content_unit
This tool allows you to retrieve structured metadata about one public content unit from PostgreSQL.
Use this tool when you already have a concrete content unit id from search results and need to inspect that item.
Do not use this tool for collections, blog posts or source/library items. Collections are result_type collections, blog posts are result_type posts, and sources are result_type sources.
Arguments:
- content_unit_id: required. Content unit UID or numeric MDB id.
- language: optional language for localized names and descriptions.
Behavior:
- Returns JSON with the resolved public content unit, its parent collections, linked sources, and tags.
- lecturers lists known lecturer UIDs and names, not the authors of the studied texts; it is omitted when unknown.
- Do not pass source ids to this tool. For source ids, use get_sources_by_source or query_source_ai.
- This tool does not search transcripts. If you need transcript excerpts, use query_transcript_ai with the same content_unit_id.`
}

func (t *GetContentUnitsByCollectionTool) UsageExplanation() string {
	return `Tool: get_content_units_by_collection
This tool allows you to retrieve structured metadata about public content units that belong to a specific collection from PostgreSQL.
Use this tool after you know the collection and need to browse or list its member content units.
Arguments:
- collection_id: collection UID or numeric MDB id. Use this when you want the members of a known collection.
- content_unit_id: optional content unit UID or numeric MDB id. Use this only when you do not know the parent collection id; the tool can return suggested parent collection ids.
- language: optional language for localized names and descriptions.
- limit: optional maximum number of rows.
Behavior:
- Returns JSON with the resolved public collection and its public published content units.
- Each content unit may include lecturers with known lecturer UIDs and names, not to be confused with the authors of the studied texts.
- If only content_unit_id is provided, returns guidance and suggested parent collection ids instead of collection members.
- This tool returns collection members in collection order, not by text-query relevance.
- If you need the best matching concrete item inside a known collection for a user query, prefer elasticsearch_search with collection filter instead.`
}

func (t *GetSourcesByAuthorTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	if t.db == nil {
		return "", fmt.Errorf("get_sources_by_author: db is nil")
	}

	args := getSourcesByAuthorArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", fmt.Errorf("get_sources_by_author: failed to parse arguments: %w", err)
	}

	authorID := strings.TrimSpace(args.AuthorID)
	if authorID == "" {
		return "", llm.NewRecoverableToolError("get_sources_by_author", "author_id is required", "Call get_sources_by_author with a valid author_id such as bs, rb, ml, mr, rh, ar, rl, ag, or vk.")
	}

	language := normalizePostgreSQLToolLanguage(args.Language)
	limit := normalizePostgreSQLToolLimit(args.Limit)
	llm.LogIfDeb(ctx, "get_sources_by_author: start author_id=%q language=%q limit=%d", authorID, language, limit)
	cacheKey := fmt.Sprintf("get_sources_by_author|author_id=%s|language=%s|limit=%d", authorID, language, limit)
	if cached, ok := t.cache.get(cacheKey); ok {
		llm.LogIfDeb(ctx, "get_sources_by_author: cache hit author_id=%q language=%q limit=%d", authorID, language, limit)
		llm.LogIfDeb(ctx, "get_sources_by_author: output=%s", cached)
		reportCachedSourcesByAuthorPartialResults(ctx, cached)
		return cached, nil
	}

	author, err := loadAuthorToolResult(ctx, t.db, authorID, language)
	if err != nil {
		return "", err
	}
	llm.LogIfDeb(ctx, "get_sources_by_author: resolved author mdb_id=%d code=%q", author.MDBID, author.Code)

	rows, err := t.db.QueryContext(ctx, sourcesByAuthorQuery, language, author.MDBID, consts.SEC_PUBLIC, limit)
	if err != nil {
		return "", fmt.Errorf("get_sources_by_author: query failed: %w", err)
	}
	defer rows.Close()

	items := []sourceToolResult{}
	for rows.Next() {
		item := sourceToolResult{}
		if err := rows.Scan(
			&item.MDBID,
			&item.UID,
			&item.ParentUID,
			&item.Type,
			&item.Name,
			&item.Description,
			&item.Year,
			&item.Number,
			&item.Position,
		); err != nil {
			return "", fmt.Errorf("get_sources_by_author: rows.Scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("get_sources_by_author: rows iteration failed: %w", err)
	}
	llm.LogIfDeb(ctx, "get_sources_by_author: completed author_id=%q returned_count=%d", authorID, len(items))

	result, err := marshalToolResult(sourcesByAuthorToolResult{
		Author:        author,
		ReturnedCount: len(items),
		Items:         items,
	})
	if err != nil {
		return "", err
	}
	llm.LogIfDeb(ctx, "get_sources_by_author: output=%s", result)
	if len(items) > 0 {
		t.cache.set(cacheKey, result)
	}
	reportSourcePartialResults(ctx, items)
	return result, nil
}

func (t *GetSourcesBySourceTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	if t.db == nil {
		return "", fmt.Errorf("get_sources_by_source: db is nil")
	}

	args := getSourcesBySourceArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", fmt.Errorf("get_sources_by_source: failed to parse arguments: %w", err)
	}

	sourceID := strings.TrimSpace(args.SourceID)
	if sourceID == "" {
		return "", llm.NewRecoverableToolError("get_sources_by_source", "source_id is required", "Call get_sources_by_source with a source_id returned by get_available_books, get_sources_by_author, or get_sources_by_source.")
	}

	language := normalizePostgreSQLToolLanguage(args.Language)
	limit := normalizePostgreSQLToolLimit(args.Limit)
	llm.LogIfDeb(ctx, "get_sources_by_source: start source_id=%q language=%q limit=%d", sourceID, language, limit)
	cacheKey := fmt.Sprintf("get_sources_by_source|source_id=%s|language=%s|limit=%d", sourceID, language, limit)
	if cached, ok := t.cache.get(cacheKey); ok {
		llm.LogIfDeb(ctx, "get_sources_by_source: cache hit source_id=%q language=%q limit=%d", sourceID, language, limit)
		reportCachedSourcesBySourcePartialResults(ctx, cached)
		return cached, nil
	}

	source, err := loadSourceNodeToolResult(ctx, t.db, sourceID, language)
	if err != nil {
		return "", err
	}
	llm.LogIfDeb(ctx, "get_sources_by_source: resolved source mdb_id=%d uid=%q", source.MDBID, source.UID)

	rows, err := t.db.QueryContext(ctx, sourcesBySourceQuery, language, source.MDBID, consts.SEC_PUBLIC, limit)
	if err != nil {
		return "", fmt.Errorf("get_sources_by_source: query failed: %w", err)
	}
	defer rows.Close()

	items := []sourceNodeToolResult{}
	for rows.Next() {
		item, err := scanSourceNodeToolResult(rows)
		if err != nil {
			return "", fmt.Errorf("get_sources_by_source: rows.Scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("get_sources_by_source: rows iteration failed: %w", err)
	}
	llm.LogIfDeb(ctx, "get_sources_by_source: completed source_id=%q returned_count=%d", sourceID, len(items))

	result, err := marshalToolResult(sourcesBySourceToolResult{
		Source:        source,
		ReturnedCount: len(items),
		Items:         items,
	})
	if err != nil {
		return "", err
	}
	if len(items) > 0 {
		t.cache.set(cacheKey, result)
	}
	reportSourceNodePartialResults(ctx, items)
	return result, nil
}

func (t *GetCollectionsTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	if t.db == nil {
		return "", fmt.Errorf("get_collections: db is nil")
	}

	args := getCollectionsArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", fmt.Errorf("get_collections: failed to parse arguments: %w", err)
	}

	language := normalizePostgreSQLToolLanguage(args.Language)
	limit := normalizePostgreSQLToolLimit(args.Limit)
	collectionID := strings.TrimSpace(args.CollectionID)
	contentType := strings.TrimSpace(args.ContentType)
	llm.LogIfDeb(ctx, "get_collections: start collection_id=%q content_type=%q language=%q limit=%d", collectionID, contentType, language, limit)
	cacheKey := fmt.Sprintf(
		"get_collections|collection_id=%s|content_type=%s|language=%s|limit=%d",
		collectionID,
		contentType,
		language,
		limit,
	)
	if cached, ok := t.cache.get(cacheKey); ok {
		llm.LogIfDeb(ctx, "get_collections: cache hit collection_id=%q content_type=%q language=%q limit=%d", collectionID, contentType, language, limit)
		reportCachedCollectionsPartialResults(ctx, cached)
		return cached, nil
	}

	queryArgs := []interface{}{language, consts.SEC_PUBLIC}
	query := strings.Builder{}
	query.WriteString(collectionsSelectQuery)
	query.WriteString("WHERE c.secure = $2\n  AND c.published IS TRUE\n")

	if collectionID != "" {
		if numericID, ok := parsePostgreSQLToolNumericID(collectionID); ok {
			query.WriteString(fmt.Sprintf("  AND c.id = %s\n", appendPostgreSQLToolQueryArg(&queryArgs, numericID)))
		} else {
			query.WriteString(fmt.Sprintf("  AND c.uid = %s\n", appendPostgreSQLToolQueryArg(&queryArgs, collectionID)))
		}
	}
	if contentType != "" {
		query.WriteString(fmt.Sprintf("  AND LOWER(ct.name) = LOWER(%s)\n", appendPostgreSQLToolQueryArg(&queryArgs, contentType)))
	}

	query.WriteString("ORDER BY COALESCE(NULLIF(c.properties->>'film_date', '')::date, c.created_at::date) DESC, c.created_at DESC\n")
	query.WriteString(fmt.Sprintf("LIMIT %s", appendPostgreSQLToolQueryArg(&queryArgs, limit)))

	rows, err := t.db.QueryContext(ctx, query.String(), queryArgs...)
	if err != nil {
		return "", fmt.Errorf("get_collections: query failed: %w", err)
	}
	defer rows.Close()

	items := []collectionToolResult{}
	for rows.Next() {
		item, err := scanCollectionToolResult(rows)
		if err != nil {
			return "", fmt.Errorf("get_collections: rows.Scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("get_collections: rows iteration failed: %w", err)
	}

	if collectionID != "" && len(items) == 0 {
		llm.LogIfDeb(ctx, "get_collections: collection not found collection_id=%q", collectionID)
		collectionUIDs, lookupErr := loadCollectionUIDsForContentUnit(ctx, t.db, collectionID)
		if lookupErr != nil {
			llm.LogIfDeb(ctx, "get_collections: failed to check content-unit fallback for collection_id=%q err=%v", collectionID, lookupErr)
		}
		errorText := fmt.Sprintf("Collection not found for collection_id '%s'", collectionID)
		guidance := "Try another collection_id from get_collections or continue with another search query instead of repeating the same missing collection lookup."
		if len(collectionUIDs) > 0 {
			errorText = fmt.Sprintf("Collection not found for collection_id '%s'. This id looks like a content_unit_id instead.", collectionID)
			guidance = fmt.Sprintf("get_collections expects a collection_id, not a content_unit_id. Consider using one of these parent collection ids instead: %s", strings.Join(collectionUIDs, ", "))
		}
		return marshalToolResult(postgreSQLToolRecoverableResult{
			Error:                  errorText,
			RetrySuggested:         true,
			Guidance:               guidance,
			SuggestedCollectionIDs: collectionUIDs,
		})
	}
	llm.LogIfDeb(ctx, "get_collections: completed collection_id=%q returned_count=%d", collectionID, len(items))

	result, err := marshalToolResult(collectionsToolResult{
		ReturnedCount: len(items),
		Items:         items,
	})
	if err != nil {
		return "", err
	}
	if len(items) > 0 {
		t.cache.set(cacheKey, result)
	}
	reportCollectionPartialResults(ctx, items)
	return result, nil
}

func (t *GetContentUnitTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	if t.db == nil {
		return "", fmt.Errorf("get_content_unit: db is nil")
	}

	args := getContentUnitArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", fmt.Errorf("get_content_unit: failed to parse arguments: %w", err)
	}

	contentUnitID := strings.TrimSpace(args.ContentUnitID)
	if contentUnitID == "" {
		return "", llm.NewRecoverableToolError("get_content_unit", "content_unit_id is required", "Call get_content_unit with a concrete content_unit_id from an Elasticsearch unit result.")
	}

	language := normalizePostgreSQLToolLanguage(args.Language)
	llm.LogIfDeb(ctx, "get_content_unit: start content_unit_id=%q language=%q", contentUnitID, language)
	cacheKey := fmt.Sprintf("get_content_unit|content_unit_id=%s|language=%s", contentUnitID, language)
	if cached, ok := t.cache.get(cacheKey); ok {
		llm.LogIfDeb(ctx, "get_content_unit: cache hit content_unit_id=%q language=%q", contentUnitID, language)
		reportCachedContentUnitLookupPartialResults(ctx, cached)
		return cached, nil
	}

	contentUnit, err := loadContentUnitToolResult(ctx, t.db, contentUnitID, language)
	if err != nil {
		return "", err
	}
	collections, err := loadContentUnitCollections(ctx, t.db, contentUnit.MDBID, language)
	if err != nil {
		return "", err
	}
	sources, err := loadContentUnitSources(ctx, t.db, contentUnit.MDBID, language)
	if err != nil {
		return "", err
	}
	tags, err := loadContentUnitTags(ctx, t.db, contentUnit.MDBID, language)
	if err != nil {
		return "", err
	}

	result, err := marshalToolResult(contentUnitLookupToolResult{
		ContentUnit: *contentUnit,
		Collections: collections,
		Sources:     sources,
		Tags:        tags,
	})
	if err != nil {
		return "", err
	}
	llm.LogIfDeb(ctx, "get_content_unit: completed content_unit_id=%q collections=%d sources=%d tags=%d", contentUnitID, len(collections), len(sources), len(tags))
	t.cache.set(cacheKey, result)
	reportContentUnitLookupPartialResults(ctx, contentUnitLookupToolResult{
		ContentUnit: *contentUnit,
		Collections: collections,
		Sources:     sources,
	})
	return result, nil
}

func (t *GetContentUnitsByCollectionTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	if t.db == nil {
		return "", fmt.Errorf("get_content_units_by_collection: db is nil")
	}

	args := getContentUnitsByCollectionArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", fmt.Errorf("get_content_units_by_collection: failed to parse arguments: %w", err)
	}

	collectionID := strings.TrimSpace(args.CollectionID)
	if collectionID == "" {
		contentUnitID := strings.TrimSpace(args.ContentUnitID)
		if contentUnitID != "" {
			collectionUIDs, lookupErr := loadCollectionUIDsForContentUnit(ctx, t.db, contentUnitID)
			if lookupErr != nil {
				llm.LogIfDeb(ctx, "get_content_units_by_collection: failed to check content-unit fallback for content_unit_id=%q err=%v", contentUnitID, lookupErr)
			}
			errorText := fmt.Sprintf("collection_id is required. The supplied content_unit_id '%s' cannot be used directly.", contentUnitID)
			guidance := "get_content_units_by_collection requires collection_id. Use get_collections or continue with another search query instead of repeating this content_unit_id lookup."
			if len(collectionUIDs) > 0 {
				guidance = fmt.Sprintf("get_content_units_by_collection requires collection_id, not content_unit_id. Use one of these parent collection ids instead: %s", strings.Join(collectionUIDs, ", "))
			}
			return marshalToolResult(postgreSQLToolRecoverableResult{
				Error:                  errorText,
				RetrySuggested:         len(collectionUIDs) > 0,
				Guidance:               guidance,
				SuggestedCollectionIDs: collectionUIDs,
			})
		}
		return "", llm.NewRecoverableToolError("get_content_units_by_collection", "collection_id is required", "Call get_content_units_by_collection with a collection_id returned by get_collections or from an Elasticsearch collection result.")
	}

	language := normalizePostgreSQLToolLanguage(args.Language)
	limit := normalizePostgreSQLToolLimit(args.Limit)
	llm.LogIfDeb(ctx, "get_content_units_by_collection: start collection_id=%q language=%q limit=%d", collectionID, language, limit)
	cacheKey := fmt.Sprintf("get_content_units_by_collection|collection_id=%s|language=%s|limit=%d", collectionID, language, limit)
	if cached, ok := t.cache.get(cacheKey); ok {
		llm.LogIfDeb(ctx, "get_content_units_by_collection: cache hit collection_id=%q language=%q limit=%d", collectionID, language, limit)
		reportCachedContentUnitsByCollectionPartialResults(ctx, cached)
		return cached, nil
	}

	collection, err := loadCollectionToolResult(ctx, t.db, collectionID, language)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			llm.LogIfDeb(ctx, "get_content_units_by_collection: collection not found collection_id=%q", collectionID)
			collectionUIDs, lookupErr := loadCollectionUIDsForContentUnit(ctx, t.db, collectionID)
			if lookupErr != nil {
				llm.LogIfDeb(ctx, "get_content_units_by_collection: failed to check content-unit fallback for collection_id=%q err=%v", collectionID, lookupErr)
			}
			errorText := fmt.Sprintf("Collection not found for collection_id '%s'", collectionID)
			guidance := "Try another collection_id from get_collections or continue with another search query instead of repeating the same missing collection lookup."
			if len(collectionUIDs) > 0 {
				errorText = fmt.Sprintf("Collection not found for collection_id '%s'. This id looks like a content_unit_id instead.", collectionID)
				guidance = fmt.Sprintf("get_content_units_by_collection requires collection_id, not content_unit_id. Use one of these parent collection ids instead: %s", strings.Join(collectionUIDs, ", "))
			}
			return marshalToolResult(postgreSQLToolRecoverableResult{
				Error:                  errorText,
				RetrySuggested:         true,
				Guidance:               guidance,
				SuggestedCollectionIDs: collectionUIDs,
			})
		}
		return "", err
	}
	llm.LogIfDeb(ctx, "get_content_units_by_collection: resolved collection mdb_id=%d uid=%q", collection.MDBID, collection.UID)

	rows, err := t.db.QueryContext(ctx, contentUnitsByCollectionQuery, language, collection.MDBID, consts.SEC_PUBLIC, limit)
	if err != nil {
		return "", fmt.Errorf("get_content_units_by_collection: query failed: %w", err)
	}
	defer rows.Close()

	items := []contentUnitToolResult{}
	for rows.Next() {
		item := contentUnitToolResult{}
		if err := rows.Scan(
			&item.MDBID,
			&item.UID,
			&item.ContentType,
			&item.Name,
			&item.Description,
			&item.NameInCollection,
			&item.Position,
			&item.FilmDate,
			&item.OriginalLanguage,
			&item.Duration,
		); err != nil {
			return "", fmt.Errorf("get_content_units_by_collection: rows.Scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("get_content_units_by_collection: rows iteration failed: %w", err)
	}
	uids := make([]string, len(items))
	for i := range items {
		uids[i] = items[i].UID
	}
	lecturersByUID, err := loadContentUnitLecturers(ctx, t.db, uids, language)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		llm.LogIfDeb(ctx, "get_content_units_by_collection: lecturer lookup failed, continuing without lecturers: %v", err)
		lecturersByUID = nil
	}
	for i := range items {
		items[i].Lecturers = lecturersByUID[items[i].UID]
	}
	llm.LogIfDeb(ctx, "get_content_units_by_collection: completed collection_id=%q returned_count=%d", collectionID, len(items))

	result, err := marshalToolResult(contentUnitsByCollectionToolResult{
		Collection:    collection,
		ReturnedCount: len(items),
		Items:         items,
	})
	if err != nil {
		return "", err
	}
	if len(items) > 0 {
		t.cache.set(cacheKey, result)
	}
	reportContentUnitsByCollectionPartialResults(ctx, contentUnitsByCollectionToolResult{
		Collection: collection,
		Items:      items,
	})
	return result, nil
}

func newPostgreSQLToolCache(ttl time.Duration) *postgreSQLToolCache {
	if ttl <= 0 {
		return nil
	}

	return &postgreSQLToolCache{
		ttl:      ttl,
		items:    map[string]postgreSQLToolCacheItem{},
		maxBytes: maxPostgreSQLToolCacheBytes,
	}
}

func (c *postgreSQLToolCache) get(key string) (string, bool) {
	if c == nil {
		return "", false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[key]
	if !ok {
		return "", false
	}
	if !time.Now().Before(item.expiresAt) {
		delete(c.items, key)
		c.bytes -= item.sizeBytes
		return "", false
	}
	return item.value, true
}

func (c *postgreSQLToolCache) set(key string, value string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Include an overhead allowance so even empty results consume the budget.
	sizeBytes := 128 + len(key) + len(value)
	if previous, ok := c.items[key]; ok {
		c.bytes -= previous.sizeBytes
		delete(c.items, key)
	}
	if sizeBytes > c.maxBytes {
		return
	}
	for cachedKey, item := range c.items {
		if c.bytes+sizeBytes <= c.maxBytes {
			break
		}
		delete(c.items, cachedKey)
		c.bytes -= item.sizeBytes
	}
	c.items[key] = postgreSQLToolCacheItem{
		value:     value,
		expiresAt: time.Now().Add(c.ttl),
		sizeBytes: sizeBytes,
	}
	c.bytes += sizeBytes
}

func loadSourceNodeToolResult(ctx context.Context, db *sql.DB, sourceID string, language string) (*sourceNodeToolResult, error) {
	rowQuery := sourceByUIDQuery
	queryValue := interface{}(sourceID)
	if numericID, ok := parsePostgreSQLToolNumericID(sourceID); ok {
		rowQuery = sourceByMDBIDQuery
		queryValue = numericID
	}

	row := db.QueryRowContext(ctx, rowQuery, language, queryValue)
	item, err := scanSourceNodeToolResult(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get_sources_by_source: source not found for source_id '%s'", sourceID)
		}
		return nil, fmt.Errorf("get_sources_by_source: source lookup failed: %w", err)
	}

	return &item, nil
}

func loadAuthorToolResult(ctx context.Context, db *sql.DB, authorID string, language string) (*authorToolResult, error) {
	author := &authorToolResult{}
	var err error

	if numericID, ok := parsePostgreSQLToolNumericID(authorID); ok {
		err = db.QueryRowContext(ctx, authorMetadataByMDBIDQuery, language, numericID).Scan(
			&author.MDBID,
			&author.Code,
			&author.Name,
			&author.FullName,
		)
	} else {
		err = db.QueryRowContext(ctx, authorMetadataByCodeQuery, language, authorID).Scan(
			&author.MDBID,
			&author.Code,
			&author.Name,
			&author.FullName,
		)
	}

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get_sources_by_author: author not found for author_id '%s'", authorID)
		}
		return nil, fmt.Errorf("get_sources_by_author: author lookup failed: %w", err)
	}

	return author, nil
}

func loadCollectionToolResult(ctx context.Context, db *sql.DB, collectionID string, language string) (*collectionToolResult, error) {
	rowQuery := collectionByUIDQuery
	queryValue := interface{}(collectionID)
	if numericID, ok := parsePostgreSQLToolNumericID(collectionID); ok {
		rowQuery = collectionByMDBIDQuery
		queryValue = numericID
	}

	row := db.QueryRowContext(ctx, rowQuery, language, consts.SEC_PUBLIC, queryValue)
	item, err := scanCollectionToolResult(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("get_content_units_by_collection: collection not found for collection_id '%s': %w", collectionID, sql.ErrNoRows)
		}
		return nil, fmt.Errorf("get_content_units_by_collection: collection lookup failed: %w", err)
	}

	return &item, nil
}

func loadContentUnitToolResult(ctx context.Context, db *sql.DB, contentUnitID string, language string) (*contentUnitToolResult, error) {
	rowQuery := contentUnitByUIDQuery
	queryValue := interface{}(contentUnitID)
	if numericID, ok := parsePostgreSQLToolNumericID(contentUnitID); ok {
		rowQuery = contentUnitByMDBIDQuery
		queryValue = numericID
	}

	row := db.QueryRowContext(ctx, rowQuery, language, consts.SEC_PUBLIC, queryValue)
	item, err := scanContentUnitToolResult(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, llm.NewRecoverableToolError("get_content_unit", fmt.Sprintf("content unit not found for content_unit_id '%s'", contentUnitID), "This may be a collection or source id, not a content unit id. Use get_collections or get_content_units_by_collection for collection ids, and get_sources_by_source or query_source_ai for source ids.")
		}
		return nil, fmt.Errorf("get_content_unit: content unit lookup failed: %w", err)
	}
	lecturersByUID, err := loadContentUnitLecturers(ctx, db, []string{item.UID}, language)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		llm.LogIfDeb(ctx, "get_content_unit: lecturer lookup failed, continuing without lecturers: %v", err)
		lecturersByUID = nil
	}
	item.Lecturers = lecturersByUID[item.UID]

	return &item, nil
}

func loadContentUnitLecturers(ctx context.Context, db *sql.DB, uids []string, language string) (map[string][]llm.ReasoningSearchLecturer, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	// Resolve the entire page at once; the source author is unrelated to the lecturer role.
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT cu.uid, p.uid, COALESCE(
    (SELECT NULLIF(BTRIM(name), '') FROM person_i18n WHERE person_id = p.id AND language = $2),
    (SELECT NULLIF(BTRIM(name), '') FROM person_i18n WHERE person_id = p.id AND language = 'en'),
    (SELECT NULLIF(BTRIM(name), '') FROM person_i18n WHERE person_id = p.id AND language = 'he'),
    '')
FROM content_units cu
JOIN content_units_persons cup ON cup.content_unit_id = cu.id
JOIN content_role_types role ON role.id = cup.role_id
JOIN persons p ON p.id = cup.person_id
WHERE cu.uid = ANY($1) AND cu.secure = $3 AND cu.published IS TRUE AND role.name = $4
ORDER BY cu.uid, p.uid`, pq.Array(uids), language, consts.SEC_PUBLIC, consts.CR_LECTURER)
	if err != nil {
		return nil, fmt.Errorf("content unit lecturer lookup failed: %w", err)
	}
	defer rows.Close()
	lecturers := map[string][]llm.ReasoningSearchLecturer{}
	for rows.Next() {
		var unitUID string
		var lecturer llm.ReasoningSearchLecturer
		if err := rows.Scan(&unitUID, &lecturer.UID, &lecturer.Name); err != nil {
			return nil, fmt.Errorf("content unit lecturer scan failed: %w", err)
		}
		if lecturer.Name != "" {
			lecturers[unitUID] = append(lecturers[unitUID], lecturer)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("content unit lecturer rows failed: %w", err)
	}
	return lecturers, nil
}

func loadContentUnitCollections(ctx context.Context, db *sql.DB, contentUnitMDBID int64, language string) ([]collectionToolResult, error) {
	rows, err := db.QueryContext(ctx, collectionsByContentUnitQuery, language, consts.SEC_PUBLIC, contentUnitMDBID)
	if err != nil {
		return nil, fmt.Errorf("get_content_unit: collections query failed: %w", err)
	}
	defer rows.Close()

	items := []collectionToolResult{}
	for rows.Next() {
		item, err := scanCollectionToolResult(rows)
		if err != nil {
			return nil, fmt.Errorf("get_content_unit: collections scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get_content_unit: collections rows failed: %w", err)
	}
	return items, nil
}

func loadContentUnitSources(ctx context.Context, db *sql.DB, contentUnitMDBID int64, language string) ([]sourceNodeToolResult, error) {
	rows, err := db.QueryContext(ctx, sourcesByContentUnitQuery, language, contentUnitMDBID)
	if err != nil {
		return nil, fmt.Errorf("get_content_unit: sources query failed: %w", err)
	}
	defer rows.Close()

	items := []sourceNodeToolResult{}
	for rows.Next() {
		item, err := scanSourceNodeToolResult(rows)
		if err != nil {
			return nil, fmt.Errorf("get_content_unit: sources scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get_content_unit: sources rows failed: %w", err)
	}
	return items, nil
}

func loadContentUnitTags(ctx context.Context, db *sql.DB, contentUnitMDBID int64, language string) ([]tagToolResult, error) {
	rows, err := db.QueryContext(ctx, tagsByContentUnitQuery, language, contentUnitMDBID)
	if err != nil {
		return nil, fmt.Errorf("get_content_unit: tags query failed: %w", err)
	}
	defer rows.Close()

	items := []tagToolResult{}
	for rows.Next() {
		item := tagToolResult{}
		if err := rows.Scan(&item.MDBID, &item.UID, &item.ParentUID, &item.Label); err != nil {
			return nil, fmt.Errorf("get_content_unit: tags scan failed: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get_content_unit: tags rows failed: %w", err)
	}
	return items, nil
}

func loadCollectionUIDsForContentUnit(ctx context.Context, db *sql.DB, contentUnitID string) ([]string, error) {
	rowQuery := collectionUIDsByContentUnitUIDQuery
	queryValue := interface{}(contentUnitID)
	if numericID, ok := parsePostgreSQLToolNumericID(contentUnitID); ok {
		rowQuery = collectionUIDsByContentUnitMDBIDQuery
		queryValue = numericID
	}

	rows, err := db.QueryContext(ctx, rowQuery, consts.SEC_PUBLIC, queryValue)
	if err != nil {
		return nil, fmt.Errorf("content unit collection lookup failed: %w", err)
	}
	defer rows.Close()

	collectionUIDs := []string{}
	for rows.Next() {
		var collectionUID string
		if err := rows.Scan(&collectionUID); err != nil {
			return nil, fmt.Errorf("content unit collection scan failed: %w", err)
		}
		collectionUID = strings.TrimSpace(collectionUID)
		if collectionUID == "" {
			continue
		}
		collectionUIDs = append(collectionUIDs, collectionUID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("content unit collection rows failed: %w", err)
	}
	return collectionUIDs, nil
}

func scanCollectionToolResult(scanner interface {
	Scan(dest ...interface{}) error
}) (collectionToolResult, error) {
	item := collectionToolResult{}
	err := scanner.Scan(
		&item.MDBID,
		&item.UID,
		&item.ContentType,
		&item.Name,
		&item.Description,
		&item.FilmDate,
		&item.StartDate,
		&item.EndDate,
		&item.SourceID,
		&item.Number,
		&item.ContentUnitsCount,
	)
	return item, err
}

func scanContentUnitToolResult(scanner interface {
	Scan(dest ...interface{}) error
}) (contentUnitToolResult, error) {
	item := contentUnitToolResult{}
	err := scanner.Scan(
		&item.MDBID,
		&item.UID,
		&item.ContentType,
		&item.Name,
		&item.Description,
		&item.FilmDate,
		&item.OriginalLanguage,
		&item.Duration,
	)
	return item, err
}

func scanSourceNodeToolResult(scanner interface {
	Scan(dest ...interface{}) error
}) (sourceNodeToolResult, error) {
	item := sourceNodeToolResult{}
	err := scanner.Scan(
		&item.MDBID,
		&item.UID,
		&item.ParentUID,
		&item.Type,
		&item.Name,
		&item.Description,
		&item.Year,
		&item.Number,
		&item.Position,
		&item.HasChildren,
	)
	return item, err
}

func reportCachedAvailableBooksPartialResults(ctx context.Context, cached string) {
	result := availableBooksToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportAvailableBookPartialResults(ctx, result.Items)
	}
}

func reportCachedSourcesByAuthorPartialResults(ctx context.Context, cached string) {
	result := sourcesByAuthorToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportSourcePartialResults(ctx, result.Items)
	}
}

func reportCachedSourcesBySourcePartialResults(ctx context.Context, cached string) {
	result := sourcesBySourceToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportSourceNodePartialResults(ctx, result.Items)
	}
}

func reportCachedCollectionsPartialResults(ctx context.Context, cached string) {
	result := collectionsToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportCollectionPartialResults(ctx, result.Items)
	}
}

func reportCachedContentUnitLookupPartialResults(ctx context.Context, cached string) {
	result := contentUnitLookupToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportContentUnitLookupPartialResults(ctx, result)
	}
}

func reportCachedContentUnitsByCollectionPartialResults(ctx context.Context, cached string) {
	result := contentUnitsByCollectionToolResult{}
	if json.Unmarshal([]byte(cached), &result) == nil {
		reportContentUnitsByCollectionPartialResults(ctx, result)
	}
}

func reportAvailableBookPartialResults(ctx context.Context, items []availableBookToolItem) {
	results := make([]llm.ReasoningSearchResult, 0, len(items))
	for _, item := range items {
		uid := strings.TrimSpace(item.SourceID)
		if uid == "" {
			continue
		}
		// get_available_books is broad navigation data. Only core author roots are
		// useful enough to seed PartialResults without flooding the classifier.
		switch strings.TrimSpace(item.AuthorID) {
		case "bs", "rh", "ar":
		default:
			continue
		}
		results = append(results, llm.ReasoningSearchResult{
			MDBUID:      uid,
			ResultType:  consts.ES_RESULT_TYPE_SOURCES,
			Title:       firstNonEmpty(item.SourceHE, item.SourceEN),
			ContentType: consts.CT_SOURCE,
		})
	}
	llm.ReportReasoningPartialResults(ctx, results)
}

func reportSourcePartialResults(ctx context.Context, items []sourceToolResult) {
	results := make([]llm.ReasoningSearchResult, 0, len(items))
	for _, item := range items {
		results = append(results, sourceToolResultToReasoningSearchResult(item))
	}
	llm.ReportReasoningPartialResults(ctx, results)
}

func reportSourceNodePartialResults(ctx context.Context, items []sourceNodeToolResult) {
	results := make([]llm.ReasoningSearchResult, 0, len(items))
	for _, item := range items {
		results = append(results, sourceNodeToolResultToReasoningSearchResult(item))
	}
	llm.ReportReasoningPartialResults(ctx, results)
}

func reportCollectionPartialResults(ctx context.Context, items []collectionToolResult) {
	results := make([]llm.ReasoningSearchResult, 0, len(items))
	for _, item := range items {
		uid := strings.TrimSpace(item.UID)
		if uid == "" {
			continue
		}
		results = append(results, llm.ReasoningSearchResult{
			MDBUID:           uid,
			ResultType:       consts.ES_RESULT_TYPE_COLLECTIONS,
			Title:            strings.TrimSpace(item.Name),
			Description:      item.Description,
			ContentType:      item.ContentType,
			Date:             firstNonEmpty(item.FilmDate, item.StartDate),
			IsGroupingResult: true,
		})
	}
	llm.ReportReasoningPartialResults(ctx, results)
}

func reportContentUnitLookupPartialResults(ctx context.Context, result contentUnitLookupToolResult) {
	reportContentUnitPartialResults(ctx, []contentUnitToolResult{result.ContentUnit})
	reportCollectionPartialResults(ctx, result.Collections)
	reportSourceNodePartialResults(ctx, result.Sources)
}

func reportContentUnitsByCollectionPartialResults(ctx context.Context, result contentUnitsByCollectionToolResult) {
	if result.Collection != nil {
		reportCollectionPartialResults(ctx, []collectionToolResult{*result.Collection})
	}
	reportContentUnitPartialResults(ctx, result.Items)
}

func reportContentUnitPartialResults(ctx context.Context, items []contentUnitToolResult) {
	results := make([]llm.ReasoningSearchResult, 0, len(items))
	for _, item := range items {
		uid := strings.TrimSpace(item.UID)
		if uid == "" {
			continue
		}
		results = append(results, llm.ReasoningSearchResult{
			MDBUID:           uid,
			ResultType:       consts.ES_RESULT_TYPE_UNITS,
			Title:            firstNonEmpty(item.Name, item.NameInCollection),
			Description:      item.Description,
			ContentType:      item.ContentType,
			Date:             item.FilmDate,
			OriginalLanguage: item.OriginalLanguage,
			Lecturers:        item.Lecturers,
		})
	}
	llm.ReportReasoningPartialResults(ctx, results)
}

func sourceToolResultToReasoningSearchResult(item sourceToolResult) llm.ReasoningSearchResult {
	return llm.ReasoningSearchResult{
		MDBUID:      strings.TrimSpace(item.UID),
		ResultType:  consts.ES_RESULT_TYPE_SOURCES,
		Title:       strings.TrimSpace(item.Name),
		Description: item.Description,
		ContentType: consts.CT_SOURCE,
		Date:        item.Year,
	}
}

func sourceNodeToolResultToReasoningSearchResult(item sourceNodeToolResult) llm.ReasoningSearchResult {
	return llm.ReasoningSearchResult{
		MDBUID:      strings.TrimSpace(item.UID),
		ResultType:  consts.ES_RESULT_TYPE_SOURCES,
		Title:       strings.TrimSpace(item.Name),
		Description: item.Description,
		ContentType: consts.CT_SOURCE,
		Date:        item.Year,
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func shouldIncludeAvailableBook(candidate availableBookCandidate, linkedUIDs map[string]struct{}) bool {
	if candidate.SourceID == candidate.AuthorID {
		return false
	}
	if candidate.ParentUID == candidate.AuthorID {
		return true
	}
	if candidate.AuthorID == "bs" &&
		candidate.GrandparentUID == candidate.AuthorID &&
		isPrefacesAvailableBookParent(candidate.ParentEN, candidate.ParentHE) {
		return true
	}
	if candidate.ParentUID == "" {
		return true
	}
	_, parentLinked := linkedUIDs[candidate.ParentUID]
	return !parentLinked
}

func isPrefacesAvailableBookParent(parentEN string, parentHE string) bool {
	return strings.EqualFold(strings.TrimSpace(parentEN), "Prefaces") ||
		strings.TrimSpace(parentHE) == "הקדמות"
}

func marshalToolResult(v interface{}) (string, error) {
	payload, err := llm.MarshalModelJSON(v)
	if err != nil {
		return "", fmt.Errorf("failed to marshal tool result: %w", err)
	}
	return string(payload), nil
}

func normalizePostgreSQLToolLanguage(language string) string {
	trimmed := strings.ToLower(strings.TrimSpace(language))
	if trimmed == "" {
		return consts.DEFAULT_UI_LANGUAGE
	}
	return trimmed
}

func normalizePostgreSQLToolLimit(limit int) int {
	if limit <= 0 {
		return defaultPostgreSQLToolLimit
	}
	if limit > maxPostgreSQLToolLimit {
		return maxPostgreSQLToolLimit
	}
	return limit
}

func parsePostgreSQLToolNumericID(rawID string) (int64, bool) {
	value, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func appendPostgreSQLToolQueryArg(args *[]interface{}, value interface{}) string {
	*args = append(*args, value)
	return fmt.Sprintf("$%d", len(*args))
}
