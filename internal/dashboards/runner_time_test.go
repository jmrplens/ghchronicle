package dashboards

import (
	"strings"
	"testing"
)

// TestTheWastedTimeIsRunnerTimeWhereTheJobsCanBeJoined is what the 2.9.0
// review found in ciWastedTitle, then "Minutes spent on failed runs": it
// added up each run's duration_seconds, the time from its start to its end,
// so a run of twenty parallel jobs counted once, and over thirty days on
// 2026-12-08 it read 34,568 minutes for a repository GitHub billed 230,613
// for. The two SQL stores now add up the runner time of each run's jobs, and
// every store says which of the two times it draws.
//
// The parts of the join are each a measured mistake the first version of it
// would have made: skipped jobs carry negative durations, a canceled job that
// never got a runner carries the time it waited for one, and a re-run lists
// the jobs that had already passed again. The runner, not the steps, is what
// tells a job that ran from one that did not, since GitHub stops serving the
// steps of old runs.
func TestTheWastedTimeIsRunnerTimeWhereTheJobsCanBeJoined(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"influxdb", "postgres"} {
		p := mustPanel(t, rendered(t, store), ciWastedTitle)
		sql := everySQL(t, p)
		for _, part := range []string{
			// The run's final conclusion: its newest row.
			"ROW_NUMBER() OVER (PARTITION BY full_name, run_id ORDER BY time DESC) AS rn",
			"WHERE r.rn = 1",
			"ON j.full_name = r.full_name AND j.run_id = r.run_id",
			// A job no runner took spent no runner's time.
			"COALESCE(runner, '') <> ''",
			// A copy of a job that had passed is one row.
			"SELECT DISTINCT full_name, run_id, workflow, job_name, time,",
			"CASE WHEN duration_seconds > 0 THEN duration_seconds ELSE 0 END",
		} {
			if !strings.Contains(sql, part) {
				t.Errorf("%s: %s lacks %q:\n%s", store, ciWastedTitle, part, sql)
			}
		}
		if strings.Contains(sql, "steps") {
			t.Errorf("%s: %s tells a job that ran by its steps, which GitHub stops serving for "+
				"old runs:\n%s", store, ciWastedTitle, sql)
		}
		if desc, _ := p["description"].(string); !strings.Contains(desc, "runner time") ||
			strings.Contains(desc, ciElapsedHere) {
			t.Errorf("%s: %s does not say it draws runner time: %q", store, ciWastedTitle, desc)
		}
	}
	for _, store := range []string{"prometheus", "graphite", "elasticsearch"} {
		desc, _ := mustPanel(t, rendered(t, store), ciWastedTitle)["description"].(string)
		if !strings.Contains(desc, ciElapsedHere) {
			t.Errorf("%s: %s does not say it draws the elapsed time of each run: %q",
				store, ciWastedTitle, desc)
		}
	}
	for _, store := range AllStores() {
		desc, _ := mustPanel(t, rendered(t, store.Name), ciWastedTitle)["description"].(string)
		if !strings.Contains(desc, "A canceled run is wasted time too") {
			t.Errorf("%s: %s does not say a canceled run counts as wasted: %q", store.Name, ciWastedTitle, desc)
		}
	}
}

// TestJobsThatPassedOnAReRunAreOrderedByAttempt holds the table of jobs that
// failed and then passed to what its review measured: the success has to come
// in a later attempt than the failure (a run holding both let in one of 125
// where the job had passed first), the attempts are compared as numbers
// rather than as the text a tag is, only failure and success decide, and the
// link is the url of a failed attempt, read by a join and not by a window,
// which InfluxDB 3 Core refused for memory at 180 days. Elasticsearch keeps
// the run and the attempt but cannot carry the comparison from a run's bucket
// up to the job, Graphite has the run only as a value it cannot group by, the
// exporter keeps neither, and the three draw a note.
func TestJobsThatPassedOnAReRunAreOrderedByAttempt(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"influxdb", "postgres"} {
		sql := everySQL(t, mustPanel(t, rendered(t, store), ciRerunTitle))
		for _, part := range []string{
			"MIN(CASE WHEN conclusion = 'failure' THEN CAST(attempt AS BIGINT) END)" +
				" < MAX(CASE WHEN conclusion = 'success' THEN CAST(attempt AS BIGINT) END)",
			"conclusion IN ('failure', 'success')",
			"GROUP BY full_name, repo, workflow, job_name, run_id",
			"MAX(CASE WHEN passed = 1 THEN run_id END) AS newest",
			"AND conclusion = 'failure' GROUP BY full_name, workflow, job_name, run_id) f",
			"f.run_id = a.newest",
			`100.0 * a.passed / a.runs AS "Share"`,
		} {
			if !strings.Contains(sql, part) {
				t.Errorf("%s: %s lacks %q:\n%s", store, ciRerunTitle, part, sql)
			}
		}
		if strings.Contains(sql, " OVER (") {
			t.Errorf("%s: %s sorts with a window, which InfluxDB 3 Core refused for memory:\n%s", store, ciRerunTitle, sql)
		}
	}
	for _, store := range []string{"prometheus", "graphite", "elasticsearch"} {
		p := mustPanel(t, rendered(t, store), ciRerunTitle)
		if p["type"] != "text" {
			t.Errorf("%s: %s is a %v, and this store cannot pair a job's attempts", store, ciRerunTitle, p["type"])
		}
	}
}
