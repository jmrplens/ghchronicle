package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Runner owns one sweep of every collector that is due.
type Runner struct {
	Cfg   *config.Config
	API   *ghapi.Client
	Sinks []sink.Sink
	State *State
	Log   *slog.Logger

	// Backfill reaches as far back as each surface allows and waits for the
	// rate limit to reset rather than stopping when the reserve is reached.
	//
	// A normal sweep is an increment and must never block: it protects the
	// reserve so whatever else uses the token keeps working, and skips a
	// family rather than sleeping. A backfill is the opposite intention. It is
	// run deliberately, once, and the only thing that matters is that it
	// finishes, so it parks until the window turns over. GitHub tells it
	// exactly when that is in every response.
	Backfill bool
	// BackfillSince bounds a backfill by date. Zero means as far as the API
	// goes, however long that takes.
	BackfillSince time.Time

	// Only is the families this run collects when it is not every family the
	// configuration runs: a backfill of the families -families names, and
	// the refill of a migration, which reads the families that write the
	// measurement it cleared and no other. Nil is every family. A family the
	// configuration switches off stays off whatever this says.
	Only map[string]bool
	// Keep is, per sink by its name, the measurements emit hands that sink; a
	// sink it does not name is handed nothing. Nil hands every measurement to
	// every sink.
	//
	// The refill of a migration writes back only what the migration cleared.
	// A family still asks GitHub everything it always asks, and every other
	// measurement it collects is in the stores already, so writing those
	// again is a file per partition per write in InfluxDB 3 Core for rows it
	// holds. Per sink, because two stores can be cleared of different
	// measurements, and a store still holding one in its old shape must not
	// be handed that measurement's whole history in the new shape beside it.
	Keep map[string]map[string]bool

	// Progress is where this backfill writes down what it has already
	// delivered, so that a stop costs one repository instead of the walk. Nil
	// is a run that keeps no checkpoint, which every sweep is: see Progress
	// for why a walk and a sweep do not share one.
	Progress *Progress
	// progressWarned is whether a checkpoint that cannot be written has
	// already been reported. A disk that refuses one save refuses the next
	// fifteen hundred, and the walk goes on either way.
	progressWarned bool

	// Prime makes the first sweep after start-up run every enabled family,
	// whatever the state file says they last did.
	//
	// An exporter holds its samples in memory, so a restart empties it and it
	// stays empty until each family's cadence comes round, which for the
	// twelve hour ones is half a day of a dashboard reading zero. Paying for
	// one full sweep is the cheaper mistake. In the loop, what it runs early
	// it does not record as run: see markRun.
	Prime bool

	// Card says this sweep draws a card, which runs every enabled family the
	// way Prime does.
	//
	// A card is drawn from the points of this one sweep and from nothing else,
	// so a family skipped as not due is not a saving, it is a zero on the
	// card: a card sharing a state file with the sweep before it came out
	// with a zero in every number. Every number the card shows is asked for
	// again, which is one sweep's worth of quota for a picture that is
	// redrawn whole each time.
	Card bool

	// CardOnly says the points of this sweep reach the card and no store,
	// which is what -card-only asks for. Such a sweep saves nothing to the
	// state file.
	//
	// Every field in State is a claim that something has already been
	// delivered somewhere, and a card-only sweep delivers to nobody, so
	// writing any of them would make the next real collection skip or narrow
	// a read whose data went into a picture and nowhere else. Field by field:
	// last_run would make a family not due and skip it outright; first_saw
	// would retire the one-off full walk of a repository's stargazer list,
	// which no later sweep does again; history_read would do the same to the
	// one whole read of its daily star history, leaving every later sweep on
	// the newest page; last_head would move the dependency diff's
	// base past changes no range can name afterwards; commit_head would call
	// a push read whose commits no store holds; last_full would spend
	// the day's read of the pull requests nobody touched;
	// last_notified would cut the inbox window past threads the stores never
	// saw; last_event would stop the next feed read at an event they never
	// got; and reported would move the inbox and the global database past
	// advisories no store holds. The state file is still read: what it remembers only makes this
	// sweep cheaper, never less complete. Every sweep now holds those marks
	// until the sinks took the rows (see later), and a card's accumulator
	// takes everything, so in a card-only sweep they do move, in memory, and
	// it is finish declining to save them that keeps them out of the file.
	CardOnly bool

	// CacheFile is where what this process learned about GitHub is kept for
	// the next one: the conditional cache, the runs whose jobs were written,
	// the refusals and the page sizes. Empty keeps all four in memory, which
	// is what a runner nobody gave a file gets. Every run reads it, and every
	// run but a card-only one and a backfill writes it: see saveCache.
	CacheFile string
	// Refill says that no write ledger remembers what the stores hold at
	// this start, so every point is offered to them again, which is how a
	// wiped store is filled again. The runs CacheFile remembers are then not
	// recalled, and their jobs are listed and offered with the rest:
	// recalled, no sweep would list them again, and the store would hold
	// every run of the window without its jobs. The command sets it: see its
	// ledgerForgot.
	Refill bool
	// Retargeted is the stores whose sink this start found pointed somewhere
	// other than the state file recorded, which the cache file's runs and
	// logs say nothing about: their jobs and logs are listed again, as for a
	// store added. The command sets it from migrate.Retargeted.
	Retargeted []string
	// RefillEveryStart says Refill is how this configuration always starts,
	// a run that opens no ledger or stores that keep none, so the refill is
	// said at Debug; otherwise a ledger that is kept read empty, and that is
	// worth an Info line.
	RefillEveryStart bool
	// AfterSweep, when set, is called after every sweep Serve runs, on the
	// goroutine that runs the sweeps, so that what it changes in State is
	// never changed under a sweep. The command purges what a migration set
	// aside once it falls due with it: a service that runs for weeks would
	// otherwise keep every copy until its next restart.
	AfterSweep func(ctx context.Context)
	// cacheLoaded is whether CacheFile has been read, which happens once, at
	// the first sweep. cacheSaved is when it was last written, and
	// cacheDirty whether a family has run since.
	cacheLoaded bool
	cacheSaved  time.Time
	cacheDirty  bool

	repos   []collect.Repo
	reposAt time.Time
	primed  bool
	prime   bool

	// serving is whether these sweeps are the loop's, which has a next tick
	// to leave a family for; held is the slow families this sweep leaves for
	// it, and started when this process last let each slow family start. See
	// takeTurns.
	serving bool
	held    map[string]bool
	started map[string]time.Time

	// archived is the archived repositories the filter set aside, from the
	// same listing as repos. A sweep's totals family dates each one's archive
	// and asks nothing else about it; a backfill has none, because it
	// collects them.
	archived []collect.Repo

	// counts is what the totals family last said each repository holds, and
	// is what sizes the pull request page. Kept in CacheFile, so a restart
	// sizes the page from the totals of the process before it; a first sweep
	// that has none runs totals before any per-repository family, whatever
	// its cadence says (see sizeFirst).
	counts map[string]collect.ItemCounts
	// countsAsked is whether the first sweep of this process has settled
	// sizeFirst, and sizeFirst whether that sweep runs totals because there
	// were no counts to size the page from.
	//
	// Only the first, because a totals pass that answers with no counts, on
	// an account with nothing in it, would otherwise be forced on every
	// sweep. What the counts save is the page of fifty they replace: on
	// 2026-09-26 the day's read, a page of fifty then, cost 328 points against the 139 of
	// each of the five days before it, the process having started eleven
	// hours before the read with no counts, and totals not being due until
	// forty-five minutes after it.
	countsAsked bool
	sizeFirst   bool

	// expanded is every workflow run attempt whose jobs a sweep already
	// wrote, and when a sweep last listed it, so the next sweep does not
	// list its jobs again. expandedKept is the same as of the end of the last
	// actions pass whose rows every sink took, and is the one kept in
	// CacheFile: see settleExpanded.
	expanded     map[collect.RunKey]time.Time
	expandedKept map[collect.RunKey]time.Time
	// jobless is what the job listing of each run of expanded answered (see
	// collect.Actions.Jobless). It has no kept twin: an entry only says what
	// GitHub answered, which a sink that refused the rows does not change,
	// and the file keeps it for the runs of expandedKept alone.
	jobless map[collect.RunKey]bool

	// logged is every failed job whose log a joblogs pass already read, and
	// when a pass last saw it, so the next pass, whose window overlaps this
	// one's, does not fetch it again. loggedKept is the same as of the end of
	// the last joblogs pass every sink took, and is the one kept in
	// CacheFile: see settleLogged.
	logged     map[int64]time.Time
	loggedKept map[int64]time.Time

	// undeployed is the repositories whose last answer said they have never
	// deployed, which the deployments family asks without their statuses,
	// five to a point rather than a point each. Kept in CacheFile, since it
	// only says what GitHub answered and claims nothing of a store: lost,
	// every repository is asked with its statuses once, 73 points here
	// instead of about 29.
	undeployed map[string]bool

	// refusals is, per family, the endpoints that answered 403 or 404 and
	// when to ask them again, kept in CacheFile with that instant: see
	// refusalsFor.
	refusals map[string]*collect.Refusals

	// served is what each Pages host served in this sweep's inventory pass,
	// a new one each sweep: see servedSites.
	served *collect.ServedSites

	// health is what this sweep has learned about its own collectors, which
	// it writes as gh_collector_family on the way out. Per sweep: see
	// health.go.
	health health

	// OnSweep is told the instant each sweep dates its current state by,
	// before any family runs. The command hands it the write ledger's
	// BeginSweep.
	OnSweep func(now time.Time)

	// Now is the clock the sweep reads. Nil is time.Now, which is what every
	// release build uses; only a build linked with main.clockFrom sets it,
	// for the containerised suite, and tests that need two clocks.
	Now func() time.Time

	// filtered counts, per sink name, the points that sink was offered and
	// did not write. It is never reset, so the total printed at the end of
	// each sweep is the count since the run started, which is how the ledger's
	// own total beside it reads too: the per-family lines say where, and this
	// says how much.
	filtered map[string]uint64

	// issueStatusRefused is whether this process met a server whose schema
	// has no issue statuses, so every later read of issues leaves the field
	// out rather than paying a refused query each time (see
	// collect.Pulls.NoStatus). Not kept in a file: a server upgraded in place
	// is asked again at the next start, for one query.
	issueStatusRefused bool

	// markupWarned is whether the achievements page has already been
	// reported as changed, so a redesign is one line in the log and not one
	// per sweep for as long as the parser lags.
	markupWarned bool

	// said is every warning a family has already given through warnOnce, by
	// its text: a count that is a floor, a tier the page disagrees with and a
	// search past GitHub's cap are true for weeks, and one line each is what
	// the log needs to say so.
	said map[string]bool

	// forkCounted is the fork list GraphQL served of each repository the
	// forks batch of this pass answered for, by heldKey. Rebuilt by every
	// forks batch, so a repository the batch could not ask this pass is not
	// judged on the strength of the last.
	forkCounted map[string]collect.ForkCount
	// forkTried is every repository this process has asked for its forks,
	// by heldKey, which bounds forksOwed to one attempt a process for a
	// repository that keeps failing.
	forkTried map[string]bool

	// late is the actions pass after a stop that is under way, and nil in any
	// other pass: see latePass.
	late *latePass
	// lateRefused is whether the last actions pass was one after a stop and a
	// sink refused its rows.
	lateRefused bool

	// lateReports is, per repository, the SBOM report GitHub had not built
	// when the last pass of deps stopped waiting for it. In memory alone: a
	// restart costs asking for another.
	lateReports map[string]collect.PendingReport

	// moved is what this sweep's movement query said of each repository, and
	// movedAsked whether it has been asked; unmoved counts, per family, the
	// repositories this sweep left unread on its answer. All three are per
	// sweep: see stayedPut.
	moved map[string]collect.Movement
	// accountNodeID is the account's GraphQL id, read once (see accountID).
	accountNodeID string
	// accountsChecked says this process has asked which account each
	// configured login is (see CheckAccounts).
	accountsChecked bool
	movedAsked      bool
	unmoved         map[string]int

	// headsRead is the default branch heads whose commits this sweep has read
	// to the end and not yet delivered, by full name. settleHead and
	// settleHeads move them into the state file once every sink took the rows,
	// and drop them when one did not.
	headsRead map[string]ReadHead

	// alertsRead is the open Dependabot alerts each repository's security
	// pass left, which settleHead and settlePass move into the state file on
	// the same terms: a withdrawn alert is forgotten only once the row that
	// says so reached every sink.
	alertsRead map[string][]collect.DependabotAlert
	// forgetFixes drops from the state file the advisory fixes the reported
	// pass settled, once every sink took their rows: see settleFixes.
	forgetFixes func()
	// forgetVersions drops from the state file the container versions the
	// profile pass wrote with tag_count 0, once every sink took their rows:
	// see notePackageTags.
	forgetVersions func()

	// pending is what the family under way learned that narrows a later
	// read, held until its rows are delivered: see later.
	pending []pendingMark
	// released is the held runs the actions pass under way wrote the row of,
	// let go of only once every sink took it: see settleHeld.
	released []pendingMark
	// goneForks is the forks the forks pass under way wrote as gone, forgotten
	// only once every sink took the row: see settleGoneForks.
	goneForks []pendingMark
}

// pendingMark is one mark a family's pass has learned and may not keep until
// the rows it was learned with are delivered. repo is the repository it is
// about, empty for the account, so that a walk that delivers a repository at a
// time settles a repository's marks with its rows.
type pendingMark struct {
	repo  string
	apply func()
}

// later holds a mark until the rows of the pass that learned it are delivered.
//
// Every mark that later narrows a read is a claim that a store holds what the
// wider read would have found: a stargazer list walked whole, a star history
// read back to its first week, the dependency head the next range starts from,
// the day's read of the open items, the newest event and inbox thread,
// where the advisory inbox and database were read to, the accepted
// discussion answers, which a later pass asks after when the list drops one,
// and the fixes whose merge or closing was settled, which the state file then
// forgets. Kept before the rows were written, a sink that refused them, a
// store still starting, a wrong token, left the next pass reading the narrow
// window past rows no store holds: two -once sweeps against a store that
// answered 503 to the first stored no gh_commit and no gh_pull_request at
// all, against two of each with the store up. Each mark is still learned the
// way it was and only applied later, so what a mark says is unchanged; what
// changed is when.
//
// Not every mark in State is held. commit_head, the runs whose jobs were
// listed and the open Dependabot alerts are settled by their own rules
// (settleHeads, settleExpanded, settleAlerts), and so are the advisory fixes
// a pass settled (settleFixes), the forks a pass wrote as gone
// (settleGoneForks) and the container versions written with tag_count 0
// (settleVersions), which are stricter. coauthored is a running total the
// state file itself holds, rewritten whole by every pass, so a pass whose row
// was refused leaves nothing for the next to read back. reported's repositories only widen
// a read, and are kept at once.
func (r *Runner) later(repo string, apply func()) {
	r.pending = append(r.pending, pendingMark{repo: repo, apply: apply})
}

// settleRepoMarks applies, or drops, the marks one repository's rows carried,
// for a walk that delivers a repository at a time.
func (r *Runner) settleRepoMarks(full string, delivered bool) {
	kept := r.pending[:0]
	for _, m := range r.pending {
		switch {
		case m.repo != full:
			kept = append(kept, m)
		case delivered:
			m.apply()
		}
	}
	r.pending = kept
}

// settleMarks applies, or drops, every mark the family's pass still holds.
func (r *Runner) settleMarks(delivered bool) {
	if delivered {
		for _, m := range r.pending {
			m.apply()
		}
	}
	r.pending = nil
}

