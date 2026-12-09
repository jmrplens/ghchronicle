package dashboards

import (
	"regexp"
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
// description, beside a success rate that leaves those out of both halves. Each
// store says what its own columns count and how it picks its rows, and no
// store says what only another's query does: Elasticsearch ranks file names
// across every repository and splits each by repository, so it is not thirty
// rows, and Graphite's Runs is the runs that carry a duration.
func TestTheWorkflowsTableSaysWhatEachColumnCounts(t *testing.T) {
	t.Parallel()
	runs := "Runs is every run of it in the range, whatever its conclusion."
	notSuccessful := "Not successful is the runs among those that did not conclude success: the failures, " +
		"the runs that timed out and those GitHub could not start"
	duration := "Duration is the median time from a run's start to its end"
	top := "It lists the thirty with the most runs in the range."
	for store, says := range map[string][]string{
		"influxdb":      {top, runs, notSuccessful, "failed without running a job", duration},
		"postgres":      {top, runs, notSuccessful, "failed without running a job", duration},
		"prometheus":    {top, runs, notSuccessful, "Duration is the mean time from a run's start to its end", lastSweep},
		"graphite":      {"It lists the thirty with the highest Runs in the range.", grWorkflowRuns},
		"elasticsearch": {"the thirty workflow file names with the most runs in the range across every repository, each split by the repositories that have it", runs, "A success rate takes the place of Not successful: the share of every run of the row that concluded success", duration},
	} {
		d := descriptionOf(mustPanel(t, rendered(t, store), "Workflows"))
		for _, want := range says {
			if !strings.Contains(d, want) {
				t.Errorf("%s: the Workflows table does not say %q: %s", store, want, d)
			}
		}
		saysNot := map[string][]string{
			"graphite":      {top, runs, "Not successful is", duration},
			"elasticsearch": {top, "Not successful is", "one less"},
			"prometheus":    {duration},
		}[store]
		for _, wrong := range saysNot {
			if strings.Contains(d, wrong) {
				t.Errorf("%s: the Workflows table says %q, which its query does not do: %s", store, wrong, d)
			}
		}
	}
}

// TestEveryConclusionIsCountedOnce: every conclusion GitHub documents for a
// workflow run is a success, a failure or undecided, never two and never none.
// neutral and stale were none until 2.11.0, outside both halves of the success
// rate and the undecided count while every panel that tells the failures apart
// counted them as failures, the split timed_out and startup_failure had too.
// The Prometheus tile is evaluated over one series of each: what is neither in
// the success rate's denominator nor undecided is counted nowhere.
func TestEveryConclusionIsCountedOnce(t *testing.T) {
	t.Parallel()
	documented := []string{
		"success", "failure", "neutral", cancelledRun, "skipped", "timed_out",
		"action_required", "startup_failure", "stale",
	}
	lists := map[string][]string{"success": {"success"}, "failedRun": failedRun, "decidedNothing": decidedNothing}
	for _, conclusion := range documented {
		var in []string
		for name, list := range lists {
			for _, c := range list {
				if c == conclusion {
					in = append(in, name)
				}
			}
		}
		if len(in) != 1 {
			t.Errorf("%s is in %v, want exactly one of success, failedRun and decidedNothing", conclusion, in)
		}
	}
	if n := 1 + len(failedRun) + len(decidedNothing); n != len(documented) {
		t.Errorf("the lists hold %d conclusions, GitHub documents %d", n, len(documented))
	}

	var series []promSample
	for _, conclusion := range documented {
		series = append(series, promSample{value: 1, labels: map[string]string{
			"__name__": "github_workflow_runs_total", "conclusion": conclusion, "repo": "site",
		}})
	}
	raw := asJSON(t, mustPanel(t, rendered(t, "prometheus"), ciStats)["targets"])
	var counted float64
	for _, m := range regexp.MustCompile(`"expr":"((?:[^"\\]|\\.)*)"`).FindAllStringSubmatch(raw, -1) {
		expr := strings.NewReplacer(`\"`, `"`, `\u003e`, ">").Replace(m[1])
		expr = increaseOver.ReplaceAllString(strings.ReplaceAll(expr, `=~"$repo"`, `=~".*"`), "$1")
		switch {
		case strings.Contains(expr, "skipped"):
			counted += evalProm(t, expr, series)
		case strings.Contains(expr, `conclusion="success"`):
			_, after, _ := strings.Cut(expr, " / (")
			denominator, _, _ := strings.Cut(after, " > 0)")
			counted += evalProm(t, denominator, series)
		}
	}
	if counted != float64(len(documented)) {
		t.Errorf("the Prometheus tile counts %v of %d runs, one of each conclusion, as decided or undecided",
			counted, len(documented))
	}
}
