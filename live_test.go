package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type downloads struct{ Active, Done []transferInfo }

func readDownloads(t *testing.T, url string) downloads {
	t.Helper()
	_, body := dashGet(t, url+downloadsPath)
	var d downloads
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return d
}

// A download is listed with its progress while it runs, and afterwards as
// complete or stopped early.
func TestLiveDownloads(t *testing.T) {
	repoRoot = t.TempDir()
	d := newDashboard(repoRoot, nil, "", "", false)
	release := make(chan struct{})
	srv := httptest.NewServer(d.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("1234"))
		w.(http.Flusher).Flush()
		<-release
		if strings.HasSuffix(r.URL.Path, "whole.jar") {
			w.Write([]byte("567890"))
		}
	})))
	defer srv.Close()

	finishedRequests := make(chan struct{})
	for _, name := range []string{"whole.jar", "cut.jar"} {
		resp, err := http.Get(srv.URL + "/g/a/1/" + name)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			finishedRequests <- struct{}{}
		}()
	}

	got := readDownloads(t, srv.URL)
	if len(got.Active) != 2 || got.Active[0].Sent != 4 || got.Active[0].Total != 10 || got.Active[0].Client != "" {
		t.Fatalf("in progress: %+v", got)
	}
	close(release)
	<-finishedRequests
	<-finishedRequests

	// The client can see the body end a moment before the handler returns.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got = readDownloads(t, srv.URL); len(got.Done) == 2 || time.Now().After(deadline) {
			break
		}
	}
	complete := map[string]bool{}
	for _, f := range got.Done {
		complete[f.File] = f.Complete
	}
	if len(got.Active) != 0 || len(got.Done) != 2 || !complete["g/a/1/whole.jar"] || complete["g/a/1/cut.jar"] {
		t.Errorf("finished: %+v", got)
	}
}

func TestLiveListsOnlyFiles(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "g/a/1/a.jar", "x")
	d := newDashboard(repoRoot, nil, "u", "p", true)
	h := d.wrap(newHandler("u", "p", true, false, false))
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/g/a/1/a.jar", nil),
		httptest.NewRequest(http.MethodHead, "/g/a/1/a.jar", nil),
		httptest.NewRequest(http.MethodGet, "/g/a/1/", nil),
		httptest.NewRequest(http.MethodGet, "/missing.jar", nil),
	} {
		req.SetBasicAuth("u", "p")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	_, done := d.transfers.snapshot(time.Now())
	if len(done) != 1 || done[0].File != "g/a/1/a.jar" || done[0].Client != "192.0.2.1" || !done[0].Complete {
		t.Errorf("done = %+v", done)
	}

	for _, path := range []string{livePath, downloadsPath} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s = %d, want 401", path, rec.Code)
		}
	}
}

func TestLivePolicyAllowsItsScript(t *testing.T) {
	_, rest, _ := strings.Cut(string(livePage), "<script>")
	script, _, ok := strings.Cut(rest, "</script>")
	sum := sha256.Sum256([]byte(script))
	if !ok || strings.Contains(script, "\r") || !strings.Contains(livePolicy, base64.StdEncoding.EncodeToString(sum[:])) {
		t.Error("the policy doesn't match the page's script")
	}
}

func TestBuildTool(t *testing.T) {
	for in, want := range map[string]string{
		"Apache-Maven/3.9.6 (Java 17.0.2; Linux 5.15.0)": "Maven 3.9.6",
		"Gradle/8.5 (Linux;5.15.0;amd64) (Azul;17)":      "Gradle 8.5",
		"Mozilla/5.0 (Windows NT 10.0) Chrome/120":       "Web browser",
		"curl/8.4.0":             "curl 8.4.0",
		"":                       "",
		strings.Repeat("x", 100): strings.Repeat("x", maxToolName),
	} {
		if got := buildTool(in); got != want {
			t.Errorf("buildTool(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLiveOriginOfDownloads(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "g/a/1/a.jar", "x")
	for _, show := range []bool{false, true} {
		d := newDashboard(repoRoot, nil, "", "", false)
		d.showAddresses = show
		h := d.wrap(newHandler("", "", false, false, false))
		for _, fromProxy := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodGet, "/g/a/1/a.jar", nil)
			req.Header.Set("User-Agent", "Apache-Maven/3.9.6 (Java 17)")
			if fromProxy {
				req.Header.Set(proxyHeader, "1")
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
		}
		_, done := d.transfers.snapshot(time.Now())
		client := ""
		if show {
			client = "192.0.2.1"
		}
		if len(done) != 2 || done[1].Tool != "Maven 3.9.6" || done[0].Tool != "Hub proxy or mirror" || done[0].Client != client || done[1].Client != client {
			t.Errorf("show=%v: %+v", show, done)
		}
	}
}

func TestLiveKeepsRecentDownloads(t *testing.T) {
	var ts transfers
	for range recentDownloads + 1 {
		ts.finish(ts.start("g/a/1/a.jar", "", "", 0))
	}
	if _, done := ts.snapshot(time.Now()); len(done) != 50 || done[0].ID != 51 {
		t.Errorf("kept %d, newest %d; want 50 and 51", len(done), done[0].ID)
	}
	if _, done := ts.snapshot(time.Now().Add(4 * time.Minute)); len(done) != 50 {
		t.Errorf("after 4 minutes: %d", len(done))
	}
	if _, done := ts.snapshot(time.Now().Add(6 * time.Minute)); len(done) != 0 {
		t.Errorf("after 6 minutes: %d", len(done))
	}
}
