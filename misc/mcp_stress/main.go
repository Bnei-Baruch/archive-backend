// Command mcp_stress loads the public archive MCP server with simulated research sessions and writes every call
// to calls.jsonl plus a per-stage summary.
//
// Each virtual user (VU) runs sessions like the ones seen in the logs: gather, then outline / read / find in the
// first lessons found, then search and semantic_search. Stages raise the number of VUs; a stage that breaks the
// abort thresholds stops the run.
//
// Inside the trusted proxy network (the staging host to the container) -xff gives every VU its own client IP, so
// the per-IP limits do not cap the test; through nginx the per-IP limits apply as for a real client.
//
//	go build -o mcp_stress ./misc/mcp_stress
//	./mcp_stress -url http://172.20.0.13:8090/mcp -xff -stages 1,2,4,8,16 -stage 60s -out runs/x
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type call struct {
	Time     time.Time `json:"time"`
	Stage    int       `json:"stage"`
	VUs      int       `json:"vus"`
	VU       int       `json:"vu"`
	Tool     string    `json:"tool"`
	HTTP     int       `json:"http"`
	MS       int64     `json:"ms"`
	Bytes    int       `json:"bytes"`
	Outcome  string    `json:"outcome"` // ok, rate_limited, usage_error, tool_failed, timeout, canceled, http_error, transport_error
	Detail   string    `json:"detail,omitempty"`
	Degraded bool      `json:"degraded,omitempty"` // ok, but a part failed (semantic search unavailable)
	XFF      string    `json:"xff,omitempty"`

	retryAfter time.Duration
}

type query struct {
	Text     string
	Language string
	Alt      []string
	Term     string // for find_in_text
}

var queries = []query{
	{"что такое поручительство", "ru", nil, "поручительство"},
	{"как подготовиться к конгрессу, упражнения в десятке", "ru", []string{"הכנה לכנס", "подготовка к конгрессу"}, "конгресс"},
	{"свобода выбора человека", "ru", nil, "свобода"},
	{"free will", "en", nil, "free"},
	{"ערבות", "he", nil, "ערבות"},
	{"חופש הבחירה", "he", nil, "בחירה"},
	{"любовь к товарищам", "ru", []string{"אהבת חברים"}, "товарищ"},
	{"молитва многих", "ru", nil, "молитва"},
	{"exercise in the ten before the convention", "en", nil, "ten"},
	{"נשארו לנו יומיים עד לכנס", "he", nil, "כנס"},
	{"упражнение", "ru", nil, "упражнение"},
	{"нет никого кроме Него", "ru", nil, "Него"},
}

type client struct {
	url     string
	http    *http.Client
	xff     string
	session string
}

type rpcResponse struct {
	Result *struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *client) post(body interface{}) (int, []byte, error) {
	status, raw, _, err := c.postWithHeaders(body)
	return status, raw, err
}

func (c *client) postWithHeaders(body interface{}) (int, []byte, http.Header, error) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "mcp-stress/1")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if c.xff != "" {
		req.Header.Set("X-Forwarded-For", c.xff)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := ioutil.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.session = s
	}
	return resp.StatusCode, raw, resp.Header, err
}

