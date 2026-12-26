// Hub Proxy mode: a read-through cache in front of another Hub (-upstream).
//
// A Hub Proxy serves GET/HEAD from its own local cache when it has the
// artifact, and otherwise fetches it from -upstream and caches it before
// replying. It never accepts writes -- PUT/DELETE always 405; mvn deploy
// always targets the upstream Hub directly.
//
// Staleness is bounded three ways: the proxy holds a long-lived connection to
// the upstream's GET /-/hub/events and invalidates cached entries the
// instant a change is pushed; it falls back to periodically re-checking
// cached maven-metadata.xml files while that connection is down; and at
// startup and after every reconnect it compares the whole cache with
// GET /-/hub/manifest, to catch notices it missed. The proxy
// must complete its initial join to the upstream before it starts serving
// its own traffic; once running, a later disconnect degrades to serving
// (possibly stale) cached content rather than failing requests.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// upstreamIdleTimeout is how long a one-shot request to the upstream may
	// wait without receiving anything. It never limits the total transfer time,
	// so a large file on a slow link still completes.
	upstreamIdleTimeout = 60 * time.Second
	reconnectBackoffMin = 1 * time.Second
	reconnectBackoffMax = 30 * time.Second
)

var errUpstreamStalled = errors.New("upstream stopped responding")

// proxyState holds a Hub Proxy's cache root, upstream connection info, and
// in-flight-fetch bookkeeping. A Hub Mirror (mirror == true) is a Hub Proxy
// that additionally pulls everything upfront and reconciles against the
// upstream's full file list rather than only what's been requested -- see
// runFullSync/runMirrorPollFallback.
type proxyState struct {
	root         string
	upstream     *url.URL
	upstreamUser string
	upstreamPass string
	httpClient   *http.Client // Timeout intentionally unset; one-shot requests go through do
	fetchIdle    time.Duration
	syncInterval time.Duration

	mirror            bool
	mirrorConcurrency int

	fetchMu  sync.Mutex
	inflight map[string]*inflightFetch // keyed by POSIX relative path

	connected atomic.Bool
	synced    atomic.Bool  // the latest resync pass succeeded
	lastSync  atomic.Int64 // Unix seconds of the last successful pass

	// File requests answered from the cache, and those fetched from upstream.
	cacheHits, cacheMisses atomic.Int64

	pending pendingUse // downloads to report to the upstream

	syncCh           chan struct{} // holds at most one pending resync request
	eventIdleTimeout time.Duration // silence after which the event stream is dead
}

type inflightFetch struct {
	done   chan struct{}
	result fetchResult
}

type fetchResult struct {
	status int // valid (200 or 404) only when err == nil
	err    error
}

func newProxyState(root string, upstream *url.URL, user, pass string, syncInterval time.Duration, mirror bool, mirrorConcurrency int) *proxyState {
	return &proxyState{
		root:              root,
		upstream:          upstream,
		upstreamUser:      user,
		upstreamPass:      pass,
		httpClient:        &http.Client{}, // no Timeout: would also bound the event stream
		fetchIdle:         upstreamIdleTimeout,
		syncInterval:      syncInterval,
		mirror:            mirror,
		mirrorConcurrency: mirrorConcurrency,
		inflight:          make(map[string]*inflightFetch),
		syncCh:            make(chan struct{}, 1),
		eventIdleTimeout:  3 * keepAliveInterval, // three missed pings
	}
}

