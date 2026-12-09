package collect

import (
	"fmt"
	"net/http"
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

// TestARunNobodyApprovedRanNothing is item 15 of 2.11.0's pending list: a
// held run GitHub expired is written as the failure it reports, saying that
// it ran no job, with no duration, where 2.11.0 wrote a failure lasting 30
// days. The next pass, which lists no job again, writes the same row from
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
// job, which runJobless leaves to the conclusion it has, as it does
// startup_failure. A listing that names only another attempt's jobs ran
// nothing of this one.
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
		1000163202: {true, true},
		1000163203: {true, true},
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
// that ran nothing; a success is written without the field and not asked.
// Production's four held runs of jmrplens/TFG-TFM_EPS were listed by 2.10.0
// while they waited, under the attempt they will fail in.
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
		if rows := runRows(points, 1000163302); len(rows) != 1 || rows[0].Fields["jobless"] != nil {
			t.Errorf("the success was written as %v, want no jobless field", rows)
		}
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163301))); n != 1 {
		t.Errorf("the remembered failure was listed %d times over two passes, want once", n)
	}
	if n := len(f.calls(fmt.Sprintf("%s/%d/jobs", runsPath, 1000163302))); n != 0 {
		t.Errorf("the remembered success was listed %d times", n)
	}
}

// TestARunWhoseJobsWereNotReadSaysNothing: a pass that reads no jobs, a
// backfill told not to, writes no jobless field for a run it was never told
// about, and the one the memory holds as it was told.
func TestARunWhoseJobsWereNotReadSaysNothing(t *testing.T) {
	t.Parallel()
	f := newHeldFake(t)
	start := testNow.Add(-2 * time.Hour)
	end := start.Add(10 * time.Minute)
	f.listing = []string{
		runJSON(1000163401, 1, "completed", "failure", start, start, end),
		runJSON(1000163402, 1, "completed", "failure", start, start, end),
	}
	a := Actions{Jobs: false, Jobless: map[RunKey]bool{{ID: 1000163402, Attempt: 1}: true}, Walk: Walk{Pages: 1}}
	points, err := a.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if rows := runRows(points, 1000163401); len(rows) != 1 || rows[0].Fields["jobless"] != nil ||
		rows[0].Fields["duration_seconds"] == nil {
		t.Errorf("the run nobody listed was written as %v, want its duration and no jobless field", rows)
	}
	if rows := runRows(points, 1000163402); len(rows) != 1 || rows[0].Fields["jobless"] != true ||
		rows[0].Fields["duration_seconds"] != nil {
		t.Errorf("the run the memory holds was written as %v, want it to say it ran nothing", rows)
	}
}
