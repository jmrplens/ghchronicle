package run

import (
	"context"
	"encoding/json"
	"errors"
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

// headFake is one repository whose default branch this process can push to:
// the movement query answers its head, and the history of it is pages pages of
// one commit, or the page named by failAt refused for good.
type headFake struct {
	mu     sync.Mutex
	head   string
	date   time.Time
	pages  int
	failAt int
	// silent leaves the repository out of the movement query's answer.
	silent bool
	// asked is the variables of every history query.
	asked []map[string]any
}

func (f *headFake) serve(w http.ResponseWriter, req *http.Request) {
	var env struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if req.URL.Path != "/graphql" || json.NewDecoder(req.Body).Decode(&env) != nil {
		http.NotFound(w, req)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	stamp := f.date.UTC().Format(time.RFC3339)
	switch {
	case strings.Contains(env.Query, "fragment moved on Repository"):
		if f.silent {
			_, _ = w.Write([]byte(`{"data":{}}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"r0":{"defaultBranchRef":{"target":{"oid":%q,"committedDate":%q}},`+
			`"issues":{"nodes":[]},"pullRequests":{"nodes":[]}}}}`, f.head, stamp)
	case strings.Contains(env.Query, "history("):
		f.asked = append(f.asked, env.Variables)
		page := 1
		if after, ok := env.Variables["after"].(string); ok {
			_, _ = fmt.Sscanf(after, "page-%d", &page)
		}
		if page == f.failAt {
			http.Error(w, "not a timeout", http.StatusInternalServerError)
			return
		}
		next := ""
		if page < f.pages {
			next = fmt.Sprintf("page-%d", page+1)
		}
		body := commitPage(fmt.Sprintf("%s%d", f.head, page), stamp, next)
		_, _ = w.Write([]byte(strings.Replace(body, `"target":{`, fmt.Sprintf(`"target":{"oid":%q,`, f.head), 1)))
	case strings.Contains(env.Query, "user(login"):
		_, _ = w.Write([]byte(`{"data":{"user":{"id":"U_1"}}}`))
	default:
		http.NotFound(w, req)
	}
}

// requests is the history queries since the last call.
func (f *headFake) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.asked
	f.asked = nil
	return out
}

func (f *headFake) push(head string, date time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head, f.date = head, date
}

// headRunner is a runner of commits alone over o/r, at its hourly cadence,
// whose last pass was an hour before now.
func headRunner(t *testing.T, fake *headFake, now time.Time) (*Runner, *kept) {
	t.Helper()
	r := sweepRunner(t, fake.serve)
	r.Cfg.Every = everyOnly("commits")
	r.Cfg.Every.Families["commits"] = "1h"
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{{Owner: "o", Name: "r", FullName: "o/r"}}
	r.reposAt = now
	r.State.Mark("commits", now.Add(-time.Hour))
	got := &kept{}
	r.Sinks = []sink.Sink{got}
	return r, got
}

// sweepAt runs one sweep dated now, with the repository listing kept.
func sweepAt(t *testing.T, r *Runner, now time.Time) {
	t.Helper()
	r.Now = func() time.Time { return now }
	r.reposAt = now
	if err := r.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func sinceOf(t *testing.T, vars map[string]any) time.Time {
	t.Helper()
	stamp, _ := vars["since"].(string)
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatalf("a history asked since %q: %v", stamp, err)
	}
	return at
}

// TestACommitPushedLongAfterItWasMadeIsRead is the loss this exists for. On
// 2026-12-02 production held 27 of the 227 commits GitHub listed for
// one repository since 2026-11-22: they were pushed hours after they were
// made, and a sweep read the last two hours by the commits' own dates, one
// page of them. The push of 2026-12-02 12:50:48Z left only its head, and the
// one of 2026-11-28 18:52:59Z, whose head was made an hour and 43 minutes
// before it, was skipped unread by the sweep after it.
func TestACommitPushedLongAfterItWasMadeIsRead(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 3}
	r, got := headRunner(t, fake, now)
	r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}

	sweepAt(t, r, now)
	asked := fake.requests()
	if len(asked) != 3 {
		t.Fatalf("the push was read in %d pages, want its three", len(asked))
	}
	if from := sinceOf(t, asked[0]); !from.Equal(now.AddDate(0, 0, -30)) {
		t.Errorf("a changed head is read from %s, want thirty days back", from)
	}
	if rows := got.rows("gh_commit"); len(rows) != 3 {
		t.Errorf("%d commits written, want the three of the push", len(rows))
	}
	if head := r.State.CommitHead["o/r"].OID; head != "bbb" {
		t.Errorf("the recorded head is %q, want the one read", head)
	}

	// Its checks were still running: for the two cadences after the push the
	// head itself is read again, from its own date and in one page, as a
	// commit made as it was pushed is.
	for hour := 1; hour <= 2; hour++ {
		sweepAt(t, r, now.Add(time.Duration(hour)*time.Hour))
		asked = fake.requests()
		if len(asked) != 1 || !sinceOf(t, asked[0]).Equal(now.Add(-17*time.Hour)) {
			t.Errorf("%d hours after the push asked %v, want one page from the head", hour, asked)
		}
	}
	// And then it is the recorded head, older than the window: nothing to read.
	sweepAt(t, r, now.Add(3*time.Hour))
	if asked = fake.requests(); len(asked) != 0 {
		t.Errorf("an unchanged old head was asked for %d pages", len(asked))
	}

	// A force push is a head that changed, whatever its date.
	fake.push("ccc", now.Add(-40*time.Hour))
	sweepAt(t, r, now.Add(4*time.Hour))
	if asked = fake.requests(); len(asked) != 3 || r.State.CommitHead["o/r"].OID != "ccc" {
		t.Errorf("a force push was read in %d pages and left %q on record", len(asked), r.State.CommitHead["o/r"].OID)
	}
}

// TestARecentHeadOnRecordIsReadAgain keeps the re-read that brings a commit's
// checks up to date: the gate finishes after the commit, so a head already
// read is asked again while it is inside the two cadences, one page, as ever.
func TestARecentHeadOnRecordIsReadAgain(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &headFake{head: "aaa", date: now.Add(-time.Hour), pages: 3}
	r, _ := headRunner(t, fake, now)
	r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
	sweepAt(t, r, now)
	asked := fake.requests()
	if len(asked) != 1 {
		t.Fatalf("the recent head was read in %d pages, want one", len(asked))
	}
	if from := sinceOf(t, asked[0]); !from.Equal(now.Add(-2 * time.Hour)) {
		t.Errorf("it was read from %s, want two cadences back", from)
	}
}

// TestARepositoryWithNoHeadOnRecordIsReadAMonthBack is the first sweep after
// the upgrade, a repository found after the first sweep, and a new state file.
// One whose head is older than the month has nothing to read there and is
// recorded without a request, so the upgrade asks only of those that moved.
func TestARepositoryWithNoHeadOnRecordIsReadAMonthBack(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	month := now.AddDate(0, 0, -30)
	for _, tc := range []struct {
		name  string
		date  time.Time
		empty bool
		pages int
		head  string
	}{
		{"a head inside the month", now.Add(-200 * time.Hour), false, 3, "aaa"},
		{"a head older than it", month.Add(-time.Second), false, 0, "aaa"},
		{"an empty repository", time.Time{}, true, 0, ""},
	} {
		fake := &headFake{head: "aaa", date: tc.date, pages: 3}
		if tc.empty {
			fake.head = ""
		}
		r, _ := headRunner(t, fake, now)
		sweepAt(t, r, now)
		asked := fake.requests()
		if len(asked) != tc.pages {
			t.Errorf("%s: read in %d pages, want %d", tc.name, len(asked), tc.pages)
		}
		if len(asked) > 0 && !sinceOf(t, asked[0]).Equal(month) {
			t.Errorf("%s: read from %s, want %s", tc.name, sinceOf(t, asked[0]), month)
		}
		if head, known := r.State.CommitHead["o/r"]; head.OID != tc.head || known != (tc.head != "") {
			t.Errorf("%s: %q on record, want %q", tc.name, head.OID, tc.head)
		}
		// The first head on record is no sign of a push, so the next sweep
		// does not go back for its checks.
		sweepAt(t, r, now.Add(time.Hour))
		if asked = fake.requests(); len(asked) != 0 {
			t.Errorf("%s: the next sweep asked for %d pages of a head that did not move", tc.name, len(asked))
		}
	}
}

// TestAHeadNotReadWholeIsNotRecorded: a walk that failed on its second page,
// and one whose rows a sink refused, leave the head they started from, and the
// next sweep walks again. So does a pass the movement query said nothing to,
// which reads the window and no further.
func TestAHeadNotReadWholeIsNotRecorded(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name string
		set  func(*headFake, *Runner)
		undo func(*headFake, *Runner)
	}{
		{
			"a page that failed",
			func(f *headFake, _ *Runner) { f.failAt = 2 },
			func(f *headFake, _ *Runner) { f.failAt = 0 },
		},
		{
			"a sink that refused",
			func(_ *headFake, r *Runner) { r.Sinks = append(r.Sinks, refusing{}) },
			func(_ *headFake, r *Runner) { r.Sinks = r.Sinks[:1] },
		},
		{
			"no answer from the movement query",
			func(f *headFake, _ *Runner) { f.silent = true },
			func(f *headFake, _ *Runner) { f.silent = false },
		},
	} {
		fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 3}
		r, _ := headRunner(t, fake, now)
		r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
		tc.set(fake, r)
		sweepAt(t, r, now)
		if head := r.State.CommitHead["o/r"].OID; head != "aaa" {
			t.Errorf("%s: %q on record, want the old head kept", tc.name, head)
		}
		fake.requests()
		tc.undo(fake, r)
		sweepAt(t, r, now.Add(time.Hour))
		if n := len(fake.requests()); n != 3 || r.State.CommitHead["o/r"].OID != "bbb" {
			t.Errorf("%s: the next sweep read %d pages and left %q, want three and bbb", tc.name, n, r.State.CommitHead["o/r"].OID)
		}
	}
}

