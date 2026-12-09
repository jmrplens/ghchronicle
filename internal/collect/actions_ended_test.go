package collect

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// movedRun is run 27159651385 of jmrplens/pe-mcp-intraweb as GitHub listed it
// on 2026-12-08: a run of 58 s on 2026-06-08 whose updated_at was moved to
// 2026-12-05, and which 2.9.0 stored a second time there with a
// duration_seconds of 15,568,722.
func movedRun() runRow {
	return runRow{
		ID: 27159651385, RunAttempt: 1, Status: "completed", Conclusion: "success",
		Path:         "dynamic/dependabot/update-graph",
		CreatedAt:    time.Date(2026, 6, 8, 18, 50, 13, 0, time.UTC),
		RunStartedAt: time.Date(2026, 6, 8, 18, 50, 13, 0, time.UTC),
		UpdatedAt:    time.Date(2026, 12, 5, 23, 28, 55, 0, time.UTC),
	}
}

const movedTiming = "/repos/octocat/hello-world/actions/runs/27159651385/timing"

// runPoint is the one gh_workflow_run point of a run.
func runPoint(t *testing.T, points []sink.Point) sink.Point {
	t.Helper()
	runs := only(t, points, "gh_workflow_run")
	if len(runs) != 1 {
		t.Fatalf("%d run points, want 1", len(runs))
	}
	return runs[0]
}

// TestARunGitHubMovedIsDatedWhereItFinished: the timing GitHub fixed when the
// run ended puts the row back on the instant it was first written at, the
// one 2.9.0 stored before the move, with the duration it really had.
func TestARunGitHubMovedIsDatedWhereItFinished(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle(movedTiming, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"billable":{"UBUNTU":{"total_ms":0,"jobs":1}},"run_duration_ms":58000}`))
	})
	all := []runRow{movedRun()}
	points, _, err := Actions{}.runPoints(ctx(t), f.Client, testRepo, all, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	run := runPoint(t, points)
	if want := time.Date(2026, 6, 8, 18, 51, 11, 0, time.UTC); !run.Time.Equal(want) {
		t.Errorf("the moved run is dated %s, want %s, where it finished", run.Time, want)
	}
	if got := fieldInt(t, run, "duration_seconds"); got != 58 {
		t.Errorf("duration_seconds = %d, want 58", got)
	}
}

// TestOnlyARunThatLastedLongerThanARunCanIsAskedItsTiming: a run of twenty
// hours, which is what a matrix waiting for runners looks like, and one of
// exactly 35 days are what they say they are, and cost nothing.
func TestOnlyARunThatLastedLongerThanARunCanIsAskedItsTiming(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world/actions/runs/", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a run that lasted no longer than a run can was asked its timing")
		http.Error(w, "{}", http.StatusNotFound)
	})
	for _, lasted := range []time.Duration{74202 * time.Second, runLifetime} {
		r := movedRun()
		r.UpdatedAt = r.RunStartedAt.Add(lasted)
		points, _, err := Actions{}.runPoints(ctx(t), f.Client, testRepo, []runRow{r}, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		run := runPoint(t, points)
		if !run.Time.Equal(r.UpdatedAt) || fieldInt(t, run, "duration_seconds") != int64(lasted.Seconds()) {
			t.Errorf("a run of %s is dated %s with %v, want updated_at and its duration", lasted, run.Time, run.Fields["duration_seconds"])
		}
	}
}

// TestAMovedRunWhoseTimingIsRefusedKeepsItsRowWithoutADuration: the endpoint
// GitHub said is closing down answering 404, 410 or any other 4xx but a 401 is
// not a failure. The row stays where 2.9.0 put it, without the duration nobody
// can tell, and a refusal is not asked again within the day.
func TestAMovedRunWhoseTimingIsRefusedKeepsItsRowWithoutADuration(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusNotFound, http.StatusGone, http.StatusBadRequest, http.StatusUnprocessableEntity} {
		f := newFixtureServer(t)
		f.status(movedTiming, code, "gone")
		a := Actions{Refusals: &Refusals{}}
		for range 2 {
			points, _, err := a.runPoints(ctx(t), f.Client, testRepo, []runRow{movedRun()}, nil, true)
			if err != nil {
				t.Fatalf("%d: %v, want no failure", code, err)
			}
			run := runPoint(t, points)
			if !run.Time.Equal(movedRun().UpdatedAt) {
				t.Errorf("%d: dated %s, want updated_at", code, run.Time)
			}
			if d, ok := run.Fields["duration_seconds"]; ok {
				t.Errorf("%d: duration_seconds %v written for a run whose duration is not known", code, d)
			}
		}
		if n := len(f.calls(movedTiming)); n != 1 {
			t.Errorf("%d: timing asked %d times over two passes, want once", code, n)
		}
	}
}

// TestAMovedRunWhoseTimingFailedIsAFailure: a 502 that a second request met
// too is said, and the run gets no row rather than one at updated_at that the
// next pass would leave beside the right one; the run behind it is still
// asked. A 401 or a spent budget stops the timing of the runs behind it from
// being asked at all, and none of them gets a row either.
func TestAMovedRunWhoseTimingFailedIsAFailure(t *testing.T) {
	t.Parallel()
	second := movedRun()
	second.ID = 27159651384
	const secondTiming = "/repos/octocat/hello-world/actions/runs/27159651384/timing"
	f := newFixtureServer(t)
	f.status(movedTiming, http.StatusBadGateway, "no")
	f.handle(secondTiming, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"run_duration_ms":58000}`))
	})
	points, _, err := Actions{}.runPoints(ctx(t), f.Client, testRepo, []runRow{movedRun(), second}, nil, true)
	if status, ok := errors.AsType[*ghapi.StatusError](err); !ok || status.Code != http.StatusBadGateway {
		t.Fatalf("err = %v, want the 502", err)
	}
	if run := runPoint(t, points); run.Fields["run_id"] != second.ID {
		t.Errorf("the row written is run %v, want only %d, whose timing answered", run.Fields["run_id"], second.ID)
	}
	if n := len(f.calls(secondTiming)); n != 1 {
		t.Errorf("the run behind a failure about that run alone was asked %d times, want once", n)
	}

	for _, code := range []int{http.StatusUnauthorized, http.StatusAccepted} {
		f = newFixtureServer(t)
		f.status(movedTiming, code, "no")
		points, _, err = Actions{Refusals: &Refusals{}}.runPoints(ctx(t), f.Client, testRepo, []runRow{movedRun(), second}, nil, true)
		if err == nil {
			t.Errorf("a %d at the timing was not said", code)
		}
		if runs := byMeasurement(points)["gh_workflow_run"]; len(runs) != 0 {
			t.Errorf("%d: %d rows written for runs whose end is not known, want none", code, len(runs))
		}
		if n := len(f.calls(secondTiming)); n != 0 {
			t.Errorf("%d: the run behind it was asked its timing %d times", code, n)
		}
	}
}

