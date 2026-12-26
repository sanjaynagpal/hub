// The live page (part of -dashboard): the downloads in progress, at
// /-/hub/live. Its one inline script polls /-/hub/downloads every second and
// CSS does the animation.
package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	livePath      = "/-/hub/live"
	downloadsPath = "/-/hub/downloads" // the live page's data

	recentDownloads = 50
	recentFor       = 5 * time.Minute // how long a finished download is listed
	maxToolName     = 40
)

//go:embed live.html
var liveHTML string

// livePage and livePolicy are the page as served and its Content-Security-Policy,
// which allows exactly its own script. Line endings are normalised first,
// because browsers hash the script that way.
var livePage, livePolicy = func() ([]byte, string) {
	page := strings.ReplaceAll(liveHTML, "\r\n", "\n")
	_, rest, _ := strings.Cut(page, "<script>")
	script, _, _ := strings.Cut(rest, "</script>")
	sum := sha256.Sum256([]byte(script))
	return []byte(page), "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" +
		base64.StdEncoding.EncodeToString(sum[:]) + "'; connect-src 'self'; frame-ancestors 'none'"
}()

type transfer struct {
	id      uint64
	file    string
	client  string
	tool    string
	total   int64 // bytes this response will send, -1 if unknown
	started time.Time
	sent    atomic.Int64
}

type transferInfo struct {
	ID       uint64 `json:"id"`
	File     string `json:"file"`
	Client   string `json:"client,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Sent     int64  `json:"sent"`
	Total    int64  `json:"total"`
	Millis   int64  `json:"ms"`
	Complete bool   `json:"complete"`
}

type finished struct {
	transferInfo
	at time.Time
}

type transfers struct {
	mu     sync.Mutex
	lastID uint64
	active map[uint64]*transfer
	done   []finished // newest first
}

func (ts *transfers) start(file, client, tool string, total int64) *transfer {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.active == nil {
		ts.active = map[uint64]*transfer{}
	}
	ts.lastID++
	t := &transfer{id: ts.lastID, file: file, client: client, tool: tool, total: total, started: time.Now()}
	ts.active[t.id] = t
	return t
}

func (t *transfer) info(now time.Time) transferInfo {
	return transferInfo{ID: t.id, File: t.file, Client: t.client, Tool: t.tool, Sent: t.sent.Load(), Total: t.total, Millis: now.Sub(t.started).Milliseconds()}
}

func (ts *transfers) finish(t *transfer) {
	now := time.Now()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	delete(ts.active, t.id)
	info := t.info(now)
	info.Complete = t.total < 0 || info.Sent >= t.total
	ts.done = append([]finished{{info, now}}, ts.done...)
	ts.done = ts.done[:min(len(ts.done), recentDownloads)]
}

// snapshot returns the downloads in progress, oldest first, and the recently
// finished ones, newest first.
func (ts *transfers) snapshot(now time.Time) (active, done []transferInfo) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	active, done = []transferInfo{}, []transferInfo{}
	for _, t := range ts.active {
		active = append(active, t.info(now))
	}
	slices.SortFunc(active, func(a, b transferInfo) int { return int(a.ID) - int(b.ID) })
	for _, f := range ts.done {
		if now.Sub(f.at) < recentFor {
			done = append(done, f.transferInfo)
		}
	}
	return active, done
}

// liveWriter counts a file response as it is written. A transfer starts only
// when the response turns out to carry a file.
type liveWriter struct {
	http.ResponseWriter
	ts           *transfers
	file, client string
	tool         string
	wroteHeader  bool
	t            *transfer
}

func (lw *liveWriter) WriteHeader(code int) {
	if !lw.wroteHeader && code >= 200 {
		lw.wroteHeader = true
		if code == http.StatusOK || code == http.StatusPartialContent {
			total := int64(-1)
			if n, err := strconv.ParseInt(lw.Header().Get("Content-Length"), 10, 64); err == nil {
				total = n
			}
			lw.t = lw.ts.start(lw.file, lw.client, lw.tool, total)
		}
	}
	lw.ResponseWriter.WriteHeader(code)
}

func (lw *liveWriter) Write(b []byte) (int, error) {
	if !lw.wroteHeader {
		lw.WriteHeader(http.StatusOK)
	}
	n, err := lw.ResponseWriter.Write(b)
	if lw.t != nil {
		lw.t.sent.Add(int64(n))
	}
	return n, err
}

func (lw *liveWriter) Unwrap() http.ResponseWriter { return lw.ResponseWriter }

func (lw *liveWriter) Flush() {
	if f, ok := lw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// buildTool names what is downloading, from its User-Agent: the first product
// and version, such as "Maven 3.9.6". The client chooses this text, so it says
// what the client claims to be.
func buildTool(userAgent string) string {
	fields := strings.Fields(userAgent)
	if len(fields) == 0 {
		return ""
	}
	name, version, _ := strings.Cut(fields[0], "/")
	switch name {
	case "Mozilla": // every browser starts this way
		return "Web browser"
	case "Apache-Maven":
		name = "Maven"
	}
	tool := []rune(strings.TrimSpace(name + " " + version))
	return string(tool[:min(len(tool), maxToolName)])
}

// follow serves r with next, listing it on the live page while it sends a file.
func (d *dashboard) follow(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if r.Method != http.MethodGet || strings.HasSuffix(r.URL.Path, "/") {
		next.ServeHTTP(w, r)
		return
	}
	// Addresses identify people, so they are shown only when the page is behind
	// a password or the operator asked for them.
	client := ""
	if d.showAddresses || (d.readAuth && d.user != "") {
		client = r.RemoteAddr
		if host, _, err := net.SplitHostPort(client); err == nil {
			client = host
		}
	}
	tool := buildTool(r.UserAgent())
	if r.Header.Get(proxyHeader) != "" {
		tool = "Hub proxy or mirror"
	}
	lw := &liveWriter{ResponseWriter: w, ts: &d.transfers, file: strings.TrimPrefix(r.URL.Path, "/"), client: client, tool: tool}
	defer func() {
		if lw.t != nil {
			d.transfers.finish(lw.t)
		}
	}()
	next.ServeHTTP(lw, r)
}

// serveLive serves the live page and its data.
func (d *dashboard) serveLive(w http.ResponseWriter, r *http.Request) {
	if d.readAuth && !authOK(r, d.user, d.pass) {
		w.Header().Set("WWW-Authenticate", `Basic realm="maven"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path == downloadsPath {
		now := time.Now()
		active, done := d.transfers.snapshot(now)
		h.Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Now    int64          `json:"now"` // Unix milliseconds
			Active []transferInfo `json:"active"`
			Done   []transferInfo `json:"done"`
		}{now.UnixMilli(), active, done})
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", livePolicy)
	w.Write(livePage)
}
