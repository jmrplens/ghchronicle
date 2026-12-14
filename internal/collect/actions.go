package collect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Actions collects workflow runs as dated facts.
//
// A run is an event that happened and finished: it belongs at the instant it
// completed, not at the instant we noticed. That makes "how long did CI take
// last Tuesday" answerable, which a gauge of "current run duration" never is.
//
// Only runs newer than `since` are fetched, so a sweep every quarter of an hour
// costs one page rather than the whole history.
type Actions struct {
	Since time.Time
	// Jobs also collects the per-job and per-step breakdown of every run in
	// this sweep. It costs one extra request per run, so it is opt-in.
	Jobs bool
	// MaxJobRuns caps that expansion. Zero means every run in the sweep.
	//
	// It bounds what one sweep pays. A run an earlier sweep already expanded
	// (see Expanded) does not count, so a window with more runs than the cap
	// fills in over successive sweeps at MaxJobRuns listings each, and then
	// costs nothing until a new run lands. That gives every run its jobs only
	// while it stays in the window: the pass that reads back to the last run
	// after a stop is followed by one whose window is two hours again, so the
	// runs past its cap keep their own row and get no jobs but from a backfill.
	MaxJobRuns int
	// Expanded is the set of runs whose jobs an earlier sweep already wrote.
	// A run in it is not listed again, and every run expanded now is added.
	//
	// The jobs of a completed attempt never change, and GitHub answers a
	// second listing of them with a 304 that costs no quota but does cost a
	// round trip: measured on eighteen repositories, three hundred and two
	// job listings a sweep, two hundred and eighty six of them 304, and a
	// hundred and thirty seven seconds of waiting for them, ninety six times
	// a day. Nil keeps no memory, which is what a backfill wants.
	//
	// Each run carries the instant of the last sweep that listed it, whether
	// its jobs were written then or before. That is what lets the runner keep
	// the set across a restart without keeping it for ever: a run the listing
	// has not returned for a while has left the newest page for good, the
	// listing being newest first, and the file beside the state keeps only
	// the ones it returned lately. A re-run is a new attempt, so a new key.
	Expanded map[RunKey]time.Time
	// Jobless is what the job listing of each run answered: true when it
	// named no job of the attempt, false when it named one or was refused.
	// Every run listed is added. A failure's row is written only once this or
	// its listing in the pass says, and carries what it says as `jobless`
	// (see runJobless) on every pass that writes the row, listed or not, so
	// that Elasticsearch, which replaces a document whole, never puts back a
	// failure that ran nothing. A failure missing here, one of Expanded a
	// release that kept no such thing remembered included, is listed again.
	// Nil remembers nothing, and every failure is then listed by every pass.
	Jobless map[RunKey]bool
	// PerPage is how many runs a page of the listing holds. Zero means a
	// hundred, the most GitHub serves and what a first sweep and a backfill
	// ask for. A sweep every quarter of an hour asks for thirty: the page is
	// thirteen kilobytes a run of which the collector keeps six hundred
	// bytes, and a page of a hundred was a megabyte and a half decompressed
	// per active repository per sweep, forty six percent of everything a day
	// downloads. Since still pages on when a page fills with runs newer than
	// it, so nothing is lost; what changes is how many runs the exporter,
	// which holds only the last sweep, shows between builds.
	PerPage int
	// Older is how many of the newest runs are kept however old they are; past
	// them, one that finished before Since is dropped. Zero keeps every run on
	// the pages that were read. Since only says where to stop paging, so the
	// pass that reads back to the last run, with its pages of a hundred, would
	// write and list the jobs of seventy old runs of every quiet repository
	// that no ordinary pass shows, and the exporter would count them as new.
	Older int
	// Walk bounds the run list. Its default is two pages; a backfill asks for
	// everything and bounds itself by date instead.
	//
	// Since is what ends a walk, and Pages only its ceiling: a walk the
	// ceiling ends with its last page still inside Since leaves the runs
	// behind that page with no row, and Cut is told.
	Walk Walk
	// Cut is told how many runs a listing held when its ceiling ended it with
	// runs since Since still unread. Nil says nothing. It is not a failure:
	// the next pass meets the same ceiling, so asking again reads nothing
	// more, and only a backfill, which has no ceiling, reads them.
	Cut func(listed int)
	// Refusals remembers a run whose timing GitHub refused: see ended.
	Refusals *Refusals
	// CacheWalk bounds the cache listing. Its default is ten pages, a
	// thousand entries, which is four times the most any repository of the
	// account this was measured on held (232, on 2026-09-27). Only its pages
	// are read: the listing is what is stored now, not a history, so there
	// is no date to stop at and a backfill has no more of it to read.
	CacheWalk Walk
	// Held is the runs of this repository an earlier pass held, waiting for
	// approval: see HeldRun. Each one the pages do not return is asked about
	// on its own, conditionally, which costs nothing while it waits.
	Held []HeldRun
	// Seed asks the day's listing of the runs waiting for approval, which
	// holds the ones no pass saw on its pages: see seed.
	Seed bool
	// Holding, when not nil, is told what this pass did with the runs
	// waiting for approval, for the runner to keep. Nil holds them all the
	// same and remembers nothing.
	Holding *Holding
}

// Holding is what one pass did with the runs waiting for approval, and with
// the runs it could not write a row of yet (Unwritten).
type Holding struct {
	// Held is the runs this pass found waiting that Held did not name.
	Held []HeldRun
	// Unwritten is the runs the pages showed concluded that this pass could
	// write no row of and Held did not name: a failure whose job listing did
	// not answer, or a run whose end could not be told (see runPoints). They
	// are held as a run waiting for approval is, and asked about on their own
	// once the pages no longer show them, until a pass writes the row: the
	// next pass reads only back to its window, and a run of a busy repository
	// leaves the pages it reads within the hour.
	Unwritten []HeldRun
	// Released is the held runs this pass wrote the row of, and the jobs of
	// unless jobs are not read, which stay held until every sink has taken
	// them: see settle.
	Released []int64
	// Final is the held runs past runLifetime whose row this pass wrote at
	// their last ask, and Expired the ones it wrote none of. Neither is asked
	// about again whatever the sinks say, which is what bounds a hold.
	Final   []int64
	Expired []HeldRun
	// Gone is the held runs GitHub answered 404 or 410 for: deleted while
	// they waited, they ran nothing and have no row to write.
	Gone []HeldRun
	// Seeded says the day's listing was read to its end.
	Seeded bool

	// decided is the held runs this pass had an answer about, which is what
	// lets one past its lifetime go, and concluded the ones of those it found
	// concluded, which only a row lets go: see settle.
	decided   map[int64]bool
	concluded map[int64]bool
}

// RunKey is the identity of one attempt of a workflow run. The attempt is
// part of it because a re-run keeps the run's id and replaces its jobs: keyed
// by id alone, every retry after the first sweep that saw the run would be
// invisible.
type RunKey struct {
	ID      int64
	Attempt int
}

// HeldRun is a run waiting for approval, which is held rather than written:
// its conclusion, action_required, is the one value of a run that changes
// after its row, to the failure of a pull request closed or to a new attempt
// once approved, and written at once it stays beside the row of how it ended.
// The state file keeps it, by repository id, until it concludes.
type HeldRun struct {
	ID int64 `json:"id"`
	// Repo is the full name the run was held under, for the operator reading
	// the state file: what it is kept by is the repository's id, which a
	// rename does not change.
	Repo    string    `json:"repo"`
	Created time.Time `json:"created"`
}

