package run

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// runListPages is what each run list request asked for, and jobListings how
// many times a run's jobs were listed, in one slice of the fake's log.
func runListPages(t *testing.T, requests []fakegh.Request) (perPage []string, jobListings int) {
	t.Helper()
	for _, req := range requests {
		switch {
		case strings.HasSuffix(req.Path, "/actions/runs"):
			q, err := url.ParseQuery(req.Query)
			if err != nil {
				t.Fatal(err)
			}
			perPage = append(perPage, q.Get("per_page"))
		case strings.Contains(req.Path, "/actions/runs/") && strings.HasSuffix(req.Path, "/jobs"):
			jobListings++
		}
	}
	return perPage, jobListings
}

// TestASweepDoesNotListTheJobsItAlreadyWrote runs actions three times in one
// process: the first sweep asks for pages of a hundred and lists the jobs of
// every completed run; the next ordinary sweep asks for pages of thirty and
// lists no jobs, because the runs are the same ones; a backfill lists them
// all again, whatever the process remembers.
func TestASweepDoesNotListTheJobsItAlreadyWrote(t *testing.T) {
	t.Parallel()
	r, fake, log := fakeRunner(t)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	pages, listed := runListPages(t, fake.Requests())
	if len(pages) == 0 || listed == 0 {
		t.Fatalf("the first sweep made %d run list requests and %d job listings", len(pages), listed)
	}
	for _, p := range pages {
		if p != "100" {
			t.Errorf("the first sweep asked for per_page=%s, want a hundred", p)
		}
	}

	// Only actions is due again: everything else was marked a moment ago.
	before := len(fake.Requests())
	every, _ := r.Cfg.Interval("actions")
	r.State.LastRun["actions"] = time.Now().Add(-2 * every)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("second Once: %v\n%s", err, log)
	}
	pages, listed = runListPages(t, fake.Requests()[before:])
	if len(pages) == 0 {
		t.Fatal("the second sweep did not list the runs at all")
	}
	for _, p := range pages {
		if p != "30" {
			t.Errorf("an ordinary sweep asked for per_page=%s, want thirty", p)
		}
	}
	if listed != 0 {
		t.Errorf("the second sweep listed jobs %d times for runs whose jobs it already wrote", listed)
	}

	// A backfill is its own process and primes every family; here only the
	// memory of the two sweeps above matters, so actions is made due again
	// under the backfill's collectors instead.
	before = len(fake.Requests())
	r.State.LastRun["actions"] = time.Now().Add(-2 * every)
	r.Backfill, r.BackfillSince = true, time.Now()
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("backfill Once: %v\n%s", err, log)
	}
	pages, listed = runListPages(t, fake.Requests()[before:])
	for _, p := range pages {
		if p != "100" {
			t.Errorf("a backfill asked for per_page=%s, want a hundred", p)
		}
	}
	if listed == 0 {
		t.Error("a backfill skipped the jobs an earlier sweep wrote; it must expand every run")
	}
}

// TestABackfillListsJobsUnlessTheConfigRefuses: a backfill lists every
// run's jobs by default, and the runs alone under backfill.jobs: false, the
// recovery of the runs a release before 2.10.0 kept one row of a second for.
// A sweep lists jobs either way.
func TestABackfillListsJobsUnlessTheConfigRefuses(t *testing.T) {
	t.Parallel()
	r, _, _ := fakeRunner(t)
	r.Backfill = true
	if !r.actions(time.Now()).Jobs {
		t.Error("a backfill with backfill.jobs unset lists no jobs")
	}
	off := false
	r.Cfg.Backfill.Jobs = &off
	if r.actions(time.Now()).Jobs {
		t.Error("a backfill under backfill.jobs: false lists jobs")
	}
	r.Backfill = false
	if !r.actions(time.Now()).Jobs {
		t.Error("a sweep under backfill.jobs: false lists no jobs")
	}
}

