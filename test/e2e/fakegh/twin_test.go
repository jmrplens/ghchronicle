package fakegh

import (
	"encoding/json"
	"testing"
)

// TestDroppingTheTwinRunLeavesEveryOtherRun: the docker suite's fake lists
// every run of the fixtures but the one that shares its second with another,
// with each id written as the number it was, and the listing's count with it.
func TestDroppingTheTwinRunLeavesEveryOtherRun(t *testing.T) {
	t.Parallel()
	s := New(t, "../testdata")
	var before struct {
		Runs []struct {
			ID int64 `json:"id"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(s.bodies["actions_runs.json"], &before); err != nil {
		t.Fatal(err)
	}
	s.DropTwinRun()
	var after struct {
		Total int `json:"total_count"`
		Runs  []struct {
			ID         int64  `json:"id"`
			FinishedAt string `json:"updated_at"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(s.bodies["actions_runs.json"], &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Runs) != len(before.Runs)-1 || after.Total != len(after.Runs) {
		t.Fatalf("%d runs of %d left, total_count %d", len(after.Runs), len(before.Runs), after.Total)
	}
	for k, r := range after.Runs {
		if r.ID == TwinRun {
			t.Errorf("run %d is still listed", TwinRun)
		}
		if r.FinishedAt == "" || r.ID == 0 {
			t.Errorf("run %d of the listing lost its id or its date: %+v", k, r)
		}
	}
}
