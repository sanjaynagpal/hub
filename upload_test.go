package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUploadIsInvisibleUntilComplete(t *testing.T) {
	repoRoot = t.TempDir()
	eventsBroadcaster = newEventBroadcaster()
	t.Cleanup(func() { eventsBroadcaster = nil })
	srv := httptest.NewServer(newHandler("", "", false, false, true))
	t.Cleanup(srv.Close)
	mustPutAnon := func(path, body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s: %d", path, resp.StatusCode)
		}
	}
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(data)
	}
	const jar = "/g/a/1.0/a-1.0.jar"
	mustPutAnon(jar, "original")

	// An overwrite stalls halfway.
	conn, file := beginUpload(t, srv.Listener.Addr().String())
	if _, body := get(jar); body != "original" {
		t.Fatalf("during the upload: %q, want the old content", body)
	}
	mustPutAnon("/g/b/1.0/b-1.0.jar", "not blocked") // would hang if the lock were held

	temp := "/" + stagingDir + "/" + filepath.Base(staged(t)[0])
	for _, path := range []string{temp, "/" + stagingDir + "/", "/.HUB-UPLOADS/"} {
		if code, _ := get(path); code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, code)
		}
	}
	for _, path := range []string{"/", "/-/hub/manifest"} {
		if _, body := get(path); strings.Contains(body, stagingDir) {
			t.Errorf("GET %s shows the staging directory: %s", path, body)
		}
	}

	// The client gives up: the existing file must survive.
	conn.(*net.TCPConn).CloseWrite()
	io.ReadAll(conn)
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("after a failed overwrite: %q %v", data, err)
	}
	if left := staged(t); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}

	mustPutAnon(jar, "replaced")
	if _, body := get(jar); body != "replaced" {
		t.Fatalf("after a good overwrite: %q", body)
	}
}

func TestStagingDirIsNotWritable(t *testing.T) {
	repoRoot = t.TempDir()
	h := newHandler("", "", false, false, false)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/"+stagingDir+"/x", strings.NewReader("x")))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", method, rec.Code)
		}
	}
}