// walk is the pagination bound for the current sweep: the collector's own
// default normally, and everything back to BackfillSince during a backfill.
func (r *Runner) walk() collect.Walk {
	if !r.Backfill {
		return collect.Walk{}
	}
	return collect.Walk{Pages: -1, Since: r.BackfillSince}
}

// collected is what the targets collect beside the account's own
// repositories, which the searches for work elsewhere leave out.
//
// The names discovery collects go in beside the configured ones: a name in
// targets.repos that GitHub now serves under another is collected under the
// other, and search does not follow a rename (repo:jmrplens/cxxward answered
// 422 on 2026-12-08, the repository being jmrplens/safekeel), so leaving out
// the configured name alone would count the repository's own pull requests
// as work elsewhere as well. The account's and the organizations' own names
// add nothing, since their owners are left out whole.
func (r *Runner) collected() collect.Collected {
	repos := slices.Clone(r.Cfg.Targets.Repos)
	for _, repo := range r.repos {
		repos = append(repos, repo.FullName)
	}
	return collect.Collected{Orgs: r.Cfg.Targets.Orgs, Repos: repos}
}

// discoverInterval bounds how often the repository list is rebuilt. Repos are
// created rarely and listing them costs a page per hundred, so once an hour is
// generous.
const discoverInterval = time.Hour

// discoverFamily is the name the repository listing reports itself under on
// the collector's own row when it fails.
//
// Not a family of the configuration and it cannot be one: nothing sets its
// cadence and nothing may switch it off. It is on that row with them because
// it is the one collector every family depends on: a sweep that cannot list
// the repositories runs none of them, and without a row of its own the page
// would show sixteen families that never ran and no reason for any of it.
//
// Only when it fails, which is the one place this measurement does not need
// the row that always arrives. A listing that worked is already stated by
// every other row of the sweep, since no family could have run without it, so
// a heartbeat here would be one row every fifteen minutes saying what the
// rows beside it already say. What was ambiguous is the sweep with no family
// row at all, and that is exactly the case this fills in: nothing was due, or
// the listing failed and here is why.
const discoverFamily = "discover"

// PrimeAgain makes the next pass run every family again, whatever the state
// file says they last did.
//
// Priming is spent on the first pass of a process, which is what the long
// running service wants: fill the exporter at start-up, then follow the
// cadences. A backfill going back for what a pass left behind needs it back,
// because that pass marked the families it ran, and a second pass honoring the
// cadence would skip the very family it came back for and quietly do nothing.
//
// Between the passes of one walk and nowhere else. Priming every pass of any
// run with Backfill set is the wider rule, and it is wrong: a sweep that turns
// Backfill on after collecting would re-walk every family instead of the ones
// it came for, which is what TestStarsAndForksAreBatchedOnceWalked walked into.
func (r *Runner) PrimeAgain() { r.primed = false }

// CheckAccountsOnce is CheckAccounts once a process: the start calls it
// before it applies any migration, since a login GitHub has given to another
// account refuses the run, and a refusal after a store's table was set aside
// would leave the store short until a start that is not refused; the first
// sweep calls it too, and asks nothing again. A refusal is asked again.
func (r *Runner) CheckAccountsOnce(ctx context.Context) error {
	if r.accountsChecked {
		return nil
	}
	if err := r.CheckAccounts(ctx); err != nil {
		return err
	}
	r.accountsChecked = true
	return nil
}

// Once runs every family whose interval has elapsed.
//
// A family that fails is logged and skipped; the sweep continues. One
// repository with a broken feature must not stop the other forty. Only a
// canceled context and a failed discovery stop it, and both return without
// marking anything as run.
func (r *Runner) Once(ctx context.Context) error {
	// Before anything is collected, once a process: a configured login
	// GitHub now gives another account refuses the run, and one GitHub
	// renamed is collected under its new login from the first sweep.
	if err := r.CheckAccountsOnce(ctx); err != nil {
		return err
	}
	now := r.clock()
	r.loadCache(now)
	r.forgetAccounts(now)
	r.prime = (r.Prime || r.Card) && !r.primed
	r.primed = true
	r.sizeFirst = r.pageSizesUnknown()
	if r.prime {
		why := "first sweep after start-up, running every family to fill the exporter"
		switch {
		case r.Backfill:
			why = "running every family, whatever the state file says they last did"
		case r.Card:
			why = "running every family, whatever the state file says they last did, because the card shows all of them"
		}
		r.Log.Info(why)
	}
	if r.OnSweep != nil {
		r.OnSweep(now)
	}
	r.served = &collect.ServedSites{}
	r.openProgress(now)
	r.beginHealth()
	// headsRead with them: a sweep canceled between reading a repository and
	// delivering it leaves a head nothing may record, and pending the same for
	// every other mark.
	r.moved, r.movedAsked, r.unmoved, r.headsRead, r.pending, r.alertsRead = nil, false, nil, nil, nil, nil
	r.forgetFixes, r.forgetVersions, r.released = nil, nil, nil
	err := r.sweep(ctx, now)
	// On the way out whatever happened, and not only when the sweep reached
	// the end of it. The rule this measurement is read by is that a family
	// with no row did not run, so a sweep that listed its repositories, ran
	// its account families and was then cut short by a discovery that failed
	// or by a shutdown would leave that sentence saying something false about
	// the families that did run. emitHealth detaches from this context for
	// the shutdown half of that.
	r.emitHealth(ctx, now)
	if err != nil {
		r.closeProgress(ctx, err)
		return err
	}
	r.finish()
	r.closeProgress(ctx, nil)
	return nil
}

// sweep is the collection itself: the repository list, the account-wide
// families and then the per-repository ones. Separate from Once so that every
// way it can end passes through the same place on the way out.
func (r *Runner) sweep(ctx context.Context, now time.Time) error {
	if err := r.discoverRepos(ctx, now); err != nil {
		return err
	}
	// After the listing, so a sweep that cannot list the repositories runs
	// nothing and spends nobody's turn.
	r.takeTurns(now)
	r.accountFamilies(ctx, now)
	return r.repoFamilies(ctx, now)
}

// clock is the instant a sweep dates itself by: every point, the ledger's
// sweep instant, the marks, the cache header and the checkpoints. It is the
// wall clock, and it is a field so that one test can run the same sweep twice
// under two clocks and hold every row dated in the past to saying the same
// thing both times, and so that the containerised suite can date the three
// processes that load its stores by one instant. Only a build linked with
// main.clockFrom sets it outside a test.
func (r *Runner) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// discoverRepos rebuilds the repository list when it has gone stale, and
// leaves the previous one in place otherwise.
//
// Stale to within half a tick, for the reason due gives: the sweep an hour
// after the one that listed the repositories reads its clock a few
// milliseconds either side of the hour, and asked to the millisecond the
// list outlived it about half the time, so a repository created in between
// waited a tick more, an hour and a quarter at the quarter hour tick.
func (r *Runner) discoverRepos(ctx context.Context, now time.Time) error {
	if r.repos != nil && now.Sub(r.reposAt) < discoverInterval-r.slack() {
		return nil
	}
	filter := DiscoveryFilter(r.Cfg, r.Backfill)
	filter.Former, filter.Warn = r.State.Former(), r.warnOnce
	found, err := collect.Discover(ctx, r.API, filter)
	if err != nil {
		r.noteFamily(discoverFamily, 0, 1, 0)
		r.noteFamilyFailure(discoverFamily, err)
		return err
	}
	r.followRenames(found, now)
	r.repos, r.archived, r.reposAt = found.Repos, found.Archived, now
	r.cacheDirty = true
	r.Log.Info("repositories discovered", "count", len(r.repos), "archived_aside", len(r.archived))
	return nil
}

// followRenames keeps each listed repository's id against the name it was
// listed under, and carries every mark of a repository the listing found
// under another name than last time to the new one, before any family reads
// a mark.
//
// A rename or a transfer keeps the id and changes the name every mark is
// kept by, so before this a repository renamed was read as a new one: its
// stargazer list and star history walked whole again, its month of commits
// and issues read and written again under the new name, its dependency diff
// started over from a photograph, and the Dependabot alerts it had open
// forgotten (jmrplens/cxxward, renamed jmrplens/safekeel on 2026-12-06).
// What a carry cannot save is each family's ordinary window, read again under
// the new name beside the rows the old one holds, which -migrate removes.
//
// Applied at once, not through later: it moves claims already settled and
// makes none. Only a rename the listing finds carries anything; one found in
// a store or on GitHub names rows to remove and touches no mark, since the
// old name's marks are then inert: nothing is discovered under it.
//
// A name another repository held when the state file last listed it is that
// one's, and what is kept under it is forgotten before anything is carried
// onto it: a new repository that took a renamed one's old name owes its own
// walks. So every renamed repository's marks are taken aside before any is
// put down, and two that swapped names in one listing each keep their own.
func (r *Runner) followRenames(found collect.Discovery, now time.Time) {
	if r.State.RepoIDs == nil {
		r.State.RepoIDs = map[string]string{}
	}
	listed := slices.DeleteFunc(append(slices.Clone(found.Repos), found.Archived...),
		func(repo collect.Repo) bool { return repo.ID == 0 })
	before := maps.Clone(r.State.RepoIDs)
	holder := make(map[string]string, len(before))
	for id, full := range before {
		holder[full] = id
	}
	listedNow := map[string]bool{}
	for _, repo := range listed {
		listedNow[strconv.FormatInt(repo.ID, 10)] = true
	}

	type move struct {
		repo       collect.Repo
		id, from   string
		carried    []string
		configured bool
	}
	var moves []move
	for _, repo := range listed {
		id := strconv.FormatInt(repo.ID, 10)
		was, known, configured := previousName(repo, before, holder, found.Configured)
		if known && was != repo.FullName {
			// Aside under a key no repository can be named, which is the
			// id after a character GitHub refuses in a name.
			moves = append(moves, move{repo: repo, id: id, from: was, carried: r.renameMarks(was, "\x00"+id), configured: configured})
		}
	}
	for _, repo := range listed {
		id := strconv.FormatInt(repo.ID, 10)
		if other, held := holder[repo.FullName]; held && other != id {
			if !listedNow[other] {
				delete(r.State.RepoIDs, other)
			}
			r.forgetName(repo.FullName, id, other)
		}
	}
	for _, m := range moves {
		r.renameMarks("\x00"+m.id, m.repo.FullName)
		if m.configured && len(m.carried) == 0 {
			// Nothing was ever kept under the configured name, a new state
			// file: discovery's warning about the configuration is all there
			// is to say.
			continue
		}
		r.State.RecordRename(Rename{RepoID: m.repo.ID, From: m.from, To: m.repo.FullName, Found: now, By: "listing"})
		r.Log.Warn("repository renamed; -migrate removes the rows both names hold",
			"id", m.id, "from", m.from, "to", m.repo.FullName, "carried", strings.Join(m.carried, ","))
	}
	for _, repo := range listed {
		r.State.RepoIDs[strconv.FormatInt(repo.ID, 10)] = repo.FullName
	}
}

// previousName is the name repo's marks are under before this discovery:
// the one its id was last listed under, and on the first discovery that
// keeps its id, the name in targets.repos it is collected instead of, which
// configured says. Up to 2.10.0 such a name was collected under the
// configured spelling whatever GitHub called the repository, so that is
// where its marks are, unless another id held the name: then they are that
// one's.
func previousName(repo collect.Repo, before, holder map[string]string, configured map[int64]string) (
	was string, known, fromConfig bool,
) {
	if was, known = before[strconv.FormatInt(repo.ID, 10)]; known {
		return was, true, false
	}
	name, renamed := configured[repo.ID]
	if _, other := holder[name]; !renamed || other {
		return "", false, false
	}
	return name, true, true
}

// forgetName drops what this process keeps by a name another repository
// held, in the state file, in a backfill's checkpoint and in memory: a
// repository that takes it owes its own walks.
func (r *Runner) forgetName(full, id, had string) {
	r.Progress.Forget(full)
	delete(r.lateReports, full)
	if forgotten := r.State.Forget(full); len(forgotten) > 0 {
		r.Log.Info("a repository took a name another one had, and the marks kept under it are forgotten",
			"name", full, "id", id, "had", had, "forgotten", strings.Join(forgotten, ","))
	}
}

// renameMarks moves what this process keeps by a repository's name, in the
// state file, in a backfill's checkpoint and in memory, from one name to the
// other, and says which marks of the state file it moved.
func (r *Runner) renameMarks(from, to string) []string {
	r.Progress.Rename(from, to)
	if pending, late := r.lateReports[from]; late {
		delete(r.lateReports, from)
		if _, own := r.lateReports[to]; !own {
			r.lateReports[to] = pending
		}
	}
	return r.State.Rename(from, to)
}

// DiscoveryFilter is which repositories a sweep, or a backfill, of cfg
// covers.
func DiscoveryFilter(cfg *config.Config, backfill bool) *collect.Filter {
	return &collect.Filter{
		User: cfg.Targets.User, Orgs: cfg.Targets.Orgs, Repos: cfg.Targets.Repos,
		Exclude: cfg.Targets.Exclude, IncludeForks: cfg.Targets.IncludeForks,
		// A backfill is the one walk that wants the whole history, and an
		// archived repository has one: its pull requests, releases and runs
		// are as much the account's as a live repository's, they just never
		// move again, which is exactly why a sweep leaves them out. Forks
		// stay as configured either way.
		IncludeArchived: cfg.Targets.IncludeArchived || backfill,
		IncludePrivate:  cfg.Targets.PrivateIncluded(),
	}
}

