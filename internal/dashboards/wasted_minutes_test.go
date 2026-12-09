package dashboards

import (
	"math"
	"os/exec"
	"strings"
	"testing"
)

// TestElasticsearchWeighsTheWastedShareByMinutes is ciWastedTitle, "Minutes
// spent on failed runs" until 2.9.0, in Elasticsearch, evaluated over the runs
// of two repositories. The
// 2.6.2 review found it drawing the success rate of the runs where the SQL
// stores draw the minutes the failed ones took and their share of all the
// minutes, under a description calling one the complement of the other. It is
// not: two runs of 100 and 50 seconds, one of each outcome, are half the runs
// and a third of the minutes. The table has to draw the SQL stores' columns
// with their values: a canceled run is time wasted as a failed one is, and a
// repository whose runs all succeeded wasted none, which it read as NaN once
// the merge had left its failed runs undefined. A failure that ran no job,
// which is what GitHub makes of a run nobody approved, has no duration and
// spent nothing: counted, it was a third failed run at the mean of the other
// two, 40 seconds that never ran. A run that timed out and one GitHub could not
// start, a startup_failure, did not succeed either and are wasted time.
func TestElasticsearchWeighsTheWastedShareByMinutes(t *testing.T) {
	t.Parallel()
	var docs []esDoc
	run := func(repo, conclusion string, seconds int) {
		docs = append(docs, esDoc{
			"full_name": "alice/" + repo, "repo": repo, "conclusion": conclusion,
			"success": conclusion == "success", "duration_seconds": seconds,
		})
	}
	run("site", "success", 100)
	run("site", "failure", 50)
	run("site", cancelledRun, 30)
	run("site", "timed_out", 40)
	run("site", "startup_failure", 10)
	docs = append(docs, esDoc{
		"full_name": "alice/site", "repo": "site", "conclusion": "failure", "success": false, "jobless": true,
	})
	run("docs", "success", 20)
	rows := evalESPanel(t, mustPanel(t, rendered(t, "elasticsearch"), ciWastedTitle), docs)
	want := map[string]map[string]float64{
		"site": {"Wasted": 130, "Total": 230, "Share": 130.0 / 230},
		"docs": {"Wasted": 0, "Total": 20, "Share": 0},
	}
	if len(rows) != len(want) {
		t.Fatalf("Elasticsearch draws %d rows for %d repositories: %v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		repo, _ := row["Repository"].(string)
		columns, known := want[repo]
		if !known {
			t.Errorf("a row for %q, which ran nothing: %v", repo, row)
			continue
		}
		for column, value := range columns {
			// NaN is compared as what it is: no number is within any
			// distance of it, so a distance alone would pass it.
			got, isNumber := row[column].(float64)
			if !isNumber || math.IsNaN(got) || math.Abs(got-value) > 1e-9 {
				t.Errorf("%s: %s reads %v, want %v as the SQL stores select it: %v",
					repo, column, row[column], value, row)
			}
		}
	}
}

// TestTheSQLStoresWasteTheTimeOfEveryRunThatDidNotSucceed runs ciWastedTitle
// of the InfluxDB dashboard in SQLite over one repository's runs and their
// jobs: the runner time of a failure, a cancellation and a timeout is wasted,
// a success's is not, and a startup_failure, which GitHub could not start and
// which listed no job, wasted no runner time and is in the table without any.
// Up to 2.11.0 no test of the table held a timeout or a startup failure.
func TestTheSQLStoresWasteTheTimeOfEveryRunThatDidNotSucceed(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not on PATH")
	}
	rows := `
CREATE TABLE gh_workflow_run (full_name, repo, time, run_id, conclusion);
CREATE TABLE gh_workflow_job (full_name, repo, time, run_id, workflow, job_name, duration_seconds, runner);
INSERT INTO gh_workflow_run VALUES
 ('alice/site', 'site', 1, 1, 'success'),
 ('alice/site', 'site', 2, 2, 'failure'),
 ('alice/site', 'site', 3, 3, '` + cancelledRun + `'),
 ('alice/site', 'site', 4, 4, 'timed_out'),
 ('alice/site', 'site', 5, 5, 'startup_failure');
INSERT INTO gh_workflow_job VALUES
 ('alice/site', 'site', 1, 1, 'ci.yml', 'test', 100, 'r'),
 ('alice/site', 'site', 2, 2, 'ci.yml', 'test', 50, 'r'),
 ('alice/site', 'site', 3, 3, 'ci.yml', 'test', 30, 'r'),
 ('alice/site', 'site', 4, 4, 'ci.yml', 'test', 360, 'r');
`
	sql := strings.NewReplacer("$__timeFilter(time)", "1 = 1", "${repo:singlequote}", "'site'").
		Replace(withoutCollation(everySQL(t, mustPanel(t, rendered(t, "influxdb"), ciWastedTitle))))
	cmd := exec.CommandContext(t.Context(), "sqlite3", "-batch", "-csv", ":memory:")
	cmd.Stdin = strings.NewReader(rows + `SELECT "Repository", "Wasted", "Total" FROM (` + sql + ");\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v\n%s\n%s", err, out, sql)
	}
	if got, want := strings.TrimSpace(string(out)), "site,440,540"; got != want {
		t.Errorf("the table reads %s, want %s: the timeout's 360 seconds wasted beside the failure's "+
			"and the cancellation's", got, want)
	}
}

// TestPrometheusWastesTheRunsThatDidNotSucceed evaluates the count of runs
// ciWastedTitle multiplies by their mean duration in Prometheus: a failure
// that ran a job, a cancellation, a timeout and a startup failure did not
// succeed, and a success and a failure that ran no job are not wasted runs.
func TestPrometheusWastesTheRunsThatDidNotSucceed(t *testing.T) {
	t.Parallel()
	run := func(conclusion string, jobless bool, n float64) promSample {
		labels := map[string]string{
			"__name__": "github_workflow_runs_total", "conclusion": conclusion,
			"full_name": "alice/site", "repo": "site",
		}
		if jobless {
			labels["jobless"] = "true"
		}
		return promSample{labels: labels, value: n}
	}
	series := []promSample{
		run("success", false, 5), run("failure", false, 3), run("failure", true, 7),
		run(cancelledRun, false, 2), run("timed_out", false, 4), run("startup_failure", false, 6),
	}
	targets, _ := mustPanel(t, rendered(t, "prometheus"), ciWastedTitle)["targets"].([]any)
	wasted, _ := targets[0].(map[string]any)["expr"].(string)
	// The count of the wasted runs, inside the outer sum and before the
	// product with their mean duration.
	const count = "sum by (full_name, repo) (increase("
	at := strings.Index(wasted, count)
	if at < 0 {
		t.Fatalf("no count of runs in %s", wasted)
	}
	counted, _, found := strings.Cut(wasted[at:], " * on (full_name, repo)")
	if !found {
		t.Fatalf("no product with the mean duration in %s", wasted)
	}
	counted = increaseOver.ReplaceAllString(strings.ReplaceAll(counted, `=~"$repo"`, `=~".*"`), "$1")
	if got := evalProm(t, counted, series); got != 3+2+4+6 {
		t.Errorf("%s counts %v wasted runs, want %d", counted, got, 3+2+4+6)
	}
}
