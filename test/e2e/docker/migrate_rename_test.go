//go:build dockere2e

package docker

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// What -migrate -yes, the binary itself, does about a renamed repository in
// the three stores that can be asked and in the SQL file: hello-world, stored
// under its old name and then under the new one with the same id in
// gh_repo_total, is found from the store, and GitHub, asked with
// followRenames, answers the old name as the new one with that id. Only the
// rows of the old name whose instant and every other tag the new name also
// holds go: two commits read under both names, and an artifact counted the
// same under both. A commit only the old name holds stays, so does an
// artifact the old name counted more of, and a traffic day under the old name
// that carries another repository's id. Every other row of every table stays
// as it was. While another repository holds the old name, -migrate -yes
// removes nothing; once GitHub answers the old name as hello-world again it
// removes the doubles, the state file records the rename in each store, the
// copies are kept, and a second -migrate -yes removes nothing more and
// writes no second block into the file.

const (
	renameNamespace = "migrate15rename"
	renameReplay    = "migrate15renamesql"
	renamedTo       = "hello-world-renamed"
)

var (
	renameOld = fakegh.Login + "/hello-world"
	renameNew = fakegh.Login + "/" + renamedTo
)

// renamedRows is what a store holds after hello-world was read under both
// names, each row with a flag of whether the rename removes it.
func renamedRows(at time.Time) (points []sink.Point, gone []bool) {
	named := func(m, name string, at time.Time, tags map[string]string, fields map[string]any) sink.Point {
		owner, repo, _ := strings.Cut(name, "/")
		all := map[string]string{"full_name": name, "owner": owner, "repo": repo}
		maps.Copy(all, tags)
		return sink.Point{Measurement: m, Time: at, Tags: all, Fields: fields}
	}
	add := func(p sink.Point, removed bool) {
		points, gone = append(points, p), append(gone, removed)
	}
	total := func(name string, at time.Time) sink.Point {
		return named("gh_repo_total", name, at, map[string]string{
			"archived": "false", "fork": "false",
			"visibility": "public",
		}, map[string]any{"repo_id": int64(fakegh.RepoID), "stars": int64(3)})
	}
	add(total(renameOld, at.Add(-48*time.Hour)), false)
	add(total(renameNew, at), false)
	// In the shape 2.12.0 writes, the author and branch fields, so the
	// reshape of commits finds nothing to rewrite here and the rename is all
	// this test applies.
	commit := func(name, sha string, at time.Time) sink.Point {
		return named("gh_commit", name, at, map[string]string{"sha": sha, "signature": "none"},
			map[string]any{"additions": int64(len(sha)), "commit_author": fakegh.Login, "default_branch": "main"})
	}
	for _, sha := range []string{"a1", "b22"} {
		when := at.Add(-time.Duration(len(sha)) * time.Hour)
		add(commit(renameOld, sha, when), true)
		add(commit(renameNew, sha, when), false)
	}
	add(commit(renameOld, "only-old", at.Add(-30*24*time.Hour)), false)
	artifact := func(name, artifact string, at time.Time, count int64) sink.Point {
		return named("gh_artifact", name, at, map[string]string{"artifact": artifact},
			map[string]any{"artifacts": count, "size": int64(1024)})
	}
	add(artifact(renameOld, "dist", at.Add(-5*time.Hour), 2), true)
	add(artifact(renameNew, "dist", at.Add(-5*time.Hour), 2), false)
	add(artifact(renameOld, "logs", at.Add(-6*time.Hour), 3), false)
	add(artifact(renameNew, "logs", at.Add(-6*time.Hour), 1), false)
	traffic := func(name string, id int64) sink.Point {
		return named("gh_traffic", name, at.Truncate(24*time.Hour), map[string]string{"kind": "views"},
			map[string]any{"count": int64(4), "repo_id": id})
	}
	add(traffic(renameOld, 42), false)
	add(traffic(renameNew, int64(fakegh.RepoID)), false)
	add(sink.Point{Measurement: "gh_repo", Time: at, Tags: map[string]string{
		"full_name": renameNew, "owner": fakegh.Login,
		"repo": renamedTo,
	}, Fields: map[string]any{"stars": int64(3)}}, false)
	return points, gone
}

// renameConfig is the configuration -migrate -yes reads: the three stores in
// the namespace, a SQL file, the fake GitHub, and a state file of an older
// release.
func renameConfig(t *testing.T, s *Stack, dir, github string) string {
	t.Helper()
	return renameConfigIn(t, s, dir, github, renameNamespace)
}

