// The dashboard (-dashboard): one server-rendered page at /-/hub/dashboard with
// health, repository contents and traffic since start, in both modes. Charts are
// plain HTML drawn with CSS, so there is no script and nothing is loaded from
// anywhere else.
package main

import (
	"bytes"
	"cmp"
	_ "embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dashboardPath = "/-/hub/dashboard"

	trafficHours    = 24
	dashboardGroups = 8
	dashboardRecent = 10
)

//go:embed dashboard.html
var dashboardHTML string

var dashboardTemplate = template.Must(template.New("dashboard").Parse(dashboardHTML))

// scanMaxAge is how long one walk of the repository is reused, so that page
// loads can't keep the disk busy. A var so tests can shorten it.
var scanMaxAge = 30 * time.Second

type dashboard struct {
	root       string
	proxy      *proxyState // nil in hub mode
	user, pass string
	readAuth   bool
	started    time.Time
	now        func() time.Time

	trafficMu sync.Mutex
	totals    trafficTotals
	hours     [trafficHours]struct{ hour, requests int64 } // ring indexed by Unix hour

	catalog   bool // link to it
	transfers transfers
	// showAddresses puts client addresses on the live page even without a password.
	showAddresses bool

	// Set by trackUsage; usage is nil when downloads aren't tracked.
	usage         *usageLog
	unusedAfter   time.Duration
	acceptReports bool // from proxies

	scanMu    sync.Mutex
	scanned   time.Time
	lastSweep repoScan
}

type trafficTotals struct {
	Requests, Reads, Writes, Deletes int64
	NotFound, Refused, ServerErrors  int64
	bytesIn, bytesOut                int64
}

func newDashboard(root string, proxy *proxyState, user, pass string, readAuth bool) *dashboard {
	return &dashboard{
		root: root, proxy: proxy, user: user, pass: pass, readAuth: readAuth,
		started: time.Now(), now: time.Now,
	}
}

// trackUsage adds the list of versions not downloaded for unusedAfter.
func (d *dashboard) trackUsage(u *usageLog, unusedAfter time.Duration, acceptReports bool) {
	d.usage, d.unusedAfter, d.acceptReports = u, unusedAfter, acceptReports
}