// accountFamilies runs the families that ask about the account rather than
// about a repository: once per sweep, not once per repository.
//
// They need a login to ask about, so a configuration that names repositories
// alone has nothing to hand GraphQL and they are all skipped. r.family does
// that check; the line below says so once instead of once per family.
func (r *Runner) accountFamilies(ctx context.Context, now time.Time) {
	user := r.Cfg.Targets.User
	if user == "" {
		r.Log.Debug("no targets.user, account-wide families skipped")
	}
	r.family(ctx, "account", now, func() ([]sink.Point, error) {
		return collect.Account{Login: user, Walk: r.walk(), Warn: r.warnOnce}.Collect(ctx, r.API, now)
	})
	// The lifetime numbers, asked of GitHub rather than added up here, so a
	// tile that wants "ever" reads one row instead of scanning a table.
	// The archived repositories set aside ride along here, for the two rows
	// each has: the date it was archived, and its lifetime row with the
	// stars and forks it still gains and loses. Every totals sweep asks for
	// both again, one GraphQL query per twenty five of them at this family's
	// cadence: the archive row is the same row each time, so every store
	// converges on it, and the lifetime row is stamped at the sweep like a
	// collected repository's, so the account's totals count it. Asking once
	// and remembering it was tried, and it is what the exporters cannot
	// hold: the Prometheus exporter drops a series not rewritten within a
	// day, and the OTLP state keeps the newest batch per series, so the count
	// of archived repositories would have expired, or become the one newly
	// archived, until the next restart.
	//
	// It is also what sizes the pull request page, so a first sweep with no
	// counts to size it from runs it whether or not it is due: see sizeFirst.
	r.family(ctx, "totals", now, func() ([]sink.Point, error) {
		totals := collect.Totals{Login: user, Repos: r.repos, Archived: r.archived, Collected: r.collected()}
		points, err := totals.Collect(ctx, r.API, now)
		r.noteCounts(points)
		return points, err
	})
	// What the collector has left to spend. `GET /rate_limit` charges nothing,
	// and a family skipped for lack of budget is invisible without it.
	r.family(ctx, "ratelimit", now, func() ([]sink.Point, error) {
		return collect.RateLimit{}.Collect(ctx, r.API, now)
	})
	r.family(ctx, "events", now, func() ([]sink.Point, error) {
		return r.events(ctx, user, now)
	})
	r.family(ctx, "notifs", now, func() ([]sink.Point, error) {
		return r.notifications(ctx, now)
	})
	r.family(ctx, "billing", now, func() ([]sink.Point, error) {
		if r.Backfill {
			// Every month GitHub still has. It stops answering somewhere in
			// the past and the collector notices three empty months in a row,
			// or GitHub says the month is older than it keeps.
			return collect.Billing{Login: user, Orgs: r.Cfg.Targets.Orgs, Walk: r.walk()}.Collect(ctx, r.API, now)
		}
		// Two months, because the first days of a month still need last
		// month's rows to be complete before they stop changing.
		return collect.Billing{
			Login: user, Orgs: r.Cfg.Targets.Orgs, Months: 2, Refusals: r.refusalsFor("billing"),
		}.Collect(ctx, r.API, now)
	})
	// What each organization in targets.orgs says about itself: its people,
	// its plan, its machinery, its apps, its policy and its secrets, which no
	// repository family sees. Nothing to do without one; its bill is the
	// billing family's. A member is refused eighteen of its parts, each
	// remembered for the day.
	r.family(ctx, "orgs", now, func() ([]sink.Point, error) {
		return collect.Orgs{Orgs: r.Cfg.Targets.Orgs, Refusals: r.refusalsFor("orgs")}.Collect(ctx, r.API, now)
	})
	// The organizations' packages are read here and not by orgs: one family
	// writes gh_package, so the measurement keeps one writer and one shape.
	r.family(ctx, "profile", now, func() ([]sink.Point, error) {
		seen := &collect.PackagesSeen{}
		points, err := collect.Profile{
			Login: user, Orgs: r.Cfg.Targets.Orgs, Walk: r.walk(), Tagged: r.State.PackageTags, Seen: seen,
		}.Collect(ctx, r.API, now)
		r.notePackageTags(seen)
		return points, err
	})
	// The advisories the account reported in other people's repositories,
	// found without a list: see collect.Reported and Runner.reported.
	r.family(ctx, "reported", now, func() ([]sink.Point, error) {
		return r.reported(ctx, now)
	})
	// A search whose pages run out before its count does has met GitHub's
	// cap of a thousand results, and the rows past it are missing with nothing
	// failing. Said once per count: the open states are read whole on every
	// sweep, and an account past the cap stays past it.
	//
	// The accepted answers the walk no longer lists are asked by id, and the
	// ids it lists are kept for the next pass through later, as every mark
	// that narrows a read is: see collect.AcceptedAnswers.
	r.family(ctx, "outbound", now, func() ([]sink.Point, error) {
		answers := &collect.AcceptedAnswers{Known: r.State.AcceptedAnswers}
		points, err := collect.Outbound{
			Login: user, Collected: r.collected(), Walk: r.walk(), Moved: r.outboundMoved(now), Warn: r.warnOnce,
			Answers: answers,
		}.Collect(ctx, r.API, now)
		if answers.Settled {
			ids := answers.Now
			r.later("", func() { r.State.AcceptedAnswers = ids })
		}
		return points, err
	})
	// The whole green-squares history of every past year, for one point of
	// GraphQL each, and the year so far as a daily snapshot. Disabled by
	// default; setting `every.families.history` to any duration runs it, the
	// past years are there after the first sweep, and a daily cadence is what
	// keeps this year's row current.
	r.family(ctx, "history", now, func() ([]sink.Point, error) {
		return collect.History{Login: user, Warn: r.warnOnce}.Collect(ctx, r.API, now)
	})
	// The badges on the public profile page, which no API lists. The page
	// is read as an anonymous visitor beside the API, and a page GitHub has
	// redesigned is a *collect.MarkupError: said once, at warning, and the
	// family writes nothing until the parser catches up, because a number
	// read off the wrong element would look exactly like a right one.
	//
	// The progress rows beside the badges compare the tier a count implies
	// with the tier the page shows, and both what the walk could not settle
	// and a page that disagrees are said once per process: each stays true
	// for as long as the count stays, and the row carries it every day.
	//
	// The co-authored count is added to from the state file rather than
	// walked whole every day, and a backfill walks it whole: see
	// collect.CoauthoredTally.
	r.family(ctx, "achievements", now, func() ([]sink.Point, error) {
		a := collect.Achievements{
			Login: user, WebBase: collect.WebBaseFor(r.Cfg.GitHub.BaseURL, r.Cfg.GitHub.WebURL),
			Warn: r.warnOnce, Coauthored: &r.State.Coauthored, Whole: r.Backfill,
		}
		points, err := a.Collect(ctx, r.API, now)
		if collect.IsMarkupError(err) {
			if !r.markupWarned {
				r.Log.Warn("achievements page changed, family writes nothing until the parser is updated", "err", err)
				r.markupWarned = true
			}
			return nil, nil
		}
		for _, d := range collect.Disagreements(points) {
			r.warnOnce("achievement tier disagrees with the profile page, its rule may have changed", "badge", d)
		}
		return points, err
	})
	// The account's own keys: which have never been used, and when the one
	// that signs every commit expires.
	r.family(ctx, "keys", now, func() ([]sink.Point, error) {
		return collect.Keys{Login: user}.Collect(ctx, r.API, now)
	})
}

// perRepoFamilies are the families that run once per repository, in the order
// a sweep works through them.
//
// Three of them collect nothing per repository at all: branches, deployments
// and policyfiles ask about every repository in one batched GraphQL query, the
// way family repo already asks for its detail. They are listed here rather
// than in accountFamilies because they need the repository list and not a
// login, and r.family returns early when targets.user is unset, which is a
// valid configuration: a config that names repositories alone would have left
// all three silently uncollected.
var perRepoFamilies = []string{
	"traffic", "repo", "branches", "stars", "issues", "issueevents", "actions",
	"artifacts", "security", "stats", "discussions", "commits", "activity",
	"analyses", "forks", "planning", "joblogs", "settings", "rulesets", "inventory",
	"deployments", "policyfiles", "deps", "advisories",
}

// PerRepository says whether a family runs once per repository, so that
// every row it writes names one of the repositories the configuration covers.
func PerRepository(family string) bool { return slices.Contains(perRepoFamilies, family) }

// batchOnlyFamilies collect entirely in familyBatch and have no per-repository
// part, so a failed batch is the whole family failing rather than one
// repository of many.
var batchOnlyFamilies = map[string]bool{
	"branches": true, "deployments": true, "policyfiles": true,
}

// repoFamilies runs each due per-repository family over every repository and
// sends what it collected.
func (r *Runner) repoFamilies(ctx context.Context, now time.Time) error {
	for _, family := range perRepoFamilies {
		every, enabled := r.Cfg.Interval(family)
		due := enabled && r.due(family, every, now)
		if !enabled || !r.runs(family) || (!r.prime && (!due || r.backingOff(family, every, now))) || r.held[family] {
			continue
		}
		// A family the interrupted walk finished is not run again. Its rows
		// are in the stores already, and the checkpoint only says so after
		// every one of them reached every sink. Said in the log, because a
		// family with no row of its own in gh_collector_family is read as one
		// that did not run, and in this process it did not.
		if done, already := r.Progress.Done(family); already {
			// Its row as well as the line. The panel's rule is that a family
			// with no row did not run, and this family did: in the process
			// this one resumes, with the counts that process recorded. Saying
			// nothing here makes a resumed backfill read as one that skipped
			// most of what it was asked for.
			r.noteFamily(family, done.Repos, 0, done.Points)
			r.Log.Info("family already written by the walk this resumes",
				"family", family, "repos", done.Repos, "points", done.Points)
			continue
		}
		if !r.awaitBudget(ctx, family) {
			continue
		}
		// Counted before the pass, because a resumed family covers the
		// repositories this pass walks and the ones an earlier process
		// already wrote. Reporting only this pass would tell the panel that a
		// family of thirty-five repositories covered the two that were left.
		written := len(r.repos) - r.reposToCover(family)
		pass, err := r.collectFamily(ctx, family, now)
		r.cacheDirty = true
		if err != nil {
			return err
		}
		// Said once per pass, since a skipped repository writes nothing and
		// asks nothing, and the count is the only trace the query leaves.
		if n := r.unmoved[family]; n > 0 {
			r.Log.Info("nothing moved since the window, repositories left unread", "family", family, "repos", n)
		}
		delivered := r.emit(ctx, family, pass.points)
		// Every row of the pass, which a walk that keeps a checkpoint has
		// already sent a repository at a time. settlePass and unfinished keep
		// reading emit's own answer, which is what they were written against.
		taken := r.taken(family, pass.offered || len(pass.points) > 0, delivered && !pass.refused, now)
		r.settleMarks(taken)
		r.settlePass(family, delivered, now)
		r.noteFamily(family, pass.covered+written, pass.failed, pass.written)
		r.saveCacheSoon()
		if r.unfinished(family, pass, delivered, now) {
			continue
		}
		// Recorded complete only when every repository of this walk is
		// recorded for it, which is asked of the checkpoint rather than
		// counted off this pass. Counting would miss two cases that leave
		// repositories behind without a collector failing: a pass that stops
		// early for want of budget, and a sink that refused one repository's
		// rows. A family recorded complete is a family the resume never opens
		// again, so what it is recorded on has to be the thing itself.
		if pass.failed == 0 && r.everyRepoWritten(family) {
			// Every repository of the walk, not this pass's share: the
			// per-repository records already carry the points, and the count
			// is what the family covered.
			r.checkpointFamily(family, len(r.repos), 0)
		}
		if !taken {
			continue
		}
		r.markRun(family, due, now)
	}
	return nil
}

// settlePass ends what a pass learned that depends on its rows arriving.
func (r *Runner) settlePass(family string, delivered bool, now time.Time) {
	switch family {
	case "actions":
		r.settleExpanded(delivered)
		r.settleHeld("", delivered)
		r.forgetStale(now)
		r.lateRefused = !delivered && r.late != nil
	case "commits":
		r.settleHeads(delivered, now)
	case "security":
		r.settleAlerts("", delivered)
	case "joblogs":
		r.settleLogged(delivered)
	case "forks":
		r.settleGoneForks("", delivered)
	}
}

// unfinished reports whether a pass must be left unmarked, for the next sweep
// to take the family again, and says why.
//
// A family where every repository failed has not run. Marking it would
// hide the outage until its next cadence, which for the slow families
// is half a day.
//
// Counted against the repositories this pass covers rather than against
// every repository there is, because a resumed walk covers only the
// ones the checkpoint does not already hold. Without a checkpoint the
// two are the same number, and settled before the loop rather than by
// it, so a pass that stopped early for want of budget is read as it
// always was: some repositories failed, not all of them.
//
// The actions pass after a stop of the service is read on its own terms: see
// leftBehind.
func (r *Runner) unfinished(family string, pass familyPass, delivered bool, now time.Time) bool {
	if pass.failed > 0 && pass.failed == pass.covered && (pass.written == 0 || !r.actionsCatchUp(family, now)) {
		r.Log.Warn("family failed everywhere, not marking it as run", "family", family, "repos", pass.failed)
		return true
	}
	return r.actionsCatchUp(family, now) && r.leftBehind(pass, delivered, now)
}

// catchUpFor is how long the actions pass after a stop is taken again for what
// it left behind.
const catchUpFor = 24 * time.Hour

// actionsUnfinished is the key of LastRun that says when the first of those
// passes ended.
const actionsUnfinished = "actions/unfinished"

// leftBehind reports whether the actions pass after a stop must be taken again.
//
// It is the only pass that reads back to the last run. Marked, the next is back
// to a window of two hours, and what this one did not get stays out of the
// stores until a backfill: the repositories it had no budget for, the runs of a
// listing that failed, the jobs never asked for behind a failure that ended the
// job listings of a repository, every row when a sink refused them, and, in the
// loop, the jobs it left for the next tick to ask for (see latePass). A run that
// was asked for its jobs and alone refused them is not one of these, since one
// such run was refused for 41 hours: it has its row, or, a failure, whose row
// waits for its listing, is held in held_runs and asked about on its own until
// a pass writes it (collect.Holding.Unwritten). Unmarked, the next pass
// reads back to the same run, past the runs whose jobs this one wrote.
//
// For a day and no longer, so that a sink that refuses every old row, or a
// repository GitHub cannot list, does not hold the family unmarked for ever. The
// day is counted in the state file, because a run started by cron is a process of
// its own each time; a run that comes less often than daily takes it twice. A
// record no newer than the last run is of an earlier stop.
func (r *Runner) leftBehind(pass familyPass, delivered bool, now time.Time) bool {
	jobs := r.late != nil && r.late.capped
	if !pass.short && pass.unread == 0 && pass.unasked == 0 && delivered && (!jobs || !r.serving) {
		if jobs {
			r.Log.Warn("actions: the jobs of some runs since the last pass were left unlisted to keep budget for the other families, "+
				"a backfill of actions lists them", "family", "actions")
		}
		return false
	}
	first, tried := r.State.LastRun[actionsUnfinished]
	if !tried || !first.After(r.State.LastRun["actions"]) {
		first = now
		r.State.LastRun[actionsUnfinished] = now
	}
	what := []any{
		"family", "actions", "short_of_budget", pass.short, "repos_unread", pass.unread,
		"repos_jobs_unasked", pass.unasked, "delivered", delivered, "jobs_left", jobs, "since", first.Format(time.RFC3339),
	}
	if now.Sub(first) >= catchUpFor {
		r.Log.Warn("actions: some runs since the last pass are still not collected after a day, marking it as run, "+
			"a backfill of actions reads them", what...)
		return false
	}
	r.Log.Warn("actions: some runs since the last pass are not collected yet, not marking it as run", what...)
	return true
}

// runs says whether this run collects a family at all: see Only.
func (r *Runner) runs(family string) bool { return r.Only == nil || r.Only[family] }

// kept is what of points a sink is handed: see Keep. The slice given back is
// the one given when nothing is left out, so a run that keeps everything
// copies nothing.
func (r *Runner) kept(sinkName string, points []sink.Point) []sink.Point {
	if r.Keep == nil {
		return points
	}
	keep := r.Keep[sinkName]
	out := make([]sink.Point, 0, len(points))
	for _, p := range points {
		if keep[p.Measurement] {
			out = append(out, p)
		}
	}
	return out
}

// markRun records that a family ran, except in the primed first sweep of the
// loop for a family that was not due.
//
// That sweep runs every family to fill the exporter, and marking the ones it
// ran early would put all of them on one last_run: every restart would form
// again the group takeTurns exists to break up, and the next day would have
// its families take turns again. Taking turns is what makes the exporter lose
// a series, because it drops one not rewritten within a day. Simulated over
// the built-in cadences, marking them left five daily families up to 1h30m
// past a day without a write after each restart, and fifteen hours at
// every.default: 24h. Left where they were, the families keep the turns they
// had, and each is written again at its own time, within its cadence of the
// primed write.
func (r *Runner) markRun(family string, due bool, now time.Time) {
	if r.serving && r.prime && !due {
		return
	}
	r.State.Mark(family, now)
}

// refusedFor is how long a family whose rows a sink keeps refusing is left
// unmarked, the same day the actions pass after a stop is given (see
// leftBehind). After it the pass is taken as delivered whatever that sink says,
// until a pass of the family is delivered whole again.
const refusedFor = 24 * time.Hour

// refusedSince and refusedLast are the suffixes of the two LastRun keys a
// refused family keeps beside its own: when a sink first refused its rows since
// a pass of it was last delivered, and when the last pass a sink refused ran.
// Kept in the state file, as actions/unfinished is, because a run started by
// cron is a process of its own each time and has to back off all the same.
const (
	refusedSince = "/refused"
	refusedLast  = "/retried"
)

