package fakegh

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
)

// WaitingRun is the run of the fixtures that waits for approval: a fork's pull
// request, which GitHub lists completed with the conclusion action_required
// until somebody approves it or the pull request is closed.
const WaitingRun = 1000163140

// Approval is what has become of WaitingRun.
type Approval int

const (
	// NoneWaiting is the fixtures as every other suite reads them: no run
	// waits, and WaitingRun answers 404.
	NoneWaiting Approval = iota
	// Waiting lists it waiting, on the run listing and on the day's listing
	// of the runs waiting, and answers it so by id.
	Waiting
	// Running is approved, with its second attempt in progress.
	Running
	// Approved is that second attempt finished, a success, with its jobs.
	Approved
	// Closed is the pull request closed without an approval, which
	// concludes the first attempt failure at the close.
	Closed
	// Deleted is the run deleted while it waited, a 404.
	Deleted
)

// waitingFixtures is what WaitingRun answers by id at each stage; a stage
// with no entry answers 404.
var waitingFixtures = map[Approval]string{
	Waiting:  "actions_run_waiting.json",
	Running:  "actions_run_running.json",
	Approved: "actions_run_approved.json",
	Closed:   "actions_run_closed.json",
}

// SetApproval moves WaitingRun to a stage, for the sweep after it to find.
//
// Only Waiting puts it on the run listing. A run approved or closed after it
// was listed is, on a busy repository, behind the pages a sweep reads, which
// the listing orders by creation and not by change: what the collector then
// has is the run it held and the answer it gets by id.
func (s *Server) SetApproval(a Approval) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approval = a
}

// waiting answers what WaitingRun changes, and nothing at NoneWaiting: the run
// by id, and both listings while it waits, each the fixture's with the run
// added.
func (s *Server) waiting(r *http.Request) (answer, bool) {
	s.mu.Lock()
	stage := s.approval
	s.mu.Unlock()
	if stage == NoneWaiting {
		return answer{}, false
	}
	switch r.URL.Path {
	case repoPath + "/actions/runs/" + strconv.Itoa(WaitingRun) + "/jobs":
		// Closed without an approval, the run ran nothing, and its listing
		// names no job, as the 23 of jmrplens/gitlab-mcp-server closed so
		// answered on 2026-12-09. Every other stage lists the approved
		// attempt's.
		if stage != Closed {
			return answer{}, false
		}
		return s.render("actions_jobs_none.json"), true
	case repoPath + "/actions/runs/" + strconv.Itoa(WaitingRun):
		name, ok := waitingFixtures[stage]
		if !ok {
			return answer{}, false
		}
		return s.render(name), true
	case repoPath + "/actions/runs":
		q := r.URL.Query()
		if stage != Waiting || (q.Get("page") != "" && q.Get("page") != "1") {
			return answer{}, false
		}
		switch q.Get("status") {
		case "":
			return s.withWaiting("actions_runs.json"), true
		case "action_required":
			return s.withWaiting("actions_runs_none_waiting.json"), true
		}
	}
	return answer{}, false
}

// withWaiting is a run listing fixture with WaitingRun added to it, rendered
// as a fixture is and validated by what it is made of.
func (s *Server) withWaiting(listing string) answer {
	dec := json.NewDecoder(bytes.NewReader(s.bodies[listing]))
	dec.UseNumber()
	var env struct {
		Runs []json.RawMessage `json:"workflow_runs"`
	}
	if err := dec.Decode(&env); err != nil {
		s.tb.Errorf("%s: %v", listing, err)
		return answer{status: http.StatusInternalServerError, cost: 1}
	}
	env.Runs = append(env.Runs, json.RawMessage(s.bodies[waitingFixtures[Waiting]]))
	raw, err := json.Marshal(map[string]any{"total_count": len(env.Runs), "workflow_runs": env.Runs})
	if err != nil {
		s.tb.Errorf("%s with the run waiting: %v", listing, err)
		return answer{status: http.StatusInternalServerError, cost: 1}
	}
	return answer{status: http.StatusOK, contentType: jsonType, etag: etagOf(raw), cost: 1, body: s.resolve(raw)}
}
