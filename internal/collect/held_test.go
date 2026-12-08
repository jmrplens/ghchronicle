package collect

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

const (
	runsPath   = "/repos/octocat/hello-world/actions/runs"
	waitingRun = int64(1000163140)
)

// waitingCreated is when the run waiting for approval was opened: a fork's
// pull request two days before the sweep.
var waitingCreated = testNow.Add(-48 * time.Hour)

// runJSON is one run as GitHub lists and answers it, from the fields that
// decide whether it is held.
func runJSON(id int64, attempt int, status, conclusion string, created, started, updated time.Time) string {
	c := "null"
	if conclusion != "" {
		c = fmt.Sprintf("%q", conclusion)
	}
	return fmt.Sprintf(`{"id":%d,"run_attempt":%d,"run_number":140,"name":"CI","path":".github/workflows/ci.yml",`+
		`"event":"pull_request","status":%q,"conclusion":%s,"head_branch":"patch-1",`+
		`"head_sha":"d4e5f60718293a4b5c6d7e8f9012345678901a2b","head_repository":{"full_name":"someone/hello-world"},`+
		`"actor":{"login":"someone"},"triggering_actor":{"login":"someone"},`+
		`"created_at":%q,"run_started_at":%q,"updated_at":%q}`,
		id, attempt, status, c, created.Format(time.RFC3339), started.Format(time.RFC3339), updated.Format(time.RFC3339))
}

// waitingJSON is the run waiting for approval, as the listing shows it.
func waitingJSON(id int64, created time.Time) string {
	return runJSON(id, 1, "completed", "action_required", created, created, created)
}

// finishedJSON is a run of the account's own that ran and succeeded.
func finishedJSON(id int64, ended time.Time) string {
	return runJSON(id, 1, "completed", "success", ended.Add(-5*time.Minute), ended.Add(-4*time.Minute), ended)
}

// heldFake serves a run listing, the day's listing of the runs waiting and
// each run by id, with whatever the test puts in them.
type heldFake struct {
	*fixtureServer
	listing []string
	waiting []string
}

func newHeldFake(t *testing.T) *heldFake {
	t.Helper()
	f := &heldFake{fixtureServer: newFixtureServer(t)}
	f.handle(runsPath, func(w http.ResponseWriter, r *http.Request) {
		rows := f.listing
		if r.URL.Query().Get("status") == "action_required" {
			rows = f.waiting
		}
		if r.URL.Query().Get("page") != "1" {
			rows = nil
		}
		fmt.Fprintf(w, `{"total_count":%d,"workflow_runs":[%s]}`, len(rows), strings.Join(rows, ","))
	})
	return f
}

// run answers one run by id, or with a status.
func (f *heldFake) run(id int64, body string, status int) {
	path := fmt.Sprintf("%s/%d", runsPath, id)
	f.handle(path, func(w http.ResponseWriter, _ *http.Request) {
		if status != 0 {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"message":%q}`, http.StatusText(status))
			return
		}
		_, _ = fmt.Fprint(w, body)
	})
}

// jobs answers the job listing of one run with one job of the attempt given.
func (f *heldFake) jobs(id int64, attempt int, started, completed time.Time) {
	f.handle(fmt.Sprintf("%s/%d/jobs", runsPath, id), func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"total_count":1,"jobs":[{"id":2000000140,"run_id":%d,"run_attempt":%d,"name":"build",`+
			`"status":"completed","conclusion":"success","created_at":%q,"started_at":%q,"completed_at":%q,`+
			`"runner_name":"GitHub Actions 1","runner_group_name":"GitHub Actions","labels":["ubuntu-latest"],"steps":[]}]}`,
			id, attempt, started.Format(time.RFC3339), started.Format(time.RFC3339), completed.Format(time.RFC3339))
	})
}

func (f *heldFake) asked(id int64) int { return len(f.calls(fmt.Sprintf("%s/%d", runsPath, id))) }

// collectHeld runs one pass with the runs held given, and what it did with them.
func collectHeld(t *testing.T, f *heldFake, held []HeldRun, seed bool, now time.Time) ([]sink.Point, *Holding, error) {
	t.Helper()
	h := &Holding{}
	a := Actions{Jobs: true, Expanded: map[RunKey]time.Time{}, Walk: Walk{Pages: 1}, Held: held, Seed: seed, Holding: h}
	points, err := a.Collect(ctx(t), f.Client, testRepo, now)
	checkPoints(t, points)
	return points, h, err
}

