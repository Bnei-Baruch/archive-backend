package tools

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

func TestSiteLinksUnit(t *testing.T) {
	links := SiteLinks{}
	daily := LinkCollection{UID: "daily001", ContentType: consts.CT_DAILY_LESSON}
	congress := LinkCollection{UID: "congr001", ContentType: consts.CT_CONGRESS, StartDate: "2014-07-12", EndDate: "2014-07-16"}

	cases := []struct {
		name        string
		contentType string
		filmDate    string
		collections []LinkCollection
		contentLang string
		want        string
	}{
		{"article", consts.CT_ARTICLE, "", []LinkCollection{daily}, "", "https://kabbalahmedia.info/he/publications/articles/cu/uid00001"},
		{"likutim", consts.CT_LIKUTIM, "", nil, "", "https://kabbalahmedia.info/he/likutim/uid00001"},
		{"daily lesson part", consts.CT_LESSON_PART, "", []LinkCollection{daily}, "", "https://kabbalahmedia.info/he/lessons/cu/uid00001?c=daily001"},
		{"inside event dates", consts.CT_LESSON_PART, "2014-07-14", []LinkCollection{daily, congress}, "", "https://kabbalahmedia.info/he/events/cu/uid00001"},
		{"outside event dates", consts.CT_LESSON_PART, "2014-08-01", []LinkCollection{daily, congress}, "", "https://kabbalahmedia.info/he/lessons/cu/uid00001?c=daily001"},
		{"lessons series", consts.CT_LESSON_PART, "", []LinkCollection{{UID: "series01", ContentType: consts.CT_LESSONS_SERIES}}, "", "https://kabbalahmedia.info/he/lessons/series/cu/uid00001"},
		{"song", consts.CT_SONG, "", []LinkCollection{{UID: "songs001", ContentType: consts.CT_SONGS}}, "", "https://kabbalahmedia.info/he/music/songs001/cu/uid00001"},
		{"program with language", consts.CT_VIDEO_PROGRAM_CHAPTER, "", []LinkCollection{{UID: "prog0001", ContentType: consts.CT_VIDEO_PROGRAM}}, "ru", "https://kabbalahmedia.info/he/programs/cu/uid00001?language=ru"},
		{"no page", consts.CT_KITEI_MAKOR, "", nil, "", ""},
		{"no page in a daily lesson", consts.CT_RESEARCH_MATERIAL, "", []LinkCollection{daily}, "", ""},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, links.Unit("he", "uid00001", tc.contentType, tc.filmDate, tc.collections, tc.contentLang), tc.name)
	}
}

func TestSiteLinksOtherObjects(t *testing.T) {
	links := SiteLinks{BaseURL: "https://example.org/"}
	require.Equal(t, "https://example.org/ru/lessons/daily/c/c0000001", links.Collection("ru", "c0000001", consts.CT_DAILY_LESSON))
	require.Equal(t, "https://example.org/ru/events/c/c0000001", links.Collection("ru", "c0000001", consts.CT_HOLIDAY))
	require.Equal(t, "", links.Collection("ru", "c0000001", consts.CT_CHILDREN_LESSONS))
	require.Equal(t, "https://example.org/en/sources/s0000001?source_language=he", links.Source("xx", "s0000001", "he"))
	require.Equal(t, "https://example.org/ua/topics/t0000001", links.Tag("ua", "t0000001"))
	require.Equal(t, "https://example.org/ru/publications/blog/laitman-ru/12345", links.BlogPost("ru", "laitman-ru", 12345))
	require.Equal(t, "https://twitter.com/laitman/status/42", links.Tweet("laitman", "42"))
	require.Equal(t, "https://example.org/he/persons/baal-hasulam", links.Person("he", "bs"))
	require.Equal(t, "", links.Person("he", "vk"))
	require.Equal(t, consts.CDN+"f0000001.mp3", FileURL("f0000001", "heb_lesson.mp3"))
	require.Equal(t, consts.CDN+"f0000001", FileURL("f0000001", "no extension"))
}

func TestUILanguage(t *testing.T) {
	require.Equal(t, "ua", UILanguage("UA"))
	require.Equal(t, "en", UILanguage("uk"))
	require.Equal(t, "en", UILanguage(""))
}

func TestTimeFormats(t *testing.T) {
	require.Equal(t, "0s", HumanReadableTime(0))
	require.Equal(t, "41s", HumanReadableTime(41.9))
	require.Equal(t, "10m41s", HumanReadableTime(641))
	require.Equal(t, "1h2m", HumanReadableTime(3720))
	require.Equal(t, "0:05", ClockTime(5))
	require.Equal(t, "10:41", ClockTime(641))
	require.Equal(t, "1:02:05", ClockTime(3725))
}

func TestWithTextPlaceAndMediaTime(t *testing.T) {
	page := "https://kabbalahmedia.info/he/lessons/cu/abc?c=daily"
	require.Equal(t, page, WithTextPlace(page, "LESSON_PART", "  "))
	link := WithTextPlace(page, "ARTICLE", "one two")
	require.Equal(t, "https://kabbalahmedia.info/he/lessons/cu/abc?c=daily&highlightAll=true&srchend=one+two&srchstart=one+two", link)
	start := 5.0
	require.Equal(t, page, WithMediaTime(page, nil, nil))
	require.Equal(t, "https://kabbalahmedia.info/he/lessons/cu/abc?c=daily&sstart=5s", WithMediaTime(page, &start, nil))
}
