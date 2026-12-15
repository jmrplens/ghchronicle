package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// runPage builds a page of n completed runs, newest first, each a minute
// older than the previous, starting at newest.
func runPage(t *testing.T, n int, newest time.Time, firstID int64) []byte {
	t.Helper()
	return repeat(t, "actions_runs.json", "workflow_runs", n, func(i int, row map[string]any) {
		at := newest.Add(-time.Duration(i) * time.Minute)
		row["id"] = firstID - int64(i)
		row["created_at"] = at.Add(-5 * time.Minute).Format(time.RFC3339)
		row["run_started_at"] = at.Add(-4 * time.Minute).Format(time.RFC3339)
		row["updated_at"] = at.Format(time.RFC3339)
	})
}

func TestActionsPaginatesTheRunList(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	newest := testNow.Add(-time.Hour)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write(runPage(t, 100, newest, 5000))
		case "2":
			_, _ = w.Write(runPage(t, 100, newest.Add(-100*time.Minute), 4900))
		default:
			f.write(w, "actions_runs.json") // four runs, one still in progress
		}
	})
	f.file("/repos/octocat/hello-world/actions/cache/usage", "actions_cache.json")

	points, err := Actions{Walk: Walk{Pages: 5}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	calls := f.calls("/repos/octocat/hello-world/actions/runs")
	if len(calls) != 3 {
		t.Fatalf("made %d run list requests, want 3: two full pages and the short one that ends the walk", len(calls))
	}
	checkRunListRequests(t, calls, 100)
	runs := only(t, points, "gh_workflow_run")
	// 200 from the full pages plus the three completed runs of the short page;
	// the in-progress one has no duration yet.
	if len(runs) != 203 {
		t.Errorf("got %d run points, want 203", len(runs))
	}
	seen := runIDs(t, runs)
	if !seen[5000] || !seen[4901] || !seen[4801] || !seen[1000163135] {
		t.Error("runs from every page must be present")
	}
	// The whole history, which the walk never reaches, taken from the count
	// the list declares. Current state, so stamped now.
	total := only(t, points, "gh_workflow_run_total")[0]
	if fieldInt(t, total, "runs") != 4 || !total.Time.Equal(testNow) {
		t.Errorf("run total = %v at %s, want the declared 4 stamped now", total.Fields, total.Time)
	}
	cache := only(t, points, "gh_actions_cache")[0]
	if fieldInt(t, cache, "size_bytes") != 356210012 || fieldInt(t, cache, "count") != 7 || !cache.Time.Equal(testNow) {
		t.Errorf("cache = %v at %s", cache.Fields, cache.Time)
	}
}

// checkRunListRequests holds every run list request to consecutive pages of
// perPage runs, none of them filtered by date.
func checkRunListRequests(t *testing.T, calls []request, perPage int) {
	t.Helper()
	for i, c := range calls {
		if c.Query["page"] != strconv.Itoa(i+1) || c.Query["per_page"] != strconv.Itoa(perPage) {
			t.Errorf("call %d asked for page=%s per_page=%s, want page=%d per_page=%d",
				i, c.Query["page"], c.Query["per_page"], i+1, perPage)
		}
		if _, filtered := c.Query["created"]; filtered {
			t.Error("the run list must not be filtered server side, the newest runs are always worth having")
		}
	}
}

// TestActionsPageSizeIsWhatWasAskedFor asks for pages of thirty, which is
// what an ordinary sweep does: the page is a third of the bytes, and a page
// full of runs newer than Since still pages on, so a busy two hours loses
// nothing to the smaller page.
func TestActionsPageSizeIsWhatWasAskedFor(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	newest := testNow.Add(-time.Minute)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write(runPage(t, 30, newest, 5000))
		case "2":
			_, _ = w.Write(runPage(t, 30, newest.Add(-30*time.Minute), 4970))
		default:
			_, _ = w.Write(runPage(t, 3, newest.Add(-60*time.Minute), 4940))
		}
	})
	points, err := Actions{Since: testNow.Add(-2 * time.Hour), PerPage: 30, Walk: Walk{Pages: 5}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	calls := f.calls("/repos/octocat/hello-world/actions/runs")
	if len(calls) != 3 {
		t.Fatalf("made %d run list requests, want 3: two full pages of thirty and the short one that ends the walk", len(calls))
	}
	checkRunListRequests(t, calls, 30)
	if runs := only(t, points, "gh_workflow_run"); len(runs) != 63 {
		t.Errorf("got %d runs, want the 63 of all three pages", len(runs))
	}
}

// TestActionsDoesNotListTheJobsOfARunAlreadyWritten gives two sweeps the same
// memory: the second sees the same completed runs and lists no jobs at all,
// while still publishing every run. A re-run of one of them is a new attempt
// with new jobs, and is listed again.
func TestActionsDoesNotListTheJobsOfARunAlreadyWritten(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163132/jobs", "actions_jobs.json")
	jobListings := func() int {
		n := 0
		for _, id := range []string{"1000163135", "1000163134", "1000163132"} {
			n += len(f.calls("/repos/octocat/hello-world/actions/runs/" + id + "/jobs"))
		}
		return n
	}
	expanded := map[RunKey]time.Time{}
	sweep := Actions{Jobs: true, Expanded: expanded, Jobless: map[RunKey]bool{}, Walk: Walk{Pages: 1}}

	points, err := sweep.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := jobListings(); n != 3 {
		t.Fatalf("the first sweep listed jobs %d times, want once per completed run", n)
	}
	if len(only(t, points, "gh_workflow_job")) == 0 {
		t.Fatal("the first sweep wrote no jobs")
	}
	if _, ok := expanded[RunKey{ID: 1000163134, Attempt: 2}]; !ok {
		t.Errorf("the re-run is remembered by its attempt, got %v", expanded)
	}

	points, err = sweep.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := jobListings(); n != 3 {
		t.Errorf("the second sweep listed jobs again: %d listings in all, want the 3 of the first sweep", n)
	}
	if n := len(only(t, points, "gh_workflow_run")); n != 3 {
		t.Errorf("the second sweep published %d runs, want all 3 completed ones whatever their jobs", n)
	}
	if n := len(byMeasurement(points)["gh_workflow_job"]); n != 0 {
		t.Errorf("the second sweep published %d jobs it did not list", n)
	}

	// A third attempt of the re-run: same id, new jobs.
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(repeat(t, "actions_runs.json", "workflow_runs", 1, func(_ int, row map[string]any) {
			row["id"] = 1000163134
			row["run_attempt"] = 3
		}))
	})
	if _, err = sweep.Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163134/jobs")); n != 2 {
		t.Errorf("the re-run's jobs were listed %d times, want 2: once per attempt", n)
	}
}

