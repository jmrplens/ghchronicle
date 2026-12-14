package dashboards

import (
	"os/exec"
	"strings"
	"testing"
)

// idleInRange is the title of the table of workflows with no run, in all five
// dashboards. It names the range because the list follows it.
const idleInRange = "Workflows idle in the range"

// redBranch is the table these tests hold.
const redBranch = "Commits behind a red branch"

// TestRedBranchReadsTheRunsThatFailed holds both SQL stores to what the table
// promises. It counted every conclusion but success, and GitHub marks a commit
// FAILURE when a check was only canceled, so on 2026-12-02 no run had failed in
// 12 of the 25 rows it showed; and it took the url and the number by two
// maximums, which can name two different runs.
func TestRedBranchReadsTheRunsThatFailed(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"influxdb", "postgres"} {
		sql := withoutCollation(sqlOf(t, mustPanel(t, rendered(t, store), redBranch)))
		jobless := "r.jobless IS TRUE"
		if store == "postgres" {
			jobless = "(to_jsonb(r) ->> 'jobless')::boolean IS TRUE"
		}
		for _, want := range []string{
			"CASE WHEN r.conclusion IN ('success', '" + strings.Join(decidedNothing, "', '") + "')" +
				" OR (r.conclusion = 'failure' AND " + jobless + ")",
			"THEN r.conclusion = '" + cancelledRun + "' AND j.run_id IS NOT NULL ELSE true END",
			"FROM gh_workflow_job WHERE $__timeFilter(time)",
			"j.full_name = r.full_name AND j.run_id = r.run_id",
			"ROW_NUMBER() OVER (PARTITION BY r.full_name, r.run_id ORDER BY",
			"ROW_NUMBER() OVER (PARTITION BY full_name, head_sha ORDER BY",
			"r.rn = 1",
		} {
			if !strings.Contains(sql, want) {
				t.Errorf("%s: %s lacks %s:\n%s", store, redBranch, want, sql)
			}
		}
		// A run that ends neutral is counted too, and one stored while it
		// waited for approval, which ran nothing, is not, so the description
		// says what is and is not a failure.
		desc, _ := mustPanel(t, rendered(t, store), redBranch)["description"].(string)
		if !strings.Contains(desc, "any conclusion but success, canceled, skipped or waiting for approval, "+
			"and not as a failure that ran no job") {
			t.Errorf("%s: the description does not say which runs count as failed: %q", store, desc)
		}
		// InfluxDB 3 Enterprise answers an inequality of the conclusion ORed
		// with an equality of it as the equality alone, which kept the
		// canceled runs and dropped every failure (see failedRunsPerCommit).
		if strings.Contains(sql, "NOT IN ('success'") {
			t.Errorf("%s: %s filters the runs with NOT IN and an OR, which InfluxDB 3 "+
				"Enterprise answers with the canceled runs alone:\n%s", store, redBranch, sql)
		}
		if strings.Contains(sql, "MAX(") {
			t.Errorf("%s: the run's url and number are taken apart from each other:\n%s", store, sql)
		}
	}
}

