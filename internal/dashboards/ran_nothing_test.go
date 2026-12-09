package dashboards

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// A run nobody approved: GitHub expires it after 30 days of waiting and
// concludes it failure, having run nothing, and before 2.11.0 the dashboards
// counted it a failure lasting 30 days. These tests hold every store to
// counting a failure that ran no job as undecided, beside the runs of
// decidedNothing, and to counting a failure that ran a job, or one an earlier
// release wrote with no jobless, as the failure it is.

// ranNothingRows is a store of five runs in the columns the SQL tiles read:
// a success, a failure that ran a job, a failure GitHub concluded without one,
// which an earlier release wrote lasting its whole wait and a backfill of
// 2.11.0 rewrote saying it ran nothing, a store that merges the fields of a
// row keeping the duration, a failure an earlier release wrote with no
// jobless column value, a startup_failure, a run that timed out, and the two
// conclusions GitHub fails no run by, neutral and stale.
const ranNothingRows = `
CREATE TABLE gh_workflow_run (repo, time, conclusion, jobless, duration_seconds);
INSERT INTO gh_workflow_run VALUES
 ('site', 1, 'success', 0, 60),
 ('site', 2, 'failure', 0, 60),
 ('site', 3, 'failure', 1, 2592008),
 ('site', 4, 'failure', NULL, 60),
 ('site', 5, 'startup_failure', 0, 60),
 ('site', 6, 'timed_out', 0, 60),
 ('site', 7, 'neutral', 0, 60),
 ('site', 8, 'stale', 0, 60);
`

// TestTheSQLTilesCountAFailureThatRanNothingAsUndecided runs the success rate
// and the undecided count of the InfluxDB dashboard over those rows in
// SQLite: four failures decided against one success, the startup_failure
// being its workflow file's failure whatever it listed and the timeout a
// failure as GitHub shows it, and the failure that ran nothing, the neutral
// run and the stale one undecided.
func TestTheSQLTilesCountAFailureThatRanNothingAsUndecided(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not on PATH")
	}
	p := mustPanel(t, rendered(t, "influxdb"), ciStats)
	targets, _ := p["targets"].([]any)
	byName := map[string]string{}
	for _, raw := range targets {
		target, _ := raw.(map[string]any)
		sql, _ := target["rawSql"].(string)
		for _, name := range []string{ciSuccessRate, ciUndecidedRuns, ciRunTime} {
			if strings.Contains(sql, `"`+name+`"`) || strings.Contains(sql, "'"+name+"'") {
				byName[name] = sql
			}
		}
	}
	// SQLite has no median, and a mean of the rows it keeps says as well
	// which rows those are: the 30 days of the run that ran nothing are not
	// among them.
	for name, want := range map[string]string{ciSuccessRate: "20.0", ciUndecidedRuns: "3", ciRunTime: "60.0"} {
		sql, found := byName[name]
		if !found {
			t.Fatalf("no query of %s among %v", name, byName)
		}
		// SQLite has no union by name, and the fixture's table has the column.
		sql = strings.NewReplacer("$__timeFilter(time)", "1 = 1", "${repo:singlequote}", "'site'",
			"median(", "avg(", "AS DOUBLE", "AS REAL", runsRead, ciRun).Replace(withoutCollation(sql))
		cmd := exec.CommandContext(t.Context(), "sqlite3", "-batch", "-csv", ":memory:")
		cmd.Stdin = strings.NewReader(ranNothingRows + `SELECT "` + name + `" FROM (` + sql + ");\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: sqlite3: %v\n%s\n%s", name, err, out, sql)
		}
		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, want) {
			t.Errorf("%s reads %s, want %s", name, got, want)
		}
	}
}

// increaseOver is an increase over the range, which the evaluator reads as
// the counter's value.
var increaseOver = regexp.MustCompile(`increase\(([a-z_]+\{[^}]*\})\[\$__range\]\)`)

// TestThePrometheusTilesCountAFailureThatRanNothingAsUndecided evaluates the
// undecided count and the success rate's denominator over the series the
// exporter serves for the same runs: the jobless label only where it is true.
// A startup_failure is a failure whatever that label says: the collector never
// sets it there, and a series that carried it would still be a failure. A
// neutral run and a stale one are undecided.
func TestThePrometheusTilesCountAFailureThatRanNothingAsUndecided(t *testing.T) {
	t.Parallel()
	run := func(conclusion string, jobless bool, n float64) promSample {
		labels := map[string]string{"__name__": "github_workflow_runs_total", "conclusion": conclusion, "repo": "site"}
		if jobless {
			labels["jobless"] = "true"
		}
		return promSample{labels: labels, value: n}
	}
	series := []promSample{
		run("success", false, 5), run("failure", false, 3), run("failure", true, 7),
		run(cancelledRun, false, 2), run(cancelledRun, true, 1), run("startup_failure", true, 4),
		run("timed_out", false, 6), run("neutral", false, 8), run("stale", false, 9),
	}
	raw := asJSON(t, mustPanel(t, rendered(t, "prometheus"), ciStats)["targets"])
	exprs := map[string]string{}
	for _, m := range regexp.MustCompile(`"expr":"((?:[^"\\]|\\.)*)"`).FindAllStringSubmatch(raw, -1) {
		expr := strings.NewReplacer(`\"`, `"`, `\u003e`, ">").Replace(m[1])
		expr = increaseOver.ReplaceAllString(strings.ReplaceAll(expr, `=~"$repo"`, `=~".*"`), "$1")
		switch {
		case strings.Contains(expr, "skipped"):
			exprs[ciUndecidedRuns] = expr
		case strings.Contains(expr, `conclusion="success"`):
			// The denominator, between the division and its guard.
			_, after, _ := strings.Cut(expr, " / (")
			denominator, _, _ := strings.Cut(after, " > 0)")
			exprs[ciSuccessRate] = denominator
		}
	}
	for name, want := range map[string]float64{ciUndecidedRuns: 2 + 1 + 7 + 8 + 9, ciSuccessRate: 5 + 3 + 4 + 6} {
		expr, found := exprs[name]
		if !found {
			t.Fatalf("no query of %s in %s", name, raw)
		}
		if got := evalProm(t, expr, series); got != want {
			t.Errorf("%s: %s = %v, want %v", name, expr, got, want)
		}
	}
}