// TestTheFirstSweepRemembersEveryRepositorysRuns: actions is built once per
// repository, and on the first sweep the family is not yet marked for any
// of them. What the first repository's collector remembered must still be
// there when the second's is built, or the next sweep lists the jobs of
// every repository but the last again.
func TestTheFirstSweepRemembersEveryRepositorysRuns(t *testing.T) {
	t.Parallel()
	r, _, _ := fakeRunner(t)
	now := time.Now()
	first := r.actions(now)
	if first.PerPage != 100 || first.Walk.Pages != 10 {
		t.Errorf("the first sweep asks for %d pages of %d, want 10 of 100", first.Walk.Pages, first.PerPage)
	}
	seen := collect.RunKey{ID: 1, Attempt: 1}
	first.Expanded[seen] = now
	second := r.actions(now)
	if _, ok := second.Expanded[seen]; !ok {
		t.Error("the second repository of the first sweep forgot what the first one expanded")
	}

	// An ordinary sweep: pages of thirty, read to its window, with a ceiling
	// as high as the first sweep's.
	every, _ := r.Cfg.Interval("actions")
	r.State.LastRun["actions"] = now.Add(-every)
	ordinary := r.actions(now)
	if ordinary.PerPage != 30 || ordinary.Walk.Pages*ordinary.PerPage < first.Walk.Pages*first.PerPage {
		t.Errorf("an ordinary sweep asks for %d pages of %d, want pages of 30 reaching the %d runs of the first",
			ordinary.Walk.Pages, ordinary.PerPage, first.Walk.Pages*first.PerPage)
	}
	if ordinary.Refusals == nil {
		t.Error("an ordinary sweep keeps no memory of a timing GitHub refused")
	}
	if _, ok := ordinary.Expanded[seen]; !ok {
		t.Error("an ordinary sweep forgot what the first sweep expanded")
	}
}

// TestTheActionsWindowIsTwiceTheCadenceAndNeverUnderTwoHours: a quick
// cadence still reads two hours, so the exporter does not go empty between
// builds; a slow one reads two of its own cadences, so a late sweep still
// overlaps; and the first sweep of a fresh install reads a month.
func TestTheActionsWindowIsTwiceTheCadenceAndNeverUnderTwoHours(t *testing.T) {
	t.Parallel()
	r := pullsRunner(t)
	now := time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC)
	if got := r.actions(now); !got.Since.Equal(now.AddDate(0, 0, -30)) {
		t.Errorf("the first sweep reads from %s, want a month back", got.Since)
	}
	r.State.Mark("actions", now.Add(-15*time.Minute))
	if every, _ := r.Cfg.Interval("actions"); every != 15*time.Minute {
		t.Fatalf("actions cadence = %s, want the fifteen minute default", every)
	}
	if got := r.actions(now); !got.Since.Equal(now.Add(-2 * time.Hour)) {
		t.Errorf("a fifteen minute cadence reads from %s, want two hours back", got.Since)
	}
	r.Cfg.Every = config.Every{Families: map[string]string{"actions": "3h"}}
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := r.actions(now); !got.Since.Equal(now.Add(-6 * time.Hour)) {
		t.Errorf("a three hour cadence reads from %s, want two cadences back", got.Since)
	}
}

// TestActionsAfterAStopReachesBackToTheLastRun: a pass whose last run is older
// than its window starts a cadence before that run, never past the first
// sweep's month, with the first sweep's pages and a cap on the job listings
// wide enough for the runs of a night. A pass that is merely late is the
// ordinary one, pages of thirty and twenty job listings, whatever the cadence.
//
// Over the ten days to 2026-12-02, 28 of the 32 eight hour windows of the
// production store held a repository with more than thirty runs, the most 294.
func TestActionsAfterAStopReachesBackToTheLastRun(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, every             string
		stopped                 time.Duration
		since                   time.Time
		pages, perPage, jobRuns int
	}{
		{"on time", "15m", 15 * time.Minute, now.Add(-2 * time.Hour), 34, 30, 20},
		{"late", "15m", time.Hour, now.Add(-2 * time.Hour), 34, 30, 20},
		{"late to the second", "15m", 2 * time.Hour, now.Add(-2 * time.Hour), 34, 30, 20},
		{"late by a slow cadence", "3h", 5 * time.Hour, now.Add(-6 * time.Hour), 34, 30, 20},
		{"ten hours", "15m", 10 * time.Hour, now.Add(-10*time.Hour - 15*time.Minute), 10, 100, 300},
		{"ten hours at a slow cadence", "3h", 10 * time.Hour, now.Add(-13 * time.Hour), 10, 100, 300},
		{"sixty days", "15m", 60 * 24 * time.Hour, now.AddDate(0, 0, -30), 10, 100, 300},
	} {
		r := pullsRunner(t)
		r.Cfg.Every = config.Every{Families: map[string]string{"actions": tc.every}}
		if err := r.Cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		r.State.Mark("actions", now.Add(-tc.stopped))
		got := r.actions(now)
		if !got.Since.Equal(tc.since) || got.Walk.Pages != tc.pages || got.PerPage != tc.perPage || got.MaxJobRuns != tc.jobRuns {
			t.Errorf("%s: since %s, %d pages of %d, %d job listings; want since %s, %d of %d, %d", tc.name,
				got.Since, got.Walk.Pages, got.PerPage, got.MaxJobRuns, tc.since, tc.pages, tc.perPage, tc.jobRuns)
		}
	}
}
