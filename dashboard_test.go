package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeRepoFile(t *testing.T, rel, content string) {
	t.Helper()
	full := filepath.Join(repoRoot, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func dashGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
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

func TestScanRepo(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "com/example/app/1.0/app-1.0.jar", "12345")
	writeRepoFile(t, "com/example/app/1.0/app-1.0.jar.sha1", "x")
	writeRepoFile(t, "com/example/app/1.1/app-1.1.jar", "1")
	writeRepoFile(t, "com/example/app/maven-metadata.xml", "m")
	writeRepoFile(t, "org/demo/lib/2.0/lib-2.0.pom", "12")
	writeRepoFile(t, "notes.txt", "1")
	writeRepoFile(t, stagingDir+"/upload-1", "unfinished")
	writeRepoFile(t, "com/example/app/1.0/.hub-fetch-1", "unfinished")

	s := scanRepo(repoRoot)
	if s.Artifacts != 2 || s.Versions != 3 || s.Files != 6 || s.bytes != 11 || s.Incomplete {
		t.Errorf("artifacts=%d versions=%d files=%d bytes=%d incomplete=%v, want 2 3 6 11 false", s.Artifacts, s.Versions, s.Files, s.bytes, s.Incomplete)
	}
	want := map[string]int64{"com.example": 8, "org.demo": 2, "(other)": 1}
	for group, size := range want {
		if s.groups[group] != size {
			t.Errorf("group %s = %d, want %d (all: %v)", group, s.groups[group], size, s.groups)
		}
	}
	if len(s.recent) != 4 {
		t.Errorf("recent = %v, want the 4 files that aren't checksums or metadata", s.recent)
	}
}

func TestScanRepoKeepsNewestFiles(t *testing.T) {
	repoRoot = t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 200 {
		rel := "g/a/1/f" + strings.Repeat("x", i) + ".jar"
		if i > 100 { // keep names within filesystem limits
			rel = "g/a/2/f" + strings.Repeat("x", i-100) + ".jar"
		}
		writeRepoFile(t, rel, "")
		at := base.Add(time.Duration(i*37%200) * time.Minute)
		if err := os.Chtimes(filepath.Join(repoRoot, filepath.FromSlash(rel)), at, at); err != nil {
			t.Fatal(err)
		}
	}
	recent := scanRepo(repoRoot).recent
	if len(recent) != dashboardRecent {
		t.Fatalf("got %d files, want %d", len(recent), dashboardRecent)
	}
	for i, f := range recent {
		if want := base.Add(time.Duration(199-i) * time.Minute); !f.modTime.Equal(want) {
			t.Errorf("recent[%d] modified %s, want %s", i, f.modTime, want)
		}
	}
}

func TestDashboardPageAndTraffic(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "com/example/app/1.0/app #1.jar", "hello")
	d := newDashboard(repoRoot, nil, "", "", false)
	srv := httptest.NewServer(d.wrap(newHandler("", "", false, false, false)))
	defer srv.Close()

	dashGet(t, srv.URL+"/com/example/app/1.0/app%20%231.jar")
	dashGet(t, srv.URL+"/missing.jar")
	dashGet(t, srv.URL+healthPath) // not counted

	code, page := dashGet(t, srv.URL+dashboardPath)
	// A Windows checkout can give the embedded page CRLF line endings.
	page = strings.ReplaceAll(page, "\r\n", "\n")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, want := range []string{
		"Hub dashboard",
		"com.example",
		`href="../../com/example/app/1.0/app%20%231.jar"`,
		"<tr><th>Reads<td class=\"num\">1\n",
		"<tr><th>Not found (404)<td class=\"num\">1\n",
		"<tr><th>Total<td class=\"num\">2\n",
		`<td style="--v:2">2`,
		`style="--max:4"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	// html/template writes this in place of a value it refuses to insert.
	if strings.Contains(page, "ZgotmplZ") {
		t.Error("a value was rejected by the template's escaping")
	}
	if strings.Contains(page, "Cache hit rate") {
		t.Error("hub mode shows a cache hit rate")
	}
}

func TestDashboardReadAuth(t *testing.T) {
	repoRoot = t.TempDir()
	d := newDashboard(repoRoot, nil, "u", "p", true)
	h := d.wrap(newHandler("u", "p", true, false, false))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, dashboardPath, nil))
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "dashboard") {
		t.Errorf("without credentials: %d %q", rec.Code, rec.Body)
	}

	req := httptest.NewRequest(http.MethodGet, dashboardPath, nil)
	req.SetBasicAuth("u", "p")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("with credentials: %d", rec.Code)
	}
}

func TestDashboardOffByDefault(t *testing.T) {
	repoRoot = t.TempDir()
	srv := httptest.NewServer(newHandler("", "", false, false, false))
	defer srv.Close()
	if code, _ := dashGet(t, srv.URL+dashboardPath); code != http.StatusNotFound {
		t.Errorf("status %d, want 404", code)
	}
}

func TestDashboardHoursExpire(t *testing.T) {
	repoRoot = t.TempDir()
	now := time.Date(2026, 3, 1, 12, 30, 0, 0, time.UTC)
	d := newDashboard(repoRoot, nil, "", "", false)
	d.now = func() time.Time { return now }
	req := httptest.NewRequest(http.MethodGet, "/a", nil)
	d.record(req, http.StatusOK, 1)

	now = now.Add(23 * time.Hour)
	d.record(req, http.StatusOK, 1)
	hours := d.view().Hours
	if len(hours) != trafficHours || hours[0].Requests != 1 || hours[23].Requests != 1 || hours[0].Label != "12:00" {
		t.Errorf("after 23h: %v", hours)
	}

	now = now.Add(time.Hour) // the first bucket is now 24 hours old
	v := d.view()
	var sum int64
	for _, h := range v.Hours {
		sum += h.Requests
	}
	if sum != 1 || v.Traffic.Requests != 2 {
		t.Errorf("after 24h: %d in the chart, %d in total; want 1 and 2", sum, v.Traffic.Requests)
	}
}

func TestDashboardProxy(t *testing.T) {
	repoRoot = t.TempDir()
	px := newProxyState(repoRoot, nil, "", "", time.Minute, false, 1)
	writeRepoFile(t, "g/a/1/a.jar", "x")
	d := newDashboard(repoRoot, px, "", "", false)
	srv := httptest.NewServer(d.wrap(newProxyHandler(px, "", "", false)))
	defer srv.Close()
	dashGet(t, srv.URL+"/g/a/1/a.jar")

	_, page := dashGet(t, srv.URL+dashboardPath)
	for _, want := range []string{"Running as a proxy", "disconnected, serving from cache", "Cache hit rate", "1 of 1 requests"} {
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestAxisMax(t *testing.T) {
	for in, want := range map[int64]int64{0: 4, 4: 4, 5: 8, 9: 12, 13: 20, 41: 80, 401: 800, 1000: 1200} {
		if got := axisMax(in); got != want {
			t.Errorf("axisMax(%d) = %d, want %d", in, got, want)
		}
	}
}