// refusing is a sink that takes nothing.
type refusing struct{}

func (refusing) Name() string { return "refusing" }
func (refusing) Write(context.Context, []sink.Point) (int, error) {
	return 0, errors.New("refused")
}
func (refusing) Close() error { return nil }

// TestAForksNewHeadIsReadWithItsAuthorAndItsFloor: a synced fork is a head
// that changed, and it is read for the account's commits alone, never from
// before the fork was made.
func TestAForksNewHeadIsReadWithItsAuthorAndItsFloor(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	forked := now.AddDate(0, 0, -10)
	fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 1}
	r, _ := headRunner(t, fake, now)
	r.repos[0].Fork, r.repos[0].CreatedAt = true, forked
	r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
	sweepAt(t, r, now)
	asked := fake.requests()
	if len(asked) != 1 {
		t.Fatalf("a synced fork was asked for %d pages, want one", len(asked))
	}
	author, _ := asked[0]["author"].(map[string]any)
	if author["id"] != "U_1" || !sinceOf(t, asked[0]).Equal(forked) {
		t.Errorf("the fork was read with %v, want the account's commits since it was forked", asked[0])
	}
	if r.State.CommitHead["o/r"].OID != "bbb" {
		t.Errorf("%q on record, want the fork's head", r.State.CommitHead["o/r"].OID)
	}
}