// renameConfigIn is renameConfig with the stores in the namespace given.
func renameConfigIn(t *testing.T, s *Stack, dir, github, ns string) string {
	t.Helper()
	state := filepath.Join(dir, "state.json")
	if err := os.WriteFile(state, []byte(`{"last_run":{"repo":"2026-09-27T10:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`github:
  token: e2e-token
  base_url: %s
  timeout: 30s
targets:
  user: %s
sinks:
  influxdb:
    url: %s
    token: %s
    bucket: %s
  postgres:
    dsn: %s
  elasticsearch:
    url: %s
    prefix: %s
  sql:
    dialect: postgres
    path: %s
state_file: %s
log:
  level: debug
`, github, sqlStoresLogin, s.InfluxURL, s.InfluxToken, ns,
		pgSinkDSN(s)+"&search_path="+ns, s.ElasticsearchURL, ns,
		filepath.Join(dir, "points.sql"), state)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// keptOf is the points the rename leaves.
func keptOf(points []sink.Point, gone []bool) []sink.Point {
	var out []sink.Point
	for i, p := range points {
		if !gone[i] {
			out = append(out, p)
		}
	}
	return out
}

func TestARenameRemovesOnlyTheRowsBothNamesHold(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	points, gone := renamedRows(at)
	seedRuns(ctx, t, s, renameNamespace, points)
	all, kept := pointsAsSet(t, points), pointsAsSet(t, keptOf(points, gone))
	if len(all)-len(kept) != 3 {
		t.Fatalf("the seed names %d rows the rename removes, want 3", len(all)-len(kept))
	}

	dir, err := sqlStoresWorkDir("migrate-rename")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	gh.Rename(renamedTo)
	cfgPath := renameConfig(t, s, dir, gh.URL())
	stores := []string{"influxdb", "postgres", "elasticsearch"}
	label := fmt.Sprintf("rename %s to %s (id %d)", renameOld, renameNew, fakegh.RepoID)
	refresh := func() {
		storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+renameNamespace+"-*/_refresh", "", "")
	}

	// Another repository holds the old name: nothing is removed anywhere,
	// and nothing is written into the file.
	gh.TakeName(renameOld, 42)
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes with the old name taken: %v\n%s\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "GitHub serves another repository at "+renameOld+" (id 42)") ||
		strings.Contains(stdout, "pending     "+label) {
		t.Errorf("the plan does not refuse the rename once the old name is taken:\n%s", stdout)
	}
	refresh()
	holdExactly(t, "with the old name taken", heldSets(ctx, t, s, renameNamespace, "", points), all, stores...)
	if file, _ := os.ReadFile(filepath.Join(dir, "points.sql")); strings.Contains(string(file), "'"+renameOld+"'") {
		t.Error("a refused rename wrote into the SQL file")
	}

	// The old name leads to hello-world again: the dry run finds the
	// doubles in every store and changes nothing.
	gh.TakeName(renameOld, 0)
	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+label); n != 4 ||
		!strings.Contains(stdout, "3 rows of "+renameOld+" are also stored under "+renameNew+", in 2 measurements") {
		t.Errorf("the plan finds the rename pending in %d stores, want the three and the SQL file:\n%s", n, stdout)
	}
	holdExactly(t, "after the plan", heldSets(ctx, t, s, renameNamespace, "", points), all, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	refresh()
	replayTheSQLFile(ctx, t, s, dir, renameReplay, points)
	holdExactly(t, "after -migrate -yes", heldSets(ctx, t, s, renameNamespace, renameReplay, points), kept,
		append(slices.Clone(stores), "sql")...)
	renameRecorded(t, dir, stores)
	blocks := sqlBlocks(t, dir)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+label) {
		t.Errorf("a second -migrate -yes still finds the rename pending:\n%s", stdout)
	}
	refresh()
	holdExactly(t, "after a second -migrate -yes", heldSets(ctx, t, s, renameNamespace, "", points), kept, stores...)
	if n := sqlBlocks(t, dir); n != blocks {
		t.Errorf("a second -migrate -yes wrote %d more blocks into the file", n-blocks)
	}
}

// renameRecorded fails unless the state file records the rename removed in
// each store and the SQL file, and each store keeps a copy of gh_commit.
func renameRecorded(t *testing.T, dir string, stores []string) {
	t.Helper()
	state := run.LoadState(filepath.Join(dir, "state.json"))
	key := run.Rename{RepoID: fakegh.RepoID, From: renameOld}.Key()
	for _, store := range append(slices.Clone(stores), "sql") {
		rec := state.Stores[store]
		if rec == nil || rec.Renames[key].IsZero() {
			t.Errorf("the state file does not record the rename removed in %s: %+v", store, rec)
			continue
		}
		if store != "sql" && !slices.ContainsFunc(rec.SetAside, func(a run.Aside) bool {
			return a.Measurement == "gh_commit"
		}) {
			t.Errorf("%s keeps no copy of gh_commit: %+v", store, rec.SetAside)
		}
	}
}

// sqlBlocks is how many blocks that remove rows the SQL file holds.
func sqlBlocks(t *testing.T, dir string) int {
	t.Helper()
	file, err := os.ReadFile(filepath.Join(dir, "points.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(file), "DO $ghchronicle_prune$")
}