// runRows is the gh_workflow_run points of one run.
func runRows(points []sink.Point, id int64) []sink.Point {
	var out []sink.Point
	for _, p := range points {
		if p.Measurement == "gh_workflow_run" && p.Own == id {
			out = append(out, p)
		}
	}
	return out
}

func heldOnce(id int64) []HeldRun {
	return []HeldRun{{ID: id, Repo: testRepo.FullName, Created: waitingCreated}}
}

// TestARunWaitingForApprovalIsHeld: a run the listing shows completed with the
// conclusion action_required has not run. It gets no row and no job listing,
// and is handed to the runner to hold, beside a run that ran, which is written
// as ever.
func TestARunWaitingForApprovalIsHeld(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	f.listing = []string{finishedJSON(1000163139, testNow.Add(-time.Hour)), waitingJSON(waitingRun, waitingCreated)}
	f.jobs(1000163139, 1, testNow.Add(-70*time.Minute), testNow.Add(-time.Hour))
	points, h, err := collectHeld(t, f, nil, false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if rows := runRows(points, waitingRun); len(rows) != 0 {
		t.Errorf("the run waiting for approval was written: %v", rows)
	}
	if len(runRows(points, 1000163139)) != 1 {
		t.Error("the run that ran was not written beside it")
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, waitingRun))); n != 0 {
		t.Errorf("the jobs of the run waiting were listed %d times", n)
	}
	want := []HeldRun{{ID: waitingRun, Repo: testRepo.FullName, Created: waitingCreated}}
	if !slices.Equal(h.Held, want) {
		t.Errorf("held %v, want %v", h.Held, want)
	}
	if f.asked(waitingRun) != 0 {
		t.Error("a run the listing just answered for was asked about again")
	}
}

// TestAHeldRunApprovedIsWrittenAtItsNewAttempt: approved, the run starts a new
// attempt, which is what GitHub answers for the run by id, and its jobs are of
// that attempt. It is written once, where the attempt finished, with its jobs,
// and released.
func TestAHeldRunApprovedIsWrittenAtItsNewAttempt(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	started, ended := testNow.Add(-40*time.Minute), testNow.Add(-30*time.Minute)
	f.run(waitingRun, runJSON(waitingRun, 2, "completed", "success", waitingCreated, started, ended), 0)
	f.jobs(waitingRun, 2, started, ended)
	points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	rows := runRows(points, waitingRun)
	if len(rows) != 1 {
		t.Fatalf("%d rows of the approved run, want 1", len(rows))
	}
	row := rows[0]
	if !row.Time.Equal(ended) || fieldInt(t, row, "attempt") != 2 || row.Tags["conclusion"] != "success" ||
		fieldInt(t, row, "duration_seconds") != 600 {
		t.Errorf("the approved run was written as %v at %s, want attempt 2 success of 600 s at %s", row.Fields, row.Time, ended)
	}
	if jobs := byMeasurement(points)["gh_workflow_job"]; len(jobs) != 1 || jobs[0].Tags["attempt"] != "2" {
		t.Errorf("the approved run's jobs: %v", jobs)
	}
	if !slices.Equal(h.Released, []int64{waitingRun}) || len(h.Held) != 0 {
		t.Errorf("released %v and held %v, want the run released", h.Released, h.Held)
	}
}

// TestAHeldRunWhoseApprovedAttemptIsRunningStaysHeld: approved, the new
// attempt is queued or running, so the run has no end yet. Dropped then, it
// would never be written, since no pass asks about it again.
func TestAHeldRunWhoseApprovedAttemptIsRunningStaysHeld(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"queued", "in_progress"} {
		f := newHeldFake(t)
		f.run(waitingRun, runJSON(waitingRun, 2, status, "", waitingCreated, testNow.Add(-time.Minute), testNow), 0)
		points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
		if err != nil {
			t.Fatal(err)
		}
		if len(runRows(points, waitingRun)) != 0 || len(h.Released)+len(h.Final)+len(h.Expired)+len(h.Gone) != 0 {
			t.Errorf("%s: written %v, holding %+v; want it held as it was", status, runRows(points, waitingRun), h)
		}
		if f.asked(waitingRun) != 1 {
			t.Errorf("%s: asked about %d times, want once", status, f.asked(waitingRun))
		}
	}
}

