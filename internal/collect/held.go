package collect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// awaitingApproval reports whether a run is waiting for somebody to approve
// it, which is what a fork's pull request run does on a repository that asks
// first.
//
// GitHub lists such a run completed, with the conclusion action_required
// (measured on 2026-12-08: the four runs of jmrplens/TFG-TFM_EPS waiting since
// 2026-12-04), and ends the wait in one of three ways that matter here.
// Approved, the run starts a new attempt and the single run answers that one:
// run 40340914602 of jmrplens/gitlab-mcp-server answered attempt 2, success,
// created 14:34:54 and started 15:17:38, and its jobs, filter=all, were all of
// attempt 2. Closed without approval, the same attempt turns failure, dated
// at the close: 38829850762 answered attempt 1, failure, updated 13 h 45 m
// after it was created. Left waiting 30 days, GitHub expires it, failure too:
// 87 fork runs of microsoft/vscode, measured on 2026-12-09, each attempt 1
// with no job, 30 days and 8 s to 5 min 17 s after it was created. None of
// the three is certain to come: a run of a head that a later push replaced
// stays waiting while the new head's runs expire, closed pull requests
// included (pytorch/pytorch's back to July), and so do runs Copilot started.
// Written while it waited, a run kept that row beside the one of how it ended,
// since conclusion is a tag: 88 such rows in production on 2026-12-08, 42 of
// them beside the row of the end.
//
// The status is read too: the API documents action_required as a status as
// well as a conclusion, though every waiting run measured was completed.
func awaitingApproval(r *runRow) bool {
	return r.Conclusion == "action_required" || r.Status == "action_required"
}

// holdable reports whether a run waiting for approval is worth holding: one
// created more than runLifetime before now is one GitHub has left waiting
// past every expiry it applies, and would be held only to be dropped at its
// next ask. Whether such a run can still be approved is not known, since only
// approving one would tell; one approved that late would sit deep in the
// listing, which orders by created_at, where a sweep's pages do not reach.
func holdable(r *runRow, now time.Time) bool {
	return awaitingApproval(r) && !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) <= runLifetime
}

// seedPages bounds the day's listing: a thousand runs waiting at once on one
// repository, against the four the busiest one had.
const seedPages = 10

// held settles what this pass knows of the runs waiting for approval: the
// ones the pages show waiting and the day's listing names are held, and each
// run held before that neither of them answered for is asked about on its
// own. It returns the rows of the held runs that answered concluded, for
// runPoints to render as it renders the listing's, and what it learned, for
// settle to finish once the rows are rendered.
//
// ask is false when the listing failed in a way that is about every request,
// a spent budget or a refused token, and then nothing is asked: a held run is
// kept as it was, which costs nothing but the wait.
func (a Actions) held(ctx context.Context, c *ghapi.Client, repo Repo, listed []runRow, now time.Time, ask bool) (concluded []runRow, h *Holding, err error) {
	h = &Holding{}
	known := map[int64]bool{}
	for _, run := range a.Held {
		known[run.ID] = true
	}
	// answered is every run a listing of this pass returned, whatever it
	// said: asking it again would only hear the same.
	answered := map[int64]bool{}
	h.concluded = map[int64]bool{}
	hold := func(rows []runRow) {
		for i := range rows {
			r := &rows[i]
			answered[r.ID] = true
			if finished(r) {
				h.concluded[r.ID] = true
			}
			if known[r.ID] || !holdable(r, now) {
				continue
			}
			known[r.ID] = true
			h.Held = append(h.Held, HeldRun{ID: r.ID, Repo: repo.FullName, Created: r.CreatedAt})
		}
	}
	hold(listed)
	if a.Seed && ask {
		seeded, seedErr := a.seed(ctx, c, repo)
		// Only the runs it says are waiting: what it lists is not filtered
		// on this side, and every one of them is still on the pages a later
		// listing reads or is asked about by id once held.
		hold(seeded)
		h.Seeded = seedErr == nil
		err = seedErr
		ask = seedErr == nil || runAlone(seedErr)
	}
	h.decided = map[int64]bool{}
	for id := range answered {
		h.decided[id] = true
	}
	for _, run := range a.Held {
		if answered[run.ID] || !ask {
			continue
		}
		r, gone, askErr := a.askRun(ctx, c, repo, run.ID)
		switch {
		case gone:
			h.Gone = append(h.Gone, run)
			h.decided[run.ID] = true
		case askErr != nil:
			// Held as it was, and asked again by the next pass. A failure
			// that is about every request stops the asking, as it stops the
			// job listings.
			err = errors.Join(err, askErr)
			ask = runAlone(askErr)
		case r != nil:
			h.decided[run.ID] = true
			h.concluded[run.ID] = finished(r)
			concluded = append(concluded, *r)
		default:
			// Refused, which is a token that can no longer read the
			// repository's runs: held, until its lifetime ends the hold.
			h.decided[run.ID] = true
		}
	}
	return concluded, h, err
}

