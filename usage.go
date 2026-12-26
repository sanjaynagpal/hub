// Download tracking for the dashboard's list of versions nobody has downloaded
// lately. The hub records when each version directory was last downloaded and
// keeps that across restarts. Proxies and mirrors serve from their own disks,
// so they report what they served back to the hub.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// dataDir holds Hub's own files inside the repository root. Like
	// stagingDir it is hidden from clients and mirrors.
	dataDir = ".hub-data"

	usageName = "usage.json"
	usagePath = "/-/hub/used"

	// proxyHeader marks a request from a proxy or mirror. The hub doesn't count
	// those as downloads: a mirror fetches everything, whether or not anyone
	// wants it, and both report real use separately.
	proxyHeader = "X-Hub-Proxy"

	usageBatch = 5000 // most versions in one report
)

var (
	usageSaveInterval   = 5 * time.Minute
	usageReportInterval = 5 * time.Minute

	// usageMaxGap is how long tracking can be off (Hub stopped, or run without
	// it) before the history no longer says what wasn't downloaded.
	usageMaxGap = 24 * time.Hour
)

// versionOf returns the version directory, relative to the root, of the file
// at urlPath, given the layout group.../artifact/version/file. Metadata doesn't
// count: resolving versions reads it without using any of them.
func versionOf(urlPath string) (string, bool) {
	if strings.HasSuffix(urlPath, "/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(path.Clean("/"+urlPath), "/"), "/")
	if len(parts) < 4 || isMetadataName(parts[len(parts)-1]) {
		return "", false
	}
	return strings.Join(parts[:len(parts)-1], "/"), true
}

type usageLog struct {
	root string
	now  func() time.Time

	mu      sync.Mutex
	since   int64            // Unix seconds from which the history is complete
	used    map[string]int64 // version directory -> last download
	saveErr error
}

type usageFile struct {
	Since int64            `json:"since"`
	Saved int64            `json:"saved"`
	Used  map[string]int64 `json:"used"`
}

// openUsage loads the history kept under root, or starts one.
func openUsage(root string, now func() time.Time) *usageLog {
	u := &usageLog{root: root, now: now, since: now().Unix(), used: map[string]int64{}}
	data, err := os.ReadFile(filepath.Join(root, dataDir, usageName))
	var f usageFile
	if err == nil {
		err = json.Unmarshal(data, &f)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		log.Printf("download history unreadable, starting again: %v", err)
	default:
		if f.Used != nil {
			u.used = f.Used
		}
		if now().Sub(time.Unix(f.Saved, 0)) <= usageMaxGap {
			u.since = f.Since
		} else {
			log.Printf("downloads weren't tracked since %s, so the unused-version report starts again", time.Unix(f.Saved, 0).UTC().Format(timeLayout))
		}
	}
	u.save()
	return u
}

func (u *usageLog) mark(version string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.used[version] = u.now().Unix()
}

func (u *usageLog) snapshot() (since time.Time, used map[string]int64, saveErr error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return time.Unix(u.since, 0), maps.Clone(u.used), u.saveErr
}

func (u *usageLog) save() {
	u.mu.Lock()
	defer u.mu.Unlock()
	err := u.write()
	if err != nil && u.saveErr == nil {
		log.Printf("saving download history: %v", err)
	}
	u.saveErr = err
}

// write replaces the history file. u.mu must be held.
func (u *usageLog) write() error {
	data, err := json.Marshal(usageFile{Since: u.since, Saved: u.now().Unix(), Used: u.used})
	if err != nil {
		return err
	}
	dir := filepath.Join(u.root, dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, usageName+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return renameRetry(tmp, filepath.Join(dir, usageName))
}

func (u *usageLog) run(ctx context.Context) {
	ticker := time.NewTicker(usageSaveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			u.save()
		case <-ctx.Done():
			return
		}
	}
}

// receive takes a proxy's report: a JSON array of version directories.
func (u *usageLog) receive(w http.ResponseWriter, r *http.Request) {
	var versions []string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&versions); err != nil {
		http.Error(w, "bad report", http.StatusBadRequest)
		return
	}
	for _, v := range versions {
		full, ok := safePath(u.root, "/"+v)
		if !ok {
			continue
		}
		rel, err := filepath.Rel(u.root, full)
		if err != nil || isInternal(rel) {
			continue
		}
		// Only what's here, so that reports can't grow the history without end.
		if info, err := os.Stat(full); err == nil && info.IsDir() {
			u.mark(filepath.ToSlash(rel))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// pendingUse is what a proxy has served since its last report.
type pendingUse struct {
	mu       sync.Mutex
	versions map[string]bool
}

func (p *pendingUse) add(versions ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.versions == nil {
		p.versions = map[string]bool{}
	}
	for _, v := range versions {
		p.versions[v] = true
	}
}

func (p *pendingUse) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	versions := slices.Collect(maps.Keys(p.versions))
	p.versions = nil
	return versions
}

func (p *proxyState) noteUse(urlPath string) {
	if version, ok := versionOf(urlPath); ok {
		p.pending.add(version)
	}
}

func (p *proxyState) runUsageReports(ctx context.Context) {
	ticker := time.NewTicker(usageReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := p.reportUse(ctx); err != nil {
				log.Printf("reporting downloads to upstream (will retry): %v", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// reportUse sends the pending versions to the upstream, keeping those that
// couldn't be delivered.
func (p *proxyState) reportUse(ctx context.Context) error {
	versions := p.pending.take()
	for len(versions) > 0 {
		n := min(len(versions), usageBatch)
		if err := p.postUse(ctx, versions[:n]); err != nil {
			p.pending.add(versions...)
			return err
		}
		versions = versions[n:]
	}
	return nil
}

func (p *proxyState) postUse(ctx context.Context, versions []string) error {
	body, err := json.Marshal(versions)
	if err != nil {
		return err
	}
	u := *p.upstream
	u.Path = strings.TrimSuffix(u.Path, "/") + usagePath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(proxyHeader, "1")
	if p.upstreamUser != "" {
		req.SetBasicAuth(p.upstreamUser, p.upstreamPass)
	}
	resp, err := p.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil // the upstream isn't tracking downloads
	}
	return fmt.Errorf("upstream replied %s", resp.Status)
}
