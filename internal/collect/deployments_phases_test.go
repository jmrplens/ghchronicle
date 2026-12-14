package collect

import (
	"testing"
	"time"
)

// at is one status of a test deployment: its state and its offset in seconds
// from the deployment's creation.
type at struct {
	state   string
	seconds int
}

// deploymentAt builds a deployment created at 12:00:00 whose statuses are
// given newest first, as GitHub lists them; the first is also the latest
// status.
func deploymentAt(state string, statuses ...at) map[string]any {
	created := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	n := &deploymentNode{DatabaseID: 1, CreatedAt: created, State: state, Environment: "production", Task: "deploy"}
	for _, s := range statuses {
		n.Statuses.Nodes = append(n.Statuses.Nodes, statusNode{
			State: s.state, CreatedAt: created.Add(time.Duration(s.seconds) * time.Second),
		})
	}
	if len(n.Statuses.Nodes) > 0 {
		latest := n.Statuses.Nodes[0]
		n.LatestStatus = &struct {
			State          string    `json:"state"`
			CreatedAt      time.Time `json:"createdAt"`
			LogURL         string    `json:"logUrl"`
			EnvironmentURL string    `json:"environmentUrl"`
		}{State: latest.State, CreatedAt: latest.CreatedAt}
	}
	repo := Repo{Owner: "o", Name: "n", FullName: "o/n"}
	return n.point(repo, repoTags(repo.Owner, repo.Name)).Fields
}

// wantSeconds holds each named field to its value, and every phase not named
// to being absent.
func wantSeconds(t *testing.T, fields map[string]any, want map[string]int) {
	t.Helper()
	for _, name := range []string{"seconds_to_status", "seconds_waiting", "seconds_queued", "seconds_running", "seconds_live"} {
		got, has := fields[name]
		w, wanted := want[name]
		switch {
		case wanted && !has:
			t.Errorf("%s absent, want %d", name, w)
		case !wanted && has:
			t.Errorf("%s = %v, want it absent", name, got)
		case wanted && got != w:
			t.Errorf("%s = %v, want %d", name, got, w)
		}
	}
}

// TestDeploymentStatusesGiveASupersededDeploymentItsTimeToStatus: the
// measured chain of a superseded deployment, newest first. Up to 2.11.0 its
// latest status, INACTIVE, was all that was read, so it got no time to status
// unless a sweep had seen it live: 1,428 of the 3,386 successful deployments
// stored on 2026-12-14 had none.
func TestDeploymentStatusesGiveASupersededDeploymentItsTimeToStatus(t *testing.T) {
	t.Parallel()
	fields := deploymentAt("INACTIVE",
		at{"INACTIVE", 18000}, at{"SUCCESS", 306}, at{"IN_PROGRESS", 205}, at{"QUEUED", 2}, at{"WAITING", 1})
	wantSeconds(t, fields, map[string]int{
		"seconds_to_status": 306, "seconds_waiting": 1, "seconds_queued": 203,
		"seconds_running": 101, "seconds_live": 18000,
	})
}

// TestPhasesAtOneSecondFollowTheirOrder: GitHub dates statuses to the second,
// and the order it lists one second's in is its own, not a promise: one chain
// read on 2026-12-14 was listed INACTIVE, SUCCESS, QUEUED, IN_PROGRESS,
// WAITING, QUEUED after IN_PROGRESS, all in one second. Taken as listed, the
// queue would have ended before it began.
func TestPhasesAtOneSecondFollowTheirOrder(t *testing.T) {
	t.Parallel()
	fields := deploymentAt("INACTIVE",
		at{"INACTIVE", 60}, at{"SUCCESS", 0}, at{"QUEUED", 0}, at{"IN_PROGRESS", 0}, at{"WAITING", 0})
	wantSeconds(t, fields, map[string]int{
		"seconds_to_status": 0, "seconds_waiting": 0, "seconds_queued": 0,
		"seconds_running": 0, "seconds_live": 60,
	})

	// And a queue that began in the same second the run did, a second after
	// the wait, is the wait's second and no more.
	fields = deploymentAt("ACTIVE", at{"SUCCESS", 30}, at{"QUEUED", 1}, at{"IN_PROGRESS", 1}, at{"WAITING", 0})
	wantSeconds(t, fields, map[string]int{
		"seconds_to_status": 30, "seconds_waiting": 1, "seconds_queued": 0, "seconds_running": 29,
	})
}

// TestAPendingDeploymentKeepsItsTimeToStatus: one held at an approval, as one
// of this account's has been since 2026-06-28, has nothing that concluded it.
// Its time to status stays what the latest status says, as before 2.12.0, and
// only the phases that ended are written, none of them as a 0 it has not
// earned.
func TestAPendingDeploymentKeepsItsTimeToStatus(t *testing.T) {
	t.Parallel()
	wantSeconds(t, deploymentAt("QUEUED", at{"QUEUED", 2}), map[string]int{"seconds_to_status": 2})
	// Waited a minute for a reviewer and is now waiting for a runner: the wait
	// ended, the queue has not.
	wantSeconds(t, deploymentAt("QUEUED", at{"QUEUED", 61}, at{"WAITING", 1}), map[string]int{
		"seconds_to_status": 61, "seconds_waiting": 60,
	})
	// Running now: the wait and the queue ended, the run has not.
	wantSeconds(t, deploymentAt("IN_PROGRESS", at{"IN_PROGRESS", 9}, at{"QUEUED", 4}, at{"WAITING", 1}), map[string]int{
		"seconds_to_status": 9, "seconds_waiting": 3, "seconds_queued": 5,
	})
}