// taken reports whether a family's pass counts as delivered, which is what
// lets it be marked as run and its marks move (see later), and keeps the
// record backingOff reads.
//
// Delivered is every sink that was offered rows taking them, and not merely
// some sink taking them, which would let a healthy sink stand for a broken
// one. With InfluxDB and Loki configured, as production is, Loki takes every
// point it is offered and writes only the events, so a commit refused by
// InfluxDB would count as delivered to Loki and the family would be marked
// exactly as before. Any sink that took the rows
// would have made the rule a no-op for every configuration of two sinks. The
// price of the strict rule is what the retries cost the sinks that took the
// rows: one behind the write ledger is not sent them again, since the ledger
// answers per sink and records only what its sink took; one with none, stdout,
// the file, Loki, OTLP, the exporter, and every sink of a -once beside the
// service, which keeps none, is sent the same rows again. What they keep of that
// converges: Loki keeps a line sent twice at the same instant once (see its
// page) and drops what is older than its max_age, the Reducer behind the
// exporter and OTLP counts an item by its identity, and a dump replayed into a
// store keys each row by it. The file and a terminal carry the copy.
//
// What stops one broken sink holding the others back for ever is refusedFor:
// a family refused for a day is marked whatever that sink says, until one pass
// of it is delivered whole, so a store down for good costs each family a day
// of retries and nothing after it, and loses for itself what it lost before
// this, which a backfill reads back as far as GitHub still serves it.
//
// A pass with nothing to deliver says nothing about the sinks, and leaves the
// record as it was.
func (r *Runner) taken(family string, offered, delivered bool, now time.Time) bool {
	switch {
	case !offered:
		return true
	case delivered:
		delete(r.State.LastRun, family+refusedSince)
		delete(r.State.LastRun, family+refusedLast)
		return true
	}
	first, refused := r.State.LastRun[family+refusedSince]
	if !refused {
		first = now
		r.State.LastRun[family+refusedSince] = now
	}
	r.State.LastRun[family+refusedLast] = now
	if now.Sub(first) >= refusedFor {
		r.Log.Warn("a sink has refused this family's rows for a day, marking it as run, "+
			"a backfill of the family reads what GitHub still serves", "family", family, "since", first.Format(time.RFC3339))
		return true
	}
	r.Log.Warn("a sink refused this family's rows, not marking it as run", "family", family, "since", first.Format(time.RFC3339))
	return false
}

// backingOff reports whether a family a sink refused waits before it is taken
// again, although it is due.
//
// Left unmarked, a refused family is due on every tick, and a store down for
// a day would have every slow family read GitHub again every quarter of an
// hour for rows that cannot land: one pass of the daily and twelve hour
// families costs several times the median sweep (see slowCadence). So the
// wait after a refusal is the time since the first refusal, never less than a
// tick and never more than the family's own cadence. At the quarter hour
// tick a twelve hour family refused from 00:00 runs at 00:15, 00:30, 01:00,
// 02:00, 04:00, 08:00 and 16:00, and is marked at the pass a day after the
// first: nine passes where it would have had two, against one every tick
// unmarked. A store back after a restart has its rows within a tick or two,
// no family waits longer than its own cadence, and the fast families, whose
// cadence is the tick, are not slowed at all.
//
// A primed sweep, a card and a backfill run every family whatever this says.
func (r *Runner) backingOff(family string, every time.Duration, now time.Time) bool {
	first, refused := r.State.LastRun[family+refusedSince]
	last := r.State.LastRun[family+refusedLast]
	// Marked since, by a pass with nothing to deliver or by the day being up,
	// the family follows its cadence again.
	if !refused || !last.After(r.State.LastRun[family]) || now.Sub(first) >= refusedFor {
		return false
	}
	tick, _ := r.tick()
	wait := min(max(last.Sub(first), tick), every)
	return now.Sub(last) < wait-r.slack()
}

// reposToCover is how many repositories a family's pass is about to ask, which
// is all of them and, on a resumed walk, all of them but the ones already
// written.
func (r *Runner) reposToCover(family string) int {
	left := 0
	for _, repo := range r.repos {
		if !r.Progress.RepoDone(family, repo.FullName) {
			left++
		}
	}
	return left
}

// everyRepoWritten reports whether the checkpoint holds every repository of
// this walk for a family.
//
// True of a family with no per-repository part at all, and rightly: the loop
// still asks it about each repository, that part answers with nothing to do,
// and nothing to do is done. What such a family collects is in its batch,
// which a resume runs again.
func (r *Runner) everyRepoWritten(family string) bool {
	if !r.Progress.Active() {
		return true
	}
	for _, repo := range r.repos {
		if !r.Progress.RepoDone(family, repo.FullName) {
			return false
		}
	}
	return true
}

// familyPass is what one family's pass over the repositories came to.
//
// points is what the caller still has to send, and it is empty on a walk that
// keeps a checkpoint: such a pass sends each repository's rows itself, because
// the checkpoint it writes beside them is a claim that they have been sent.
// written counts the rows either way, so the family's own row in
// gh_collector_family says the same thing in both.
//
// covered is how many repositories this pass is about to ask about, which on a
// resumed walk is fewer than there are: the ones the checkpoint already holds
// are not among them. It is the denominator "every repository failed" is read
// against, and it is settled before the pass rather than counted by it, so a
// pass cut short for want of budget still reads as some repositories failing
// and not as all of them.
type familyPass struct {
	points  []sink.Point
	written int
	failed  int
	covered int
	// short says the reserve was reached with repositories still to ask.
	short bool
	// unread counts the repositories whose run listing failed, whole or past
	// some page. Only actions has any: see collect.RunsUnreadError.
	unread int
	// unasked counts the ones whose job listings stopped with runs still to
	// ask about: see collect.JobsUnaskedError.
	unasked int
	// offered and refused are, on a walk that keeps a checkpoint, whether it
	// sent any of its rows itself and whether a sink refused some of them.
	offered, refused bool
}

// sent counts one of the walk's own writes.
func (p *familyPass) sent(rows int, delivered bool) {
	p.offered = p.offered || rows > 0
	p.refused = p.refused || !delivered
}

// collectFamily runs one family over every repository and reports what it
// collected along with how many repositories failed.
//
// An error return is a canceled sweep and nothing else: a repository that
// fails is counted and the loop goes on, because one repository with a broken
// feature must not stop the other forty.
func (r *Runner) collectFamily(ctx context.Context, family string, now time.Time) (familyPass, error) {
	pass := familyPass{covered: r.reposToCover(family)}
	r.late = r.newLatePass(family, now)
	// Some families begin with one batched query for every repository at
	// once, which is what turns a REST call per repository into a shared
	// GraphQL point. It is not a per-repository failure if it fails: the
	// loop below still runs.
	batch, batchErr := r.familyBatch(ctx, family, now)
	// Kept whichever way it went. A batched read covers fourteen
	// repositories at a time and the collectors hand back every repository
	// that answered beside the error, so the rows of the batches that
	// succeeded are as true as if none had failed.
	pass.written += len(batch)
	if r.Progress.Active() {
		// Sent here rather than with the rest of the family, so that nothing
		// the first checkpointed repository claims is still waiting in a
		// slice. The batch itself is never checkpointed: it is one query for
		// every repository at once, a resume runs it again, and running it
		// again rewrites the rows it wrote the first time.
		delivered := r.emit(ctx, family, batch, "part", "batch")
		pass.sent(len(batch), delivered)
		// The marks the batch learned go with its own delivery, now: left
		// pending, the first repository of the walk below, which a
		// batch-only family writes nothing for, would apply them as
		// delivered whatever became of the batch.
		r.settleMarks(delivered)
	} else {
		pass.points = append(pass.points, batch...)
	}
	if batchErr != nil {
		r.Log.Error("batched collector failed", "family", family, "err", batchErr)
		r.noteFamilyFailure(family, batchErr)
		pass.failed = batchFailures(batchAnswered(batch, batchErr), r.batched(family))
	}
	for i, repo := range r.repos {
		// A shutdown cancels the sweep. Without this every remaining
		// repository logs its own "context canceled" and the family is
		// then marked as done, which is exactly backwards.
		if ctx.Err() != nil {
			return pass, ctx.Err()
		}
		// Walked by the run this one resumes, and its rows delivered before it
		// was written down. Skipping it is the whole saving, and it costs
		// nothing: the checkpoint is only written after a repository's walk
		// reached the end of its own pagination, so there is no tail of it
		// left behind to lose.
		if r.Progress.RepoDone(family, repo.FullName) {
			continue
		}
		pts, err := r.repoFamily(ctx, family, repo, now)
		// Before the error is looked at, because what a collector gathered
		// before it failed is not made untrue by the call that failed after
		// it. This line is the defect the store showed: measured on the
		// author's own account on 2026-09-16, gh_workflow_run and
		// gh_workflow_job held nothing at all for his five busiest
		// repositories, each because one /repos/<repo>/actions/runs/<id>/jobs
		// call had answered 502 once, and every run and job that repository's
		// actions family had already collected was dropped with it. The
		// client now asks a 500, 502, 503 or 504 once more before handing it
		// back, which is what gets past an answer GitHub failed to finish
		// once; keeping what was collected is right whatever failed, one that
		// failed twice included, which is why this is here as well as the
		// retry.
		// The repository is still counted as failed below: half a
		// repository is not a repository that succeeded, and pass.failed is
		// what decides whether the family is marked as run and what the
		// collector's own rows report. It is also what keeps half a repository
		// out of the checkpoint: kept is not the same as complete, and only
		// what is complete may be skipped by a resume.
		pass.written += len(pts)
		if r.Progress.Active() {
			// Delivered now, and written down only when every sink took it.
			// A sink that refused leaves the repository unrecorded, so the
			// resume walks it again rather than believing a store holds rows
			// it never got.
			//
			// One write per repository rather than one per family is what
			// makes a record mean delivered, and it is not free in a store
			// that writes a file per partition per request. Measured against
			// InfluxDB 3 Core with the same rows written both ways: where the
			// repositories of a family share a timestamp bucket, as
			// gh_traffic's do, 826 rows went from 14 files to 280, twenty
			// times as many; where each repository has buckets of its own, as
			// gh_commit does, 11,800 rows came to the same 11,800 files
			// either way. So the multiplier is the number of snapshots a
			// family spans, applied only to the shared buckets, and the
			// families that take hours are the near-disjoint ones. It is paid
			// only by a backfill carrying a checkpoint; an ordinary sweep
			// gathers the family and writes it once.
			delivered := r.emit(ctx, family, pts, "repo", repo.FullName)
			pass.sent(len(pts), delivered)
			// Before the checkpoint, which saves the state with it.
			r.settleHead(family, repo, err == nil && delivered, now)
			r.settleRepoMarks(repo.FullName, delivered)
			r.settleHeld(repo.FullName, delivered)
			r.settleGoneForks(repo.FullName, delivered)
			if err == nil && delivered {
				r.checkpointRepo(family, repo.FullName, len(pts))
			}
		} else {
			pass.points = append(pass.points, pts...)
		}
		if err != nil {
			if limited, ok := errors.AsType[*ghapi.RateLimitedError](err); ok {
				// Not a failure of this repository: the budget ran out
				// mid-family. Stop here and leave the family unmarked so
				// the next sweep picks it up rather than skipping a day.
				r.Log.Warn("budget spent mid-family", "family", family,
					"at", repo.FullName, "resets", limited.Reset.Format(time.TimeOnly))
				r.noteFamilyFailure(family, err)
				pass.failed, pass.short = pass.covered, true
				return pass, nil
			}
			pass.failed++
			pass.noteLeft(err)
			r.Log.Error("collector failed", "family", family, "repo", repo.FullName, "err", err)
			r.noteRepoFailure(family, repo, err)
			continue
		}
		if !r.awaitBudget(ctx, family) {
			r.Log.Warn("stopping this family here", "family", family, "at", repo.FullName)
			pass.short = i < len(r.repos)-1
			break
		}
	}
	return pass, nil
}

// noteLeft counts a repository of actions that failed with runs unread, or with
// jobs unasked for.
func (p *familyPass) noteLeft(err error) {
	if _, unread := errors.AsType[*collect.RunsUnreadError](err); unread {
		p.unread++
	}
	if _, unasked := errors.AsType[*collect.JobsUnaskedError](err); unasked {
		p.unasked++
	}
}

// batchFailures is what a failed batch counts as: how many repositories it
// took with it, or one when some of them answered.
//
// The two are different questions and they used to be the same answer.
// Where the batch is the whole family, or the part of it these repositories
// were going to get, and no chunk of it answered, every repository it covered
// is lost: repoFamilies reads failed == len(repos) as "this family has not
// run" and leaves it unmarked, which is what stops an outage hiding until the
// family's next cadence, a whole day for two of the three.
//
// A batch that failed and still answered for some repositories is the other
// case, and counting it as every repository was a cost regression this branch
// introduced by itself: the batched collectors now report a chunk they lost
// instead of swallowing it, so a single repository failing its alias batch
// marked all fifty-nine as failed, left the family unmarked, and turned a
// daily family into a quarter-hourly one for as long as that repository stayed
// broken. It counts as one thing that failed, which is what r.family already
// counts an account-wide failure as and for the same reason: nothing in the
// error names a repository, and the family delivered some of what it was asked
// for. The failure is not lost by the family being marked; it is in the log
// and in the family's own row, with the reason that says which kind it was.
func batchFailures(answered bool, covered int) int {
	if answered {
		return 1
	}
	return covered
}

// batchAnswered reports whether the batched part of a family answered for any
// repository at all.
//
// Rows are not the test, and reading them as one was a corner that survived
// the first fix: a collector that legitimately writes nothing for a repository
// with nothing to report produces zero points from chunks that all answered
// perfectly. deployments is the live example, every half hour, on an account
// that has never deployed anything, so its batch yields no rows on every
// sweep and one chunk failing would have left it due on every tick. The
// collectors say how many repositories were in the chunks that answered,
// through collect.PartialError, which is the question this is really asking.
func batchAnswered(points []sink.Point, err error) bool {
	if len(points) > 0 {
		return true
	}
	partial, ok := errors.AsType[*collect.PartialError](err)
	return ok && partial.Asked > 0
}

// finish saves what the sweep learned, unless it was a card-only sweep, which
// has nothing it may claim to have delivered, and says what it spent.
func (r *Runner) finish() {
	// Nothing a card-only sweep collected reached a store, so nothing it
	// learned may tell the next collection that it did. See CardOnly.
	if r.CardOnly {
		r.Log.Debug("card-only sweep, the state file is left as it was")
	} else if err := r.State.Save(); err != nil {
		r.Log.Warn("state not saved", "err", err)
	}
	for name, rate := range r.API.Rates() {
		r.Log.Info("rate budget", "bucket", name, "remaining", rate.Remaining, "limit", rate.Limit)
	}
	for _, s := range r.Sinks {
		if u := sink.Filtered(s); u != nil {
			r.Log.Info("points already written and not sent again",
				"sink", u.Name(), "skipped", u.Dropped())
		}
		if n := r.filtered[s.Name()]; n > 0 {
			r.Log.Info("points the sink did not write", "sink", s.Name(), "filtered", n)
		}
	}
	r.Log.Info("sweep finished")
}

// familyBatch runs the part of a family that asks about every repository in
// one query, or returns nothing for a family that has no such part.
func (r *Runner) familyBatch(ctx context.Context, family string, now time.Time) ([]sink.Point, error) {
	switch family {
	case "repo":
		return collect.RepoDetail{Repos: r.repos}.Collect(ctx, r.API, now)
	case "branches":
		// One row per live branch and how stale its tip is, and one per tag
		// of each repository that is not a fork, fourteen repositories to a
		// query; a backfill pages a repository's tags past its newest
		// hundred.
		return collect.Branches{Repos: r.repos, Walk: r.walk()}.Collect(ctx, r.API, now)
	case "deployments":
		return r.deployments(ctx, now)
	case "policyfiles":
		// No walk: one query reaches the birth of the repository, because
		// what it asks for is the last commit against each path.
		return collect.PolicyFiles{Repos: r.repos}.Collect(ctx, r.API, now)
	case "stars", "forks":
		// For stars the newest hundred of every repository already walked,
		// in one query per ten, and the REST walks below take the rest; for
		// forks GraphQL's list of every repository with forks, which the
		// walks below compare the REST list with.
		return r.audience(ctx, family, now)
	}
	return nil, nil
}