// TestAListedRunIsStampedWithTheSweepThatListedIt: the memory of expanded
// runs outlives the process now, and what keeps it from growing for ever is
// the stamp each run carries of the last sweep that listed it. A run the
// listing still returns is stamped again whether or not its jobs were listed
// this time; one it no longer returns keeps the stamp it had, which is what
// ages it out of the file beside the state.
func TestAListedRunIsStampedWithTheSweepThatListedIt(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	for _, id := range []string{"1000163135", "1000163134", "1000163132"} {
		f.file("/repos/octocat/hello-world/actions/runs/"+id+"/jobs", "actions_jobs.json")
	}
	earlier := testNow.Add(-6 * time.Hour)
	written := RunKey{ID: 1000163135, Attempt: 1}
	gone := RunKey{ID: 1, Attempt: 1}
	expanded := map[RunKey]time.Time{written: earlier, gone: earlier}
	sweep := Actions{Jobs: true, Expanded: expanded, Walk: Walk{Pages: 1}}
	if _, err := sweep.Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163135/jobs")); n != 0 {
		t.Errorf("the run already written had its jobs listed %d times", n)
	}
	if got := expanded[written]; !got.Equal(testNow) {
		t.Errorf("the run listed again is stamped %s, want this sweep's %s", got, testNow)
	}
	if got := expanded[RunKey{ID: 1000163134, Attempt: 2}]; !got.Equal(testNow) {
		t.Errorf("the run expanded now is stamped %s, want this sweep's %s", got, testNow)
	}
	if got := expanded[gone]; !got.Equal(earlier) {
		t.Errorf("a run the listing did not return is stamped %s, want the %s it had", got, earlier)
	}
}

// TestASweepThatFailedKeepsTheJobsItHadAlreadyCollected is the collector's
// half of the defect a real store showed: one 502 on one run's job listing
// used to cost a repository every run and job the family had already
// rendered. The rows come back with the error now, so the runs behind them
// are remembered too: they have been written, and listing them again next
// sweep is the round trip the memory exists to save.
func TestASweepThatFailedKeepsTheJobsItHadAlreadyCollected(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs.json")
	f.status("/repos/octocat/hello-world/actions/runs/1000163134/jobs", http.StatusBadGateway, "boom")
	f.file("/repos/octocat/hello-world/actions/runs/1000163132/jobs", "actions_jobs.json")
	expanded := map[RunKey]time.Time{}
	sweep := Actions{Jobs: true, Expanded: expanded, Jobless: map[RunKey]bool{}, Walk: Walk{Pages: 1}}

	points, err := sweep.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("a job listing answered 502 and the sweep did not fail")
	}
	if len(only(t, points, "gh_workflow_job")) == 0 {
		t.Error("the 502 on the second run threw away the jobs of the first")
	}
	if _, refused := expanded[RunKey{ID: 1000163134, Attempt: 2}]; refused || len(expanded) != 2 {
		t.Errorf("remembered %v, want the two runs whose jobs were written and not the one that answered 502", expanded)
	}
	// One run that cannot list its jobs loses its jobs and nothing else: every
	// run keeps its row, and so does the repository's total. The one that
	// failed is the exception: whether it ran anything only its listing says
	// (see runPoints), so its row waits for a pass whose listing answers, as a
	// run whose end is not known does, and it is held until then (see
	// TestAFailureWhoseListingIsRefusedIsHeldUntilWritten).
	if n := len(only(t, points, "gh_workflow_run")); n != 2 {
		t.Errorf("%d runs written beside the failure whose jobs answered 502, want the other 2", n)
	}
	if rows := runRows(points, 1000163134); len(rows) != 0 {
		t.Errorf("the failure whose listing answered 502 was written as %v, before anything said whether it ran", rows)
	}
	if n := len(only(t, points, "gh_workflow_run_total")); n != 1 {
		t.Errorf("%d totals, want the repository's one", n)
	}

	// Every job listing answers now and the cache totals do not: the run left
	// is expanded, and its rows survive the later failure as well.
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs.json")
	f.status("/repos/octocat/hello-world/actions/cache/usage", http.StatusBadGateway, "boom")
	points, err = sweep.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("the cache totals answered 502 and the sweep did not fail")
	}
	if len(only(t, points, "gh_workflow_run")) == 0 {
		t.Error("the 502 on the cache totals threw away the runs collected before it")
	}
	if len(expanded) != 3 {
		t.Errorf("remembered %d runs after the cache failed, want the 3 that were written", len(expanded))
	}

	f.file("/repos/octocat/hello-world/actions/cache/usage", "actions_cache.json")
	if _, err = sweep.Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if len(expanded) != 3 {
		t.Errorf("the sweep that succeeded remembered %d runs, want its 3", len(expanded))
	}
}

// TestActionsStopsAskingForJobsThatKeepBeingRefused: each refusal costs two
// requests and twenty seconds of GitHub's, so a repository that refuses every
// run is asked about three, and a failure about the client rather than the run
// about one. Every run keeps its row either way.
func TestActionsStopsAskingForJobsThatKeepBeingRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		asked  int
	}{
		{"each run refused", http.StatusNotImplemented, maxRefusedRuns},
		{"the token refused", http.StatusUnauthorized, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			all := make([]runRow, 5)
			for i := range all {
				all[i] = runRow{
					ID: int64(50 - i), RunAttempt: 1, Status: "completed", Conclusion: "success",
					UpdatedAt: testNow.Add(-time.Duration(i) * time.Hour),
				}
				f.status(fmt.Sprintf("/repos/octocat/hello-world/actions/runs/%d/jobs", all[i].ID), tc.status, "no")
			}
			points, expanded, err := Actions{Jobs: true}.runPoints(ctx(t), f.Client, testRepo, all, nil, true)
			if err == nil {
				t.Error("every job listing was refused and nothing failed")
			}
			if len(points) != len(all) || len(expanded) != 0 {
				t.Errorf("%d rows and %d runs remembered, want %d and none", len(points), len(expanded), len(all))
			}
			asked := 0
			for i := range all {
				asked += len(f.calls(fmt.Sprintf("/repos/octocat/hello-world/actions/runs/%d/jobs", all[i].ID)))
			}
			if asked != tc.asked {
				t.Errorf("%d job listings asked for, want %d", asked, tc.asked)
			}
		})
	}
}

