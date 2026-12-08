package run

import (
	"testing"
	"time"
)

// TestEveryPointIsDatedByTheSweep: a sweep of every family, the account's and
// an organization's, under a clock of its own writes no point with a zero
// time, which a sink would date by the wall clock as it wrote it (sink's
// stampOf), and none later than that clock. Together with the scan of the
// collectors for time.Now (TestNoCollectorReadsTheWallClock in
// internal/collect), it is what lets a build linked with main.clockFrom date
// everything it writes by one instant, which the containerised suite relies
// on to hold the three processes that load its stores to the same rows. This
// one also sees the points built here, in internal/run, which that scan does
// not read.
func TestEveryPointIsDatedByTheSweep(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 15, 7, 13, 0, time.UTC)
	got := &collector{}
	r, fake, log := fakeRunner(t, got)
	r.Cfg.Targets.Orgs = []string{"octo-org"}
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	fake.FreezeAt(at)
	r.Now = func() time.Time { return at }
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("sweep: %v\n%s", err, log)
	}
	stamped, measurements := 0, map[string]bool{}
	for _, p := range got.points {
		measurements[p.Measurement] = true
		switch {
		case p.Time.IsZero():
			t.Errorf("%s %v has no time, so a sink would date it by the wall clock", p.Measurement, p.Tags)
		case p.Time.After(at):
			t.Errorf("%s %v is dated %s, after the sweep's own clock %s", p.Measurement, p.Tags,
				p.Time.Format(time.RFC3339Nano), at.Format(time.RFC3339))
		case p.Time.Equal(at):
			stamped++
		}
	}
	// A floor rather than a count, so that a fake that stops answering
	// fails here instead of passing with nothing asked.
	if len(measurements) < 60 || stamped == 0 {
		t.Fatalf("the sweep wrote %d measurements and %d rows stamped at its clock, which asks almost nothing",
			len(measurements), stamped)
	}
}