// RunsUnreadError is a run listing that did not answer to its end, whatever of
// it came back. It is told apart from the other failures of a repository
// because those leave every run its row: a run that was not listed has none,
// and once it is behind the window no sweep asks for it again.
type RunsUnreadError struct{ Err error }

func (e *RunsUnreadError) Error() string { return "run listing: " + e.Err.Error() }
func (e *RunsUnreadError) Unwrap() error { return e.Err }

// JobsUnaskedError is a repository whose job listings stopped with runs that
// finished since Since still to ask about. It is told apart because a run that
// was asked, and refused on its own account, is asked again for as long as it
// is on the pages a sweep reads and may never answer, while the ones behind it
// would have answered.
//
// Err is nil when what stopped them is the caller's: runPoints is told not to
// ask by a run listing or a held run that failed on every request, and that
// failure is joined beside this one by Collect. Read as a failure of its own,
// a nil Err panicked the first time the joined error was printed, which a
// sweep canceled while it listed runs did (2026-12-14, in
// TestExecuteServesUntilTheContextEnds under the race detector).
type JobsUnaskedError struct{ Err error }

func (e *JobsUnaskedError) Error() string {
	if e.Err == nil {
		return "job listings stopped"
	}
	return "job listings stopped: " + e.Err.Error()
}
func (e *JobsUnaskedError) Unwrap() error { return e.Err }

// runRow is one row of the run list. It is package level rather than local to
// Collect because jobsFor needs the run a job belongs to: the job listing
// names its workflow only by the same dynamic title that makes `name`
// useless as a tag.
type runRow struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	DisplayTitle string `json:"display_title"`
	Path         string `json:"path"`
	WorkflowID   int64  `json:"workflow_id"`
	Event        string `json:"event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	Branch       string `json:"head_branch"`
	HeadSHA      string `json:"head_sha"`
	RunAttempt   int    `json:"run_attempt"`
	RunNumber    int    `json:"run_number"`
	HTMLURL      string `json:"html_url"`
	// PullRequests are the pull requests GitHub linked to the run, which is
	// the only way from a run to its pull request other than matching
	// head_sha by hand. Empty on a push to a branch nobody has opened one
	// for, and on a run from a fork, whose pull request GitHub does not
	// link.
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
	HeadCommit struct {
		Message string `json:"message"`
	} `json:"head_commit"`
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	CreatedAt    time.Time `json:"created_at"`
	RunStartedAt time.Time `json:"run_started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Actor        struct {
		Login string `json:"login"`
	} `json:"actor"`
	TriggeringActor struct {
		Login string `json:"login"`
	} `json:"triggering_actor"`
}

// workflowTag is the bounded identity of the workflow a run belongs to.
//
// `name` is not it. On a dynamically named run GitHub puts the pull request
// title or the Dependabot update there: measured over the whole history of one
// repository, 595 distinct names against 18 workflow files, one new series per
// pull request and per dependency bump for ever. This is the hosted runner
// mistake with a different field name. The file path is stable, including for
// the generated ones ("dynamic/github-code-scanning/codeql"), and
// /actions/workflows keys the human name by that same path, so a dashboard
// that wants to print "CodeQL" joins on it.
func workflowTag(r *runRow) string {
	if r.Path != "" {
		return r.Path
	}
	// A response without a path still has a stable numeric identity, and it is
	// never the title of a pull request.
	if r.WorkflowID != 0 {
		return strconv.FormatInt(r.WorkflowID, 10)
	}
	return noneTag
}

// actorTag is who caused this attempt to run, the field actor_login.
//
// `triggering_actor` rather than `actor`: they differ exactly when it matters,
// on a re-run and on a scheduled run, and this is what answers who burns the
// CI budget. A field and not the tag it was up to 2.11.0: an account renamed
// would make a run read again a second row, and the run is named by its own
// instant. No id beside it: the run listing's decoded type would change and
// every listing be asked once at full price, 393 pages a day measured.
func actorTag(r *runRow) string {
	if r.TriggeringActor.Login != "" {
		return r.TriggeringActor.Login
	}
	if r.Actor.Login != "" {
		return r.Actor.Login
	}
	return noneTag
}

func (a Actions) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)

	runs, declared, listed, unread := a.runList(ctx, c, repo)
	if unread != nil && !listed {
		return nil, unread
	}
	// The pages before the one that failed are in hand, and are rendered as
	// any others. Their jobs are asked for when what failed is that page
	// alone, and not with a token or a budget that has just been refused.
	ask := unread == nil || runAlone(unread)
	concluded, holding, heldErr := a.held(ctx, c, repo, runs, now, ask)
	listsJobs := a.Jobs
	// The held runs that concluded off the pages go first, so that a cap on
	// the job listings reaches them last.
	points, expanded, err := a.runPoints(ctx, c, repo, append(concluded, runs...), base,
		ask && (heldErr == nil || runAlone(heldErr)))
	holding.settle(a.Held, points, now, func(key RunKey) bool {
		if _, before := a.Expanded[key]; before || !listsJobs {
			return true
		}
		return slices.Contains(expanded, key)
	})
	holding.unwritten(a.Held, runs, points, repo)
	if a.Holding != nil {
		*a.Holding = *holding
	}
	err = errors.Join(unread, heldErr, err)
	// Remembered here, beside the points that carry those jobs, and not on
	// the way out: the runner keeps what a collector that failed returned, so
	// a run whose jobs are in points has been written whether or not a later
	// call failed, and listing it again next sweep is the round trip this
	// memory exists to save. It used to be remembered only once the whole
	// collection had succeeded, which was right for as long as the runner
	// threw a failed collector's points away.
	if a.Expanded != nil {
		for _, key := range expanded {
			a.Expanded[key] = now
		}
		// Seen again, so still on the newest page: see Expanded.
		for i := range runs {
			key := RunKey{ID: runs[i].ID, Attempt: runs[i].RunAttempt}
			if _, written := a.Expanded[key]; written {
				a.Expanded[key] = now
			}
		}
	}
	// How many runs GitHub still holds for the repository, which since
	// October 2026 is no longer every run it ever had. GitHub announced that
	// runs would follow the Actions retention from 2026-10-01; what was
	// measured is another bound: every repository's total here fell on
	// 2026-10-11, jmrplens/jmrp.io's from 4,527 to 19 and
	// jmrplens/gitlab-mcp-server's from 17,180 to 22, and on 2026-12-14
	// GitHub listed every run created since that day and, of the runs
	// before it, the newest of each workflow alone, one of them from
	// 2026-05-03 under a retention of 90 days. Why it cut there is not
	// known. The runs the stores hold outlive GitHub's. The walk sees
	// the newest few hundred by design, so this is still the only count of
	// what GitHub holds, and it saves a dashboard from scanning the whole
	// table (which InfluxDB 3 Core refuses outright). Current state, so
	// stamped now, like gh_repo_total.
	if listed {
		points = append(points, sink.Point{
			Measurement: "gh_workflow_run_total",
			Tags:        base,
			Fields:      map[string]any{"runs": declared},
			Time:        now,
		})
	}
	if err != nil && !runAlone(err) {
		// The client or the budget, not one request: the cache would only be
		// refused the same way.
		return points, err
	}
	// The cache totals are the last call of the family and the least of it:
	// a repository's whole run and job history is already in points, so a
	// failure here goes back with them rather than instead of them.
	cache, cacheErr := cachePoints(ctx, c, repo, base, now, a.CacheWalk)
	return append(points, cache...), errors.Join(err, cacheErr)
}