// newProxyHandler builds the HTTP handler for Hub Proxy mode: reads are
// served from cache (fetching-through on a miss), writes are always
// rejected.
func newProxyHandler(p *proxyState, user, pass string, readAuth bool) http.Handler {
	fileServer := http.FileServer(http.Dir(p.root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealthCheck(r) {
			p.serveHealth(w)
			return
		}
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			http.Error(w, "hub proxy is read-only", http.StatusMethodNotAllowed)
			return
		}
		if readAuth && !authOK(r, user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="maven"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			p.serveOrFetch(w, r, fileServer)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// serveOrFetch serves r from the local cache, fetching-and-caching from
// upstream first on a miss.
func (p *proxyState) serveOrFetch(w http.ResponseWriter, r *http.Request, fileServer http.Handler) {
	full, ok := safePath(p.root, r.URL.Path)
	if !ok {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}

	info, statErr := os.Stat(full)

	// Directory-shaped requests can't be cached at a file path -- proxy
	// straight through without ever touching the fetch-and-cache machinery.
	if strings.HasSuffix(r.URL.Path, "/") || (statErr == nil && info.IsDir()) {
		p.proxyThrough(w, r)
		return
	}

	if statErr == nil { // cache hit
		p.cacheHits.Add(1)
		p.noteUse(r.URL.Path)
		fileServer.ServeHTTP(w, r)
		return
	}

	relPath := strings.TrimPrefix(r.URL.Path, "/")
	result := p.fetchAndCache(r.Context(), relPath)
	switch {
	case result.err != nil:
		if errors.Is(result.err, errUpstreamStalled) || errors.Is(result.err, context.DeadlineExceeded) {
			http.Error(w, "upstream timeout", http.StatusGatewayTimeout)
		} else {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		}
	case result.status == http.StatusNotFound:
		http.NotFound(w, r)
	default:
		p.cacheMisses.Add(1)
		p.noteUse(r.URL.Path)
		fileServer.ServeHTTP(w, r) // now on disk; also correctly serves HEAD/Range
	}
}

// proxyThrough streams a GET straight from upstream without caching it --
// used only for directory-shaped requests, which can't share a path with a
// cached file.
func (p *proxyState) proxyThrough(w http.ResponseWriter, r *http.Request) {
	body, status, _, err := p.doUpstreamGet(context.Background(), strings.TrimPrefix(r.URL.Path, "/"))
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer body.Close()
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		io.Copy(w, body)
	}
}

// fetchAndCache fetches relPath from upstream and stores it under root,
// collapsing concurrent requests for the same path into a single upstream
// fetch (a hand-rolled singleflight -- no third-party dependency).
//
// The shared fetch runs on a context detached from any individual caller,
// so one caller disconnecting can't cancel the fetch for others still
// waiting on it; ctx here only bounds how long *this* caller is willing to
// wait for the (shared) result.
func (p *proxyState) fetchAndCache(ctx context.Context, relPath string) fetchResult {
	p.fetchMu.Lock()
	if f, ok := p.inflight[relPath]; ok {
		p.fetchMu.Unlock()
		select {
		case <-f.done:
			return f.result
		case <-ctx.Done():
			return fetchResult{err: ctx.Err()}
		}
	}
	f := &inflightFetch{done: make(chan struct{})}
	p.inflight[relPath] = f
	p.fetchMu.Unlock()

	f.result = p.doFetchAndStore(context.Background(), relPath)

	p.fetchMu.Lock()
	delete(p.inflight, relPath) // unconditional: a failed fetch must be retryable
	p.fetchMu.Unlock()
	close(f.done)

	return f.result
}

// doFetchAndStore performs one unconditional GET against upstream and, on
// 200, atomically persists the body under root. It never forwards a
// triggering request's Range/If-* headers -- doing so could persist a
// partial body as if it were the whole file, permanently corrupting the
// cache entry.
func (p *proxyState) doFetchAndStore(ctx context.Context, relPath string) fetchResult {
	body, status, mtime, err := p.doUpstreamGet(ctx, relPath)
	if err != nil {
		return fetchResult{err: err}
	}
	defer body.Close()
	if status != http.StatusOK {
		io.Copy(io.Discard, body)
		return fetchResult{status: status}
	}

	full, ok := safePath(p.root, "/"+relPath)
	if !ok {
		return fetchResult{err: errors.New("bad cache path")}
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fetchResult{err: err}
	}
	// Temp file in the same directory as the destination: required for an
	// atomic rename (a different volume/tmpdir would make Rename non-atomic
	// or fail outright), and so concurrent readers never see a partial file.
	tmp, err := os.CreateTemp(dir, ".hub-fetch-*")
	if err != nil {
		return fetchResult{err: err}
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, body); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fetchResult{err: err}
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fetchResult{err: err}
	}
	if mtime != 0 {
		// Best effort: if this fails, the next resync just fetches again.
		t := time.UnixMicro(mtime)
		_ = os.Chtimes(tmpName, t, t)
	}
	if err := renameRetry(tmpName, full); err != nil {
		os.Remove(tmpName)
		return fetchResult{err: err}
	}
	return fetchResult{status: http.StatusOK}
}

// renameRetry renames oldpath to newpath, retrying briefly on a Windows
// sharing violation -- the same transient-lock hazard removeRetry guards
// against, here hitting the rename's destination instead of a delete.
func renameRetry(oldpath, newpath string) error {
	var err error
	for i := 0; i < removeRetries; i++ {
		if err = os.Rename(oldpath, newpath); err == nil {
			return nil
		}
		time.Sleep(removeRetryDelay)
	}
	return err
}

// doUpstreamGet issues one GET against upstream for relPath, authenticated
// with the proxy's upstream credentials.
// mtime is the upstream file's mtimeHeader, or 0 if it sent none.
func (p *proxyState) doUpstreamGet(ctx context.Context, relPath string) (body io.ReadCloser, status int, mtime int64, err error) {
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + relPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set(proxyHeader, "1")
	if p.upstreamUser != "" {
		req.SetBasicAuth(p.upstreamUser, p.upstreamPass)
	}
	resp, err := p.do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	mtime, _ = strconv.ParseInt(resp.Header.Get(mtimeHeader), 10, 64)
	return resp.Body, resp.StatusCode, mtime, nil
}

// do sends a one-shot request, aborting it with errUpstreamStalled if the
// upstream goes quiet for fetchIdle, either before the response or during the
// body. The returned body must be closed.
func (p *proxyState) do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(p.fetchIdle, func() { cancel(errUpstreamStalled) })
	resp, err := p.httpClient.Do(req.WithContext(ctx))
	timer.Stop()
	if err != nil {
		if context.Cause(ctx) == errUpstreamStalled {
			err = errUpstreamStalled
		}
		cancel(nil)
		return nil, err
	}
	resp.Body = &idleBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, timer: timer, idle: p.fetchIdle}
	return resp, nil
}

