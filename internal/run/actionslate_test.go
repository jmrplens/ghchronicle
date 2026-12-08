package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// runsFake serves the runs of repositories named o/n0, o/n1 and so on, newest
// first, each run's id following the instant it finished so that it is the same
// run in a later sweep, and charges every request to a core budget.
type runsFake struct {
	mu    sync.Mutex
	runs  int
	at    func(repo, i int) time.Time
	limit int
	left  int
	// broken answers 502 to a request whose path and query it accepts.
	broken func(uri string) bool

	listings int
	read     map[string]bool
}

func (f *runsFake) serve(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.limit > 0 {
		f.left--
		w.Header().Set("X-RateLimit-Resource", "core")
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(f.limit))
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(f.left))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	}
	if f.broken != nil && f.broken(req.URL.RequestURI()) {
		http.Error(w, "{}", http.StatusBadGateway)
		return
	}
	switch {
	case strings.HasSuffix(req.URL.Path, "/jobs"):
		f.listings++
		_, _ = io.WriteString(w, `{"jobs":[{"name":"b","status":"completed","conclusion":"success","run_attempt":1,`+
			`"started_at":"2026-12-01T00:00:00Z","completed_at":"2026-12-01T00:01:00Z"}]}`)
	case strings.HasSuffix(req.URL.Path, "/actions/runs") && req.URL.Query().Get("status") == "action_required":
		// Every run here succeeded, so none waits for approval, and the
		// day's listing of those is one empty page as GitHub's is.
		_, _ = io.WriteString(w, `{"total_count":0,"workflow_runs":[]}`)
	case strings.HasSuffix(req.URL.Path, "/actions/runs"):
		var repo int
		_, _ = fmt.Sscanf(req.URL.Path, "/repos/o/n%d/actions/runs", &repo)
		if f.read != nil {
			f.read[req.URL.Path] = true
		}
		per, _ := strconv.Atoi(req.URL.Query().Get("per_page"))
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		var out []string
		for i := (page - 1) * per; i < page*per && i < f.runs; i++ {
			at := f.at(repo, i)
			when := at.Format(time.RFC3339)
			out = append(out, fmt.Sprintf(`{"id":%d,"run_attempt":1,"path":"ci.yml","status":"completed","conclusion":"success",`+
				`"created_at":%q,"run_started_at":%q,"updated_at":%q}`, at.Unix()*100+int64(repo), when, when, when))
		}
		_, _ = fmt.Fprintf(w, `{"total_count":%d,"workflow_runs":[%s]}`, f.runs, strings.Join(out, ","))
	default:
		http.NotFound(w, req)
	}
}

// runsSink keeps the distinct runs it was handed by repository, and refuses
// while it is down.
type runsSink struct {
	down   bool
	runs   map[string]map[string]bool
	rows   int
	jobs   int
	reduce *sink.Reducer
	total  int
}

func newRunsSink() *runsSink {
	return &runsSink{runs: map[string]map[string]bool{}, reduce: sink.NewReducer()}
}

func (s *runsSink) Name() string { return "runs" }
func (s *runsSink) Close() error { return nil }

func (s *runsSink) Write(_ context.Context, points []sink.Point) (int, error) {
	if s.down {
		return 0, errors.New("connection refused")
	}
	for _, p := range points {
		if p.Measurement == "gh_workflow_job" {
			s.jobs++
		}
		if p.Measurement != "gh_workflow_run" {
			continue
		}
		s.rows++
		full := p.Tags["full_name"]
		if s.runs[full] == nil {
			s.runs[full] = map[string]bool{}
		}
		s.runs[full][sink.Identity(p)] = true
	}
	gauges, _ := s.reduce.Reduce(points)
	s.total = 0
	for _, p := range gauges {
		if n, ok := p.Fields["total"].(int); ok && p.Measurement == "gh_workflow_runs" {
			s.total += n
		}
	}
	return len(points), nil
}

