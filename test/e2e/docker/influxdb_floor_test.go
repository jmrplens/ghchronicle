//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The oldest InfluxDB 3 Core the dashboard's run panels answer on.
//
// The panels that name jobless read gh_workflow_run through a union by name
// (runsRead in internal/dashboards), so that a table holding no jobless, one
// only releases before 2.11.0 wrote to, gets the column as a NULL rather than
// the whole query refused. InfluxDB 3 Core 3.0.3, 3.1.0, 3.2.0 and 3.3.0 refuse
// such a union at planning, whatever the data ("This feature is not
// implemented: UNION ALL BY NAME not implemented"); 3.4.0 answers it (measured
// 2026-12-09). The documentation states 3.4 as what those panels need, and
// this holds the server the suite runs at that floor to it.

// floorRunsAt is where the rows below are dated, and floorRange the range the
// panels are asked over: fixed, since nothing here is read back by a sweep.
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

// floorQuery is a panel's InfluxDB SQL with what Grafana substitutes in it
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
				if strings.Contains(sql, "UNION ALL BY NAME") {
					out[fmt.Sprintf("%v %v", panel["title"], target["refId"])] = sql
				}
			}
		}
	}
	panels, _ := doc["panels"].([]any)
	walk(panels)
	return out
}

// TestTheRunPanelsAnswerOnTheOldestInfluxDBTheyNeed: every InfluxDB target
// that reads the runs through the union by name answers on 3.4.0, over a
// table that holds jobless and over one that does not.
func TestTheRunPanelsAnswerOnTheOldestInfluxDBTheyNeed(t *testing.T) {
	s := Start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	floor := *s
	floor.InfluxURL = s.InfluxFloorURL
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
		status, body, err := influxWriteLine(ctx, &floor, db.name, floorLines(db.jobless))
		if err != nil || status != 204 {
			t.Fatalf("%s: writing the runs answered %d %s: %v", db.name, status, body, err)
		}
		if _, err = influxAwaitRow(ctx, &floor, db.name, "SELECT * FROM gh_workflow_run"); err != nil {
			t.Fatalf("%s: %v", db.name, err)
		}
		for name, sql := range targets {
			if _, queryErr := influxSQL(ctx, &floor, db.name, floorQuery(sql)); queryErr != nil {
				t.Errorf("%s, %s: %v", db.name, name, queryErr)
			}
		}
	}
}
