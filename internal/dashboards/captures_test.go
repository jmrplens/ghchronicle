package dashboards

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// capturesFile records, per section of the dashboard, the screenshot the
// documentation shows of it and which of the section's panels that image
// shows. The images are taken from a demonstration account outside the
// repository (plan/), so nothing else ties them to the panels: 2.9.0 renamed
// a panel and added five, and the images and their alt texts kept the old
// panels for a release, while The collector itself gained two tables and
// Organizations a whole section without either being captured.
const capturesFile = "testdata/captures.json"

// capturesDir is where the section images live, relative to this package.
const capturesDir = "../../site/src/assets/dashboards"

// capturesPages are the two pages that show the section images.
var capturesPages = []string{
	"../../site/src/content/docs/dashboards/panels.mdx",
	"../../site/src/content/docs/es/dashboards/panels.mdx",
}

type captureGap struct {
	Title string `json:"title"`
	Why   string `json:"why"`
}

type sectionCapture struct {
	Section  string       `json:"section"`
	Image    *string      `json:"image"`
	Captured string       `json:"captured"`
	Why      string       `json:"why"`
	Shown    []string     `json:"shown"`
	Missing  []captureGap `json:"missing"`
	// Stale says what the image shows that a panel no longer draws, a
	// change inside a panel that the titles cannot show. It is a note for
	// whoever retakes the image; the test only prints it.
	Stale string `json:"stale"`
}

// sectionTitles is every row of the InfluxDB dashboard, the one the images
// are taken of, with the titles of its panels in order.
func sectionTitles(t *testing.T) (order []string, titles map[string][]string) {
	t.Helper()
	titles = map[string][]string{}
	var current string
	for _, p := range Render("influxdb", "ds", nil) {
		if p["type"] == "row" {
			current, _ = p["title"].(string)
			order = append(order, current)
			titles[current] = []string{}
			inner, _ := p["panels"].([]map[string]any)
			for _, child := range inner {
				title, _ := child["title"].(string)
				titles[current] = append(titles[current], title)
			}
			continue
		}
		title, _ := p["title"].(string)
		titles[current] = append(titles[current], title)
	}
	if len(order) == 0 {
		t.Fatal("the InfluxDB dashboard rendered no row, so this checks nothing")
	}
	return order, titles
}

// TestEverySectionCaptureShowsItsPanels holds the record in capturesFile to
// the dashboard: every section has an entry, and every panel title of a
// section is either among the titles its image shows or among those it is
// recorded as missing, with why. A panel added, renamed or removed in a
// section therefore fails here until the image is retaken or the gap is
// written down, and a title that went away points at retiredTitles. Every
// image named exists, every image in the folder is named, and both panels
// pages, English and Spanish, show each one.
//
// What it cannot see is a change inside a panel: a query, a text or the rows
// a table lists. Delivery and access went stale that way, its text panel
// naming a setting the loader has refused since 2.6.0. Whoever changes
// a panel's text, or the rows a capture shows, re-reads that section's image
// and records what it no longer matches in the entry's "stale".
func TestEverySectionCaptureShowsItsPanels(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(capturesFile)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Sections []sectionCapture `json:"sections"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		t.Fatalf("%s: %v", capturesFile, err)
	}
	order, titles := sectionTitles(t)

	pages := make([]string, len(capturesPages))
	for i, path := range capturesPages {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pages[i] = string(body)
	}

	named := map[string]string{}
	entries := map[string]bool{}
	for _, e := range manifest.Sections {
		if entries[e.Section] {
			t.Errorf("%q has two entries in %s", e.Section, capturesFile)
		}
		entries[e.Section] = true
		have, isRow := titles[e.Section]
		if !isRow {
			t.Errorf("%s names %q, which is no section of the dashboard", capturesFile, e.Section)
			continue
		}
		checkCaptureEntry(t, e, have)
		if e.Stale != "" {
			t.Logf("%s: the image is recorded as stale: %s", e.Section, e.Stale)
		}
		if e.Image == nil {
			continue
		}
		image := *e.Image
		if other, twice := named[image]; twice {
			t.Errorf("%q and %q both name %s", other, e.Section, image)
		}
		named[image] = e.Section
		if _, err := os.Stat(filepath.Join(capturesDir, image)); err != nil {
			t.Errorf("%s: its image %s is not in %s", e.Section, image, capturesDir)
		}
		for i, page := range pages {
			if !strings.Contains(page, "assets/dashboards/"+image+")") {
				t.Errorf("%s: %s does not show %s", e.Section, capturesPages[i], image)
			}
		}
	}
	for _, section := range order {
		if !entries[section] {
			t.Errorf("the section %q has no entry in %s: say which image shows it, or that none does and why", section, capturesFile)
		}
	}

	pngs, err := filepath.Glob(filepath.Join(capturesDir, "*.png"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pngs) == 0 {
		t.Fatalf("no image in %s, so this checks nothing", capturesDir)
	}
	for _, path := range pngs {
		if _, ok := named[filepath.Base(path)]; !ok {
			t.Errorf("%s is in %s and no entry of %s names it", filepath.Base(path), capturesDir, capturesFile)
		}
	}
}

// checkCaptureEntry holds one entry to the titles of its section.
func checkCaptureEntry(t *testing.T, e sectionCapture, have []string) {
	t.Helper()
	if e.Image == nil {
		if strings.TrimSpace(e.Why) == "" {
			t.Errorf("%s has no image and no why", e.Section)
		}
		if len(e.Shown) != 0 {
			t.Errorf("%s has no image and still lists titles as shown", e.Section)
		}
	} else if _, err := time.Parse(time.DateOnly, e.Captured); err != nil {
		t.Errorf("%s: captured %q is not a date: %v", e.Section, e.Captured, err)
	}
	listed := map[string]int{}
	for _, title := range e.Shown {
		listed[title]++
		if old, gone := retiredTitles[title]; gone {
			t.Errorf("%s: the image shows %q, retired in %s for %q: retake it", e.Section, title, old.since, old.now)
		}
	}
	for _, gap := range e.Missing {
		listed[gap.Title]++
		if strings.TrimSpace(gap.Why) == "" {
			t.Errorf("%s: %q is missing from the image with no why", e.Section, gap.Title)
		}
	}
	for title, n := range listed {
		if n > 1 {
			t.Errorf("%s: %q is listed %d times across shown and missing", e.Section, title, n)
		}
		if _, gone := retiredTitles[title]; gone {
			continue
		}
		if !slices.Contains(have, title) {
			t.Errorf("%s: %q is no panel of the section; if it was renamed, add it to retiredTitles and retake the image, or list its successor in missing", e.Section, title)
		}
	}
	for _, title := range have {
		if listed[title] == 0 {
			t.Errorf("%s: the panel %q is neither shown by the image nor recorded as missing from it", e.Section, title)
		}
	}
}