// runsRunner is a runner of the families named over n repositories of fake.
func runsRunner(t *testing.T, fake *runsFake, n int, s sink.Sink, families ...string) *Runner {
	t.Helper()
	r := sweepRunner(t, fake.serve)
	r.Cfg.Every = everyOnly(families...)
	r.Cfg.Every.Families["actions"] = "15m"
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.Log = slog.New(slog.DiscardHandler)
	r.repos = nil
	for i := range n {
		name := fmt.Sprintf("n%d", i)
		r.repos = append(r.repos, collect.Repo{Owner: "o", Name: name, FullName: "o/" + name})
	}
	r.Sinks = []sink.Sink{s}
	return r
}

func passAt(t *testing.T, r *Runner, now time.Time) {
	t.Helper()
	r.Now = func() time.Time { return now }
	if err := r.repoFamilies(t.Context(), now); err != nil {
		t.Fatal(err)
	}
}

// TestAPassAfterAStopLeavesOldRunsAlone: the pass that reads back to the last
// run asks for pages of a hundred and up to three hundred job listings, so a
// quiet repository had seventy more of its old runs written and listed, and the
// exporter counted seventy month old runs per repository as new.
func TestAPassAfterAStopLeavesOldRunsAlone(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	fake := &runsFake{runs: 500, at: func(_, i int) time.Time { return old.Add(-time.Duration(i) * time.Hour) }}
	got := newRunsSink()
	r := runsRunner(t, fake, 10, got, "actions")
	r.State.Mark("actions", now.Add(-15*time.Minute))
	for range 3 {
		passAt(t, r, now)
		now = now.Add(15 * time.Minute)
	}
	if fake.listings != 300 || got.total != 300 {
		t.Fatalf("the ordinary passes listed the jobs of %d runs and counted %d, want 300 of each", fake.listings, got.total)
	}
	fake.listings, got.rows = 0, 0
	passAt(t, r, now.Add(3*time.Hour))
	if fake.listings != 0 || got.rows != 300 || got.total != 300 {
		t.Errorf("after a stop of three hours: %d job listings, %d rows and a total of %d, want 0, 300 and 300",
			fake.listings, got.rows, got.total)
	}
}

// TestAPassAfterAStopIsTakenAgainWhenItLostRows: no later pass reads those
// runs, so one whose rows a sink refused, or that could not read a repository,
// is not marked as run. A run whose jobs alone are refused has its row and
// holds nothing back.
func TestAPassAfterAStopIsTakenAgainWhenItLostRows(t *testing.T) {
	t.Parallel()
	stopEnd := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		down   bool
		broken string
		marked bool
	}{
		{"nothing fails", false, "", true},
		{"the sink refuses the rows", true, "", false},
		{"one repository cannot be listed", false, "/n1/actions/runs?", false},
		{"one repository cannot be listed to its end", false, "/n1/actions/runs?per_page=100&page=2", false},
		{"one run's jobs are refused", false, fmt.Sprintf("/n1/actions/runs/%d/jobs", stopEnd.Unix()*100+1), true},
	} {
		now, start := stopEnd, stopEnd
		fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) }}
		if tc.broken != "" {
			fake.broken = func(uri string) bool { return strings.Contains(uri, tc.broken) }
		}
		got := newRunsSink()
		got.down = tc.down
		r := runsRunner(t, fake, 3, got, "actions")
		stopped := now.Add(-12 * time.Hour)
		r.State.Mark("actions", stopped)
		passAt(t, r, now)
		if marked := !r.State.LastRun["actions"].Equal(stopped); marked != tc.marked {
			t.Errorf("%s: marked as run %t, want %t", tc.name, marked, tc.marked)
		}
		got.down, fake.broken = false, nil
		for range 2 {
			now = now.Add(15 * time.Minute)
			passAt(t, r, now)
		}
		if r.State.LastRun["actions"] != now {
			t.Errorf("%s: not marked as run once nothing failed", tc.name)
		}
		for _, repo := range r.repos {
			// 148 finished since the stop, and the page they end on is full.
			if n := len(got.runs[repo.FullName]); n < 146 {
				t.Errorf("%s: %d runs of %s stored, want every one of the stop", tc.name, n, repo.FullName)
			}
		}
	}
}

