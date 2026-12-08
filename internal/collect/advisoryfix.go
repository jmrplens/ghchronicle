package collect

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// The fix a reporter sends travels through the advisory's temporary private
// fork, a repository GitHub creates beside the upstream one and names in the
// advisory's private_fork. Measured on 2026-12-08 with a throwaway advisory:
//
//   - the fork's pull requests are listed by /repos/{fork}/pulls to anyone
//     the advisory names as a collaborator, author and dates included, and a
//     second read answers 304;
//   - the maintainer merges every open one at once from the advisory, and the
//     fork's pull request then reads merged, with merged_at, exactly as an
//     ordinary one does;
//   - upstream receives a merge commit whose second parent is the pull
//     request's head, so the head keeps its id there, and
//     /repos/{upstream}/compare/{base}...{head} answers "behind" once it is in
//     the base branch and 404 while it is not;
//   - the advisory itself does not change on the merge.
//
// GitHub documents that publishing the advisory deletes the fork. A
// maintainer who merges and publishes within one cadence leaves nothing to
// read the merge from, which is why a fix last seen open is kept in the state
// file with its head, and asked about upstream once the fork is gone.

// advisoryFork is what an advisory says of its temporary private fork, null
// where the maintainers never made one.
type advisoryFork struct {
	FullName string `json:"full_name"`
}

