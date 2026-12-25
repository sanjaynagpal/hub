package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func getHealth(t *testing.T, base string) health {
	t.Helper()
	resp, err := http.Get(base + healthPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health: status %d, err %v", resp.StatusCode, err)
	}
	return h
}

func TestHealth(t *testing.T) {
	// Anonymous even with -read-auth.
	repoRoot = t.TempDir()
	hub := httptest.NewServer(newHandler("u", "p", true, false, false))
	defer hub.Close()
	if h := getHealth(t, hub.URL); h.Status != "ok" || h.Mode != "hub" || h.Synced != nil {
		t.Fatalf("hub health: %+v", h)
	}

	upstream, _ := newUpstreamServer(t, "", "")
	t.Cleanup(upstream.Close)
	srv, px := newTestMirror(t, upstream, "", "")
	for deadline := time.Now().Add(5 * time.Second); !px.synced.Load(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("mirror never synced")
		}
	}
	h := getHealth(t, srv.URL)
	if h.Mode != "mirror" || h.UpstreamConnected == nil || !*h.UpstreamConnected || !*h.Synced || h.LastSync == "" {
		t.Fatalf("mirror health: %+v", h)
	}
}

func TestImmutableReleases(t *testing.T) {
	immutableReleases = true
	defer func() { immutableReleases = false }()
	srv := newTestServer(t)
	put := func(path, body string, want int) {
		t.Helper()
		resp := doPut(t, srv.URL, path, body)
		if resp != want {
			t.Errorf("PUT %s: got %d, want %d", path, resp, want)
		}
	}
	put("g/a/1.0/a-1.0.jar", "first", http.StatusCreated)
	put("g/a/1.0/a-1.0.jar", "second", http.StatusConflict)
	put("g/a/1.0/a-1.0.pom", "new file, same release", http.StatusCreated)
	put("g/a/1.0/a-1.0.jar.sha1", "abc", http.StatusCreated)
	put("g/a/1.0/a-1.0.jar.sha1", "def", http.StatusConflict)
	put("g/a/2.0-SNAPSHOT/a-2.0-SNAPSHOT.jar", "x", http.StatusCreated)
	put("g/a/2.0-SNAPSHOT/a-2.0-SNAPSHOT.jar", "y", http.StatusCreated)
	put("g/a/maven-metadata.xml", "ignored", http.StatusCreated) // every deploy does this

	data, err := os.ReadFile(filepath.Join(repoRoot, "g", "a", "1.0", "a-1.0.jar"))
	if err != nil || string(data) != "first" {
		t.Fatalf("release changed: %q %v", data, err)
	}
}

func doPut(t *testing.T, base, path, body string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, base+"/"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("deployer", "s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// startServe runs serve on a free port and returns its address, a function
// that asks it to shut down, and its result.
func startServe(t *testing.T, timeout time.Duration, handler http.Handler, onShutdown func()) (string, func(), chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, serveConfig{addr: addr, shutdownTimeout: timeout}, handler, onShutdown) }()
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return addr, cancel, done
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not start")
	return "", nil, nil
}

// staged lists the uploads in progress.
func staged(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot, stagingDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// beginUpload sends half of a 10-byte PUT, waits for its temp file to appear,
// and returns the connection and the path the upload will end up at.
func beginUpload(t *testing.T, addr string) (net.Conn, string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	io.WriteString(conn, "PUT /g/a/1.0/a-1.0.jar HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nhello")
	file := filepath.Join(repoRoot, "g", "a", "1.0", "a-1.0.jar")
	for range 100 {
		if len(staged(t)) == 1 {
			return conn, file
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("upload did not start")
	return nil, ""
}

func waitServe(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
}

func TestShutdownFinishesUploadAndEndsEventStreams(t *testing.T) {
	repoRoot = t.TempDir()
	eventsBroadcaster = newEventBroadcaster()
	b := eventsBroadcaster
	t.Cleanup(func() { eventsBroadcaster = nil })
	addr, stop, done := startServe(t, 5*time.Second, newHandler("", "", false, false, true), b.close)

	stream, err := http.Get("http://" + addr + "/-/hub/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	conn, file := beginUpload(t, addr)

	stop()
	if _, err := io.ReadAll(stream.Body); err != nil {
		t.Fatalf("event stream: %v", err)
	}
	io.WriteString(conn, "world")
	waitServe(t, done)
	if data, err := os.ReadFile(file); err != nil || string(data) != "helloworld" {
		t.Fatalf("upload: %q %v", data, err)
	}
}

func TestShutdownTimeoutRemovesPartialUpload(t *testing.T) {
	repoRoot = t.TempDir()
	addr, stop, done := startServe(t, 200*time.Millisecond, newHandler("", "", false, false, false), func() {})
	_, file := beginUpload(t, addr)
	stop()
	waitServe(t, done)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
	if left := staged(t); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestExpiryWarning(t *testing.T) {
	now := time.Now()
	week := 7 * 24 * time.Hour
	for _, tc := range []struct {
		left, within time.Duration
		warn         bool
	}{
		{30 * 24 * time.Hour, week, false},
		{3 * 24 * time.Hour, week, true},
		{-time.Hour, week, true},
		{-time.Hour, 0, false},
	} {
		if got := expiryWarning(now.Add(tc.left), now, tc.within); (got != "") != tc.warn {
			t.Errorf("left %s within %s: %q", tc.left, tc.within, got)
		}
	}
}