// walk is the bound of the run listing, Since included.
func (a Actions) walk() Walk {
	w := a.Walk
	if w.Since.IsZero() {
		w.Since = a.Since
	}
	return w
}

// runList walks the run listing newest first and says how many the repository
// has ever had.
//
// No `created` filter. GitHub returns runs newest first, so `Since` is used to
// stop paging rather than to exclude anything from the first page. Filtering
// server side looked tidier and was wrong: on a quiet account a two hour
// window is usually empty, so every sweep published nothing and the exporter,
// which holds only what the last sweep collected, showed "no data" for
// continuous integration between builds. The newest runs are always worth
// having, however old they are.
//
// Paginated, because one page of 100 is not "the runs since the cutoff", it is
// the newest hundred: on a busy repository a first sweep asking for a month got
// seven hours and reported it as a month.
//
// listed says whether the listing answered at all, which is what decides
// whether declared is a count or an absence. An error is a *RunsUnreadError,
// and the runs of the pages before it come back with it.
func (a Actions) runList(ctx context.Context, c *ghapi.Client, repo Repo) (all []runRow, declared int, listed bool, err error) {
	perPage := a.PerPage
	if perPage <= 0 {
		perPage = 100
	}
	path := fmt.Sprintf("/repos/%s/actions/runs?per_page=%d", repo.FullName, perPage)
	w := a.walk()
	most := w.limit(2)
	cut := false
	for page := 1; page <= most; page++ {
		var runs struct {
			TotalCount int      `json:"total_count"`
			Runs       []runRow `json:"workflow_runs"`
		}
		if _, _, e := c.GetJSON(ctx, fmt.Sprintf("%s&page=%d", path, page), &runs, ""); e != nil {
			if isSkippable(e) || isPaginationLimit(e) {
				break
			}
			err = &RunsUnreadError{e}
			break
		}
		listed = true
		declared = runs.TotalCount
		if len(runs.Runs) == 0 {
			break
		}
		all = append(all, runs.Runs...)
		if len(runs.Runs) < perPage || w.past(runs.Runs[len(runs.Runs)-1].UpdatedAt) {
			break
		}
		cut = page == most
	}
	if cut && a.Cut != nil {
		a.Cut(len(all))
	}
	return a.recent(all, w), declared, listed, err
}

// recent is the runs of a listing that the pass keeps: see Older. Each is
// judged by its own date and not by its place, because the listing is in the
// order the runs were created, and an old one that was run again finished when
// its last attempt did.
func (a Actions) recent(all []runRow, w Walk) []runRow {
	if a.Older <= 0 || len(all) <= a.Older {
		return all
	}
	kept := all[:a.Older]
	for i := a.Older; i < len(all); i++ {
		if !w.past(all[i].UpdatedAt) {
			kept = append(kept, all[i])
		}
	}
	return kept
}

// maxRefusedRuns is how many runs of one repository may refuse to list their
// jobs before the pass stops asking for any more. Each one is asked twice and
// each answer takes GitHub its ten seconds, so a repository every run of which
// refuses costs a minute and not an hour.
const maxRefusedRuns = 3

// runAlone reports whether a failed job listing says something about that run
// alone: GitHub answered, and what it answered is a server error that a second
// request met too. A spent budget, a bad token, a canceled sweep or a request
// with no answer is about every run that follows. Of several failures joined
// into one, every one has to be.
func runAlone(err error) bool {
	if joined, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
		for _, e := range joined.Unwrap() {
			if !runAlone(e) {
				return false
			}
		}
		return true
	}
	status, ok := errors.AsType[*ghapi.StatusError](err)
	return ok && status.Code >= 500
}

// runPoints renders one point per finished run, and the jobs of as many of
// them as the caller is willing to pay for. It also says which runs those
// were, for Collect to remember, and it says it on the failing path too: the
// points rendered before the failure are kept, so the runs behind them have
// been written.
//
// A run whose jobs could not be listed costs its jobs and nothing else. Every
// run here is already in hand, so each is rendered whatever the listings
// answered, but for a failure (below), and the runs behind the one that failed
// are still asked for theirs. It used to end the walk there: GitHub answered
// 502 to the job listing of one run for 41 hours (2026-11-24 to 26, 326
// answers, each after ten seconds), and for as long as it did that run had no
// row, the runs behind it were not read and the repository's total and cache
// went unwritten. A backfill would have stopped at it every time. It is still
// a failure, joined and returned, and the run is not remembered, so the next
// sweep asks again. When it ends the listings with other runs unasked, or is
// not about its run at all, the error is a *JobsUnaskedError.
//
// The one run that waits for its listing is a failure: only the listing tells
// one that ran nothing (see runJobless), and its row is written once that is
// known, as a run whose end is not known waits for its timing (see ended).
// Either is held (Holding.Unwritten) and asked about on its own once off the
// pages, until a pass writes it: the next pass reads only back to its window,
// and a failure refused for as long as that 502 lasted would have left it.
// Written before, it was counted as a failure by the exporter, which counts
// every row it is handed and cannot take one back, and kept a duration of
// the whole wait in the stores that merge a later row's fields into it, beside
// the row the next pass wrote saying it ran nothing. ask is whether the
// listings may be asked at all in this pass, which a failure that is about
// every request has already refused.
func (a Actions) runPoints(ctx context.Context, c *ghapi.Client, repo Repo, all []runRow, base map[string]string, ask bool) (points []sink.Point, expanded []RunKey, err error) {
	l := &jobListing{ask: ask, w: a.walk()}
	timing := true
	for i := range all {
		r := &all[i]
		if r.Status != "completed" || awaitingApproval(r) {
			// An unfinished run has no duration yet, and a later sweep
			// catches it. One waiting for approval has not run: it is held
			// (see HeldRun) and written once it concludes.
			continue
		}
		end, lasted, known, endErr := a.ended(ctx, c, repo, r, timing)
		if endErr != nil {
			err = errors.Join(err, endErr)
			timing = timing && runAlone(endErr)
		}
		jp, none, told, listErr := a.jobsOf(ctx, c, repo, r, base, l)
		points = append(points, jp...)
		err = errors.Join(err, listErr)
		if end.IsZero() {
			continue // its row waits for a pass that can tell where it finished: see ended
		}
		if r.Conclusion == "failure" && !told {
			continue // its row waits for a pass whose listing answered: see above
		}
		jobless := runJobless(r, none)
		fields := workflowRunFields(r, base, lasted, known && !jobless)
		// On every row, so that the column exists in every store that has
		// the table from the first pass on: the dashboards name it, and
		// InfluxDB 3 and PostgreSQL refuse a query naming a column no row
		// carries.
		fields["jobless"] = jobless
		points = append(points, sink.Point{
			Measurement: "gh_workflow_run",
			Tags: merge(base, map[string]string{
				"workflow": workflowTag(r), "event": r.Event,
				"conclusion": r.Conclusion,
			}),
			Fields: fields,
			// When it finished, which a run GitHub moved months later says
			// only through its timing (ended).
			Time: end,
			// Two runs of one workflow, event and conclusion that finish in
			// one second are two runs: 106 of 1,000 of one busy
			// repository's week were one row. Each has an instant of its own
			// inside the second, from its id, wherever the store has been
			// moved (sink.Settle).
			Own: r.ID,
		})
	}
	if l.unasked {
		err = &JobsUnaskedError{err}
	}
	return oneEachItem(points), l.expanded, err
}