// TestAPassAfterAStopIsNotTakenAgainForEver: what never comes right, a sink
// that refuses old rows or a repository GitHub cannot list, holds the pass
// unmarked for a day. A later stop gets a day of its own.
func TestAPassAfterAStopIsNotTakenAgainForEver(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{true, false} {
		now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
		start := now
		fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) }}
		got := newRunsSink()
		got.down = refused
		if !refused {
			fake.broken = func(uri string) bool { return strings.Contains(uri, "/n1/actions/runs?") }
		}
		r := runsRunner(t, fake, 3, got, "actions")
		r.State.Mark("actions", now.Add(-12*time.Hour))
		for stop := range 2 {
			stopped := r.State.LastRun["actions"]
			first := now
			for r.State.LastRun["actions"].Equal(stopped) && now.Sub(first) < 48*time.Hour {
				// A process of its own each time, as a cron is.
				fresh := runsRunner(t, fake, 3, got, "actions")
				fresh.State = decodeState(stateJSON(t, r.State))
				r = fresh
				passAt(t, r, now)
				now = now.Add(time.Hour)
			}
			// Marked by the pass a day after the first.
			if took := now.Add(-time.Hour).Sub(first); took != 24*time.Hour {
				t.Errorf("refused %t, stop %d: marked as run after %s, want a day", refused, stop, took)
			}
			now = now.Add(60 * time.Hour)
		}
	}
}

// TestAPassThatReadNothingIsNotMarked: a day is no reason to mark a pass that
// wrote no row, whose failed requests cost nothing to make again.
func TestAPassThatReadNothingIsNotMarked(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	fake := &runsFake{broken: func(string) bool { return true }}
	r := runsRunner(t, fake, 3, newRunsSink(), "actions")
	stopped := now.Add(-12 * time.Hour)
	r.State.Mark("actions", stopped)
	for range 60 {
		passAt(t, r, now)
		now = now.Add(time.Hour)
	}
	if !r.State.LastRun["actions"].Equal(stopped) {
		t.Error("a pass in which every repository failed was marked as run")
	}
}

// TestAScheduledRunReachesEveryRepository: -once every week on an account with
// more new runs than one hour's budget lists the jobs of. Every pass stopped at
// the same repository, so the ones behind it never got a row and the families
// after actions never ran.
func TestAScheduledRunReachesEveryRepository(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	state := LoadState(filepath.Join(dir, "state.json"))
	for _, family := range []string{"actions", "artifacts"} {
		state.Mark(family, now.AddDate(0, 0, -7))
	}
	for week := range 4 {
		fake := &runsFake{
			runs: 5000, limit: 5000, left: 5000, read: map[string]bool{},
			at: func(_, i int) time.Time { return now.Add(-time.Duration(i) * 30 * time.Minute) },
		}
		// Something else has used most of the budget in the second week.
		if week == 1 {
			fake.left = 1800
		}
		before := fake.left
		got := newRunsSink()
		r := runsRunner(t, fake, 20, got, "actions", "artifacts")
		r.API.SetReserve(500, false)
		r.Cfg.GitHub.ReserveRate = 500
		r.State, r.CacheFile = state, filepath.Join(dir, "cache.bin")
		// A sweep lists the repositories before any family.
		if _, _, err := r.API.GetJSON(t.Context(), "/repos/o/n0/actions/runs?per_page=1&page=1", &struct{}{}, ""); err != nil {
			t.Fatal(err)
		}
		r.loadCache(now)
		passAt(t, r, now)
		if err := r.SaveCache(); err != nil {
			t.Fatal(err)
		}
		spent := before - fake.left
		if len(got.runs) != 20 || state.LastRun["actions"] != now || state.LastRun["artifacts"] != now || fake.left < 500 {
			t.Errorf("week %d: %d of 20 repositories, actions %s, artifacts %s, %d spent and %d left", week, len(got.runs),
				state.LastRun["actions"].Format(time.DateOnly), state.LastRun["artifacts"].Format(time.DateOnly), spent, fake.left)
		}
		now = now.AddDate(0, 0, 7)
	}
}