// TestARunRefusedBesideASpentBudgetIsNotAboutTheRunAlone: the two arrive as
// one error, and the cache is only worth asking when neither is the client's.
func TestARunRefusedBesideASpentBudgetIsNotAboutTheRunAlone(t *testing.T) {
	t.Parallel()
	refused := &ghapi.StatusError{Code: http.StatusBadGateway}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"one run":               {refused, true},
		"two runs":              {errors.Join(errors.Join(nil, refused), refused), true},
		"a run and a budget":    {errors.Join(refused, &ghapi.RateLimitedError{}), false},
		"a run and a cancel":    {errors.Join(refused, context.Canceled), false},
		"a run and a bad token": {errors.Join(refused, &ghapi.StatusError{Code: http.StatusUnauthorized}), false},
	} {
		if got := runAlone(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// TestActionsSkippedRunsDoNotCountAgainstTheCap: the cap bounds what a sweep
// pays, so a run already written leaves room for one that is not, and a
// window wider than the cap fills in over sweeps instead of stopping at the
// newest MaxJobRuns for ever.
func TestActionsSkippedRunsDoNotCountAgainstTheCap(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163132/jobs", "actions_jobs.json")
	sweep := Actions{Jobs: true, MaxJobRuns: 1, Expanded: map[RunKey]time.Time{}, Jobless: map[RunKey]bool{}, Walk: Walk{Pages: 1}}
	for _, want := range []string{"1000163135", "1000163134", "1000163132"} {
		if _, err := sweep.Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if n := len(f.calls("/repos/octocat/hello-world/actions/runs/" + want + "/jobs")); n != 1 {
			t.Errorf("run %s listed %d times after its sweep, want once", want, n)
		}
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163135/jobs")); n != 1 {
		t.Errorf("the newest run was listed %d times over three sweeps", n)
	}
}

// runIDs is the set of run ids the points carry, reporting any run that was
// produced twice.
func runIDs(t *testing.T, runs []sink.Point) map[int64]bool {
	t.Helper()
	seen := map[int64]bool{}
	for _, p := range runs {
		id := fieldInt(t, p, "run_id")
		if seen[id] {
			t.Errorf("run %d produced twice", id)
		}
		seen[id] = true
	}
	return seen
}

func TestActionsSinceStopsPagingButNeverFiltersTheFirstPage(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// Every run on the first page is older than Since. All hundred must
	// still be published; only the second page is not fetched.
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(runPage(t, 100, testNow.AddDate(0, 0, -10), 9000))
	})
	points, err := Actions{Since: testNow.Add(-2 * time.Hour), Walk: Walk{Pages: 5}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs")); n != 1 {
		t.Errorf("made %d requests, want 1: the last run of page one predates Since", n)
	}
	if runs := only(t, points, "gh_workflow_run"); len(runs) != 100 {
		t.Errorf("got %d runs, want all 100 of the first page whatever Since says", len(runs))
	}
}

