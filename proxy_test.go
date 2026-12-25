package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newUpstreamServer builds a standalone Hub (allow-proxies enabled) to act
// as a proxy's upstream, plus a request counter for the given path prefix.
func newUpstreamServer(t *testing.T, user, pass string) (*httptest.Server, *int32) {
	t.Helper()
	repoRoot = t.TempDir()
	eventsBroadcaster = newEventBroadcaster()
	t.Cleanup(func() { eventsBroadcaster = nil })

	var hits int32
	inner := newHandler(user, pass, false, false, true)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path != "/-/hub/events" {
			atomic.AddInt32(&hits, 1)
		}
		inner.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(handler)
	return srv, &hits
}

// newTestProxy builds a proxyState + handler pointed at upstream, joins it
// (failing the test if join doesn't succeed quickly), and returns both the
// running proxy server and a cancel func that must be called (via
// t.Cleanup, registered BEFORE the upstream's own Close) to stop its
// background event-stream connection before the upstream server closes.
// It does NOT call startBackgroundSync -- tests that need the poll
// fallback or a mirror's full sync call that themselves so they can
// control timing.
func newTestProxy(t *testing.T, upstream *httptest.Server, user, pass string) (*httptest.Server, *proxyState) {
	t.Helper()
	return newTestProxyState(t, upstream, user, pass, false)
}

// newTestMirror is newTestProxy's Hub Mirror counterpart.
func newTestMirror(t *testing.T, upstream *httptest.Server, user, pass string) (*httptest.Server, *proxyState) {
	t.Helper()
	return newTestProxyState(t, upstream, user, pass, true)
}

func newTestProxyState(t *testing.T, upstream *httptest.Server, user, pass string, mirror bool) (*httptest.Server, *proxyState) {
	t.Helper()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	px := newProxyState(t.TempDir(), u, user, pass, 24*time.Hour, mirror, 8) // poll fallback not exercised by default
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := px.join(ctx, 5*time.Second); err != nil {
		t.Fatalf("join: %v", err)
	}
	if mirror {
		// A mirror is only meaningfully a mirror with its eager full sync
		// running -- unlike a plain proxy, which is fully functional via
		// on-demand fetch-through alone, so newTestProxy leaves background
		// sync to tests that specifically want to exercise it.
		px.startBackgroundSync(ctx)
	}
	srv := httptest.NewServer(newProxyHandler(px, "", "", false))
	t.Cleanup(srv.Close)
	return srv, px
}

func TestJoinFailsFastWhenUpstreamUnreachable(t *testing.T) {
	// Bind an ephemeral port, then close it -- connecting there fails
	// immediately (connection refused), well under the join timeout.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	u, _ := url.Parse("http://" + addr)
	px := newProxyState(t.TempDir(), u, "", "", time.Minute, false, 8)

	start := time.Now()
	err = px.join(context.Background(), 2*time.Second)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("join against an unreachable upstream: got nil error, want one")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("join took %s to fail against an unreachable upstream, want well under its 2s timeout", elapsed)
	}
}

func TestCacheMissFetchesThroughAndCaches(t *testing.T) {
	upstream, hits := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	proxy, px := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	code, body := get(t, proxy.URL, snapDir+"/x.jar")
	if code != http.StatusOK || body != "hello world" {
		t.Fatalf("GET through proxy: got %d %q, want 200 %q", code, body, "hello world")
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits after first fetch: got %d, want 1", got)
	}

	full, ok := safePath(px.root, "/"+snapDir+"/x.jar")
	if !ok {
		t.Fatal("safePath rejected the cached artifact's own path")
	}
	if _, err := os.Stat(full); err != nil {
		t.Fatalf("fetched artifact was not persisted to the cache root: %v", err)
	}
}

func TestCacheHitAvoidsRefetch(t *testing.T) {
	upstream, hits := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	proxy, _ := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	if code, _ := get(t, proxy.URL, snapDir+"/x.jar"); code != http.StatusOK {
		t.Fatalf("first GET: got %d", code)
	}
	if code, _ := get(t, proxy.URL, snapDir+"/x.jar"); code != http.StatusOK {
		t.Fatalf("second GET: got %d", code)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits after two GETs of a cached file: got %d, want 1", got)
	}
}

func TestSingleflightCollapsesConcurrentMisses(t *testing.T) {
	upstream, hits := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	proxy, _ := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	const n = 20
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = get(t, proxy.URL, snapDir+"/x.jar")
		}(i)
	}
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("concurrent GET %d: got %d, want 200", i, c)
		}
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits for %d concurrent misses of the same path: got %d, want 1", n, got)
	}
}