// TestAPhaseNeverEnteredIsZero: a deployment to an environment with no rules
// is created straight into the queue, or straight into its run, and it waited
// 0 s for anything it never went through, which is what happened and keeps the
// SQL columns present from the first pass.
func TestAPhaseNeverEnteredIsZero(t *testing.T) {
	t.Parallel()
	wantSeconds(t, deploymentAt("ACTIVE", at{"SUCCESS", 40}, at{"IN_PROGRESS", 5}), map[string]int{
		"seconds_to_status": 40, "seconds_waiting": 0, "seconds_queued": 0, "seconds_running": 35,
	})
	// Rejected by a reviewer: it waited until the rejection and never ran.
	wantSeconds(t, deploymentAt("FAILURE", at{"FAILURE", 300}, at{"WAITING", 1}), map[string]int{
		"seconds_to_status": 300, "seconds_waiting": 299, "seconds_queued": 0, "seconds_running": 0,
	})
	// Queued and then failed without ever running: the queue lasted until it
	// concluded.
	wantSeconds(t, deploymentAt("ERROR", at{"ERROR", 20}, at{"QUEUED", 2}), map[string]int{
		"seconds_to_status": 20, "seconds_waiting": 0, "seconds_queued": 18, "seconds_running": 0,
	})
}

// TestADeploymentWhoseStatusesAreGoneKeepsWhatItHad: measured on 2026-12-14,
// GitHub serves a superseded deployment older than 90 days with its INACTIVE
// status alone, 1,394 of the 3,532 this account has, every one created before
// 2026-09-15. There is nothing to conclude from, so it gets no time to status
// and no phase, only how long it stayed live, as before 2.12.0: a store that
// merges fields keeps the time to status a sweep of its first 90 days wrote.
func TestADeploymentWhoseStatusesAreGoneKeepsWhatItHad(t *testing.T) {
	t.Parallel()
	wantSeconds(t, deploymentAt("INACTIVE", at{"INACTIVE", 7200}), map[string]int{"seconds_live": 7200})
}

// TestTheConcludingStatusIsTheFirst: a status that concluded the deployment
// ends its phases, and what came after it, a second run's statuses included,
// is not part of how long it took.
func TestTheConcludingStatusIsTheFirst(t *testing.T) {
	t.Parallel()
	wantSeconds(t, deploymentAt("ACTIVE",
		at{"SUCCESS", 900}, at{"IN_PROGRESS", 800}, at{"QUEUED", 700},
		at{"FAILURE", 60}, at{"IN_PROGRESS", 10}, at{"QUEUED", 5}),
		map[string]int{
			"seconds_to_status": 60, "seconds_waiting": 0, "seconds_queued": 5, "seconds_running": 50,
		})
}

// TestADeploymentSupersededWhileHeldHasNoPhase: auto_inactive marks every
// earlier deployment of an environment INACTIVE once a newer one succeeds,
// one still held at an approval or queued for a runner included. INACTIVE is
// no part of a deployment's own progress, so it ends no phase: such a
// deployment never concluded, and gets only how long it stayed live, as the
// panel's description says ("a deployment held at an approval that never
// concluded has neither").
func TestADeploymentSupersededWhileHeldHasNoPhase(t *testing.T) {
	t.Parallel()
	wantSeconds(t, deploymentAt("INACTIVE", at{"INACTIVE", 900}, at{"WAITING", 1}), map[string]int{"seconds_live": 900})
	wantSeconds(t, deploymentAt("INACTIVE", at{"INACTIVE", 900}, at{"QUEUED", 1}), map[string]int{"seconds_live": 900})
	// Approved and then superseded in the queue: the wait ended at the queue,
	// the queue never did.
	wantSeconds(t, deploymentAt("INACTIVE", at{"INACTIVE", 900}, at{"QUEUED", 61}, at{"WAITING", 1}), map[string]int{
		"seconds_waiting": 60, "seconds_live": 900,
	})
}

// TestAWholeWalkStopsAtTheUnboundedCeiling: a list walked whole on a sweep
// pages past Walk's own bound, but not past the ceiling every unbounded walk
// keeps, since an API that answers hasNextPage for ever is a bug on its side
// and would be an endless loop on ours.
func TestAWholeWalkStopsAtTheUnboundedCeiling(t *testing.T) {
	t.Parallel()
	repo := Repo{Owner: "o", Name: "n", FullName: "o/n"}
	page := deploymentPage{}
	page.Deployments.TotalCount = 1
	page.Deployments.PageInfo = pageInfo{HasNextPage: true, EndCursor: "c"}
	page.Deployments.Nodes = []deploymentNode{{DatabaseID: 1, CreatedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}}
	for _, tc := range []struct {
		name  string
		whole bool
		page  int
		goes  bool
	}{
		{"a sweep's newest page", false, 1, false},
		{"a whole walk deep in", true, 500, true},
		{"a whole walk below the ceiling", true, Unbounded.limit(1) - 1, true},
		{"a whole walk at the ceiling", true, Unbounded.limit(1), false},
	} {
		d := Deployments{Repos: []Repo{repo}, Whole: func(string) bool { return tc.whole }}
		w := d.walker()
		w.page = tc.page
		w.take(repo, page)
		if goes := len(w.next) > 0; goes != tc.goes {
			t.Errorf("%s: goes on = %v, want %v", tc.name, goes, tc.goes)
		}
	}
}
