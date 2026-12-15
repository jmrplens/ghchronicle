//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// The oldest InfluxDB 3 Core the InfluxDB dashboard answers on, 3.4.0.
//
// The panels that name jobless read gh_workflow_run through a union by name
// (runsRead in internal/dashboards), so that a table holding no jobless, one
// only releases before 2.11.0 wrote to, gets the column as a NULL rather than
// the whole query refused. InfluxDB 3 Core 3.0.3, 3.1.0, 3.2.0 and 3.3.0 refuse
// such a union at planning, whatever the data ("This feature is not
// implemented: UNION ALL BY NAME not implemented"); 3.4.0 answers it (measured
// 2026-12-09). 3.4.0 also read the column user, bare, as SQL's USER and
// refused the three star panels that name it ("Invalid function 'user'"),
// until the builder quoted it (quoteReserved in internal/dashboards). The
// documentation states 3.4 as the one floor of the whole dashboard, and this
// holds the server the suite runs at that floor to it: every panel over what
// a sweep wrote there, every panel again over a sweep that writes every
// measurement and the fields the fixtures leave out, and the run panels over
// a table with jobless and one without.
//
// The second is what reaches every target. Over the suite's own sweep a panel
// of a table or a field nothing wrote answers nothing, since the binary
// creates every table at start, and a server plans no column or function of
// an empty table it is not asked to read, so a bare reserved word in one of
// those panels would never be asked about there. Before 2.12.0's review the
// same panels were refused for the table, before the planner reached either.

// floorRunsAt is where the rows below are dated, and floorFrom to floorTo the
// range the run panels are asked over: fixed, since no sweep reads them back.
var (
	floorRunsAt = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	floorFrom   = floorRunsAt.AddDate(0, -1, 0)
	floorTo     = floorRunsAt.AddDate(0, 0, 1)
)

// floorLines is what the run panels read, the runs with jobless when withJobless
// and without the column otherwise, which is a table no 2.11.0 pass wrote to.
func floorLines(withJobless bool) string {
	const (
		tags = "full_name=octocat/hello-world,owner=octocat,repo=hello-world"
		sha  = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	)
	at := floorRunsAt.UnixNano()
	run := func(id int, conclusion, jobless string, duration int) string {
		fields := fmt.Sprintf(`attempt=1i,head_branch="main",head_sha="%s",name="CI",run_id=%di,run_number=%di,`+
			`success=%t,workflow_id=1i,url="https://github.com/octocat/hello-world/actions/runs/%d"`,
			sha, id, id, conclusion == "success", id)
		if duration > 0 {
			fields += fmt.Sprintf(",duration_seconds=%di", duration)
		}
		if withJobless {
			fields += ",jobless=" + jobless
		}
		return fmt.Sprintf("gh_workflow_run,actor=octocat,conclusion=%s,event=push,%s,workflow=.github/workflows/ci.yml %s %d",
			conclusion, tags, fields, at+int64(id))
	}
	return strings.Join([]string{
		run(1, "failure", "false", 300),
		run(2, "success", "false", 200),
		run(3, "failure", "true", 0),
		fmt.Sprintf(`gh_workflow,%s,path=.github/workflows/ci.yml,state=active,workflow=CI active=true,`+
			`url="https://github.com/octocat/hello-world/actions/workflows/ci.yml" %d`, tags, at),
		fmt.Sprintf(`gh_commit,author=octocat,branch=main,%s,sha=a1b2c3d4e5f6 commits=1i,gate="FAILURE",headline="feat",`+
			`oid="%s",url="https://github.com/octocat/hello-world/commit/%s" %d`, tags, sha, sha, at),
		fmt.Sprintf(`gh_workflow_job,attempt=1,conclusion=failure,%s,job_name=build,workflow=.github/workflows/ci.yml `+
			`duration_seconds=10i,run_id=1i,url="https://github.com/octocat/hello-world/actions/runs/1/job/2" %d`, tags, at),
	}, "\n")
}

