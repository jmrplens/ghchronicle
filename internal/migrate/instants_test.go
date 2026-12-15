package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// movableRuns is a store holding runs on the second that a move would move,
// and jobs that carry no id to take an instant from.
func movableRuns() map[string]teardown.Whole {
	return map[string]teardown.Whole{
		"gh_workflow_run": {Exists: true, Movable: true},
		"gh_workflow_job": {Exists: true, Unmovable: 2},
	}
}

// TestAMoveIsPendingAndReadsNothingAgain: a store holding runs on the second
// owes the move and nothing else, no refill, no row lost, nobody's rows held
// back for, and only somebody's word applies it; one holding none, including
// one whose rows on the second carry no id, owes nothing; Graphite owes
// nothing; InfluxDB 2 is spoken about and never asked. Planning it changes
// nothing in the state file.
func TestAMoveIsPendingAndReadsNothingAgain(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil, "octocat", "hubot")
	influx := in.Inspectors[0].(*fakeStore)
	influx.wholes = movableRuns()
	before, err := json.Marshal(in.State)
	if err != nil {
		t.Fatal(err)
	}
	p := Make(t.Context(), in)
	after, err := json.Marshal(in.State)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("planning a move changed the state file:\n%s\n%s", before, after)
	}
	run := itemOf(t, p, "influxdb", runsMoved)
	if run.Status != Pending || len(run.Refill) > 0 || len(run.Lost) > 0 || len(run.Others) > 0 || run.Safe ||
		!slices.Contains(run.Unsafe, movedOnlyByYes) {
		t.Errorf("a store holding runs on the second plans %+v, want pending by somebody's word alone", run)
	}
	if job := itemOf(t, p, "influxdb", jobsMoved); job.Status != NotNeeded {
		t.Errorf("jobs on the second that carry no id plan %s (%s), want not needed", job.Status, job.Evidence)
	}
	if !slices.Contains(influx.asked, "gh_workflow_run") || !slices.Contains(influx.asked, "gh_workflow_job") {
		t.Errorf("the store was asked about %v, want both measurements of a move", influx.asked)
	}
	for _, store := range []string{"postgres", "elasticsearch", "graphite"} {
		if it := itemOf(t, p, store, runsMoved); it.Status != NotNeeded {
			t.Errorf("%s holds no run on the second and plans %s (%s)", store, it.Status, it.Evidence)
		}
	}
	// Written by 2.6.0 and never asked: they may hold runs on the second.
	for _, store := range []string{"sql", "telegraf"} {
		if it := itemOf(t, p, store, runsMoved); it.Status != Pending || len(it.Refill) > 0 {
			t.Errorf("%s, which cannot be asked, plans %s with refill %v", store, it.Status, it.Refill)
		}
	}

	in = upgradeInput(t, nil, nil, nil)
	two := &fakeStore{name: "influxdb", server: "InfluxDB 2.7.12", wholes: movableRuns()}
	in.Inspectors[0] = two
	if it := itemOf(t, Make(t.Context(), in), "influxdb", runsMoved); it.Status != Noted {
		t.Errorf("InfluxDB 2 plans %s (%s), want a note", it.Status, it.Evidence)
	}
	if slices.Contains(two.asked, "gh_workflow_run") {
		t.Errorf("InfluxDB 2 was asked about the runs it cannot move")
	}
}

// TestAStartNeverMovesOnItsOwn: under migrate: auto, a move pending in a
// store that can be asked is warned about and left, never applied.
func TestAStartNeverMovesOnItsOwn(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	in.TrustRecord = true
	in.Inspectors[0].(*fakeStore).wholes = movableRuns()
	Stamp(in.State, in.Config, in.Release)
	s, log := startOf(t, true)
	s.Plan = Make(t.Context(), in)
	s.State = in.State
	for _, c := range s.Decide(t.Context()) {
		if c.Item.Migration.Kind == Instant {
			t.Errorf("a start applies the move %s in %s on its own", c.Item.Migration.ID, c.Store)
		}
	}
	if got := linesOf(log.String(), "level=WARN", `msg="migration pending"`, "sink=influxdb",
		"migration="+runsMoved, "a move is applied only by -migrate -yes"); len(got) != 1 {
		t.Errorf("the move left pending is not warned about once:\n%s", log.String())
	}
}

