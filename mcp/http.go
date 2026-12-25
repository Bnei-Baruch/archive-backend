package mcp

import (
	"io/ioutil"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/Sirupsen/logrus"
)

const defaultMaxBodyBytes = 1 << 20

// DefaultTrustedProxies are the proxy networks whose X-Forwarded-For is trusted: loopback and the Docker bridge
// range, as for reasoning search (api/reasoning_search_limits.go).
var DefaultTrustedProxies = []string{"127.0.0.0/8", "::1/128", "172.16.0.0/12"}

// HTTPOptions configure the Streamable HTTP transport.
type HTTPOptions struct {
	// AllowedOrigins are the browser origins allowed to call the endpoint ("*" allows any). Requests without an
	// Origin header (non-browser clients) are always allowed. The check protects against DNS rebinding.
	AllowedOrigins []string
	// MaxBodyBytes caps a request body (default 1 MiB).
	MaxBodyBytes int64
	// RequestsPerMinute limits requests per client IP; 0 disables the limit.
	RequestsPerMinute int
	// TrustedProxies are CIDRs of proxies whose X-Forwarded-For / X-Real-IP is trusted (default DefaultTrustedProxies).
	TrustedProxies []string
}

// HTTPHandler serves one MCP endpoint over Streamable HTTP: POST carries JSON-RPC messages and gets plain JSON
// back; there is no server-sent event stream and no session.
type HTTPHandler struct {
	server         *Server
	opts           HTTPOptions
	anyOrigin      bool
	origins        map[string]bool
	trustedProxies []*net.IPNet
	limiter        *ipRateLimiter
}

func NewHTTPHandler(server *Server, opts HTTPOptions) (*HTTPHandler, error) {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	if opts.TrustedProxies == nil {
		opts.TrustedProxies = DefaultTrustedProxies
	}
	h := &HTTPHandler{server: server, opts: opts, origins: map[string]bool{}}
	for _, origin := range opts.AllowedOrigins {
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if origin == "*" {
			h.anyOrigin = true
		} else if origin != "" {
			h.origins[strings.ToLower(origin)] = true
		}
	}
	for _, cidr := range opts.TrustedProxies {
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil {
			return nil, err
		}
		h.trustedProxies = append(h.trustedProxies, network)
	}
	if opts.RequestsPerMinute > 0 {
		h.limiter = newIPRateLimiter(opts.RequestsPerMinute, time.Minute)
	}
	return h, nil
}

func (h *HTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" && !h.originAllowed(origin) {
		http.Error(w, "Forbidden origin", http.StatusForbidden)
		return
	}
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, Mcp-Protocol-Version")
	}

	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, Authorization, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		// No server-initiated stream (GET) and no sessions to end (DELETE).
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if version := r.Header.Get("Mcp-Protocol-Version"); version != "" && !IsSupportedProtocolVersion(version) {
		http.Error(w, "Unsupported MCP protocol version: "+version, http.StatusBadRequest)
		return
	}

	clientIP := h.clientIP(r)
	if h.limiter != nil {
		if ok, retryAfter := h.limiter.allow(clientIP, time.Now()); !ok {
			seconds := int(math.Ceil(retryAfter.Seconds()))
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
	}

	body, err := ioutil.ReadAll(http.MaxBytesReader(w, r.Body, h.opts.MaxBodyBytes))
	if err != nil {
		http.Error(w, "Request body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	response := h.server.Handle(WithClientIP(r.Context(), clientIP), body)
	if response == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(response); err != nil {
		log.Debugf("mcp: write response to %s: %v", clientIP, err)
	}
}

func (h *HTTPHandler) originAllowed(origin string) bool {
	return h.anyOrigin || h.origins[strings.ToLower(strings.TrimRight(origin, "/"))]
}

func (h *HTTPHandler) trusted(ip net.IP) bool {
	for _, network := range h.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP returns the caller's IP; forwarding headers count only when the peer is a trusted proxy, and the
// X-Forwarded-For chain is read from the right up to the first untrusted hop.
func (h *HTTPHandler) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil {
		return "unknown"
	}
	if !h.trusted(peer) {
		return peer.String()
	}
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		chain := strings.Split(forwarded, ",")
		for i := len(chain) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(chain[i]))
			if ip == nil {
				return peer.String()
			}
			if !h.trusted(ip) || i == 0 {
				return ip.String()
			}
		}
	}
	if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
		return ip.String()
	}
	return peer.String()
}

// ipRateLimiter is a fixed-window request counter per client IP, local to the process.
type ipRateLimiter struct {
	mu          sync.Mutex
	limit       int
	window      time.Duration
	counts      map[string]int
	windowStart time.Time
}

func newIPRateLimiter(limit int, window time.Duration) *ipRateLimiter {
	return &ipRateLimiter{limit: limit, window: window, counts: map[string]int{}}
}

// allow counts one request of ip at now; when over the limit it returns false and the time until the window ends.
func (l *ipRateLimiter) allow(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.windowStart) >= l.window || now.Before(l.windowStart) {
		l.windowStart = now
		l.counts = map[string]int{}
	}
	if l.counts[ip] >= l.limit {
		return false, l.windowStart.Add(l.window).Sub(now)
	}
	l.counts[ip]++
	return true, 0
}