// floorQuery is a run panel's InfluxDB SQL with what Grafana substitutes in it
// substituted, over floorFrom to floorTo and the one repository.
func floorQuery(sql string) string {
	return strings.NewReplacer(
		"$__timeFilter(time)", fmt.Sprintf("time >= '%s' AND time <= '%s'",
			floorFrom.Format(time.RFC3339), floorTo.Format(time.RFC3339)),
		"$__dateBin(time)", "date_bin(INTERVAL '1 day', time)",
		"${repo:singlequote}", "'hello-world'",
		"${repo:text}", "hello-world",
	).Replace(sql)
}

// floorTargets is the SQL of every InfluxDB target that reads the runs through
// the union, by panel title and refId.
func floorTargets(t *testing.T) map[string]string {
	t.Helper()
	doc, err := dashboardDocument("influxdb")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	var walk func(panels []any)
	walk = func(panels []any) {
		for _, raw := range panels {
			panel, _ := raw.(map[string]any)
			nested, _ := panel["panels"].([]any)
			walk(nested)
			targets, _ := panel["targets"].([]any)
			for _, rawTarget := range targets {
				target, _ := rawTarget.(map[string]any)
				sql, _ := target["rawSql"].(string)
				// The runs' union alone: since 2.12.0 a union by name also
				// reads a login, a milestone's state or a version's tags in
				// either shape, over tables floorLines does not write.
				if strings.Contains(sql, "FROM gh_workflow_run UNION ALL BY NAME") {
					out[fmt.Sprintf("%v %v", panel["title"], target["refId"])] = sql
				}
			}
		}
	}
	panels, _ := doc["panels"].([]any)
	walk(panels)
	return out
}

// floorDatabase is the database the floor's sweep writes, on a server of its
// own, so the name the suite's store uses is free there, and floorEvery the one
// the sweep that writes every measurement does.
const (
	floorDatabase = influxDatabase
	floorEvery    = "floor_every"
)

// floorDatasource is a datasource over one of the floor's databases, made at
// run time rather than provisioned since nothing but this test asks it
// anything.
func floorDatasource(database string) grafana.Datasource {
	return grafana.Datasource{
		UID: "e2e-influxdb-floor-" + database, Name: "e2e-influxdb-floor-" + database, Type: "influxdb",
		URL:    "http://influxdb-floor:8181",
		JSON:   map[string]any{"version": "SQL", "dbName": database, "httpMode": "POST", "insecureGrpc": true},
		Secret: map[string]string{"token": influxToken},
	}
}

// floorFills is every field a panel reads that the sweep of every measurement
// leaves unwritten, each with the value written into it, typed as the
// collector types it, since a column of another type plans differently. The
// fixtures' urls are the url entries of dashboardMissing; gh_key.never_used is
// written only for a key never used and days_to_expiry only for one that
// expires, and the fixture's two keys were used and expire never.
var floorFills = map[string]any{
	"gh_commit.url":         "https://github.com/octocat/hello-world/commit/a1b2c3d4e5f6",
	"gh_environment.url":    "https://github.com/octocat/hello-world/deployments",
	"gh_gist.url":           "https://gist.github.com/octocat/1",
	"gh_label.url":          "https://github.com/octocat/hello-world/labels/bug",
	"gh_milestone.url":      "https://github.com/octocat/hello-world/milestone/1",
	"gh_package.url":        "https://github.com/octocat/hello-world/pkgs/container/hello-world",
	"gh_release_asset.url":  "https://github.com/octocat/hello-world/releases/download/v1.0.0/hello.tar.gz",
	"gh_workflow.url":       "https://github.com/octocat/hello-world/actions/workflows/ci.yml",
	"gh_workflow_run.url":   "https://github.com/octocat/hello-world/actions/runs/1000163135",
	"gh_key.never_used":     1,
	"gh_key.days_to_expiry": 90,

	"gh_code_scanning_alert_item.seconds_to_resolve": 3600,
}