// TestAHeldRunClosedIsWrittenAtItsFailure: a pull request closed without an
// approval concludes the same attempt failure, dated at the close and lasting
// the whole wait, as 38829850762 did: 49,479 s.
func TestAHeldRunClosedIsWrittenAtItsFailure(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	closed := waitingCreated.Add(49479 * time.Second)
	f.run(waitingRun, runJSON(waitingRun, 1, "completed", "failure", waitingCreated, waitingCreated, closed), 0)
	f.jobs(waitingRun, 1, closed, closed)
	points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	rows := runRows(points, waitingRun)
	if len(rows) != 1 {
		t.Fatalf("%d rows of the closed run, want 1", len(rows))
	}
	if row := rows[0]; !row.Time.Equal(closed) || row.Tags["conclusion"] != "failure" ||
		fieldInt(t, row, "attempt") != 1 || fieldInt(t, row, "duration_seconds") != 49479 {
		t.Errorf("the closed run was written as %v %v at %s, want attempt 1 failure of 49479 s at %s", row.Tags, row.Fields, row.Time, closed)
	}
	if !slices.Equal(h.Released, []int64{waitingRun}) {
		t.Errorf("released %v", h.Released)
	}
}

// TestAHeldRunThatIsGoneIsDropped: a run deleted while it waited answers 404,
// and ran nothing, so it is let go with no row. 410 says the same. Neither is
// a failure of the pass.
func TestAHeldRunThatIsGoneIsDropped(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		f := newHeldFake(t)
		f.run(waitingRun, "", status)
		points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
		if err != nil {
			t.Errorf("%d: %v", status, err)
		}
		if len(runRows(points, waitingRun)) != 0 || !slices.Equal(h.Gone, heldOnce(waitingRun)) || len(h.Released) != 0 {
			t.Errorf("%d: written %v, gone %v", status, runRows(points, waitingRun), h.Gone)
		}
	}
}

// TestAHeldRunThatFailsToAnswerStaysHeld: a 502 the client met twice is about
// that request alone. The run is held as it was, the failure is the pass's as
// a job listing's is, and every other run is still written.
func TestAHeldRunThatFailsToAnswerStaysHeld(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	f.listing = []string{finishedJSON(1000163139, testNow.Add(-time.Hour))}
	f.jobs(1000163139, 1, testNow.Add(-70*time.Minute), testNow.Add(-time.Hour))
	f.run(waitingRun, "", http.StatusBadGateway)
	points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
	if err == nil || !runAlone(err) {
		t.Errorf("the failure was %v, want the run's own", err)
	}
	if len(runRows(points, 1000163139)) != 1 || len(only(t, points, "gh_workflow_job")) != 1 {
		t.Error("the other run, or its jobs, was not written")
	}
	if len(h.Released)+len(h.Final)+len(h.Expired)+len(h.Gone) != 0 {
		t.Errorf("a run that did not answer was let go: %+v", h)
	}
}

