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

	ofSecond := func(measurement string, keep func(lpPoint) bool) map[int64][]lpPoint {
		out := map[int64][]lpPoint{}
		for _, p := range points {
			if p.Measurement == measurement && keep(p) {
				sec := time.Unix(0, p.Time).Truncate(time.Second).UnixNano()
				out[sec] = append(out[sec], p)
			}
		}
		return out
	}
	twoInOneSecond := func(measurement string, keep func(lpPoint) bool) {
		t.Helper()
		found := false
		for _, rows := range ofSecond(measurement, keep) {
			instants := map[int64]bool{}
			for _, p := range rows {
				instants[p.Time] = true
				if p.Time == time.Unix(0, p.Time).Truncate(time.Second).UnixNano() {
					t.Errorf("%s written at its second, %d, in a moved store", measurement, p.Time)
				}
			}
			if len(instants) >= 2 {
				found = true
			}
		}
		if !found {
			t.Errorf("no two rows of %s inside one second: %v", measurement, ofSecond(measurement, keep))
		}
	}
	twoInOneSecond("gh_workflow_run", func(p lpPoint) bool { return p.Tags["event"] == "push" && p.Tags["conclusion"] == "success" })
	twoInOneSecond("gh_workflow_job", func(p lpPoint) bool { return p.Tags["job_name"] == "lint" })

	for _, c := range []struct {
		measurement, count string
		keep               func(lpPoint) bool
		also               func(lpPoint) string
	}{
		{"gh_notification", "notifications", func(p lpPoint) bool { return p.Tags["reason"] == "mention" },
			func(p lpPoint) string {
				if p.Fields["is_unread"] != true {
					return "the row of a read and an unread thread is not unread"
				}
				return ""
			}},
		{"gh_code_scanning_analysis", "analyses", func(p lpPoint) bool { return p.Tags["ref"] == "main" }, nil},
		{"gh_artifact", "artifacts", func(p lpPoint) bool { return p.Tags["artifact"] == "coverage" }, nil},
		{"gh_rule_suite", "suites", func(lpPoint) bool { return true }, nil},
	} {
		folded := false
		for _, rows := range ofSecond(c.measurement, c.keep) {
			for _, p := range rows {
				if fmt.Sprint(p.Fields[c.count]) != "2" {
					continue
				}
				folded = true
				if c.also != nil {
					if problem := c.also(p); problem != "" {
						t.Error(problem)
					}
				}
			}
		}
		if !folded {
			t.Errorf("no row of %s counts the two items of its second as %s=2: %v", c.measurement, c.count,
				ofSecond(c.measurement, c.keep))
		}
	}
}