// TestTheInfluxDBDashboardAnswersOnTheOldestInfluxDBItNames: every InfluxDB
// target of the generated dashboard answers on 3.4.0 over what the suite's
// sweep writes there, asked through Grafana the way the suite asks its own
// store, and over a database holding every table and column the dashboard
// reads, and every target that reads the runs through the union by name
// answers over a table that holds jobless and over one that does not.
func TestTheInfluxDBDashboardAnswersOnTheOldestInfluxDBItNames(t *testing.T) {
	s := Start(t)
	floor := *s
	floor.InfluxURL = s.InfluxFloorURL
	t.Run("every panel over the suite's sweep", func(t *testing.T) {
		floorEveryPanel(t, s, &floor)
	})
	t.Run("every panel over every table and column it reads", func(t *testing.T) {
		floorEveryColumn(t, s, &floor)
	})
	t.Run("the run panels over a table with jobless and one without", func(t *testing.T) {
		floorRunPanels(t, &floor)
	})
}

// floorEveryPanel loads the floor with a sweep of its own and asks it every
// panel of the InfluxDB dashboard through a datasource over it. A refusal is
// let through only for a panel of dashboardMissing, and only on the terms the
// suite's own store is held to: what it names, the sweep never wrote, and the
// refusal names it.
func floorEveryPanel(t *testing.T, s, floor *Stack) {
	t.Helper()
	ctx := t.Context()
	sweep, err := sqlStoresSweepInto(ctx, t, floor, "floor", floorDatabase, suiteNow())
	if err != nil {
		t.Fatalf("the sweep into InfluxDB %s: %v", floor.InfluxURL, err)
	}
	points := sqlStoresPoints(t, sweep)
	floorHoldsTheSweep(ctx, t, floor, floorDatabase, points)
	inWindow, written := dashboardOracle(points, time.Now().Add(-dashboardWindow))
	for _, r := range floorAsk(t, s, floorDatabase, points) {
		if r.Err == "" {
			continue
		}
		missing, listed := dashboardMissing["influxdb"][r.Panel.Index]
		if !listed {
			t.Errorf("panel %d %q was refused by InfluxDB 3.4.0: %s",
				r.Panel.Index, r.Panel.Title, grafana.Trim(r.Err, 400))
			continue
		}
		if why := unwrittenExcuse(written, inWindow, missing, r.Err); why != "" {
			t.Errorf("panel %d %q is excused on InfluxDB 3.4.0 as %q, but %s",
				r.Panel.Index, r.Panel.Title, missing, why)
		}
	}
}

// floorEveryColumn loads a second database of the floor with a sweep of the
// fake that answers every measurement (fakegh.EveryMeasurement) and every
// family, and writes into it each field that sweep still leaves out
// (floorFills), onto a row the sweep wrote, so that no panel is refused for
// something absent and every target is planned whole at 3.4.0. Nothing is
// excused here.
func floorEveryColumn(t *testing.T, s, floor *Stack) {
	t.Helper()
	ctx := t.Context()
	families := slices.Concat(sqlStoresFamilies, slices.Sorted(maps.Keys(fakegh.NotCollected)))
	gh := newSuiteGitHub(t, fakegh.EveryMeasurement(t, sqlStoresFixtures)...)
	sweep, err := sqlStoresSweepOf(ctx, t, floor, "floor-every", floorEvery, gh, suiteNow(), families)
	if err != nil {
		t.Fatalf("the sweep of every measurement into InfluxDB %s: %v", floor.InfluxURL, err)
	}
	points := sqlStoresPoints(t, sweep)
	floorHoldsTheSweep(ctx, t, floor, floorEvery, points)
	lines := floorFillLines(t, points)
	if len(lines) > 0 {
		status, body, writeErr := influxWriteLine(ctx, floor, floorEvery, strings.Join(lines, "\n"))
		if writeErr != nil || status != 204 {
			t.Fatalf("writing the fields the sweep left out answered %d %s: %v", status, body, writeErr)
		}
	}
	floorHoldsTheMissing(ctx, t, floor)
	for _, r := range floorAsk(t, s, floorEvery, points) {
		if r.Err != "" {
			t.Errorf("panel %d %q was refused by InfluxDB 3.4.0 over every table and column it reads: %s",
				r.Panel.Index, r.Panel.Title, grafana.Trim(r.Err, 400))
		}
	}
}