// idleBody runs the idle timer only while a Read is waiting, so time the
// caller spends writing what it read doesn't count against the upstream.
type idleBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   time.Duration
}

func (b *idleBody) Read(buf []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(buf)
	b.timer.Stop()
	if err != nil && err != io.EOF && context.Cause(b.ctx) == errUpstreamStalled {
		err = errUpstreamStalled
	}
	return n, err
}

func (b *idleBody) Close() error {
	err := b.ReadCloser.Close()
	b.timer.Stop()
	b.cancel(nil)
	return err
}

// join performs the mandatory initial connection to the upstream's event
// stream. It must succeed within timeout or the proxy refuses to start
// serving. Structured as a plain function returning error (rather than
// calling log.Fatal itself) so it's independently testable.
func (p *proxyState) join(parent context.Context, timeout time.Duration) error {
	streamCtx, streamCancel := context.WithCancel(parent)

	type joinResult struct {
		resp *http.Response
		err  error
	}
	resultCh := make(chan joinResult, 1)
	go func() {
		resp, err := p.connectEventStream(streamCtx)
		resultCh <- joinResult{resp, err}
	}()

	select {
	case res := <-resultCh:
		if res.err != nil {
			streamCancel()
			return res.err
		}
		p.connected.Store(true)
		go p.runEventLoop(parent, res.resp, streamCancel)
		return nil
	case <-time.After(timeout):
		streamCancel() // abort the hung dial; its eventual send lands in the buffered channel unread
		return errors.New("timed out connecting to upstream event stream")
	}
}

// connectEventStream opens GET /-/hub/events against upstream. The
// returned response's body must be consumed (or closed) by the caller.
func (p *proxyState) connectEventStream(ctx context.Context) (*http.Response, error) {
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/-/hub/events"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if p.upstreamUser != "" {
		req.SetBasicAuth(p.upstreamUser, p.upstreamPass)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, errors.New("upstream event stream: " + resp.Status)
	}
	return resp, nil
}

// runEventLoop owns the event stream for the life of the process: it
// consumes the already-connected initial stream, then reconnects with
// exponential backoff whenever the connection drops, until ctx is done.
func (p *proxyState) runEventLoop(ctx context.Context, initial *http.Response, cancel context.CancelFunc) {
	resp := initial
	for {
		p.consumeEventStream(ctx, resp, cancel)
		cancel()
		p.connected.Store(false)

		backoff := reconnectBackoffMin
		for {
			if ctx.Err() != nil {
				return
			}
			var connCtx context.Context
			connCtx, cancel = context.WithCancel(ctx)
			hung := time.AfterFunc(p.eventIdleTimeout, cancel)
			r, err := p.connectEventStream(connCtx)
			hung.Stop()
			if err == nil {
				resp = r
				p.connected.Store(true)
				p.requestSync() // notices sent while disconnected are lost
				break
			}
			cancel()
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff *= 2
			if backoff > reconnectBackoffMax {
				backoff = reconnectBackoffMax
			}
		}
	}
}

