//go:build dockere2e

package docker

import (
	"slices"
	"testing"
)

// TestWorkElsewhereListsTheDiscussionsOpenedThere holds the stores that draw a
// Kind column to the discussions 2.12.0 adds to gh_external_contribution: the
// fixture's account opened one discussion still open and one closed in
// another/project, and one in its own repository, which is gh_discussion's
// and nobody's work elsewhere. The comparison of the stores cannot see a kind
// left out everywhere, since every store would draw the same smaller table,
// so each is asked for the kind by name, and for the two items by their titles.
func TestWorkElsewhereListsTheDiscussionsOpenedThere(t *testing.T) {
	s := Start(t)
	run := dashboardsRun(t, s)
	index := tableTitled(run, "Work elsewhere")
	if index < 0 {
		t.Fatal("no table is called \"Work elsewhere\"")
	}
	tables := dashboardTables(t, run, index)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		pic, ok := tables[store]
		if !ok {
			t.Errorf("Work elsewhere draws no row in %s", store)
			continue
		}
		kinds, found := columnText(&pic, "Kind")
		if !found {
			t.Errorf("Work elsewhere in %s draws no Kind column", store)
			continue
		}
		if n := countOf(kinds, "discussion"); n != 2 {
			t.Errorf("Work elsewhere in %s draws %d discussions among %v, want the 2 opened in another/project",
				store, n, kinds)
		}
		// The Link column is hidden, its url hung on the Repository, so
		// the items are found by their titles.
		titles, _ := columnText(&pic, "Title")
		for _, want := range []string{"Should the base URL take a path", "Is there a way to set the timeout per request"} {
			if !slices.Contains(titles, want) {
				t.Errorf("Work elsewhere in %s does not list %q: %v", store, want, titles)
			}
		}
		if slices.Contains(titles, "Roadmap") {
			t.Errorf("Work elsewhere in %s lists the discussion of the account's own repository", store)
		}
	}
}

// countOf is how many of values are want.
func countOf(values []string, want string) int {
	n := 0
	for _, v := range values {
		if v == want {
			n++
		}
	}
	return n
}
