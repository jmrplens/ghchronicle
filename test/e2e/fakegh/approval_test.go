package fakegh

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

// TestTheWaitingRunIsListedOnlyWhileItWaits holds SetApproval to what each
// stage serves: the run on both listings while it waits and on neither after,
// each listing counting what it lists, a validator that tells the two listings
// of the same fixture apart, and by id the stage's answer or a 404.
func TestTheWaitingRunIsListedOnlyWhileItWaits(t *testing.T) {
	t.Parallel()
	s := New(t, fixtures)
	const listing = repoPath + "/actions/runs?per_page=100&page=1"
	const waiting = repoPath + "/actions/runs?status=action_required&per_page=100&page=1"
	byID := repoPath + "/actions/runs/" + strconv.Itoa(WaitingRun)

	ids := func(path string) (map[int64]bool, string) {
		t.Helper()
		r := get(t, s, path, "")
		var env struct {
			Total int `json:"total_count"`
			Runs  []struct {
				ID         int64  `json:"id"`
				Conclusion string `json:"conclusion"`
				Created    string `json:"created_at"`
			} `json:"workflow_runs"`
		}
		if err := json.Unmarshal(r.Body, &env); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if env.Total != len(env.Runs) {
			t.Errorf("%s counts %d and lists %d", path, env.Total, len(env.Runs))
		}
		out := map[int64]bool{}
		for _, run := range env.Runs {
			if run.ID == WaitingRun && (run.Conclusion != "action_required" || run.Created[0] == '@') {
				t.Errorf("%s lists the run waiting as %+v", path, run)
			}
			out[run.ID] = true
		}
		return out, r.Header.Get("ETag")
	}

	for _, stage := range []Approval{NoneWaiting, Waiting, Running, Approved, Closed, Deleted} {
		s.SetApproval(stage)
		listed, listedTag := ids(listing)
		seeded, seededTag := ids(waiting)
		if listed[WaitingRun] != (stage == Waiting) || seeded[WaitingRun] != (stage == Waiting) {
			t.Errorf("stage %d: listed %t, on the day's listing %t", stage, listed[WaitingRun], seeded[WaitingRun])
		}
		if len(seeded) > 1 || !listed[1000163135] {
			t.Errorf("stage %d: the day's listing holds %v and the run listing lost the fixtures' runs: %v", stage, seeded, listed)
		}
		if listedTag == "" || listedTag == seededTag {
			t.Errorf("stage %d: validators %q and %q", stage, listedTag, seededTag)
		}
		r := get(t, s, byID, "")
		_, answers := waitingFixtures[stage]
		if (r.StatusCode == http.StatusOK) != answers || (!answers && r.StatusCode != http.StatusNotFound) {
			t.Errorf("stage %d: the run by id answered %d", stage, r.StatusCode)
		}
	}
}