// consumeEventStream reads NDJSON lines off resp.Body until it ends,
// acting on "changed" events as they arrive. Returns when the stream closes,
// ctx is done, or nothing (not even a ping) arrives for eventIdleTimeout, in
// which case it calls cancel to abort the connection.
func (p *proxyState) consumeEventStream(ctx context.Context, resp *http.Response, cancel context.CancelFunc) {
	defer resp.Body.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			resp.Body.Close() // unblock the Scan below on shutdown
		case <-done:
		}
	}()

	idle := time.AfterFunc(p.eventIdleTimeout, cancel)
	defer idle.Stop()

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		idle.Reset(p.eventIdleTimeout)
		var ev hubEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			continue
		}
		if ev.Type != "changed" {
			continue
		}
		// A mirror keeps its old copy until the new one is in place. A proxy
		// drops its copy and fetches again when next asked.
		if p.mirror {
			p.requestSync()
		} else {
			p.invalidate(ev.Dir)
		}
	}
}

// invalidate drops cached entries for dir (POSIX-relative to root) and the
// metadata one level up, mirroring regenerateForVersionDir's own "walk up"
// shape as deletion instead of regeneration -- so the next client request
// for anything under dir becomes a fresh miss.
func (p *proxyState) invalidate(dir string) {
	full, ok := safePath(p.root, "/"+dir)
	if !ok {
		return
	}
	removeRetry(full)

	parent := filepath.Dir(full)
	if parent == full || !strings.HasPrefix(parent, p.root) {
		return // clamp: don't let a malformed/empty dir walk outside root
	}
	removeMetadata(parent)
}

func removeMetadata(dir string) {
	removeRetry(filepath.Join(dir, "maven-metadata.xml"))
	removeRetry(filepath.Join(dir, "maven-metadata.xml.md5"))
	removeRetry(filepath.Join(dir, "maven-metadata.xml.sha1"))
}

const (
	removeRetries    = 10
	removeRetryDelay = 25 * time.Millisecond
)

// removeRetry removes path (file or directory tree), retrying briefly on a
// Windows sharing violation -- something else (most commonly real-time AV
// scanning) can transiently hold a handle open on a just-served cache file
// exactly when invalidation tries to remove it. A short retry clears it
// without giving up on the invalidation.
func removeRetry(path string) {
	for i := 0; i < removeRetries; i++ {
		if err := os.RemoveAll(path); err == nil {
			return
		}
		time.Sleep(removeRetryDelay)
	}
}

// runPollFallback periodically re-validates cached maven-metadata.xml files
// against upstream, but only while the push event stream is disconnected --
// it's purely a bound on staleness during an extended outage, not the
// primary sync mechanism.
func (p *proxyState) runPollFallback(ctx context.Context) {
	ticker := time.NewTicker(p.syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if !p.connected.Load() {
				p.pollOnce(ctx)
			}
		case <-ctx.Done():
			return
		}
	}
}

func (p *proxyState) pollOnce(ctx context.Context) {
	filepath.WalkDir(p.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "maven-metadata.xml" {
			return nil
		}
		rel, err := filepath.Rel(p.root, path)
		if err != nil {
			return nil
		}
		relPath := filepath.ToSlash(rel)

		local, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		body, status, _, err := p.doUpstreamGet(ctx, relPath)
		if err != nil {
			return nil
		}
		defer body.Close()
		if status != http.StatusOK {
			return nil
		}
		fresh, err := io.ReadAll(body)
		if err != nil {
			return nil
		}
		if !bytesEqual(local, fresh) {
			p.invalidate(filepath.ToSlash(filepath.Dir(rel)))
		}
		return nil
	})
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// startBackgroundSync launches the ongoing sync machinery. Called once,
// after a successful join, alongside the event loop already started by
// join. Both modes resync right away: a mirror has everything to pull, and a
// proxy may hold a cache from an earlier run.
func (p *proxyState) startBackgroundSync(ctx context.Context) {
	go p.runSync(ctx)
	go p.runUsageReports(ctx)
	p.requestSync()
	if p.mirror {
		go p.runMirrorPollFallback(ctx)
	} else {
		go p.runPollFallback(ctx)
	}
}