// jobListing is what runPoints' job listings have come to so far in a pass:
// whether to ask any more, how many refused, whether one that should have
// been asked was not, and the runs whose jobs were listed.
type jobListing struct {
	ask      bool
	w        Walk
	refused  int
	unasked  bool
	expanded []RunKey
}

// jobsOf lists the jobs of one run when this pass should, and says what its
// listing answered, now or as the memory keeps it: none, and told when either
// one says. The error is the listing's, already counted in l.
//
// A failure is listed whenever neither has told, past MaxJobRuns and in a
// backfill told not to read jobs too, since its row waits for the answer (see
// runPoints). A run nobody approved is created 30 days before it fails, so in
// a listing ordered by creation it is behind every run since, past the cap of
// the first sweep and of every run of the Action, whose state file is new each
// time, and a cap that left it unlisted left it a failure of 30 days for good.
// It costs a request a failure: production's 30 days to 2026-12-09 held 894
// failures of 18,046 runs. A backfill that reads no jobs keeps what it learns
// and writes none of the jobs.
func (a Actions) jobsOf(ctx context.Context, c *ghapi.Client, repo Repo, r *runRow, base map[string]string, l *jobListing) (points []sink.Point, none, told bool, err error) {
	key := RunKey{ID: r.ID, Attempt: r.RunAttempt}
	_, written := a.Expanded[key]
	none, told = a.Jobless[key]
	needed := r.Conclusion == "failure" && !told
	wanted := a.Jobs && !written && (a.MaxJobRuns == 0 || len(l.expanded) < a.MaxJobRuns)
	if !wanted && !needed {
		return nil, none, told, nil
	}
	if !l.ask {
		l.unasked = l.unasked || ((!written || needed) && !l.w.past(r.UpdatedAt))
		return nil, none, told, nil
	}
	points, listedNone, err := a.jobsFor(ctx, c, repo, r, base)
	if err != nil {
		l.refused++
		alone := runAlone(err)
		l.ask = alone && l.refused < maxRefusedRuns
		l.unasked = l.unasked || (!alone && !l.w.past(r.UpdatedAt))
		return nil, none, told, err
	}
	none = listedNone
	if a.Jobless != nil {
		a.Jobless[key] = none
	}
	if !a.Jobs {
		return nil, none, true, nil
	}
	// Counted even when the listing answered nothing, and so remembered: a
	// run whose jobs are gone stays gone, and asking again every sweep is the
	// round trip the memory exists to save.
	l.expanded = append(l.expanded, key)
	return points, none, true, nil
}

// runLifetime is the longest a workflow run that ran can last, its waits and
// approvals included, which GitHub documents as its limit. It is no bound on
// what GitHub lists: a run still waiting for approval can wait far longer.
// Measured on 2026-12-09, a run of a pull request's head that a later push
// replaced stays action_required while the new head's runs expire at 30 days
// (99 days on microsoft/vscode, since July on pytorch/pytorch, closed pull
// requests included), and so do runs Copilot started (since 2026-03-08 on
// pytorch/pytorch). Such a run has run nothing, so past this it is let go
// with no row: see holdable.
const runLifetime = 35 * 24 * time.Hour

// runJobless reports whether a run concluded failure without running a job,
// none being whether its job listing named no job of its attempt, and so
// decided nothing: the dashboards count it as neither a success nor a failure,
// and its row carries no duration_seconds, which is no time any job ran. It is
// the `jobless` field of every row, false on every run that did not fail.
//
// It is what a run nobody approved becomes. GitHub expires one at 30 days and
// concludes it failure, and closing its pull request does the same at the
// close; either way the run waited and ran nothing. Measured on 2026-12-09:
// microsoft/vscode run 42569215048, created 2026-11-09T05:46:33Z, answered
// completed, failure, attempt 1, run_started_at equal to created_at, updated
// 30 days and 8 s later, a job listing of total_count 0, a check suite of 0
// check runs and a timing of 2,592,008,000 ms; written as it was, it was a
// failure lasting 30 days, in "Workflows that keep failing" and in every mean
// of a run's duration. Nothing else on the run says so. Production's store
// held 155 failed runs with no job row on 2026-12-09: 54 listed no job on
// GitHub, 23 of them the fork pull requests of jmrplens/gitlab-mcp-server
// closed without approval, and the other 31 a burst of runs GitHub failed in
// 50 to 62 s between 18:09 and 18:23 UTC on 2026-11-09, on push, schedule,
// dynamic and workflow_dispatch, whose check suites answer exactly as the
// expired run's does. Those ran nothing either, and decided nothing about the
// workflow; the job listing cannot tell the two apart, and no other answer
// does. The other conclusions keep their meaning: startup_failure, a workflow
// file GitHub could not read, is that file's failure whether or not a job
// was listed.
func runJobless(r *runRow, none bool) bool {
	return none && r.Conclusion == "failure"
}

// runStart is when the run's latest attempt began.
func runStart(r *runRow) time.Time {
	if r.RunStartedAt.IsZero() {
		return r.CreatedAt
	}
	return r.RunStartedAt
}

// ended is when a completed run finished, which is what its row is dated at,
// and how long it lasted. known is false when how long cannot be told, and the
// row then carries no duration_seconds rather than a wrong one.
//
// updated_at is when the run finished, until GitHub moves it: a completed run
// can be touched months later with nothing about it changed. On 2026-12-08 the
// newest hundred runs of forty repositories held seven, created on 2026-06-08
// and 29 and moved on 2026-12-05 and 07, and two of them were stored twice by
// then, once where they finished and once where they were moved to, with a
// duration_seconds of 15,568,722 and 13,870,782 for a run of 58 s and one of
// 1 s. No move was shorter: none of those 2,779 runs had updated_at between a
// day and 35 days past its start. So a run that lasted longer than a run can
// is one that was moved, and only that run is asked its timing, whose
// run_duration_ms GitHub fixed when the run ended: 58,000 and 1,000 for those
// two, and the updated_at it had then less run_started_at on four runs that
// were never moved, so the row lands on the instant it was first written at,
// the same row. Asked of every run it would be a request per run for what
// updated_at already says.
//
// GitHub announced in February 2025 that the endpoint is closing down, and it
// still answered the ten runs asked on 2026-12-08 whose repository exists.
// Refused, which is any 4xx but a 401 since what a closed endpoint answers is
// not known, the row stays at updated_at without a duration, and the refusal
// is kept for the day. Any other failure, or no request because a failure
// before it was about every request, is a zero end: the run gets no row in
// this pass. Written at updated_at, it would stay there beside the row the
// next pass that is answered writes where the run finished, stored twice for
// good, which is what this exists to prevent. The failure is returned, for
// the repository to be counted as failed and the next pass to ask again.
func (a Actions) ended(ctx context.Context, c *ghapi.Client, repo Repo, r *runRow, ask bool) (end time.Time, lasted time.Duration, known bool, err error) {
	start := runStart(r)
	if start.IsZero() {
		return r.UpdatedAt, 0, false, nil
	}
	if lasted = r.UpdatedAt.Sub(start); lasted <= runLifetime {
		return r.UpdatedAt, lasted, true, nil
	}
	if !ask {
		return time.Time{}, 0, false, nil
	}
	var timing struct {
		RunDurationMS *int64 `json:"run_duration_ms"`
	}
	path := fmt.Sprintf("/repos/%s/actions/runs/%d/timing", repo.FullName, r.ID)
	err = a.Refusals.ask(path, func() error {
		_, _, e := c.GetJSON(ctx, path, &timing, "")
		if status, ok := errors.AsType[*ghapi.StatusError](e); ok && timingRefused(status.Code) {
			return &ghapi.UnavailableError{Path: path, Status: status.Code, Reason: status.Status}
		}
		return e
	})
	if _, refused := errors.AsType[*ghapi.UnavailableError](err); refused {
		return r.UpdatedAt, 0, false, nil
	}
	if err != nil {
		return time.Time{}, 0, false, err
	}
	if timing.RunDurationMS == nil || *timing.RunDurationMS < 0 {
		return r.UpdatedAt, 0, false, nil
	}
	lasted = (time.Duration(*timing.RunDurationMS) * time.Millisecond).Round(time.Second)
	if lasted > runLifetime {
		return r.UpdatedAt, 0, false, nil
	}
	return start.Add(lasted), lasted, true, nil
}