// TestOnlyAMoverAppliesAMove: a store's way of clearing a measurement is
// never handed a move, whatever -migrate -yes was told: it would clear the
// runs nothing can read again. The move fails, the store was left as it
// was, and nothing is recorded or refilled.
func TestOnlyAMoverAppliesAMove(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	in.Inspectors[0].(*fakeStore).wholes = movableRuns()
	Stamp(in.State, in.Config, in.Release)
	var move []Chosen
	for _, st := range Make(t.Context(), in).Stores {
		for _, it := range st.Items {
			if st.Name == "influxdb" && it.Migration.ID == runsMoved {
				move = append(move, Chosen{Store: st.Name, Destination: st.Destination, Item: it})
			}
		}
	}
	if len(move) != 1 {
		t.Fatalf("the plan offers %d moves of runs in InfluxDB, want 1", len(move))
	}
	clearing := &fakeApplier{}
	refilled := 0
	a := Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Appliers: map[string]Applier{"influxdb": clearing},
		Refill:   func(context.Context, RefillWalk) error { refilled++; return nil },
		Log:      slog.New(slog.DiscardHandler), Resume: "run it again",
	}
	done, _ := a.Apply(t.Context(), move)
	if len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) {
		t.Errorf("a move handed to a clearing applier ended %+v, want left as it was", done.Results)
	}
	if len(clearing.done) > 0 || refilled > 0 {
		t.Errorf("the clearing applier ran %v and the refill %d times", clearing.done, refilled)
	}
	if rec := in.State.Stores["influxdb"]; rec != nil {
		if _, ok := rec.Applied[runsMoved]; ok {
			t.Errorf("a move nothing applied is recorded as applied")
		}
	}
}

// TestInstantsMovesOnlyAStoreThatHoldsNoneOnTheSecond is the rule that keeps
// a run read again from landing beside the row a store holds: a store gets
// each item at its own instant once the plan found it holds no row a move
// would move, or the state file records the move there and the store did not
// answer this time; never otherwise.
func TestInstantsMovesOnlyAStoreThatHoldsNoneOnTheSecond(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	in.Inspectors[0].(*fakeStore).wholes = movableRuns()
	in.Inspectors[2] = &fakeStore{name: "elasticsearch", err: errors.New("connection refused")}
	Stamp(in.State, in.Config, in.Release)
	got := Instants(Make(t.Context(), in), in.State)
	for _, c := range []struct {
		store, measurement string
		moved              bool
	}{
		{"influxdb", "gh_workflow_run", false},
		{"influxdb", "gh_workflow_job", true},
		{"postgres", "gh_workflow_run", true},
		{"elasticsearch", "gh_workflow_run", false},
		{"graphite", "gh_workflow_run", true},
		{"sql", "gh_workflow_run", false},
		{"telegraf", "gh_workflow_job", false},
	} {
		if got[c.store][c.measurement] != c.moved {
			t.Errorf("%s receives %s at each item's own instant: %v, want %v", c.store, c.measurement,
				got[c.store][c.measurement], c.moved)
		}
	}
	if _, named := got["loki"]; named {
		t.Errorf("Loki, which keeps no rows, is decided by the plan")
	}

	// The move applied in the store that does not answer now: its record
	// holds, and the store already holds each item at its own instant.
	in.State.Stores["elasticsearch"].MarkApplied(runsMoved, in.Now)
	in.State.Stores["sql"].MarkApplied(runsMoved, in.Now)
	got = Instants(Make(t.Context(), in), in.State)
	if !got["elasticsearch"]["gh_workflow_run"] || got["elasticsearch"]["gh_workflow_job"] {
		t.Errorf("a store that did not answer follows its record of each move: %v", got["elasticsearch"])
	}
	if !got["sql"]["gh_workflow_run"] {
		t.Errorf("the SQL file, the move applied, still receives each run at its second")
	}
}