// deployments reads every repository's deployments in batches: the newest
// page of each on a sweep, the whole list of a repository whose deployments
// the stores do not yet hold with their statuses, and back to BackfillSince
// on a backfill.
//
// A list walked to its end is recorded in deployments_read only once every
// sink took its rows (see later), since it claims the stores hold what every
// deployment's statuses say, and a sweep reads only the newest page after it.
// What each repository answered of having deployed at all is kept at once:
// it is GitHub's answer, which a store that refused the rows does not change.
func (r *Runner) deployments(ctx context.Context, now time.Time) ([]sink.Point, error) {
	d := collect.Deployments{
		Repos: r.repos, Walk: r.walk(),
		Bare:  func(full string) bool { return r.undeployed[full] },
		Whole: r.State.DeploymentsDue,
	}
	points, lists, err := d.Walked(ctx, r.API, now)
	r.learnDeployed(lists.Deployed)
	for _, full := range lists.Read {
		r.later(full, func() { r.State.MarkDeployments(full, now) })
	}
	return points, err
}

// learnDeployed keeps, of the repositories collected now, those whose last
// answer said they have never deployed: a repository this pass did not hear
// from keeps what the last one said, and one no longer collected is dropped.
func (r *Runner) learnDeployed(deployed map[string]bool) {
	next := map[string]bool{}
	for _, repo := range r.repos {
		has, answered := deployed[repo.FullName]
		if answered && !has || !answered && r.undeployed[repo.FullName] {
			next[repo.FullName] = true
		}
	}
	r.undeployed = next
}

// servedSites is the reader of the certificates Pages hosts serve for this
// sweep: one for every repository of its pass, so a host is asked once
// whatever the number of sites under it. Each sweep makes a new one as it
// starts, since a certificate is renewed between two passes, and two sweeps
// of a frozen clock, or of a backfill resumed in the same process, share an
// instant and nothing else. Nil, outside a sweep, asks no host.
func (r *Runner) servedSites() *collect.ServedSites {
	return r.served
}

func (r *Runner) repoFamily(ctx context.Context, family string, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	switch family {
	case "traffic":
		return collect.Traffic{}.Collect(ctx, r.API, repo, now)
	case "repo":
		return collect.RepoCore{Walk: r.walk(), Refusals: r.refusalsFor(family)}.Collect(ctx, r.API, repo, now)
	case "stars", "forks":
		// The REST walks: a repository's whole stargazer list the first time
		// it is seen and on every backfill, the batch above reading the
		// newest hundred otherwise, and every fork list, which only REST
		// reads whole. Stars also reads every repository's daily star history
		// here, batched or not, because that is where the dated star counts
		// come from.
		return r.audienceWalk(ctx, family, repo, now)
	case "commits":
		return r.commitHistory(ctx, repo, now)
	case "issues", "issueevents":
		return r.sinceWindow(ctx, family, repo, now)
	case "actions":
		return r.workflowRuns(ctx, repo, now)
	case "artifacts":
		return collect.Artifacts{Walk: r.walk()}.Collect(ctx, r.API, repo, now)
	case "security":
		return r.security(ctx, repo, now)
	case "advisories":
		return collect.Advisories{
			Walk: r.walk(), Refusals: r.refusalsFor(family), Details: r.Cfg.Advisories.UnpublishedDetails,
		}.Collect(ctx, r.API, repo, now)
	case "stats":
		// The contributors list rides here: it moves only with a commit on
		// the default branch, as the weekly commits beside it do, and it
		// answered a free 304 until it moved (measured on 2026-12-14).
		return collect.RepoActivity{
			Login: r.Cfg.Targets.User, Walk: r.walk(), Refusals: r.refusalsFor(family),
		}.Collect(ctx, r.API, repo, now)
	case "discussions":
		return r.discussionPoints(ctx, repo, now)
	case "activity":
		return collect.RepoActivityLog{Walk: r.walk()}.Collect(ctx, r.API, repo, now)
	case "analyses":
		return collect.Analyses{Walk: r.walk(), Refusals: r.refusalsFor(family)}.Collect(ctx, r.API, repo, now)
	case "planning":
		return collect.Planning{}.Collect(ctx, r.API, repo, now)
	case "deps":
		return r.dependencies(ctx, repo, now)
	case "inventory":
		// Five core requests a repository a day: what a workflow's own token
		// may do, both secret stores, the environments, and whether GitHub's
		// default code scanning is set up; then one more per environment, for
		// its secrets, and one for the Pages site of a repository that has
		// one. The environments and the site answer a free 304 until they
		// move.
		//
		// And a TLS handshake with the host of each Pages site, once a pass
		// whatever the number of sites it serves, for the certificate its
		// visitors get: no request to the API and none after the handshake.
		return collect.RepoInventory{Refusals: r.refusalsFor(family), Served: r.servedSites()}.Collect(ctx, r.API, repo, now)
	case "settings":
		return r.settings().Collect(ctx, r.API, repo, now)
	case "rulesets":
		// The newest page of every ruleset's changelog on a sweep, which is
		// every version any ruleset measured has; the walk only matters to a
		// backfill of a ruleset edited more than a hundred times. Then the
		// pushes those rules, and classic branch protection, did not simply
		// let through, which GitHub keeps for a month. Then the Actions
		// policies, the rulesets the ruleset listing refuses, as gh_ruleset
		// rows of target actions. A failure of any keeps what the others read.
		versions, err := collect.RulesetHistory{Walk: r.walk()}.Collect(ctx, r.API, repo, now)
		suites, suitesErr := collect.RuleSuites{Walk: r.walk(), Refusals: r.refusalsFor(family)}.Collect(ctx, r.API, repo, now)
		policies, policiesErr := collect.ActionsRules{Refusals: r.refusalsFor(family)}.Collect(ctx, r.API, repo, now)
		return slices.Concat(versions, suites, policies), errors.Join(err, suitesErr, policiesErr)
	case "joblogs":
		return r.jobLogs(now).Collect(ctx, r.API, repo, now)
	}
	return nil, nil
}

// sinceWindow runs one of the two families that read the issues and pull
// requests that moved since a window of their own, and nothing for a
// repository the movement query says none moved in since it: see stayedPut.
// commitHistory is the third that asks it.
func (r *Runner) sinceWindow(ctx context.Context, family string, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	var (
		since time.Time
		read  interface {
			Collect(context.Context, *ghapi.Client, collect.Repo, time.Time) ([]sink.Point, error)
		}
		open *collect.Pulls
	)
	switch family {
	case "issues":
		pulls := r.pulls(repo, now)
		since, read = pulls.Walk.Since, pulls
		if r.dayReadDue(family, repo, now) {
			every := r.openPulls(repo)
			open = &every
		}
	default:
		events := r.issueEvents(now)
		since, read = events.From(now), events
	}
	var (
		points  []sink.Point
		openErr error
	)
	if open != nil {
		// Never skipped: an open item nobody touched is exactly what the
		// movement query says has not moved. A failure here does not stop
		// the read of what moved, which has a window of its own to keep.
		points, openErr = open.Collect(ctx, r.API, repo, now)
	}
	if r.stayedPut(ctx, family, repo, since) {
		r.dayReadDone(family, repo, open != nil && openErr == nil, now)
		return points, openErr
	}
	moved, err := read.Collect(ctx, r.API, repo, now)
	r.dayReadDone(family, repo, open != nil && openErr == nil && err == nil, now)
	// An open item that moved in the window is in both reads, and a batch
	// carries each row once.
	return sink.Distinct(append(points, moved...)), errors.Join(openErr, err)
}

// dayReadDone records that the day's read of family reached repo, when it
// did, both of its reads answering. Recorded per repository and at once,
// rather than for the family once every repository has answered, which is
// what 2.6.4 did: one repository that kept failing made every sweep take the
// day's read of every repository again, each reaching back to the last day
// all of them answered, and a backfill, which takes no read of the open
// items, or a pass stopped for want of budget recorded it for repositories
// it never read that way.
//
// Recorded once its rows are delivered: see later.
func (r *Runner) dayReadDone(family string, repo collect.Repo, done bool, now time.Time) {
	if done {
		r.later(repo.FullName, func() { r.State.MarkFull(dayReadKey(family, repo), now) })
	}
}

// pulls is the pull request collector for this run's read of what moved.
//
// A backfill walks every page. A sweep reads what was updated since the sweep
// before it, twice the cadence back the way actions and commits do so a late
// sweep still overlaps, and further when the family last ran earlier than
// that, walking pages until the updatedAt ordering is past that mark. A close,
// a merge, a review or a comment moves updatedAt and is seen by the sweep that
// follows it. An open item nobody touches keeps its updatedAt, so this read
// never reaches it again, and nothing else would rewrite its seconds_open and
// mergeable or write its row of the day: that is what openPulls reads, once a
// day, beside this.
//
// The first sweep of each UTC day reaches back further, to a cadence before
// the day's read before it, and a month on a state file that has none, as the
// first sweep of actions does. The family is marked run when one repository
// failed and the others answered, so its window moves on: two failed sweeps
// in a row on one repository leave what moved between them unread, and this
// is what reads it, a day later at most. The newest fifty of every state did
// that before 2.6.5, and missed it on a day more than fifty had moved.
//
// GitHub charges the query for the page asked for, not for what it returns:
// measured on 2026-09-11, fifty costs eight points on a repository with no
// pull requests at all, and nine asked with dryRun on 2026-09-30, since the
// query has grown. So the page is sized from the last lifetime totals where
// they are known.
func (r *Runner) pulls(repo collect.Repo, now time.Time) collect.Pulls {
	if r.Backfill {
		// Fifty, not the hundred this used to ask for. A pull request now
		// carries its review threads as well as its reviews and its
		// timeline, and measured on 2026-09-10 a hundred of them is an
		// HTML 502 from the gateway after ten seconds, three attempts out
		// of three. Pulls halves and retries on the same cursor, so the
		// hundred still completed, at one wasted ten second round trip
		// per page of every busy repository.
		return r.withStatus(collect.Pulls{First: 50, Walk: r.walk()})
	}
	// Ten at a time, because ten is what a repository touches in two hours
	// and costs two points against the eight of fifty; the walk goes on to
	// the next page whenever more than ten were, so a mass relabel is a
	// longer walk rather than a lost row. The day's read covers a day and
	// asks for twenty-five: fifty of jmrplens/phonometry's pull requests met
	// the gateway's ten seconds on every day from 2026-09-19 to 29, and
	// twenty-five answered in 3.2 to 9.5 s on eleven of those days and met it
	// once, on the 19th, at 10.6 s, answering when halved to twelve.
	size := 50
	if counts, known := r.counts[repo.FullName]; known {
		size = collect.PageFor(counts.Most())
	}
	first := min(size, 10)
	every, _ := r.Cfg.Interval("issues")
	since := now.Add(-2 * every)
	if last, ran := r.State.LastRun["issues"]; ran && last.Before(since) {
		since = last.Add(-every)
	}
	if r.dayReadDue("issues", repo, now) {
		var from time.Time
		from, first = r.dayReadFrom(repo, now, every), min(size, 25)
		if _, recorded := r.lastDayRead(repo); !recorded {
			// Nothing on record: a new state file, which is what every run
			// of the Action starts from, or a repository never read before.
			// A first page of fifty keeps what 2.6.4 wrote there, the newest
			// fifty of each kind whatever their age, beside the month.
			first = size
		}
		if from.Before(since) {
			since = from
		}
	}
	return r.withStatus(collect.Pulls{First: first, Walk: collect.Walk{Pages: -1, Since: since}})
}

// withStatus hands a read of issues what this process knows of the server's
// issue statuses, and the means to learn it.
func (r *Runner) withStatus(p collect.Pulls) collect.Pulls {
	p.NoStatus = r.issueStatusRefused
	p.StatusRefused = func() {
		if !r.issueStatusRefused {
			r.Log.Info("this server has no issue statuses: issues are read without them and written with status (unavailable)")
		}
		r.issueStatusRefused = true
	}
	return p
}

// lastDayRead is when the day's read of issues last reached repo: its own
// record, or, in a state file 2.6.4 wrote, the family's, which it recorded
// once every repository had answered.
func (r *Runner) lastDayRead(repo collect.Repo) (time.Time, bool) {
	if last, ok := r.State.LastFull[dayReadKey("issues", repo)]; ok {
		return last, true
	}
	last, ok := r.State.LastFull["issues"]
	return last, ok
}

// dayReadFrom is how far back the day's read of what moved reaches for repo:
// a cadence before the day's read before it, and a month when there is none
// on record or the family's record 2.6.4 left is older than that, which a
// repository added since would otherwise inherit.
func (r *Runner) dayReadFrom(repo collect.Repo, now time.Time, every time.Duration) time.Time {
	month := now.AddDate(0, -1, 0)
	if last, ok := r.State.LastFull[dayReadKey("issues", repo)]; ok {
		return last.Add(-every)
	}
	if last, ok := r.State.LastFull["issues"]; ok && last.Add(-every).After(month) {
		return last.Add(-every)
	}
	return month
}

// openPulls is the day's read of every open pull request and issue of a
// repository, beside the read of what moved: see collect.Pulls.Open. It walks
// every page, sized from the open counts the totals family last read and never
// more than twenty-five a page, the day's page of what moved, which is also
// what it asks for until it has read any: two pages of twenty-five cost 8
// points where one of fifty costs 9, and fifty open pull requests are what
// meets the gateway's ten seconds.
// Until 2.6.5 this was the newest fifty of
// every state instead, which missed an open item once fifty others had moved
// after it, and read half of that on a day the gateway gave up on fifty, as it
// did on jmrplens/phonometry every day from 2026-09-19, where the 10 open pull
// requests fit a page of ten.
func (r *Runner) openPulls(repo collect.Repo) collect.Pulls {
	first := 25
	if counts, known := r.counts[repo.FullName]; known {
		first = min(collect.PageFor(counts.MostOpen()), first)
	}
	return r.withStatus(collect.Pulls{First: first, Open: true, Walk: collect.Walk{Pages: -1}})
}

// outboundMoved is how far back a sweep's closed outbound searches read: a
// cadence before the outbound sweep before this one, the margin the pull
// request walk above keeps too, and two cadences when there is no record of
// one. A closed item moves to the top of its search when it closes, so reading
// back to there catches every item closed since, however long the collector
// was down and however many other items moved in between; a page count alone
// lost the one that a hundred later updates pushed onto the second page. A
// backfill's Walk carries its own bound, so it gets none.
func (r *Runner) outboundMoved(now time.Time) time.Time {
	if r.Backfill {
		return time.Time{}
	}
	every, _ := r.Cfg.Interval("outbound")
	since := now.Add(-2 * every)
	if last, ran := r.State.LastRun["outbound"]; ran && last.Before(since) {
		since = last.Add(-every)
	}
	return since
}

// discussionPoints collects the discussions of a repository whose forum is
// on, and nothing from one whose forum is off. The query costs the same
// whether or not there is a forum to page, and the listing already said there
// is none; a forum switched on is seen the next time the list is rebuilt,
// within the hour.
func (r *Runner) discussionPoints(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	if !repo.HasDiscussions {
		return nil, nil
	}
	return r.discussions().Collect(ctx, r.API, repo, now)
}

