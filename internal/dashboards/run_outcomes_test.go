package dashboards

import (
	"strings"
	"testing"
)

// A run that timed out, or whose workflow file GitHub could not start, a
// startup_failure, is a failed run as GitHub shows it. The success rate took
// failure alone until 2.11.0, and production's 350 startup_failure runs of the
// thirty days to 2026-12-09 were in neither of its halves. These tests hold
// the panels that tell the failures apart, past the success rate's own, to
// counting both; the failures that ran no job stay undecided.

// TestRunsByOutcomeDrawsEveryFailureInRed: the chart keeps GitHub's word for
// each conclusion, and each of the three failures is a red, in every store,
// so that a startup_failure is not a color of the palette's choosing beside a
// green success.
func TestRunsByOutcomeDrawsEveryFailureInRed(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		p := mustPanel(t, rendered(t, store.Name), "Runs by outcome over time")
		for _, conclusion := range []string{"failure", "timed_out", "startup_failure"} {
			color, _ := overrideProperty(p, conclusion, "color").(map[string]any)
			if fixed, _ := color["fixedColor"].(string); !strings.HasSuffix(fixed, "red") {
				t.Errorf("%s: %s is drawn %q, not as a failure", store.Name, conclusion, fixed)
			}
		}
		if d := descriptionOf(p); !strings.Contains(d, "failure, timed_out and startup_failure") {
			t.Errorf("%s: the chart does not say which conclusions are failures: %s", store.Name, d)
		}
	}
}

// TestWorkflowsThatKeepFailingCountATimeoutAndAStartupFailureInPrometheus
// evaluates the ranking of the Prometheus twin over one workflow's series:
// a failure, a timeout and two startup failures are four failures, past the
// threshold, and the three failures that ran no job and the canceled runs
// are none.
func TestWorkflowsThatKeepFailingCountATimeoutAndAStartupFailureInPrometheus(t *testing.T) {
	t.Parallel()
	run := func(conclusion string, jobless bool, n float64) promSample {
		labels := map[string]string{
			"__name__": "github_workflow_runs_total", "conclusion": conclusion,
			"full_name": "alice/site", "repo": "site", "workflow": "ci.yml",
		}
		if jobless {
			labels["jobless"] = "true"
		}
		return promSample{labels: labels, value: n}
	}
	series := []promSample{
		run("success", false, 9), run("failure", false, 1), run("timed_out", false, 1),
		run("startup_failure", false, 2), run("failure", true, 3), run(cancelledRun, false, 5),
	}
	rank := keepsFailingProm()[0].Expr
	// The ranking inside topk and the guard that keeps the rest out: the sum
	// of the failures is what the threshold is asked of.
	sum, _, found := strings.Cut(rank, " > ")
	if !found {
		t.Fatalf("no threshold in %s", rank)
	}
	_, sum, _ = strings.Cut(sum, "topk(20, ")
	sum = increaseOver.ReplaceAllString(strings.ReplaceAll(sum, `=~"$repo"`, `=~".*"`), "$1")
	got := evalPromSeries(t, sum, series)
	if len(got) != 1 || got[0].value != 4 {
		t.Errorf("%s counts %v failures, want one workflow with 4", sum, got)
	}
}

// TestTheWorkflowsTableSaysWhatEachColumnCounts: Not successful counted every
// run that did not pass, the canceled and skipped ones too, under no
// description, beside a success rate that leaves those out of both halves. The
// table says what Runs, Not successful and Duration count in every store, and
// Elasticsearch says what its success rate is, which is not the tile's.
func TestTheWorkflowsTableSaysWhatEachColumnCounts(t *testing.T) {
	t.Parallel()
	for _, store := range AllStores() {
		d := descriptionOf(mustPanel(t, rendered(t, store.Name), "Workflows"))
		for _, want := range []string{
			"Runs is every run of it in the range, whatever its conclusion.",
			"Not successful is the runs among those that did not conclude success: the failures, " +
				"the runs that timed out and those GitHub could not start",
			"failed without running a job",
			"Duration is the median time from a run's start to its end",
		} {
			if !strings.Contains(d, want) {
				t.Errorf("%s: the Workflows table does not say %q: %s", store.Name, want, d)
			}
		}
		if store.Name == "elasticsearch" && !strings.Contains(d, "a success rate takes the place of Not successful: "+
			"the share of Runs that concluded success") {
			t.Errorf("elasticsearch does not say what its success rate is: %s", d)
		}
	}
}