// wrap serves the dashboard and counts the requests that go on to next. Hub's
// own endpoints under /-/ are not counted, so that monitoring doesn't swamp the
// figures.
func (d *dashboard) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == dashboardPath {
			d.serve(w, r)
			return
		}
		if r.URL.Path == livePath || r.URL.Path == downloadsPath {
			d.serveLive(w, r)
			return
		}
		if r.URL.Path == usagePath && r.Method == http.MethodPost && d.usage != nil && d.acceptReports {
			if !authOK(r, d.user, d.pass) {
				w.Header().Set("WWW-Authenticate", `Basic realm="maven"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			d.usage.receive(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/-/") {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		d.follow(sw, r, next)
		d.record(r, sw.status, sw.bytes)
		d.noteDownload(r, sw.status)
	})
}

func (d *dashboard) noteDownload(r *http.Request, status int) {
	if d.usage == nil || r.Header.Get(proxyHeader) != "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return
	}
	switch status {
	case 0, http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
		if version, ok := versionOf(r.URL.Path); ok {
			d.usage.mark(version)
		}
	}
}

func (d *dashboard) record(r *http.Request, status int, sent int64) {
	d.trafficMu.Lock()
	defer d.trafficMu.Unlock()

	hour := d.now().Unix() / 3600
	b := &d.hours[hour%trafficHours]
	if b.hour != hour {
		b.hour, b.requests = hour, 0
	}
	b.requests++

	t := &d.totals
	t.Requests++
	t.bytesOut += sent
	switch {
	case status >= 500:
		t.ServerErrors++
	case status == http.StatusNotFound:
		t.NotFound++
	case status >= 400:
		t.Refused++
	case r.Method == http.MethodPut:
		t.Writes++
		t.bytesIn += max(r.ContentLength, 0)
	case r.Method == http.MethodDelete:
		t.Deletes++
	default:
		t.Reads++
	}
}

type repoScan struct {
	Artifacts, Versions, Files int
	bytes                      int64
	groups                     map[string]int64
	recent                     []recentFile
	versions                   map[string]versionInfo
	Incomplete                 bool // part of the tree couldn't be read
}

type versionInfo struct {
	size  int64     // of everything in the directory
	added time.Time // newest artifact file
}

type recentFile struct {
	path    string
	size    int64
	modTime time.Time
}

// scanRepo walks the repository. It reads the layout
// group.../artifact/version/file; files elsewhere count towards Files and size
// only.
func scanRepo(root string) repoScan {
	s := repoScan{groups: map[string]int64{}, versions: map[string]versionInfo{}}
	artifacts, dirSizes := map[string]bool{}, map[string]int64{}
	newestFirst := func(a, b recentFile) int { return b.modTime.Compare(a.modTime) }

	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			if ignoreNotExist(err) != nil {
				s.Incomplete = true
			}
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if rel != "." && isInternal(rel) {
				return fs.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".hub-fetch-") { // a proxy download in progress
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if ignoreNotExist(err) != nil {
				s.Incomplete = true
			}
			return nil
		}
		s.Files++
		s.bytes += info.Size()

		parts := strings.Split(filepath.ToSlash(rel), "/")
		n := len(parts)
		group := "(other)"
		isMeta := isMetadataName(name)
		switch {
		case n >= 4 && !isMeta:
			group = strings.Join(parts[:n-3], ".")
		case isMeta && n >= 3:
			// Artifact- or version-level metadata: the version directory
			// looks like a version, i.e. starts with a digit.
			drop := 2
			if n >= 4 && startsWithDigit(parts[n-2]) {
				drop = 3
			}
			group = strings.Join(parts[:n-drop], ".")
		}
		s.groups[group] += info.Size()
		dirSizes[strings.Join(parts[:n-1], "/")] += info.Size()

		if isMeta || isChecksumOrSig(name) {
			return nil
		}
		if n >= 4 {
			artifacts[strings.Join(parts[:n-2], "/")] = true
			key := strings.Join(parts[:n-1], "/")
			v := s.versions[key]
			if info.ModTime().After(v.added) {
				v.added = info.ModTime()
			}
			s.versions[key] = v
		}
		s.recent = append(s.recent, recentFile{filepath.ToSlash(rel), info.Size(), info.ModTime()})
		if len(s.recent) > 8*dashboardRecent {
			slices.SortFunc(s.recent, newestFirst)
			s.recent = s.recent[:dashboardRecent]
		}
		return nil
	})
	if err != nil {
		log.Printf("dashboard: reading %s: %v", root, err)
		s.Incomplete = true
	}
	slices.SortFunc(s.recent, newestFirst)
	s.recent = s.recent[:min(len(s.recent), dashboardRecent)]
	for key, v := range s.versions {
		v.size = dirSizes[key]
		s.versions[key] = v
	}
	s.Artifacts, s.Versions = len(artifacts), len(s.versions)
	return s
}

func startsWithDigit(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// scan returns a walk of the repository no older than scanMaxAge.
func (d *dashboard) scan() (repoScan, time.Time) {
	d.scanMu.Lock()
	defer d.scanMu.Unlock()
	if d.scanned.IsZero() || d.now().Sub(d.scanned) >= scanMaxAge {
		d.lastSweep, d.scanned = scanRepo(d.root), d.now()
	}
	return d.lastSweep, d.scanned
}

// What the template shows.
type (
	dashboardView struct {
		Mode          string
		Status        []statusItem
		Repo          repoScan
		Size, Scanned string
		Groups        []groupRow
		GroupTotal    int64
		Recent        []recentRow
		Traffic       trafficTotals
		In, Out       string
		Uptime        string
		Hours         []hourColumn
		HoursMax      int64
		Cache         *cacheView
		Unused        *unusedView
		Heat          *heatView
		Catalog       bool
	}
	statusItem struct{ Label, Value, State string } // State: "ok", "warn", "danger" or ""
	groupRow   struct {
		Name, Size string
		Bytes      int64
	}
	recentRow  struct{ Path, Href, Size, When string }
	hourColumn struct {
		Label    string
		Requests int64
	}
	cacheView struct {
		Hits, Lookups int64
		Percent       int64
	}
)

type (
	unusedView struct {
		Days, Since   string
		ReportsFrom   string // set while the history is too short to say anything
		Count         int
		Size          string
		Bytes, Total  int64
		Rows          []unusedRow
		ProxiesReport bool
	}
	unusedRow struct {
		Path, Href, Size, Downloaded, Added string
		bytes                               int64
		Latest                              bool // no newer version of the artifact
	}
)

const dashboardUnused = 20

// unused lists the versions that, for the whole of unusedAfter, have existed,
// been tracked and not been downloaded.
func (d *dashboard) unused(scan repoScan, now time.Time) *unusedView {
	since, used, _ := d.usage.snapshot()
	v := &unusedView{
		Days:          formatAge(d.unusedAfter),
		Since:         since.UTC().Format(timeLayout),
		Total:         max(scan.bytes, 1),
		ProxiesReport: d.acceptReports,
	}
	if from := since.Add(d.unusedAfter); now.Before(from) {
		v.ReportsFrom = from.UTC().Format(timeLayout)
		return v
	}

	newest := map[string]string{} // artifact directory -> newest version
	for key := range scan.versions {
		artifact, version := path.Split(key)
		if best, ok := newest[artifact]; !ok || compareVersion(version, best) > 0 {
			newest[artifact] = version
		}
	}
	for key, info := range scan.versions {
		last := time.Unix(used[key], 0)
		idleSince := since
		for _, t := range []time.Time{last, info.added} {
			if t.After(idleSince) {
				idleSince = t
			}
		}
		if now.Sub(idleSince) < d.unusedAfter {
			continue
		}
		artifact, version := path.Split(key)
		row := unusedRow{
			Path: key, Href: "../../" + (&url.URL{Path: key + "/"}).EscapedPath(),
			Size: formatBytes(info.size), bytes: info.size,
			Downloaded: "not since tracking began",
			Added:      info.added.UTC().Format("2 Jan 2006"),
			Latest:     compareVersion(version, newest[artifact]) == 0,
		}
		if used[key] != 0 {
			row.Downloaded = last.UTC().Format("2 Jan 2006")
		}
		v.Count++
		v.Bytes += info.size
		v.Rows = append(v.Rows, row)
	}
	slices.SortFunc(v.Rows, func(a, b unusedRow) int {
		return cmp.Or(cmp.Compare(b.bytes, a.bytes), strings.Compare(a.Path, b.Path))
	})
	v.Rows = v.Rows[:min(len(v.Rows), dashboardUnused)]
	v.Size = formatBytes(v.Bytes)
	return v
}

// formatAge is formatDuration for the long periods -unused-after takes.
func formatAge(d time.Duration) string {
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		return plural(int(d/(24*time.Hour)), "day")
	}
	return formatDuration(d)
}

const timeLayout = "2 Jan 2006 15:04 MST"

func (d *dashboard) view() dashboardView {
	scan, scanned := d.scan()
	now := d.now()
	v := dashboardView{
		Mode:    "hub",
		Catalog: d.catalog,
		Repo:    scan,
		Size:    formatBytes(scan.bytes),
		Scanned: scanned.UTC().Format(timeLayout),
		Uptime:  formatDuration(now.Sub(d.started)),
	}
	if p := d.proxy; p != nil {
		v.Mode = "proxy"
		if p.mirror {
			v.Mode = "mirror"
		}
	}
	v.Status = d.status(now)
	if d.usage != nil {
		v.Unused = d.unused(scan, now)
		v.Heat = d.heatmap(scan, now)
	}

	for name, size := range scan.groups {
		v.Groups = append(v.Groups, groupRow{Name: name, Bytes: size})
	}
	slices.SortFunc(v.Groups, func(a, b groupRow) int {
		if a.Bytes != b.Bytes {
			return int(min(max(b.Bytes-a.Bytes, -1), 1))
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(v.Groups) > dashboardGroups {
		rest := groupRow{Name: fmt.Sprintf("%d more groups", len(v.Groups)-dashboardGroups+1)}
		for _, g := range v.Groups[dashboardGroups-1:] {
			rest.Bytes += g.Bytes
		}
		v.Groups = append(v.Groups[:dashboardGroups-1], rest)
	}
	for i := range v.Groups {
		v.Groups[i].Size = formatBytes(v.Groups[i].Bytes)
	}
	v.GroupTotal = max(scan.bytes, 1)

	for _, f := range scan.recent {
		v.Recent = append(v.Recent, recentRow{
			Path: f.path,
			// Relative, so it still works behind a path prefix.
			Href: "../../" + (&url.URL{Path: f.path}).EscapedPath(),
			Size: formatBytes(f.size),
			When: f.modTime.UTC().Format(timeLayout),
		})
	}

	d.trafficMu.Lock()
	v.Traffic = d.totals
	thisHour := now.Unix() / 3600
	var peak int64
	for hour := thisHour - trafficHours + 1; hour <= thisHour; hour++ {
		var n int64
		if b := d.hours[hour%trafficHours]; b.hour == hour {
			n = b.requests
		}
		peak = max(peak, n)
		v.Hours = append(v.Hours, hourColumn{time.Unix(hour*3600, 0).UTC().Format("15:04"), n})
	}
	d.trafficMu.Unlock()
	v.HoursMax = axisMax(peak)
	v.In, v.Out = formatBytes(v.Traffic.bytesIn), formatBytes(v.Traffic.bytesOut)

	if p := d.proxy; p != nil {
		hits, misses := p.cacheHits.Load(), p.cacheMisses.Load()
		c := &cacheView{Hits: hits, Lookups: hits + misses}
		if c.Lookups > 0 {
			c.Percent = hits * 100 / c.Lookups
		}
		v.Cache = c
	}
	return v
}

func (d *dashboard) status(now time.Time) []statusItem {
	repo := statusItem{"Repository", "readable", "ok"}
	if _, err := os.Stat(d.root); err != nil {
		repo = statusItem{"Repository", "unreadable", "danger"}
	}
	items := []statusItem{repo}
	if d.usage != nil {
		if _, _, err := d.usage.snapshot(); err != nil {
			items = append(items, statusItem{"Download history", "can't be saved, see the log", "danger"})
		}
	}

	if unix := certNotAfter.Load(); unix != 0 {
		expires := time.Unix(unix, 0)
		item := statusItem{"Certificate", "", "ok"}
		switch left := expires.Sub(now); {
		case left <= 0:
			item.Value, item.State = "expired", "danger"
		default:
			days := int(left / (24 * time.Hour))
			item.Value = "expires in " + plural(days, "day")
			if days < 14 {
				item.State = "warn"
			}
		}
		item.Value += " (" + expires.UTC().Format("2 Jan 2006") + ")"
		items = append(items, item)
	}

	if p := d.proxy; p != nil {
		upstream := statusItem{"Upstream", "connected", "ok"}
		if !p.connected.Load() {
			upstream.Value, upstream.State = "disconnected, serving from cache", "warn"
		}
		sync := statusItem{"Last comparison with upstream", "succeeded", "ok"}
		if !p.synced.Load() {
			sync.Value, sync.State = "not yet successful", "warn"
		}
		if last := p.lastSync.Load(); last != 0 {
			sync.Value += ", last success " + time.Unix(last, 0).UTC().Format(timeLayout)
		}
		items = append(items, upstream, sync)
	}
	return items
}

func (d *dashboard) serve(w http.ResponseWriter, r *http.Request) {
	if d.readAuth && !authOK(r, d.user, d.pass) {
		w.Header().Set("WWW-Authenticate", `Basic realm="maven"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var page bytes.Buffer
	if err := dashboardTemplate.Execute(&page, d.view()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "could not render dashboard", err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(page.Len()))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.Write(page.Bytes())
}

// axisMax rounds up to a chart maximum that divides into four whole steps.
func axisMax(v int64) int64 {
	for base := int64(1); ; base *= 10 {
		for _, step := range []int64{4, 8, 12, 20, 40} {
			if step*base >= v {
				return step * base
			}
		}
	}
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, unit := float64(n)/1024, 0
	for v >= 1024 && unit < 3 {
		v /= 1024
		unit++
	}
	return fmt.Sprintf("%.1f %s", v, []string{"KiB", "MiB", "GiB", "TiB"}[unit])
}

func formatDuration(d time.Duration) string {
	days, hours, minutes := int(d/(24*time.Hour)), int(d/time.Hour)%24, int(d/time.Minute)%60
	switch {
	case days > 0:
		return plural(days, "day") + " " + plural(hours, "hour")
	case hours > 0:
		return plural(hours, "hour") + " " + plural(minutes, "minute")
	}
	return plural(minutes, "minute")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}
