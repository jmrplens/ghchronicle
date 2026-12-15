//go:build dockere2e

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// What production met on 2026-12-09, through the binary against the three
// stores that can be asked and the SQL file: a rename recorded removed in
// every store by a build of 2.11.0 whose list of measurements with a
// full_name tag lacked gh_repo_created and gh_contribution_day_repo, and
// rows of the old name still under the new one in both. -migrate finds them
// pending in every store whatever the record says, -migrate -yes removes only
// them, keeps what the old name alone holds, and records the rename settled
// in every measurement, and a second -migrate -yes finds nothing.

// firstMissed is the measurements with a full_name tag that builds of 2.11.0
// before its release did not look for a rename in.
var firstMissed = []string{"gh_contribution_day_repo", "gh_issue_event", "gh_repo_archived", "gh_repo_created"}

const (
	renameSettledNamespace = "migrate211renamed"
	renameSettledReplay    = "migrate211renamedsql"
)

// unlistedRows is what the stores hold of the rename in the two measurements
// the first list lacked, each row with a flag of whether the rename removes
// it: the repository's creation and two commit days under both names, a day
// only the old name holds and a day only the new one does.
func unlistedRows(at time.Time) (points []sink.Point, gone []bool) {
	add := func(m, name string, when time.Time, tags map[string]string, fields map[string]any, removed bool) {
		owner, repo, _ := strings.Cut(name, "/")
		all := map[string]string{"full_name": name, "owner": owner, "repo": repo, "user": sqlStoresLogin}
		maps.Copy(all, tags)
		points = append(points, sink.Point{Measurement: m, Time: when, Tags: all, Fields: fields})
		gone = append(gone, removed)
	}
	created := at.AddDate(0, -3, 0)
	for _, name := range []string{renameOld, renameNew} {
		add("gh_repo_created", name, created, map[string]string{"fork": "false"},
			map[string]any{"created": int64(1), "private": false}, name == renameOld)
	}
	day := at.Truncate(24 * time.Hour)
	commitDay := map[string]string{"own": "true", "private": "false"}
	for back, names := range map[int][]string{
		4: {renameOld}, 3: {renameOld, renameNew}, 2: {renameOld, renameNew}, 1: {renameNew},
	} {
		for _, name := range names {
			add("gh_contribution_day_repo", name, day.AddDate(0, 0, -back), commitDay,
				map[string]any{"commits": int64(back)}, name == renameOld && len(names) == 2)
		}
	}
	return points, gone
}

func TestARenameRecordedBeforeEveryMeasurementWasListedIsLookedForAgain(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	// What the first -migrate -yes saw: the id under both names, and a
	// commit only the old name holds.
	total := func(name string, when time.Time) sink.Point {
		owner, repo, _ := strings.Cut(name, "/")
		return sink.Point{Measurement: "gh_repo_total", Time: when, Tags: map[string]string{
			"full_name": name, "owner": owner, "repo": repo, "archived": "false", "fork": "false",
			"visibility": "public",
		}, Fields: map[string]any{"repo_id": int64(fakegh.RepoID), "stars": int64(3)}}
	}
	owner, repo, _ := strings.Cut(renameOld, "/")
	first := []sink.Point{
		total(renameOld, at.Add(-48*time.Hour)), total(renameNew, at),
		{Measurement: "gh_commit", Time: at.Add(-30 * 24 * time.Hour), Tags: map[string]string{
			"full_name": renameOld, "owner": owner, "repo": repo, "sha": "only-old", "signature": "none",
		}, Fields: map[string]any{"additions": int64(8), "commit_author": sqlStoresLogin, "default_branch": "main"}},
	}
	seedRuns(ctx, t, s, renameSettledNamespace, first)

	dir, err := sqlStoresWorkDir("migrate-rename-settled")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	gh.Rename(renamedTo)
	cfgPath := renameConfigIn(t, s, dir, gh.URL(), renameSettledNamespace)
	stores := []string{"influxdb", "postgres", "elasticsearch"}
	label := fmt.Sprintf("rename %s to %s (id %d)", renameOld, renameNew, fakegh.RepoID)
	refresh := func() {
		storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+renameSettledNamespace+"-*/_refresh", "", "")
	}
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("the first -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	renameRecordedIn(t, dir, append(slices.Clone(stores), "sql"), migrate.Named())

	// The record and the file as the build before the fix left them: the
	// rename removed, nothing said of where it was looked for, and no block
	// for the four measurements that build never looked in. Left in the file,
	// those blocks would remove the doubles at replay whatever the repair
	// wrote, and the SQL file's half of this test would hold of nothing.
	forgetWhereRenamesWereLooked(t, filepath.Join(dir, "state.json"))
	if n := dropBlocksOf(t, dir, firstMissed); n != len(firstMissed) {
		t.Fatalf("the first -migrate -yes wrote %d blocks for the %d measurements the first builds never "+
			"looked in, want one each", n, len(firstMissed))
	}
	firstBlocks := sqlBlocks(t, dir)
	more, gone := unlistedRows(at)
	writeToStores(ctx, t, s, renameSettledNamespace, more)
	refresh()
	points := append(slices.Clone(first), more...)
	removes := append(make([]bool, len(first)), gone...)
	all, kept := pointsAsSet(t, points), pointsAsSet(t, keptOf(points, removes))
	if len(all)-len(kept) != 3 {
		t.Fatalf("the seed names %d rows the rename removes, want 3", len(all)-len(kept))
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+label); n != 4 ||
		!strings.Contains(stdout, "3 rows of "+renameOld+" are also stored under "+renameNew+", in 2 measurements: "+
			"gh_contribution_day_repo 2, gh_repo_created 1") ||
		!strings.Contains(stdout, "without the measurements they were looked for in") {
		t.Errorf("the plan finds the rename pending in %d stores, want the three and the SQL file:\n%s", n, stdout)
	}
	holdExactly(t, "after the plan", heldSets(ctx, t, s, renameSettledNamespace, "", points), all, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	refresh()
	replayTheSQLFile(ctx, t, s, dir, renameSettledReplay, points)
	// The same -migrate -yes reshapes the commit days, whose private is the
	// field repo_private after it.
	reshaped := reshapedByMigrateYes(points)
	kept = pointsAsSet(t, keptOf(reshaped, removes))
	holdExactly(t, "after -migrate -yes", heldSets(ctx, t, s, renameSettledNamespace, renameSettledReplay, reshaped),
		kept, append(slices.Clone(stores), "sql")...)
	renameRecordedIn(t, dir, append(slices.Clone(stores), "sql"), migrate.Named())
	// A record that names nowhere is handed a block only for each of the
	// four the first builds' list lacked: the blocks the first -migrate -yes
	// wrote for every other measurement are in the file, and replay with it.
	if n := sqlBlocks(t, dir) - firstBlocks; n != len(firstMissed) {
		t.Errorf("-migrate -yes wrote %d blocks into the file, want one for each of the %d the first builds "+
			"never looked in", n, len(firstMissed))
	}
	blocks := sqlBlocks(t, dir)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+label) {
		t.Errorf("a second -migrate -yes still finds the rename pending:\n%s", stdout)
	}
	refresh()
	holdExactly(t, "after a second -migrate -yes", heldSets(ctx, t, s, renameSettledNamespace, "", reshaped), kept,
		stores...)
	if n := sqlBlocks(t, dir); n != blocks {
		t.Errorf("a second -migrate -yes wrote %d more blocks into the file", n-blocks)
	}
}