// TestAMovedRunIsStoredOnceWhateverItsTimingFirstAnswered: a timing that
// fails once, the client's retry included, and answers on the next pass
// leaves the run at one instant. Up to the fix of this, the first pass wrote
// it at updated_at and the second where it finished, and both rows stayed.
func TestAMovedRunIsStoredOnceWhateverItsTimingFirstAnswered(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	asked := 0
	f.handle(movedTiming, func(w http.ResponseWriter, _ *http.Request) {
		if asked++; asked <= 2 {
			http.Error(w, `{"message":"no"}`, http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"run_duration_ms":58000}`))
	})
	a := Actions{Refusals: &Refusals{}}
	instants := map[time.Time]bool{}
	for pass := range 2 {
		points, _, err := a.runPoints(ctx(t), f.Client, testRepo, []runRow{movedRun()}, nil, true)
		if (err != nil) != (pass == 0) {
			t.Fatalf("pass %d: err = %v", pass, err)
		}
		for _, p := range byMeasurement(points)["gh_workflow_run"] {
			instants[p.Time] = true
		}
	}
	if want := time.Date(2026, 6, 8, 18, 51, 11, 0, time.UTC); len(instants) != 1 || !instants[want] {
		t.Errorf("the run was stored at %v, want at %s alone", instants, want)
	}
}

// TestARunListingCutByItsCeilingSaysSo: a burst of runs since Since longer
// than the ceiling is said, with how many runs the listing held; a walk that
// Since or a short page ended says nothing.
func TestARunListingCutByItsCeilingSaysSo(t *testing.T) {
	t.Parallel()
	finished := make([]time.Time, 100)
	for i := range finished {
		finished[i] = testNow.Add(-time.Duration(i) * time.Minute)
	}
	for _, tc := range []struct {
		name  string
		since time.Duration
		pages int
		cut   int
	}{
		{"the ceiling inside the window", 3 * time.Hour, 2, 60},
		{"the window inside the ceiling", 45 * time.Minute, 2, 0},
		{"the listing ends first", 3 * time.Hour, 5, 0},
	} {
		f := runsListing(t, finished, nil)
		cut := 0
		a := Actions{Since: testNow.Add(-tc.since), PerPage: 30, Walk: Walk{Pages: tc.pages}, Cut: func(n int) { cut = n }}
		if _, err := a.Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if cut != tc.cut {
			t.Errorf("%s: cut said %d, want %d", tc.name, cut, tc.cut)
		}
	}
}

// TestABurstLongerThanSevenPagesIsReadToTheWindow is 2026-11-14 in
// jmrplens/gitlab-mcp-server: 235 runs that finished in nine minutes, behind
// older ones that finished before the window. At an ordinary sweep's pages of
// thirty and its ceiling, the walk reads every run of the burst and stops at
// the first page whose oldest run is past the window; seven pages, the bound
// up to 2.9.0, left the oldest 25 without a row.
func TestABurstLongerThanSevenPagesIsReadToTheWindow(t *testing.T) {
	t.Parallel()
	finished := make([]time.Time, 300)
	for i := range finished {
		finished[i] = testNow.Add(-time.Duration(i) * 2 * time.Second)
		if i >= 235 {
			finished[i] = testNow.Add(-3 * time.Hour)
		}
	}
	for _, tc := range []struct{ pages, runs, requests int }{{7, 210, 7}, {34, 240, 8}} {
		f := runsListing(t, finished, nil)
		cut := 0
		a := Actions{Since: testNow.Add(-2 * time.Hour), PerPage: 30, Walk: Walk{Pages: tc.pages}, Cut: func(n int) { cut = n }}
		points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		if runs := only(t, points, "gh_workflow_run"); len(runs) != tc.runs {
			t.Errorf("%d pages: %d runs, want %d", tc.pages, len(runs), tc.runs)
		}
		if n := len(f.calls("/repos/octocat/hello-world/actions/runs")); n != tc.requests {
			t.Errorf("%d pages: %d run list requests, want %d", tc.pages, n, tc.requests)
		}
		if (cut != 0) != (tc.pages == 7) {
			t.Errorf("%d pages: cut said %d", tc.pages, cut)
		}
	}
}
