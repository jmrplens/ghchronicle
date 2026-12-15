package dashboards

import (
	"strings"
	"testing"
)

// TestAnOrganizationsListsEndAtItsNewestReading: the apps and the secrets of
// an organization are one row per item a day, and a list emptied writes no
// row at all, so the newest day of the snapshot itself kept the last app
// uninstalled or the last secret deleted for as long as the range held it.
// The SQL stores read the day of gh_org's newest row, which every pass that
// answers for the organization writes. And Prometheus groups the apps by
// organization and app alone: a label that an owner moves in place is a
// second row of the app, frozen at its old numbers.
func TestAnOrganizationsListsEndAtItsNewestReading(t *testing.T) {
	t.Parallel()
	want := map[string]bool{"Organizations: apps": false, "Organizations: secrets": false}
	b := &builder{}
	for _, sec := range Sections {
		for _, p := range sec.Build(b) {
			if _, ok := want[p.Title]; !ok {
				continue
			}
			want[p.Title] = true
			checkOrgList(t, p)
		}
	}
	for title, seen := range want {
		if !seen {
			t.Errorf("no panel titled %q", title)
		}
	}
}

// checkOrgList holds one of the two tables to its day and its grouping.
func checkOrgList(t *testing.T, p Panel) {
	t.Helper()
	for _, name := range []string{"influxdb", "postgres"} {
		st := p.Stores[name]
		if st == nil || len(st.Q) != 1 {
			t.Fatalf("%s: %q has no one query", name, p.Title)
		}
		for _, part := range []string{
			"FROM gh_org WHERE $__timeFilter(time) GROUP BY org",
			"r.read_at < x.newest + INTERVAL '24 hours'",
		} {
			if !strings.Contains(st.Q[0].SQL, part) {
				t.Errorf("%s: %q does not bound its day by the organization's newest reading (%s): %s",
					name, p.Title, part, st.Q[0].SQL)
			}
		}
	}
	for _, target := range p.Stores["prometheus"].Q {
		if strings.Contains(target.Expr, "selection") {
			t.Errorf("%q groups by a value that moves in place: %s", p.Title, target.Expr)
		}
	}
}