// floorFillLines is a line per entry of floorFills: the field alone, on the
// tags and the instant of a row of its measurement the sweep wrote, which
// merges into that row. It fails on what dashboardMissing names that would
// stay absent, a table the sweep did not write or a field neither it nor
// floorFills does, since nothing would then plan the panels that read it, and
// on an entry of floorFills the sweep does write, which is one to take out.
func floorFillLines(t *testing.T, points []sqlStoresPoint) []string {
	t.Helper()
	_, written := dashboardOracle(points, time.Time{})
	for _, id := range floorMissing() {
		measurement, field, hasField := strings.Cut(id, ".")
		_, filled := floorFills[id]
		switch {
		case written[measurement] == nil:
			t.Errorf("the sweep of every measurement wrote no %s, so the panels that read it are never "+
				"planned at 3.4.0", measurement)
		case hasField && !written[measurement][field] && !filled:
			t.Errorf("%s is written by neither the sweep of every measurement nor floorFills", id)
		}
	}
	var lines []string
	for _, id := range slices.Sorted(maps.Keys(floorFills)) {
		measurement, field, _ := strings.Cut(id, ".")
		if written[measurement][field] {
			t.Errorf("floorFills writes %s, which the sweep of every measurement writes: take it out", id)
			continue
		}
		i := slices.IndexFunc(points, func(p sqlStoresPoint) bool { return p.Measurement == measurement })
		if i < 0 {
			t.Errorf("floorFills writes %s, and the sweep of every measurement wrote no row of it", id)
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, points[i].Time)
		if err != nil {
			t.Fatalf("a %s of the sweep is dated %q: %v", measurement, points[i].Time, err)
		}
		lines = append(lines, sink.LineProtocol(sink.Point{
			Measurement: measurement, Tags: points[i].Tags, Fields: map[string]any{field: floorFills[id]}, Time: at,
		}))
	}
	return lines
}