// discussions is the discussions collector for this run: the ten most recently
// updated threads on a sweep, at a cost of two points instead of eleven, and
// fifty on a backfill, with the walk. Both read twenty comments and twenty
// replies per thread, the page this asked for before the round: comments come
// oldest first, so ten of them would not be the ten newest but the ten
// oldest, and a thread past its tenth comment would stop being recorded.
func (r *Runner) discussions() collect.Discussions {
	d := collect.Discussions{Login: r.Cfg.Targets.User, Comments: 20, Replies: 20}
	if r.Backfill {
		d.First, d.Walk = 50, r.walk()
		return d
	}
	d.First = 10
	return d
}

// dayReadKey is where last_full records the day's read of family for one
// repository.
func dayReadKey(family string, repo collect.Repo) string {
	return family + "/" + repo.FullName
}

// dayReadDue reports whether this sweep takes the day's read of family for
// repo: every open item, and what moved since the day's read before it. Only
// issues has one, and a backfill takes none. The day's listing of the runs
// waiting for approval is recorded beside it, under "actions/<full_name>",
// and decided by seedDue.
//
// Due once per UTC day, not once every twenty-four hours. An open pull
// request nobody touches is stamped at the start of the UTC day and this read
// is the only one that rewrites it, so the day that matters is the one the
// row is stamped at. Twenty-four hours after the last read is not that: an
// hourly family slips a tick now and then and the read drifts later with it,
// and the day it drifted across midnight would hold no row at all for any
// untouched open pull request.
//
// The first sweep of the day, and not a later one per repository. Spreading
// the read over the day, each repository at the first sweep after hour
// hash(full_name) mod 24, would take its points out of the first hour, and it
// keeps a day the service starts after a repository's hour, whose first sweep
// is already past it. It does not keep a day the family stops running before
// that hour. As it is, any sweep of the day takes the read, the first and, for
// a repository it failed on, each one after it; spread, only the sweeps after
// the hour could. Such a day loses the row of every untouched open pull
// request of each repository whose hour had not come, and nothing can write it
// later, because a read stamps the day it happens on. The production service
// was stopped from 14:11Z on 2026-09-17 to 22:46Z, and had it come back after
// midnight, every repository whose hour fell in that gap would have no row for
// the day; and every.groups.work: 6h has no issues sweep after its last of the
// day, at the same hour every day, so a repository whose hour fell after it
// would never be read whole.
func (r *Runner) dayReadDue(family string, repo collect.Repo, now time.Time) bool {
	if family != "issues" || r.Backfill {
		return false
	}
	last, ok := r.State.LastFull[dayReadKey(family, repo)]
	return !ok || !sameUTCDay(last, now)
}

// sameUTCDay reports whether a and b fall on the same UTC calendar day.
func sameUTCDay(a, b time.Time) bool {
	return a.UTC().Truncate(24 * time.Hour).Equal(b.UTC().Truncate(24 * time.Hour))
}

// noteCounts remembers the lifetime totals the totals family just collected,
// which is what sizes the pull request page for every repository.
func (r *Runner) noteCounts(points []sink.Point) {
	if r.counts == nil {
		r.counts = map[string]collect.ItemCounts{}
	}
	collect.ReadItemCounts(points, r.counts)
}

// actions is the workflow run collector for this run.
//
// A sweep reads twice the cadence, so a sweep that was late still overlaps the
// previous one, but never less than two hours. The exporter only holds what
// the last sweep collected, and a thirty minute window on a quiet account is
// usually empty, which left the continuous integration panels reading nothing
// between builds. InfluxDB is unaffected either way: it keeps the history.
//
// The very first sweep reaches back a month instead: otherwise a fresh install
// charts a workflow history that starts fifteen minutes ago. It asks for pages
// of a hundred, as a backfill does; every later sweep asks for thirty, which
// is a third of the bytes for the same runs, since the window it covers is
// two hours and the walk pages on when thirty is not enough. A quiet
// repository stops at the first page, whose oldest run is already past the
// window.
//
// The window is what ends the walk, and passRuns only its ceiling. Up to 2.9.0
// an ordinary sweep stopped at seven pages of thirty wherever they ended, and a
// burst longer than that lost its oldest runs for good, since the next sweep
// starts at the newest again: on 2026-11-14 235 runs of
// jmrplens/gitlab-mcp-server finished between 14:40 and 14:49, and the sweep of
// 14:56 read the newest 210 of the listing, and of the 28 runs behind them that
// had finished inside its window 26 have no row in any store. Read to the
// window, that sweep reads eight pages, and each sweep of the two hours after
// it about one more than it did.
//
// A sweep whose last run is older than that window, after a stop, a token that
// expired or a budget spent for hours, reaches back to a cadence before that
// run, as issues and issueevents do, and never past the first sweep's month.
// It asks for the first sweep's pages of a hundred: over the ten days to
// 2026-12-02 the busiest repository of the account had 294 runs in eight hours
// and 479 in a day. Past the newest thirty, which an ordinary sweep shows
// however old they are, it keeps only the runs that finished since. It lists
// the jobs of up to lateJobRuns runs a repository rather than twenty, as far as
// latePass lets it: the runs past the cap are behind the window of the sweep
// after it, which is two hours again, so what this pass leaves nobody lists. A
// cron that runs once every few hours with its state file kept takes this pass
// each time.
//
// A backfill lists the jobs of every run, whatever this process remembers;
// a sweep skips the runs whose jobs this process already wrote, which after
// the first sweep is nearly all of them. The memory starts empty with the
// process, or with what CacheFile kept of the process before it, and is
// never reset: the first sweep runs this once per repository before the
// family is marked, and a reset here would keep only the last repository's
// runs.
func (r *Runner) actions(now time.Time) collect.Actions {
	if r.Backfill {
		// Every run's jobs, however many requests that is. A backfill
		// was asked to take as long as it takes. GitHub serves the jobs
		// for as long as it holds the run, but not their steps: measured
		// on 2026-09-24, a run 278 days old still listed every job with
		// its times and runner, and every run created before 12 April,
		// about five and a half months back, listed them with no steps.
		//
		// backfill.jobs: false reads the runs alone, a hundred a request,
		// and the job listing of each failure the cache file does not
		// remember the answer of, writing none of its jobs: only the
		// listing says which failed runs ran nothing, and without it each
		// would be written back as a failure, which Elasticsearch, replacing
		// the document whole, would keep (see collect's jobsOf).
		return collect.Actions{
			Since: r.BackfillSince, Jobs: r.Cfg.Backfill.ListsJobs(), MaxJobRuns: 0, Walk: r.walk(),
			Jobless: r.joblessMemory(),
		}
	}
	every, since := r.actionsWindow(now)
	perPage, jobRuns, older := 30, 20, 0
	month := now.AddDate(0, 0, -30)
	switch last, ran := r.State.LastRun["actions"]; {
	case !ran:
		since, perPage = month, 100
	case r.actionsCatchUp("actions", now):
		since, perPage, older = last.Add(-every), 100, 30
		jobRuns = r.late.jobRuns()
		if since.Before(month) {
			since = month
		}
	}
	if r.expanded == nil {
		r.expanded = map[collect.RunKey]time.Time{}
	}
	return collect.Actions{
		Since: since, Jobs: true, MaxJobRuns: jobRuns, Expanded: r.expanded, Jobless: r.joblessMemory(),
		PerPage: perPage, Older: older, Walk: collect.Walk{Pages: (passRuns + perPage - 1) / perPage},
		Refusals: r.refusalsFor("actions"),
	}
}

// joblessMemory is jobless, made on first use, for a collector to read and
// add to.
func (r *Runner) joblessMemory() map[collect.RunKey]bool {
	if r.jobless == nil {
		r.jobless = map[collect.RunKey]bool{}
	}
	return r.jobless
}

// passRuns is the most runs of one repository a pass other than a backfill
// lists, whatever its window: thirty four pages of thirty, or ten of a hundred.
// More than three times the most the production store holds of one
// repository in two hours, 307 of jmrplens/arcane-mcp on 2026-11-10 from
// 22:00, a count that runs which finished in one second, stored as one row,
// keep below what GitHub listed. A walk it ends inside the window is said,
// since what lies past it waits for a backfill.
const passRuns = 1000

// workflowRuns reads the runs of one repository, and counts what it listed the
// jobs of against the pass.
func (r *Runner) workflowRuns(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	actions, before := r.actions(now), len(r.expanded)
	actions.Cut = func(listed int) {
		r.Log.Warn("actions: more runs since the window than a pass lists, the older ones are left without a row, "+
			"a backfill of actions reads them", "repo", repo.FullName, "runs", listed, "since", actions.Since.Format(time.RFC3339))
	}
	holding := &collect.Holding{}
	actions.Held, actions.Seed, actions.Holding = r.heldRuns(repo), r.seedDue(repo, now), holding
	points, err := actions.Collect(ctx, r.API, repo, now)
	r.late.listed(actions.MaxJobRuns, len(r.expanded)-before)
	r.keepHolding(repo, holding, now)
	return points, err
}

// actionsWindow is the cadence of actions and the start of an ordinary pass.
func (r *Runner) actionsWindow(now time.Time) (every time.Duration, since time.Time) {
	every, _ = r.Cfg.Interval("actions")
	return every, now.Add(-max(2*every, 2*time.Hour))
}

// actionsCatchUp reports whether this pass of family is the one of actions
// that reads back past its window to its last run. A card-only run never takes
// it: it saves no state, so each would take it again, and the runs it would
// read back to reach no store.
func (r *Runner) actionsCatchUp(family string, now time.Time) bool {
	last, ran := r.State.LastRun[family]
	_, since := r.actionsWindow(now)
	return family == "actions" && !r.Backfill && !r.CardOnly && ran && last.Before(since)
}

// lateJobRuns is how many runs of one repository the first actions pass after
// a stop lists the jobs of, one request each. Three hundred covers eight hours
// of the busiest repository measured, 294 runs. Not every run: at the 670 a day
// this account has, ten days off would be near seven thousand listings, and an
// hour's budget is five thousand.
const lateJobRuns = 300

// latePass bounds the job listings of one actions pass after a stop over the
// whole account: half of the core budget above the reserve when it began.
//
// Without it twenty repositories with three hundred new runs each were six
// thousand requests. The pass ended at the reserve with the last repositories
// unread and nothing left for the families after it, and a -once on a schedule,
// which meets as many new runs each time, ended there every time: over five
// simulated weeks the same five of twenty repositories never got a row and the
// next family never ran. Bounded, every repository still lists the twenty an
// ordinary sweep does, so every run gets its row.
//
// What it leaves, the loop takes up on its next tick, where the runs already
// listed cost nothing, until a pass meets no bound or a day has passed: see
// leftBehind. A -once has no next tick, so it marks the family and those jobs
// wait for a backfill.
//
// The first of them lists as much as that whatever the pass before the stop met,
// so that one sink that always refuses does not keep the jobs from the sinks
// that take them. A pass whose rows a sink refused forgets its jobs (see
// settleExpanded), so the ones after it start with nothing above the twenty
// until the sinks take their rows: a store that is down for hours would have had
// half of what was left of the budget listed again every tick.
type latePass struct {
	left   int
	capped bool
}

// newLatePass opens one, for the pass of actions after a stop. Nil in any other
// pass, and where the core bucket has no limit to keep half of.
func (r *Runner) newLatePass(family string, now time.Time) *latePass {
	rate, seen := r.API.RateFor("core")
	if !seen || rate.Limit == 0 || !r.actionsCatchUp(family, now) {
		return nil
	}
	if r.lateRefused {
		return &latePass{}
	}
	return &latePass{left: (rate.Remaining - r.reserveFor(rate)) / 2}
}

// jobRuns is how many runs the next repository may list the jobs of.
func (p *latePass) jobRuns() int {
	if p == nil {
		return lateJobRuns
	}
	return min(lateJobRuns, max(20, p.left))
}

// listed takes what a repository listed, which met the bound when it used all
// it was allowed and was allowed less than lateJobRuns.
func (p *latePass) listed(allowed, runs int) {
	if p == nil {
		return
	}
	p.left -= runs
	p.capped = p.capped || (allowed < lateJobRuns && runs >= allowed)
}

