// The dashboard's freshness heatmap: one row per artifact, one cell per
// version, shaded by how recently that version was downloaded.
package main

import (
	"cmp"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	heatArtifacts = 50 // most rows
	heatVersions  = 20 // most cells in a row, newest versions first
)

type (
	heatView struct {
		Since    string
		Rows     []heatRow
		MoreRows int
	}
	heatRow struct {
		Name  string
		Cells []heatCell
		More  int   // older versions left out
		last  int64 // latest download of any version, 0 if none
	}
	heatCell struct{ Version, Href, Level, State string }
)

// freshness says how recently a version was downloaded. Level is its CSS class
// and State the same in words.
func freshness(last, added, now time.Time) (level, state string) {
	const week, month = 7 * 24 * time.Hour, 30 * 24 * time.Hour
	if last.IsZero() {
		if now.Sub(added) < week {
			return "new", "added in the last 7 days, not downloaded yet"
		}
		return "never", "not downloaded since tracking began"
	}
	on := ", last on " + last.UTC().Format("2 Jan 2006")
	switch age := now.Sub(last); {
	case age < week:
		return "week", "downloaded in the last 7 days" + on
	case age < month:
		return "month", "downloaded in the last 30 days" + on
	}
	return "older", "downloaded longer ago" + on
}

// heatmap lays out every version, the quietest artifacts first.
func (d *dashboard) heatmap(scan repoScan, now time.Time) *heatView {
	since, used, _ := d.usage.snapshot()
	v := &heatView{Since: since.UTC().Format(timeLayout)}

	artifacts := map[string][]string{} // artifact directory -> versions
	for key := range scan.versions {
		dir, version := path.Split(key)
		artifacts[dir] = append(artifacts[dir], version)
	}
	for dir, versions := range artifacts {
		slices.SortFunc(versions, func(a, b string) int { return compareVersion(b, a) })

		parts := strings.Split(strings.TrimSuffix(dir, "/"), "/")
		row := heatRow{Name: strings.Join(parts[:len(parts)-1], ".") + ":" + parts[len(parts)-1]}
		for i, version := range versions {
			key := dir + version
			row.last = max(row.last, used[key])
			if i >= heatVersions {
				row.More++
				continue
			}
			var last time.Time
			if used[key] != 0 {
				last = time.Unix(used[key], 0)
			}
			level, state := freshness(last, scan.versions[key].added, now)
			row.Cells = append(row.Cells, heatCell{
				Version: version,
				Href:    "../../" + (&url.URL{Path: key + "/"}).EscapedPath(),
				Level:   level,
				State:   state,
			})
		}
		v.Rows = append(v.Rows, row)
	}
	slices.SortFunc(v.Rows, func(a, b heatRow) int {
		return cmp.Or(cmp.Compare(a.last, b.last), strings.Compare(a.Name, b.Name))
	})
	if len(v.Rows) > heatArtifacts {
		v.MoreRows = len(v.Rows) - heatArtifacts
		v.Rows = v.Rows[:heatArtifacts]
	}
	return v
}
