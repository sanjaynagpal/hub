package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionOf(t *testing.T) {
	for in, want := range map[string]string{
		"/com/example/app/1.0/app-1.0.jar":      "com/example/app/1.0",
		"/com/example/app/1.0/app-1.0.jar.sha1": "com/example/app/1.0",
		"/com/example/app/maven-metadata.xml":   "",
		"/g/a/1.0-SNAPSHOT/maven-metadata.xml":  "",
		"/com/example/app/1.0/":                 "",
		"/notes.txt":                            "",
	} {
		if got, _ := versionOf(in); got != want {
			t.Errorf("versionOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// addVersion writes a version whose jar is dated at.
func addVersion(t *testing.T, version string, at time.Time) {
	t.Helper()
	writeRepoFile(t, version+"/a.jar", "jar")
	if err := os.Chtimes(filepath.Join(repoRoot, filepath.FromSlash(version), "a.jar"), at, at); err != nil {
		t.Fatal(err)
	}
}

func unusedPaths(v *unusedView) string {
	var paths []string
	for _, r := range v.Rows {
		paths = append(paths, r.Path)
	}
	return strings.Join(paths, " ")
}

func TestUnusedVersions(t *testing.T) {
	repoRoot = t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	old := now.Add(-1000 * time.Hour)
	addVersion(t, "g/a/1.0", old)
	addVersion(t, "g/a/2.0", old)

	d := newDashboard(repoRoot, nil, "", "", false)
	d.now = clock
	d.trackUsage(openUsage(repoRoot, clock), 90*24*time.Hour, false)

	// Old files, but nothing is known yet about who downloads them.
	if u := d.view().Unused; u.ReportsFrom == "" || u.Count != 0 {
		t.Fatalf("new history: %+v", u)
	}

	now = now.Add(89 * 24 * time.Hour)
	h := d.wrap(newHandler("", "", false, false, false))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/g/a/2.0/a.jar", nil))
	addVersion(t, "g/a/3.0", now)
	now = now.Add(2 * 24 * time.Hour)

	u := d.view().Unused
	if got := unusedPaths(u); got != "g/a/1.0" || u.Rows[0].Latest {
		t.Errorf("unused = %q %+v, want only g/a/1.0", got, u.Rows)
	}

	now = now.Add(100 * 24 * time.Hour)
	u = d.view().Unused
	if got := unusedPaths(u); got != "g/a/1.0 g/a/2.0 g/a/3.0" || !u.Rows[2].Latest || u.Rows[1].Latest {
		t.Errorf("unused = %q %+v", got, u.Rows)
	}
}

func TestUsageSurvivesRestartButNotAGap(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	first := openUsage(root, clock)
	first.mark("g/a/1.0")
	first.save()
	started := now

	now = now.Add(time.Hour)
	since, used, err := openUsage(root, clock).snapshot()
	if err != nil || !since.Equal(started) || used["g/a/1.0"] != started.Unix() {
		t.Errorf("after a restart: since %s, used %v, err %v", since, used, err)
	}

	now = now.Add(usageMaxGap + time.Hour)
	since, used, _ = openUsage(root, clock).snapshot()
	if !since.Equal(now) || len(used) != 1 {
		t.Errorf("after a gap: since %s (want %s), used %v", since, now, used)
	}
}

// A download served by a proxy counts on the hub; a proxy's own fetches don't.
func TestProxyReportsDownloads(t *testing.T) {
	repoRoot = t.TempDir()
	hubRoot := repoRoot
	addVersion(t, "g/a/1.0", time.Now())
	addVersion(t, "g/a/2.0", time.Now())

	usage := openUsage(hubRoot, time.Now)
	d := newDashboard(hubRoot, nil, "u", "p", false)
	d.trackUsage(usage, time.Hour, true)
	hub := httptest.NewServer(d.wrap(newHandler("u", "p", false, false, true)))
	defer hub.Close()

	upstream, err := url.Parse(hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	px := newProxyState(t.TempDir(), upstream, "u", "p", time.Minute, true, 1)
	proxy := httptest.NewServer(newProxyHandler(px, "", "", false))
	defer proxy.Close()

	// What a mirror does on its own.
	if res := px.fetchAndCache(context.Background(), "g/a/2.0/a.jar"); res.err != nil || res.status != http.StatusOK {
		t.Fatalf("fetch: %+v", res)
	}
	if _, used, _ := usage.snapshot(); len(used) != 0 {
		t.Fatalf("a proxy's fetch counted as a download: %v", used)
	}

	dashGet(t, proxy.URL+"/g/a/1.0/a.jar") // fetched
	dashGet(t, proxy.URL+"/g/a/2.0/a.jar") // cached
	if err := px.reportUse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, used, _ := usage.snapshot(); used["g/a/1.0"] == 0 || used["g/a/2.0"] == 0 {
		t.Errorf("used = %v, want both versions", used)
	}

	// The history is Hub's own: not served, listed or mirrored.
	usage.save()
	for _, p := range []string{"/" + dataDir + "/" + usageName, "/" + dataDir + "/"} {
		if code, _ := dashGet(t, hub.URL+p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, hub.URL+"/-/hub/manifest", nil)
	req.SetBasicAuth("u", "p")
	if code, body := do(t, req); code != http.StatusOK || strings.Contains(body, dataDir) {
		t.Errorf("manifest %d: %s", code, body)
	}

	// Reports need credentials.
	bad, _ := http.NewRequest(http.MethodPost, hub.URL+usagePath, strings.NewReader(`["g/a/1.0"]`))
	if code, _ := do(t, bad); code != http.StatusUnauthorized {
		t.Errorf("anonymous report = %d, want 401", code)
	}
}

func TestProxyKeepsReportsUntilDelivered(t *testing.T) {
	status := http.StatusBadGateway
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	defer hub.Close()
	upstream, _ := url.Parse(hub.URL)
	px := newProxyState(t.TempDir(), upstream, "", "", time.Minute, false, 1)
	px.noteUse("/g/a/1.0/a.jar")

	if err := px.reportUse(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	status = http.StatusMethodNotAllowed // an upstream that doesn't track
	if err := px.reportUse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left := px.pending.take(); len(left) != 0 {
		t.Errorf("still pending: %v", left)
	}
}

func do(t *testing.T, req *http.Request) (int, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}