func TestActionsRunFieldsAndDating(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs.json")
	// A run whose job listing is gone: the sweep skips it rather than
	// failing, which is what the t.Fatal below would catch.
	f.status("/repos/octocat/hello-world/actions/runs/1000163134/jobs", 404, "Not Found")
	f.file("/repos/octocat/hello-world/actions/cache/usage", "actions_cache.json")

	points, err := Actions{Jobs: true, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_workflow_run", "gh_workflow_job", "gh_workflow_step", "gh_actions_cache")

	checkRunRow(t, points)
	checkRunIdentityIsTheWorkflowFile(t, points)
	checkJobRow(t, points)
	checkStepRows(t, points)
	checkEveryAttemptWasAskedFor(t, f)
}

// checkRunRow reads the completed CI run: what it is dated at, and which of
// its unbounded values stayed fields rather than becoming series.
func checkRunRow(t *testing.T, points []sink.Point) {
	t.Helper()
	run := find(t, points, "gh_workflow_run", map[string]string{
		"workflow": ".github/workflows/ci.yml", "event": "push",
	})
	// Stamped when it finished.
	if want := time.Date(2026, 9, 7, 10, 4, 10, 0, time.UTC); !run.Time.Equal(want) {
		t.Errorf("run stamped %s, want updated_at %s", run.Time, want)
	}
	// Both unbounded, both fields: they exist so a retry can be paired with
	// what it retried, not to be grouped by.
	if _, ok := run.Fields["run_id"].(int64); !ok {
		t.Errorf("run_id must be an int64 field, got %T", run.Fields["run_id"])
	}
	if run.Fields["head_sha"] != "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678" {
		t.Errorf("head_sha field = %v", run.Fields["head_sha"])
	}
	for _, k := range []string{"run_id", "head_sha", "runner"} {
		if _, isTag := run.Tags[k]; isTag {
			t.Errorf("%s must not be a tag", k)
		}
	}
	if fieldInt(t, run, "duration_seconds") != 220 || fieldInt(t, run, "queued_seconds") != 30 || run.Fields["success"] != true {
		t.Errorf("run fields = %v", run.Fields)
	}
	if run.Tags["conclusion"] != "success" || run.Fields["actor_login"] != "jmrplens" {
		t.Errorf("run tags = %v", run.Tags)
	}
	// A branch is unbounded here: one per pull request and per bump, never
	// reused. It is a value to read, not a series to group by.
	if _, isTag := run.Tags["branch"]; isTag {
		t.Error("branch must be a field, not a tag")
	}
	// And it is published as head_branch, the API's own name. `branch` was a
	// tag on this measurement, and a field that reused the name would be the
	// one change InfluxDB 3 answers by rejecting every write to the table.
	if hasField(run, "branch") {
		t.Error("the demoted branch must not reuse the old tag's column name")
	}
	if run.Fields["head_branch"] != "main" || run.Fields["name"] != "CI" || fieldInt(t, run, "workflow_id") != 217658648 {
		t.Errorf("run fields = %v", run.Fields)
	}
	// The run's own title differs from the workflow name, so it is kept.
	if run.Fields["title"] != "Drop the arrow from two links" {
		t.Errorf("title field = %v", run.Fields["title"])
	}
	if hasField(run, "initial_actor") {
		t.Error("initial_actor is only for a run whose attempt was triggered by someone else")
	}
	checkRunReaderFields(t, run)
}

// checkRunReaderFields reads what a reader wants beside the number: the
// "#1483" GitHub shows, the pull request the run belongs to, and the first
// line of the commit.
func checkRunReaderFields(t *testing.T, run sink.Point) {
	t.Helper()
	if fieldInt(t, run, "run_number") != 1483 || fieldInt(t, run, "pull_request") != 495 || fieldInt(t, run, "pull_requests") != 1 {
		t.Errorf("run_number/pull_request = %v %v %v", run.Fields["run_number"], run.Fields["pull_request"], run.Fields["pull_requests"])
	}
	if run.Fields["headline"] != "Drop the arrow from two links" {
		t.Errorf("headline = %v, want the first line only", run.Fields["headline"])
	}
	// The run came from the repository itself, so there is nothing to say.
	if hasField(run, "head_repo") {
		t.Errorf("head_repo is only for a run from a fork, got %v", run.Fields["head_repo"])
	}
	for _, k := range []string{"run_number", "pull_request", "headline", "head_repo"} {
		if _, isTag := run.Tags[k]; isTag {
			t.Errorf("%s must be a field, not a tag", k)
		}
	}
}

// checkRunIdentityIsTheWorkflowFile reads the two runs that would break a
// naive identity: the dynamically named one and the re-run.
func checkRunIdentityIsTheWorkflowFile(t *testing.T, points []sink.Point) {
	t.Helper()
	// The tag is the workflow file, never the run's name: on a dynamically
	// named run that name is the pull request title, one series per pull
	// request for ever.
	dyn := find(t, points, "gh_workflow_run", map[string]string{"event": "dynamic"})
	if dyn.Tags["workflow"] != "dynamic/github-code-scanning/codeql" {
		t.Errorf("dynamic run tagged %q, want its stable path", dyn.Tags["workflow"])
	}
	if dyn.Fields["name"] != "PR #495" {
		t.Errorf("the run's own name must survive as a field, got %v", dyn.Fields["name"])
	}
	if dyn.Fields["actor_login"] != "github-advanced-security[bot]" {
		t.Errorf("dynamic run actor = %q", dyn.Fields["actor_login"])
	}
	retry := find(t, points, "gh_workflow_run", map[string]string{"event": "pull_request"})
	if fieldInt(t, retry, "attempt") != 2 || retry.Fields["success"] != false {
		t.Errorf("retry fields = %v", retry.Fields)
	}
	// Dependabot opened it, a human asked for the second attempt: the tag is
	// who burns the runner, the field says who started it.
	if retry.Fields["actor_login"] != "jmrplens" || retry.Fields["initial_actor"] != "dependabot[bot]" {
		t.Errorf("re-run actor = %q, initial = %v", retry.Fields["actor_login"], retry.Fields["initial_actor"])
	}
	// A re-run keeps the run's created_at, so its "queue" would be the
	// minutes a person took to press the button: measured, 1,747 s on
	// average against 0.4 s on first attempts. The field is not written.
	if hasField(retry, "queued_seconds") {
		t.Errorf("queued_seconds on attempt 2 = %v, want absent", retry.Fields["queued_seconds"])
	}
	// GitHub links no pull request to a run from a fork, and the fork is
	// named so the reader knows why.
	if hasField(retry, "pull_request") || hasField(retry, "pull_requests") {
		t.Errorf("a run with no linked pull request must carry no pull_request field: %v", retry.Fields)
	}
	if retry.Fields["head_repo"] != "dependabot/hello-world" || fieldInt(t, retry, "run_number") != 1480 {
		t.Errorf("fork run fields = %v", retry.Fields)
	}
	// The in-progress release run has no duration yet and must wait.
	for _, p := range only(t, points, "gh_workflow_run") {
		if p.Tags["workflow"] == ".github/workflows/release.yml" {
			t.Error("an unfinished run must not be published")
		}
	}
}

// checkJobRow reads the job level, which is the only place the wait for a
// runner is separable from the time spent executing.
func checkJobRow(t *testing.T, points []sink.Point) {
	t.Helper()
	jobs := only(t, points, "gh_workflow_job")
	if len(jobs) != 2 {
		t.Fatalf("got %d job points, want 2", len(jobs))
	}
	build := find(t, points, "gh_workflow_job", map[string]string{"job_name": "build"})
	// A hosted runner is named per run; as a tag it would be a series per
	// job ever run.
	if _, isTag := build.Tags["runner"]; isTag {
		t.Error("runner must be a field, not a tag")
	}
	if build.Fields["runner"] != "GitHub Actions 1000163135" {
		t.Errorf("runner field = %v", build.Fields["runner"])
	}
	if build.Tags["runner_group"] != "GitHub Actions" || build.Tags["labels"] != "ubuntu-latest" || build.Tags["conclusion"] != "success" {
		t.Errorf("job tags = %v", build.Tags)
	}
	// Nothing else on the job says which workflow it belongs to, and job names
	// collide across workflows. The identity comes from the run, not from the
	// job's own workflow_name, which is the dynamic title again.
	if build.Tags["workflow"] != ".github/workflows/ci.yml" || build.Tags["attempt"] != "1" {
		t.Errorf("job tags = %v", build.Tags)
	}
	if fieldInt(t, build, "run_id") != 1000163135 ||
		build.Fields["head_sha"] != "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678" ||
		build.Fields["head_branch"] != "main" {
		t.Errorf("job fields = %v", build.Fields)
	}
	if fieldInt(t, build, "duration_seconds") != 145 || fieldInt(t, build, "queued_seconds") != 30 || fieldInt(t, build, "steps") != 2 {
		t.Errorf("job fields = %v", build.Fields)
	}
	if want := time.Date(2026, 9, 7, 10, 3, 0, 0, time.UTC); !build.Time.Equal(want) {
		t.Errorf("job stamped %s, want completed_at %s", build.Time, want)
	}
}

// checkStepRows reads the steps, which carry the run's identity down from the
// job so a slow step can be attributed.
func checkStepRows(t *testing.T, points []sink.Point) {
	t.Helper()
	steps := only(t, points, "gh_workflow_step")
	if len(steps) != 3 {
		t.Errorf("got %d step points, want 3", len(steps))
	}
	slow := find(t, points, "gh_workflow_step", map[string]string{"step": "go test ./..."})
	if fieldInt(t, slow, "duration_seconds") != 130 || slow.Tags["job_name"] != "build" {
		t.Errorf("step = %v %v", slow.Tags, slow.Fields)
	}
	if slow.Tags["workflow"] != ".github/workflows/ci.yml" || slow.Tags["attempt"] != "1" {
		t.Errorf("step tags = %v", slow.Tags)
	}
	if fieldInt(t, slow, "step_number") != 2 {
		t.Errorf("step_number = %v", slow.Fields["step_number"])
	}
}

// checkEveryAttemptWasAskedFor reads the request log: one jobs call per
// completed run, and filter=all, because the default hides earlier attempts.
func checkEveryAttemptWasAskedFor(t *testing.T, f *fixtureServer) {
	t.Helper()
	calls := f.calls("/repos/octocat/hello-world/actions/runs/1000163135/jobs")
	if len(calls) != 1 {
		t.Errorf("jobs fetched %d times, want 1", len(calls))
	}
	if calls[0].Query["filter"] != "all" {
		t.Errorf("jobs asked with filter=%q; the default (latest) hides every earlier attempt",
			calls[0].Query["filter"])
	}
}

// The tag has one job: never to be the run's name. A response missing the
// path (an older API shape, and the e2e fixture) has to fall back to something
// stable rather than to the pull request title it was replaced for.
func TestWorkflowTagNeverFallsBackToTheRunName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		run  runRow
		want string
	}{
		{
			"the file path is the identity",
			runRow{
				Name: "PR #495", Path: "dynamic/github-code-scanning/codeql", WorkflowID: 228473356,
			},
			"dynamic/github-code-scanning/codeql",
		},
		{"no path leaves the numeric workflow", runRow{
			Name: "Bump astro from 7.0.1 to 7.0.2", WorkflowID: 217658648,
		}, "217658648"},
		{"neither is not the title", runRow{Name: "Bump astro from 7.0.1 to 7.0.2"}, noneTag},
	} {
		if got := workflowTag(&c.run); got != c.want {
			t.Errorf("%s: workflowTag = %q, want %q", c.name, got, c.want)
		} else if got == c.run.Name {
			t.Errorf("%s: the tag took the run's name, which is one series per pull request", c.name)
		}
	}
}

