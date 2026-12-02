package run

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// branchFake is one repository with a history of its own: commits newest
// first, filtered by the since of the query and paged by its first, as GitHub
// serves them.
type branchFake struct {
	mu      sync.Mutex
	branch  string
	author  string
	commits []branchCommit
	// head is the commit the branch is on, which need not be the newest by date.
	head string
}

type branchCommit struct {
	oid  string
	date time.Time
	gate string
}

// id is a full commit id whose first twelve digits are its number.
func id(n int) string { return fmt.Sprintf("%012d%028d", n, 0) }

// monthOf is n commits, the newest at newest and each an hour older than the
// one before it, numbered from n down to 1.
func monthOf(n int, newest time.Time) []branchCommit {
	var out []branchCommit
	for i := range n {
		out = append(out, branchCommit{oid: id(n - i), date: newest.Add(-time.Duration(i) * time.Hour), gate: "SUCCESS"})
	}
	return out
}

// push makes c the head of the branch, in its place by date.
func (f *branchFake) push(c branchCommit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head = c.oid
	f.commits = append(f.commits, c)
	slices.SortStableFunc(f.commits, func(a, b branchCommit) int { return b.date.Compare(a.date) })
}

// settle gives every commit of the branch this gate.
func (f *branchFake) settle(gate string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.commits {
		f.commits[i].gate = gate
	}
}

func (f *branchFake) serve(w http.ResponseWriter, req *http.Request) {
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
	at := slices.IndexFunc(f.commits, func(c branchCommit) bool { return c.oid == f.head })
	if strings.Contains(env.Query, "fragment moved on Repository") {
		_, _ = fmt.Fprintf(w, `{"data":{"r0":{"defaultBranchRef":{"target":{"oid":%q,"committedDate":%q}},`+
			`"issues":{"nodes":[]},"pullRequests":{"nodes":[]}}}}`, f.head, f.commits[at].date.Format(time.RFC3339))
		return
	}
	since, _ := time.Parse(time.RFC3339, fmt.Sprint(env.Variables["since"]))
	first, _ := env.Variables["first"].(float64)
	from := 0
	if after, ok := env.Variables["after"].(string); ok {
		from, _ = strconv.Atoi(after)
	}
	var nodes []string
	next := ""
	for i := from; i < len(f.commits) && !f.commits[i].date.Before(since); i++ {
		if len(nodes) == int(first) {
			next = strconv.Itoa(i)
			break
		}
		nodes = append(nodes, fmt.Sprintf(`{"oid":%q,"url":"","committedDate":%q,"additions":1,"deletions":1,`+
			`"changedFilesIfAvailable":1,"messageHeadline":"fix","author":{"name":%q,"user":null},"signature":null,`+
			`"associatedPullRequests":{"nodes":[]},"statusCheckRollup":{"state":%q,"contexts":{"totalCount":1,"nodes":[`+
			`{"__typename":"CheckRun","name":"scan","conclusion":"SUCCESS","completedAt":%q,"detailsUrl":"","checkSuite":{"app":{"slug":"sonar"}}}]}}}`,
			f.commits[i].oid, f.commits[i].date.Format(time.RFC3339), f.author, f.commits[i].gate, f.commits[i].date.Format(time.RFC3339)))
	}
	_, _ = fmt.Fprintf(w, `{"data":{"repository":{"defaultBranchRef":{"name":%q,"target":{"oid":%q,"history":{"totalCount":%d,`+
		`"pageInfo":{"hasNextPage":%t,"endCursor":%q},"nodes":[%s]}}}}}}`,
		f.branch, f.head, len(f.commits), next != "", next, strings.Join(nodes, ","))
}

// counted is a sink that keeps what it is handed and reduces it, as the
// Prometheus exporter and the OTLP sink do.
type counted struct {
	kept
	reducer *sink.Reducer
	totals  map[string]int
}

func (c *counted) Write(ctx context.Context, points []sink.Point) (int, error) {
	gauges, _ := c.reducer.Reduce(points)
	for _, p := range gauges {
		if n, ok := p.Fields["total"].(int); ok && p.Measurement == "gh_commits" {
			c.totals[fmt.Sprint(p.Tags)] = n
		}
	}
	return c.kept.Write(ctx, points)
}

// total is github_commits_total over every series this process published.
func (c *counted) total() (n int) {
	for _, series := range c.totals {
		n += series
	}
	return n
}

