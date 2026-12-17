package tools

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

// DefaultSiteURL is the public archive site that object links point to.
const DefaultSiteURL = "https://kabbalahmedia.info"

// SiteLinks builds public kabbalahmedia.info page links. The rules port canonicalLink from the frontend
// (kmedia-mdb src/helpers/links.js, routes in src/route/routes.jsx); keep them in step with it.
// An object without a page of its own gets an empty link, never the home page.
type SiteLinks struct {
	BaseURL string
}

// siteUILanguages are the languages the site accepts as the path prefix (LANG_UI_LANGUAGES in the frontend).
var siteUILanguages = map[string]bool{
	"he": true, "en": true, "ru": true, "es": true, "ar": true, "de": true,
	"ua": true, "it": true, "tr": true, "cs": true, "bg": true, "pt": true,
}

// unitPathPrefix is the frontend's mediaPrefix: unit content type -> section.
var unitPathPrefix = map[string]string{
	consts.CT_LESSON_PART:           "/lessons/cu/",
	consts.CT_LECTURE:               "/lessons/cu/",
	consts.CT_VIRTUAL_LESSON:        "/lessons/cu/",
	consts.CT_WOMEN_LESSON:          "/lessons/cu/",
	consts.CT_BLOG_POST:             "/lessons/cu/",
	consts.CT_KTAIM_NIVCHARIM:       "/lessons/cu/",
	consts.CT_VIDEO_PROGRAM_CHAPTER: "/programs/cu/",
	consts.CT_CLIP:                  "/programs/cu/",
	consts.CT_EVENT_PART:            "/events/cu/",
	consts.CT_FULL_LESSON:           "/events/cu/",
	consts.CT_FRIENDS_GATHERING:     "/events/cu/",
	consts.CT_MEAL:                  "/events/cu/",
	consts.CT_ARTICLE:               "/publications/articles/cu/",
}

// collectionPath is the frontend's collection mapping: collection content type -> page path prefix.
var collectionPath = map[string]string{
	consts.CT_DAILY_LESSON:       "/lessons/daily/c/",
	consts.CT_SPECIAL_LESSON:     "/lessons/daily/c/",
	consts.CT_VIRTUAL_LESSONS:    "/lessons/virtual/c/",
	consts.CT_LECTURE_SERIES:     "/lessons/lectures/c/",
	consts.CT_WOMEN_LESSONS:      "/lessons/women/c/",
	consts.CT_LESSONS_SERIES:     "/lessons/series/c/",
	consts.CT_VIDEO_PROGRAM:      "/programs/c/",
	consts.CT_CLIPS:              "/programs/c/",
	consts.CT_ARTICLES:           "/publications/articles/c/",
	consts.CT_FRIENDS_GATHERINGS: "/events/c/",
	consts.CT_MEALS:              "/events/c/",
	consts.CT_CONGRESS:           "/events/c/",
	"PUBLIC_EVENTS":              "/events/c/",
	consts.CT_HOLIDAY:            "/events/c/",
	consts.CT_PICNIC:             "/events/c/",
	consts.CT_UNITY_DAY:          "/events/c/",
	consts.CT_SONGS:              "/music/c/",
}

// eventCollectionTypes are the frontend's EVENT_TYPES.
var eventCollectionTypes = map[string]bool{
	consts.CT_CONGRESS:  true,
	consts.CT_HOLIDAY:   true,
	consts.CT_PICNIC:    true,
	consts.CT_UNITY_DAY: true,
	"PUBLIC_EVENTS":     true,
}

// authorPersonSlugs are the authors that have a person page.
var authorPersonSlugs = map[string]string{
	"ar": "ari",
	"bs": "baal-hasulam",
	"ml": "michael-laitman",
	"rb": "rabash",
	"rh": "rashbi",
}

// LinkCollection is what choosing a unit's canonical collection needs to know about each of its collections.
type LinkCollection struct {
	UID         string
	ContentType string
	StartDate   string
	EndDate     string
}

func (l SiteLinks) base() string {
	base := strings.TrimRight(strings.TrimSpace(l.BaseURL), "/")
	if base == "" {
		return DefaultSiteURL
	}
	return base
}

// UILanguage returns the path prefix language for a requested language: the site accepts only its UI languages.
func UILanguage(language string) string {
	language = strings.ToLower(strings.TrimSpace(language))
	if siteUILanguages[language] {
		return language
	}
	return consts.LANG_ENGLISH
}

func (l SiteLinks) page(language string, path string, query url.Values) string {
	link := l.base() + "/" + UILanguage(language) + path
	if encoded := query.Encode(); encoded != "" {
		link += "?" + encoded
	}
	return link
}

