// The catalog (-catalog): a page at /-/hub/catalog that says what the
// repository offers, for the people who depend on it: each artifact with its
// description, newest versions and the snippet to use it. No script; search is
// a plain form.
package main

import (
	"bytes"
	_ "embed"
	"encoding/xml"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	catalogPath = "/-/hub/catalog"

	catalogShown = 200     // most artifacts on one page
	maxPOMSize   = 1 << 20 // a larger POM is not read
)

//go:embed catalog.html
var catalogHTML string

var catalogTemplate = template.Must(template.New("catalog").Parse(catalogHTML))

type catalog struct {
	root       string
	partial    bool // a proxy holds only what it has been asked for
	user, pass string
	readAuth   bool

	mu      sync.Mutex
	read    time.Time
	entries []catalogEntry
}

func newCatalog(root string, partial bool, user, pass string, readAuth bool) *catalog {
	return &catalog{root: root, partial: partial, user: user, pass: pass, readAuth: readAuth}
}

func (c *catalog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == catalogPath {
			c.serve(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type catalogEntry struct {
	Group, Artifact   string
	Name, Description string // from the newest POM
	Packaging         string
	Release, Snapshot string   // Snapshot only when newer than Release
	Versions          []string // newest first
	Updated           time.Time
}

// scanCatalog lists the artifacts under root, ordered by group and artifact.
func scanCatalog(root string) []catalogEntry {
	type versionDir struct {
		updated time.Time
		pom     string // newest POM in the directory
		pomTime time.Time
	}
	artifacts := map[string]map[string]*versionDir{} // artifact dir -> version
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil // show what can be read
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
		parts := strings.Split(filepath.ToSlash(rel), "/")
		n := len(parts)
		if n < 4 || isMetadataName(name) || isChecksumOrSig(name) || strings.HasPrefix(name, ".hub-fetch-") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		artifact := strings.Join(parts[:n-2], "/")
		if artifacts[artifact] == nil {
			artifacts[artifact] = map[string]*versionDir{}
		}
		v := artifacts[artifact][parts[n-2]]
		if v == nil {
			v = &versionDir{}
			artifacts[artifact][parts[n-2]] = v
		}
		if info.ModTime().After(v.updated) {
			v.updated = info.ModTime()
		}
		if strings.HasSuffix(name, ".pom") && !info.ModTime().Before(v.pomTime) {
			v.pom, v.pomTime = file, info.ModTime()
		}
		return nil
	})
	if err != nil {
		log.Printf("catalog: reading %s: %v", root, err)
	}

	var entries []catalogEntry
	for dir, versions := range artifacts {
		parts := strings.Split(dir, "/")
		e := catalogEntry{
			Group:    strings.Join(parts[:len(parts)-1], "."),
			Artifact: parts[len(parts)-1],
		}
		for version, v := range versions {
			e.Versions = append(e.Versions, version)
			if v.updated.After(e.Updated) {
				e.Updated = v.updated
			}
		}
		slices.SortFunc(e.Versions, func(a, b string) int { return compareVersion(b, a) })
		for _, version := range e.Versions {
			if !strings.HasSuffix(version, "-SNAPSHOT") {
				e.Release = version
				break
			}
		}
		if strings.HasSuffix(e.Versions[0], "-SNAPSHOT") {
			e.Snapshot = e.Versions[0]
		}
		// Describe the artifact as its newest release does.
		described := e.Release
		if described == "" {
			described = e.Snapshot
		}
		if pom := versions[described].pom; pom != "" {
			e.Name, e.Description, e.Packaging = readPOM(pom)
		}
		if e.Name == e.Artifact {
			e.Name = ""
		}
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b catalogEntry) int {
		if c := strings.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		return strings.Compare(a.Artifact, b.Artifact)
	})
	return entries
}

// readPOM returns what a POM says about its artifact. Anything it can't read,
// or that refers to a property, comes back empty.
func readPOM(file string) (name, description, packaging string) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", ""
	}
	defer f.Close()
	var pom struct {
		Name        string `xml:"name"`
		Description string `xml:"description"`
		Packaging   string `xml:"packaging"`
	}
	if xml.NewDecoder(io.LimitReader(f, maxPOMSize)).Decode(&pom) != nil {
		return "", "", ""
	}
	clean := func(s string) string {
		if strings.Contains(s, "${") {
			return ""
		}
		return strings.Join(strings.Fields(s), " ")
	}
	return clean(pom.Name), clean(pom.Description), clean(pom.Packaging)
}

// Snippet is the POM fragment that uses e.
func (e catalogEntry) Snippet() string {
	version := e.Release
	if version == "" {
		version = e.Snapshot
	}
	element := "dependency"
	if e.Packaging == "maven-plugin" {
		element = "plugin"
	}
	var b strings.Builder
	b.WriteString("<" + element + ">\n")
	field := func(tag, value string) {
		b.WriteString("  <" + tag + ">")
		xml.EscapeText(&b, []byte(value))
		b.WriteString("</" + tag + ">\n")
	}
	field("groupId", e.Group)
	field("artifactId", e.Artifact)
	field("version", version)
	if e.Packaging == "pom" {
		field("type", "pom")
	}
	b.WriteString("</" + element + ">")
	return b.String()
}

func (e catalogEntry) UpdatedOn() string { return e.Updated.UTC().Format("2 Jan 2006") }

// Path is the artifact's directory, relative to the root.
func (e catalogEntry) Path() string {
	return strings.ReplaceAll(e.Group, ".", "/") + "/" + e.Artifact + "/"
}

func (e catalogEntry) matches(words []string) bool {
	text := strings.ToLower(e.Group + ":" + e.Artifact + " " + e.Name + " " + e.Description)
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

func (c *catalog) list() []catalogEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read.IsZero() || time.Since(c.read) >= scanMaxAge {
		c.entries, c.read = scanCatalog(c.root), time.Now()
	}
	return c.entries
}

type (
	catalogView struct {
		Query, URL            string
		Partial               bool
		Total, Groups, Hidden int
		Matches               int
		Sections              []catalogSection
	}
	catalogSection struct {
		Group   string
		Entries []catalogEntry
	}
)

func (c *catalog) view(query, repoURL string) catalogView {
	v := catalogView{Query: query, URL: repoURL, Partial: c.partial}
	words := strings.Fields(strings.ToLower(query))
	groups := map[string]bool{}
	for _, e := range c.list() {
		v.Total++
		groups[e.Group] = true
		if !e.matches(words) {
			continue
		}
		v.Matches++
		if v.Matches > catalogShown {
			v.Hidden++
			continue
		}
		if n := len(v.Sections); n == 0 || v.Sections[n-1].Group != e.Group {
			v.Sections = append(v.Sections, catalogSection{Group: e.Group})
		}
		last := &v.Sections[len(v.Sections)-1]
		last.Entries = append(last.Entries, e)
	}
	v.Groups = len(groups)
	return v
}

func (c *catalog) serve(w http.ResponseWriter, r *http.Request) {
	if c.readAuth && !authOK(r, c.user, c.pass) {
		w.Header().Set("WWW-Authenticate", `Basic realm="maven"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	var page bytes.Buffer
	if err := catalogTemplate.Execute(&page, c.view(r.URL.Query().Get("q"), scheme+"://"+r.Host+"/")); err != nil {
		writeError(w, r, http.StatusInternalServerError, "could not render catalog", err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(page.Len()))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.Write(page.Bytes())
}
