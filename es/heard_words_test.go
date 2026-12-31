package es

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeStt struct {
	units   map[string]map[string]bool // nil: fails
	content map[string]string          // no key: fails
	delay   time.Duration              // of a failure
	asked   []string
}

func (f *fakeStt) ContentUnits(ctx context.Context) (map[string]map[string]bool, error) {
	if f.units == nil {
		return nil, errors.New("down")
	}
	return f.units, nil
}

func (f *fakeStt) Content(ctx context.Context, uid, language string) (string, error) {
	f.asked = append(f.asked, uid+language)
	if words, ok := f.content[uid+language]; ok {
		return words, nil
	}
	time.Sleep(f.delay)
	return "", errors.New("down")
}

func he(uids ...string) map[string]map[string]bool {
	units := make(map[string]map[string]bool)
	for _, uid := range uids {
		units[uid] = map[string]bool{"he": true}
	}
	return units
}

func eventWords(f *fakeStt, docs ...heardDoc) *heardWords {
	h := makeHeardWords(f, Scope{ContentUnitUID: "a"}, time.Second, 10*time.Millisecond)
	h.prepare(docs)
	return h
}

func TestHeardWordsAreFetchedBeforeRemoval(t *testing.T) {
	r := require.New(t)
	f := &fakeStt{units: he("a", "new"), content: map[string]string{"ahe": "words", "newhe": "new words"}}
	h := eventWords(f, heardDoc{"a", "he", "old"}, heardDoc{"a", "ru", ""})
	r.Equal([]string{"ahe"}, f.asked)

	r.Equal("words", h.content("a", "he"))
	r.Equal("", h.content("a", "ru"))
	r.Equal([]string{"ahe"}, f.asked, "not asked again")
	r.Equal("new words", h.content("new", "he"), "a unit that was not in the index")
	r.EqualValues(2, h.indexed)
	r.EqualValues(0, h.failed)
}

func TestHeardWordsAreKeptWhenArchiveSttFails(t *testing.T) {
	r := require.New(t)
	f := &fakeStt{units: he("a")}
	h := eventWords(f, heardDoc{"a", "he", "old"})
	r.Equal("old", h.content("a", "he"))
	r.EqualValues(1, h.failed)

	h = eventWords(&fakeStt{}, heardDoc{"a", "he", "old"})
	r.Nil(h.units)
	r.Equal("old", h.content("a", "he"), "the list of units failed")
	r.Equal("", h.content("new", "he"))
}

func TestHeardWordsAreDroppedWhenArchiveSttHasNone(t *testing.T) {
	r := require.New(t)
	f := &fakeStt{units: he("b"), content: map[string]string{"bhe": ""}}
	h := eventWords(f, heardDoc{"a", "he", "old"}, heardDoc{"b", "he", "old"})
	r.Equal("", h.content("a", "he"), "not in the list any more")
	r.Equal("", h.content("b", "he"), "empty now")
	r.EqualValues(1, h.empty)
	r.EqualValues(0, h.indexed)
}

func TestHeardWordsStopAskingAfterMaxFailures(t *testing.T) {
	r := require.New(t)
	f := &fakeStt{units: he("a", "b", "c"), delay: 15 * time.Millisecond}
	h := eventWords(f, heardDoc{"a", "he", "1"}, heardDoc{"b", "he", "2"}, heardDoc{"c", "he", "3"})
	r.Equal([]string{"ahe"}, f.asked)
	r.EqualValues(3, h.failed)
	r.Equal("3", h.content("c", "he"))
}

func TestHeardWordsNotConfigured(t *testing.T) {
	h := makeHeardWords(nil, Scope{}, time.Second, time.Second)
	require.Equal(t, "", h.content("a", "he"))
	h.report()
}
