package run

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestARefusedSweepMovesNoMark is the reproduction of item 15 inside the
// package: a first sweep whose store refused every write used to mark every
// family as run and record the one-off walks as done, so the second sweep, the
// store healthy, read the narrow window past everything the first had read.
// Nothing may move until the rows are delivered, and everything moves on the
// sweep that delivers them.
func TestARefusedSweepMovesNoMark(t *testing.T) {
	t.Parallel()
	down := errors.New("503 Service Unavailable")
	store := &captured{name: "store", fail: func() error { return down }}
	r, _, log := fakeRunner(t, store)
	r.Cfg.Every.Families = map[string]string{"deps": "24h"}
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r.Now = func() time.Time { return start }
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	assertNoMarkMoved(t, r.State)
	commits := store.measured("gh_commit")
	if commits == 0 {
		t.Fatal("the fake offered no commit, so this proves nothing")
	}

	// The store is back a tick later, which is when the back-off lets the
	// families it refused run again.
	store.fail = nil
	tick, _ := r.tick()
	later := start.Add(tick)
	r.Now = func() time.Time { return later }
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("second Once: %v\n%s", err, log)
	}
	if store.measured("gh_commit") < 2*commits {
		t.Errorf("the second sweep offered %d commits after the first offered %d, want them all again",
			store.measured("gh_commit")-commits, commits)
	}
	assertEveryMarkMoved(t, r.State, later)
}

// refusedFamilies are the families of the fake account that write rows,
// whose marks a refused sweep must leave alone.
var refusedFamilies = []string{"commits", "issues", "stars", "events", "notifs", "actions", "traffic", "deps", "reported"}

// assertNoMarkMoved holds the state a refused sweep leaves to recording
// nothing as delivered.
func assertNoMarkMoved(t *testing.T, s *State) {
	t.Helper()
	for _, family := range refusedFamilies {
		if when, marked := s.LastRun[family]; marked {
			t.Errorf("%s was marked as run at %s although the store refused its rows", family, when)
		}
	}
	switch {
	case len(s.FirstSaw) > 0:
		t.Errorf("the stargazer walk of %v was recorded as done", s.FirstSaw)
	case len(s.HistoryRead) > 0:
		t.Errorf("the star history of %v was recorded as read", s.HistoryRead)
	case len(s.LastHead) > 0:
		t.Errorf("the dependency head of %v was recorded", s.LastHead)
	case len(s.CommitHead) > 0:
		t.Errorf("the commit head of %v was recorded", s.CommitHead)
	case len(s.LastFull) > 0:
		t.Errorf("the day's reads %v were recorded", s.LastFull)
	case !s.LastNotified.IsZero() || s.LastEvent != "":
		t.Errorf("the inbox was cut at %s and the feed at %q", s.LastNotified, s.LastEvent)
	case !s.Reported.Notified.IsZero() || !s.Reported.Scanned.IsZero():
		t.Errorf("the advisory inbox and database were read to %s and %s", s.Reported.Notified, s.Reported.Scanned)
	}
}

// assertEveryMarkMoved holds the state the sweep that delivered the rows
// leaves to recording all of it.
func assertEveryMarkMoved(t *testing.T, s *State, at time.Time) {
	t.Helper()
	for _, family := range refusedFamilies {
		if when := s.LastRun[family]; !when.Equal(at) {
			t.Errorf("%s marked at %s, want the sweep that delivered it, %s", family, when, at)
		}
		if _, kept := s.LastRun[family+refusedSince]; kept {
			t.Errorf("%s still carries its refusal after a pass was delivered", family)
		}
	}
	switch {
	case len(s.FirstSaw) == 0 || len(s.HistoryRead) == 0 || len(s.LastHead) == 0 || len(s.CommitHead) == 0:
		t.Errorf("the walks were not recorded once delivered: %+v", s)
	case len(s.LastFull) == 0 || s.LastNotified.IsZero() || s.LastEvent == "" || s.Reported.Scanned.IsZero():
		t.Errorf("the windows did not move once delivered: %+v", s)
	}
}