// TestABackfillRecordsTheHeadItReadBackFarEnough: a whole backfill, and one
// bounded past the span a sweep reads, leave a head the next sweep need not
// read again. One bounded inside it read less than a sweep would, and leaves
// the head as it was.
func TestABackfillRecordsTheHeadItReadBackFarEnough(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name  string
		since time.Time
		want  string
	}{
		{"the whole history", time.Time{}, "bbb"},
		{"a year", now.AddDate(-1, 0, 0), "bbb"},
		{"a week", now.AddDate(0, 0, -7), "aaa"},
	} {
		for _, checkpoint := range []bool{false, true} {
			fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 2}
			r, _ := headRunner(t, fake, now)
			r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
			r.Backfill, r.BackfillSince = true, tc.since
			if checkpoint {
				progress, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r.Cfg, ""), now)
				if err != nil {
					t.Fatal(err)
				}
				r.Progress = progress
			}
			sweepAt(t, r, now)
			if n := len(fake.requests()); n != 2 {
				t.Errorf("%s: read %d pages, want two", tc.name, n)
			}
			if head := r.State.CommitHead["o/r"].OID; head != tc.want {
				t.Errorf("%s, checkpoint %t: %q on record, want %q", tc.name, checkpoint, head, tc.want)
			}
		}
	}
}

