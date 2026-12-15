//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What -migrate -yes, the binary itself, does to the runs and jobs of the
// three stores that can be moved, on the rows a move meets that the runs of
// TestTheRunsAreMovedToTheirOwnInstantsInEveryStore do not hold:
//
//   - jobs as 2.9.0 wrote them, with no job_id and the id at the end of the
//     url, one of them in a repository named job, whose url holds "/job/"
//     twice, and one with no url at all, which stays at its second;
//   - a run 2.10.0 already wrote at its own instant beside the row 2.9.0 left
//     at its second, whose values the move keeps in every store;
//   - a newest run lacking a tag the older ones carry, which is the first row
//     InfluxDB 3's write-back sends to the table it recreates.
//
// After the move the state file says every store is moved, a run read again
// and written through the sinks the plan settles lands on its row and makes no
// second one, and a second -migrate -yes has nothing to do.

const instantsJobsNamespace = "migrate14jobs"

const (
	movedRun     = int64(19400000001)
	newestRun    = int64(19400000999)
	movedJob     = int64(55001234567)
	jobRepoJob   = int64(55001234568)
	twinDuration = int64(99)
)

// oldJobsAndTwin is the rows: two runs and three jobs as 2.9.0 wrote them, and
// the run 2.10.0 wrote at its own instant, written after the old one.
func oldJobsAndTwin(at time.Time) []sink.Point {
	runTags := func() map[string]string {
		return map[string]string{
			"owner": "o", "repo": "r", "full_name": "o/r", "workflow": "ci", "event": "push",
			"conclusion": "success", "actor": "o",
		}
	}
	old := sink.Point{
		Measurement: "gh_workflow_run", Time: at, Tags: runTags(),
		Fields: map[string]any{"run_id": movedRun, "duration_seconds": int64(60)},
	}
	twin := old
	twin.Time, twin.Fields = sink.Within(at, movedRun), map[string]any{"run_id": movedRun, "duration_seconds": twinDuration}
	newest := sink.Point{
		Measurement: "gh_workflow_run", Time: at.Add(3 * time.Second), Tags: runTags(),
		Fields: map[string]any{"run_id": newestRun, "duration_seconds": int64(30)},
	}
	delete(newest.Tags, "actor")
	job := func(owner, repo, name string, when time.Time, url string) sink.Point {
		p := sink.Point{
			Measurement: "gh_workflow_job", Time: when,
			Tags: map[string]string{
				"owner": owner, "repo": repo, "full_name": owner + "/" + repo, "workflow": "ci", "job_name": name,
				"conclusion": "success", "run_attempt": "1",
			},
			Fields: map[string]any{"run_id": movedRun, "duration_seconds": int64(10)},
		}
		if url != "" {
			p.Fields["url"] = url
		}
		return p
	}
	return []sink.Point{
		old, newest,
		job("o", "r", "lint", at, fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", movedRun, movedJob)),
		job("o", "job", "lint", at, fmt.Sprintf("https://github.com/o/job/actions/runs/19400000002/job/%d", jobRepoJob)),
		job("o", "r", "test", at.Add(2*time.Second), ""),
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
		// Written last, as 2.10.0 would have after the rows above.
		twin,
	}
}

// instantsJobsConfig writes the configuration -migrate -yes reads: the three
// stores in the namespace, the shared fake GitHub, and a new state file.
func instantsJobsConfig(t *testing.T, s *Stack, dir, github string) string {
	t.Helper()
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
`, github, sqlStoresLogin, s.InfluxURL, s.InfluxToken, instantsJobsNamespace,
		pgSinkDSN(s)+"&search_path="+instantsJobsNamespace, s.ElasticsearchURL, instantsJobsNamespace,
		filepath.Join(dir, "state.json"))
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheJobsAndARunAlreadyMovedAreMovedByMigrateYes(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	seedRuns(ctx, t, s, instantsJobsNamespace, oldJobsAndTwin(at))

	dir, err := sqlStoresWorkDir("migrate-instants-jobs")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := instantsJobsConfig(t, s, dir, gh.URL())
	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+instantsJobsNamespace+"-*/_refresh", "", "")

	jobsAtTheirInstants(ctx, t, s, at)
	theTwinKeepsItsValues(ctx, t, s, at)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	aSweepAfterTheMoveWritesNoSecondRow(ctx, t, s, cfg, at)

	before := instantsJobsHeld(ctx, t, s)
	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     2.10.0/gh_workflow_") {
		t.Errorf("a second -migrate -yes still finds a move pending:\n%s", stdout)
	}
	if after := instantsJobsHeld(ctx, t, s); after != before {
		t.Errorf("a second -migrate -yes changed the stores:\nbefore %s\nafter  %s", before, after)
	}
}

// influxInstants is every instant a table of the namespace holds a row at,
// as UTC times.
func influxInstants(ctx context.Context, t *testing.T, s *Stack, table, where string) []time.Time {
	t.Helper()
	var rows []struct {
		Time string `json:"time"`
	}
	asideInfluxSQL(ctx, t, s, instantsJobsNamespace,
		`SELECT "time" FROM "`+table+`" `+where+` ORDER BY "time"`, &rows)
	out := make([]time.Time, 0, len(rows))
	for _, r := range rows {
		at, err := time.Parse("2006-01-02T15:04:05.999999999", r.Time)
		if err != nil {
			t.Fatalf("%s: %v", r.Time, err)
		}
		out = append(out, at.UTC())
	}
	return out
}

// pgInstants is the same of PostgreSQL, to the microsecond it keeps.
func pgInstants(ctx context.Context, t *testing.T, s *Stack, table, where string) []string {
	t.Helper()
	return asidePsql(ctx, t, s, `SELECT to_char("time" AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US') FROM `+
		instantsJobsNamespace+"."+table+" "+where+" ORDER BY 1")
}

// jobsAtTheirInstants: each job with an id in its url, the one in a repository
// named job included, is at the instant sink.Within gives it and carries
// job_id; the one with no url stays at its second.
func jobsAtTheirInstants(ctx context.Context, t *testing.T, s *Stack, at time.Time) {
	t.Helper()
	want := []time.Time{sink.Within(at, movedJob), sink.Within(at, jobRepoJob), at.Add(2 * time.Second)}
	slices.SortFunc(want, time.Time.Compare)
	if got := influxInstants(ctx, t, s, "gh_workflow_job", ""); !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("InfluxDB holds the jobs at %v, want %v", got, want)
	}
	var pgWant []string
	for _, w := range want {
		pgWant = append(pgWant, w.Format("2006-01-02T15:04:05.000000"))
	}
	if got := pgInstants(ctx, t, s, "gh_workflow_job", ""); !slices.Equal(got, pgWant) {
		t.Errorf("PostgreSQL holds the jobs at %v, want %v", got, pgWant)
	}
	if got := asidePsql(ctx, t, s, "SELECT job_id FROM "+instantsJobsNamespace+
		".gh_workflow_job WHERE job_id IS NOT NULL ORDER BY 1"); !slices.Equal(got,
		[]string{strconv.FormatInt(movedJob, 10), strconv.FormatInt(jobRepoJob, 10)}) {
		t.Errorf("PostgreSQL's moved jobs carry job_id %v", got)
	}
	var withID []struct {
		N int `json:"n"`
	}
	asideInfluxSQL(ctx, t, s, instantsJobsNamespace,
		`SELECT count(*) AS n FROM "gh_workflow_job" WHERE job_id IS NOT NULL`, &withID)
	if len(withID) != 1 || withID[0].N != 2 {
		t.Errorf("InfluxDB's moved jobs carry job_id: %+v, want 2", withID)
	}
	index := instantsJobsNamespace + "-gh_workflow_job"
	if n := asideESCount(ctx, t, s, index, ""); n != 3 {
		t.Errorf("Elasticsearch holds %d jobs after the move, want 3", n)
	}
	if n := asideESCount(ctx, t, s, index, "_exists_:job_id"); n != 2 {
		t.Errorf("Elasticsearch holds %d jobs with job_id after the move, want 2", n)
	}
}

