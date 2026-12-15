package vectorindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lib/pq"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/mdb"
)

// Doc is one document to index: a public transcript file of a public unit, or (FileUID empty until the segments
// name the media file) a unit archive-stt marked up from its sound only.
type Doc struct {
	UnitUID        string
	FileUID        string
	Language       string
	ContentType    string
	Date           string // yyyy-MM-dd or ""
	Title          string
	CollectionUIDs []string
	Untranscribed  bool
}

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