// A re-run is the one case where a job listing has more than one attempt in
// it, and the default filter shows only the last. Measured against the live
// API on one run: 9 jobs with the default, 18 with filter=all, and the nine it
// hid were the first attempt with its failures.
func TestActionsKeepsEveryAttemptOfARerun(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs_retried.json")

	points, err := Actions{Jobs: true, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	// Both tries of `build` are present, and the attempt tag is what tells
	// them apart: without it they are one series and only completed_at
	// separates them, which is exactly the flaky test that cannot be seen.
	first := find(t, points, "gh_workflow_job", map[string]string{"job_name": "build", "attempt": "1"})
	second := find(t, points, "gh_workflow_job", map[string]string{"job_name": "build", "attempt": "2"})
	if first.Fields["success"] != true || second.Fields["success"] != false {
		t.Errorf("attempt 1 = %v, attempt 2 = %v", first.Fields, second.Fields)
	}
	// Same commit, two outcomes. That pairing is the whole point of the
	// run_id and head_sha fields.
	if first.Fields["head_sha"] != second.Fields["head_sha"] {
		t.Errorf("the two attempts must carry the same head_sha, got %v and %v",
			first.Fields["head_sha"], second.Fields["head_sha"])
	}
	if fieldInt(t, first, "run_id") != 1000163134 {
		t.Errorf("run_id = %v", first.Fields["run_id"])
	}
	// The job's own head_branch is the pull request ref, not the run's
	// branch, and it is a field for the same reason the run's branch is.
	if first.Fields["head_branch"] != "refs/pull/495/head" {
		t.Errorf("head_branch field = %v", first.Fields["head_branch"])
	}
	if _, isTag := first.Tags["branch"]; isTag {
		t.Error("branch must be a field on a job too")
	}
	// The job listing names the workflow with the dynamic title as well, so
	// the tag has to come from the run.
	if first.Tags["workflow"] != ".github/workflows/ci.yml" {
		t.Errorf("job workflow tag = %q, want the run's path", first.Tags["workflow"])
	}
	if n := len(only(t, points, "gh_workflow_job")); n != 3 {
		t.Errorf("got %d jobs, want the 3 of both attempts", n)
	}
	// Steps of two attempts are separated by the same tag.
	steps := only(t, points, "gh_workflow_step")
	if len(steps) != 3 {
		t.Errorf("got %d steps, want one per job", len(steps))
	}
	firstStep := find(t, points, "gh_workflow_step", map[string]string{
		"job_name": "build", "step": "go test ./...", "attempt": "1",
	})
	if firstStep.Fields["duration_seconds"] != 150 {
		t.Errorf("first attempt step = %v", firstStep.Fields)
	}
}

func TestActionsMaxJobRunsCapsTheExpansion(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163132/jobs", "actions_jobs.json")
	points, err := Actions{Jobs: true, MaxJobRuns: 1, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163132/jobs")); n != 0 {
		t.Errorf("the third run's jobs fetched %d times with MaxJobRuns 1", n)
	}
	// The second is a failure, which is listed past the cap, since only its
	// listing says whether it ran anything: see jobsOf.
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163134/jobs")); n != 1 {
		t.Errorf("the failure's jobs fetched %d times past the cap, want once", n)
	}
	if n := len(only(t, points, "gh_workflow_run")); n != 3 {
		t.Errorf("%d runs written, want the 3 completed ones", n)
	}
}

func TestActionsDisabledIsNotAnError(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status("/repos/octocat/hello-world/actions/runs", 404, "Not Found")
	points, err := Actions{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 0 {
		t.Errorf("got %d points from a repository with Actions off", len(points))
	}
}

func artifactPage(t *testing.T, n, total, firstID int) []byte {
	t.Helper()
	b := repeat(t, "artifacts.json", "artifacts", n, func(i int, row map[string]any) {
		row["id"] = firstID + i
		row["name"] = fmt.Sprintf("artifact-%d", firstID+i)
		row["size_in_bytes"] = 1000
		row["expired"] = i%2 == 1
		// Newest first, a minute apart, as the listing gives them: the
		// oldest second of a walk cut short is left out (withoutEdge), and
		// one second for every row would leave out the whole walk.
		row["created_at"] = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).
			Add(-time.Duration(firstID+i) * time.Minute).Format(time.RFC3339)
	})
	// repeat keeps the envelope's total_count; override it through a small
	// rewrite so the declared total can exceed what is served.
	var page struct {
		TotalCount int   `json:"total_count"`
		Artifacts  []any `json:"artifacts"`
	}
	mustUnmarshal(t, b, &page)
	page.TotalCount = total
	return mustMarshal(t, page)
}

func TestArtifactsWalkedVersusCount(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world/actions/artifacts", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write(artifactPage(t, 100, 350, 1000))
		case "2":
			_, _ = w.Write(artifactPage(t, 100, 350, 1100))
		default:
			_, _ = w.Write(artifactPage(t, 100, 350, 1200))
		}
	})
	points, err := Artifacts{Walk: Walk{Pages: 2}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := len(f.calls("/repos/octocat/hello-world/actions/artifacts")); n != 2 {
		t.Errorf("made %d requests, want the 2 the page cap allows", n)
	}
	// The cap stopped the walk on a full page, so the oldest second is left
	// to a deeper read, while walked still counts it.
	if len(only(t, points, "gh_artifact")) != 199 {
		t.Errorf("got %d artifact points, want 199, the 200 walked less the oldest second",
			len(only(t, points, "gh_artifact")))
	}
	total := only(t, points, "gh_artifact_total")[0]
	// The page cap was hit: the declared total and what was walked disagree,
	// and the dashboard is told so instead of being handed a floor as a total.
	if fieldInt(t, total, "count") != 350 || fieldInt(t, total, "walked") != 200 {
		t.Errorf("total = %v, want count 350 and walked 200", total.Fields)
	}
	if fieldInt(t, total, "live_bytes") != 100*1000 {
		t.Errorf("live_bytes = %v, only the unexpired half of 200 artifacts at 1000 bytes", total.Fields["live_bytes"])
	}
	// The size travels with the count it is the size of. Without it a panel
	// reads a floor over 200 walked artifacts beside a declared 350 that
	// counts the expired ones too, and nothing says the two are different
	// denominators.
	if fieldInt(t, total, "live_count") != 100 {
		t.Errorf("live_count = %v, want the 100 unexpired artifacts live_bytes adds up", total.Fields["live_count"])
	}

	if !total.Time.Equal(testNow) {
		t.Errorf("the total is current state and must be stamped now, got %s", total.Time)
	}
}

// flakyArtifacts serves three pages of a declared 250 artifacts, and answers
// page `failing` with a 502 the first `times` times it is asked.
func flakyArtifacts(t *testing.T, failing string, times int) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	var mu sync.Mutex
	failed := 0
	f.handle("/repos/octocat/hello-world/actions/artifacts", func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		mu.Lock()
		fail := page == failing && failed < times
		if fail {
			failed++
		}
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message": "Server Error"}`))
			return
		}
		switch page {
		case "1":
			_, _ = w.Write(artifactPage(t, 100, 250, 1000))
		case "2":
			_, _ = w.Write(artifactPage(t, 100, 250, 1100))
		default:
			_, _ = w.Write(artifactPage(t, 50, 250, 1200))
		}
	})
	return f
}