// accountID is the account's GraphQL node id, which a fork's commit history
// is filtered by, asked once a process. Empty without a targets.user, which
// leaves a fork's history unfiltered: there is no account to attribute it to.
func (r *Runner) accountID(ctx context.Context) (string, error) {
	user := r.Cfg.Targets.User
	if user == "" || r.accountNodeID != "" {
		return r.accountNodeID, nil
	}
	var res struct {
		User *struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := r.API.GraphQL(ctx, accountIDQuery, map[string]any{"login": user}, &res); err != nil {
		return "", fmt.Errorf("account id: %w", err)
	}
	if res.User == nil || res.User.ID == "" {
		return "", fmt.Errorf("account id: no user %q", user)
	}
	r.accountNodeID = res.User.ID
	return r.accountNodeID, nil
}

// accountIDQuery asks for the account's node id and nothing else.
const accountIDQuery = `query($login: String!) { user(login: $login) { id } }`

// commits is the commit collector for this run.
func (r *Runner) commits(now time.Time) collect.Commits {
	if r.Backfill {
		// The whole history, walked page by page. This is the one family
		// where a backfill is qualitatively different rather than just
		// wider: without it the lines-changed series starts at install.
		return collect.Commits{Since: r.BackfillSince, Walk: r.walk()}
	}
	// Twice the cadence so a late sweep still overlaps, further back when the
	// family last ran earlier than that, as issues and issueevents do, and a
	// month on the first run so a fresh install does not chart a history that
	// starts an hour ago.
	every, _ := r.Cfg.Interval("commits")
	since := now.Add(-2 * every)
	switch last, ran := r.State.LastRun["commits"]; {
	case !ran:
		since = pushReach(now)
	case last.Before(since):
		since = last.Add(-every)
	}
	return collect.Commits{Since: since}
}

// pushReach is how far back the commits of a push are read: thirty days,
// collect.PushReach, which says why.
func pushReach(now time.Time) time.Time { return collect.PushReach(now) }

// commitHistory reads the commits of one repository, and nothing for one the
// movement query says has none this pass has to read.
//
// Whether there is a push to read is decided by the id of the head and not by
// its date. Up to 2.8.0 a sweep read the commits made in the last two hours and
// skipped a repository whose head was older, and a commit pushed more than two
// hours after it was made fell between every two sweeps: on 2026-12-02
// production held 27 of the 227 commits GitHub listed for one repository
// since 2026-11-22. So the state file keeps the head each repository was last
// read up to, and:
//
//   - While the head is the recorded one, the pass is what it was: the window
//     of two cadences, one page, and nothing when the head is older than it.
//     Every commit is stored by then. What the read brings up to date is the
//     checks of the newest, which finish after the commit does. A head that
//     took the place of another in the last two cadences opens the window at
//     its own date, so the checks of a commit pushed late are not left as
//     pending as the push found them.
//   - When it is another, or none is recorded, every page back to pushReach is
//     read. A force push is a head that changed, and needs no case of its own.
//     It costs a point and about four seconds per fifty commits, so a push to
//     a repository with two thousand commits in the month is forty points. The
//     walk cannot stop at the recorded head: the history is in date order, and
//     a commit pushed late sits behind it.
//   - When the window reaches further back than that, after a stop longer than
//     a month, the read does too.
//
// The gate is put to whichever bound was chosen, so it is still the condition
// that empties the read. A head that changed and is older than pushReach is
// therefore recorded without a request: there is nothing there to read.
//
// No head on record is every repository on the first sweep after upgrading to
// 2.8.1, a repository seen for the first time, and every run on a new state
// file, the Action's among them. It is read even when the movement query said
// nothing about it, since there is no head to compare either way. On the
// upgrade it is also what fills the last month of the hole the two hour window
// left; what is older needs one backfill of commits. With a head on record and
// no answer, the pass is the ordinary one and the head stays as it was, so the
// sweep that gets an answer reads the push.
//
// The walk reads far more than it writes: see undelivered. A backfill's window
// is all it reads, so it writes all of it.
func (r *Runner) commitHistory(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	commits, head := r.commits(now), ""
	window := commits.Since
	if r.headUnread(ctx, repo, now) {
		commits.Head = &head
		if reach := pushReach(now); !r.Backfill && reach.Before(commits.Since) {
			commits.Since = reach
		}
		commits.Walk.Pages = -1
	} else if from, recent := r.recentHead(repo, now); recent && from.Before(commits.Since) {
		commits.Since = from
	}
	if r.stayedPut(ctx, "commits", repo, commits.Since) {
		r.noteHead(repo, ReadHead{OID: r.moved[repo.FullName].OID})
		return nil, nil
	}
	if repo.Fork {
		id, err := r.accountID(ctx)
		if err != nil {
			return nil, err
		}
		commits.Author = id
	}
	points, err := commits.Collect(ctx, r.API, repo, now)
	// A page that moved under the walk can carry a commit twice, and a batch
	// carries each row once.
	points = sink.Distinct(points)
	r.noteHead(repo, ReadHead{OID: head, Commits: commitIDs(points, pushReach(now))})
	return r.undelivered(points, repo, window, now), err
}

// commitIDs is the sha tag of every commit made since since and the day it was
// made, as ReadHead keeps them.
func commitIDs(points []sink.Point, since time.Time) string {
	var ids []string
	for i := range points {
		if p := &points[i]; p.Measurement == "gh_commit" && !p.Time.Before(since) {
			ids = append(ids, p.Tags["sha"]+"@"+p.Time.UTC().Format(time.DateOnly))
		}
	}
	return strings.Join(ids, " ")
}

// undelivered is what a pass writes of the commits it read, each with its
// checks. What is inside the pass's own window goes out whatever is known of
// it, as it always did, for the checks that finished since. Of what is older:
//
//   - A commit no pass delivered, which is what a push brought, goes out.
//   - One an earlier pass delivered is left out: see ReadHead.Commits. Unless
//     it is no older than the head a push brought within the last two cadences,
//     whose checks are still being read again. It goes out then as history the
//     exporter has already counted.
//   - With no head on record there is nothing to tell a push from the month
//     before it, so all of it goes out and none of it counts as new. A first
//     sweep's window is the month itself.
func (r *Runner) undelivered(points []sink.Point, repo collect.Repo, window, now time.Time) []sink.Point {
	recorded, known := r.State.CommitHead[repo.FullName]
	delivered := map[string]bool{}
	for entry := range strings.FieldsSeq(recorded.Commits) {
		sha, _, _ := strings.Cut(entry, "@")
		delivered[sha] = true
	}
	reread := window
	if at, read := commitDate(points, recorded.OID); read && r.recentPush(repo, now) && at.Before(window) {
		reread = at
	}
	left, past := map[string]bool{}, map[string]bool{}
	out := make([]sink.Point, 0, len(points))
	for _, p := range points {
		sha := p.Tags["sha"]
		// A check follows its commit, and goes with it whatever its own date.
		if p.Measurement == "gh_commit" && p.Time.Before(window) {
			left[sha] = delivered[sha] && p.Time.Before(reread)
			past[sha] = !known || delivered[sha]
		}
		if left[sha] {
			continue
		}
		p.Past = past[sha]
		out = append(out, p)
	}
	return out
}

// commitDate is when the commit of this id was made, when points hold it.
func commitDate(points []sink.Point, oid string) (time.Time, bool) {
	for i := range points {
		p := &points[i]
		if p.Measurement == "gh_commit" && strings.HasPrefix(oid, p.Tags["sha"]) && oid != "" {
			return p.Time, true
		}
	}
	return time.Time{}, false
}

// headUnread reports whether this pass reads a repository's commits as far
// back as a head it has not read needs, and so may record the head it finds:
// when the head is not the one on record, or none is. Every backfill does but
// one bounded inside the span a push is read back to, which reads less than a
// sweep would and says nothing about the push.
func (r *Runner) headUnread(ctx context.Context, repo collect.Repo, now time.Time) bool {
	if r.Backfill {
		return !r.BackfillSince.After(pushReach(now))
	}
	if r.CardOnly {
		// No card draws a commit and no card-only run saves a head, so each
		// would read the month of every repository for nobody.
		return false
	}
	moved, answered := r.movements(ctx)[repo.FullName]
	recorded, known := r.State.CommitHead[repo.FullName]
	return !known || (answered && moved.OID != recorded.OID)
}

// recentHead is the date of the head on record when the push that brought it
// was read in the last two cadences, so that its checks, still running then,
// are read again. Never from before pushReach, where a head is recorded
// without its commits having been read. A backfill has asked no movement
// query, so it has none.
func (r *Runner) recentHead(repo collect.Repo, now time.Time) (time.Time, bool) {
	moved, answered := r.moved[repo.FullName]
	if !answered || !r.recentPush(repo, now) {
		return time.Time{}, false
	}
	return moved.Head, !moved.Head.Before(pushReach(now))
}

// recentPush reports whether the head on record took the place of another in
// the last two cadences.
func (r *Runner) recentPush(repo collect.Repo, now time.Time) bool {
	every, _ := r.Cfg.Interval("commits")
	return now.Sub(r.State.CommitHead[repo.FullName].Pushed) <= 2*every+r.slack()
}

// noteHead remembers a head whose commits were read to the end, until the
// rows are delivered.
func (r *Runner) noteHead(repo collect.Repo, head ReadHead) {
	if head.OID == "" {
		return
	}
	if r.headsRead == nil {
		r.headsRead = map[string]ReadHead{}
	}
	r.headsRead[repo.FullName] = head
}

// security reads the alerts with the open Dependabot alerts the state file
// keeps for the repository, and holds what the read leaves until its rows are
// delivered: see collect.AlertMemory.
func (r *Runner) security(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	open := &collect.AlertMemory{Alerts: r.State.OpenAlerts[repo.FullName]}
	points, err := collect.Security{Walk: r.walk(), Refusals: r.refusalsFor("security"), Open: open}.
		Collect(ctx, r.API, repo, now)
	if open.Settled {
		if r.alertsRead == nil {
			r.alertsRead = map[string][]collect.DependabotAlert{}
		}
		r.alertsRead[repo.FullName] = open.Alerts
	}
	return points, err
}

// settleAlerts moves the open alerts the security pass left into the state
// file, for one repository or, with full empty, for all of them.
//
// When every sink took the rows, what the pass left is the memory. When one
// did not, nothing may be forgotten, since the row that closed an alert did
// not arrive everywhere, but what the pass found open is added all the same:
// a sink that did take an alert's open row keeps it open for ever if GitHub
// withdraws it before a pass delivers, and only the memory would ask.
func (r *Runner) settleAlerts(full string, delivered bool) {
	for name, alerts := range r.alertsRead {
		if full != "" && name != full {
			continue
		}
		if !delivered {
			alerts = collect.UnionOfAlerts(alerts, r.State.OpenAlerts[name])
		}
		r.State.KeepOpenAlerts(name, alerts)
		delete(r.alertsRead, name)
	}
}

// settleFixes forgets the advisory fixes the reported pass settled only when
// every sink took their rows, never on the day taken gives a sink that keeps
// refusing: the settled row is written once, from a fork that may already be
// gone, and a fix forgotten before a store held it leaves that store's newest
// row of it open for good. Kept, it costs one question upstream a pass.
func (r *Runner) settleFixes(delivered bool) {
	if delivered && r.forgetFixes != nil {
		r.forgetFixes()
	}
	r.forgetFixes = nil
}

// notePackageTags keeps what the profile pass learned of each package's
// tagged versions. A version written tagged is remembered at once, since that
// claims nothing a store lacks: a row a sink refused is written again by the
// next pass while the version is tagged, and once it is not, as untagged,
// which no panel shows. A version written with tag_count 0 is forgotten only
// once every sink took that row (settleVersions), for the reason a gone fork
// is: the memory is the only record that the version carried a tag, and one
// forgotten before a store held its untagged row lists it there with that
// tag for good. Kept, it costs one row a pass, which the ledger sends only to
// the stores that lack it.
func (r *Runner) notePackageTags(seen *collect.PackagesSeen) {
	if r.State.PackageTags == nil {
		r.State.PackageTags = map[string]collect.TaggedPackage{}
	}
	for key, learned := range seen.Tagged {
		kept := r.State.PackageTags[key]
		if kept.Versions == nil {
			kept.Versions = map[string]time.Time{}
		}
		// The repository as read now, which is what a package deleted whole
		// is written under.
		kept.Repo = learned.Repo
		maps.Copy(kept.Versions, learned.Versions)
		r.State.PackageTags[key] = kept
	}
	if len(seen.Untagged) == 0 {
		return
	}
	untagged := seen.Untagged
	r.forgetVersions = func() {
		for key, ids := range untagged {
			kept, ok := r.State.PackageTags[key]
			if !ok {
				continue
			}
			for _, id := range ids {
				delete(kept.Versions, id)
			}
			if len(kept.Versions) == 0 {
				delete(r.State.PackageTags, key)
			}
		}
	}
}

// settleVersions forgets the versions the profile pass wrote with tag_count
// 0 only when every sink took their rows, never on the day taken gives a sink
// that keeps refusing: see notePackageTags.
func (r *Runner) settleVersions(delivered bool) {
	if delivered && r.forgetVersions != nil {
		r.forgetVersions()
	}
	r.forgetVersions = nil
}

// settleHead records the head one repository was read up to, for a walk that
// delivers a repository at a time, or drops it when its rows did not arrive.
// The security pass's open alerts are settled here on the same terms.
func (r *Runner) settleHead(family string, repo collect.Repo, delivered bool, now time.Time) {
	if family == "security" {
		r.settleAlerts(repo.FullName, delivered)
		return
	}
	if family != "commits" {
		return
	}
	if head, read := r.headsRead[repo.FullName]; read && delivered {
		r.recordHead(repo.FullName, head, now)
	}
	delete(r.headsRead, repo.FullName)
}

// settleHeads ends a commits pass: the heads it read up to are recorded when
// every sink took its rows, and left as they were when one did not, so the
// next pass reads those pushes again.
func (r *Runner) settleHeads(delivered bool, now time.Time) {
	if delivered {
		for full, head := range r.headsRead {
			r.recordHead(full, head, now)
		}
	}
	r.headsRead = nil
}

// recordHead puts a head on record, dated this sweep when it took the place of
// another and is a commit no pass delivered. One already delivered is a branch
// moved to where another was, a default switched or a push undone, and dated
// as a push it would be written again for its checks, which under another
// branch name is a second row.
func (r *Runner) recordHead(full string, head ReadHead, now time.Time) {
	before, known := r.State.CommitHead[full]
	if before.OID == head.OID {
		return
	}
	if known && !before.delivered(head.OID) {
		head.Pushed = now
	}
	head.Commits = keepDelivered(head.Commits, before.Commits, pushReach(now))
	r.State.CommitHead[full] = head
}

// keepDelivered is the commits of the head just read and, after them, the ones
// an earlier head had that this one lacks, down to the day of since. Those are
// as stored as ever: a branch that gets them back, a default switched to one
// behind it and brought level later, brings nothing new.
func keepDelivered(read, before string, since time.Time) string {
	kept := strings.Fields(read)
	have := make(map[string]bool, len(kept))
	for _, entry := range kept {
		have[entry] = true
	}
	oldest := since.UTC().Format(time.DateOnly)
	for entry := range strings.FieldsSeq(before) {
		// No day, which only builds before 2.8.1 was released wrote, sorts
		// before every day and is dropped: nothing would ever expire it.
		if _, day, _ := strings.Cut(entry, "@"); day >= oldest && !have[entry] {
			kept = append(kept, entry)
		}
	}
	return strings.Join(kept, " ")
}

// stayedPut reports whether a repository has nothing for this pass of family
// to read since the start of its window, going by the movement query of this
// sweep, so that the family leaves it unread.
//
// Three families ask: commits by when the default branch head was committed,
// against a bound that depends on whether that head was read before (see
// commitHistory), and issueevents and the incremental pass of issues by when
// an issue or a pull request was last updated. Each of them was one GraphQL query per
// repository on every pass whatever had moved, and most of those answers were
// empty: see collect.Movements for the count. The skip is the same condition
// that makes the read come back empty, not a guess at it, so what it gives up
// is the charge and never a row, with one difference: the incremental issues
// pass on a repository nothing moved in would have rewritten the newest page
// of items nobody touched, which is the day's read of every open item's to do.
//
// The query is asked once per sweep, by the first of the three families to
// reach a repository, rather than at the top of the sweep, because whether
// any of them runs at all is decided by the loop that runs them. A family
// later in the same sweep reads an answer a few minutes old, and that loses
// nothing: whatever moves after it is inside the next pass's window, which
// starts two cadences back.
//
// Nothing is skipped on an answer that is not there. A repository the query
// did not answer for, a query that failed, and a window with no start are all
// read as they were before it existed, and the day's read of every open item
// of issues is never put to it: see sinceWindow. Nor is
// anything skipped in a backfill, which is asked for once to read everything,
// and is the one run where a skip that turned out wrong would not be read
// again by the next pass.
func (r *Runner) stayedPut(ctx context.Context, family string, repo collect.Repo, since time.Time) bool {
	if r.Backfill || since.IsZero() {
		return false
	}
	m, answered := r.movements(ctx)[repo.FullName]
	if !answered {
		return false
	}
	moved := m.ItemsSince(since)
	if family == "commits" {
		moved = m.CommitsSince(since)
	}
	if moved {
		return false
	}
	if r.unmoved == nil {
		r.unmoved = map[string]int{}
	}
	r.unmoved[family]++
	return true
}

// movements is this sweep's movement query, asked the first time it is
// wanted.
func (r *Runner) movements(ctx context.Context) map[string]collect.Movement {
	if r.movedAsked {
		return r.moved
	}
	r.movedAsked = true
	moved, err := collect.Movements{Repos: r.repos}.Read(ctx, r.API)
	if err != nil {
		r.Log.Warn("which repositories moved could not be asked, reading those it did not answer for",
			"answered", len(moved), "repos", len(r.repos), "err", err)
	}
	r.moved = moved
	return moved
}

// dependencies diffs the dependency graph from where the last diff ended, so
// the ranges join up instead of overlapping or leaving a gap, and remembers
// where this one ended for the next, once its rows are delivered: a head
// recorded past a range no store holds is a range nothing can name again.
func (r *Runner) dependencies(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	deps := &collect.Dependencies{
		Base: r.State.LastHead[repo.FullName], SBOM: true, Refusals: r.refusalsFor("deps"),
		Pending: r.lateReports[repo.FullName],
	}
	points, err := deps.Collect(ctx, r.API, repo, now)
	if r.lateReports == nil {
		r.lateReports = map[string]collect.PendingReport{}
	}
	r.lateReports[repo.FullName] = deps.Pending
	// A compare that failed wrote none of the range, so its head is not
	// where the next diff may start, whatever the sinks took of the rest.
	if head := deps.ResolvedHead; head != "" && err == nil {
		r.later(repo.FullName, func() { r.State.LastHead[repo.FullName] = head })
	}
	return points, err
}

// settings is the settings collector for this run, which on a backfill also
// reads the webhook deliveries.
func (r *Runner) settings() collect.Settings {
	if r.Backfill {
		return collect.Settings{Deliveries: 100}
	}
	return collect.Settings{}
}

// jobLogs is the job log collector for this run.
//
// A sweep reads the failures of two cadences, and further back when the
// family last ran earlier than that, to a cadence before its last run, as
// issueevents and pulls do: after a stop, and after passes a sink refused,
// which are left unmarked so that the next one reads them again. With the
// window fixed at two cadences a store down for longer got none of the logs
// of the refusal back, nor a process stopped for longer any of the gap. Such
// a pass walks every page of failures back to there rather than the newest
// hundred, and never past the ninety days GitHub keeps a log for.
func (r *Runner) jobLogs(now time.Time) collect.JobLogs {
	// GitHub keeps logs for the repository's retention period, ninety days
	// by default, at most ninety on a public repository and up to four
	// hundred on a private one, and answers 410 after it: measured on
	// 2026-09-24, a public repository's log answered at ninety days and
	// was a 410 at ninety two. The walk stops at ninety whatever the
	// setting, which is every log a public repository still has; a private
	// repository kept longer loses the rest, since the setting is not read.
	kept := now.AddDate(0, 0, -90)
	if !r.Backfill {
		// A sweep skips the jobs an earlier pass read, which the overlap of
		// two windows would otherwise fetch again; a backfill asks for every
		// log, as it lists the jobs of every run.
		if r.logged == nil {
			r.logged = map[int64]time.Time{}
		}
		every, _ := r.Cfg.Interval("joblogs")
		since := now.Add(-2 * every)
		last, ran := r.State.LastRun["joblogs"]
		if !ran || !last.Before(since) {
			return collect.JobLogs{Since: since, Warn: r.Log.Warn, Logged: r.logged}
		}
		since = last.Add(-every)
		if since.Before(kept) {
			since = kept
		}
		return collect.JobLogs{Since: since, Walk: collect.Walk{Pages: -1, Since: since}, Warn: r.Log.Warn, Logged: r.logged}
	}
	since := kept
	if r.BackfillSince.After(since) {
		since = r.BackfillSince
	}
	return collect.JobLogs{Since: since, MaxJobs: 500, Walk: collect.Walk{Pages: -1, Since: since}, Warn: r.Log.Warn}
}

// warnOnce logs one line per distinct warning a collector hands back through
// its Warn. The key is the message and its arguments rendered as text, so the
// same floor or the same disagreement is one line however many days it holds,
// and a new count or a new badge is a new line.
func (r *Runner) warnOnce(msg string, args ...any) {
	key := fmt.Sprint(append([]any{msg}, args...)...)
	if r.said[key] {
		return
	}
	if r.said == nil {
		r.said = map[string]bool{}
	}
	r.said[key] = true
	r.Log.Warn(msg, args...)
}

// family runs one account-wide collector if it is due and within budget, or
// if this sweep runs it whether or not it is due: a primed one runs every
// family, and one that has nothing to size the pull request page with runs
// totals.
func (r *Runner) family(ctx context.Context, name string, now time.Time, run func() ([]sink.Point, error)) {
	if r.Cfg.Targets.User == "" {
		return
	}
	every, enabled := r.Cfg.Interval(name)
	if !enabled || !r.runs(name) {
		return
	}
	sizing := name == "totals" && r.sizeFirst
	due := r.due(name, every, now)
	if !r.accountStarts(name, every, due, sizing, now) {
		return
	}
	// Already written by the walk this run resumes. An account family is its
	// own unit: it asks about no repository, so there is nothing smaller of it
	// to record, and the four minutes the eleven of them took on the author's
	// account is a checkpoint fine enough for them.
	if done, already := r.Progress.Done(name); already {
		// Its row too: see the same case in the per-repository loop. An
		// account-wide family covers no repository, so the count that means
		// anything for it is the points the earlier process wrote.
		r.noteFamily(name, done.Repos, 0, done.Points)
		r.Log.Info("family already written by the walk this resumes",
			"family", name, "points", done.Points)
		return
	}
	if !r.awaitBudget(ctx, name) {
		return
	}
	points, err := run()
	r.cacheDirty = true
	if err != nil {
		r.Log.Error("collector failed", "family", name, "err", err)
	}
	// Emitted whether or not it failed, for the reason collectFamily gives at
	// length: several of these families read every repository in batches of
	// fourteen, and the batches that answered answered.
	delivered := r.emit(ctx, name, points)
	taken := r.taken(name, len(points) > 0, delivered, now)
	r.settleMarks(taken)
	r.settleFixes(delivered)
	r.settleVersions(delivered)
	// An account-wide family asks about no repository, so it fails as one
	// thing or not at all.
	failed := 0
	if err != nil {
		failed = 1
		r.noteFamilyFailure(name, err)
	}
	r.noteFamily(name, 0, failed, len(points))
	r.saveCacheSoon()
	if err != nil && len(points) == 0 {
		// Nothing at all came back, so the family has not run. Marking it
		// would hide the outage until its next cadence, which for the twelve
		// hour families is half a day.
		return
	}
	if !taken {
		return
	}
	// Marked although some of it failed, which is the rule repoFamilies
	// already follows for a family that failed on some of its repositories
	// and not on all of them: a batch that lost one repository must not cost
	// a whole family's pass on every sweep until it comes back. The failure
	// is not lost by being marked; it is in the log and in the collector's own
	// rows, which is where it was missing.
	r.markRun(name, due || sizing, now)
	// The checkpoint is stricter than the mark above, and on purpose. A mark
	// costs a family one pass of its own cadence; a checkpoint is a family a
	// resume never opens again, so a family that lost a batch, or whose rows
	// one sink refused, is left out of it and walked again.
	if err == nil && delivered {
		// An account-wide family asks about no repository, so it has no
		// per-repository records and its points are counted here.
		r.checkpointFamily(name, 0, len(points))
	}
}

// accountStarts reports whether an account-wide family runs in this sweep: due
// and not waiting out a refusal (see backingOff), or run whatever its cadence
// says, by a primed sweep or as the totals that size the pull request page.
func (r *Runner) accountStarts(name string, every time.Duration, due, sizing bool, now time.Time) bool {
	if (!due || r.backingOff(name, every, now)) && !r.prime {
		if !sizing {
			return false
		}
		r.Log.Info("no page sizes remembered, running totals before the pull requests it sizes")
	}
	// Due, and waiting behind another slow family: see takeTurns. Unless it
	// is the totals that size the pull request page, which this sweep needs
	// whatever its cadence.
	return !r.held[name] || sizing
}

// budgetLeft brakes before the token runs out, leaving the reserve untouched so
// whatever else uses the same token keeps working.
//
// It looks at the buckets the sweep actually spends from, not at whichever was
// charged last. Those are three different budgets of very different sizes, and
// judging the sweep by the smallest of them stopped it dead: one call to the
// search API left "29 of 30" in the last-seen field, a reserve of five hundred
// read that as exhausted, and every remaining family was skipped.
func (r *Runner) budgetLeft() bool {
	for _, bucket := range []string{"core", "graphql", "search"} {
		rate, seen := r.API.RateFor(bucket)
		if !seen || rate.Limit == 0 {
			continue
		}
		if rate.Remaining > r.reserveFor(rate) {
			continue
		}
		// Once the window resets the budget is whole again, so a reserve
		// reached an hour ago is not a reason to stay stopped.
		if rate.Reset.IsZero() || time.Now().Before(rate.Reset) {
			return false
		}
	}
	return true
}

// awaitBudget reports whether there is budget to continue.
//
// In a normal sweep it just answers. In a backfill it waits for the window to
// turn over first, because a backfill that gives up half way has done the
// expensive part and kept none of the benefit.
func (r *Runner) awaitBudget(ctx context.Context, family string) bool {
	if r.budgetLeft() {
		return true
	}
	if !r.Backfill {
		r.Log.Warn("rate limit reserve reached, family skipped", "family", family)
		return false
	}
	wait := r.timeToReset()
	if wait <= 0 {
		return true
	}
	r.Log.Info("rate limit reserve reached, waiting for the window to reset",
		"family", family, "wait", wait.Round(time.Second).String())
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
	}
	return true
}

