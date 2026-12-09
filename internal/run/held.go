package run

import (
	"slices"
	"strconv"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
)

// heldKey is where held_runs keeps a repository's runs: its id, which a rename
// does not change, and its full name only while the id is not known, which no
// repository the listing found is.
func heldKey(repo collect.Repo) string {
	if repo.ID != 0 {
		return strconv.FormatInt(repo.ID, 10)
	}
	return repo.FullName
}

// heldRuns is the runs of a repository held by earlier passes. Runs kept under
// its name, before its id was known, move under the id first, so a rename
// after that does not leave them behind.
func (r *Runner) heldRuns(repo collect.Repo) []collect.HeldRun {
	if r.State.HeldRuns == nil {
		r.State.HeldRuns = map[string][]collect.HeldRun{}
	}
	key := heldKey(repo)
	if byName, ok := r.State.HeldRuns[repo.FullName]; ok && key != repo.FullName {
		delete(r.State.HeldRuns, repo.FullName)
		r.holdRuns(key, byName)
	}
	return slices.Clone(r.State.HeldRuns[key])
}

// seedDue reports whether this pass of actions reads the day's listing of the
// runs waiting for approval for repo: once per UTC day, recorded in last_full
// as the day's read of issues is. A backfill reads every run, the waiting ones
// among them, and a card saves no state to hold them in.
func (r *Runner) seedDue(repo collect.Repo, now time.Time) bool {
	if r.Backfill || r.CardOnly {
		return false
	}
	last, ok := r.State.LastFull[dayReadKey("actions", repo)]
	return !ok || !sameUTCDay(last, now)
}

// keepHolding records what a pass of actions did with the runs of repo that
// wait for approval.
//
// A run newly held is kept at once, and so is one that concluded and could not
// be written yet (Holding.Unwritten): it claims nothing about a store, only
// that the run is to be asked about, and a sink that refused the pass's rows
// does not make it less true. So is one GitHub no longer has, or one past the
// lifetime of a run, which is let go whatever the sinks say: that is what ends
// every hold. A run whose row the pass wrote, with its jobs, is let go only
// once every sink took them (settleHeld), and no day overrides that, unlike the family's own
// mark: until then the next pass asks again and writes the row again. The
// day's listing is marked as the family's other marks are (later).
func (r *Runner) keepHolding(repo collect.Repo, h *collect.Holding, now time.Time) {
	key := heldKey(repo)
	r.holdRuns(key, h.Held)
	if n := len(h.Held); n > 0 {
		r.Log.Info("actions: runs waiting for approval held, each written once it concludes",
			"repo", repo.FullName, "runs", n)
	}
	r.holdRuns(key, h.Unwritten)
	for _, run := range h.Unwritten {
		r.Log.Info("actions: a run that concluded could not be written yet, its job listing or its timing did not answer, "+
			"so it is held and asked about until a pass writes it",
			"repo", repo.FullName, "run", run.ID, "created", run.Created.Format(time.RFC3339))
	}
	for _, run := range h.Gone {
		r.Log.Info("actions: a run held for approval is gone, deleted while it waited, so it ran nothing and has no row",
			"repo", repo.FullName, "run", run.ID, "created", run.Created.Format(time.RFC3339))
	}
	for _, run := range h.Expired {
		r.Log.Info("actions: a run held for approval is past the lifetime of a run without concluding, so it is no longer asked about and has no row",
			"repo", repo.FullName, "run", run.ID, "created", run.Created.Format(time.RFC3339))
	}
	ended := h.Final
	for _, run := range h.Gone {
		ended = append(ended, run.ID)
	}
	for _, run := range h.Expired {
		ended = append(ended, run.ID)
	}
	r.forgetHeld(key, ended)
	if released := slices.Clone(h.Released); len(released) > 0 {
		r.released = append(r.released, pendingMark{repo: repo.FullName, apply: func() { r.forgetHeld(key, released) }})
	}
	if h.Seeded {
		day := dayReadKey("actions", repo)
		r.later(repo.FullName, func() { r.State.LastFull[day] = now })
	}
}

// holdRuns adds runs to those kept under key, each once.
func (r *Runner) holdRuns(key string, runs []collect.HeldRun) {
	holdIn(r.State.HeldRuns, key, runs)
}

// holdIn adds runs to those held keeps under key, each once.
func holdIn(held map[string][]collect.HeldRun, key string, runs []collect.HeldRun) {
	if len(runs) == 0 {
		return
	}
	kept := held[key]
	for _, run := range runs {
		if !slices.ContainsFunc(kept, func(k collect.HeldRun) bool { return k.ID == run.ID }) {
			kept = append(kept, run)
		}
	}
	held[key] = kept
}

// forgetHeld lets go of the runs named, and of the key once it holds none.
func (r *Runner) forgetHeld(key string, ids []int64) {
	if len(ids) == 0 {
		return
	}
	kept := slices.DeleteFunc(slices.Clone(r.State.HeldRuns[key]), func(k collect.HeldRun) bool {
		return slices.Contains(ids, k.ID)
	})
	if len(kept) == 0 {
		delete(r.State.HeldRuns, key)
		return
	}
	r.State.HeldRuns[key] = kept
}

// heldForgotten is how long after it was created a held run is dropped from
// the state file whatever became of it: twice the lifetime of a run. A
// repository still collected lets go of its runs at the lifetime, at the first
// pass that can ask; this is for the runs of one no longer collected, deleted
// or excluded, which no pass asks about again and would otherwise stay in the
// file for good.
const heldForgotten = 70 * 24 * time.Hour

// forgetStale drops every held run of any repository created more than
// heldForgotten before now.
func (r *Runner) forgetStale(now time.Time) {
	for key, runs := range r.State.HeldRuns {
		var stale []int64
		for _, run := range runs {
			if now.Sub(run.Created) > heldForgotten {
				stale = append(stale, run.ID)
				r.Log.Info("actions: a run held for approval was not asked about for a run's lifetime past its own, so it is forgotten",
					"repo", run.Repo, "run", run.ID, "created", run.Created.Format(time.RFC3339))
			}
		}
		r.forgetHeld(key, stale)
	}
}

// settleHeld lets go of the runs whose rows were delivered, or keeps them held
// when a sink refused the rows, for repo, or for every repository when repo is
// empty: see keepHolding.
func (r *Runner) settleHeld(repo string, delivered bool) {
	kept := r.released[:0]
	for _, m := range r.released {
		switch {
		case repo != "" && m.repo != repo:
			kept = append(kept, m)
		case delivered:
			m.apply()
		}
	}
	r.released = kept
}