// forkPull is one pull request of a temporary private fork.
type forkPull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	CreatedAt time.Time  `json:"created_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// PendingFix is a fix the account opened in an advisory's private fork and
// last saw neither merged nor closed. The state file keeps it, because the
// fork it was read from can be gone by the next pass with the merge in it.
type PendingFix struct {
	// Repository is the advisory's home, the repository the fix is for.
	Repository string    `json:"repository"`
	GHSA       string    `json:"ghsa"`
	Number     int       `json:"number"`
	Head       string    `json:"head"`
	Base       string    `json:"base"`
	Opened     time.Time `json:"opened"`
	// Title is kept whatever advisories.unpublished_details says: this file
	// is the operator's own, and the row written from it once the advisory
	// is published may name the fix like any published one.
	Title string `json:"title,omitempty"`
	// Seen is the last pass that read it open in the fork, which wrote an
	// open row dated the start of that UTC day.
	Seen time.Time `json:"seen"`
}

// Key is how the state file names a pending fix: one advisory's fork can
// hold several of the account's pull requests, one per branch it fixes.
func (p PendingFix) Key() string {
	return fmt.Sprintf("%s#%d", strings.ToUpper(p.GHSA), p.Number)
}

// fixes renders the account's pull requests in the advisory's fork, or,
// where the fork is gone, settles the fixes the state file still holds open
// for that advisory by asking upstream. run collects what the state file
// should keep and forget.
func (r Reported) fixes(ctx context.Context, c *ghapi.Client, a *repoAdvisory, home string, now time.Time, run *ReportedRun) error {
	pending := r.pendingOf(a.GHSAID)
	if a.PrivateFork != nil && a.PrivateFork.FullName != "" {
		var pulls []forkPull
		path := "/repos/" + a.PrivateFork.FullName + "/pulls?state=all&per_page=100"
		_, _, err := r.Refusals.GetJSON(ctx, c, path, &pulls, "")
		switch {
		case err == nil:
			for i := range pulls {
				pr := &pulls[i]
				if !strings.EqualFold(pr.User.Login, r.Login) {
					continue
				}
				run.Points = append(run.Points, r.fixPoint(a, home, fixFromFork(pr), now))
				pending = slices.DeleteFunc(pending, func(p PendingFix) bool { return p.Number == pr.Number })
				fix := PendingFix{
					Repository: home, GHSA: a.GHSAID, Number: pr.Number,
					Head: pr.Head.SHA, Base: pr.Base.Ref, Opened: pr.CreatedAt, Title: pr.Title, Seen: now,
				}
				if pr.State == "open" {
					run.Pending = append(run.Pending, fix)
				} else {
					run.Settled = append(run.Settled, fix.Key())
				}
			}
			// A pull request on record and no longer in the fork's list was
			// deleted with its branch's repository, which is the fork gone in
			// all but name: asked upstream like one.
		case isSkippable(err):
			// The advisory still names a fork that answers 404: deleted, the
			// way publication deletes it, and possibly before the advisory's
			// own answer caught up.
		default:
			return fmt.Errorf("%s private fork: %w", a.GHSAID, err)
		}
	}
	var errs []error
	for _, p := range pending {
		settled, err := r.settleUpstream(ctx, c, a, home, p, now, run)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if settled {
			run.Settled = append(run.Settled, p.Key())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s fixes: %w", a.GHSAID, errors.Join(errs...))
	}
	return nil
}

// pendingOf is the fixes the state file holds open for one advisory.
func (r Reported) pendingOf(ghsa string) []PendingFix {
	var out []PendingFix
	for _, p := range r.Pending {
		if strings.EqualFold(p.GHSA, ghsa) {
			out = append(out, p)
		}
	}
	return out
}

// settleUpstream decides a fix whose fork no longer shows it. The head in the
// base branch upstream is the merge the advisory made. A head that is not
// there, a 404 or a comparison that is not "behind", says the fork went
// without that head merged, which is not the same as a fix never merged: a
// head rewritten after the last pass read it, and merged as the rewrite, ends
// the same way. So that fix is "unknown", not "closed". Anything else is
// asked again next pass, since the state file keeps the fix until one of the
// two answers.
func (r Reported) settleUpstream(ctx context.Context, c *ghapi.Client, a *repoAdvisory, home string, p PendingFix, now time.Time, run *ReportedRun) (bool, error) {
	if p.Head == "" || p.Base == "" {
		return true, nil
	}
	var cmp struct {
		Status string `json:"status"`
	}
	path := fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=1", p.Repository, url.PathEscape(p.Base), p.Head)
	_, _, err := c.GetJSON(ctx, path, &cmp, "")
	merged := false
	switch {
	case err == nil:
		merged = cmp.Status == "behind" || cmp.Status == "identical"
	case isSkippable(err):
	default:
		return false, err
	}
	f := fix{number: p.Number, title: p.Title, opened: p.Opened, state: "unknown", via: "upstream"}
	if merged {
		f.state = "merged"
	}
	f.at = settledAt(a, p)
	run.Points = append(run.Points, r.fixPoint(a, home, f, now))
	return true, nil
}

// settledAt dates a fix settled upstream, where no moment of the merge or the
// closing is known.
//
// The advisory's publication, withdrawal or closing is what deleted the fork,
// so that moment where there is one after the fix was last seen open. Where
// there is none, an advisory still open whose fork went another way, or one
// that ended before a pass still saw the fix open, it is a second after that
// pass. Either is later than every open row the fix has, which are dated the
// start of a UTC day it was seen on, so the panel's newest row is this one;
// and neither moves, so a pass whose row a sink refused writes the same row
// again rather than a second one.
func settledAt(a *repoAdvisory, p PendingFix) time.Time {
	floor := p.Seen.Add(time.Second)
	for _, end := range []*time.Time{a.PublishedAt, a.WithdrawnAt, a.ClosedAt} {
		if end != nil {
			if end.After(floor) {
				return *end
			}
			break
		}
	}
	return floor
}

// fix is one pull request reduced to what its row says.
type fix struct {
	number int
	title  string
	opened time.Time
	// state is open, merged or closed, and at when it became the last two.
	state string
	at    time.Time
	// mergedAt is the merge as the fork reported it, nil where upstream said.
	mergedAt *time.Time
	// via says where a merge or a closing was read: the fork, or upstream
	// once the fork was gone.
	via string
}

func fixFromFork(pr *forkPull) fix {
	f := fix{number: pr.Number, title: pr.Title, opened: pr.CreatedAt, state: "open", via: "fork"}
	switch {
	case pr.MergedAt != nil:
		f.state, f.at, f.mergedAt = "merged", *pr.MergedAt, pr.MergedAt
	case pr.State == "closed" && pr.ClosedAt != nil:
		f.state, f.at = "closed", *pr.ClosedAt
	}
	return f
}

// fixPoint renders one fix.
//
// An open one is a daily snapshot, stamped at the start of the UTC day and
// rewritten through it, and a merged or closed one is dated when that
// happened, as gh_external_contribution dates a pull request. Its link is the
// advisory's page, which lists the fork's pull requests to whoever may see
// them and outlives the fork.
func (r Reported) fixPoint(a *repoAdvisory, home string, f fix, now time.Time) sink.Point {
	stamp := now.UTC().Truncate(24 * time.Hour)
	if f.state != "open" {
		stamp = f.at
	}
	// The title names the flaw as plainly as the advisory's summary does, so
	// it is withheld on the same terms, and written on every row either way
	// for the column to exist.
	title := withheldSummary
	if (r.Details || a.public()) && f.title != "" {
		title = f.title
	}
	fields := withURL(map[string]any{
		"fix_state":    f.state,
		"merged":       boolInt(f.state == "merged"),
		"seconds_open": int(stamp.Sub(f.opened).Seconds()),
		"title":        title,
	}, a.HTMLURL)
	if f.mergedAt != nil {
		fields["seconds_to_merge"] = int(f.mergedAt.Sub(f.opened).Seconds())
	}
	if f.state != "open" {
		fields["read_from"] = f.via
	}
	return sink.Point{
		Measurement: "gh_advisory_fix",
		Tags: merge(fullNameTags(home), map[string]string{
			"ghsa": a.GHSAID, "number": strconv.Itoa(f.number), "user": r.Login,
		}),
		Fields: fields,
		Time:   stamp,
	}
}