// take is the rows handed over since the last call, of one measurement.
func (c *counted) take(measurement string) []sink.Point {
	out := c.rows(measurement)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.points = nil
	return out
}

// branchRunner is a runner of commits alone over o/r whose last pass was an
// hour before now, the way a process that has just started is.
func branchRunner(t *testing.T, fake *branchFake, now time.Time) (*Runner, *counted) {
	t.Helper()
	r := sweepRunner(t, fake.serve)
	r.Cfg.Every = everyOnly("commits")
	r.Cfg.Every.Families["commits"] = "1h"
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{{Owner: "o", Name: "r", FullName: "o/r"}}
	r.State.Mark("commits", now.Add(-time.Hour))
	got := &counted{reducer: sink.NewReducer(), totals: map[string]int{}}
	r.Sinks = []sink.Sink{got}
	return r, got
}

// restart is the process started again: what the state file holds and nothing
// else.
func restart(t *testing.T, fake *branchFake, old *Runner) (*Runner, *counted) {
	t.Helper()
	r, got := branchRunner(t, fake, time.Time{})
	b, err := json.Marshal(old.State)
	if err != nil {
		t.Fatal(err)
	}
	r.State = decodeState(b)
	return r, got
}

func shas(points []sink.Point) string {
	var out []string
	for _, p := range points {
		out = append(out, strings.TrimLeft(p.Tags["sha"], "0"))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// TestAPushWritesTheCommitsNoPassDelivered: the month a push is read back to
// is mostly rows the stores hold. Written again they are rows printed again by
// stdout and the file, and commits the exporter counts as new after a restart:
// github_commits_total rose by the whole month for a push of one.
func TestAPushWritesTheCommitsNoPassDelivered(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &branchFake{branch: "main", author: "o", commits: monthOf(60, now.Add(-20*time.Hour)), head: id(60)}
	r, got := branchRunner(t, fake, now)

	// No head on record, which is an upgrade: every row goes to the stores,
	// and the running total counts none of them, since none happened now.
	sweepAt(t, r, now)
	if n := len(got.take("gh_commit")); n != 60 || got.total() != 0 {
		t.Fatalf("with no head on record: %d rows and a total of %d, want 60 and 0", n, got.total())
	}

	r, got = restart(t, fake, r)
	fake.push(branchCommit{oid: id(70), date: now.Add(-9 * time.Hour), gate: "PENDING"})
	fake.push(branchCommit{oid: id(71), date: now.Add(50 * time.Minute), gate: "PENDING"})
	sweepAt(t, r, now.Add(time.Hour))
	if rows, checks := shas(got.rows("gh_commit")), shas(got.take("gh_commit_check")); rows != "70 71" || checks != "70 71" {
		t.Errorf("the push wrote the commits %q and the checks of %q, want 70 and 71 alone", rows, checks)
	}
	if got.total() != 2 {
		t.Errorf("the running total is %d after a push of two", got.total())
	}

	// The head is inside the two cadences and is read again, as ever.
	sweepAt(t, r, now.Add(2*time.Hour))
	if rows := shas(got.take("gh_commit")); rows != "71" {
		t.Errorf("the next sweep wrote %q, want the recent head", rows)
	}
}

// TestALatePushIsReadAgainForItsChecks: the head of a late push is rewritten
// for two cadences, when another push follows it included, and the exporter,
// which counted it when it was pushed, does not count it again after a restart.
func TestALatePushIsReadAgainForItsChecks(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &branchFake{branch: "main", author: "o", commits: monthOf(5, now.Add(-20*time.Hour)), head: id(5)}
	r, got := branchRunner(t, fake, now)
	sweepAt(t, r, now)
	fake.push(branchCommit{oid: id(70), date: now.Add(-9 * time.Hour), gate: "PENDING"})
	sweepAt(t, r, now.Add(time.Hour))
	got.take("gh_commit")

	r, got = restart(t, fake, r)
	sweepAt(t, r, now.Add(2*time.Hour))
	if rows := shas(got.take("gh_commit")); rows != "70" || got.total() != 0 {
		t.Errorf("read again for its checks: %q and a total of %d, want 70 and 0", rows, got.total())
	}

	// A second late push while the first one's checks still run.
	fake.settle("SUCCESS")
	fake.push(branchCommit{oid: id(71), date: now.Add(-8 * time.Hour), gate: "PENDING"})
	sweepAt(t, r, now.Add(3*time.Hour))
	if rows := shas(got.take("gh_commit")); rows != "70 71" || got.total() != 1 {
		t.Errorf("the push after it: %q and a total of %d, want 70 and 71, and 1", rows, got.total())
	}
}

// TestARenamedBranchOrAuthorLeavesOneRowACommit: branch, author and signature
// are tags, so a commit written again after one of them changed is a second
// row of the same commit, for good.
func TestARenamedBranchOrAuthorLeavesOneRowACommit(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &branchFake{branch: "main", author: "o", commits: monthOf(60, now.Add(-20*time.Hour)), head: id(60)}
	r, got := branchRunner(t, fake, now)
	sweepAt(t, r, now)
	fake.branch, fake.author = "trunk", "renamed"
	fake.push(branchCommit{oid: id(70), date: now.Add(-9 * time.Hour), gate: "SUCCESS"})
	sweepAt(t, r, now.Add(time.Hour))
	rows := map[string]bool{}
	for _, p := range got.rows("gh_commit") {
		rows[sink.Identity(p)] = true
	}
	if len(rows) != 61 {
		t.Errorf("%d rows for 61 commits", len(rows))
	}
}

// TestARefusedPushIsOfferedAgain: the commits a sink refused were not
// delivered, so the next pass offers them, and not the rest of the month.
func TestARefusedPushIsOfferedAgain(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &branchFake{branch: "main", author: "o", commits: monthOf(5, now.Add(-20*time.Hour)), head: id(5)}
	r, got := branchRunner(t, fake, now)
	sweepAt(t, r, now)
	fake.push(branchCommit{oid: id(70), date: now.Add(-9 * time.Hour), gate: "SUCCESS"})
	r.Sinks = append(r.Sinks, refusing{})
	sweepAt(t, r, now.Add(time.Hour))
	got.take("gh_commit")
	r.Sinks = r.Sinks[:1]
	sweepAt(t, r, now.Add(2*time.Hour))
	if rows := shas(got.take("gh_commit")); rows != "70" {
		t.Errorf("the pass after a refusal wrote %q, want the push alone", rows)
	}
}

// TestABackfillWritesWhatASweepKnows: a backfill is asked for to fill a store
// again, so it leaves nothing out, and it leaves the sweeps the commits of the
// month to know.
func TestABackfillWritesWhatASweepKnows(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	commits := append(monthOf(5, now.Add(-20*time.Hour)), branchCommit{oid: id(900), date: now.AddDate(0, 0, -40), gate: "SUCCESS"})
	fake := &branchFake{branch: "main", author: "o", commits: commits, head: id(5)}
	r, got := branchRunner(t, fake, now)
	sweepAt(t, r, now)
	got.take("gh_commit")
	fake.push(branchCommit{oid: id(70), date: now.Add(-9 * time.Hour), gate: "SUCCESS"})
	r.Backfill = true
	sweepAt(t, r, now.Add(time.Hour))
	if n := len(got.take("gh_commit")); n != 7 {
		t.Errorf("the backfill wrote %d commits, want the seven there are", n)
	}
	head := r.State.CommitHead["o/r"]
	if head.OID != id(70) || len(strings.Fields(head.Commits)) != 6 || strings.Contains(head.Commits, id(900)[:12]) {
		t.Errorf("the backfill left %q and the commits %q, want the six of the month", head.OID, head.Commits)
	}
}

// TestAFirstSweepCountsItsMonth: on a new state file the month is the window,
// and the exporter counts it as it counts every first sweep.
func TestAFirstSweepCountsItsMonth(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &branchFake{branch: "main", author: "o", commits: monthOf(60, now.Add(-20*time.Hour)), head: id(60)}
	r, got := branchRunner(t, fake, now)
	r.State = LoadState("")
	sweepAt(t, r, now)
	if n := len(got.rows("gh_commit")); n != 60 || got.total() != 60 {
		t.Errorf("a first sweep wrote %d commits and counted %d, want 60 of each", n, got.total())
	}
}

// TestACardOnlyRunReadsOnePageOfCommits: a card draws nothing from them and
// saves no state, so it would read the whole month on every run for nobody.
func TestACardOnlyRunReadsOnePageOfCommits(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &headFake{head: "aaa", date: now.Add(-time.Hour), pages: 3}
	r, _ := headRunner(t, fake, now)
	r.State = LoadState("")
	r.CardOnly = true
	sweepAt(t, r, now)
	if n := len(fake.requests()); n != 1 {
		t.Errorf("a card-only run read %d pages of commits, want one", n)
	}
}

// TestACommitReadTwiceIsWrittenOnce: a commit on two pages of one walk, which
// a page that moved under it carries, is one row of the batch.
func TestACommitReadTwiceIsWrittenOnce(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	commits := monthOf(60, now.Add(-20*time.Hour))
	commits[50] = commits[49]
	fake := &branchFake{branch: "main", author: "o", commits: commits, head: id(60)}
	r, got := branchRunner(t, fake, now)
	sweepAt(t, r, now)
	if n := len(got.rows("gh_commit")); n != 59 {
		t.Errorf("%d rows for 59 commits", n)
	}
}

// TestACanceledSweepLeavesNoHeadBehind: a head read by a sweep that was
// canceled before its rows went out is not recorded by the sweep after it,
// which may read nothing of that repository at all.
func TestACanceledSweepLeavesNoHeadBehind(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	fake := &headFake{head: "bbb", date: now.Add(-17 * time.Hour), pages: 1, silent: true}
	r, _ := headRunner(t, fake, now)
	r.State.CommitHead["o/r"] = ReadHead{OID: "aaa"}
	r.noteHead(r.repos[0], ReadHead{OID: "bbb"})
	sweepAt(t, r, now)
	if head := r.State.CommitHead["o/r"].OID; head != "aaa" {
		t.Errorf("%q on record, want aaa: the rows of the other head never went out", head)
	}
}

// TestHowLongAPushIsReadAgain: the re-read is the two cadences after the push
// with half a tick to spare, since a pass lands a little late by an amount
// that changes, and it never reaches past the thirty days a push is read back.
func TestHowLongAPushIsReadAgain(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		pushed  time.Duration
		head    time.Time
		onePage bool
	}{
		{"two cadences and a minute", 2*time.Hour + time.Minute, now.Add(-17 * time.Hour), true},
		{"three cadences", 3 * time.Hour, now.Add(-17 * time.Hour), false},
		{"a head older than the month", time.Hour, now.AddDate(0, 0, -31), false},
	} {
		fake := &headFake{head: "aaa", date: tc.head, pages: 1}
		r, _ := headRunner(t, fake, now)
		r.State.CommitHead["o/r"] = ReadHead{OID: "aaa", Pushed: now.Add(-tc.pushed)}
		sweepAt(t, r, now)
		if n := len(fake.requests()); (n == 1) != tc.onePage {
			t.Errorf("%s: %d pages asked", tc.name, n)
		}
	}
}

// TestAnActionsPassAfterAStopIsMarkedOnlyWhenItReachedEveryRepository: the
// pass that reads back to the last run is the only one that lists those runs,
// and it stops at the rate limit reserve like any other. Marked as run, the
// repositories it never reached were back to a window of two hours.
func TestAnActionsPassAfterAStopIsMarkedOnlyWhenItReachedEveryRepository(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		stopped time.Duration
		spentAt string
		marked  bool
	}{
		{"after a stop, with a repository left", 240 * time.Hour, "/repos/o/a/", false},
		{"after a stop, spent by the last repository", 240 * time.Hour, "/repos/o/b/", true},
		{"an ordinary pass", time.Hour, "/repos/o/a/", true},
	} {
		r := sweepRunner(t, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-RateLimit-Resource", "core")
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			remaining := "4000"
			if strings.HasPrefix(req.URL.Path, tc.spentAt) {
				remaining = "100"
			}
			w.Header().Set("X-RateLimit-Remaining", remaining)
			_, _ = w.Write([]byte(`{}`))
		})
		r.Cfg.Every = everyOnly("actions")
		if err := r.Cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		r.repos = []collect.Repo{{Owner: "o", Name: "a", FullName: "o/a"}, {Owner: "o", Name: "b", FullName: "o/b"}}
		r.State.Mark("actions", now.Add(-tc.stopped))
		r.Log = slog.New(slog.DiscardHandler)
		before := maps.Clone(r.State.LastRun)
		sweepAt(t, r, now)
		if marked := !r.State.LastRun["actions"].Equal(before["actions"]); marked != tc.marked {
			t.Errorf("%s: marked %t, want %t", tc.name, marked, tc.marked)
		}
	}
}
