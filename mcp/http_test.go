package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestHandler(t *testing.T, opts HTTPOptions) *HTTPHandler {
	t.Helper()
	handler, err := NewHTTPHandler(newTestServer(t, Options{}), opts)
	require.NoError(t, err)
	return handler
}

func post(handler http.Handler, body string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.RemoteAddr = "203.0.113.5:1234"
	request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

const pingMessage = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

func TestHTTPPostAndNotification(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{})

	recorder := post(handler, pingMessage, nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{}}`, recorder.Body.String())

	recorder = post(handler, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	require.Equal(t, http.StatusAccepted, recorder.Code)
	require.Empty(t, recorder.Body.String())
}

func TestHTTPMethods(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{})
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(method, "/mcp", nil))
		require.Equal(t, http.StatusMethodNotAllowed, recorder.Code, method)
		require.Equal(t, "POST, OPTIONS", recorder.Header().Get("Allow"))
	}
}

func TestHTTPOriginCheck(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{AllowedOrigins: []string{"https://app.example/"}})

	require.Equal(t, http.StatusOK, post(handler, pingMessage, nil).Code, "no Origin: non-browser client")
	require.Equal(t, http.StatusForbidden, post(handler, pingMessage, map[string]string{"Origin": "https://evil.example"}).Code)

	recorder := post(handler, pingMessage, map[string]string{"Origin": "https://APP.example"})
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "https://APP.example", recorder.Header().Get("Access-Control-Allow-Origin"))

	preflight := httptest.NewRequest(http.MethodOptions, "/mcp", nil)
	preflight.Header.Set("Origin", "https://app.example")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, preflight)
	require.Equal(t, http.StatusNoContent, recorder.Code)
	require.Contains(t, recorder.Header().Get("Access-Control-Allow-Headers"), "Mcp-Protocol-Version")

	any := newTestHandler(t, HTTPOptions{AllowedOrigins: []string{"*"}})
	require.Equal(t, http.StatusOK, post(any, pingMessage, map[string]string{"Origin": "https://evil.example"}).Code)
}

func TestHTTPProtocolVersionHeader(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{})
	require.Equal(t, http.StatusOK, post(handler, pingMessage, map[string]string{"Mcp-Protocol-Version": "2025-06-18"}).Code)
	require.Equal(t, http.StatusBadRequest, post(handler, pingMessage, map[string]string{"Mcp-Protocol-Version": "2030-01-01"}).Code)
}

func TestHTTPBodyLimit(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{MaxBodyBytes: 16})
	require.Equal(t, http.StatusRequestEntityTooLarge, post(handler, pingMessage, nil).Code)
}

func TestHTTPRateLimit(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{RequestsPerMinute: 2})
	require.Equal(t, http.StatusOK, post(handler, pingMessage, nil).Code)
	require.Equal(t, http.StatusOK, post(handler, pingMessage, nil).Code)
	recorder := post(handler, pingMessage, nil)
	require.Equal(t, http.StatusTooManyRequests, recorder.Code)
	require.NotEmpty(t, recorder.Header().Get("Retry-After"))
	// An untrusted peer cannot pick another IP through a forwarding header.
	require.Equal(t, http.StatusTooManyRequests, post(handler, pingMessage, map[string]string{"X-Forwarded-For": "198.51.100.1"}).Code)
	// Another client has its own budget.
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(pingMessage))
	request.RemoteAddr = "198.51.100.1:1"
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
}

func TestRateLimiterWindow(t *testing.T) {
	limiter := newIPRateLimiter(1, time.Minute)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ok, _ := limiter.allow("a", now)
	require.True(t, ok)
	ok, retry := limiter.allow("a", now.Add(10*time.Second))
	require.False(t, ok)
	require.Equal(t, 50*time.Second, retry)
	ok, _ = limiter.allow("b", now.Add(10*time.Second))
	require.True(t, ok)
	ok, _ = limiter.allow("a", now.Add(61*time.Second))
	require.True(t, ok)
}

func TestClientIP(t *testing.T) {
	handler := newTestHandler(t, HTTPOptions{})
	request := func(remote string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.RemoteAddr = remote
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		return r
	}
	require.Equal(t, "203.0.113.5", handler.clientIP(request("203.0.113.5:1", map[string]string{"X-Forwarded-For": "1.2.3.4"})))
	require.Equal(t, "1.2.3.4", handler.clientIP(request("172.17.0.1:1", map[string]string{"X-Forwarded-For": "9.9.9.9, 1.2.3.4"})))
	require.Equal(t, "9.9.9.9", handler.clientIP(request("127.0.0.1:1", map[string]string{"X-Forwarded-For": "9.9.9.9, 172.17.0.2"})))
	require.Equal(t, "5.6.7.8", handler.clientIP(request("127.0.0.1:1", map[string]string{"X-Real-IP": "5.6.7.8"})))
	require.Equal(t, "127.0.0.1", handler.clientIP(request("127.0.0.1:1", nil)))
}