// TestArtifactsGetPastAPageTheGatewayGaveUpOnOnce is issue #89 as the
// collector sees it: the listing of jmrplens/jmrp.io answered page 2 with a
// 502 on 8 of 27 passes, and each lost the pass its total. One 502 is now
// asked again, and the walk ends as if it had never happened.
func TestArtifactsGetPastAPageTheGatewayGaveUpOnOnce(t *testing.T) {
	t.Parallel()
	f := flakyArtifacts(t, "2", 1)
	points, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("one 502 on page 2 failed the walk: %v", err)
	}
	checkPoints(t, points)
	if n := len(only(t, points, "gh_artifact")); n != 250 {
		t.Errorf("got %d artifact rows, want every page's 250", n)
	}
	total := only(t, points, "gh_artifact_total")[0]
	if fieldInt(t, total, "count") != 250 || fieldInt(t, total, "walked") != 250 {
		t.Errorf("total = %v, want count and walked 250", total.Fields)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/artifacts")); n != 4 {
		t.Errorf("made %d requests, want three pages and the one retry", n)
	}
}

// TestArtifactsKeepATotalFromThePagesBeforeTheOneThatFailed: a page that
// fails twice still fails the repository, and the pages before it still give
// the pass its total, with `walked` short of `count` to say it is a floor.
func TestArtifactsKeepATotalFromThePagesBeforeTheOneThatFailed(t *testing.T) {
	t.Parallel()
	f := flakyArtifacts(t, "2", 2)
	points, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if se, ok := errors.AsType[*ghapi.StatusError](err); !ok || se.Code != http.StatusBadGateway {
		t.Fatalf("err = %v, want the 502 of page 2", err)
	}
	checkPoints(t, points)
	if n := len(only(t, points, "gh_artifact")); n != 99 {
		t.Errorf("got %d artifact rows, want page 1's 100 less its oldest second, which page 2 may go on", n)
	}
	totals := only(t, points, "gh_artifact_total")
	if len(totals) != 1 {
		t.Fatalf("got %d totals, want one from the page that was read", len(totals))
	}
	total := totals[0]
	if fieldInt(t, total, "count") != 250 || fieldInt(t, total, "walked") != 100 {
		t.Errorf("total = %v, want the declared 250 and the 100 walked", total.Fields)
	}
	if fieldInt(t, total, "live_count") != 50 || fieldInt(t, total, "live_bytes") != 50*1000 {
		t.Errorf("total = %v, want page 1's 50 live artifacts at 1000 bytes", total.Fields)
	}
	if !total.Time.Equal(testNow) {
		t.Errorf("the total is stamped %s, want now", total.Time)
	}
}

// TestArtifactsWriteNoTotalWhenPageOneFailed: nothing was read, so there is
// no count to be a floor of, and zeros would read as every artifact gone.
func TestArtifactsWriteNoTotalWhenPageOneFailed(t *testing.T) {
	t.Parallel()
	f := flakyArtifacts(t, "1", 2)
	points, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("page 1 answered 502 twice and the walk reported success")
	}
	if len(points) != 0 {
		t.Errorf("wrote %d rows from a listing that answered nothing: %v", len(points), points)
	}
}

func TestArtifactsShortPageEndsTheWalk(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/artifacts", "artifacts.json")
	points, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if n := len(f.calls("/repos/octocat/hello-world/actions/artifacts")); n != 1 {
		t.Errorf("made %d requests, a short page ends the walk", n)
	}
	total := only(t, points, "gh_artifact_total")[0]
	if fieldInt(t, total, "count") != 2 || fieldInt(t, total, "walked") != 2 || fieldInt(t, total, "live_bytes") != 204800 {
		t.Errorf("total = %v", total.Fields)
	}
	// Everything GitHub declared was walked, so the live figures are totals.
	if fieldInt(t, total, "live_count") != 1 {
		t.Errorf("total = %v, want the one live artifact", total.Fields)
	}
	live := find(t, points, "gh_artifact", map[string]string{"artifact": "coverage"})
	checkArtifactDemotedTags(t, live)
	if live.Fields["head_branch"] != "main" || fieldInt(t, live, "run_id") != 1000163135 ||
		live.Fields["head_sha"] != "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678" {
		t.Errorf("artifact fields = %v", live.Fields)
	}
	// The retention actually applied, which is what the type comment promised
	// and never stored. GitHub sets expires_at a few seconds short of a whole
	// number of days, so a day of retention must not read as zero.
	if fieldInt(t, live, "retention_days") != 1 {
		t.Errorf("retention_days = %v, want 1 day and not the 90 of the default setting",
			live.Fields["retention_days"])
	}
	if live.Fields["digest"] != "sha256:2e1ce4d604478ef02097867346afc125d33951a2108b26e41f68989cb02c0747" {
		t.Errorf("digest = %v", live.Fields["digest"])
	}
	if want := time.Date(2026, 9, 7, 10, 3, 0, 0, time.UTC); !live.Time.Equal(want) {
		t.Errorf("artifact stamped %s, want created_at %s", live.Time, want)
	}
	old := find(t, points, "gh_artifact", map[string]string{"artifact": "binaries"})
	// Expired and still listed, which GitHub Enterprise Server may do and
	// github.com does between an expiry and the deletion: the row says so by
	// its time and retention_days alone, as the live one does.
	checkArtifactDemotedTags(t, old)
	if old.Fields["head_branch"] != "release/1.2" {
		t.Errorf("expired artifact = %v %v", old.Tags, old.Fields)
	}
	if fieldInt(t, old, "retention_days") != 90 {
		t.Errorf("retention_days = %v", old.Fields["retention_days"])
	}
	// An artifact from before GitHub computed digests carries none, and an
	// empty string field would be a value that reads as a real one.
	if hasField(old, "digest") {
		t.Errorf("digest = %v, want no field at all when the API sends none", old.Fields["digest"])
	}
}

// checkArtifactDemotedTags reads the two values that were tags: the branch,
// a field under a new name so a database holding the old column keeps
// accepting writes, and expiry, which is neither since 2.12.0.
func checkArtifactDemotedTags(t *testing.T, live sink.Point) {
	t.Helper()
	// Expiry happens after the row's own date, so as a tag it opened a second
	// series at the same instant and the artifact counted twice for ever.
	if _, isTag := live.Tags["expired"]; isTag {
		t.Error("expired must be a field, not a tag: the row is dated at creation and expiry comes later")
	}
	if hasField(live, "expired") {
		t.Error("the demoted flag must not reuse the old tag's column name")
	}
	// Nor is it the field live that replaced the tag: true as of the last
	// read on a row dated at creation, it was retired in 2.12.0, once
	// github.com stopped listing what it deletes, and the row's time and
	// retention_days say when GitHub stops holding the file.
	if hasField(live, "live") {
		t.Errorf("artifact fields = %v, want no live, retired in 2.12.0", live.Fields)
	}
	// One branch per pull request, never reused: the same unbounded value the
	// run carries, and a field for the same reason.
	if _, isTag := live.Tags["branch"]; isTag {
		t.Error("branch must be a field, not a tag")
	}
	if hasField(live, "branch") {
		t.Error("the demoted branch must not reuse the old tag's column name")
	}
}

func TestArtifactsDisabledStillWritesATotal(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	points, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	total := only(t, points, "gh_artifact_total")[0]
	if fieldInt(t, total, "count") != 0 || fieldInt(t, total, "walked") != 0 {
		t.Errorf("total = %v", total.Fields)
	}
	if fieldInt(t, total, "live_count") != 0 {
		t.Errorf("total = %v, want nothing live", total.Fields)
	}
}