func TestProxyPutDeleteAlways405(t *testing.T) {
	upstream, _ := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)

	proxy, _ := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	if code := put(t, proxy.URL, snapDir+"/x.jar", "data", "deployer", "s3cret"); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT on proxy: got %d, want 405", code)
	}
	req, err := http.NewRequest(http.MethodDelete, proxy.URL+"/"+snapDir+"/x.jar", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("deployer", "s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE on proxy: got %d, want 405", resp.StatusCode)
	}
}

func TestEventDrivenInvalidationCausesRefetch(t *testing.T) {
	upstream, hits := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "version one")

	proxy, _ := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	if code, body := get(t, proxy.URL, snapDir+"/x.jar"); code != http.StatusOK || body != "version one" {
		t.Fatalf("initial GET: got %d %q", code, body)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits after initial GET: got %d, want 1", got)
	}

	mustPut(t, upstream.URL, snapDir+"/x.jar", "version two")

	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body := get(t, proxy.URL, snapDir+"/x.jar")
		if code == http.StatusOK && body == "version two" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy never reflected the upstream change: last got %d %q", code, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMirrorEagerlyPullsEverythingOnStartup(t *testing.T) {
	upstream, hits := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	// Seed BEFORE the mirror exists, unlike the proxy tests -- a mirror
	// must discover and pull this without any client ever requesting it.
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	_, px := newTestMirror(t, upstream, "deployer", "s3cret")

	full, ok := safePath(px.root, "/"+snapDir+"/x.jar")
	if !ok {
		t.Fatal("safePath rejected the artifact's own path")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(full); err == nil {
			if string(data) != "hello world" {
				t.Fatalf("mirrored content: got %q, want %q", data, "hello world")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mirror never eagerly pulled the pre-existing upstream artifact")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt32(hits) < 1 {
		t.Fatal("mirror's eager sync never actually fetched from upstream")
	}
}

func TestMirrorPollFallbackDiscoversNewContent(t *testing.T) {
	upstream, _ := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)

	_, px := newTestMirror(t, upstream, "deployer", "s3cret")

	// Added AFTER the mirror's initial sync already ran -- only a
	// manifest-based reconciliation pass (not the narrower proxy poll,
	// which only re-checks already-cached metadata) can discover this.
	mustPut(t, upstream.URL, "com/example/other/2.0.0/y.jar", "new content")

	px.reconcileWithManifest(context.Background())

	full, ok := safePath(px.root, "/com/example/other/2.0.0/y.jar")
	if !ok {
		t.Fatal("safePath rejected the new artifact's path")
	}
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("reconcileWithManifest did not pull the new upstream artifact: %v", err)
	}
	if string(data) != "new content" {
		t.Fatalf("reconciled content: got %q, want %q", data, "new content")
	}
}

func TestMirrorOrphanCleanup(t *testing.T) {
	upstream, _ := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	_, px := newTestMirror(t, upstream, "deployer", "s3cret")

	// A file that exists locally but was never part of the upstream
	// manifest -- e.g. an artifact removed upstream while this mirror was
	// disconnected. reconcileWithManifest must clean it up.
	orphan, ok := safePath(px.root, "/com/example/gone/9.9.9/orphan.jar")
	if !ok {
		t.Fatal("safePath rejected the orphan's path")
	}
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	px.reconcileWithManifest(context.Background())

	if _, err := os.Stat(orphan); err == nil {
		t.Fatal("reconcileWithManifest left behind a file no longer present upstream")
	}
}

func TestProxyDirectoryRequestNotCached(t *testing.T) {
	upstream, _ := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, snapDir+"/x.jar", "hello world")

	proxy, px := newTestProxy(t, upstream, "deployer", "s3cret")
	t.Cleanup(proxy.Close)

	code, _ := get(t, proxy.URL, snapDir+"/")
	if code != http.StatusOK {
		t.Fatalf("GET of a directory-shaped path through the proxy: got %d, want 200", code)
	}
	full, ok := safePath(px.root, "/"+snapDir)
	if !ok {
		t.Fatal("safePath rejected the version dir's own path")
	}
	if info, err := os.Stat(full); err == nil && !info.IsDir() {
		t.Fatalf("a directory-shaped request was cached as a file at %s", full)
	}
}

// ---- resync after notices, reconnects and failures --------------------------

// waitForContent polls until root/rel holds want, or is gone when want is "".
func waitForContent(t *testing.T, root, rel, want string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	var got []byte
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, err = os.ReadFile(full)
		if want == "" && os.IsNotExist(err) || want != "" && err == nil && string(got) == want {
			return
		}
	}
	t.Fatalf("%s: got %q (err %v), want %q", rel, got, err, want)
}