// TestTheLoopGoesOnWithTheJobsItLeft: the loop has a next tick, so a pass that
// left jobs for want of budget is taken again there, and it keeps half of the
// hour for everything else each time.
func TestTheLoopGoesOnWithTheJobsItLeft(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	start := now
	fake := &runsFake{
		runs: 5000, limit: 5000, left: 5000,
		at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 30 * time.Minute) },
	}
	got := newRunsSink()
	r := runsRunner(t, fake, 20, got, "actions")
	r.serving = true
	r.Cfg.GitHub.ReserveRate = 500
	if _, _, err := r.API.GetJSON(t.Context(), "/repos/o/n0/actions/runs?per_page=1&page=1", &struct{}{}, ""); err != nil {
		t.Fatal(err)
	}
	stopped := now.AddDate(0, 0, -7)
	r.State.Mark("actions", stopped)
	passAt(t, r, now)
	if len(got.runs) != 20 || !r.State.LastRun["actions"].Equal(stopped) || fake.left < 2000 {
		t.Errorf("first pass: %d of 20 repositories, marked %t, %d left of the hour; want 20, unmarked, and near half",
			len(got.runs), !r.State.LastRun["actions"].Equal(stopped), fake.left)
	}
	// The next hours, at one pass each.
	passes := 1
	for r.State.LastRun["actions"].Equal(stopped) && passes < 10 {
		now, fake.left = now.Add(time.Hour), 5000
		passAt(t, r, now)
		passes++
	}
	// The cap of three hundred a repository a pass: 336 finished in the week.
	if fake.listings < 20*300 || passes > 5 {
		t.Errorf("%d job listings in %d passes", fake.listings, passes)
	}
}

// TestARefusedPassIsNotPaidForInFullAgain: the jobs of a pass a sink refused
// are forgotten, and the passes that wait for the sink do not list them all
// again. Once it takes rows, they are.
func TestARefusedPassIsNotPaidForInFullAgain(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	start := now
	fake := &runsFake{
		runs: 200, limit: 5000, left: 5000,
		at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) },
	}
	got := newRunsSink()
	got.down = true
	r := runsRunner(t, fake, 5, got, "actions")
	r.serving = true
	stopped := now.Add(-12 * time.Hour)
	r.State.Mark("actions", stopped)
	if _, _, err := r.API.GetJSON(t.Context(), "/repos/o/n0/actions/runs?per_page=1&page=1", &struct{}{}, ""); err != nil {
		t.Fatal(err)
	}
	for pass := range 4 {
		fake.listings = 0
		passAt(t, r, now)
		if pass > 0 && fake.listings > 5*20 {
			t.Errorf("pass %d of a sink that refuses: %d job listings, want no more than twenty a repository", pass, fake.listings)
		}
		now = now.Add(15 * time.Minute)
	}
	got.down, fake.listings = false, 0
	for range 3 {
		passAt(t, r, now)
		now = now.Add(15 * time.Minute)
	}
	if fake.listings < 5*146 || r.State.LastRun["actions"].Equal(stopped) {
		t.Errorf("once the sink takes rows: %d job listings, marked %t", fake.listings, !r.State.LastRun["actions"].Equal(stopped))
	}
}

// jobsDown answers code to the job listings of one repository, or of every one,
// while up is unset, and counts what it answered.
type jobsDown struct {
	fake *runsFake
	repo string
	code int
	most int

	up      bool
	refused int
}

func (d *jobsDown) serve(w http.ResponseWriter, req *http.Request) {
	if !d.up && strings.HasSuffix(req.URL.Path, "/jobs") && strings.HasPrefix(req.URL.Path, d.repo) &&
		(d.most == 0 || d.refused < d.most) {
		d.refused++
		http.Error(w, "{}", d.code)
		return
	}
	d.fake.serve(w, req)
}

