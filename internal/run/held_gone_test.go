package run

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
)

// TestAHeldRunGitHubNoLongerHasIsLetGo: a run deleted while it waited for
// approval answers 404 by its id. It ran nothing and has no row, so it is let
// go at once, whatever the sinks say, the repository's entry with it, and
// said; and no later pass asks about it again.
func TestAHeldRunGitHubNoLongerHasIsLetGo(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"404", "410"} {
		now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
		fake := &heldFake{created: now.Add(-48 * time.Hour), state: code}
		got := newRunsSink()
		got.down = true
		r := heldRunner(t, fake, got)
		var log bytes.Buffer
		r.Log = slog.New(slog.NewTextHandler(&log, nil))
		r.State.HeldRuns[heldKeyOf] = []collect.HeldRun{{ID: heldID, Repo: "o/n", Created: fake.created}}
		heldPass(t, r, fake, now)
		if _, kept := r.State.HeldRuns[heldKeyOf]; kept {
			t.Errorf("%s: a run GitHub no longer has is still held: %v", code, r.State.HeldRuns)
		}
		if !strings.Contains(log.String(), "a run held for approval is gone") ||
			!strings.Contains(log.String(), "run=7000") {
			t.Errorf("%s: letting it go is not said:\n%s", code, log.String())
		}
		asked, _ := fake.counts()
		heldPass(t, r, fake, now.Add(time.Hour))
		if again, _ := fake.counts(); again != asked {
			t.Errorf("%s: a run let go was asked about again: %d asks, then %d", code, asked, again)
		}
	}
}

// TestARunsReleaseWaitsForItsOwnRepositorysSinks: what a pass released is
// let go per repository, once every sink took that repository's rows: the
// settling of one repository leaves another's runs held until its own.
func TestARunsReleaseWaitsForItsOwnRepositorysSinks(t *testing.T) {
	t.Parallel()
	r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
	created := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	a, b := collect.Repo{ID: 1, FullName: "o/a"}, collect.Repo{ID: 2, FullName: "o/b"}
	for _, repo := range []collect.Repo{a, b} {
		r.keepHolding(repo, &collect.Holding{Held: []collect.HeldRun{{ID: repo.ID * 10, Repo: repo.FullName, Created: created}}}, created)
		r.keepHolding(repo, &collect.Holding{Released: []int64{repo.ID * 10}}, created.Add(time.Hour))
	}
	r.settleHeld("o/a", true)
	if _, held := r.State.HeldRuns["1"]; held {
		t.Errorf("o/a's run is still held once its rows were delivered: %v", r.State.HeldRuns)
	}
	if runs := r.State.HeldRuns["2"]; len(runs) != 1 {
		t.Fatalf("o/b's run was let go with o/a's rows: %v", r.State.HeldRuns)
	}
	r.settleHeld("o/b", false)
	if runs := r.State.HeldRuns["2"]; len(runs) != 1 {
		t.Errorf("o/b's run was let go although a sink refused its rows: %v", r.State.HeldRuns)
	}
	r.keepHolding(b, &collect.Holding{Released: []int64{20}}, created.Add(2*time.Hour))
	r.settleHeld("", true)
	if len(r.State.HeldRuns) != 0 || len(r.released) != 0 {
		t.Errorf("a sweep every sink took left %v held and %d releases waiting", r.State.HeldRuns, len(r.released))
	}
}

// TestARenamedRepositoryKeepsItsLateReport: an SBOM report GitHub had not
// built when the repository was renamed is asked for under the new name,
// unless the new name already waits for one of its own.
func TestARenamedRepositoryKeepsItsLateReport(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	r := &Runner{State: LoadState(""), Log: slog.New(slog.DiscardHandler)}
	r.followRenames(discovered(collect.Repo{ID: 1, FullName: "o/old"}, collect.Repo{ID: 2, FullName: "o/other"}), at)
	r.lateReports = map[string]collect.PendingReport{
		"o/old":   {ID: "report-1", Head: "abc", Asked: at},
		"o/other": {ID: "report-2", Head: "def", Asked: at},
	}
	r.followRenames(discovered(collect.Repo{ID: 1, FullName: "o/new"}, collect.Repo{ID: 2, FullName: "o/other"}), at)
	if got := r.lateReports["o/new"]; got.ID != "report-1" {
		t.Errorf("the renamed repository's late report is %+v", got)
	}
	if _, late := r.lateReports["o/old"]; late {
		t.Error("the late report stayed under the old name")
	}

	// A report the new name holds already is its own, and stays.
	r.lateReports["o/new2"] = collect.PendingReport{ID: "report-3"}
	r.renameMarks("o/new", "o/new2")
	if got := r.lateReports["o/new2"]; got.ID != "report-3" {
		t.Errorf("the new name's own report was replaced by %+v", got)
	}
}