// TestAnActionKeepsTheSecondWhereItCannotAsk is the Action's run: a new state
// file, stamped as every start stamps it, Telegraf and a SQL file beside a
// store that holds runs on the second. The record names this release as the
// first to write the SQL file and Telegraf, which says nothing of the store
// behind them, so neither is sent a run at its own instant, at this start or
// at the next one that trusts the record; only the move applied there moves
// them.
func TestAnActionKeepsTheSecondWhereItCannotAsk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in := Input{
		Config: planConfig(t, dir, nil), State: run.LoadState(filepath.Join(dir, "state.json")),
		Release: "2.10.0", Now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		Inspectors: []teardown.Inspector{
			&fakeStore{name: "influxdb", server: "InfluxDB 3 Enterprise 3.12.3", wholes: movableRuns()},
			&fakeStore{name: "postgres", server: "PostgreSQL 18.6"},
			&fakeStore{name: "elasticsearch", server: "Elasticsearch 9.5.3"},
		},
	}
	Stamp(in.State, in.Config, in.Release)
	for _, store := range []string{"sql", "telegraf"} {
		if rec := in.State.Stores[store]; rec == nil || rec.FirstWrittenBy != "2.10.0" {
			t.Fatalf("the stamp of a new state file left %s with %+v, want first written by 2.10.0", store, rec)
		}
	}
	for _, trust := range []bool{false, true} {
		in.TrustRecord = trust
		p := Make(t.Context(), in)
		got := Instants(p, in.State)
		for _, store := range []string{"sql", "telegraf"} {
			for _, m := range []string{"gh_workflow_run", "gh_workflow_job"} {
				if got[store][m] {
					t.Errorf("trusting the record %v, %s is sent %s at each item's own instant on a new state file",
						trust, store, m)
				}
			}
			if it := itemOf(t, p, store, runsMoved); it.Status != Pending {
				t.Errorf("trusting the record %v, the move in %s plans %s (%s), want pending", trust, store,
					it.Status, it.Evidence)
			}
		}
		if got["influxdb"]["gh_workflow_run"] {
			t.Errorf("InfluxDB, holding runs on the second, is sent each at its own instant")
		}
	}
	in.State.Stores["telegraf"].MarkApplied(runsMoved, in.Now)
	if got := Instants(Make(t.Context(), in), in.State); !got["telegraf"]["gh_workflow_run"] ||
		got["telegraf"]["gh_workflow_job"] {
		t.Errorf("Telegraf, the move of runs applied, is moved %v, want the runs alone", got["telegraf"])
	}
}

// TestAStoreFoundNotNeededStaysMovedWhenItDoesNotAnswer: a start that found a
// store holding no run on the second records it, and from then on sends each
// run at its own instant. A later start that has to ask the store about
// another change and gets no answer still does, or every run read again
// would be a second row beside the one the store holds at its own instant.
func TestAStoreFoundNotNeededStaysMovedWhenItDoesNotAnswer(t *testing.T) {
	t.Parallel()
	in := upgradeInput(t, nil, nil, nil)
	in.TrustRecord = true
	Stamp(in.State, in.Config, in.Release)
	in.State.Stores["postgres"].MarkNotNeeded(runsMoved, in.Now)
	in.Inspectors[1] = &fakeStore{name: "postgres", err: errors.New("connection refused")}
	p := Make(t.Context(), in)
	for _, st := range p.Stores {
		if st.Name == "postgres" && st.Err == nil {
			t.Fatalf("the store was not asked, so this is not the case: another change is settled by no record")
		}
	}
	got := Instants(p, in.State)
	if !got["postgres"]["gh_workflow_run"] {
		t.Errorf("a store found not needed and not answering now is sent each run at its second")
	}
	if got["postgres"]["gh_workflow_job"] {
		t.Errorf("a store not answering, with no record of the jobs, is sent each job at its own instant")
	}
}

