package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// heldSweeps runs one -once sweep per stage of the run waiting for approval,
// actions due at each, every other family at the first alone, and returns the
// rows the file sink was handed over all of them and the state file after
// each.
func heldSweeps(t *testing.T, stages ...fakegh.Approval) ([]lpPoint, []map[string]json.RawMessage) {
	t.Helper()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "points.lp")
	cfg := writeSinkConfigAt(t, dir, gh.URL(), "  file:\n    path: "+out+"\n    format: influx", map[string]string{"actions": "1s"})
	var states []map[string]json.RawMessage
	for i, stage := range stages {
		gh.SetApproval(stage)
		sweepOnce(t, cfg)
		b, readErr := os.ReadFile(filepath.Join(dir, "state.json"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(b, &state); err != nil {
			t.Fatal(err)
		}
		states = append(states, state)
		if i < len(stages)-1 {
			// A cadence of a second, so the next process finds it due.
			time.Sleep(1100 * time.Millisecond)
		}
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return parseLineProtocol(t, string(raw)), states
}

// holds reports whether a state file holds the run waiting for approval.
func holds(state map[string]json.RawMessage) bool {
	var held map[string][]struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(state["held_runs"], &held)
	for _, runs := range held {
		for _, run := range runs {
			if run.ID == fakegh.WaitingRun {
				return true
			}
		}
	}
	return false
}

// rowsOfRun is the rows of one measurement that name a run, by its run_id.
func rowsOfRun(points []lpPoint, measurement string, run int64) []lpPoint {
	var out []lpPoint
	for _, p := range points {
		if p.Measurement == measurement && fmt.Sprint(p.Fields["run_id"]) == strconv.FormatInt(run, 10) {
			out = append(out, p)
		}
	}
	return out
}

// noRowWaits fails on any row of a run written while it waited.
func noRowWaits(t *testing.T, points []lpPoint) {
	t.Helper()
	for _, p := range points {
		if p.Measurement == "gh_workflow_run" && p.Tags["conclusion"] == "action_required" {
			t.Errorf("a run was written while it waited for approval: %v %v", p.Tags, p.Fields)
		}
	}
}

// second is a row's instant to its second, which is what a fixture spells:
// the file sink is moved, so a run lies at an instant of its own inside it.
func second(p lpPoint) time.Time { return time.Unix(0, p.Time).UTC().Truncate(time.Second) }

// TestARunApprovedAfterItWasListed: a fork's pull request run is listed waiting
// for approval, then approved and running, then finished. Three sweeps write
// one row of it, its second attempt where that attempt finished, with that
// attempt's job, and none of it waiting; and the state file holds nothing
// once the row is written.
func TestARunApprovedAfterItWasListed(t *testing.T) {
	t.Parallel()
	points, states := heldSweeps(t, fakegh.Waiting, fakegh.Running, fakegh.Approved)
	noRowWaits(t, points)
	rows := rowsOfRun(points, "gh_workflow_run", fakegh.WaitingRun)
	if len(rows) != 1 {
		t.Fatalf("%d rows of the run approved, want one: %v", len(rows), rows)
	}
	want := fakegh.DaysAgo(1).Add(10*time.Hour + 5*time.Minute)
	if row := rows[0]; fmt.Sprint(row.Fields["attempt"]) != "2" || row.Tags["conclusion"] != "success" || !second(row).Equal(want) {
		t.Errorf("the run approved was written as %v %v at %s, want attempt 2 success at %s", row.Tags, row.Fields, second(row), want)
	}
	jobs := rowsOfRun(points, "gh_workflow_job", fakegh.WaitingRun)
	if len(jobs) != 1 || jobs[0].Tags["attempt"] != "2" {
		t.Errorf("the jobs of the run approved: %v", jobs)
	}
	if !holds(states[0]) || !holds(states[1]) || holds(states[2]) {
		t.Errorf("held after each sweep: %t, %t, %t; want while it waited and ran, and not once written",
			holds(states[0]), holds(states[1]), holds(states[2]))
	}
}

// TestARunClosedWithoutApproval: the pull request is closed while its run
// waits, which concludes that attempt failure at the close. Two sweeps write
// one row of it, there, and let it go. It ran nothing, so the row says it ran
// no job and carries no duration, where up to 2.11.0's pending list it was a
// failure lasting the whole wait.
func TestARunClosedWithoutApproval(t *testing.T) {
	t.Parallel()
	points, states := heldSweeps(t, fakegh.Waiting, fakegh.Closed)
	if !holds(states[0]) || holds(states[1]) {
		t.Errorf("held after each sweep: %t, %t; want while it waited alone", holds(states[0]), holds(states[1]))
	}
	noRowWaits(t, points)
	rows := rowsOfRun(points, "gh_workflow_run", fakegh.WaitingRun)
	if len(rows) != 1 {
		t.Fatalf("%d rows of the run closed, want one: %v", len(rows), rows)
	}
	closed := fakegh.DaysAgo(1).Add(12 * time.Hour)
	if row := rows[0]; row.Tags["conclusion"] != "failure" || !second(row).Equal(closed) ||
		fmt.Sprint(row.Fields["jobless"]) != "true" || row.Fields["duration_seconds"] != nil {
		t.Errorf("the run closed was written as %v %v at %s, want a failure that ran no job, with no duration, at %s",
			row.Tags, row.Fields, second(row), closed)
	}
}