// timeToReset is how long until the most constrained bucket refills, plus a
// second of slack because the reset instant is the server's, not ours.
func (r *Runner) timeToReset() time.Duration {
	var longest time.Duration
	now := time.Now()
	for _, bucket := range []string{"core", "graphql", "search"} {
		rate, seen := r.API.RateFor(bucket)
		if !seen || rate.Limit == 0 || rate.Reset.IsZero() {
			continue
		}
		if rate.Remaining > r.reserveFor(rate) {
			continue
		}
		if d := rate.Reset.Sub(now) + time.Second; d > longest {
			longest = d
		}
	}
	// A clock skew or a stale header must not turn into an hour of sleep for
	// nothing, nor into a busy loop.
	if longest > time.Hour {
		longest = time.Hour
	}
	if longest > 0 && longest < time.Second {
		longest = time.Second
	}
	return longest
}

// reserveFor scales the configured reserve to the bucket. Search allows thirty
// requests a minute, so a flat reserve of five hundred would mean it is never
// usable at all.
func (r *Runner) reserveFor(rate ghapi.RateState) int {
	reserve := r.Cfg.GitHub.ReserveRate
	if fifth := rate.Limit / 5; fifth < reserve {
		reserve = fifth
	}
	return reserve
}

// emit sends one family's points, or one repository's of them, and reports
// whether every sink took them.
//
// The answer is what every claim that a store already holds those rows is
// written on, and a sink that failed is the one case where that claim would
// be false: the backfill checkpoint, the memory of the workflow runs whose
// jobs were written (see settleExpanded), the heads commits were read up to,
// and, through taken, whether a family is marked as run and its marks move.
// Up to 2.8.1 only the first three read it, and a family whose rows a store
// refused was marked all the same, so the next pass read past them.
//
// attrs are added to each line this writes. A walk that keeps a checkpoint
// sends a repository at a time, and without the repository's name the journal
// would carry fifty nine lines a family that a reader cannot tell apart.
func (r *Runner) emit(ctx context.Context, family string, points []sink.Point, attrs ...any) bool {
	r.learnAccounts(points)
	if len(points) == 0 {
		// Nothing to deliver is delivered: a repository a family has no rows
		// for is done, and a checkpoint that refused to say so would walk it
		// again on every resume forever.
		return true
	}
	delivered := true
	for _, s := range r.Sinks {
		batch := r.kept(s.Name(), points)
		if len(batch) == 0 {
			// Nothing of this family is this sink's to take, which is not a
			// sink that failed to take it.
			continue
		}
		// A sink that skips unchanged points reports how many, so the log line
		// says what reached the store rather than what was offered to it.
		var filter *sink.Unchanged
		before := uint64(0)
		if u := sink.Filtered(s); u != nil {
			filter, before = u, u.Dropped()
		}
		accepted, err := s.Write(ctx, batch)
		if rejected, ok := errors.AsType[*sink.RejectedError](err); ok {
			// Everything parseable was written. The lines themselves are
			// reported by the sink through OnReject.
			r.Log.Warn("sink rejected some lines", "sink", s.Name(), "family", family,
				"rejected", rejected.N)
			err = nil
		}
		if dropped, ok := errors.AsType[*sink.DroppedError](err); ok {
			// Everything writable was written. Worth saying once, not worth
			// treating as a failure.
			r.Log.Debug("sink dropped old entries", "sink", s.Name(), "family", family,
				"dropped", dropped.N, "older_than", dropped.Older.String())
			err = nil
		}
		if err != nil {
			r.Log.Error("sink write failed", append([]any{
				"sink", s.Name(), "family", family,
				"points", len(batch), "err", err,
			}, attrs...)...)
			delivered = false
			continue
		}
		// Counted in the sink's own unsigned type rather than converted into
		// an int, so neither figure in the line below can come from a
		// conversion that wraps.
		offered, skipped := uint64(len(batch)), uint64(0)
		if filter != nil {
			// The counter is cumulative, so the delta is what this write
			// skipped, and one write can skip no more points than it was
			// given. Bounding it there keeps a counter that ever ran backwards
			// out of the log line instead of reporting a negative total.
			skipped = min(filter.Dropped()-before, offered)
		}
		// What the sink says it took, bounded by what it was given: a sink
		// that over-reports is a bug, and it is not one this line will carry.
		written := min(nonNegative(accepted), offered-skipped)
		filtered := offered - skipped - written
		if r.filtered == nil {
			r.filtered = map[string]uint64{}
		}
		r.filtered[s.Name()] += filtered
		if filtered > 0 {
			// Said only when there is something to say, so the key appears
			// exactly where the question "where did the rest go" arises.
			r.Log.Info("written", append([]any{
				"sink", s.Name(), "family", family,
				"points", written, "unchanged", skipped, "filtered", filtered,
			}, attrs...)...)
			continue
		}
		r.Log.Info("written", append([]any{
			"sink", s.Name(), "family", family,
			"points", written, "unchanged", skipped,
		}, attrs...)...)
	}
	return delivered
}

// nonNegative is a sink's own count as an unsigned one. A negative is a sink
// returning nonsense, and it becomes zero rather than a number near the top of
// the unsigned range.
func nonNegative(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// Serve runs sweeps until the context is canceled.
//
// The tick is the shortest configured interval, so a family that wants to run
// every quarter of an hour is not delayed by one that runs every twelve hours,
// unless the config forces one: see tick.
func (r *Runner) Serve(ctx context.Context) error {
	// The one kind of run with a next tick to leave a slow family for.
	r.serving = true
	tick, from := r.tick()
	r.Log.Info("ghchronicle running", "tick", tick.String(), "tick_from", from)
	var refused error
	sweep := func() {
		if err := r.Once(ctx); err != nil {
			if _, ok := errors.AsType[*AccountRefusedError](err); ok {
				refused = err
				return
			}
			r.Log.Error("sweep failed", "err", err)
		}
		if r.AfterSweep != nil && ctx.Err() == nil {
			r.AfterSweep(ctx)
		}
	}
	sweep()
	if refused != nil {
		return refused
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			sweep()
		}
	}
}

// due reports whether a family's interval has elapsed, to within half a tick.
//
// The loop wakes on a ticker and reads the sweep's clock after it wakes, a
// little late by an amount that changes from tick to tick, so two sweeps a
// tick apart can be a few milliseconds less than a tick apart. Asked to the
// millisecond, a family whose cadence is a whole number of ticks then waited
// one tick more about half the time: in production on 2026-09-26 the quarter
// hour families ran every 24 minutes on average, the half hour ones every 39
// and the hourly ones every 69. Half a tick absorbs any such lateness and
// still cannot let a family run a tick before its interval.
func (r *Runner) due(family string, every time.Duration, now time.Time) bool {
	return r.State.Due(family, every-r.slack(), now) || family == "forks" && r.forksOwed()
}

// slack is half a tick: how early a sweep may find an interval elapsed.
func (r *Runner) slack() time.Duration {
	tick, _ := r.tick()
	return tick / 2
}

// tick is how often the loop wakes to ask which families are due, and where
// that number came from.
//
// config.heartbeat wins outright, floor and all. The floor below exists to
// stop a mistyped cadence spinning the loop; an explicit heartbeat is not a
// mistyped cadence, and a test run that wants the loop to turn every two
// hundred milliseconds has asked for exactly that.
func (r *Runner) tick() (every time.Duration, from string) {
	if d, ok := r.Cfg.HeartbeatEvery(); ok {
		return d, "heartbeat"
	}
	return r.shortestInterval(), "shortest cadence"
}

func (r *Runner) shortestInterval() time.Duration {
	shortest := time.Hour
	for _, name := range config.Families() {
		if d, ok := r.Cfg.Interval(name); ok && d < shortest {
			shortest = d
		}
	}
	if shortest < time.Minute {
		shortest = time.Minute
	}
	return shortest
}
