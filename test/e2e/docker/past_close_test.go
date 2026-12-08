//go:build dockere2e

package docker

import (
	"fmt"
	"slices"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
)

// TestTheTablesOfPastClosesReadPastTheRange holds the tables 2.11.0 stopped
// bounding by the dashboard range to the rows only that reading finds.
//
// A published advisory is one row dated when it was published, and a
// resolved alert one row dated when it was raised, so a table of either read
// inside the range lost the item a month after that date: GHSA-fq4c-jvch-7jr8
// of TriliumNext/Trilium, published on 2026-10-25, was in none of production's
// advisory tables on 2026-12-08. The comparison of the stores cannot see that
// on its own: every store that lost the row would draw the same smaller table.
// So the fixture holds an advisory published 45 days back and a Dependabot
// alert raised 40 days back and fixed 10 days back, and each store that reads
// past the range is asked for it by name: the SQL stores through wholeHistory,
// and for the advisories Elasticsearch through the panel's own window,
// esWholeHistory, which the harness sends as Grafana does.
func TestTheTablesOfPastClosesReadPastTheRange(t *testing.T) {
	s := Start(t)
	run := dashboardsRun(t, s)
	for _, c := range []struct {
		title, column, value string
		stores               []string
	}{
		{"Security advisories", "GHSA", "GHSA-e2e0-aaaa-0003", []string{"influxdb", "postgres", "elasticsearch"}},
		{"Time to resolve an alert", "Package", "lodash", []string{"influxdb", "postgres"}},
	} {
		index := tableTitled(run, c.title)
		if index < 0 {
			t.Errorf("no table is called %q", c.title)
			continue
		}
		tables := dashboardTables(t, run, index)
		for _, store := range c.stores {
			pic, ok := tables[store]
			if !ok {
				t.Errorf("%q draws no row in %s, where %s %s is to be found whatever the range",
					c.title, store, c.column, c.value)
				continue
			}
			seen, found := columnText(&pic, c.column)
			switch {
			case !found:
				t.Errorf("%q in %s draws no %s column", c.title, store, c.column)
			case !slices.Contains(seen, c.value):
				t.Errorf("%q in %s lists %v and not %s, which only a reading past the range finds",
					c.title, store, seen, c.value)
			}
		}
	}
}

// tableTitled is the index of the table of that title, or -1.
func tableTitled(run *dashboardRun, title string) int {
	for i, o := range run.outcomes["influxdb"] {
		if o.panel.Title == title && o.panel.Type == "table" {
			return i
		}
	}
	return -1
}

// columnText is every value a drawn table shows in one column, as text, and
// whether it draws that column at all.
func columnText(pic *grafana.Picture, column string) (values []string, found bool) {
	for _, f := range pic.Columns {
		if f.Display != column && f.Name != column {
			continue
		}
		found = true
		for _, v := range f.Values {
			values = append(values, fmt.Sprint(v))
		}
	}
	return values, found
}
