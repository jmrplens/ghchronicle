//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What -migrate -yes, the binary itself, does with the prune of 2.11.0 in the
// three stores that can be asked: of runs as 2.9.0 and 2.10.0 wrote them, at
// their own instants, it removes the row a run closed while waiting for
// approval left, the row of a request an approval answered with another
// attempt, and the second end GitHub moved months later, and keeps every
// other row: a run still waiting, a re-run's earlier attempt, a run with two
// final conclusions in one attempt, and the row of another measurement. The
// dry run before changes nothing, the state file records the prune applied
// in each store, and a second -migrate -yes finds nothing to remove.

const pruneYesNamespace = "migrate15pruneyes"

const supersededID = "2.11.0/gh_workflow_run/superseded"

// supersededRows is one run of each shape, each row at its own instant, and
// a repository row beside them.
func supersededRows(at time.Time) []sink.Point {
	row := func(id, attempt int64, conclusion string, when time.Time, lasted int64) sink.Point {
		return sink.Point{
			Measurement: "gh_workflow_run", Time: sink.Within(when, id),
			Tags: map[string]string{
				"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "pull_request",
				"conclusion": conclusion, "actor": "o",
			},
			Fields: map[string]any{"run_id": id, "attempt": attempt, "duration_seconds": lasted},
		}
	}
	return []sink.Point{
		row(19500000101, 1, "action_required", at, 0),
		row(19500000101, 1, "failure", at.Add(13*time.Hour), 46800),
		row(19500000102, 1, "action_required", at, 0),
		row(19500000102, 2, "success", at.Add(2*time.Hour), 300),
		row(19500000103, 1, "success", at.Add(-90*24*time.Hour), 58),
		row(19500000103, 1, "success", at.Add(time.Hour), 7776058),
		row(19500000104, 1, "action_required", at, 0),
		row(19500000105, 1, "failure", at, 60),
		row(19500000105, 2, "success", at.Add(time.Hour), 61),
		row(19500000106, 1, "action_required", at, 0),
		row(19500000106, 1, "success", at.Add(time.Hour), 60),
		row(19500000106, 1, "failure", at.Add(2*time.Hour), 60),
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

// pruneYesConfig is the configuration -migrate -yes reads: the three stores
// in the namespace, the shared fake GitHub, and a state file of an older
// release, so that what the stores hold is not taken as this release's.
func pruneYesConfig(t *testing.T, s *Stack, dir, github string) string {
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
state_file: %s
log:
  level: debug
`, github, sqlStoresLogin, s.InfluxURL, s.InfluxToken, pruneYesNamespace,
		pgSinkDSN(s)+"&search_path="+pruneYesNamespace, s.ElasticsearchURL, pruneYesNamespace, state)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// supersededHeld is each store's runs as id, attempt and conclusion, and how
// many repository rows, one string so a before and an after compare in one go.
func supersededHeld(ctx context.Context, t *testing.T, s *Stack) string {
	t.Helper()
	var b strings.Builder
	var influx []struct {
		RunID      int64  `json:"run_id"`
		Attempt    int64  `json:"attempt"`
		Conclusion string `json:"conclusion"`
	}
	asideInfluxSQL(ctx, t, s, pruneYesNamespace,
		`SELECT run_id, attempt, conclusion FROM "gh_workflow_run" ORDER BY run_id, "time"`, &influx)
	fmt.Fprintf(&b, "influxdb")
	for _, r := range influx {
		fmt.Fprintf(&b, " %d/%d/%s", r.RunID%1000, r.Attempt, r.Conclusion)
	}
	fmt.Fprintf(&b, " repo=%d\npostgres %v repo=%v\n", asideInfluxCount(ctx, t, s, pruneYesNamespace, "gh_repo"),
		asidePsql(ctx, t, s, `SELECT (run_id % 1000)::text || '/' || attempt::text || '/' || conclusion FROM `+
			pruneYesNamespace+`.gh_workflow_run ORDER BY run_id, "time"`),
		asidePsql(ctx, t, s, "SELECT count(*) FROM "+pruneYesNamespace+".gh_repo"))
	fmt.Fprintf(&b, "elasticsearch runs=%d waiting=%d repo=%d",
		asideESCount(ctx, t, s, pruneYesNamespace+"-gh_workflow_run", ""),
		asideESCount(ctx, t, s, pruneYesNamespace+"-gh_workflow_run", "conclusion:action_required"),
		asideESCount(ctx, t, s, pruneYesNamespace+"-gh_repo", ""))
	return b.String()
}

func TestTheSupersededRowsAreRemovedByMigrateYesAndNothingElse(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	seedRuns(ctx, t, s, pruneYesNamespace, supersededRows(at))

	dir, err := sqlStoresWorkDir("migrate-prune")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := pruneYesConfig(t, s, dir, gh.URL())

	before := supersededHeld(ctx, t, s)
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+supersededID); n != 3 ||
		!strings.Contains(stdout, "3 rows of gh_workflow_run are replaced by a row of the same run the store holds") {
		t.Errorf("the plan finds the prune pending in %d stores:\n%s", n, stdout)
	}
	if after := supersededHeld(ctx, t, s); after != before {
		t.Fatalf("the plan changed the stores:\nbefore %s\nafter  %s", before, after)
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+pruneYesNamespace+"-*/_refresh", "", "")
	const kept = "101/1/failure 102/2/success 103/1/success 104/1/action_required 105/1/failure 105/2/success " +
		"106/1/action_required 106/1/success 106/1/failure"
	got := supersededHeld(ctx, t, s)
	want := "influxdb " + kept + " repo=1\npostgres [" + kept + "] repo=[1]\nelasticsearch runs=9 waiting=2 repo=1"
	if got != want {
		t.Errorf("after -migrate -yes the stores hold\n%s\nwant\n%s", got, want)
	}
	state := run.LoadState(filepath.Join(dir, "state.json"))
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if rec := state.Stores[store]; rec == nil || rec.Applied[supersededID].IsZero() {
			t.Errorf("the state file does not record the prune applied in %s: %+v", store, rec)
		}
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+supersededID) {
		t.Errorf("a second -migrate -yes still finds the prune pending:\n%s", stdout)
	}
	if again := supersededHeld(ctx, t, s); again != got {
		t.Errorf("a second -migrate -yes changed the stores:\nbefore %s\nafter  %s", got, again)
	}
}
