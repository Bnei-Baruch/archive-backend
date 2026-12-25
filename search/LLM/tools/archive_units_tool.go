package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	archiveUnitsToolName = "get_units"
	archiveUnitsMaxUIDs  = 20
)

// ArchiveUnitsTool returns public content units in a batch, with their collections, sources, topics, lecturers,
// available languages, optional files, and site links.
type ArchiveUnitsTool struct {
	db    *sql.DB
	links SiteLinks
}

func NewArchiveUnitsTool(db *sql.DB, links SiteLinks) *ArchiveUnitsTool {
	return &ArchiveUnitsTool{db: db, links: links}
}

type archiveUnitsArgs struct {
	UIDs          []string `json:"uids"`
	Language      string   `json:"language"`
	IncludeFiles  bool     `json:"include_files"`
	FileLanguages []string `json:"file_languages"`
}

type archiveFile struct {
	UID      string  `json:"uid"`
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Language string  `json:"language,omitempty"`
	MimeType string  `json:"mime_type,omitempty"`
	Size     int64   `json:"size_bytes,omitempty"`
	Duration float64 `json:"duration_seconds,omitempty"`
	URL      string  `json:"url"`
}

type archiveUnit struct {
	UID              string                        `json:"uid"`
	ContentType      string                        `json:"content_type"`
	Title            string                        `json:"title,omitempty"`
	Description      string                        `json:"description,omitempty"`
	Date             string                        `json:"date,omitempty"`
	Duration         float64                       `json:"duration_seconds,omitempty"`
	OriginalLanguage string                        `json:"original_language,omitempty"`
	URL              string                        `json:"url,omitempty"`
	Collections      []archiveRef                  `json:"collections,omitempty"`
	Sources          []archiveRef                  `json:"sources,omitempty"`
	Tags             []archiveRef                  `json:"tags,omitempty"`
	Lecturers        []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	TextLanguages    []string                      `json:"text_languages,omitempty"`
	MediaLanguages   []string                      `json:"media_languages,omitempty"`
	Files            []archiveFile                 `json:"files,omitempty"`
}

type archiveUnitsOutput struct {
	Units    []archiveUnit `json:"units"`
	NotFound []string      `json:"not_found,omitempty"`
}

func (t *ArchiveUnitsTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:  archiveUnitsToolName,
		Title: "Get content unit details",
		Description: "Details of content units (lessons, programs, clips, articles, ...) by uid, in one batch: title, " +
			"description, type, date, duration, collections, library sources, topics, lecturers, languages with text " +
			"(transcript) and media, page url; optionally public media and document files with download links.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"uids": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"minItems":    1,
					"maxItems":    archiveUnitsMaxUIDs,
					"description": fmt.Sprintf("Content unit uids (type content_unit in search results), at most %d.", archiveUnitsMaxUIDs),
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Language of titles, descriptions, and links (he, en, ru, es, ...). Default en.",
				},
				"include_files": map[string]interface{}{
					"type":        "boolean",
					"description": "Also list public files (video, audio, text, subtitles, sheets) with CDN links.",
				},
				"file_languages": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "With include_files: only files in these languages. Default: all languages.",
				},
			},
			"required":             []string{"uids"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveUnitsTool) UsageExplanation() string {
	return t.Definition().Description
}

func (t *ArchiveUnitsTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	args := archiveUnitsArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveUnitsToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call get_units with an object, for example {"uids":["SqitMBzR"],"language":"he"}.`)
	}
	uids := []string{}
	for _, uid := range args.UIDs {
		uids = appendUniqueStrings(uids, strings.TrimSpace(uid))
	}
	if len(uids) == 0 {
		return "", llm.NewRecoverableToolError(archiveUnitsToolName, "uids is required", "Pass content unit uids from search results.")
	}
	if len(uids) > archiveUnitsMaxUIDs {
		return "", llm.NewRecoverableToolError(archiveUnitsToolName, fmt.Sprintf("at most %d uids per call", archiveUnitsMaxUIDs), "Split the uids into several calls.")
	}
	if t.db == nil {
		return "", fmt.Errorf("get_units: db is nil")
	}
	language := normalizePostgreSQLToolLanguage(args.Language)

	units, err := loadArchiveUnits(ctx, t.db, uids, language)
	if err != nil {
		return "", err
	}
	unitIDs := make([]int64, 0, len(units))
	foundUIDs := make([]string, 0, len(units))
	for _, unit := range units {
		unitIDs = append(unitIDs, unit.ID)
		foundUIDs = append(foundUIDs, unit.UID)
	}
	collections, err := loadArchiveUnitCollections(ctx, t.db, unitIDs, language)
	if err != nil {
		return "", err
	}
	sources, err := loadArchiveUnitSources(ctx, t.db, unitIDs, language)
	if err != nil {
		return "", err
	}
	tags, err := loadArchiveUnitTags(ctx, t.db, unitIDs, language)
	if err != nil {
		return "", err
	}
	lecturers, err := loadContentUnitLecturers(ctx, t.db, foundUIDs, language)
	if err != nil {
		return "", err
	}
	textLanguages, mediaLanguages, err := loadArchiveUnitLanguages(ctx, t.db, unitIDs)
	if err != nil {
		return "", err
	}
	var files map[int64][]archiveFileMeta
	if args.IncludeFiles {
		fileLanguages := []string{}
		for _, l := range args.FileLanguages {
			fileLanguages = appendUniqueStrings(fileLanguages, strings.ToLower(strings.TrimSpace(l)))
		}
		if files, err = loadArchiveUnitFiles(ctx, t.db, unitIDs, fileLanguages); err != nil {
			return "", err
		}
	}

	output := archiveUnitsOutput{Units: []archiveUnit{}}
	for _, uid := range uids {
		unit, ok := units[uid]
		if !ok {
			output.NotFound = append(output.NotFound, uid)
			continue
		}
		item := archiveUnit{
			UID:              unit.UID,
			ContentType:      unit.ContentType,
			Title:            unit.Title,
			Description:      unit.Description,
			Date:             dateOnly(unit.FilmDate),
			Duration:         unit.Duration,
			OriginalLanguage: unit.OriginalLanguage,
			Lecturers:        lecturers[unit.UID],
			TextLanguages:    textLanguages[unit.ID],
			MediaLanguages:   mediaLanguages[unit.ID],
		}
		item.Collections, item.URL = archiveUnitCollectionsAndURL(t.links, language, unit, collections[unit.ID], "")
		for _, source := range sources[unit.ID] {
			item.Sources = append(item.Sources, archiveRef{UID: source.UID, Title: source.Title, URL: t.links.Source(language, source.UID, "")})
		}
		for _, tag := range tags[unit.ID] {
			item.Tags = append(item.Tags, archiveRef{UID: tag.UID, Title: tag.Title, URL: t.links.Tag(language, tag.UID)})
		}
		for _, f := range files[unit.ID] {
			item.Files = append(item.Files, archiveFile{
				UID:      f.UID,
				Name:     f.Name,
				Type:     f.Type,
				Language: f.Language,
				MimeType: f.MimeType,
				Size:     f.Size,
				Duration: f.Duration,
				URL:      FileURL(f.UID, f.Name),
			})
		}
		output.Units = append(output.Units, item)
	}
	return marshalToolResult(output)
}
