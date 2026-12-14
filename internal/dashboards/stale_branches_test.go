package dashboards

import (
	"slices"
	"strings"
	"testing"
)

// TestStaleBranchesListsEachRepositorysNewestList is what the 2.9.0 review
// found in "Stale branches": gh_branch is a daily list, and the table took the
// newest row of each branch anywhere in the range, so a branch deleted inside
// the range kept its last row until that row left it. Measured on 2026-12-02
// over thirty days, 316 of the table's 539 rows were older than their
// repository's newest list: phonometry read 88 branches where GitHub listed 9.
//
// The SQL stores keep the rows at each repository's newest timestamp, which
// is its newest day since the rows are stamped at the start of the UTC day.
// Elasticsearch finds the newest document per repository, above the branch,
// and the evaluation below holds it to dropping a branch its repository no
// longer lists while keeping the newest list of a repository whose newest day
// is older than another's. Graphite keeps what was listed in the two days
// before the end of the range, never the last UTC day alone, since `branches`
// runs once a day. Prometheus says for how long a deleted branch is still
// there.
func TestStaleBranchesListsEachRepositorysNewestList(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"influxdb", "postgres"} {
		sql := everySQL(t, mustPanel(t, rendered(t, store), "Stale branches"))
		if !strings.Contains(sql, "MAX(time) OVER (PARTITION BY full_name) AS newest") ||
			!strings.Contains(sql, "b.time = b.newest") {
			t.Errorf("%s: Stale branches does not keep each repository's newest list alone:\n%s", store, sql)
		}
	}

	day := func(d string) string { return "2026-12-0" + d + "T00:00:00Z" }
	branch := func(repo, name, on string, idle int) esDoc {
		return esDoc{
			"full_name": "alice/" + repo, "repo": repo, "branch": name, "is_default": "false",
			"days_since_commit": idle, panelESTime: day(on),
		}
	}
	docs := []esDoc{
		branch("site", "main", "7", 30), branch("site", "main", "8", 31),
		branch("site", "deleted", "7", 90),
		// A repository whose pass has not run today keeps yesterday's list.
		branch("docs", "draft", "7", 12),
	}
	rows := evalESPanel(t, mustPanel(t, rendered(t, "elasticsearch"), "Stale branches"), docs)
	var got []string
	for _, row := range rows {
		got = append(got, row["Repository"].(string)+"/"+row["Branch"].(string))
		if row["Branch"] == "main" && row["Idle"] != 31.0 {
			t.Errorf("elasticsearch: main reads %v days idle, want its newest reading, 31: %v", row["Idle"], row)
		}
	}
	slices.Sort(got)
	if want := []string{"docs/draft", "site/main"}; !slices.Equal(got, want) {
		t.Errorf("elasticsearch: Stale branches lists %v, want %v", got, want)
	}

	// Spelled out rather than built with listedLately, so that a narrower
	// window, a filter dropped or a read that is not the last slot's fails.
	expr, _ := targetList(mustPanel(t, rendered(t, "graphite"), "Stale branches"))[0].(map[string]any)["target"].(string)
	wantGR := `consolidateBy(removeBelowValue(filterSeries(transformNull(movingWindow(` +
		rp("gh_branch", "days_since_commit") + `, "2d", "last", 0), -1), "last", ">=", 0), 0), "last")`
	if !strings.Contains(expr, wantGR) {
		t.Errorf("graphite: Stale branches does not keep the branches of the last two days alone:\n got %s\nwant it to hold %s", expr, wantGR)
	}

	// Only the stores that find each repository's newest list may say they do,
	// and that list is a day's, which holds whatever every read of it listed.
	newest := "Each repository's newest day in the range, which holds every branch any read of that day listed"
	// A later read of the same day rewrites only what it lists, so what it no
	// longer lists stays until a read on a later day moves the newest day:
	// "until the next read" is wrong whenever that read is the same day's.
	later := "stays until a read on a later day"
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		desc, _ := mustPanel(t, rendered(t, store), "Stale branches")["description"].(string)
		if !strings.Contains(desc, newest) {
			t.Errorf("%s: Stale branches does not say it lists each repository's newest list: %q", store, desc)
		}
		if !strings.Contains(desc, later) || strings.Contains(desc, "until the next read") {
			t.Errorf("%s: Stale branches does not say a branch the day's read no longer lists "+
				"stays until a read on a later day: %q", store, desc)
		}
	}
	for _, store := range []string{"graphite", "prometheus"} {
		if desc, _ := mustPanel(t, rendered(t, store), "Stale branches")["description"].(string); strings.Contains(desc, newest) {
			t.Errorf("%s: Stale branches says it lists each repository's newest list, which this store cannot find: %q", store, desc)
		}
	}

	desc, _ := mustPanel(t, rendered(t, "prometheus"), "Stale branches")["description"].(string)
	if !strings.Contains(desc, "until the process restarts") {
		t.Errorf("prometheus: Stale branches does not say a deleted branch is still there until "+
			"the OTLP sink's process restarts: %q", desc)
	}
}