func TestActionsCacheEntriesNameWhatHoldsTheSpace(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/cache/usage", "actions_cache.json")
	f.file("/repos/octocat/hello-world/actions/caches", "actions_caches.json")

	points, err := Actions{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	entries := only(t, points, "gh_actions_cache_entry")
	if len(entries) != 2 {
		t.Fatalf("got %d cache rows, want one per cache and ref", len(entries))
	}
	// The total says a repository holds twelve gigabytes. Only this says which
	// key holds them, which is what decides what gets evicted.
	big := find(t, points, "gh_actions_cache_entry", map[string]string{"cache": "node-cache-Linux-x64-pnpm"})
	if fieldInt(t, big, "size_bytes") != 344766379 || big.Tags["ref"] != "refs/heads/main" {
		t.Errorf("largest entry = %v %v", big.Tags, big.Fields)
	}
	if fieldInt(t, big, "days_since_use") != 1 {
		t.Errorf("days_since_use = %v", big.Fields["days_since_use"])
	}
	// A snapshot of what is stored now, so a day's sweeps rewrite one row.
	if want := testNow.UTC().Truncate(24 * time.Hour); !big.Time.Equal(want) {
		t.Errorf("entry stamped %s, want the start of the day %s", big.Time, want)
	}
}

// TestActionsJobWithoutARunnerKeepsEveryTag reads a job that never reached a
// runner. GitHub answers an empty runner group and an empty label list for
// those, and an empty tag value is dropped on the way into InfluxDB, so the
// row would land in a series carrying neither tag rather than beside the jobs
// that name both.
//
// Measured on 2026-09-10 over two repositories: 25 of 349 jobs were in this
// state, 20 canceled and 5 skipped.
func TestActionsJobWithoutARunnerKeepsEveryTag(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163135/jobs", "actions_jobs_cancelled.json")
	points, err := Actions{Jobs: true, MaxJobRuns: 1, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	job := find(t, points, "gh_workflow_job", map[string]string{"job_name": "docs"})
	if job.Tags["runner_group"] != noneTag || job.Tags["labels"] != noneTag {
		t.Errorf("a job that never ran must still carry both tags, got %v", job.Tags)
	}
	// Canceled before a runner took it, it ran no steps, and that zero is a
	// fact: only a job that ran to an end has had its steps withheld.
	if !hasField(job, "steps") || fieldInt(t, job, "steps") != 0 {
		t.Errorf("a job canceled before it ran must keep steps 0, got %v", job.Fields)
	}
}

// stepsJobs is a run whose jobs GitHub has stopped serving the steps of, beside
// the two shapes whose count still means what it says: a job that ran and
// lists its steps, and a skipped job, which ran none.
const stepsJobs = `{"total_count": 5, "jobs": [
  {"name": "old-pass", "status": "completed", "conclusion": "success", "run_attempt": 1,
   "started_at": "2026-03-02T10:00:35Z", "completed_at": "2026-03-02T10:03:00Z", "steps": []},
  {"name": "old-fail", "status": "completed", "conclusion": "failure", "run_attempt": 1,
   "started_at": "2026-03-02T10:00:35Z", "completed_at": "2026-03-02T10:02:00Z", "steps": []},
  {"name": "old-timeout", "status": "completed", "conclusion": "timed_out", "run_attempt": 1,
   "started_at": "2026-03-02T10:00:35Z", "completed_at": "2026-03-02T16:00:35Z", "steps": []},
  {"name": "skipped", "status": "completed", "conclusion": "skipped", "run_attempt": 1,
   "started_at": "2026-03-02T10:00:05Z", "completed_at": "2026-03-02T10:00:05Z", "steps": []},
  {"name": "listed", "status": "completed", "conclusion": "success", "run_attempt": 1,
   "started_at": "2026-09-07T10:00:35Z", "completed_at": "2026-09-07T10:03:00Z",
   "steps": [
     {"name": "one", "number": 1, "conclusion": "success", "started_at": "2026-09-07T10:00:35Z", "completed_at": "2026-09-07T10:01:00Z"},
     {"name": "two", "number": 2, "conclusion": "success", "started_at": "2026-09-07T10:01:00Z", "completed_at": "2026-09-07T10:02:50Z"},
     {"name": "three", "number": 3, "conclusion": "success", "started_at": "2026-09-07T10:02:50Z", "completed_at": "2026-09-07T10:03:00Z"}
   ]}
]}`

// TestActionsJobWhoseStepsGitHubDroppedHasNoStepCount reads the one shape where
// an empty steps list is not a fact about the job. Measured on 2026-09-24:
// every job of a run created before about 12 April came back with its times,
// runner and conclusion but an empty steps list, while every later run's jobs
// carried theirs. A job that ran to success, failure or a timeout ran at least
// one step, so zero there is GitHub's retention talking, and written as a
// count it pulls every mean of steps toward zero for as far back as the
// backfill reached. A skipped job runs none (measured: 0 steps), so its zero
// is the truth and stays.
func TestActionsJobWhoseStepsGitHubDroppedHasNoStepCount(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs.json")
	f.handle("/repos/octocat/hello-world/actions/runs/1000163135/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(stepsJobs))
	})
	points, err := Actions{Jobs: true, MaxJobRuns: 1, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	for _, name := range []string{"old-pass", "old-fail", "old-timeout"} {
		job := find(t, points, "gh_workflow_job", map[string]string{"job_name": name})
		if hasField(job, "steps") {
			t.Errorf("%s ran and lists no steps, yet wrote steps %v", name, job.Fields["steps"])
		}
		// Only the count goes: the job is still a job, with its duration.
		if !hasField(job, "duration_seconds") {
			t.Errorf("%s lost its duration with its steps: %v", name, job.Fields)
		}
	}
	for name, want := range map[string]int64{"skipped": 0, "listed": 3} {
		job := find(t, points, "gh_workflow_job", map[string]string{"job_name": name})
		if !hasField(job, "steps") {
			t.Errorf("%s wrote no steps, want %d", name, want)
			continue
		}
		if got := fieldInt(t, job, "steps"); got != want {
			t.Errorf("%s wrote steps %d, want %d", name, got, want)
		}
	}
	if n := len(only(t, points, "gh_workflow_step")); n != 3 {
		t.Errorf("got %d step points, want the 3 the listed job carries", n)
	}
}

// TestOnlyAJobThatRanToAnEndHasItsEmptyStepsWithheld holds stepsWithheld to
// its contract over every conclusion the jobs endpoint documents, and the
// empty one a null decodes to. The fixtures carry five of them, so a withheld
// set widened to neutral or action_required would pass every other test,
// and a job whose zero may be the truth would silently lose its count.
func TestOnlyAJobThatRanToAnEndHasItsEmptyStepsWithheld(t *testing.T) {
	t.Parallel()
	withheld := map[string]bool{"success": true, "failure": true, "timed_out": true}
	// GitHub's spelling, assembled because the linter's dictionary is American
	// and would correct it to a value no job carries.
	cancelledJob := "cancel" + "led"
	for _, conclusion := range []string{
		"success", "failure", "timed_out", "neutral", cancelledJob, "skipped", "action_required", "",
		// A run's conclusion and a check suite's, never a job's. They stand
		// for one GitHub may add: nothing says such a job ran a step, so its
		// zero is kept until somebody measures otherwise.
		"startup_failure", "stale",
	} {
		if got := stepsWithheld(conclusion, 0); got != withheld[conclusion] {
			t.Errorf("an empty steps list concluded %q: withheld %v, want %v", conclusion, got, withheld[conclusion])
		}
		// A listed step is GitHub still serving them, whatever the job did.
		if stepsWithheld(conclusion, 1) {
			t.Errorf("a job concluded %q that lists a step had its count withheld", conclusion)
		}
	}
}

// runsListing serves a run listing of as many completed runs as finished says,
// one per instant, and fails the pages fails names.
func runsListing(t *testing.T, finished []time.Time, fails map[string]int) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if code := fails[q.Get("page")]; code != 0 {
			http.Error(w, "{}", code)
			return
		}
		per, _ := strconv.Atoi(q.Get("per_page"))
		page, _ := strconv.Atoi(q.Get("page"))
		rows := []map[string]any{}
		for i := (page - 1) * per; i < page*per && i < len(finished); i++ {
			rows = append(rows, map[string]any{
				"id": i + 1, "run_attempt": 1, "path": "ci.yml", "status": "completed", "conclusion": "success",
				"created_at": finished[i], "run_started_at": finished[i], "updated_at": finished[i],
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(finished), "workflow_runs": rows})
	})
	return f
}