// TestAHeldRunPastARunsLifetimeIsAskedOnceAndDropped: GitHub ends any run at
// 35 days, so a run held past them is asked one last time. Concluded, it is
// written and let go; still waiting, or answered nothing that ran, it is let
// go with no row. A run past them the pass could not ask is held until one
// can.
func TestAHeldRunPastARunsLifetimeIsAskedOnceAndDropped(t *testing.T) {
	t.Parallel()
	created := testNow.Add(-runLifetime - time.Hour)
	held := []HeldRun{{ID: waitingRun, Repo: testRepo.FullName, Created: created}}

	f := newHeldFake(t)
	f.run(waitingRun, waitingJSON(waitingRun, created), 0)
	points, h, err := collectHeld(t, f, held, false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 0 || !slices.Equal(h.Expired, held) || f.asked(waitingRun) != 1 {
		t.Errorf("still waiting past its lifetime: written %v, expired %v, asked %d times",
			runRows(points, waitingRun), h.Expired, f.asked(waitingRun))
	}

	f = newHeldFake(t)
	closed := created.Add(30 * 24 * time.Hour)
	f.run(waitingRun, runJSON(waitingRun, 1, "completed", "failure", created, created, closed), 0)
	f.jobs(waitingRun, 1, closed, closed)
	points, h, err = collectHeld(t, f, held, false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 1 || !slices.Equal(h.Final, []int64{waitingRun}) || len(h.Released) != 0 {
		t.Errorf("concluded past its lifetime: written %v, final %v, released %v", runRows(points, waitingRun), h.Final, h.Released)
	}

	// The run listing refuses the token, which is about every request.
	f = newHeldFake(t)
	f.listing = []string{finishedJSON(1000163139, testNow.Add(-time.Hour))}
	f.status(runsPath, http.StatusUnauthorized, "Bad credentials")
	_, h, _ = collectHeld(t, f, held, false, testNow)
	if len(h.Expired)+len(h.Final) != 0 || f.asked(waitingRun) != 0 {
		t.Errorf("a run nobody could ask about was let go: %+v, asked %d times", h, f.asked(waitingRun))
	}

	// The listing itself counts as the ask: past its lifetime and listed
	// still waiting, it is let go without a request of its own.
	f = newHeldFake(t)
	f.listing = []string{waitingJSON(waitingRun, created)}
	_, h, err = collectHeld(t, f, held, false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Expired, held) || len(h.Held) != 0 || f.asked(waitingRun) != 0 {
		t.Errorf("listed past its lifetime: expired %v, held %v, asked %d times", h.Expired, h.Held, f.asked(waitingRun))
	}
}

// TestAHeldRunTheListingShowsConcludedIsReleased: approved while it is still on
// the pages a pass reads, the run is listed at its new attempt and written from
// the listing, without a request of its own.
func TestAHeldRunTheListingShowsConcludedIsReleased(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	started, ended := testNow.Add(-40*time.Minute), testNow.Add(-30*time.Minute)
	f.listing = []string{runJSON(waitingRun, 2, "completed", "success", waitingCreated, started, ended)}
	f.jobs(waitingRun, 2, started, ended)
	points, h, err := collectHeld(t, f, heldOnce(waitingRun), false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 1 || !slices.Equal(h.Released, []int64{waitingRun}) || f.asked(waitingRun) != 0 {
		t.Errorf("written %v, released %v, asked %d times", runRows(points, waitingRun), h.Released, f.asked(waitingRun))
	}
}

// TestTheDaysListingSeedsTheHeldRuns: the day's listing of the runs waiting
// holds the ones no page showed, each once, and a run it names that was held
// already is not asked about again. A run waiting past a run's lifetime is
// not held: it could only be let go at its next ask.
func TestTheDaysListingSeedsTheHeldRuns(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	other := waitingRun + 1
	f.listing = []string{waitingJSON(other, waitingCreated)}
	f.waiting = []string{
		waitingJSON(waitingRun, waitingCreated), waitingJSON(other, waitingCreated), waitingJSON(waitingRun+2, waitingCreated),
		waitingJSON(waitingRun+3, testNow.Add(-runLifetime-time.Hour)),
	}
	held := heldOnce(waitingRun)
	points, h, err := collectHeld(t, f, held, true, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(byMeasurement(points)["gh_workflow_run"]) != 0 {
		t.Errorf("a run waiting was written: %v", byMeasurement(points)["gh_workflow_run"])
	}
	want := []HeldRun{
		{ID: other, Repo: testRepo.FullName, Created: waitingCreated},
		{ID: waitingRun + 2, Repo: testRepo.FullName, Created: waitingCreated},
	}
	if !slices.Equal(h.Held, want) || !h.Seeded {
		t.Errorf("held %v seeded %t, want %v seeded", h.Held, h.Seeded, want)
	}
	if f.asked(waitingRun) != 0 {
		t.Error("a held run the day's listing answered for was asked about again")
	}
	var seeds []request
	for _, c := range f.calls(runsPath) {
		if c.Query["status"] == "action_required" {
			seeds = append(seeds, c)
		}
	}
	if len(seeds) != 1 || seeds[0].Query["per_page"] != "100" {
		t.Errorf("the day's listing was asked %d times: %v", len(seeds), seeds)
	}

	// Not asked for, it is not read, and the pass says it was not.
	f = newHeldFake(t)
	_, h, err = collectHeld(t, f, nil, false, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if h.Seeded || len(f.calls(runsPath)) != 1 {
		t.Errorf("seeded %t with %d listings, want the one run listing", h.Seeded, len(f.calls(runsPath)))
	}
}

// approvedAt is the held run approved, its new attempt started and ended
// before testNow, and the path of its job listing.
func approvedAt() (approved string, started, ended time.Time, jobsPath string) {
	started, ended = testNow.Add(-40*time.Minute), testNow.Add(-30*time.Minute)
	return runJSON(waitingRun, 2, "completed", "success", waitingCreated, started, ended),
		started, ended, fmt.Sprintf("%s/%d/jobs", runsPath, waitingRun)
}

// TestAHeldRunWhoseJobListingFailsStaysHeld: a run released is asked about no
// more, so one that concluded off the pages and was written without its jobs
// would lose them for good. It stays held until a pass writes both, and that
// pass writes its row again on the same identity, which is the same row.
func TestAHeldRunWhoseJobListingFailsStaysHeld(t *testing.T) {
	t.Parallel()
	approved, started, ended, jobsPath := approvedAt()
	f := newHeldFake(t)
	f.run(waitingRun, approved, 0)
	f.status(jobsPath, http.StatusBadGateway, "Bad Gateway")
	h := &Holding{}
	a := Actions{Jobs: true, Expanded: map[RunKey]time.Time{}, Walk: Walk{Pages: 1}, Held: heldOnce(waitingRun), Holding: h}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("a job listing that failed twice was not reported")
	}
	if len(runRows(points, waitingRun)) != 1 || len(byMeasurement(points)["gh_workflow_job"]) != 0 {
		t.Fatalf("written %v", points)
	}
	if len(h.Released)+len(h.Final) != 0 || len(a.Expanded) != 0 {
		t.Errorf("released %v, final %v, expanded %v: let go without its jobs", h.Released, h.Final, a.Expanded)
	}

	f.jobs(waitingRun, 2, started, ended)
	h = &Holding{}
	a.Holding = h
	points, err = a.Collect(ctx(t), f.Client, testRepo, testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 1 || len(only(t, points, "gh_workflow_job")) != 1 ||
		!slices.Equal(h.Released, []int64{waitingRun}) {
		t.Errorf("the next pass wrote %v and released %v", points, h.Released)
	}
}

// TestAHeldRunLeftWithoutItsJobsByAnotherRefusalStaysHeld: a refused token met
// asking about another held run stops every job listing after it, so the run
// that concluded is written without its jobs, and stays held for them.
func TestAHeldRunLeftWithoutItsJobsByAnotherRefusalStaysHeld(t *testing.T) {
	t.Parallel()
	const other = waitingRun + 1
	approved, started, ended, _ := approvedAt()
	f := newHeldFake(t)
	f.run(waitingRun, approved, 0)
	f.jobs(waitingRun, 2, started, ended)
	f.run(other, "", http.StatusUnauthorized)
	held := append(heldOnce(waitingRun), HeldRun{ID: other, Repo: testRepo.FullName, Created: waitingCreated})
	points, h, _ := collectHeld(t, f, held, false, testNow)
	if len(runRows(points, waitingRun)) != 1 || len(byMeasurement(points)["gh_workflow_job"]) != 0 {
		t.Fatalf("written %v", points)
	}
	if len(h.Released) != 0 {
		t.Errorf("released %v without its jobs", h.Released)
	}
}

// TestAHeldRunIsReleasedWithItsRowWhenJobsAreNotRead: with backfill.jobs off
// no run has jobs to wait for, and the row is all there is.
func TestAHeldRunIsReleasedWithItsRowWhenJobsAreNotRead(t *testing.T) {
	t.Parallel()
	approved, _, _, _ := approvedAt()
	f := newHeldFake(t)
	f.run(waitingRun, approved, 0)
	h := &Holding{}
	a := Actions{Jobs: false, Walk: Walk{Pages: 1}, Held: heldOnce(waitingRun), Holding: h}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 1 || !slices.Equal(h.Released, []int64{waitingRun}) {
		t.Errorf("written %v, released %v", runRows(points, waitingRun), h.Released)
	}
}

// TestAHeldRunWhoseJobsWereWrittenBeforeIsReleased: jobs an earlier pass wrote
// are not listed again, and the run is released with its row.
func TestAHeldRunWhoseJobsWereWrittenBeforeIsReleased(t *testing.T) {
	t.Parallel()
	approved, _, _, jobsPath := approvedAt()
	f := newHeldFake(t)
	f.run(waitingRun, approved, 0)
	h := &Holding{}
	expanded := map[RunKey]time.Time{{ID: waitingRun, Attempt: 2}: testNow.Add(-time.Hour)}
	a := Actions{Jobs: true, Expanded: expanded, Walk: Walk{Pages: 1}, Held: heldOnce(waitingRun), Holding: h}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(runRows(points, waitingRun)) != 1 || !slices.Equal(h.Released, []int64{waitingRun}) {
		t.Errorf("written %v, released %v", runRows(points, waitingRun), h.Released)
	}
	if n := len(f.calls(jobsPath)); n != 0 {
		t.Errorf("jobs already written were listed %d times", n)
	}
}