func (c *client) initialize() error {
	status, _, err := c.post(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]interface{}{
		"protocolVersion": "2025-11-25", "capabilities": map[string]interface{}{}, "clientInfo": map[string]string{"name": "mcp-stress", "version": "1"}}})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("initialize: HTTP %d", status)
	}
	c.post(map[string]interface{}{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return nil
}

// tool calls a tool and classifies the outcome; text is the tool's output on success.
func (c *client) tool(name string, args map[string]interface{}) (call, string) {
	started := time.Now()
	status, raw, header, err := c.postWithHeaders(map[string]interface{}{"jsonrpc": "2.0", "id": rand.Int63(), "method": "tools/call",
		"params": map[string]interface{}{"name": name, "arguments": args}})
	rec := call{Time: started, Tool: name, HTTP: status, MS: time.Since(started).Milliseconds(), Bytes: len(raw), XFF: c.xff}
	if err != nil {
		rec.Outcome, rec.Detail = "transport_error", err.Error()
		return rec, ""
	}
	if status == http.StatusTooManyRequests {
		rec.Outcome, rec.Detail = "http_429", strings.TrimSpace(string(raw))
		rec.retryAfter = 2 * time.Second
		if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil && seconds > 0 {
			rec.retryAfter = time.Duration(seconds) * time.Second
		}
		return rec, ""
	}
	if status != http.StatusOK {
		rec.Outcome, rec.Detail = "http_error", strings.TrimSpace(string(raw))
		if len(rec.Detail) > 200 {
			rec.Detail = rec.Detail[:200]
		}
		return rec, ""
	}
	var resp rpcResponse
	if json.Unmarshal(raw, &resp) != nil || (resp.Result == nil && resp.Error == nil) {
		rec.Outcome, rec.Detail = "http_error", "bad JSON-RPC response"
		return rec, ""
	}
	if resp.Error != nil {
		rec.Outcome, rec.Detail = "http_error", fmt.Sprintf("rpc %d %s", resp.Error.Code, resp.Error.Message)
		return rec, ""
	}
	text := ""
	if len(resp.Result.Content) > 0 {
		text = resp.Result.Content[0].Text
	}
	if !resp.Result.IsError {
		rec.Outcome = "ok"
		if strings.Contains(text, `"semantic_search_unavailable"`) || strings.Contains(text, "semantic search is unavailable") ||
			strings.Contains(text, "semantic search failed") {
			rec.Degraded = true
		}
		return rec, text
	}
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	json.Unmarshal([]byte(text), &e)
	switch e.Error {
	case "rate_limited", "timeout", "canceled", "tool_failed":
		rec.Outcome = e.Error
		if e.Error == "rate_limited" {
			rec.retryAfter = 2 * time.Second
			if i := strings.Index(e.Message, "try again in "); i >= 0 {
				if seconds, err := strconv.Atoi(strings.Fields(e.Message[i+len("try again in "):])[0]); err == nil {
					rec.retryAfter = time.Duration(seconds) * time.Second
				}
			}
		}
	case "":
		rec.Outcome = "tool_failed"
	default:
		rec.Outcome = "usage_error"
	}
	rec.Detail = e.Message
	return rec, ""
}

type unitRef struct {
	UID  string `json:"uid"`
	Type string `json:"type"`
}

// session runs one research session and reports every call.
func session(c *client, rng *rand.Rand, report func(call)) {
	q := queries[rng.Intn(len(queries))]
	args := map[string]interface{}{"query": q.Text, "language": q.Language}
	if len(q.Alt) > 0 {
		args["alternative_queries"] = q.Alt
	}
	rec, text := c.tool("gather", args)
	report(rec)
	var found struct {
		Results []unitRef `json:"results"`
	}
	json.Unmarshal([]byte(text), &found)
	var units []string
	for _, r := range found.Results {
		if r.Type == "content_unit" && len(units) < 2 {
			units = append(units, r.UID)
		}
	}
	for _, uid := range units {
		rec, text = c.tool("get_lesson_outline", map[string]interface{}{"uid": uid, "language": q.Language})
		report(rec)
		var outline struct {
			Markup   bool `json:"markup"`
			Chapters []struct {
				N int `json:"n"`
			} `json:"chapters"`
		}
		json.Unmarshal([]byte(text), &outline)
		if outline.Markup && len(outline.Chapters) > 0 {
			n := outline.Chapters[rng.Intn(len(outline.Chapters))].N
			report(first(c.tool("read_text", map[string]interface{}{"uid": uid, "chapter": n, "max_chars": 5000})))
		} else {
			report(first(c.tool("read_text", map[string]interface{}{"uid": uid, "language": q.Language, "max_chars": 4000})))
		}
		report(first(c.tool("find_in_text", map[string]interface{}{"uid": uid, "query": q.Term, "max_matches": 3})))
	}
	if len(units) > 0 {
		report(first(c.tool("get_units", map[string]interface{}{"uids": units, "language": q.Language})))
	}
	report(first(c.tool("search", map[string]interface{}{"query": q.Text, "language": q.Language, "size": 10})))
	report(first(c.tool("semantic_search", map[string]interface{}{"query": q.Text, "language": q.Language, "size": 10})))
}

func first(rec call, _ string) call { return rec }

type stageStats struct {
	Stage      int                     `json:"stage"`
	VUs        int                     `json:"vus"`
	Seconds    float64                 `json:"seconds"`
	Calls      int                     `json:"calls"`
	PerSecond  float64                 `json:"calls_per_second"`
	Sessions   int64                   `json:"sessions_completed"`
	Outcomes   map[string]int          `json:"outcomes"`
	Degraded   int                     `json:"degraded"`
	ErrorRate  float64                 `json:"error_rate"` // everything but ok and usage_error
	ByTool     map[string]*toolSummary `json:"by_tool"`
	P95AllMS   int64                   `json:"p95_all_ms"`
	Aborted    string                  `json:"aborted,omitempty"`
	StartedAt  time.Time               `json:"started_at"`
	FinishedAt time.Time               `json:"finished_at"`
}

type toolSummary struct {
	Calls    int            `json:"calls"`
	Outcomes map[string]int `json:"outcomes"`
	P50MS    int64          `json:"p50_ms"`
	P95MS    int64          `json:"p95_ms"`
	MaxMS    int64          `json:"max_ms"`
	AvgBytes int            `json:"avg_bytes"`
	ms       []int64
	bytes    int
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

func summarize(stage, vus int, calls []call, sessions int64, started, finished time.Time) *stageStats {
	s := &stageStats{Stage: stage, VUs: vus, Seconds: finished.Sub(started).Seconds(), Calls: len(calls), Sessions: sessions,
		Outcomes: map[string]int{}, ByTool: map[string]*toolSummary{}, StartedAt: started, FinishedAt: finished}
	var all []int64
	bad := 0
	for _, c := range calls {
		s.Outcomes[c.Outcome]++
		if c.Degraded {
			s.Degraded++
		}
		if c.Outcome != "ok" && c.Outcome != "usage_error" {
			bad++
		}
		t := s.ByTool[c.Tool]
		if t == nil {
			t = &toolSummary{Outcomes: map[string]int{}}
			s.ByTool[c.Tool] = t
		}
		t.Calls++
		t.Outcomes[c.Outcome]++
		t.bytes += c.Bytes
		if c.Outcome == "ok" {
			t.ms = append(t.ms, c.MS)
			all = append(all, c.MS)
		}
	}
	for _, t := range s.ByTool {
		sort.Slice(t.ms, func(i, j int) bool { return t.ms[i] < t.ms[j] })
		t.P50MS, t.P95MS = percentile(t.ms, 0.5), percentile(t.ms, 0.95)
		if len(t.ms) > 0 {
			t.MaxMS = t.ms[len(t.ms)-1]
		}
		if t.Calls > 0 {
			t.AvgBytes = t.bytes / t.Calls
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	s.P95AllMS = percentile(all, 0.95)
	if s.Seconds > 0 {
		s.PerSecond = float64(len(calls)) / s.Seconds
	}
	if len(calls) > 0 {
		s.ErrorRate = float64(bad) / float64(len(calls))
	}
	return s
}

func main() {
	url := flag.String("url", "https://staging-archive.kabbalahmedia.info/mcp", "MCP endpoint")
	stagesFlag := flag.String("stages", "1,2,4,8,16", "VUs per stage")
	stageDuration := flag.Duration("stage", 60*time.Second, "duration of a stage")
	pause := flag.Duration("pause", 10*time.Second, "pause between stages")
	xff := flag.Bool("xff", false, "give every session its own X-Forwarded-For client IP (only works from a trusted proxy network)")
	think := flag.Duration("think", 0, "pause after every successful call, like a model thinking")
	timeout := flag.Duration("timeout", 90*time.Second, "HTTP timeout of one call")
	abortErrors := flag.Float64("abort-error-rate", 0.2, "stop after a stage with a higher error rate")
	abortP95 := flag.Duration("abort-p95", 30*time.Second, "stop after a stage with a higher p95 of successful calls")
	out := flag.String("out", "mcp_stress_run", "output directory")
	seed := flag.Int64("seed", 1, "random seed")
	flag.Parse()

	var stages []int
	for _, s := range strings.Split(*stagesFlag, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 {
			fmt.Fprintf(os.Stderr, "bad stage %q\n", s)
			os.Exit(2)
		}
		stages = append(stages, n)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		panic(err)
	}
	callsFile, err := os.Create(filepath.Join(*out, "calls.jsonl"))
	if err != nil {
		panic(err)
	}
	defer callsFile.Close()
	var fileMu sync.Mutex
	encoder := json.NewEncoder(callsFile)
	encoder.SetEscapeHTML(false)

	transport := &http.Transport{MaxIdleConnsPerHost: 256, IdleConnTimeout: 90 * time.Second}
	var summaries []*stageStats
	for si, vus := range stages {
		stage := si + 1
		fmt.Printf("%s stage %d: %d VUs for %s\n", time.Now().UTC().Format(time.RFC3339), stage, vus, *stageDuration)
		deadline := time.Now().Add(*stageDuration)
		started := time.Now()
		var mu sync.Mutex
		var calls []call
		var sessions int64
		var wg sync.WaitGroup
		for v := 0; v < vus; v++ {
			wg.Add(1)
			go func(v int) {
				defer wg.Done()
				rng := rand.New(rand.NewSource(*seed + int64(stage*1000+v)))
				c := &client{url: *url, http: &http.Client{Timeout: *timeout, Transport: transport}}
				newIP := func(session int) {
					if *xff {
						// A new client IP per session: measures the server, not the per-IP limits.
						c.xff = fmt.Sprintf("10.%d.%d.%d", 100+stage, v, session%250+1)
					}
				}
				newIP(0)
				report := func(rec call) {
					rec.Stage, rec.VUs, rec.VU = stage, vus, v
					// Back off like a well-behaved client, so a refusal never turns into a tight loop.
					switch {
					case rec.retryAfter > 0:
						time.Sleep(rec.retryAfter)
					case rec.Outcome != "ok" && rec.Outcome != "usage_error":
						time.Sleep(time.Second)
					case *think > 0:
						time.Sleep(*think)
					}
					mu.Lock()
					calls = append(calls, rec)
					mu.Unlock()
					fileMu.Lock()
					encoder.Encode(rec)
					fileMu.Unlock()
				}
				if err := c.initialize(); err != nil {
					report(call{Time: time.Now(), Tool: "initialize", Outcome: "transport_error", Detail: err.Error()})
					return
				}
				for n := 1; time.Now().Before(deadline); n++ {
					session(c, rng, report)
					atomic.AddInt64(&sessions, 1)
					newIP(n)
				}
			}(v)
		}
		wg.Wait()
		s := summarize(stage, vus, calls, sessions, started, time.Now())
		if s.ErrorRate > *abortErrors {
			s.Aborted = fmt.Sprintf("error rate %.0f%% > %.0f%%", 100*s.ErrorRate, 100**abortErrors)
		} else if time.Duration(s.P95AllMS)*time.Millisecond > *abortP95 {
			s.Aborted = fmt.Sprintf("p95 %dms > %s", s.P95AllMS, *abortP95)
		}
		summaries = append(summaries, s)
		fmt.Printf("  calls=%d (%.1f/s) sessions=%d errors=%.1f%% degraded=%d p95=%dms outcomes=%v\n",
			s.Calls, s.PerSecond, s.Sessions, 100*s.ErrorRate, s.Degraded, s.P95AllMS, s.Outcomes)
		tools := make([]string, 0, len(s.ByTool))
		for name := range s.ByTool {
			tools = append(tools, name)
		}
		sort.Strings(tools)
		for _, name := range tools {
			t := s.ByTool[name]
			fmt.Printf("    %-20s n=%-4d p50=%-6d p95=%-6d max=%-6d avgKB=%-5.1f %v\n", name, t.Calls, t.P50MS, t.P95MS, t.MaxMS, float64(t.AvgBytes)/1024, t.Outcomes)
		}
		if s.Aborted != "" {
			fmt.Printf("  ABORT: %s\n", s.Aborted)
			break
		}
		if si < len(stages)-1 {
			time.Sleep(*pause)
		}
	}
	summary, _ := json.MarshalIndent(summaries, "", "  ")
	ioutil.WriteFile(filepath.Join(*out, "summary.json"), summary, 0o644)
}
