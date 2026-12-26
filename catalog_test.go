package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScanCatalog(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "com/example/app/1.2/app-1.2.pom", `<?xml version="1.0"?><project><name>The App</name><description>Does
		   things.</description></project>`)
	writeRepoFile(t, "com/example/app/1.10/app-1.10.pom", `<project><name>${project.artifactId}</name><description>Does more.</description></project>`)
	writeRepoFile(t, "com/example/app/2.0-SNAPSHOT/app-2.0-SNAPSHOT.pom", `<project><description>Unfinished.</description></project>`)
	writeRepoFile(t, "com/example/app/maven-metadata.xml", "<metadata/>")
	writeRepoFile(t, "org/demo/maven/tool/1.0/tool-1.0.pom", `<project><packaging>maven-plugin</packaging></project>`)
	writeRepoFile(t, "org/demo/maven/bad/1.0/bad-1.0.pom", `not xml`)
	writeRepoFile(t, dataDir+"/a/b/c/d.jar", "x")

	entries := scanCatalog(repoRoot)
	if len(entries) != 3 {
		t.Fatalf("got %d artifacts: %+v", len(entries), entries)
	}
	app := entries[0]
	if app.Group != "com.example" || app.Release != "1.10" || app.Snapshot != "2.0-SNAPSHOT" || app.Name != "" || app.Description != "Does more." {
		t.Errorf("app = %+v", app)
	}
	if got := strings.Join(app.Versions, " "); got != "2.0-SNAPSHOT 1.10 1.2" {
		t.Errorf("versions = %q", got)
	}
	if !strings.Contains(app.Snippet(), "<version>1.10</version>") {
		t.Errorf("snippet:\n%s", app.Snippet())
	}
	if tool := entries[2]; tool.Artifact != "tool" || !strings.HasPrefix(tool.Snippet(), "<plugin>") {
		t.Errorf("tool = %+v\n%s", tool, tool.Snippet())
	}
}

func TestCatalogPageAndSearch(t *testing.T) {
	repoRoot = t.TempDir()
	writeRepoFile(t, "com/example/app/1.0/app-1.0.pom", `<project><description>Sends &lt;b&gt;invoices&lt;/b&gt;</description></project>`)
	writeRepoFile(t, "org/demo/lib/1.0/lib-1.0.jar", "x")
	c := newCatalog(repoRoot, false, "", "", false)
	srv := httptest.NewServer(c.wrap(newHandler("", "", false, false, false)))
	defer srv.Close()

	_, page := dashGet(t, srv.URL+catalogPath)
	for _, want := range []string{"2 artifacts in 2 groups", "com.example", "org.demo", "Sends &lt;b&gt;invoices", "&lt;artifactId&gt;lib&lt;/artifactId&gt;", "<url>"} {
		if want == "<url>" {
			want = "&lt;url&gt;" + srv.URL + "/"
		}
		if !strings.Contains(page, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(page, "<b>invoices") || strings.Contains(page, "ZgotmplZ") {
		t.Error("escaping is wrong")
	}

	_, page = dashGet(t, srv.URL+catalogPath+"?q=INVOICES+example")
	if !strings.Contains(page, "1 of 2 match") || strings.Contains(page, "org.demo") {
		t.Errorf("search did not filter:\n%s", page)
	}
	_, page = dashGet(t, srv.URL+catalogPath+"?q=%22%3E%3Cscript%3E")
	if strings.Contains(page, "<script>") || !strings.Contains(page, "Nothing matches") {
		t.Error("query is not handled safely")
	}
}

func TestCatalogReadAuth(t *testing.T) {
	c := newCatalog(t.TempDir(), false, "u", "p", true)
	rec := httptest.NewRecorder()
	c.wrap(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, catalogPath, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", rec.Code)
	}
}
