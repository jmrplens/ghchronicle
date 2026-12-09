package dashboards

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// TestWorkflowsThatKeepFailingAskTheSameThresholdEverywhere is "Workflows
// that keep failing" in the 2.6.1 review. The two SQL stores and Prometheus
// listed a workflow past three failures in the range and nothing on the
// suite's runs; Graphite listed a workflow with one failure, counting the
// `failure` conclusion alone; Elasticsearch listed every workflow that ran,
// with a success rate beside it. Each store is held here to the same
// question: a failure is any conclusion but success and the five that decided
// nothing, and a workflow is listed past keepsFailing of them. The third, a run
// waiting for approval, joined in 2.11.0, and so did a failure that ran no job,
// which is what GitHub makes of a run nobody approved, and a run concluded
// neutral or stale, which GitHub does not fail either; the conclusions are
// written out here rather than built from decidedNothing, which would pass
// whatever it said.
func TestWorkflowsThatKeepFailingAskTheSameThresholdEverywhere(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		p := mustPanel(t, rendered(t, store.Name), "Workflows that keep failing")
		text := queriesOf(p)
		var want []string
		switch store.Name {
		case "influxdb", "postgres":
			// PostgreSQL reads jobless through the row, which a table
			// without the column answers NULL (see runsRead).
			jobless := "r.jobless IS TRUE"
			if store.Name == "postgres" {
				jobless = "(to_jsonb(r) ->> 'jobless')::boolean IS TRUE"
			}
			want = []string{
				"conclusion NOT IN ('" + cancelledRun + "', 'skipped', 'action_required', 'neutral', 'stale')" +
					" AND NOT (r.conclusion = 'failure' AND " + jobless + ")",
				"REPLACE(workflow, '.github/workflows/', '')",
				fmt.Sprintf("HAVING SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END) > %d", keepsFailing),
			}
		case "prometheus":
			want = []string{
				`conclusion!~"success|failure|` + cancelledRun + `|skipped|action_required|neutral|stale"`,
				`conclusion!~"failure|` + cancelledRun + `|skipped|action_required|neutral|stale"`,
				`or increase(github_workflow_runs_total{conclusion="failure",jobless!="true",`,
				fmt.Sprintf("> %d", keepsFailing),
			}
		case "graphite":
			want = []string{
				fmt.Sprintf(`exclude(%s, "%s")`, runCounted, didNotFail()),
				fmt.Sprintf(`scale(isNonNull(removeEmptySeries(%s)), -1)`, grRanNothing),
				fmt.Sprintf(`"sum", ">", %d)`, keepsFailing),
			}
			// The failure conclusion is named once, by the failures that ran
			// nothing, which are taken off the count.
			if strings.Count(text, ".failure.") != 1 || !strings.Contains(grRanNothing, ".failure.") {
				t.Errorf("graphite counts the failure conclusion alone, not every one that failed:\n%s", text)
			}
		case "elasticsearch":
			continue // evaluated below, on documents
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: Workflows that keep failing lacks %s, so it does not ask what the "+
					"other stores ask:\n%s", store.Name, w, text)
			}
		}
	}
}

// queriesOf is every query of a panel as its store reads it, one per line.
func queriesOf(p map[string]any) string {
	var out []string
	targets, _ := p["targets"].([]any)
	for _, raw := range targets {
		target, _ := raw.(map[string]any)
		for _, key := range []string{"rawSql", "expr", "target", "query"} {
			if s, _ := target[key].(string); s != "" {
				out = append(out, s)
			}
		}
	}
	return strings.Join(out, "\n")
}

// TestElasticsearchKeepsOnlyTheWorkflowsThatKeepFailing evaluates the
// Elasticsearch twin over the runs of three workflows: one that failed four
// times in five and was canceled once besides, one that failed once in two,
// and one skipped every time, beside a run of the first stored while it waited
// for approval and two GitHub failed without running a job, as it does a run
// nobody approved. The first is the only row, with the failures and the share
// the SQL stores select.
func TestElasticsearchKeepsOnlyTheWorkflowsThatKeepFailing(t *testing.T) {
	t.Parallel()
	var docs []esDoc
	run := func(workflow, conclusion string) {
		docs = append(docs, esDoc{
			"full_name": "alice/site", "repo": "site", "workflow": workflow,
			"conclusion": conclusion, "success": conclusion == "success",
		})
	}
	for _, c := range []string{"failure", "failure", cancelledRun, "timed_out", "startup_failure", "success", "action_required", "neutral", "stale"} {
		run("ci.yml", c)
	}
	for range 2 {
		run("ci.yml", "failure")
		docs[len(docs)-1]["jobless"] = true
	}
	run("pages.yml", "failure")
	run("pages.yml", "success")
	for range keepsFailing + 1 {
		run("triage.yml", "skipped")
	}
	rows := evalESPanel(t, mustPanel(t, rendered(t, "elasticsearch"), "Workflows that keep failing"), docs)
	if len(rows) != 1 {
		t.Fatalf("Elasticsearch lists %d workflows, want the one past %d failures: %v", len(rows), keepsFailing, rows)
	}
	for column, want := range map[string]any{
		"Workflow": "ci.yml", "Failures": 4.0, "Runs": 5.0, ciFailureRate: 0.8,
	} {
		if got := rows[0][column]; got != want {
			t.Errorf("%s reads %v, want %v: %v", column, got, want, rows[0])
		}
	}
}

// TestGraphiteDropsTheRunsThatDidNotFail holds the expression
// Graphite's exclude() drops runs by to the conclusion's own
// node: a path is built the way the sink builds one, from the tag table, and
// a workflow that happens to be called success is not a successful run.
func TestGraphiteDropsTheRunsThatDidNotFail(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(didNotFail())
	path := func(conclusion, workflow string) string {
		values := map[string]string{
			"actor": "alice", "conclusion": conclusion, "event": "push", "full_name": "alice_site",
			"owner": "alice", "repo": "site", "workflow": workflow,
		}
		parts := []string{"github", strings.TrimPrefix(ciRun, "gh_")}
		for _, tag := range tagsOf(ciRun) {
			parts = append(parts, values[tag])
		}
		return strings.Join(append(parts, "duration_seconds"), ".")
	}
	for conclusion, dropped := range map[string]bool{
		"success": true, "failure": false, cancelledRun: true, "timed_out": false, "skipped": true,
		"action_required": true, "startup_failure": false, "neutral": true, "stale": true,
	} {
		if p := path(conclusion, "ci"); re.MatchString(p) != dropped {
			t.Errorf("%s: dropped %v, want %v", p, !dropped, dropped)
		}
	}
	// Graphite's expression and the SQL stores' list are one list: a
	// conclusion added to decidedNothing that the expression still kept would
	// be a failure in Graphite alone.
	for _, conclusion := range decidedNothing {
		if p := path(conclusion, "ci"); !re.MatchString(p) {
			t.Errorf("%s: %s decided nothing in the other stores and is a failure in Graphite", p, conclusion)
		}
	}
	if p := path("failure", "success"); re.MatchString(p) {
		t.Errorf("%s is a failed run of a workflow called success, and it is dropped", p)
	}
}
