package run

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// heldID is the run of heldFake that waits for approval, and heldRepoID the id
// of the one repository, o/n, under which held_runs keeps it.
const (
	heldID     = int64(7000)
	heldRepoID = int64(4242)
	heldKeyOf  = "4242"
)

// heldFake serves o/n: a run of its own that finished half an hour after
// heldID was created, and heldID, which waits for approval until the test
// says otherwise.
type heldFake struct {
	mu sync.Mutex
	// now is the pass's clock, which the approved attempt and its job end
	// an hour before.
	now     time.Time
	created time.Time
	// state is what heldID answers by id: "waiting", "approved", or a status
	// code as a string. listed puts it on the run listing too, still waiting.
	state  string
	listed bool
	asked  int
	seeds  int
	// jobsDown answers every job listing 502.
	jobsDown bool
	// ended, when set, is where the approved attempt and its job ended,
	// instead of an hour before the pass.
	ended time.Time
}

// end is where the approved attempt and its job ended.
func (f *heldFake) end() time.Time {
	if !f.ended.IsZero() {
		return f.ended
	}
	return f.now.Add(-time.Hour)
}

func (f *heldFake) set(state string, listed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state, f.listed = state, listed
}

func (f *heldFake) counts() (asked, seeds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked, f.seeds
}

func (f *heldFake) run(id int64, attempt int, status, conclusion string, created, updated time.Time) string {
	return fmt.Sprintf(`{"id":%d,"run_attempt":%d,"path":"ci.yml","event":"pull_request","status":%q,"conclusion":%q,`+
		`"created_at":%q,"run_started_at":%q,"updated_at":%q}`, id, attempt, status, conclusion,
		created.Format(time.RFC3339), created.Format(time.RFC3339), updated.Format(time.RFC3339))
}