// TestActionsKeepsTheNewestRunsAndDropsTheOldBehindThem: a page of a hundred
// asked for in order to reach back to the last run must not write the old runs
// it happens to hold. The newest few are kept however old, as every pass keeps
// them, and an old run that was run again inside the window is inside it.
func TestActionsKeepsTheNewestRunsAndDropsTheOldBehindThem(t *testing.T) {
	t.Parallel()
	since := testNow.Add(-6 * time.Hour)
	finished := make([]time.Time, 80)
	for i := range finished {
		finished[i] = since.AddDate(0, 0, -40).Add(-time.Duration(i) * time.Hour)
	}
	finished[70] = testNow.Add(-time.Hour)
	for _, tc := range []struct{ older, want int }{{0, 80}, {30, 31}, {75, 75}, {200, 80}} {
		f := runsListing(t, finished, nil)
		points, err := Actions{Since: since, Older: tc.older}.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		runs := only(t, points, "gh_workflow_run")
		if len(runs) != tc.want {
			t.Errorf("older %d: %d runs, want %d", tc.older, len(runs), tc.want)
		}
		if !slices.ContainsFunc(runs, func(p sink.Point) bool { return p.Time.Equal(finished[70]) }) {
			t.Errorf("older %d: the run that was run again is not there", tc.older)
		}
	}
}

// TestActionsKeepsThePagesBeforeTheOneThatFailed: the runs of the pages that
// were read are written, with their jobs and the repository's total, and the
// failure says that the listing is what failed.
func TestActionsKeepsThePagesBeforeTheOneThatFailed(t *testing.T) {
	t.Parallel()
	finished := make([]time.Time, 150)
	for i := range finished {
		finished[i] = testNow.Add(-time.Duration(i) * time.Minute)
	}
	f := runsListing(t, finished, map[string]int{"2": http.StatusBadGateway})
	points, err := Actions{Walk: Walk{Pages: -1}, Since: testNow.AddDate(0, 0, -1)}.Collect(ctx(t), f.Client, testRepo, testNow)
	unread, ok := errors.AsType[*RunsUnreadError](err)
	if !ok || !strings.Contains(unread.Error(), "502") {
		t.Fatalf("err = %v, want the listing's 502", err)
	}
	if runs, totals := len(only(t, points, "gh_workflow_run")), len(only(t, points, "gh_workflow_run_total")); runs != 100 || totals != 1 {
		t.Errorf("%d runs and %d totals, want page 1's 100 and one", runs, totals)
	}

	f = runsListing(t, finished, map[string]int{"1": http.StatusBadGateway})
	points, err = Actions{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if _, ok = errors.AsType[*RunsUnreadError](err); !ok || len(points) != 0 {
		t.Errorf("page 1 refused: %d points and %v", len(points), err)
	}
}

// TestActionsAsksForNoJobsOnceTheListingLostTheClient: a listing cut short by
// the token leaves the runs it read, and asks nothing more with that token.
func TestActionsAsksForNoJobsOnceTheListingLostTheClient(t *testing.T) {
	t.Parallel()
	finished := make([]time.Time, 150)
	for i := range finished {
		finished[i] = testNow.Add(-time.Duration(i) * time.Minute)
	}
	f := runsListing(t, finished, map[string]int{"2": http.StatusUnauthorized})
	points, err := Actions{Jobs: true, Walk: Walk{Pages: -1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil || len(only(t, points, "gh_workflow_run")) != 100 {
		t.Errorf("err %v and %d points, want page 1's runs and the 401", err, len(points))
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1/jobs")) + len(f.calls("/repos/octocat/hello-world/actions/cache/usage")); n != 0 {
		t.Errorf("%d more requests after the listing was refused", n)
	}
}

// TestActionsSaysWhenItNeverAskedForSomeJobs: a run that was asked and refused
// alone is not one of them, and neither is an old run, which only the newest
// page of a quiet repository holds.
func TestActionsSaysWhenItNeverAskedForSomeJobs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  int
		refuses int
		since   time.Duration
		want    bool
	}{
		{"one run refused, the rest answered", http.StatusNotImplemented, 1, 10 * time.Hour, false},
		{"three runs refused, two never asked", http.StatusNotImplemented, 3, 10 * time.Hour, true},
		{"three runs refused, the two behind them old", http.StatusNotImplemented, 3, 150 * time.Minute, false},
		{"the token refused at the only run since", http.StatusUnauthorized, 1, 30 * time.Minute, true},
		{"the token refused at an old run", http.StatusUnauthorized, 1, -time.Hour, false},
	} {
		f := newFixtureServer(t)
		all := make([]runRow, 5)
		for i := range all {
			all[i] = runRow{
				ID: int64(50 - i), RunAttempt: 1, Status: "completed", Conclusion: "success",
				UpdatedAt: testNow.Add(-time.Duration(i) * time.Hour),
			}
			if i < tc.refuses {
				f.status(fmt.Sprintf("/repos/octocat/hello-world/actions/runs/%d/jobs", all[i].ID), tc.status, "no")
			}
		}
		a := Actions{Jobs: true, Since: testNow.Add(-tc.since)}
		_, _, err := a.runPoints(ctx(t), f.Client, testRepo, all, nil, true)
		unasked, got := errors.AsType[*JobsUnaskedError](err)
		if got != tc.want {
			t.Errorf("%s: %t, want %t (%v)", tc.name, got, tc.want, err)
		}
		if got && (!strings.Contains(unasked.Error(), strconv.Itoa(tc.status)) || runAlone(unasked) != (tc.status >= 500)) {
			t.Errorf("%s: the failure behind it is lost: %v", tc.name, unasked)
		}
	}
}