// TestEveryStoreDrawsTheRunsThatRanNothingApart: "Runs by outcome over time"
// draws a failure that ran no job as a series of its own, colored as one, and
// takes it out of failure, in each store's own words.
func TestEveryStoreDrawsTheRunsThatRanNothingApart(t *testing.T) {
	t.Parallel()
	for store, want := range map[string][]string{
		"influxdb": {"CASE WHEN " + ranNothing("") + " THEN '" + ranNothingSeries + "' ELSE conclusion END AS "},
		"postgres": {"CASE WHEN " + pgRunsRead(ranNothing("")) + " THEN '" + ranNothingSeries + "' ELSE conclusion END AS "},
		"prometheus": {
			`conclusion!="failure"`, promRanSome,
			`label_replace(sum(increase(github_workflow_runs_total{` + promRanNothing,
		},
		"graphite":      {"scale(isNonNull(" + grRanNothing + "), -1)", `"` + ranNothingSeries + `")`},
		"elasticsearch": {"NOT " + esRanNothing, esRanNothing},
	} {
		p := mustPanel(t, rendered(t, store), "Runs by outcome over time")
		text := withoutCollation(strings.NewReplacer(`\"`, `"`, `\u003e`, ">", `\u003c`, "<").Replace(asJSON(t, p["targets"])))
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: the chart lacks %s:\n%s", store, w, text)
			}
		}
		if overrides := asJSON(t, p["fieldConfig"]); !strings.Contains(overrides, ranNothingSeries) {
			t.Errorf("%s: %q has no color of its own", store, ranNothingSeries)
		}
	}
}

// TestNoDurationOfARunThatRanNothingIsRead: a failure that ran nothing has no
// duration since 2.11.0, and one an earlier release wrote keeps that of its
// whole wait in InfluxDB and PostgreSQL once a backfill rewrites it, those
// two merging a later write's fields into the row. Every duration of a run
// the two SQL dashboards read leaves it out, and still counts the run.
func TestNoDurationOfARunThatRanNothingIsRead(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"influxdb", "postgres"} {
		d := rendered(t, store)
		for title, want := range map[string]string{
			"Run duration over time": "AND NOT " + ranNothing(""),
			"Workflows":              "CASE WHEN NOT " + ranNothing("r.") + " THEN duration_seconds END",
		} {
			if store == "postgres" {
				want = pgRunsRead(want)
			}
			text := withoutCollation(strings.NewReplacer(`\"`, `"`, `\u003e`, ">", `\u003c`, "<").Replace(asJSON(t, mustPanel(t, d, title)["targets"])))
			if !strings.Contains(text, want) {
				t.Errorf("%s: %q reads the duration of a run that ran nothing:\n%s", store, title, text)
			}
		}
	}
}

// TestEveryQueryThatNamesJoblessReadsItWhereTheTableMayLackIt: a table holds
// jobless only once 2.11.0 has written a run to it, and InfluxDB 3 and
// PostgreSQL refuse a whole query that names a column the table lacks. The
// containerised suite drew "Runs in range" over a store of earlier rows, as
// production is between -migrate -yes and the first actions pass after the
// upgrade, and InfluxDB answered "No field named jobless". So in InfluxDB every
// query naming it reads the runs through runsRead and never the table bare,
// and in PostgreSQL it is named only inside to_jsonb of a row.
func TestEveryQueryThatNamesJoblessReadsItWhereTheTableMayLackIt(t *testing.T) {
	t.Parallel()
	bare := regexp.MustCompile(`\b` + ciRun + `\b`)
	named := 0
	for _, store := range []string{"influxdb", "postgres"} {
		for title, p := range rendered(t, store) {
			targets, _ := p["targets"].([]any)
			for _, raw := range targets {
				target, _ := raw.(map[string]any)
				sql, _ := target["rawSql"].(string)
				if !strings.Contains(sql, "jobless") {
					continue
				}
				named++
				var rest string
				switch store {
				case "influxdb":
					// The alias a query gives runsRead is the table's name.
					rest = strings.ReplaceAll(strings.ReplaceAll(sql, runsRead+" AS "+ciRun, ""), runsRead, "")
					if bare.MatchString(rest) {
						t.Errorf("%s: %q names jobless and reads %s itself, which may lack it:\n%s", store, title, ciRun, sql)
					}
					rest = strings.ReplaceAll(rest, "jobless IS TRUE", "")
				case "postgres":
					rest = regexp.MustCompile(`to_jsonb\(\w+\) ->> 'jobless'`).ReplaceAllString(sql, "")
				}
				if strings.Contains(rest, "jobless") {
					t.Errorf("%s: %q names jobless where a table without it refuses the query:\n%s", store, title, sql)
				}
			}
		}
	}
	// Five panels in each SQL store, the stat group's two queries among them.
	if named < 12 {
		t.Errorf("only %d queries name jobless: the panels that leave runs that ran nothing out have moved", named)
	}
}