// theTwinKeepsItsValues: one row of the run 2.10.0 wrote at its own instant is
// left in each store, with its own values, beside the newest run, which lacks
// a tag and came back all the same.
func theTwinKeepsItsValues(ctx context.Context, t *testing.T, s *Stack, at time.Time) {
	t.Helper()
	want := []time.Time{sink.Within(at, movedRun), sink.Within(at.Add(3*time.Second), newestRun)}
	if got := influxInstants(ctx, t, s, "gh_workflow_run", ""); !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("InfluxDB holds the runs at %v, want %v", got, want)
	}
	var durations []struct {
		D int64 `json:"duration_seconds"`
	}
	asideInfluxSQL(ctx, t, s, instantsJobsNamespace, fmt.Sprintf(
		`SELECT duration_seconds FROM "gh_workflow_run" WHERE run_id = %d`, movedRun,
	), &durations)
	if len(durations) != 1 || durations[0].D != twinDuration {
		t.Errorf("InfluxDB holds run %d as %+v, want the one row 2.10.0 wrote", movedRun, durations)
	}
	if got := asidePsql(ctx, t, s, fmt.Sprintf("SELECT duration_seconds FROM %s.gh_workflow_run WHERE run_id = %d",
		instantsJobsNamespace, movedRun)); !slices.Equal(got, []string{strconv.FormatInt(twinDuration, 10)}) {
		t.Errorf("PostgreSQL holds run %d as %v, want the one row 2.10.0 wrote", movedRun, got)
	}
	index := instantsJobsNamespace + "-gh_workflow_run"
	if n := asideESCount(ctx, t, s, index, fmt.Sprintf("run_id:%d", movedRun)); n != 1 {
		t.Errorf("Elasticsearch holds %d documents of run %d, want 1", n, movedRun)
	}
	if n := asideESCount(ctx, t, s, index, fmt.Sprintf("run_id:%d AND duration_seconds:%d", movedRun, twinDuration)); n != 1 {
		t.Errorf("Elasticsearch's run %d is not the document 2.10.0 wrote", movedRun)
	}
	if n := asideESCount(ctx, t, s, index, ""); n != 2 {
		t.Errorf("Elasticsearch holds %d runs after the move, want 2", n)
	}
}

