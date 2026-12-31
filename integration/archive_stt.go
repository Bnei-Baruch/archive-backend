package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/pkg/errors"
)

const (
	ARCHIVE_STT_MAX_BODY  = 32 << 20 // bytes; the list of units is ~700 KB
	ARCHIVE_STT_UNITS_TTL = time.Minute
)

// ArchiveSttService is archive-stt (markup of content units' media): the heard words of content units with no
// transcript, for their content in the index.
type ArchiveSttService interface {
	// ContentUnits are the content units whose markup has no transcript: uid -> its language -> true.
	// Kept for a minute, don't change the map.
	ContentUnits(ctx context.Context) (map[string]map[string]bool, error)
	// Content is the content unit's heard words as plain text, paragraphs apart by an empty line.
	Content(ctx context.Context, uid, language string) (string, error)
}

type DefaultArchiveSttService struct {
	client  *http.Client
	baseUrl string

	mutex   sync.Mutex
	units   map[string]map[string]bool
	unitsAt time.Time
}

func NewArchiveSttService(url string) ArchiveSttService {
	return &DefaultArchiveSttService{
		baseUrl: url,
		client:  &http.Client{}, // the timeout is the caller's: context
	}
}

func (s *DefaultArchiveSttService) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseUrl+path, nil)
	if err != nil {
		return nil, errors.Wrap(err, "http.NewRequest")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "client.Do")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("archive-stt %s: %s", path, resp.Status)
	}
	body, err := ioutil.ReadAll(io.LimitReader(resp.Body, ARCHIVE_STT_MAX_BODY+1))
	if err != nil {
		return nil, errors.Wrap(err, "ioutil.ReadAll")
	}
	if len(body) > ARCHIVE_STT_MAX_BODY {
		return nil, errors.Errorf("archive-stt %s: response is over %d bytes", path, ARCHIVE_STT_MAX_BODY)
	}
	return body, nil
}

func (s *DefaultArchiveSttService) ContentUnits(ctx context.Context) (map[string]map[string]bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.units != nil && time.Since(s.unitsAt) < ARCHIVE_STT_UNITS_TTL {
		return s.units, nil
	}
	body, err := s.get(ctx, "/cus")
	if err != nil {
		return nil, err
	}
	var units []struct {
		UID      string `json:"uid"`
		Language string `json:"language"`
	}
	if err := json.Unmarshal(body, &units); err != nil {
		return nil, errors.Wrap(err, "json.Unmarshal")
	}
	out := make(map[string]map[string]bool, len(units))
	for _, l := range units {
		if out[l.UID] == nil {
			out[l.UID] = make(map[string]bool)
		}
		out[l.UID][l.Language] = true
	}
	s.units, s.unitsAt = out, time.Now()
	return out, nil
}

func (s *DefaultArchiveSttService) Content(ctx context.Context, uid, language string) (string, error) {
	body, err := s.get(ctx, fmt.Sprintf("/cus/%s/content?lang=%s", url.PathEscape(uid), url.QueryEscape(language)))
	if err != nil {
		return "", err
	}
	return string(body), nil
}
