package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"testing"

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