// TestARefusedRowInACheckpointedBackfillKeepsTheOldHead: a backfill that
// keeps a checkpoint delivers a repository at a time, and a head is recorded
// with it or not at all.
func TestARefusedRowInACheckpointedBackfillKeepsTheOldHead(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 2}
	r, _ := headRunner(t, fake, now)
	r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
	r.Backfill = true
	r.Sinks = append(r.Sinks, refusing{})
	progress, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r.Cfg, ""), now)
	if err != nil {
		t.Fatal(err)
	}
	r.Progress = progress
	sweepAt(t, r, now)
	if head := r.State.CommitHead["o/r"].OID; head != "aaa" {
		t.Errorf("%q on record after a sink refused the rows, want aaa", head)
	}
}

// TestTheCommitsWindowReachesBackToTheLastRun: after a stop the window starts
// a cadence before the last pass, as it does for issues and issueevents, so
// the checks of what was pushed just before the stop are read again; and a
// changed head is read back to there when that is further than the month.
func TestTheCommitsWindowReachesBackToTheLastRun(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		stopped time.Duration
		window  time.Time
		push    time.Time
	}{
		{"on time", time.Hour, now.Add(-2 * time.Hour), now.AddDate(0, 0, -30)},
		{"ten hours", 10 * time.Hour, now.Add(-11 * time.Hour), now.AddDate(0, 0, -30)},
		{"sixty days", 60 * 24 * time.Hour, now.Add(-60*24*time.Hour - time.Hour), now.Add(-60*24*time.Hour - time.Hour)},
	} {
		for _, pushed := range []bool{false, true} {
			want, head := tc.window, "aaa"
			if pushed {
				want, head = tc.push, "bbb"
			}
			fake := &headFake{head: head, date: now.Add(-time.Minute), pages: 1}
			r, _ := headRunner(t, fake, now)
			r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
			r.State.Mark("commits", now.Add(-tc.stopped))
			sweepAt(t, r, now)
			asked := fake.requests()
			if len(asked) != 1 || !sinceOf(t, asked[0]).Equal(want) {
				t.Errorf("%s, pushed %t: asked %v, want one page since %s", tc.name, pushed, asked, want)
			}
		}
	}
}

// TestTheHeadSurvivesARestart: the head is in the state file, and a resumed
// backfill puts back the ones the stopped half had read.
func TestTheHeadSurvivesARestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	s := LoadState(path)
	s.CommitHead["o/r"] = ReadHead{OID: "aaa"}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	saved := LoadState(path)
	if saved.CommitHead["o/r"].OID != "aaa" {
		t.Errorf("the state file came back with %v", saved.CommitHead)
	}
	fresh := LoadState(filepath.Join(t.TempDir(), "none.json"))
	(&Progress{Learned: saved}).Restore(fresh)
	if fresh.CommitHead["o/r"].OID != "aaa" {
		t.Errorf("a resumed walk came back with %v", fresh.CommitHead)
	}
}