// timingRefused says whether a status the timing endpoint answered is its
// refusal of that run, to be kept as one for the day, rather than a failure.
// A 401 is about the token and every request after it; a 403, 404 and 429
// already arrive typed. What a closed endpoint answers was not measured: the
// billing ones answered 410, and any other 4xx is read the same way, since
// asking again in fifteen minutes would only hear it again.
func timingRefused(code int) bool {
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusUnauthorized
}

// workflowRunFields is everything about one run that is a value to read rather
// than a series to group by. base names the repository, so a run that came
// from another one can say so, and lasted is how long it ran, when known: see
// ended.
func workflowRunFields(r *runRow, base map[string]string, lasted time.Duration, known bool) map[string]any {
	fields := map[string]any{
		"attempt": r.RunAttempt,
		"success": r.Conclusion == "success",
		// Fields rather than tags: both are unbounded. They are here so a
		// retry can be paired with the run it retried, which is the only
		// way to tell a flaky test from a broken one.
		"run_id":   r.ID,
		"head_sha": r.HeadSHA,
		"url":      r.HTMLURL,
		// What the `workflow` tag used to hold. Kept so nothing is lost,
		// as a value to read rather than a series to group by.
		"name":        r.Name,
		"workflow_id": r.WorkflowID,
		// A branch is an identity, and this one is still unbounded: 682
		// distinct values on 18 repositories, because every pull request
		// and every Dependabot bump makes one and it never comes back.
		// The bounded question ("was this a push or a pull request") is
		// already the `event` tag.
		//
		// Named head_branch, not branch, and that is not cosmetic: `branch`
		// was a tag on this measurement until now, and InfluxDB 3 fixes a
		// column as one or the other the first time it sees it and rejects
		// every later write that disagrees (docs/sinks.md). Reusing the
		// name would have meant dropping gh_workflow_run, losing the CI
		// history the walk cannot backfill, to publish a value the API
		// itself calls head_branch.
		"head_branch": r.Branch,
	}
	if known {
		fields["duration_seconds"] = int(lasted.Seconds())
	}
	if r.DisplayTitle != "" && r.DisplayTitle != r.Name {
		fields["title"] = r.DisplayTitle
	}
	// The number GitHub shows as "#1483" and the one people quote; run_id is
	// what the API keys by and nobody says out loud.
	if r.RunNumber > 0 {
		fields["run_number"] = r.RunNumber
	}
	if n := r.PullRequests; len(n) > 0 {
		fields["pull_request"] = n[0].Number
		fields["pull_requests"] = len(n)
	}
	// The first line of the commit that ran, so a table of runs reads like
	// the log rather than like a list of hashes. gh_commit.headline exists
	// only for the default branch and the last thirty days.
	setNonEmpty(fields, "headline", headline(r.HeadCommit.Message))
	// Only when the run came from somewhere else, which is what a fork's
	// pull request looks like.
	if r.HeadRepository.FullName != "" && !strings.EqualFold(r.HeadRepository.FullName, base["full_name"]) {
		fields["head_repo"] = r.HeadRepository.FullName
	}
	// Only when they differ, which is what a re-run looks like: Dependabot
	// opened the run, a human asked for the second attempt.
	fields["actor_login"] = actorTag(r)
	if r.Actor.Login != "" && r.Actor.Login != actorTag(r) {
		fields["initial_actor"] = r.Actor.Login
	}
	// Queue time is the wait before a runner picked it up. It is the number
	// that explains a slow pipeline that is not slow to execute.
	//
	// First attempts only. created_at is the run's, not the attempt's, and a
	// re-run keeps it: measured on a retried run, attempt 2 had run_started_at
	// twelve minutes after created_at, which is the time a person took to
	// press the button, not a runner queue. Over this account's rows the mean
	// was 0.4 s on first attempts and 1,747 s on second ones. The real queue
	// of a retry exists only per job, in gh_workflow_job.
	if r.RunAttempt <= 1 && !r.RunStartedAt.IsZero() && !r.CreatedAt.IsZero() {
		fields["queued_seconds"] = int(r.RunStartedAt.Sub(r.CreatedAt).Seconds())
	}
	return fields
}

// headline is the first line of a commit message, the way GitHub shows it.
func headline(message string) string {
	line, _, _ := strings.Cut(message, "\n")
	return strings.TrimSpace(line)
}

// cachePoints is what Actions has stored: the total, and a row per cache on
// each ref.
//
// The total says a repository holds twelve gigabytes; only the rows under it
// say which cache holds them and which has not been touched for a week, which
// is what decides what GitHub evicts when a repository crosses its ten
// gigabyte ceiling. Both are current state, so both are stamped now.
func cachePoints(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time, w Walk) ([]sink.Point, error) {
	var points []sink.Point
	var usage struct {
		Size  int64 `json:"active_caches_size_in_bytes"`
		Count int   `json:"active_caches_count"`
	}
	switch _, _, err := c.GetJSON(ctx, "/repos/"+repo.FullName+"/actions/cache/usage", &usage, ""); {
	case err == nil:
		points = append(points, sink.Point{
			Measurement: "gh_actions_cache",
			Tags:        base,
			Fields:      map[string]any{"size_bytes": usage.Size, "count": usage.Count},
			Time:        now,
		})
	case !isSkippable(err):
		return points, err
	}

	entries, whole, err := cacheEntries(ctx, c, repo, w)
	if err != nil {
		// The totals row above is already in hand, and the listing failing
		// does not make it less true. What the listing gave before it failed
		// is not written: summed, it would be a part of each cache, written
		// over the whole of it that the day's earlier passes stored.
		return points, err
	}
	if !whole {
		// The listing changed under the walk, so a row could be a part of
		// its cache, as it would after a failure. It is not one, and the
		// day's next pass writes the rows.
		return points, nil
	}
	return append(points, cacheRows(entries, base, now)...), nil
}