// seed reads the day's listing of the runs waiting for approval.
//
// It holds what no pass saw on its pages: the runs that waited while the
// service was stopped, a backfill ran or the state file was new, which is
// every run of the Action, whose state file is a new one each time, and the
// ones a busy repository pushed past the pages a pass reads. Measured on
// 2026-12-08, the filter lists the runs still waiting and nothing else: the
// four of jmrplens/TFG-TFM_EPS, all completed and action_required, and none on
// two other repositories. A repeat with the validator answered 304 and
// charged nothing, so once a day per repository costs the day's change.
func (a Actions) seed(ctx context.Context, c *ghapi.Client, repo Repo) ([]runRow, error) {
	var out []runRow
	for page := 1; page <= seedPages; page++ {
		var res struct {
			Runs []runRow `json:"workflow_runs"`
		}
		path := fmt.Sprintf("/repos/%s/actions/runs?status=action_required&per_page=100&page=%d", repo.FullName, page)
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			if isSkippable(err) || isPaginationLimit(err) {
				return out, nil
			}
			return out, err
		}
		out = append(out, res.Runs...)
		if len(res.Runs) < 100 {
			break
		}
	}
	return out, nil
}

// askRun asks GitHub about one held run. It answers the run, the newest
// attempt of it, or gone when GitHub no longer has it, or neither when the
// answer was a refusal that says nothing about the run.
//
// Conditional through the client's cache, as every read is: a repeat answered
// 304 and was charged nothing (measured on 2026-12-08 against
// /repos/jmrplens/TFG-TFM_EPS/actions/runs/47341674004), so a run that waits
// costs a round trip a pass and no budget.
//
// A 404 is the run's own and not the endpoint's, so it is not kept as a
// refusal: 42 of the 46 runs production holds only a waiting row of answered
// 404 on 2026-12-08, deleted while they waited, and a deleted run ran nothing.
func (a Actions) askRun(ctx context.Context, c *ghapi.Client, repo Repo, id int64) (*runRow, bool, error) {
	var r runRow
	path := fmt.Sprintf("/repos/%s/actions/runs/%d", repo.FullName, id)
	_, _, err := c.GetJSON(ctx, path, &r, "")
	if unavailable, ok := errors.AsType[*ghapi.UnavailableError](err); ok {
		return nil, unavailable.Status == http.StatusNotFound, nil
	}
	if status, ok := errors.AsType[*ghapi.StatusError](err); ok && status.Code == http.StatusGone {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &r, false, nil
}

// finished reports whether a run has concluded, which is what runPoints
// writes a row of once it can.
func finished(r *runRow) bool {
	return r.Status == "completed" && !awaitingApproval(r)
}

// unwritten holds the runs of the pages that concluded and have no row among
// points (see Holding.Unwritten), unless an earlier pass or this one already
// holds them.
func (h *Holding) unwritten(held []HeldRun, listed []runRow, points []sink.Point, repo Repo) {
	known := map[int64]bool{}
	for _, run := range held {
		known[run.ID] = true
	}
	for _, run := range h.Held {
		known[run.ID] = true
	}
	for _, p := range points {
		if p.Measurement == "gh_workflow_run" {
			known[p.Own] = true
		}
	}
	for i := range listed {
		r := &listed[i]
		if known[r.ID] || !finished(r) || r.CreatedAt.IsZero() {
			continue
		}
		known[r.ID] = true
		h.Unwritten = append(h.Unwritten, HeldRun{ID: r.ID, Repo: repo.FullName, Created: r.CreatedAt})
	}
}

// settle finishes what held learned once runPoints has rendered the rows:
// a held run whose row is among points, and whose jobs are written too, is
// released, and one past runLifetime that this pass decided is let go whether
// it got a row or not.
//
// The jobs are asked of jobsDone, because a released run is asked about no
// more: one that concluded off the pages, whose job listing failed or was cut
// by a cap or by a refusal of another request, would keep its row and lose its
// jobs for good, where an ordinary run is listed again by the next pass for as
// long as it is on the pages. Kept held, the next pass asks about it again,
// writes the same row on the same identity and lists the jobs.
//
// A run older than its lifetime is asked once more, by the pages or on its
// own, and one that still waits has run nothing and is let go without a row,
// since GitHub leaves some runs waiting for months (see runLifetime). One that
// concluded is let go once a pass writes its row, which a failure whose job
// listing does not answer, or a run whose end cannot be told, waits for (see
// runPoints): let go unwritten, it had no row in any store, where the runner's
// heldForgotten, at twice the lifetime, is bound enough. One this pass could
// not ask, for want of budget or with a refused token, is held until a pass
// can.
func (h *Holding) settle(held []HeldRun, points []sink.Point, now time.Time, jobsDone func(RunKey) bool) {
	written := map[int64]bool{}
	for _, p := range points {
		if p.Measurement != "gh_workflow_run" {
			continue
		}
		attempt, _ := p.Fields["attempt"].(int)
		written[p.Own] = jobsDone(RunKey{ID: p.Own, Attempt: attempt})
	}
	gone := map[int64]bool{}
	for _, run := range h.Gone {
		gone[run.ID] = true
	}
	for _, run := range held {
		past := now.Sub(run.Created) > runLifetime
		whole, rendered := written[run.ID]
		switch {
		case gone[run.ID]:
		case past && rendered:
			h.Final = append(h.Final, run.ID)
		case past && h.decided[run.ID] && !h.concluded[run.ID]:
			h.Expired = append(h.Expired, run)
		case whole:
			h.Released = append(h.Released, run.ID)
		}
	}
	h.decided, h.concluded = nil, nil
}
