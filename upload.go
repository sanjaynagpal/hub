// Uploads are streamed into a staging directory and renamed into place, so a
// reader never sees a partial artifact, a slow upload doesn't hold up other
// writes, and a failed one leaves any existing file alone.
package main

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// stagingDir holds uploads in progress. It's inside the repository root so the
// final rename stays on one filesystem (and within the service's writable
// paths), and it is hidden from clients and mirrors.
const stagingDir = ".hub-uploads"

// uploadsInProgress is read-locked by each upload, so that shutdown can wait
// for cut-off ones to remove their temp files. Lock it before mu.
var uploadsInProgress sync.RWMutex

// isInternal reports whether rel, a path relative to the root in either slash
// style, is one of Hub's own directories (stagingDir, dataDir) or inside one.
func isInternal(rel string) bool {
	first, _, _ := strings.Cut(strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(rel)), "/"), "/")
	// Some filesystems ignore case.
	return strings.EqualFold(first, stagingDir) || strings.EqualFold(first, dataDir)
}

// repoFS is http.Dir without Hub's own directories.
type repoFS struct{ http.Dir }

func (r repoFS) Open(name string) (http.File, error) {
	if isInternal(name) {
		return nil, fs.ErrNotExist
	}
	f, err := r.Dir.Open(name)
	if err != nil || path.Clean("/"+name) != "/" {
		return f, err
	}
	return rootDir{f}, nil
}

// rootDir leaves Hub's own directories out of the root's listing.
type rootDir struct{ http.File }

func (d rootDir) Readdir(n int) ([]fs.FileInfo, error) {
	infos, err := d.File.Readdir(n)
	visible := infos[:0]
	for _, info := range infos {
		if !isInternal(info.Name()) {
			visible = append(visible, info)
		}
	}
	return visible, err
}

// receiveUpload streams the request body into a new file in the staging
// directory and returns its name. On failure it has already replied and
// removed the file.
func receiveUpload(w http.ResponseWriter, r *http.Request) (string, bool) {
	staging := filepath.Join(repoRoot, stagingDir)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		writeError(w, r, http.StatusInternalServerError, "could not create directory", err)
		return "", false
	}
	f, err := os.CreateTemp(staging, "upload-*")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "could not create file", err)
		return "", false
	}

	body := io.Reader(r.Body)
	if maxUploadSize > 0 {
		body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	}
	// Don't let a client that stops sending keep the connection and its temp
	// file forever.
	rc := http.NewResponseController(w)
	_, err = io.Copy(f, &idleTimeoutReader{r: body, rc: rc})
	if err == nil {
		err = f.Chmod(0o644) // CreateTemp makes it private
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "upload exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
		} else if errors.Is(err, os.ErrDeadlineExceeded) {
			writeError(w, r, http.StatusRequestTimeout, "upload stalled", err)
		} else {
			writeError(w, r, http.StatusInternalServerError, "upload failed", err)
		}
		return "", false
	}
	// Clear the deadline so it can't cut off the rest of this request. (On
	// failure it stays, bounding the server's drain of the unread body.)
	_ = rc.SetReadDeadline(time.Time{})
	return f.Name(), true
}

// uploadIdleTimeout is the longest a PUT body may go without delivering any
// data. A var so tests can shorten it.
var uploadIdleTimeout = 60 * time.Second

// idleTimeoutReader pushes the connection's read deadline out before each
// read, bounding the gap between chunks but not the upload as a whole.
type idleTimeoutReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (t *idleTimeoutReader) Read(p []byte) (int, error) {
	// Unsupported by some ResponseWriters (httptest.ResponseRecorder); the
	// upload then simply has no idle bound.
	_ = t.rc.SetReadDeadline(time.Now().Add(uploadIdleTimeout))
	return t.r.Read(p)
}