// TestAStoreThatDoesNotAnswerIsHeldNotGuessed is the Action's start on a new
// state file against a store that does not answer, at all or about the runs:
// nothing on record says whether it was moved, so it is sent neither instant
// and Undecided names it, with why; a store that answers nothing at all is
// not asked about the commits' shape either, which holds them back too.
// Asked again, it is decided as the plan
// would have decided it: moved when it holds no run on the second, not moved
// when it does, and still an error while it does not answer.
func TestAStoreThatDoesNotAnswerIsHeldNotGuessed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	down := &fakeStore{name: "postgres", err: errors.New("context deadline exceeded")}
	mute := &fakeStore{name: "elasticsearch", server: "Elasticsearch 9.5.3", wholeErr: errors.New("timeout")}
	in := Input{
		Config: planConfig(t, dir, nil), State: run.LoadState(filepath.Join(dir, "state.json")),
		Release: "2.10.0", Now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), TrustRecord: true,
		Inspectors: []teardown.Inspector{
			&fakeStore{name: "influxdb", server: "InfluxDB 3 Enterprise 3.12.3"}, down, mute,
		},
	}
	Stamp(in.State, in.Config, in.Release)
	p := Make(t.Context(), in)
	moved, held, why := Instants(p, in.State), Undecided(p, in.State), Unanswered(p, in.State)
	// PostgreSQL answered nothing, so no reshape is decided there either;
	// Elasticsearch answered all but the runs, which is all but the moves,
	// the reviews' among them.
	for store, want := range map[string][]string{
		"postgres": {
			"gh_commit", "gh_contribution_day_repo", "gh_discussion", "gh_discussion_comment", "gh_fork",
			"gh_issue", "gh_issue_event", "gh_milestone", "gh_notification", "gh_pull_request", "gh_pull_request_review",
			"gh_repo_activity", "gh_review_thread", "gh_rule_failure", "gh_rule_suite", "gh_sponsorship", "gh_star",
			"gh_workflow_job", "gh_workflow_run",
		},
		"elasticsearch": {"gh_pull_request_review", "gh_workflow_job", "gh_workflow_run"},
	} {
		if got := slices.Sorted(slices.Values(held[store])); !slices.Equal(got, want) {
			t.Errorf("%s, which did not answer, holds back %v, want %v", store, got, want)
		}
		if moved[store]["gh_workflow_run"] || moved[store]["gh_workflow_job"] {
			t.Errorf("%s, which did not answer, is moved %v", store, moved[store])
		}
		if why[store] == nil {
			t.Errorf("%s is held with no reason given", store)
		}
	}
	for _, store := range []string{"influxdb", "graphite", "sql", "telegraf"} {
		if len(held[store]) > 0 {
			t.Errorf("%s, decided by an answer or by what it is, is held back %v", store, held[store])
		}
	}

	// Asked again with an empty record, as the writer asks.
	again := in
	again.State = &run.State{}
	if _, _, err := again.AskInstants(t.Context(), "postgres"); err == nil {
		t.Errorf("a store that still does not answer is decided")
	}
	down.err = nil
	down.server = "PostgreSQL 18.6"
	got, _, err := again.AskInstants(t.Context(), "postgres")
	if err != nil || !got["gh_workflow_run"] || !got["gh_workflow_job"] {
		t.Errorf("a store holding no run on the second answers %v, %v, want both moved", got, err)
	}
	mute.wholeErr, mute.wholes = nil, movableRuns()
	got, _, err = again.AskInstants(t.Context(), "elasticsearch")
	if err != nil || got["gh_workflow_run"] || !got["gh_workflow_job"] {
		t.Errorf("a store holding runs on the second answers %v, %v, want the jobs alone moved", got, err)
	}
	if _, _, err = again.AskInstants(t.Context(), "loki"); err == nil {
		t.Errorf("a store that is not configured as one a move concerns is decided")
	}
}