// requestSync asks runSync for a pass. Requests made while one is already
// pending collapse into it, and it never blocks the event stream.
func (p *proxyState) requestSync() {
	select {
	case p.syncCh <- struct{}{}:
	default:
	}
}

// runSync is the only caller of reconcileWithManifest, so passes never
// overlap. A failed pass is retried after syncInterval.
func (p *proxyState) runSync(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-p.syncCh:
		case <-retry:
		case <-ctx.Done():
			return
		}
		retry = nil
		err := p.reconcileWithManifest(ctx)
		p.synced.Store(err == nil)
		if err == nil {
			p.lastSync.Store(time.Now().Unix())
		} else if ctx.Err() == nil {
			log.Printf("resync with upstream failed, retrying in %s: %v", p.syncInterval, err)
			retry = time.After(p.syncInterval)
		}
	}
}

// fetchManifest retrieves the upstream's full file listing (manifestEntry
// is defined in main.go, shared with the hub-side handler that produces it).
// Any incomplete response is an error, never a shorter listing.
func (p *proxyState) fetchManifest(ctx context.Context) ([]manifestEntry, error) {
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + "/-/hub/manifest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if p.upstreamUser != "" {
		req.SetBasicAuth(p.upstreamUser, p.upstreamPass)
	}
	resp, err := p.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("upstream manifest: " + resp.Status)
	}

	var entries []manifestEntry
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var e manifestEntry
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("upstream manifest: %w", err)
		}
		if e.Path != "" {
			entries = append(entries, e)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("upstream manifest: %w", err)
	}
	return entries, nil
}

// runMirrorPollFallback is runPollFallback's Hub Mirror counterpart: same
// ticker/connected-flag gating, but asks for a full resync (catching
// newly-added, changed and deleted content) instead of only re-validating
// cached maven-metadata.xml files.
func (p *proxyState) runMirrorPollFallback(ctx context.Context) {
	ticker := time.NewTicker(p.syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if !p.connected.Load() {
				p.requestSync()
			}
		case <-ctx.Done():
			return
		}
	}
}

// reconcileWithManifest brings root in line with the upstream manifest. Local
// files the upstream no longer has are removed. A file whose size or mtime
// differs is stale: a mirror replaces it, a proxy drops it. A mirror also
// fetches whatever is missing (bounded by mirrorConcurrency).
func (p *proxyState) reconcileWithManifest(ctx context.Context) error {
	// List local files before asking for the manifest, so a file cached in
	// between isn't mistaken for one the upstream deleted.
	local := map[string]fs.FileInfo{}
	err := filepath.WalkDir(p.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".hub-fetch-") {
			return ignoreNotExist(err)
		}
		info, err := d.Info()
		if err != nil {
			return ignoreNotExist(err)
		}
		rel, err := filepath.Rel(p.root, path)
		if err != nil {
			return err
		}
		local[filepath.ToSlash(rel)] = info
		return nil
	})
	if err != nil {
		return err
	}

	manifest, err := p.fetchManifest(ctx)
	if err != nil {
		return err
	}

	sem := make(chan struct{}, p.mirrorConcurrency)
	var wg sync.WaitGroup
	var failed atomic.Int64
	for _, e := range manifest {
		full, ok := safePath(p.root, "/"+e.Path)
		if !ok {
			continue
		}
		info, have := local[e.Path]
		delete(local, e.Path) // what remains afterwards is gone upstream
		if have && (e.ModTime == 0 || (info.Size() == e.Size && info.ModTime().UnixMicro() == e.ModTime)) {
			continue
		}
		if !p.mirror {
			if have {
				removeRetry(full)
			}
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(e manifestEntry, full string) {
			defer wg.Done()
			defer func() { <-sem }()
			res := p.fetchAndCache(ctx, e.Path)
			if res.err != nil {
				failed.Add(1)
				return
			}
			// The fetch may have joined one that started before the change,
			// so check what landed; a mismatch gets another pass.
			if res.status == http.StatusOK && e.ModTime != 0 {
				if info, err := os.Stat(full); err != nil || info.ModTime().UnixMicro() != e.ModTime {
					failed.Add(1)
				}
			}
		}(e, full)
	}
	wg.Wait()

	for rel := range local {
		if full, ok := safePath(p.root, "/"+rel); ok {
			removeRetry(full)
		}
	}
	if n := failed.Load(); n > 0 {
		return fmt.Errorf("%d files are still not current", n)
	}
	return nil
}