// renameRecordedIn fails unless the state file records the rename removed in
// each store, settled in every measurement named.
func renameRecordedIn(t *testing.T, dir string, stores, measurements []string) {
	t.Helper()
	state := run.LoadState(filepath.Join(dir, "state.json"))
	key := run.Rename{RepoID: fakegh.RepoID, From: renameOld}.Key()
	for _, store := range stores {
		rec := state.Stores[store]
		if rec == nil || rec.Renames[key].IsZero() {
			t.Errorf("the state file does not record the rename removed in %s: %+v", store, rec)
			continue
		}
		if left, _ := rec.RenameUnsettled(key, measurements); len(left) > 0 {
			t.Errorf("the state file records the rename in %s, and not in %v", store, left)
		}
	}
}

// dropBlocksOf takes out of the SQL file every prune block of the
// measurements named, and says how many it took.
func dropBlocksOf(t *testing.T, dir string, measurements []string) int {
	t.Helper()
	path := filepath.Join(dir, "points.sql")
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const open, closing = "DO $ghchronicle_prune$", "$ghchronicle_prune$;"
	var out strings.Builder
	rest, dropped := string(file), 0
	for {
		at := strings.Index(rest, open)
		if at < 0 {
			out.WriteString(rest)
			break
		}
		end := strings.Index(rest[at:], closing)
		if end < 0 {
			t.Fatalf("a prune block of %s never closes", path)
		}
		end += at + len(closing)
		block := rest[at:end]
		out.WriteString(rest[:at])
		if slices.ContainsFunc(measurements, func(m string) bool {
			return strings.Contains(block, "to_regclass('\""+m+"\"')")
		}) {
			dropped++
		} else {
			out.WriteString(block)
		}
		rest = rest[end:]
	}
	if err = os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return dropped
}

// forgetWhereRenamesWereLooked takes renamed_in out of every store's record,
// which is the state file a build of 2.11.0 before its release wrote.
func forgetWhereRenamesWereLooked(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err = json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	records, _ := state["stores"].(map[string]any)
	forgot := 0
	for _, r := range records {
		if rec, ok := r.(map[string]any); ok && rec["renamed_in"] != nil {
			delete(rec, "renamed_in")
			forgot++
		}
	}
	if forgot == 0 {
		t.Fatalf("no store's record says where a rename was looked for:\n%s", b)
	}
	if b, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeToStores writes points into the three stores of the namespace, beside
// what they hold.
func writeToStores(ctx context.Context, t *testing.T, s *Stack, ns string, points []sink.Point) {
	t.Helper()
	cfg := alertsConfig(t, s, ns)
	for _, w := range []sink.Sink{
		sink.NewPostgres(cfg.Sinks.Postgres.DSN, 10),
		sink.NewInflux(s.InfluxURL, s.InfluxToken, "", ns, 10, 10*time.Second),
		sink.NewElasticsearch(s.ElasticsearchURL, ns, "", "", "", 10, 10*time.Second),
	} {
		if _, err := w.Write(ctx, points); err != nil {
			t.Fatalf("writing to %s: %v", w.Name(), err)
		}
		_ = w.Close()
	}
}