// CanonicalCollection picks the collection the site shows a unit in: the only one; else, with a daily lesson and
// an event, the event when the unit's film date is inside the event dates, otherwise the daily lesson; else the
// first one. Collections must be in the unit's collection order.
func CanonicalCollection(filmDate string, collections []LinkCollection) *LinkCollection {
	if len(collections) == 0 {
		return nil
	}
	if len(collections) == 1 {
		return &collections[0]
	}
	var daily, event *LinkCollection
	for i := range collections {
		c := &collections[i]
		if c.ContentType == consts.CT_DAILY_LESSON && daily == nil {
			daily = c
		}
		if eventCollectionTypes[c.ContentType] && event == nil {
			event = c
		}
	}
	if daily != nil && event != nil {
		date := dateOnly(filmDate)
		if date != "" && dateOnly(event.StartDate) != "" && dateOnly(event.EndDate) != "" &&
			date >= dateOnly(event.StartDate) && date <= dateOnly(event.EndDate) {
			return event
		}
		return daily
	}
	return &collections[0]
}

func dateOnly(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 10 {
		return value[:10]
	}
	return ""
}

// Unit links a content unit page. contentLanguage, when set, selects the media language on the page.
func (l SiteLinks) Unit(language, uid, contentType, filmDate string, collections []LinkCollection, contentLanguage string) string {
	if uid == "" {
		return ""
	}
	query := url.Values{}
	switch contentType {
	case consts.CT_ARTICLE:
		return l.page(language, "/publications/articles/cu/"+uid, query)
	case consts.CT_LIKUTIM:
		return l.page(language, "/likutim/"+uid, query)
	}
	if collection := CanonicalCollection(filmDate, collections); collection != nil {
		switch {
		case eventCollectionTypes[collection.ContentType]:
			return l.page(language, "/events/cu/"+uid, query)
		case collection.ContentType == consts.CT_LESSONS_SERIES:
			return l.page(language, "/lessons/series/cu/"+uid, query)
		case collection.ContentType == consts.CT_DAILY_LESSON:
			prefix, ok := unitPathPrefix[contentType]
			if !ok {
				return ""
			}
			query.Set("c", collection.UID)
			return l.page(language, prefix+uid, query)
		case collection.ContentType == consts.CT_SONGS:
			return l.page(language, fmt.Sprintf("/music/%s/cu/%s", collection.UID, uid), query)
		}
	}
	prefix, ok := unitPathPrefix[contentType]
	if !ok {
		return ""
	}
	if contentLanguage != "" {
		query.Set("language", contentLanguage)
	}
	return l.page(language, prefix+uid, query)
}

// Collection links a collection page.
func (l SiteLinks) Collection(language, uid, contentType string) string {
	prefix, ok := collectionPath[contentType]
	if uid == "" || !ok {
		return ""
	}
	return l.page(language, prefix+uid, url.Values{})
}

// Source links a library source; textLanguage, when set, selects the language of the text.
func (l SiteLinks) Source(language, uid, textLanguage string) string {
	if uid == "" {
		return ""
	}
	query := url.Values{}
	if textLanguage != "" {
		query.Set("source_language", textLanguage)
	}
	return l.page(language, "/sources/"+uid, query)
}

// Tag links a topic page.
func (l SiteLinks) Tag(language, uid string) string {
	if uid == "" {
		return ""
	}
	return l.page(language, "/topics/"+uid, url.Values{})
}

// BlogPost links the site's own page of a blog post.
func (l SiteLinks) BlogPost(language, blogName string, wpID int64) string {
	if blogName == "" || wpID <= 0 {
		return ""
	}
	return l.page(language, fmt.Sprintf("/publications/blog/%s/%d", blogName, wpID), url.Values{})
}

// Tweet links a tweet on Twitter: the site has no page per tweet.
func (l SiteLinks) Tweet(username, twitterID string) string {
	if username == "" || twitterID == "" {
		return ""
	}
	return fmt.Sprintf("https://twitter.com/%s/status/%s", url.PathEscape(username), url.PathEscape(twitterID))
}

// Person links an author's person page; only a few authors have one.
func (l SiteLinks) Person(language, authorCode string) string {
	slug, ok := authorPersonSlugs[strings.ToLower(strings.TrimSpace(authorCode))]
	if !ok {
		return ""
	}
	return l.page(language, "/persons/"+slug, url.Values{})
}

// FileURL links a public file on the CDN.
func FileURL(fileUID, fileName string) string {
	if fileUID == "" {
		return ""
	}
	ext := ""
	if dot := strings.LastIndex(fileName, "."); dot >= 0 && dot < len(fileName)-1 && !strings.ContainsAny(fileName[dot:], "/ ") {
		ext = fileName[dot:]
	}
	return consts.CDN + fileUID + ext
}