func (f *heldFake) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	waiting := f.run(heldID, 1, "completed", "action_required", f.created, f.created)
	switch path := req.URL.Path; {
	case strings.HasSuffix(path, "/jobs") && f.jobsDown:
		http.Error(w, `{"message":"Bad Gateway"}`, http.StatusBadGateway)
	case strings.HasSuffix(path, "/jobs"):
		fmt.Fprintf(w, `{"jobs":[{"name":"b","status":"completed","conclusion":"success","run_attempt":2,`+
			`"started_at":%q,"completed_at":%q}]}`, f.end().Format(time.RFC3339), f.end().Format(time.RFC3339))
	case path == "/repos/o/n/actions/runs" && req.URL.Query().Get("status") == "action_required":
		f.seeds++
		if f.state == "waiting" {
			fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[%s]}`, waiting)
			return
		}
		_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
	case path == "/repos/o/n/actions/runs":
		rows := []string{f.run(heldID-1, 1, "completed", "success", f.created.Add(time.Minute), f.created.Add(30*time.Minute))}
		if f.listed && f.state == "waiting" {
			rows = append(rows, waiting)
		}
		fmt.Fprintf(w, `{"total_count":%d,"workflow_runs":[%s]}`, len(rows), strings.Join(rows, ","))
	case path == fmt.Sprintf("/repos/o/n/actions/runs/%d", heldID):
		f.asked++
		switch f.state {
		case "waiting":
			_, _ = fmt.Fprint(w, waiting)
		case "approved":
			_, _ = fmt.Fprint(w, f.run(heldID, 2, "completed", "success", f.created, f.end()))
		default:
			var code int
			_, _ = fmt.Sscan(f.state, &code)
			http.Error(w, `{"message":"no"}`, code)
		}
	default:
		http.NotFound(w, req)
	}
}

// heldRunner is a runner of actions alone over o/n, served by fake.
func heldRunner(t *testing.T, fake *heldFake, s sink.Sink) *Runner {
	t.Helper()
	r := sweepRunner(t, fake.serve)
	r.Cfg.Every = everyOnly("actions")
	r.Cfg.Every.Families["actions"] = "15m"
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{{ID: heldRepoID, Owner: "o", Name: "n", FullName: "o/n"}}
	r.Sinks = []sink.Sink{s}
	return r
}

// heldPass is one pass of actions at now.
func heldPass(t *testing.T, r *Runner, fake *heldFake, now time.Time) {
	t.Helper()
	fake.mu.Lock()
	fake.now = now
	fake.mu.Unlock()
	passAt(t, r, now)
}

func isHeld(r *Runner) bool {
	for _, run := range r.State.HeldRuns[heldKeyOf] {
		if run.ID == heldID {
			return true
		}
	}
	return false
}

// rowsOf counts the rows of heldID a sink was handed, and of them the ones
// that say it waited.
func rowsOf(s *runsSink) int {
	n := 0
	for id := range s.runs["o/n"] {
		if strings.Contains(id, "action_required") {
			return -1
		}
		n++
	}
	return n
}

// TestAHeldRunIsReleasedOnlyOnceEverySinkTookItsRow: a run held for approval
// is written once it concludes, and kept held while a sink refuses the row, so
// the next pass asks again and writes it again. No day lets it go, as a day
// does the family's own mark: the family is marked after a day of refusals and
// the run is still held, and let go at the first pass the sink takes the row.
func TestAHeldRunIsReleasedOnlyOnceEverySinkTookItsRow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: now.Add(-48 * time.Hour), state: "waiting", listed: true}
	got := newRunsSink()
	r := heldRunner(t, fake, got)
	heldPass(t, r, fake, now)
	if !isHeld(r) || rowsOf(got) != 1 {
		t.Fatalf("waiting: held %t, %d rows stored (want the run of its own alone)", isHeld(r), rowsOf(got))
	}

	fake.set("approved", false)
	got.down = true
	// The second is the pass after a stop, which has a day of its own before
	// it is marked whatever it lost; the third is past both days.
	for _, at := range []time.Duration{time.Hour, 3 * time.Hour, 28 * time.Hour} {
		heldPass(t, r, fake, now.Add(at))
		if !isHeld(r) {
			t.Fatalf("%s on: the run was let go while the sink refused its row", at)
		}
	}
	if !r.State.LastRun["actions"].Equal(now.Add(28 * time.Hour)) {
		t.Errorf("the family was not marked after a day of refusals: %s", r.State.LastRun["actions"])
	}
	got.down = false
	heldPass(t, r, fake, now.Add(29*time.Hour))
	if isHeld(r) {
		t.Error("the run is still held after the sink took its row")
	}
	if n := rowsOf(got); n != 2 {
		t.Errorf("%d rows stored, want the run of its own and the approved one", n)
	}
	asked, _ := fake.counts()
	heldPass(t, r, fake, now.Add(30*time.Hour))
	if again, _ := fake.counts(); again != asked {
		t.Errorf("a run let go was asked about again: %d asks, then %d", asked, again)
	}
}

// TestAHeldRunIsReleasedOnlyWithItsJobs: approved off the pages while its job
// listing answers 502, the run's row is written and its jobs are not. Let go
// then, no pass would ask about it again and its jobs would never be stored;
// held, the next pass asks again, writes the same row and lists the jobs.
func TestAHeldRunIsReleasedOnlyWithItsJobs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: now.Add(-48 * time.Hour), state: "waiting", ended: now.Add(-time.Hour)}
	got := newRunsSink()
	r := heldRunner(t, fake, got)
	r.State.HeldRuns[heldKeyOf] = []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}
	fake.set("approved", false)
	fake.mu.Lock()
	fake.jobsDown = true
	fake.mu.Unlock()
	heldPass(t, r, fake, now)
	if !isHeld(r) {
		t.Fatal("let go with its jobs unlisted")
	}
	fake.mu.Lock()
	fake.jobsDown = false
	fake.mu.Unlock()
	for _, at := range []time.Duration{time.Hour, 2 * time.Hour} {
		heldPass(t, r, fake, now.Add(at))
	}
	if isHeld(r) {
		t.Error("still held once its row and jobs were written")
	}
	if got.jobs == 0 {
		t.Error("the approved run's jobs were never stored")
	}
	if n := rowsOf(got); n != 2 {
		t.Errorf("%d rows stored, want the run of its own and the approved one", n)
	}
}

// TestHeldRunsDoNotLeaveTheActionsPassUnmarked: the pass after a stop is left
// unmarked for what it could not read, and a run held for approval is none of
// that, even when asking about it failed: its row is not lost by marking, the
// next pass asks about it again.
func TestHeldRunsDoNotLeaveTheActionsPassUnmarked(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"waiting", "502"} {
		now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
		fake := &heldFake{created: now.Add(-48 * time.Hour), state: state}
		r := heldRunner(t, fake, newRunsSink())
		r.State.HeldRuns[heldKeyOf] = []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}
		r.State.Mark("actions", now.Add(-12*time.Hour))
		heldPass(t, r, fake, now)
		if !r.State.LastRun["actions"].Equal(now) {
			t.Errorf("%s: the pass after a stop was left unmarked", state)
		}
		if !isHeld(r) {
			t.Errorf("%s: the run was let go", state)
		}
	}
}

// TestABackfillRecordsWhatItHeld: a backfill reads every run, the waiting ones
// among them, holds them as a sweep does and keeps them in the state file,
// with and without a checkpoint. It reads no day's listing, having read
// everything that listing would.
func TestABackfillRecordsWhatItHeld(t *testing.T) {
	t.Parallel()
	for _, checkpoint := range []bool{false, true} {
		now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
		fake := &heldFake{created: now.Add(-48 * time.Hour), state: "waiting", listed: true}
		got := newRunsSink()
		r := heldRunner(t, fake, got)
		r.Backfill, r.BackfillSince = true, now.AddDate(0, -1, 0)
		if checkpoint {
			progress, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r.Cfg, ""), now)
			if err != nil {
				t.Fatal(err)
			}
			r.Progress = progress
		}
		heldPass(t, r, fake, now)
		_, seeds := fake.counts()
		if !isHeld(r) || rowsOf(got) != 1 || seeds != 0 {
			t.Errorf("checkpoint %t: held %t, %d rows, %d day's listings; want held, the run of its own, none",
				checkpoint, isHeld(r), rowsOf(got), seeds)
		}
	}
}

// TestAHeldRunIsLetGoAtTheLifetimeOfARun: GitHub ends any run at 35 days, its
// waits included. A run still waiting is held and asked about every pass up
// to then, let go at the first pass past them, and not held again although
// the day's listing still names it.
func TestAHeldRunIsLetGoAtTheLifetimeOfARun(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: created, state: "waiting", listed: true}
	r := heldRunner(t, fake, newRunsSink())
	now := created.Add(time.Hour)
	for ; now.Sub(created) <= 35*24*time.Hour; now = now.Add(24 * time.Hour) {
		heldPass(t, r, fake, now)
		if !isHeld(r) {
			t.Fatalf("let go %s after it was created, before a run's lifetime", now.Sub(created))
		}
		fake.set("waiting", false)
	}
	heldPass(t, r, fake, now)
	if isHeld(r) {
		t.Errorf("still held %s after it was created", now.Sub(created))
	}
	if _, ok := r.State.HeldRuns[heldKeyOf]; ok {
		t.Error("the repository's entry outlived its last held run")
	}
	_, seeds := fake.counts()
	if seeds != 36 {
		t.Errorf("the day's listing was read %d times in 36 days", seeds)
	}
	heldPass(t, r, fake, now.Add(24*time.Hour))
	if isHeld(r) {
		t.Error("the day's listing held again a run past a run's lifetime")
	}
}

// TestHeldRunsKeptUnderANameMoveToTheID: a run held while the repository's id
// was not known is kept under its name, and moves under the id the first time
// it is known, so a rename after that does not leave it behind.
func TestHeldRunsKeptUnderANameMoveToTheID(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: now.Add(-48 * time.Hour), state: "waiting"}
	r := heldRunner(t, fake, newRunsSink())
	r.State.HeldRuns["o/n"] = []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}
	heldPass(t, r, fake, now)
	if _, ok := r.State.HeldRuns["o/n"]; ok || !isHeld(r) {
		t.Errorf("held runs after the id was known: %v", r.State.HeldRuns)
	}
}

// TestARunHeldForARepositoryNoLongerCollectedIsForgotten: no pass asks about
// the runs of a repository deleted or excluded since they were held, so they
// are dropped from the state file at twice a run's lifetime, and the runs of
// one still collected are left to their own asks.
func TestARunHeldForARepositoryNoLongerCollectedIsForgotten(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: now.Add(-48 * time.Hour), state: "waiting"}
	r := heldRunner(t, fake, newRunsSink())
	r.State.HeldRuns["99"] = []collect.HeldRun{
		{ID: 1, Repo: "o/gone", Created: now.Add(-heldForgotten - time.Hour)},
		{ID: 2, Repo: "o/gone", Created: now.Add(-heldForgotten + time.Hour)},
	}
	r.State.HeldRuns[heldKeyOf] = []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}
	heldPass(t, r, fake, now)
	if gone := r.State.HeldRuns["99"]; len(gone) != 1 || gone[0].ID != 2 {
		t.Errorf("the runs of a repository no longer collected: %v, want the younger one alone", gone)
	}
	if !isHeld(r) {
		t.Error("a run of a repository still collected was let go")
	}
}

// TestARunLeftUnwrittenIsKeptInTheStateFile: a run that concluded and that a
// pass could not write, a failure whose job listing GitHub refused, is kept in
// held_runs as a run waiting for approval is, whatever the sinks said, so that
// a later pass asks about it once the pages no longer show it.
func TestARunLeftUnwrittenIsKeptInTheStateFile(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake := &heldFake{created: now.Add(-time.Hour), state: "waiting"}
	r := heldRunner(t, fake, newRunsSink())
	repo := r.repos[0]
	r.keepHolding(repo, &collect.Holding{Unwritten: []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}}, now)
	if !isHeld(r) {
		t.Errorf("held_runs is %v, want the run left unwritten", r.State.HeldRuns)
	}
}