// TestAPassAfterAStopIsTakenAgainForTheJobsItNeverAskedFor: a failure that ends
// the job listings of a repository leaves the runs behind it unasked, and no
// later pass lists those. Marked, 354 of 444 runs of a stop never had their jobs.
func TestAPassAfterAStopIsTakenAgainForTheJobsItNeverAskedFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		repos int
		down  jobsDown
	}{
		{"every listing of every repository", 3, jobsDown{code: http.StatusBadGateway}},
		{"every listing of the only repository", 1, jobsDown{code: http.StatusServiceUnavailable}},
		{"three runs of one repository", 3, jobsDown{repo: "/repos/o/n0/", code: http.StatusServiceUnavailable, most: 6}},
		{"one answer about the token", 3, jobsDown{repo: "/repos/o/n0/", code: http.StatusUnauthorized, most: 1}},
	} {
		now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
		start := now
		fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) }}
		r := runsRunner(t, fake, tc.repos, newRunsSink(), "actions")
		down := &tc.down
		down.fake = fake
		r.API = sweepRunner(t, down.serve).API
		stopped := now.Add(-12 * time.Hour)
		r.State.Mark("actions", stopped)
		passAt(t, r, now)
		if !r.State.LastRun["actions"].Equal(stopped) {
			t.Errorf("%s: marked as run with the jobs of some runs never asked for", tc.name)
		}
		down.up = true
		for range 4 {
			now = now.Add(15 * time.Minute)
			passAt(t, r, now)
		}
		if want := 146 * tc.repos; fake.listings < want || r.State.LastRun["actions"] != now {
			t.Errorf("%s: %d job listings in the end, want %d or more, and marked %t",
				tc.name, fake.listings, want, r.State.LastRun["actions"].Equal(now))
		}
	}
}

// TestJobsThatNeverAnswerAreGivenUpAfterADay: runs refused for good keep the
// ones behind them unasked, which must not hold the family for ever either.
func TestJobsThatNeverAnswerAreGivenUpAfterADay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	start := now
	fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) }}
	fake.broken = func(uri string) bool { return strings.Contains(uri, "/jobs") }
	takesADay(t, fake, 1, now)
}

// TestAStopAfterOneThatWasGivenUpGetsItsOwnDay: the record of an earlier stop
// says nothing about this one, and no later pass removes it.
func TestAStopAfterOneThatWasGivenUpGetsItsOwnDay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	got := newRunsSink()
	got.down = true
	fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return now.Add(-time.Duration(i) * 5 * time.Minute) }}
	r := runsRunner(t, fake, 1, got, "actions")
	stopped := now.Add(-12 * time.Hour)
	r.State.LastRun[actionsUnfinished] = stopped.AddDate(0, 0, -20)
	r.State.Mark("actions", stopped)
	passAt(t, r, now)
	if !r.State.LastRun["actions"].Equal(stopped) {
		t.Error("the record of an earlier stop used up this one's day")
	}
}

// TestAnOnlyRepositoryThatNeverListsItsLastPageIsGivenUpAfterADay: every
// repository of the pass failed, and it wrote rows, so it did run.
func TestAnOnlyRepositoryThatNeverListsItsLastPageIsGivenUpAfterADay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	start := now
	fake := &runsFake{runs: 200, at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) }}
	fake.broken = func(uri string) bool { return strings.Contains(uri, "&page=2") }
	takesADay(t, fake, 1, now)
}

// takesADay asserts that a pass after a stop, taken every hour against a fake
// that never comes right, is marked by the one a day after the first.
func takesADay(t *testing.T, fake *runsFake, repos int, now time.Time) {
	t.Helper()
	r := runsRunner(t, fake, repos, newRunsSink(), "actions")
	stopped, first := now.Add(-12*time.Hour), now
	r.State.Mark("actions", stopped)
	for r.State.LastRun["actions"].Equal(stopped) && now.Sub(first) < 48*time.Hour {
		passAt(t, r, now)
		now = now.Add(time.Hour)
	}
	if took := now.Add(-time.Hour).Sub(first); took != 24*time.Hour {
		t.Errorf("marked as run after %s, want a day", took)
	}
}

