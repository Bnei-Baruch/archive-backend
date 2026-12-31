package es

import (
	"context"
	"sync/atomic"
	"time"

	log "github.com/Sirupsen/logrus"

	"github.com/Bnei-Baruch/archive-backend/integration"
)

// Limits of waiting for archive-stt: of one request, and of all failed requests of one indexing together. After the
// second one archive-stt is not asked any more in this indexing, so an outage doesn't stop the events queue.
const (
	STT_REINDEX_TIMEOUT      = 60 * time.Second
	STT_REINDEX_MAX_FAILURES = 10 * time.Minute
	STT_EVENT_TIMEOUT        = 5 * time.Second
	STT_EVENT_MAX_FAILURES   = 10 * time.Second
)

// heardWords are the heard words (archive-stt) of content units with no transcript, for one indexing.
// archive-stt is optional: when it fails, units are indexed without the words, or with those they had in the index.
type heardWords struct {
	service     integration.ArchiveSttService // nil: not configured
	scope       Scope                         // of the event; empty for reindex
	timeout     time.Duration
	maxFailures time.Duration

	units map[string]map[string]bool   // uid -> language -> true: archive-stt has words for these. nil: unknown
	ready map[string]map[string]string // uid -> language -> words, known before the units are removed from the index

	failedFor int64 // nanoseconds spent on failed requests. Atomic, as the counters: units are indexed in parallel
	indexed   int64
	empty     int64
	failed    int64
}

// heardDoc is a document in the index with no transcript, before it is removed.
type heardDoc struct {
	uid      string
	language string
	content  string
}

func makeHeardWords(service integration.ArchiveSttService, scope Scope, timeout, maxFailures time.Duration) *heardWords {
	h := &heardWords{service: service, scope: scope, timeout: timeout, maxFailures: maxFailures}
	if service == nil {
		return h
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	units, err := service.ContentUnits(ctx)
	if err != nil {
		h.failedFor = int64(time.Since(start))
		log.Errorf("Content Units Index - archive-stt content units, indexing without new heard words: %+v", err)
		return h
	}
	h.units = units
	return h
}

// prepare gets the words of documents that are about to be removed and added again: asking after the removal would
// hide the unit from search while archive-stt answers, and lose its words when it doesn't.
func (h *heardWords) prepare(docs []heardDoc) {
	h.ready = make(map[string]map[string]string)
	for _, doc := range docs {
		content := doc.content
		if h.units != nil {
			if !h.units[doc.uid][doc.language] {
				continue // archive-stt has no words for it (any more)
			}
			if words, ok := h.fetch(doc.uid, doc.language); ok {
				content = words
			}
		}
		if h.ready[doc.uid] == nil {
			h.ready[doc.uid] = make(map[string]string)
		}
		h.ready[doc.uid][doc.language] = content
	}
}

// content is the unit's heard words, empty if there are none.
func (h *heardWords) content(uid, language string) string {
	words, ok := h.ready[uid][language]
	if !ok && h.units[uid][language] {
		words, _ = h.fetch(uid, language)
	}
	if words != "" {
		atomic.AddInt64(&h.indexed, 1)
	}
	return words
}

func (h *heardWords) fetch(uid, language string) (string, bool) {
	if time.Duration(atomic.LoadInt64(&h.failedFor)) >= h.maxFailures {
		atomic.AddInt64(&h.failed, 1)
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()
	start := time.Now()
	words, err := h.service.Content(ctx, uid, language)
	if err != nil {
		atomic.AddInt64(&h.failedFor, int64(time.Since(start)))
		atomic.AddInt64(&h.failed, 1)
		log.Warnf("Content Units Index - archive-stt content %s %s: %+v", uid, language, err)
		return "", false
	}
	if words == "" {
		atomic.AddInt64(&h.empty, 1)
		log.Warnf("Content Units Index - archive-stt content empty: %s %s", uid, language)
	}
	return words, true
}

// report logs the totals, as an error if some words are missing or could not be refreshed.
func (h *heardWords) report() {
	if h.service == nil {
		return
	}
	logf := log.Infof
	if h.units == nil || h.failed > 0 {
		logf = log.Errorf
	}
	logf("Content Units Index - archive-stt: %d documents with heard words, %d empty, %d failed, list of units received: %t.",
		h.indexed, h.empty, h.failed, h.units != nil)
}