// cacheEntry is one entry of the cache listing.
type cacheEntry struct {
	ID             int64     `json:"id"`
	Ref            string    `json:"ref"`
	Key            string    `json:"key"`
	SizeInBytes    int64     `json:"size_in_bytes"`
	CreatedAt      time.Time `json:"created_at"`
	LastAccessedAt time.Time `json:"last_accessed_at"`
}

// cacheEntries walks the cache listing, a hundred entries a page, newest
// created first, and says whether what it read is the listing whole.
//
// Past the first page because one page is a hundred entries, not the cache:
// measured on 2026-09-27, jmrplens/ghchronicle listed 118 entries and
// jmrplens/mikroscope 232. A page costs nothing while the listing has not
// changed, and it seldom has: from 2026-09-25 12:58Z to 2026-09-27 01:39Z the
// account's listings answered 304 to 3,059 of 3,256 requests.
//
// The pages are numbered, so an entry that changes place between two
// requests moves every entry behind it one place along, and at the next page
// one of them is read twice or not at all. GitHub's own order is by last use,
// which every cache hit changes: an entry restored between two requests went
// to the front, and an entry of the pages still to read was never read. Newest
// created first, a hit moves nothing. A new entry goes to the front, onto a
// page already read, and pushes the entry that ended it onto the next one
// again, where the id keeps it from being counted twice. A deletion pulls
// the entries behind it up, and one of them is never read. So the walk is
// whole when it read, once each, as many entries as the first page said the
// listing held, and what it read is then the listing as that request found
// it. A walk that stops at its cap or on a refusal is taken as it is, as the
// other walks take theirs.
func cacheEntries(ctx context.Context, c *ghapi.Client, repo Repo, w Walk) ([]cacheEntry, bool, error) {
	var entries []cacheEntry
	seen := map[int64]bool{}
	most := w.limit(10)
	listed, ended := 0, false
	for page := 1; page <= most; page++ {
		var res struct {
			Total  int          `json:"total_count"`
			Caches []cacheEntry `json:"actions_caches"`
		}
		path := fmt.Sprintf("/repos/%s/actions/caches?per_page=100&page=%d&sort=created_at&direction=desc", repo.FullName, page)
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			if isSkippable(err) || isPaginationLimit(err) {
				break
			}
			return nil, false, err
		}
		if page == 1 {
			listed = res.Total
		}
		for _, e := range res.Caches {
			if !seen[e.ID] {
				seen[e.ID] = true
				entries = append(entries, e)
			}
		}
		if len(res.Caches) < 100 {
			ended = true
			break
		}
	}
	return entries, !ended || len(entries) == listed, nil
}

// cacheRows is one row per cache on each ref, its entries summed into it.
//
// A row per entry is what this used to write, under the same tags and the
// same day for every entry of one cache on one ref, which a store keys as one
// row: it kept whichever entry was written last. Measured on
// jmrplens/jmrplens on 2026-09-26, fifteen CodeQL caches on main, 57.9 MB
// between them, were stored as one of 3.8 MB, and on 2026-09-27 the 737
// entries of the whole account came to 380 rows. The write ledger keys
// a point the same way and remembers one value per key, so it sent those
// entries again on every pass that had nothing new. Summed here, the identity
// is unique by construction: `caches` counts the entries, `size_bytes` is
// their total, `days_since_use` and `key` are the most recently used entry's,
// the one GitHub will evict last, and `age_days` is the oldest entry's.
//
// Stamped at the start of the day rather than at creation: it is a snapshot
// of what is stored now, and a day's sweeps should rewrite one row rather than
// add one an hour.
func cacheRows(entries []cacheEntry, base map[string]string, now time.Time) []sink.Point {
	type cacheRef struct{ cache, ref string }
	type sum struct {
		size    int64
		n       int
		newest  cacheEntry
		created time.Time
	}
	sums := map[cacheRef]*sum{}
	var order []cacheRef
	for _, e := range entries {
		// The key carries a content hash, so it is a series per build and
		// cannot be a tag. The prefix before the hash is the thing a reader
		// means by "the pnpm cache".
		k := cacheRef{cachePrefix(e.Key), e.Ref}
		s := sums[k]
		if s == nil {
			s = &sum{newest: e, created: e.CreatedAt}
			sums[k] = s
			order = append(order, k)
		}
		s.size += e.SizeInBytes
		s.n++
		// The id breaks a tie, so the row does not depend on which page an
		// entry arrived on: a key that changed with the order would be a
		// new value to write on a pass that saw nothing new.
		if e.LastAccessedAt.After(s.newest.LastAccessedAt) ||
			e.LastAccessedAt.Equal(s.newest.LastAccessedAt) && e.ID > s.newest.ID {
			s.newest = e
		}
		if e.CreatedAt.Before(s.created) {
			s.created = e.CreatedAt
		}
	}
	day := now.UTC().Truncate(24 * time.Hour)
	points := make([]sink.Point, 0, len(order))
	for _, k := range order {
		s := sums[k]
		points = append(points, sink.Point{
			Measurement: "gh_actions_cache_entry",
			Tags:        merge(base, map[string]string{"cache": k.cache, "ref": k.ref}),
			Fields: map[string]any{
				"size_bytes": s.size, "caches": s.n, "key": s.newest.Key,
				"days_since_use": int(now.Sub(s.newest.LastAccessedAt).Hours() / 24),
				"age_days":       int(now.Sub(s.created).Hours() / 24),
			},
			Time: day,
		})
	}
	return points
}

// cachePrefix is the part of a cache key before its content hash.
//
// GitHub's own convention is dash-separated segments ending in a hash, as in
// node-cache-Linux-x64-pnpm-95070cf0a7bb. Keeping the whole key as a tag would
// be one series per build; keeping the prefix groups every build of the same
// cache together, and the whole key stays as a field.
func cachePrefix(key string) string {
	parts := strings.Split(key, "-")
	for i, p := range parts {
		if len(p) >= 16 && isHex(p) {
			if i == 0 {
				return key
			}
			return strings.Join(parts[:i], "-")
		}
	}
	return key
}

func isHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// jobsFor collects the individual jobs of one run.
//
// Run-level timing hides where the time went: a run that takes twenty minutes
// because one job waited eighteen for a runner looks exactly like one that
// spent eighteen executing. Only the job level separates them, and only the
// job level names the runner and the steps.
//
// It costs one request per run, so the caller decides how many runs are worth
// it rather than this walking everything.
//
// jobless says the listing answered and named no job of the run's attempt,
// which is the one thing that tells a run GitHub concluded without running
// anything: see runJobless. A refused listing says nothing and is not
// jobless, and nor is a full page, whose attempt may be on the next one.
func (a Actions) jobsFor(ctx context.Context, c *ghapi.Client, repo Repo, r *runRow, base map[string]string) (points []sink.Point, jobless bool, err error) {
	var res struct {
		Jobs []struct {
			ID          int64     `json:"id"`
			Name        string    `json:"name"`
			Status      string    `json:"status"`
			Conclusion  string    `json:"conclusion"`
			CreatedAt   time.Time `json:"created_at"`
			StartedAt   time.Time `json:"started_at"`
			CompletedAt time.Time `json:"completed_at"`
			RunnerName  string    `json:"runner_name"`
			HTMLURL     string    `json:"html_url"`
			RunnerGroup string    `json:"runner_group_name"`
			RunAttempt  int       `json:"run_attempt"`
			HeadBranch  string    `json:"head_branch"`
			HeadSHA     string    `json:"head_sha"`
			Labels      []string  `json:"labels"`
			Steps       []struct {
				Name        string    `json:"name"`
				Number      int       `json:"number"`
				Conclusion  string    `json:"conclusion"`
				StartedAt   time.Time `json:"started_at"`
				CompletedAt time.Time `json:"completed_at"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	// filter=all rather than the default latest. Measured on one re-run:
	// latest served 9 jobs, all served 18, and the nine it hides are the first
	// attempt with its two failures. Same request, same cost, and without them
	// a job that failed and passed on the retry is indistinguishable from one
	// that passed first time, which is the definition of a flaky test.
	path := fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100&filter=all", repo.FullName, r.ID)
	if _, _, err = c.GetJSON(ctx, path, &res, ""); err != nil {
		if isSkippable(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	jobless = namesNoJobOf(len(res.Jobs), func(i int) int { return res.Jobs[i].RunAttempt }, r.RunAttempt)
	for i := range res.Jobs {
		j := &res.Jobs[i]
		if j.CompletedAt.IsZero() {
			continue
		}
		labels := ""
		if len(j.Labels) > 0 {
			labels = strings.Join(j.Labels, ",")
		}
		// The listing is asked for every attempt, so the attempt is part of the
		// job's identity: without it the two tries of a re-run are one series
		// and only their completed_at tells them apart.
		attempt := j.RunAttempt
		if attempt == 0 {
			attempt = max(r.RunAttempt, 1)
		}
		branch := j.HeadBranch
		if branch == "" {
			branch = r.Branch
		}
		headSHA := j.HeadSHA
		if headSHA == "" {
			headSHA = r.HeadSHA
		}
		fields := map[string]any{
			"duration_seconds": int(j.CompletedAt.Sub(j.StartedAt).Seconds()),
			"success":          j.Conclusion == "success",
			// Pairs a job with the run it belongs to, and a retried job with
			// the commit it retried. Both unbounded, both fields, for the same
			// reason as on the run itself.
			"run_id":   r.ID,
			"head_sha": headSHA,
			// The job itself, which before 2.10.0 only the end of url said:
			// what a migration moves the job to its own instant by.
			"job_id":      j.ID,
			"head_branch": branch,
			// A hosted runner is named uniquely per run ("GitHub Actions
			// 1000163135"), so this is a field. As a tag it would create one
			// series per job ever run. Self-hosted names are stable and this
			// still records which machine took the job.
			"runner": j.RunnerName,
			"url":    j.HTMLURL,
		}
		if !j.CreatedAt.IsZero() && !j.StartedAt.IsZero() {
			fields["queued_seconds"] = int(j.StartedAt.Sub(j.CreatedAt).Seconds())
		}
		if !stepsWithheld(j.Conclusion, len(j.Steps)) {
			fields["steps"] = len(j.Steps)
		}
		points = append(points, sink.Point{
			Measurement: "gh_workflow_job",
			Tags: merge(base, map[string]string{
				// job_name rather than job: Prometheus reserves `job` for the
				// scrape job and the OTLP receiver overwrites it with the
				// service name, which made every row read "ghchronicle".
				"job_name": j.Name, "conclusion": j.Conclusion,
				// A job that ran on a hosted runner belongs to no runner
				// group, and one that asked for no labels has none: measured
				// on 2026-09-10, 25 of 349 jobs carried no group. Written raw
				// both are empty tag values, which InfluxDB drops, and those
				// 25 rows would form a series of their own.
				"runner_group": orNone(j.RunnerGroup), "labels": orNone(labels),
				// Nothing here said which workflow a job belonged to, and the
				// names collide: 'Analyze (actions)' was measured under seven
				// different workflow titles on one repository. The job's own
				// workflow_name is the dynamic title again, so the identity
				// comes from the run.
				"workflow": workflowTag(r),
				"attempt":  strconv.Itoa(attempt),
			}),
			Fields: fields,
			Time:   j.CompletedAt,
			// Two jobs of one name in two runs of one second, as a run.
			Own: j.ID,
		})
		// The slowest step is what a maintainer would act on, so each step is
		// kept rather than only the job total.
		for _, s := range j.Steps {
			if s.CompletedAt.IsZero() || s.StartedAt.IsZero() {
				continue
			}
			points = append(points, sink.Point{
				Measurement: "gh_workflow_step",
				Tags: merge(base, map[string]string{
					"job_name": j.Name, "step": s.Name, "conclusion": s.Conclusion,
					// A step inherits both collisions from its job: the same
					// job name under several workflows, and the same step in
					// two attempts of one run.
					"workflow": workflowTag(r),
					"attempt":  strconv.Itoa(attempt),
				}),
				Fields: map[string]any{
					"duration_seconds": int(s.CompletedAt.Sub(s.StartedAt).Seconds()),
					// Its position in the job, which is how a log reader finds
					// it and what orders two steps that finished in the same
					// second.
					"step_number": s.Number,
					// The run and the job the step was of. Two jobs of one
					// name in two runs can finish a step in one second, and a
					// step has no id of its own to tell the two apart by, so
					// it stays one row, the newest job's: these say which.
					"run_id": r.ID,
					"job_id": j.ID,
				},
				Time: s.CompletedAt,
			})
		}
	}
	return points, jobless, nil
}

// namesNoJobOf reports whether a job listing of n jobs, the i-th of attempt
// attemptOf(i), names no job of the run's attempt. filter=all names every
// attempt's jobs, and a later attempt GitHub failed to start would otherwise
// be read by the first one's. A full page says nothing, since the attempt may
// be on the next.
func namesNoJobOf(n int, attemptOf func(int) int, runAttempt int) bool {
	if n >= 100 {
		return false
	}
	for i := range n {
		if attempt := attemptOf(i); attempt == 0 || attempt == max(runAttempt, 1) {
			return false
		}
	}
	return true
}

// stepsWithheld reports whether a job's empty steps list is GitHub's
// retention rather than a count, in which case the job writes no steps field.
//
// GitHub stops serving a job's steps long before the job itself: measured on
// 2026-09-24, every job of a run created before about 12 April listed its
// times, runner and conclusion over an empty steps list, and every later
// run's jobs listed theirs. A job that finished as success, failure or
// timed_out ran at least one step, so its empty list says nothing, and a zero
// written for it drags every mean of steps toward nothing as far back as a
// backfill reached. A skipped job runs none (measured) and a canceled one can
// stop before its first, so their zero may be the truth and is kept.
func stepsWithheld(conclusion string, listed int) bool {
	if listed > 0 {
		return false
	}
	switch conclusion {
	case "success", "failure", "timed_out":
		return true
	}
	return false
}

// Artifacts collects what the workflows left behind.
//
// Artifacts are the part of Actions that costs storage rather than minutes,
// and they expire silently. Each one is stamped at its creation so the chart
// shows what a given day's builds produced, with the retention it was actually
// given recorded as a field so a policy can be checked instead of assumed.
type Artifacts struct {
	// Walk bounds the list. Its default is five pages, five hundred
	// artifacts; a repository past that is reported honestly through the
	// `walked` field rather than silently under-counted. A backfill asks for
	// everything.
	Walk Walk
}

type artifactRow struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	SizeBytes int64     `json:"size_in_bytes"`
	Expired   bool      `json:"expired"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// Present on 1,250 of the 1,260 artifacts of this account; the ten without
	// it are from 2020 to 2022, before GitHub computed one.
	Digest   string `json:"digest"`
	Workflow struct {
		HeadBranch string `json:"head_branch"`
		HeadSHA    string `json:"head_sha"`
		ID         int64  `json:"id"`
	} `json:"workflow_run"`
}

func (a Artifacts) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)
	// Five pages, five hundred artifacts. Twenty pages across eighteen
	// repositories was three hundred and sixty requests an hour on its own,
	// which ate the rate budget the rest of the sweep needed. When a
	// repository has more, the `walked` field says so instead of the total
	// quietly being a floor.
	most := a.Walk.limit(5)

	var points []sink.Point
	var live int64
	var liveCount, walked, declared int

	// One current total, so a dashboard can show storage without summing a
	// window that would double-count artifacts still alive from earlier days.
	//
	// Three counts rather than one, because `live_bytes` and `count` were not
	// on the same denominator and a reader had no way to tell. `count` is
	// GitHub's own total, and until 2026-09-25 it counted expired artifacts:
	// measured on jmrplens/jmrp.io on 2026-09-17, page 40 of the listing was
	// expired artifacts to the last row, against a declared 29,405. That day
	// the declared count fell from 30,297 to 168: since then github.com lists
	// an artifact only until it deletes it, so `count` is the artifacts it
	// still holds. An artifact is still listed in the moment between its
	// expiry and its deletion: of the 52,883 `gh_artifact` rows production
	// holds dated from 2026-09-26 to 2026-12-13, 5, each of an artifact kept
	// for one day, were read expired. `live_bytes` is the size of the
	// artifacts GitHub has not expired, over the ones this walk reached,
	// which the page cap stops at five hundred, and `live_count` how many
	// those are, which on github.com is now all but never short of `walked`.
	// GitHub Enterprise Server is not known to have changed. So `walked`
	// against `count` is what says whether the live figures are a total or a
	// floor: before the change the panel read 11.5 GB beside a count of
	// 29,361 with nothing saying the two counted different things, and on
	// 2026-12-14 the walk still stopped at 500 of the 12,483 artifacts one
	// repository here holds.
	total := func() sink.Point {
		return sink.Point{
			Measurement: "gh_artifact_total",
			Tags:        base,
			Fields: map[string]any{
				"live_bytes": live, "count": declared,
				// How many of the declared total were actually walked.
				"walked": walked,
				// The artifacts behind live_bytes: the walked ones GitHub
				// has not expired.
				"live_count": liveCount,
			},
			Time: now,
		}
	}

	// Paginated. Summing only the first hundred artifacts published a live
	// total of three megabytes next to a count of twenty-eight thousand, which
	// is not a small error but a wrong answer.
	// cut says the listing stopped with artifacts still to read, which
	// leaves the second of its oldest one to a deeper read: see withoutEdge.
	cut := true
	for page := 1; page <= most; page++ {
		var res struct {
			TotalCount int           `json:"total_count"`
			Artifacts  []artifactRow `json:"artifacts"`
		}
		path := fmt.Sprintf("/repos/%s/actions/artifacts?per_page=100&page=%d", repo.FullName, page)
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			if isSkippable(err) || isPaginationLimit(err) {
				cut = false
				break
			}
			if page > 1 {
				// The pages before this one were read, so the declared count
				// is known and `walked` stops short of it, which is already
				// how the row says its live figures are a floor. Without it
				// the pass had no total at all: measured from the production
				// proxy's log between 2026-09-25 12:58Z and 2026-09-26
				// 19:50Z, jmrplens/jmrp.io's listing answered page 2 with a
				// 502 on 8 of its 27 passes, and each of those left the
				// repository's storage an hour stale. A failed page 1 still
				// writes nothing: then nothing is known, and a row of zeros
				// would read as every artifact gone.
				points = append(withoutEdge(points, "gh_artifact"), total())
			}
			return points, err
		}
		declared = res.TotalCount
		if len(res.Artifacts) == 0 {
			cut = false
			break
		}
		walked += len(res.Artifacts)
		for i := range res.Artifacts {
			art := &res.Artifacts[i]
			if !art.Expired {
				live += art.SizeBytes
				liveCount++
			}
			points = append(points, artifactPoint(repo, base, art))
		}
		if len(res.Artifacts) < 100 {
			cut = false
			break
		}
		if a.Walk.past(res.Artifacts[len(res.Artifacts)-1].CreatedAt) {
			break
		}
	}
	if cut {
		points = withoutEdge(points, "gh_artifact")
	}
	return append(points, total()), nil
}