// refusalRunner is a runner of two families, one every quarter hour, which
// sets the tick, and one every twelve hours.
func refusalRunner(t *testing.T) *Runner {
	t.Helper()
	r := pullsRunner(t)
	r.Cfg.Every = everyOnly("ratelimit", "keys")
	r.Cfg.Every.Families["ratelimit"] = "15m"
	r.Cfg.Every.Families["keys"] = "12h"
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestARefusedFamilyBacksOffAndGivesUpAfterADay: a store down for a day must
// not have a slow family read GitHub again on every tick, nor hold it back for
// ever. Each wait is the time since the first refusal, from a tick up to the
// family's own cadence, and after a day the family is marked whatever the
// sink says.
func TestARefusedFamilyBacksOffAndGivesUpAfterADay(t *testing.T) {
	t.Parallel()
	r := refusalRunner(t)
	every, _ := r.Cfg.Interval("keys")
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	var passes []time.Duration
	marked := false
	for now := start; !marked && now.Sub(start) < 3*24*time.Hour; now = now.Add(15 * time.Minute) {
		if !r.due("keys", every, now) || r.backingOff("keys", every, now) {
			continue
		}
		passes = append(passes, now.Sub(start))
		if r.taken("keys", true, false, now) {
			r.markRun("keys", true, now)
			marked = true
		}
	}
	want := []time.Duration{
		0, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour,
		4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour,
	}
	if len(passes) != len(want) {
		t.Fatalf("passes at %v, want %v", passes, want)
	}
	for i := range want {
		if passes[i] != want[i] {
			t.Fatalf("passes at %v, want %v", passes, want)
		}
	}
	// Given up on: the next refusal is marked at once, the cadence rules
	// again, and the first pass delivered clears the record.
	next := start.Add(24*time.Hour + every)
	if r.backingOff("keys", every, next) || !r.due("keys", every, next) {
		t.Error("a family given up on did not follow its cadence again")
	}
	if !r.taken("keys", true, false, next) {
		t.Error("a family given up on was held back again by the same sink")
	}
	r.taken("keys", true, true, next)
	if _, kept := r.State.LastRun["keys"+refusedSince]; kept {
		t.Error("a delivered pass left the refusal on record")
	}
}

// TestAFastFamilyIsNotSlowedByTheBackOff: its cadence is the tick, so the wait
// is never longer than the cadence it would have run at anyway.
func TestAFastFamilyIsNotSlowedByTheBackOff(t *testing.T) {
	t.Parallel()
	r := refusalRunner(t)
	every, _ := r.Cfg.Interval("ratelimit")
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	for now := start; now.Sub(start) < 6*time.Hour; now = now.Add(every) {
		if r.backingOff("ratelimit", every, now) {
			t.Fatalf("a refused quarter hour family was held back at %s", now.Sub(start))
		}
		r.taken("ratelimit", true, false, now)
	}
}

// TestAPassWithNothingToDeliverSaysNothingAboutTheSinks: it is marked, the
// cadence rules, and the refusal before it still counts towards the day.
func TestAPassWithNothingToDeliverSaysNothingAboutTheSinks(t *testing.T) {
	t.Parallel()
	r := refusalRunner(t)
	every, _ := r.Cfg.Interval("keys")
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	r.taken("keys", true, false, start)
	quiet := start.Add(time.Hour)
	if !r.taken("keys", false, true, quiet) {
		t.Fatal("a pass with no rows was held back")
	}
	r.markRun("keys", true, quiet)
	if r.backingOff("keys", every, quiet.Add(every)) {
		t.Error("a family marked after its refusal is still backed off")
	}
	if first := r.State.LastRun["keys"+refusedSince]; !first.Equal(start) {
		t.Errorf("the refusal is dated %s after a pass with no rows, want %s", first, start)
	}
}

// TestAWalkThatDeliversARepositoryAtATimeSettlesItsMarks: the marks of a
// repository whose rows a sink refused stay where they were, and the others'
// move with their rows.
func TestAWalkThatDeliversARepositoryAtATimeSettlesItsMarks(t *testing.T) {
	t.Parallel()
	r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	for _, full := range []string{"o/a", "o/b"} {
		r.later(full, func() { r.State.MarkHistory(full, now) })
	}
	r.later("", func() { r.State.LastEvent = "1" })
	r.settleRepoMarks("o/a", true)
	r.settleRepoMarks("o/b", false)
	if _, read := r.State.HistoryRead["o/b"]; read {
		t.Error("a repository whose rows were refused was recorded as read")
	}
	if _, read := r.State.HistoryRead["o/a"]; !read {
		t.Error("a repository whose rows were delivered was not recorded as read")
	}
	if r.State.LastEvent != "" || len(r.pending) != 1 {
		t.Fatalf("the account's mark moved with a repository's: %q, %d pending", r.State.LastEvent, len(r.pending))
	}
	r.settleMarks(false)
	if r.State.LastEvent != "" || len(r.pending) != 0 {
		t.Errorf("a refused pass moved the feed to %q", r.State.LastEvent)
	}
}

// TestOneSinkThatTookTheRowsDoesNotMakeThemDelivered: Loki takes every point
// and writes only the events, so a rule of "some sink took them" would mark a
// family whose commits InfluxDB refused exactly as before.
func TestOneSinkThatTookTheRowsDoesNotMakeThemDelivered(t *testing.T) {
	t.Parallel()
	took := &captured{name: "loki"}
	refused := &captured{name: "influxdb", fail: func() error { return errors.New("503") }}
	r, _, _ := fakeRunner(t, took, refused)
	points := []sink.Point{{Measurement: "gh_commit", Tags: map[string]string{"sha": "a"}, Fields: map[string]any{"n": 1}, Time: time.Unix(1, 0)}}
	if r.emit(t.Context(), "commits", points) {
		t.Fatal("rows one sink refused were reported delivered")
	}
	if r.taken("commits", true, false, time.Now()) {
		t.Error("a family whose rows one sink refused was taken as delivered")
	}
}
