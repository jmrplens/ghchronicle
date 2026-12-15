//go:build dockere2e

package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What -migrate -yes, the binary itself, does with the reshape of 2.12.0 that
// makes whether a repository is private a field of its commit days, in the
// three stores that can be asked and in the SQL file. Each is given the
// commit days as 2.11.0 wrote them, with private a tag: one day of a
// repository whose visibility changed, stored once under each value, as
// production held 20 days on 2026-12-14, and one day stored once. After it
// each store holds one row a day, the private row of the doubled day with
// its own commits, every row with repo_private and none with the tag, and
// the repository row beside them as it was. The SQL file gets one DO block,
// which replayed after the rows as the SQL sink writes them rewrites them the
// same way. The dry run before changes nothing, the state file records the
// reshape applied in each store, and a second -migrate -yes finds nothing to
// rewrite.

const (
	dayVisibilityNamespace = "migrate17dayvisibility"
	dayVisibilityReplay    = "migrate17dayvisibilitysql"
	dayVisibilityID        = "2.12.0/gh_contribution_day_repo/private"
)

// commitDay is one row of gh_contribution_day_repo, in the shape 2.11.0 wrote
// when private is not empty and in this release's otherwise.
func commitDay(at time.Time, full, private string, field any, commits int64) sink.Point {
	owner, repo, _ := strings.Cut(full, "/")
	tags := map[string]string{"user": sqlStoresLogin, "owner": owner, "repo": repo, "full_name": full, "own": "true"}
	if private != "" {
		tags["private"] = private
	}
	fields := map[string]any{"commits": commits}
	if field != nil {
		fields["repo_private"] = field
	}
	return sink.Point{Measurement: "gh_contribution_day_repo", Time: at, Tags: tags, Fields: fields}
}

// doubledDays is the commit days as 2.11.0 left them, and the repository row
// beside them.
func doubledDays(day time.Time) []sink.Point {
	return []sink.Point{
		commitDay(day, sqlStoresLogin+"/meter", "true", nil, 11),
		commitDay(day, sqlStoresLogin+"/meter", "false", nil, 4),
		commitDay(day.Add(-24*time.Hour), sqlStoresLogin+"/hello-world", "false", nil, 2),
		{Measurement: "gh_repo", Time: day, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

// reshapedDays is what every store holds of doubledDays once reshaped.
func reshapedDays(day time.Time) []sink.Point {
	return []sink.Point{
		commitDay(day, sqlStoresLogin+"/meter", "", true, 11),
		commitDay(day.Add(-24*time.Hour), sqlStoresLogin+"/hello-world", "", false, 2),
		{Measurement: "gh_repo", Time: day, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

func TestACommitDayStoredUnderBothVisibilitiesIsOneRowAfterMigrateYes(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	day := time.Now().UTC().Add(-72 * time.Hour).Truncate(24 * time.Hour)
	before, after := doubledDays(day), reshapedDays(day)
	seedRuns(ctx, t, s, dayVisibilityNamespace, before)
	seeded, reshaped := pointsAsSet(t, before), pointsAsSet(t, after)

	dir, err := sqlStoresWorkDir("migrate-day-visibility")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := yesConfig(t, s, dir, gh.URL(), dayVisibilityNamespace)
	stores := []string{"influxdb", "postgres", "elasticsearch"}

	holdExactly(t, "as seeded", heldSets(ctx, t, s, dayVisibilityNamespace, "", before), seeded, stores...)
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+dayVisibilityID); n != 4 ||
		!strings.Contains(stdout, "rows of gh_contribution_day_repo carry private as a tag") {
		t.Errorf("the plan finds the reshape pending in %d stores, want the three and the SQL file:\n%s", n, stdout)
	}
	holdExactly(t, "after the plan", heldSets(ctx, t, s, dayVisibilityNamespace, "", before), seeded, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+dayVisibilityNamespace+"-*/_refresh", "", "")
	replayTheSQLFile(ctx, t, s, dir, dayVisibilityReplay, before)
	holdExactly(t, "after -migrate -yes", heldSets(ctx, t, s, dayVisibilityNamespace, dayVisibilityReplay, after),
		reshaped, append(slices.Clone(stores), "sql")...)
	state := run.LoadState(filepath.Join(dir, "state.json"))
	for _, store := range append(slices.Clone(stores), "sql") {
		if rec := state.Stores[store]; rec == nil || rec.Applied[dayVisibilityID].IsZero() {
			t.Errorf("the state file does not record the reshape applied in %s: %+v", store, rec)
		}
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+dayVisibilityID) {
		t.Errorf("a second -migrate -yes still finds the reshape pending:\n%s", stdout)
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+dayVisibilityNamespace+"-*/_refresh", "", "")
	holdExactly(t, "after a second -migrate -yes", heldSets(ctx, t, s, dayVisibilityNamespace, "", after), reshaped,
		stores...)
	file, err := os.ReadFile(filepath.Join(dir, "points.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// The file gets a block for every reshape, since it cannot be asked
	// whether it holds the table: what the second -migrate -yes must not do
	// is write this one again.
	blocks := 0
	for _, block := range strings.Split(string(file), "DO $ghchronicle_reshape$")[1:] {
		if strings.Contains(block, `"gh_contribution_day_repo"`) {
			blocks++
		}
	}
	if blocks != 1 {
		t.Errorf("the SQL file holds %d reshapes of gh_contribution_day_repo after a second -migrate -yes, want the one", blocks)
	}
}
