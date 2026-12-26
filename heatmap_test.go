package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestFreshness(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }
	for _, c := range []struct {
		last, added time.Time
		want        string
	}{
		{ago(0), ago(100), "week"},
		{ago(7), ago(100), "month"},
		{ago(30), ago(100), "older"},
		{time.Time{}, ago(100), "never"},
		{time.Time{}, ago(1), "new"},
	} {
		if got, _ := freshness(c.last, c.added, now); got != c.want {
			t.Errorf("freshness(%s, %s) = %q, want %q", c.last, c.added, got, c.want)
		}
	}
}

func TestHeatmap(t *testing.T) {
	repoRoot = t.TempDir()
	old := time.Now().Add(-100 * 24 * time.Hour)
	addVersion(t, "com/example/busy/1.2", old)
	addVersion(t, "com/example/busy/1.10", old)
	for i := range heatVersions + 3 {
		addVersion(t, fmt.Sprintf("org/demo/quiet/%d", i), old)
	}

	d := newDashboard(repoRoot, nil, "", "", false)
	d.trackUsage(openUsage(repoRoot, time.Now), time.Hour, false)
	d.usage.mark("com/example/busy/1.2")

	h := d.view().Heat
	if len(h.Rows) != 2 || h.Rows[0].Name != "org.demo:quiet" || h.Rows[1].Name != "com.example:busy" {
		t.Fatalf("rows = %+v, want the quiet artifact first", h.Rows)
	}
	if quiet := h.Rows[0]; len(quiet.Cells) != heatVersions || quiet.More != 3 {
		t.Errorf("quiet: %d cells and %d more", len(quiet.Cells), quiet.More)
	}
	busy := h.Rows[1].Cells
	if busy[0].Version != "1.10" || busy[0].Level != "never" || busy[1].Level != "week" {
		t.Errorf("busy = %+v", busy)
	}

	var page strings.Builder
	if err := dashboardTemplate.Execute(&page, d.view()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Download freshness", `class="week"`, "com.example:busy", "3 older"} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("page is missing %q", want)
		}
	}
}