// floorMissing is every identifier dashboardMissing names for InfluxDB, once.
func floorMissing() []string {
	var out []string
	for _, missing := range dashboardMissing["influxdb"] {
		for id := range strings.FieldsSeq(missing) {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

// floorHoldsTheMissing fails unless the floor's database of every measurement
// holds each table and column dashboardMissing names and floorFills writes,
// asked of the server rather than assumed from what was sent: a column it
// never took would leave its panels refused for its absence, which is not the
// question here.
func floorHoldsTheMissing(ctx context.Context, t *testing.T, floor *Stack) {
	t.Helper()
	rows, err := influxSQL(ctx, floor, floorEvery,
		"SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = 'iox'")
	if err != nil {
		t.Fatalf("the floor's columns: %v", err)
	}
	held := map[string]bool{}
	for _, row := range rows {
		table, _ := row["table_name"].(string)
		column, _ := row["column_name"].(string)
		held[table], held[table+"."+column] = true, true
	}
	for _, id := range slices.Concat(floorMissing(), slices.Sorted(maps.Keys(floorFills))) {
		if !held[id] {
			t.Errorf("InfluxDB 3.4.0 holds no %s in %s", id, floorEvery)
		}
	}
}

// floorAsk asks every panel of the InfluxDB dashboard of a database of the
// floor through a datasource over it, with the repositories of the points
// that loaded it.
func floorAsk(t *testing.T, s *Stack, database string, points []sqlStoresPoint) []grafana.Result {
	t.Helper()
	ctx := t.Context()
	client := grafana.Client{URL: s.GrafanaURL, Token: s.GrafanaToken}
	ds := floorDatasource(database)
	if _, err := client.EnsureDatasource(ctx, ds, time.Minute); err != nil {
		t.Fatalf("the datasource over the floor's %s: %v", database, err)
	}
	t.Cleanup(func() {
		_ = client.Delete(context.WithoutCancel(ctx), grafana.DatasourcePath(ds.UID), time.Minute)
	})
	doc, err := dashboardDocument("influxdb")
	if err != nil {
		t.Fatal(err)
	}
	store := dashboardStore{"influxdb", ds.UID, "influxdb"}
	results := client.CheckPanels(ctx, dashboardRange, "now", grafana.Panels(doc["panels"]),
		dashboardVars(doc, store, dashboardRepos(points)), grafana.Options{
			Timeout:       120 * time.Second,
			Workers:       dashboardWorkers(store.name),
			IntervalMs:    dashboardInterval,
			MaxDataPoints: dashboardMaxDataPoints,
		})
	targets := 0
	for _, r := range results {
		targets += len(r.Panel.Targets)
	}
	// A floor rather than the count, 179 when this was written, so that a
	// dashboard read short of its panels fails here rather than passing over
	// nothing.
	if targets < 170 {
		t.Errorf("%d InfluxDB targets were asked, want the dashboard's 179 or about", targets)
	}
	return results
}

// floorRunPanels asks every target that reads the runs through the union by
// name over a table that holds jobless and over one that does not.
func floorRunPanels(t *testing.T, floor *Stack) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	targets := floorTargets(t)
	// Runs in range B, C and D, Runs by outcome over time, Run duration over
	// time, Workflows, Workflows that keep failing, Commits behind a red
	// branch.
	if len(targets) < 8 {
		t.Fatalf("%d targets read the runs through the union, want the 8 run panels' at least: %v", len(targets), targets)
	}
	for _, db := range []struct {
		name    string
		jobless bool
	}{{"floor_jobless", true}, {"floor_before", false}} {
		status, body, err := influxWriteLine(ctx, floor, db.name, floorLines(db.jobless))
		if err != nil || status != 204 {
			t.Fatalf("%s: writing the runs answered %d %s: %v", db.name, status, body, err)
		}
		if _, err = influxAwaitRow(ctx, floor, db.name, "SELECT * FROM gh_workflow_run"); err != nil {
			t.Fatalf("%s: %v", db.name, err)
		}
		for name, sql := range targets {
			if _, queryErr := influxSQL(ctx, floor, db.name, floorQuery(sql)); queryErr != nil {
				t.Errorf("%s, %s: %v", db.name, name, queryErr)
			}
		}
	}
}

// floorHoldsTheSweep fails unless the floor holds a table for every
// measurement the sweep emitted to InfluxDB: a sink exits zero when the store refused it,
// and a panel over a table the floor never took would be excused as one the
// fixtures never write.
func floorHoldsTheSweep(ctx context.Context, t *testing.T, floor *Stack, database string, points []sqlStoresPoint) {
	t.Helper()
	rows, err := influxSQL(ctx, floor, database,
		"SELECT table_name FROM information_schema.tables WHERE table_schema = 'iox'")
	if err != nil {
		t.Fatalf("the floor's tables: %v", err)
	}
	held := map[string]bool{}
	for _, row := range rows {
		name, _ := row["table_name"].(string)
		held[name] = true
	}
	var lacking []string
	for _, p := range points {
		// gh_job_log is excluded from the InfluxDB sink by default, as
		// TestInfluxDBTypedEveryColumnTheWayTheSinkMeantIt says: no table of
		// it is owed.
		if p.Measurement == "gh_job_log" {
			continue
		}
		if !held[p.Measurement] && !slices.Contains(lacking, p.Measurement) {
			lacking = append(lacking, p.Measurement)
		}
	}
	if len(lacking) > 0 {
		t.Fatalf("InfluxDB 3.4.0 holds no table of %d measurements the sweep wrote: %v", len(lacking), lacking)
	}
}