// redBranchRows is a store of one repository and of a fork that holds a commit
// of the same hash, in the columns the panel reads. Every commit came out
// FAILURE, as GitHub says of a canceled check too, and its message is its hash.
// The repository's first four commits are rows 2.11.0 wrote in a store not yet
// reshaped, whose author is the tag author alone, bob's; the rest are alice's,
// in the field.
const redBranchRows = `
CREATE TABLE gh_commit (full_name, repo, commit_author, author, time, oid, headline, url, gate);
CREATE TABLE gh_workflow_run (full_name, repo, time, conclusion, run_id, run_number, head_sha, url, jobless);
CREATE TABLE gh_workflow_job (full_name, repo, time, conclusion, run_id);
INSERT INTO gh_commit VALUES
 ('alice/site', 'site', NULL, 'bob', 1, 'undecided', 'undecided', '', 'FAILURE'),
 ('alice/site', 'site', NULL, 'bob', 2, 'halfway', 'halfway', '', 'FAILURE'),
 ('alice/site', 'site', NULL, 'bob', 3, 'two', 'two', '', 'FAILURE'),
 ('alice/site', 'site', NULL, 'bob', 4, 'timeout', 'timeout', '', 'FAILURE'),
 ('alice/site', 'site', 'alice', NULL, 5, 'green', 'green', '', 'SUCCESS'),
 ('acme/site', 'site', 'alice', NULL, 6, 'two', 'two', '', 'FAILURE'),
 ('alice/site', 'site', 'alice', NULL, 7, 'rerun', 'rerun', '', 'FAILURE'),
 ('alice/site', 'site', 'alice', NULL, 8, 'slow', 'slow', '', 'FAILURE'),
 ('alice/site', 'site', 'alice', NULL, 9, 'unapproved', 'unapproved', '', 'FAILURE'),
 ('alice/site', 'site', 'alice', NULL, 10, 'unread', 'unread', '', 'FAILURE');
INSERT INTO gh_workflow_run VALUES
 -- a fork's pull request nobody approved, which GitHub failed without
 -- running a job: no run failed
 ('alice/site', 'site', 9, 'failure', 91, 91, 'unapproved', 'run/91', 1),
 -- a workflow file GitHub could not start, which ran no job and failed
 ('alice/site', 'site', 10, 'startup_failure', 92, 92, 'unread', 'run/92', 0),
 -- canceled with nothing failed in it, skipped, stored while it waited for
 -- approval, and concluded neutral or stale, which GitHub fails neither of:
 -- no run failed
 ('alice/site', 'site', 1, 'CANCELED', 11, 11, 'undecided', 'run/11', NULL),
 ('alice/site', 'site', 1, 'skipped', 12, 12, 'undecided', 'run/12', NULL),
 ('alice/site', 'site', 1, 'action_required', 13, 13, 'undecided', 'run/13', NULL),
 ('alice/site', 'site', 1, 'neutral', 14, 14, 'undecided', 'run/14', NULL),
 ('alice/site', 'site', 1, 'stale', 15, 15, 'undecided', 'run/15', NULL),
 -- canceled once one of its jobs had failed, beside one that was only canceled
 ('alice/site', 'site', 2, 'CANCELED', 21, 21, 'halfway', 'run/21', NULL),
 ('alice/site', 'site', 3, 'CANCELED', 22, 22, 'halfway', 'run/22', NULL),
 -- two failed runs: the older has the greater url and the smaller number,
 -- and the newest of all the commit's runs passed
 ('alice/site', 'site', 3, 'failure', 99, 5, 'two', 'run/99', NULL),
 ('alice/site', 'site', 4, 'failure', 100, 6, 'two', 'run/100', NULL),
 ('alice/site', 'site', 5, 'success', 101, 7, 'two', 'run/101', NULL),
 ('alice/site', 'site', 4, 'timed_out', 41, 41, 'timeout', 'run/41', NULL),
 ('alice/site', 'site', 5, 'failure', 51, 51, 'green', 'run/51', NULL),
 -- the fork's own run of the commit both hold
 ('acme/site', 'site', 6, 'failure', 71, 71, 'two', 'run/71', NULL),
 -- one run, a row per attempt: failed, failed again, then canceled with
 -- nothing failed in that attempt. It is one failed run, beside another
 ('alice/site', 'site', 6, 'failure', 61, 61, 'rerun', 'run/61', NULL),
 ('alice/site', 'site', 8, 'failure', 61, 61, 'rerun', 'run/61', NULL),
 ('alice/site', 'site', 9, 'CANCELED', 61, 61, 'rerun', 'run/61', NULL),
 ('alice/site', 'site', 7, 'failure', 62, 62, 'rerun', 'run/62', NULL),
 -- canceled once one of its jobs had timed out
 ('alice/site', 'site', 8, 'CANCELED', 81, 81, 'slow', 'run/81', NULL);
INSERT INTO gh_workflow_job VALUES
 ('alice/site', 'site', 1, 'CANCELED', 11),
 ('alice/site', 'site', 2, 'failure', 21),
 ('alice/site', 'site', 2, 'failure', 21),
 ('alice/site', 'site', 2, 'success', 21),
 ('alice/site', 'site', 3, 'CANCELED', 22),
 ('alice/site', 'site', 4, 'failure', 100),
 ('alice/site', 'site', 6, 'failure', 61),
 ('alice/site', 'site', 8, 'failure', 61),
 ('alice/site', 'site', 9, 'CANCELED', 61),
 ('alice/site', 'site', 8, 'timed_out', 81),
 -- the same run id in another repository says nothing about this one
 ('acme/site', 'site', 1, 'failure', 11);
`

// TestRedBranchListsOnlyCommitsWithAFailedRun runs the InfluxDB query over
// those rows. SQLite has the join, the window functions and the order the
// query is written with, and it is the one engine a test can have without a
// server; where the program is missing the shape above is what holds it.
func TestRedBranchListsOnlyCommitsWithAFailedRun(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not on PATH")
	}
	// SQLite has no union by name, and the fixture's tables have the columns.
	sql := strings.NewReplacer(
		"$__timeFilter(time)", "1 = 1", "${repo:singlequote}", "'site'", runsRead, ciRun, commitsRead, "gh_commit",
	).Replace(sqlOf(t, mustPanel(t, rendered(t, "influxdb"), redBranch)))
	cmd := exec.CommandContext(t.Context(), "sqlite3", "-batch", "-csv", ":memory:")
	cmd.Stdin = strings.NewReader(strings.ReplaceAll(redBranchRows, "CANCELED", cancelledRun) +
		`SELECT "Commit", "Author", "Failed runs", "Run number", "Run" FROM (` + sql + ");\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
	got := strings.ReplaceAll(strings.TrimSpace(string(out)), "\r", "")
	want := "unread,alice,1,92,run/92\nslow,alice,1,81,run/81\nrerun,alice,2,61,run/61\ntwo,alice,1,71,run/71\n" +
		"timeout,bob,1,41,run/41\ntwo,bob,2,6,run/100\nhalfway,bob,1,21,run/21"
	if got != want {
		t.Errorf("the table lists\n%s\nwant\n%s", got, want)
	}
}

// TestTheWorkflowsWithNoRunSayTheyFollowTheRange: the table, idleInRange
// since 2.8.1, was called "Workflows that never ran" and said each was dead
// or waiting on a trigger that no longer fires, over a query that reads the
// range alone. On 2026-12-02 43 of the 79 files it listed had runs in the
// same store. Every store says the range, the two that draw it and the three
// that only describe it.
func TestTheWorkflowsWithNoRunSayTheyFollowTheRange(t *testing.T) {
	t.Parallel()
	for _, store := range Names() {
		p := mustPanel(t, rendered(t, store), idleInRange)
		text := asJSON(t, p)
		for _, gone := range []string{"never ran", "never run", "no longer fires"} {
			if strings.Contains(text, gone) {
				t.Errorf("%s: the panel says %q of a list that only covers the range", store, gone)
			}
		}
		if p["type"] == "text" {
			if options := asJSON(t, p["options"]); !strings.Contains(options, "in the range") {
				t.Errorf("%s: the note does not say the list follows the range: %s", store, options)
			}
			continue
		}
		desc, _ := p["description"].(string)
		for _, want := range []string{
			"follows the dashboard's range", "widen the range", "runs collected", "reusable workflow",
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s: the description lacks %q: %q", store, want, desc)
			}
		}
	}
}