// artifactPoint is one artifact, dated when it was created.
func artifactPoint(repo Repo, base map[string]string, art *artifactRow) sink.Point {
	fields := map[string]any{
		// One artifact; a row two of one name created in one second share
		// counts both (see sink.Settle).
		"artifacts":  1,
		"size_bytes": art.SizeBytes,
		"run_id":     art.Workflow.ID,
		"head_sha":   art.Workflow.HeadSHA,
		// Whether GitHub still holds the file is not written. It was the tag
		// `expired` until it opened a second series the day an artifact
		// expired (77 of 3,615 artifacts doubled in eleven hours), and then
		// the field `live`, a current state on a row dated in the past, true
		// as of the last read: since 2026-09-25 github.com lists an artifact
		// only until it deletes it, so `live` was true on all but 5 of the
		// 52,883 rows dated 2026-09-26 to 2026-12-13, and never became false
		// once the artifact went.
		// The row's own time and retention_days say when GitHub stops
		// holding it, to the few seconds retention_days rounds off, whenever
		// it is read. Neither name is to be reused: stores hold
		// `expired` as a tag column and `live` as a boolean one.
		//
		// The same unbounded value as on the run: one branch per pull
		// request, never reused. It was a tag and is now a field, and under
		// the API's own name for the same reason as there: the old `branch`
		// column of gh_artifact is a tag, and InfluxDB 3 would reject a field
		// that reused the name.
		"head_branch": art.Workflow.HeadBranch,
	}
	// An artifact has no page on GitHub; the run that produced it does, and
	// that is where a reader wants to land.
	setNonEmpty(fields, "url", githubPage(repo.FullName, "actions", "runs",
		strconv.FormatInt(art.Workflow.ID, 10)))
	// The retention actually applied, which is the point of keeping the
	// expiry at all: measured on this account, 88 of 100 artifacts live one
	// day and 12 live seven, against a default setting of 90. Rounded because
	// GitHub sets expires_at a few seconds short of a whole number of days.
	if !art.ExpiresAt.IsZero() && !art.CreatedAt.IsZero() {
		fields["retention_days"] = int(art.ExpiresAt.Sub(art.CreatedAt).Round(24*time.Hour) / (24 * time.Hour))
	}
	// Two builds of the same commit that produce the same digest is
	// reproducibility measured rather than assumed.
	if art.Digest != "" {
		fields["digest"] = art.Digest
	}
	return sink.Point{
		Measurement: "gh_artifact",
		Tags:        merge(base, map[string]string{"artifact": art.Name}),
		Fields:      fields,
		Time:        art.CreatedAt,
		Member:      member(art.ID),
	}
}