// A mirror that stays connected must pick up new and changed files, and must
// keep the rest when an artifact-level notice arrives.
func TestMirrorFollowsUpstreamWhileConnected(t *testing.T) {
	upstream, _ := newUpstreamServer(t, "deployer", "s3cret")
	t.Cleanup(upstream.Close)
	mustPut(t, upstream.URL, "g/a/1.0/a-1.0.jar", "one")
	_, px := newTestMirror(t, upstream, "deployer", "s3cret")
	waitForContent(t, px.root, "g/a/1.0/a-1.0.jar", "one")

	mustPut(t, upstream.URL, "g/a/2.0/a-2.0.jar", "two")
	waitForContent(t, px.root, "g/a/2.0/a-2.0.jar", "two")

	mustPut(t, upstream.URL, "g/a/maven-metadata.xml", "ignored") // mvn deploy does this
	mustPut(t, upstream.URL, "g/a/1.0/a-1.0.jar", "uno")          // same size, new content
	waitForContent(t, px.root, "g/a/1.0/a-1.0.jar", "uno")
	waitForContent(t, px.root, "g/a/2.0/a-2.0.jar", "two")
}

// A change whose notice never arrived is caught when the stream reconnects.
func TestReconnectCatchesMissedChanges(t *testing.T) {
	for name, mirror := range map[string]bool{"proxy": false, "mirror": true} {
		t.Run(name, func(t *testing.T) {
			upstream, _ := newUpstreamServer(t, "", "")
			t.Cleanup(upstream.Close)
			mustPut(t, upstream.URL, "g/a/1.0/a-1.0.jar", "old")
			mustPut(t, upstream.URL, "g/b/1.0/b-1.0.jar", "doomed")
			srv, px := newTestProxyState(t, upstream, "", "", mirror)
			if !mirror {
				px.startBackgroundSync(t.Context())
				for _, p := range []string{"/g/a/1.0/a-1.0.jar", "/g/b/1.0/b-1.0.jar"} {
					resp, err := http.Get(srv.URL + p)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
				}
			}
			waitForContent(t, px.root, "g/a/1.0/a-1.0.jar", "old")
			waitForContent(t, px.root, "g/b/1.0/b-1.0.jar", "doomed")

			// Change the upstream's disk directly, so no notice is sent.
			if err := os.WriteFile(filepath.Join(repoRoot, "g", "a", "1.0", "a-1.0.jar"), []byte("newer"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(repoRoot, "g", "b")); err != nil {
				t.Fatal(err)
			}
			upstream.CloseClientConnections()

			want := "" // a proxy drops the stale copy
			if mirror {
				want = "newer"
			}
			waitForContent(t, px.root, "g/a/1.0/a-1.0.jar", want)
			waitForContent(t, px.root, "g/b/1.0/b-1.0.jar", "")
		})
	}
}

// A cut-off listing must not be mistaken for a shorter repository.
func TestTruncatedManifestDeletesNothing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"path":"other.jar","size":1,"mtime":1}`+"\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	px := newProxyState(t.TempDir(), u, "", "", time.Minute, true, 1)
	keep := filepath.Join(px.root, "keep.jar")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := px.reconcileWithManifest(t.Context()); err == nil {
		t.Fatal("expected an error for a truncated manifest")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("file was removed: %v", err)
	}
}

// The idle timeout bounds gaps in a download, not its total length.
func TestUpstreamDownloadIdleTimeout(t *testing.T) {
	const idle = 500 * time.Millisecond
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func() {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
		}
		switch r.URL.Path {
		case "/slow.jar": // longer than idle in total, never idle that long
			for range 8 {
				send()
				time.Sleep(100 * time.Millisecond)
			}
		case "/stalls-midway.jar":
			send()
			<-r.Context().Done()
		case "/never-answers.jar":
			<-r.Context().Done()
		}
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	px := newProxyState(t.TempDir(), u, "", "", time.Minute, false, 1)
	px.fetchIdle = idle
	srv := httptest.NewServer(newProxyHandler(px, "", "", false))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		path   string
		status int
		cached string
	}{
		{"slow.jar", http.StatusOK, "xxxxxxxx"},
		{"stalls-midway.jar", http.StatusGatewayTimeout, ""},
		{"never-answers.jar", http.StatusGatewayTimeout, ""},
	} {
		resp, err := http.Get(srv.URL + "/" + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
		got, _ := os.ReadFile(filepath.Join(px.root, tc.path))
		if string(got) != tc.cached {
			t.Errorf("%s: cached %q, want %q", tc.path, got, tc.cached)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(px.root, ".hub-fetch-*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

// A connection that stays open but says nothing is dropped and redialed.
func TestSilentEventStreamReconnects(t *testing.T) {
	var connects atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	px := newProxyState(t.TempDir(), u, "", "", time.Minute, false, 1)
	px.eventIdleTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // runs before upstream.Close
	if err := px.join(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); connects.Load() < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("connected %d times, want at least 3", connects.Load())
		}
	}
}
