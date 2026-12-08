package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTheItemsOfOneSecondAreAllCounted sweeps the fake GitHub's twins, items
// that share their second and every tag, into the file sink, which is moved
// from the start: the two runs are two rows inside that second, each at an
// instant of its own, and so are their jobs; the two inbox threads, one read
// and one unread, are one row that counts two and is unread; and so are the
// two analyses, the two artifacts and the two failed rule suites.
func TestTheItemsOfOneSecondAreAllCounted(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "points.lp")
	cfg := writeSinkConfig(t, dir, gh.URL(), "  file:\n    path: "+out+"\n    format: influx")
	sweepOnce(t, cfg)
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	points := parseLineProtocol(t, string(raw))

	twoInOneSecond(t, points, "gh_workflow_run", func(p lpPoint) bool {
		return p.Tags["event"] == "push" && p.Tags["conclusion"] == "success"
	})
	twoInOneSecond(t, points, "gh_workflow_job", func(p lpPoint) bool { return p.Tags["job_name"] == "lint" })

	inbox := countedTwice(t, points, "gh_notification", "notifications", func(p lpPoint) bool { return p.Tags["reason"] == "mention" })
	for _, p := range inbox {
		if p.Fields["is_unread"] != true {
			t.Errorf("the row of a read and an unread thread is not unread: %v", p.Fields)
		}
	}
	countedTwice(t, points, "gh_code_scanning_analysis", "analyses", func(p lpPoint) bool { return p.Tags["ref"] == "main" })
	countedTwice(t, points, "gh_artifact", "artifacts", func(p lpPoint) bool { return p.Tags["artifact"] == "coverage" })
	countedTwice(t, points, "gh_rule_suite", "suites", func(lpPoint) bool { return true })
}

// bySecond is the points of a measurement that keep says, by their second.
func bySecond(points []lpPoint, measurement string, keep func(lpPoint) bool) map[int64][]lpPoint {
	out := map[int64][]lpPoint{}
	for _, p := range points {
		if p.Measurement == measurement && keep(p) {
			sec := time.Unix(0, p.Time).Truncate(time.Second).UnixNano()
			out[sec] = append(out[sec], p)
		}
	}
	return out
}

// twoInOneSecond fails unless some second holds two rows of the measurement
// at two instants of their own, and fails on any row on its whole second.
func twoInOneSecond(t *testing.T, points []lpPoint, measurement string, keep func(lpPoint) bool) {
	t.Helper()
	found := false
	for sec, rows := range bySecond(points, measurement, keep) {
		instants := map[int64]bool{}
		for _, p := range rows {
			instants[p.Time] = true
			if p.Time == sec {
				t.Errorf("%s written at its second, %d, in a moved store", measurement, p.Time)
			}
		}
		found = found || len(instants) >= 2
	}
	if !found {
		t.Errorf("no two rows of %s inside one second: %v", measurement, bySecond(points, measurement, keep))
	}
}

// countedTwice is the rows of the measurement whose count field says two,
// and fails when there is none.
func countedTwice(t *testing.T, points []lpPoint, measurement, count string, keep func(lpPoint) bool) []lpPoint {
	t.Helper()
	var folded []lpPoint
	for _, p := range points {
		if p.Measurement == measurement && keep(p) && fmt.Sprint(p.Fields[count]) == "2" {
			folded = append(folded, p)
		}
	}
	if len(folded) == 0 {
		t.Errorf("no row of %s counts the two items of its second as %s=2: %v", measurement, count,
			bySecond(points, measurement, keep))
	}
	return folded
}