// aSweepAfterTheMoveWritesNoSecondRow: the state file -migrate -yes left
// says each store is moved, and a run read again, at its second with its own
// instant beside it as a collector hands it over, lands on the row the move
// made of it.
func aSweepAfterTheMoveWritesNoSecondRow(ctx context.Context, t *testing.T, s *Stack, cfg *config.Config, at time.Time) {
	t.Helper()
	state := run.LoadState(cfg.StateFile)
	plan := migrate.Make(ctx, migrate.Input{
		Config: cfg, State: state, Release: "2.10.0", Now: time.Now(), TrustRecord: true,
		Repos: []string{"o/r"}, ReposKnown: true,
	})
	moved := migrate.Instants(plan, state)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch"} {
		if !moved[store]["gh_workflow_run"] || !moved[store]["gh_workflow_job"] {
			t.Errorf("after -migrate -yes %s is moved %v", store, moved[store])
		}
	}
	before := instantsJobsHeld(ctx, t, s)
	again := oldJobsAndTwin(at)[0]
	again.Own = movedRun
	// Read again by 2.12.0, whose actor is a field: the same -migrate -yes
	// reshaped the table, and PostgreSQL's has no actor column since.
	delete(again.Tags, "actor")
	again.Fields = map[string]any{"run_id": movedRun, "duration_seconds": twinDuration, "actor_login": "o"}
	for name, w := range map[string]sink.Sink{
		"influxdb":      sink.NewInflux(s.InfluxURL, s.InfluxToken, "", instantsJobsNamespace, 10, 10*time.Second),
		"postgres":      sink.NewPostgres(cfg.Sinks.Postgres.DSN, 10),
		"elasticsearch": sink.NewElasticsearch(s.ElasticsearchURL, instantsJobsNamespace, "", "", "", 10, 10*time.Second),
	} {
		settled := sink.Settle(w, func(m string) bool { return moved[name][m] })
		if _, err := settled.Write(ctx, []sink.Point{again}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = settled.Close()
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+instantsJobsNamespace+"-*/_refresh", "", "")
	if after := instantsJobsHeld(ctx, t, s); after != before {
		t.Errorf("a run read again after the move made a second row:\nbefore %s\nafter  %s", before, after)
	}
}

// instantsJobsHeld is what the namespace holds of runs and jobs, one string.
func instantsJobsHeld(ctx context.Context, t *testing.T, s *Stack) string {
	t.Helper()
	return fmt.Sprintf("influxdb runs=%v jobs=%v postgres runs=%v jobs=%v elasticsearch runs=%d jobs=%d repo=%d",
		influxInstants(ctx, t, s, "gh_workflow_run", ""), influxInstants(ctx, t, s, "gh_workflow_job", ""),
		pgInstants(ctx, t, s, "gh_workflow_run", ""), pgInstants(ctx, t, s, "gh_workflow_job", ""),
		asideESCount(ctx, t, s, instantsJobsNamespace+"-gh_workflow_run", ""),
		asideESCount(ctx, t, s, instantsJobsNamespace+"-gh_workflow_job", ""),
		asideESCount(ctx, t, s, instantsJobsNamespace+"-gh_repo", ""))
}