// TestAPassTheBudgetEndsIsNotMarked: whether the reserve is met between two
// repositories or inside one, the repositories behind it are still to be read.
func TestAPassTheBudgetEndsIsNotMarked(t *testing.T) {
	t.Parallel()
	inside := 0
	for budget := 502; budget < 580; budget += 3 {
		now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
		start := now
		fake := &runsFake{
			runs: 200, limit: 5000, left: budget, read: map[string]bool{},
			at: func(_, i int) time.Time { return start.Add(-time.Duration(i) * 5 * time.Minute) },
		}
		got := newRunsSink()
		r := runsRunner(t, fake, 4, got, "actions")
		r.API.SetReserve(500, false)
		r.Cfg.GitHub.ReserveRate = 500
		if _, _, err := r.API.GetJSON(t.Context(), "/repos/o/n0/actions/runs?per_page=1&page=1", &struct{}{}, ""); err != nil {
			t.Fatal(err)
		}
		stopped := now.Add(-12 * time.Hour)
		r.State.Mark("actions", stopped)
		passAt(t, r, now)
		if len(got.runs) < 4 && !r.State.LastRun["actions"].Equal(stopped) {
			t.Errorf("a budget of %d read %d of 4 repositories and was marked as run", budget, len(got.runs))
		}
		if len(got.runs) > 0 && len(got.runs) < 4 {
			inside++
		}
	}
	if inside == 0 {
		t.Error("no budget ended the pass after it had written rows")
	}
}

// deadSink refuses every row it is ever handed.
type deadSink struct{}

func (deadSink) Name() string { return "dead" }
func (deadSink) Close() error { return nil }
func (deadSink) Write(context.Context, []sink.Point) (int, error) {
	return 0, errors.New("out of bounds")
}

// TestOneSinkThatAlwaysRefusesCostsTheOtherNothing: the pass before the gap was
// refused too, and that must not keep the first pass after it from listing the
// jobs of every run for the sink that takes them. The passes after that one
// list no more than twenty a repository.
func TestOneSinkThatAlwaysRefusesCostsTheOtherNothing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	newest := now.Add(-12 * time.Hour)
	fake := &runsFake{
		runs: 200, limit: 5000, left: 5000,
		at: func(_, i int) time.Time { return newest.Add(-time.Duration(i) * 5 * time.Minute) },
	}
	r := runsRunner(t, fake, 3, newRunsSink(), "actions")
	r.Sinks = append(r.Sinks, deadSink{})
	r.serving = true
	if _, _, err := r.API.GetJSON(t.Context(), "/repos/o/n0/actions/runs?per_page=1&page=1", &struct{}{}, ""); err != nil {
		t.Fatal(err)
	}
	stopped := newest
	r.State.Mark("actions", stopped.Add(-15*time.Minute))
	passAt(t, r, stopped)
	newest = now
	for pass := range 3 {
		fake.listings, fake.left = 0, 5000
		passAt(t, r, now)
		if pass == 0 && fake.listings < 3*146 {
			t.Errorf("the first pass after the gap listed the jobs of %d runs, want all %d of the gap", fake.listings, 3*146)
		}
		if pass > 0 && fake.listings > 3*20 {
			t.Errorf("pass %d: %d job listings, want no more than twenty a repository", pass, fake.listings)
		}
		now = now.Add(15 * time.Minute)
	}
	for !r.State.LastRun["actions"].After(stopped) && now.Sub(newest) < 48*time.Hour {
		fake.left = 5000
		passAt(t, r, now)
		now = now.Add(15 * time.Minute)
	}
	if took := now.Add(-15 * time.Minute).Sub(newest); took != 24*time.Hour {
		t.Errorf("marked as run after %s, want a day", took)
	}
}

// TestACardOnlyRunDoesNotCatchUp: it saves no state, so every one of them would
// take the pass after a stop again, for a card that draws none of it.
func TestACardOnlyRunDoesNotCatchUp(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	r := pullsRunner(t)
	r.State.Mark("actions", now.Add(-12*time.Hour))
	r.CardOnly = true
	if got := r.actions(now); got.PerPage != 30 || !got.Since.Equal(now.Add(-2*time.Hour)) {
		t.Errorf("a card-only run reads pages of %d from %s", got.PerPage, got.Since)
	}
}

func stateJSON(t *testing.T, s *State) []byte {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
