package collect

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// expiry is GitHub's 30 days of waiting for approval, and the 8 s it took to
// expire microsoft/vscode run 42569215048 past them (2026-12-09).
const expiry = 30*24*time.Hour + 8*time.Second

// noJobs answers the job listing of one run with what GitHub answered for
// the expired run: no job of any attempt.
func (f *heldFake) noJobs(id int64) {
	f.handle(fmt.Sprintf("%s/%d/jobs", runsPath, id), func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"total_count":0,"jobs":[]}`)
	})
}

// joblessPass is one pass with the memory a runner hands every pass.
func joblessPass(t *testing.T, f *heldFake, held []HeldRun, expanded map[RunKey]time.Time, jobless map[RunKey]bool, now time.Time) []sink.Point {
	t.Helper()
	a := Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Held: held, Holding: &Holding{}}
	points, err := a.Collect(ctx(t), f.Client, testRepo, now)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	return points
}

// TestARunNobodyApprovedRanNothing: a held run GitHub expired is written as
// the failure it reports, saying that it ran no job, with no duration, where
// earlier releases wrote a failure lasting 30 days. The next pass, which lists no job again, writes the same row from
// what the memory kept: Elasticsearch replaces a document whole, and a row
// without the field would be a failure there again.
func TestARunNobodyApprovedRanNothing(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	created := testNow.Add(-expiry - time.Hour)
	ended := created.Add(expiry)
	expired := runJSON(waitingRun, 1, "completed", "failure", created, created, ended)
	f.run(waitingRun, expired, 0)
	f.noJobs(waitingRun)
	expanded, jobless := map[RunKey]time.Time{}, map[RunKey]bool{}
	held := []HeldRun{{ID: waitingRun, Repo: testRepo.FullName, Created: created}}

	rows := runRows(joblessPass(t, f, held, expanded, jobless, testNow), waitingRun)
	if len(rows) != 1 {
		t.Fatalf("%d rows of the expired run, want 1", len(rows))
	}
	row := rows[0]
	if row.Tags["conclusion"] != "failure" || !row.Time.Equal(ended) {
		t.Errorf("written as %s at %s, want GitHub's failure at its expiry %s", row.Tags["conclusion"], row.Time, ended)
	}
	if row.Fields["jobless"] != true {
		t.Errorf("jobless is %v, want true: the run ran no job", row.Fields["jobless"])
	}
	if d, ok := row.Fields["duration_seconds"]; ok {
		t.Errorf("a run that ran nothing lasted %v s", d)
	}
	if !jobless[RunKey{ID: waitingRun, Attempt: 1}] {
		t.Errorf("the memory does not keep what the listing answered: %v", jobless)
	}

	// The listing shows it from now on, as it does on a quiet repository.
	f.listing = []string{expired}
	again := runRows(joblessPass(t, f, nil, expanded, jobless, testNow.Add(15*time.Minute)), waitingRun)
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, waitingRun))); n != 1 {
		t.Errorf("its jobs were listed %d times, want once", n)
	}
	if len(again) != 1 || again[0].Fields["jobless"] != true {
		t.Fatalf("the pass after wrote %v, want the same row saying it ran no job", again)
	}
	if _, ok := again[0].Fields["duration_seconds"]; ok {
		t.Error("the pass after gave the run its 30 days back")
	}
}

// TestOnlyAFailureThatRanNothingLosesItsDuration: a run that listed a job is
// jobless false and keeps its duration, and so does a run canceled before any
// job, and startup_failure, which runJobless leaves to the conclusion they
// have. A listing that names only another attempt's jobs ran nothing of this
// one. Every row carries the field, which is what makes the column exist in
// every store from the first pass on.
func TestOnlyAFailureThatRanNothingLosesItsDuration(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-2 * time.Hour)
	end := start.Add(10 * time.Minute)
	f.listing = []string{
		runJSON(1000163201, 1, "completed", "failure", start, start, end),
		runJSON(1000163202, 1, "completed", "cancel"+"led", start, start, end), // spelled as GitHub does, which the linter does not
		runJSON(1000163203, 1, "completed", "startup_failure", start, start, end),
		runJSON(1000163204, 2, "completed", "failure", start, start, end),
	}
	f.jobs(1000163201, 1, start, end)
	f.noJobs(1000163202)
	f.noJobs(1000163203)
	f.jobs(1000163204, 1, start, end)
	points := joblessPass(t, f, nil, map[RunKey]time.Time{}, map[RunKey]bool{}, testNow)
	for id, want := range map[int64]struct {
		jobless, lasted bool
	}{
		1000163201: {false, true},
		1000163202: {false, true},
		1000163203: {false, true},
		1000163204: {true, false},
	} {
		rows := runRows(points, id)
		if len(rows) != 1 {
			t.Fatalf("%d: %d rows", id, len(rows))
		}
		_, lasted := rows[0].Fields["duration_seconds"]
		if rows[0].Fields["jobless"] != want.jobless || lasted != want.lasted {
			t.Errorf("%d (%s): jobless %v and a duration %v, want %v and %v", id, rows[0].Tags["conclusion"],
				rows[0].Fields["jobless"], lasted, want.jobless, want.lasted)
		}
	}
}

// TestAFailedRunRememberedWithoutItsAnswerIsListedOnce: a cache file of an
// earlier release remembers runs whose jobs it wrote and not what the listing
// answered. A failure among them is listed again, once, since it may be one
// that ran nothing; a success is not asked, and is written jobless false,
// which is all the field says of a run that did not fail. Production's four
// held runs of jmrplens/TFG-TFM_EPS were listed by 2.10.0 while they waited,
// under the attempt they will fail in.
func TestAFailedRunRememberedWithoutItsAnswerIsListedOnce(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-2 * time.Hour)
	end := start.Add(10 * time.Minute)
	f.listing = []string{
		runJSON(1000163301, 1, "completed", "failure", start, start, end),
		finishedJSON(1000163302, end),
	}
	f.noJobs(1000163301)
	f.jobs(1000163302, 1, start, end)
	expanded := map[RunKey]time.Time{{ID: 1000163301, Attempt: 1}: start, {ID: 1000163302, Attempt: 1}: start}
	jobless := map[RunKey]bool{}
	for range 2 {
		points := joblessPass(t, f, nil, expanded, jobless, testNow)
		if rows := runRows(points, 1000163301); len(rows) != 1 || rows[0].Fields["jobless"] != true {
			t.Errorf("the failure was written as %v, want it to say it ran no job", rows)
		}
		if rows := runRows(points, 1000163302); len(rows) != 1 || rows[0].Fields["jobless"] != false {
			t.Errorf("the success was written as %v, want jobless false", rows)
		}
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163301))); n != 1 {
		t.Errorf("the remembered failure was listed %d times over two passes, want once", n)
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163302))); n != 0 {
		t.Errorf("the remembered success was listed %d times", n)
	}
}

// TestABackfillThatReadsNoJobsStillAsksAFailure: a backfill told not to read
// jobs lists the jobs of a failure nobody told it about, for whether it ran
// anything, and writes none of them; a failure the memory holds is not asked,
// and a success is not asked either. Without the listing the failure that ran
// nothing was written back as a failure lasting its whole wait, which
// Elasticsearch, replacing the document whole, kept.
func TestABackfillThatReadsNoJobsStillAsksAFailure(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-2 * time.Hour)
	end := start.Add(10 * time.Minute)
	f.listing = []string{
		runJSON(1000163401, 1, "completed", "failure", start, start, end),
		runJSON(1000163402, 1, "completed", "failure", start, start, end),
		runJSON(1000163403, 1, "completed", "failure", start, start, end),
		finishedJSON(1000163404, end),
	}
	f.noJobs(1000163401)
	f.jobs(1000163403, 1, start, end)
	f.jobs(1000163404, 1, start, end)
	jobless := map[RunKey]bool{{ID: 1000163402, Attempt: 1}: true}
	a := Actions{Jobs: false, Jobless: jobless, Walk: Walk{Pages: 1}}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{1000163401: true, 1000163402: true, 1000163403: false, 1000163404: false} {
		rows := runRows(points, id)
		if len(rows) != 1 || rows[0].Fields["jobless"] != want {
			t.Errorf("%d was written as %v, want jobless %v", id, rows, want)
			continue
		}
		if _, lasted := rows[0].Fields["duration_seconds"]; lasted == want {
			t.Errorf("%d: a duration %v with jobless %v", id, lasted, want)
		}
	}
	for id, want := range map[int64]int{1000163401: 1, 1000163402: 0, 1000163403: 1, 1000163404: 0} {
		if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, id))); n != want {
			t.Errorf("%d listed %d times, want %d", id, n, want)
		}
	}
	if jobs := byMeasurement(points)["gh_workflow_job"]; len(jobs) != 0 {
		t.Errorf("a backfill told not to read jobs wrote %d", len(jobs))
	}
	if !jobless[RunKey{ID: 1000163401, Attempt: 1}] {
		t.Errorf("the memory does not keep what the listing answered: %v", jobless)
	}
}

// TestAFailureWaitsForItsListing is what a failure's row waited for before it
// was written. Its listing answered 502 twice: the run has no row in that
// pass and stays held, and the next pass, whose listing answers, writes the
// one row, saying it ran no job. Written in the first pass, it was a failure
// lasting 30 days that the exporter counted, and kept counting, beside the
// row of the second, which it counted again as a run that ran nothing.
func TestAFailureWaitsForItsListing(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	created := testNow.Add(-expiry - time.Hour)
	ended := created.Add(expiry)
	f.run(waitingRun, runJSON(waitingRun, 1, "completed", "failure", created, created, ended), 0)
	listing := fmt.Sprintf("%s/%d/jobs", runsPath, waitingRun)
	f.status(listing, http.StatusBadGateway, "boom")
	expanded, jobless := map[RunKey]time.Time{}, map[RunKey]bool{}
	held := []HeldRun{{ID: waitingRun, Repo: testRepo.FullName, Created: created}}

	h := &Holding{}
	a := Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Held: held, Holding: h}
	first, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("the listing answered 502 and the pass did not fail")
	}
	if rows := runRows(first, waitingRun); len(rows) != 0 {
		t.Fatalf("the failure was written before its listing answered: %v", rows)
	}
	if slices.Contains(h.Released, waitingRun) || len(h.Expired) != 0 || len(h.Final) != 0 {
		t.Fatalf("the run was let go with no row: %+v", h)
	}

	f.noJobs(waitingRun)
	second := joblessPass(t, f, held, expanded, jobless, testNow.Add(15*time.Minute))
	rows := runRows(second, waitingRun)
	if len(rows) != 1 || rows[0].Fields["jobless"] != true {
		t.Fatalf("the pass whose listing answered wrote %v, want one row saying it ran no job", rows)
	}
	if _, lasted := rows[0].Fields["duration_seconds"]; lasted {
		t.Error("the run that ran nothing was given a duration")
	}

	rd := sink.NewReducer()
	var series []string
	for _, pass := range [][]sink.Point{first, second} {
		gauges, _ := rd.Reduce(pass)
		for _, g := range gauges {
			if g.Measurement == "gh_workflow_runs" && g.Tags["conclusion"] == "failure" {
				series = append(series, g.Tags["jobless"])
			}
		}
	}
	if len(series) != 1 || series[0] != "true" {
		t.Errorf("the exporter counted the run in the series %q, want only the one of runs that ran nothing", series)
	}
}

// TestAFailureIsNotWrittenWhenNoListingMayBeAsked: a token refused by the
// listing of an earlier run stops the listings of the pass, and a failure
// behind it, inside the window, is left for the next pass with the error that
// says jobs were left unasked, which keeps the pass after a stop from being
// marked.
func TestAFailureIsNotWrittenWhenNoListingMayBeAsked(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-time.Hour)
	end := start.Add(10 * time.Minute)
	f.listing = []string{
		finishedJSON(1000163501, end.Add(time.Minute)),
		runJSON(1000163502, 1, "completed", "failure", start, start, end),
	}
	f.status(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163501), http.StatusUnauthorized, "bad credentials")
	f.noJobs(1000163502)
	a := Actions{Since: testNow.Add(-2 * time.Hour), Jobs: true, Expanded: map[RunKey]time.Time{}, Jobless: map[RunKey]bool{}, Walk: Walk{Pages: 1}}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if _, unasked := errors.AsType[*JobsUnaskedError](err); !unasked {
		t.Errorf("the pass answered %v, want a *JobsUnaskedError", err)
	}
	if rows := runRows(points, 1000163502); len(rows) != 0 {
		t.Errorf("the failure nobody asked about was written: %v", rows)
	}
	if rows := runRows(points, 1000163501); len(rows) != 1 {
		t.Errorf("the success was written %d times, want once whatever its listing answered", len(rows))
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163502))); n != 0 {
		t.Errorf("the failure was listed %d times after the token was refused", n)
	}
}

// TestAFailureWhoseListingIsRefusedIsHeldUntilWritten: a failure of the pages
// whose job listing answers 502 twice has no row in that pass, and is held,
// so that a later pass asks about it on its own once the pages no longer show
// it, as they did not within the hour on a busy repository. Waiting for the
// next pass's pages, it was lost for good when the refusal outlasted them:
// GitHub refused one run's listing for 41 hours (2026-11-24 to 26).
func TestAFailureWhoseListingIsRefusedIsHeldUntilWritten(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-time.Hour)
	end := start.Add(10 * time.Minute)
	const failed = int64(1000163601)
	failure := runJSON(failed, 1, "completed", "failure", start, start, end)
	f.listing = []string{failure}
	listing := fmt.Sprintf("%s/%d/jobs", runsPath, failed)
	f.status(listing, http.StatusBadGateway, "boom")
	expanded, jobless := map[RunKey]time.Time{}, map[RunKey]bool{}

	h := &Holding{}
	a := Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Holding: h}
	first, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("the listing answered 502 and the pass did not fail")
	}
	if rows := runRows(first, failed); len(rows) != 0 {
		t.Fatalf("the failure was written before its listing answered: %v", rows)
	}
	if len(h.Unwritten) != 1 || h.Unwritten[0].ID != failed || !h.Unwritten[0].Created.Equal(start) {
		t.Fatalf("held %+v, want the failure whose listing answered 502", h.Unwritten)
	}

	// The pages have moved on, and the listing answers.
	f.listing = []string{finishedJSON(1000163602, testNow)}
	f.run(failed, failure, 0)
	f.noJobs(failed)
	later := testNow.Add(3 * time.Hour)
	held := h.Unwritten
	h = &Holding{}
	a = Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Held: held, Holding: h}
	second, err := a.Collect(ctx(t), f.Client, testRepo, later)
	if err != nil {
		t.Fatal(err)
	}
	rows := runRows(second, failed)
	if len(rows) != 1 || rows[0].Fields["jobless"] != true {
		t.Fatalf("the pass whose listing answered wrote %v, want one row saying it ran no job", rows)
	}
	if f.asked(failed) != 1 {
		t.Errorf("the held failure was asked about %d times, want once", f.asked(failed))
	}
	if !slices.Contains(h.Released, failed) || len(h.Unwritten) != 0 {
		t.Errorf("held %+v, want the failure released once written", h)
	}
}

// TestAHeldFailurePastItsLifetimeWaitsForItsListing: a held run past the
// lifetime of a run that answers failure, and whose job listing answers 502,
// is kept held rather than let go with no row; the pass whose listing answers
// writes it and lets it go. Let go unwritten, a run that 2.10.0 wrote had no
// row in any store.
func TestAHeldFailurePastItsLifetimeWaitsForItsListing(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	created := testNow.Add(-36 * 24 * time.Hour)
	ended := created.Add(expiry)
	f.run(waitingRun, runJSON(waitingRun, 1, "completed", "failure", created, created, ended), 0)
	f.status(fmt.Sprintf("%s/%d/jobs", runsPath, waitingRun), http.StatusBadGateway, "boom")
	held := []HeldRun{{ID: waitingRun, Repo: testRepo.FullName, Created: created}}
	expanded, jobless := map[RunKey]time.Time{}, map[RunKey]bool{}

	h := &Holding{}
	a := Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Held: held, Holding: h}
	first, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("the listing answered 502 and the pass did not fail")
	}
	if rows := runRows(first, waitingRun); len(rows) != 0 {
		t.Fatalf("written before its listing answered: %v", rows)
	}
	if len(h.Expired) != 0 || len(h.Final) != 0 || len(h.Released) != 0 || len(h.Unwritten) != 0 {
		t.Fatalf("the failure past its lifetime was let go with no row: %+v", h)
	}

	f.noJobs(waitingRun)
	h = &Holding{}
	a = Actions{Jobs: true, Expanded: expanded, Jobless: jobless, Walk: Walk{Pages: 1}, Held: held, Holding: h}
	second, err := a.Collect(ctx(t), f.Client, testRepo, testNow.Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if rows := runRows(second, waitingRun); len(rows) != 1 || rows[0].Fields["jobless"] != true {
		t.Fatalf("the pass whose listing answered wrote %v, want one row saying it ran no job", rows)
	}
	if !slices.Equal(h.Final, []int64{waitingRun}) || len(h.Expired) != 0 {
		t.Errorf("%+v, want the run final once written", h)
	}
}

// TestOnlyAFailureIsEverJobless: a startup_failure runs no job either, a
// workflow file GitHub could not start, and is the failure of that file,
// which the dashboards count among the failures beside failure and timed_out.
// So whatever its listing named, no conclusion but failure is jobless: on
// 2026-12-09 none of production's 358 startup_failure rows was.
func TestOnlyAFailureIsEverJobless(t *testing.T) {
	t.Parallel()
	for _, conclusion := range []string{
		"success", "failure", "timed_out", "startup_failure", "cancel" + "led", "skipped",
		"action_required", "neutral", "stale",
	} {
		for _, none := range []bool{false, true} {
			want := none && conclusion == "failure"
			if got := runJobless(&runRow{Conclusion: conclusion}, none); got != want {
				t.Errorf("%s, a listing naming no job %v: jobless %v, want %v", conclusion, none, got, want)
			}
		}
	}
}

// TestRunsLeftUnaskedByTheCallerAreAPrintableFailure: told by Collect not to
// ask any listing, runPoints leaves a failure unwritten with a
// *JobsUnaskedError whose cause is the caller's and not its own. Printed, as
// every failure of a sweep is, it panicked.
func TestRunsLeftUnaskedByTheCallerAreAPrintableFailure(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-time.Hour)
	end := start.Add(10 * time.Minute)
	all := []runRow{{
		ID: 1000163502, RunAttempt: 1, Status: "completed", Conclusion: "failure",
		CreatedAt: start, RunStartedAt: start, UpdatedAt: end,
	}}
	a := Actions{Since: testNow.Add(-2 * time.Hour), Jobs: true, Expanded: map[RunKey]time.Time{}, Jobless: map[RunKey]bool{}, Walk: Walk{Pages: 1}}
	_, _, err := a.runPoints(ctx(t), f.Client, testRepo, all, nil, false)
	unasked, ok := errors.AsType[*JobsUnaskedError](err)
	if !ok {
		t.Fatalf("the pass answered %v, want a *JobsUnaskedError", err)
	}
	if got := errors.Join(errors.New("run listing refused"), unasked).Error(); !strings.Contains(got, "job listings stopped") {
		t.Errorf("printed %q", got)
	}
}
