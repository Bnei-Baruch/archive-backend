package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"
)

type AssetsService interface {
	Doc2Text(ctx context.Context, uid string) (string, error)
	Prepare(uids []string) (bool, map[string]int, error)
}

type DefaultAssetsService struct {
	client  *http.Client
	baseUrl string
}

func NewAssetsService(url string) AssetsService {
	return NewDefaultAssetsService(url, 600*time.Second)
}

// NewDefaultAssetsService is the archive-unzip client with its Doc2HTML too; timeout bounds one request.
func NewDefaultAssetsService(url string, timeout time.Duration) *DefaultAssetsService {
	return &DefaultAssetsService{
		baseUrl: url,
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

// Doc2HTML is a document file as the site shows it (archive-unzip doc2html, cached there per file uid).
func (s *DefaultAssetsService) Doc2HTML(ctx context.Context, fileUID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.baseUrl, "/")+"/doc2html/"+url.PathEscape(fileUID), nil)
	if err != nil {
		return "", fmt.Errorf("http.NewRequestWithContext: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("client.Do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.Errorf("doc2html %d %s", resp.StatusCode, resp.Status)
	}
	body, err := ioutil.ReadAll(io.LimitReader(resp.Body, maxDoc2HTMLBytes))
	if err != nil {
		return "", fmt.Errorf("ioutil.ReadAll: %w", err)
	}
	return string(body), nil
}

// maxDoc2HTMLBytes caps one document (the largest books are a few MiB of HTML).
const maxDoc2HTMLBytes = 32 << 20

func (s *DefaultAssetsService) Doc2Text(ctx context.Context, uid string) (string, error) {
	return s.fetchText(ctx, "doc2text", uid)
}

// PDF2Text is a PDF file's text (archive-unzip pdf2text: pdftotext, OCR when that gives nothing usable).
func (s *DefaultAssetsService) PDF2Text(ctx context.Context, uid string) (string, error) {
	return s.fetchText(ctx, "pdf2text", uid)
}

func (s *DefaultAssetsService) fetchText(ctx context.Context, endpoint, uid string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseUrl+"/"+endpoint+"/"+uid, nil)
	if err != nil {
		return "", fmt.Errorf("http.NewRequestWithContext: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("client.Do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.Errorf("%d %s", resp.StatusCode, resp.Status)
	}

	bodyBytes, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("ioutil.ReadAll: %w", err)
	}

	return string(bodyBytes), nil
}

type unzipResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *DefaultAssetsService) Prepare(uids []string) (bool, map[string]int, error) {
	resp, err := s.client.Get(fmt.Sprintf("%s/prepare/%s", s.baseUrl, strings.Join(uids, ",")))
	if err != nil {
		return false, nil, errors.Wrap(err, "client.Get")
	}
	if resp.StatusCode != http.StatusOK {
		return false, nil, errors.Errorf("%d %s", resp.StatusCode, resp.Status)
	}

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return false, nil, errors.Wrap(err, "ioutil.ReadAll")
	}

	var data []unzipResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return false, nil, errors.Wrap(err, "json.Unmarshal")
	}

	if len(data) != len(uids) {
		return false, nil, errors.Errorf("Response length mismatch. Expected %d, got %d", len(uids), len(data))
	}

	backoff := false
	successMap := make(map[string]int, len(uids))
	var errs []string
	for i, subResponse := range data {
		successMap[uids[i]] = subResponse.Code
		if subResponse.Code == http.StatusServiceUnavailable {
			backoff = true
		} else if subResponse.Code != http.StatusOK {
			// Don't repeat request, continue.
			errs = append(errs, subResponse.Message)
		}
	}
	//if len(errs) > 0 {
	//	log.Warn(strings.Join(errors, ","))
	//}

	return backoff, successMap, nil
}
