// Package migrate brings a store an earlier release wrote into the shape this
// one writes.
//
// A point is keyed by its measurement, its tags and its time, so a release
// that moves a value out of the tags changes what a row is: the rows already
// stored keep the old identity and sit beside the new ones for ever, and every
// count over them drifts upwards. Each time that happened the operator was
// left to drop the table and run a backfill by hand. This package names every
// such change once, in Registry, and works out for each configured store
// whether it still holds the old shape and what bringing it along would take.
package migrate

import (
	"slices"
	"strconv"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// Kind is what a release changed about a measurement.
type Kind int

const (
	// Identity: the rows before and after are different series, because a
	// tag was removed or renamed. Stored rows sit beside new ones.
	Identity Kind = iota + 1
	// Value: the identity is unchanged and the rows dated before the release
	// hold a value it no longer writes. Nothing is doubled, and nothing can
	// be read again to put it right.
	Value
	// Instant: no tag changed, but each row moved inside its own second to an
	// instant taken from the item's id, sink.Within. The old rows are those
	// dated on a whole second that carry the id. Nothing is read again from
	// GitHub: every row is moved where it is, so the store's own rows are the
	// only source, and an Instant entry is never applied on its own.
	Instant
	// Prune: rows this release no longer writes, each removed only where the
	// store holds the row of the same item that replaces it, as Rule says.
	// No tag changes and nothing is read again, so the store's rows are the
	// only copy of what GitHub no longer serves, and a Prune entry is never
	// applied on its own either.
	Prune
	// Reshape: tags became fields. Each row is rewritten where it is, each
	// old tag as the field Carry names, and two rows the new identity makes
	// one are folded into one by one rule (teardown's reshapeFold, and its
	// SQL). Nothing is read from GitHub, so the store's rows are the only
	// source, and a Reshape entry is never applied on its own.
	Reshape
)

// Reach is how much of a measurement GitHub can still serve, which decides
// whether its rows can be dropped and read again or only be spoken about.
type Reach int

const (
	// Whole: every item, whatever its age, so a drop is undone by reading
	// the history again.
	Whole Reach = iota + 1
	// Current: today's state only. No past day comes back, so its rows are
	// never dropped.
	Current
)

// PreRelease is the Release of a change made before the first release: the
// shape only builds that were never released wrote. No state file can say a
// store was written by one, so only a store that can be asked finds it.
const PreRelease = "1.0.0"

// release2100 is the Release of every change 2.10.0 made.
const release2100 = "2.10.0"

// release2110 is the Release of every change 2.11.0 made.
const release2110 = "2.11.0"

// release2120 is the Release of every change 2.12.0 made.
const release2120 = "2.12.0"

// Migration is one change to one measurement.
type Migration struct {
	// ID is written into state files. Never renamed, never reused.
	ID string
	// Release is the first release that writes the new shape. PreRelease for
	// a change made before the first release.
	Release     string
	Measurement string
	Kind        Kind
	// OldTags are the tag keys only the old shape carries: what a store is
	// asked about, what makes Graphite's old paths one node deeper, and what
	// the identity gate checks a removed tag against.
	OldTags []string
	// Families is every family that writes the measurement. Held to the
	// collectors by a sweep of the fake GitHub one family at a time, never
	// trusted to memory: 2.6.1's manual refill read one of the two.
	Families []string
	// Account is the tag that says whose rows these are, for telling a store
	// this configuration alone writes from one it shares with another.
	Account string
	// Author is the tag that names who wrote a row, for a measurement an
	// account-wide family writes beside a per-repository one: the rows the
	// account wrote come back through the account-wide family wherever they
	// are, and only the others depend on their repository still being
	// covered. Empty for a measurement only per-repository families write.
	Author string
	// Item is the tags that name one item, whatever shape its rows are in:
	// what the copy of the old rows and the table read back are compared by
	// once a refill ends, to name the items GitHub no longer served, or for a
	// CarryAll change the tags the copy is read by. Empty for a change
	// nothing reads back.
	Item  []string
	Reach Reach
	// Carry, for a change whose old tags are said as fields in the new
	// shape, names the field each old tag became. After the refill, every
	// row of an item the copy holds and the table read back does not, which
	// is an item GitHub no longer serves, is written back from the copy in
	// the new shape, so the store loses none of it when the copy is purged.
	// Empty for a change that carries nothing over.
	Carry map[string]string
	// CarryAll, for a change with Carry, writes every row of each copy back
	// in the new shape before the refill reads, rather than only the items
	// the refill did not read back. GitHub lists a star only while it is
	// given, and of a repository starred again only the newest star, so the
	// items read back cannot say which rows were lost. The refill then
	// rewrites with today's values every row GitHub still serves, at the
	// same identity.
	CarryAll bool
	// Unserved says, for the plan, what a store that keeps no copy loses
	// when the change is applied: the rows GitHub no longer serves.
	Unserved string
	// Moved names the field an Instant entry takes each row's id from, and
	// MovedFrom the field a row older than that field carries it in, at the
	// end of a url: gh_workflow_job's rows before 2.10.0 have no job_id.
	// Empty for every other kind.
	Moved     string
	MovedFrom string
	// Rule names, for a Prune entry, the rule in Go that tells a row a later
	// row of the same item replaces, among every row of each item the
	// store's candidate read returns. Empty for every other kind.
	Rule string
	// CarryBool names, for a Reshape entry, the carry fields the collector
	// writes as booleans: the reshape writes the tag's true as true and false
	// as false, and refuses any other value before anything changes.
	CarryBool []string
	// Order, for a Reshape whose old tag's values do not sort in the order a
	// fold must keep them, lists that tag's values from the one that loses
	// to the one that wins. A value it does not list loses to every value it
	// does, and two such values compare as strings, the fold's ordinary
	// rule. Empty for every entry whose values sort right as they are.
	Order map[string][]string
	// After names, for a Reshape, an Instant entry of the same measurement
	// whose instants are what keeps two items apart once the old tags are
	// fields: a store gets the reshape only once that move is applied
	// there or found not needed.
	After string
	// Why is one sentence for the plan and the log.
	Why   string
	Issue string
}

// Registry is every change a store written by a 2.x release can still hold,
// ordered by Release and then by ID. Append-only: an ID in a state file has to
// keep meaning what it meant.
//
// The records are a set of IDs rather than a schema number because entries
// are registered after the fact, as all four below were, and a counter cannot
// take a new entry for an old release.
//
// 2.0.0 is not here. It added owner and full_name to thirteen measurements,
// two of them windows GitHub forgets (gh_event, gh_notification), so a drop
// there loses what no refill returns; a 1.x store is recreated or cleaned by
// hand, as the upgrading page says.
var Registry = []Migration{
	{
		ID: "1.0.0/gh_code_scanning_alert_item/state", Release: PreRelease,
		Measurement: "gh_code_scanning_alert_item", Kind: Identity,
		OldTags: []string{"state", "reason"}, Families: []string{"security"},
		Account: "owner", Item: []string{"full_name", "number"}, Reach: Whole,
		// alert_state is in the first public commit, under a new name so a
		// store that already held the tag kept accepting writes: only builds
		// before 1.0.0 wrote these tags.
		//
		// Whole is true today, but GitHub has announced for the other alert
		// types the archiving it announced for Dependabot's closed alerts (see
		// the entry below), each with sixty days' notice. Once code scanning's
		// is applied, a refill no longer reads back an alert closed two years
		// before, and this entry, pinned, cannot gain the Carry that would
		// keep it.
		Why: "a build before 1.0.0 tagged each code scanning alert with its state and the reason it closed, " +
			"so an alert fixed after it was first read is two rows at one instant",
	},
	{
		ID: "1.0.0/gh_dependabot_alert_item/state", Release: PreRelease,
		Measurement: "gh_dependabot_alert_item", Kind: Identity,
		OldTags: []string{"state"}, Families: []string{"security"},
		Account: "owner", Item: []string{"full_name", "number"}, Reach: Whole,
		// This entry predates GitHub's archiving, and Whole stops holding for
		// it once that reaches an account. GitHub announced that from
		// 2026-09-25 an alert closed two or more years before is in no list
		// and answers no read, which is not seen yet: on 2026-12-14
		// jmrplens/phonometry's alert 2, fixed on 2022-11-08, was still listed
		// and answered 200. And since 2026-12-08 a repository with no push in
		// a year has its alerts switched off and archived until the next push.
		// A refill would read neither back, and with no Carry they would leave
		// a store with its old rows. The fields stay as pinned,
		// since a pinned entry never changes: a state file that recorded this
		// ID settled it for good, and only a store a build before 1.0.0 wrote,
		// none known, can still owe it. The 2.9.0 entry below carries, so its
		// refill keeps them.
		Why: "a build before 1.0.0 tagged each Dependabot alert with its state, " +
			"so an alert fixed after it was first read is two rows at one instant",
	},
	{
		ID: "2.6.0/gh_actions_cache_entry/sum", Release: "2.6.0",
		Measurement: "gh_actions_cache_entry", Kind: Value,
		Families: []string{"actions"}, Account: "owner", Reach: Current,
		// The identity never changed: the same tags and the same day before
		// and after. A row before 2.6.0 is the last entry of its cache and
		// ref that was written, not a second series, so nothing is doubled.
		Why: "rows dated before 2.6.0 hold one entry of each cache and ref, not their sum; " +
			"no API lists a past day's caches, so they are kept as they are",
		Issue: "https://github.com/jmrplens/ghchronicle/issues/91",
	},
	{
		ID: "2.6.1/gh_discussion_comment/is_answer", Release: "2.6.1",
		Measurement: "gh_discussion_comment", Kind: Identity,
		OldTags:  []string{"is_answer"},
		Families: []string{"discussions", "outbound"},
		Account:  "user", Author: "author", Item: []string{"comment"}, Reach: Whole,
		Why: "is_answer was a tag, so a comment read before and after its " +
			"acceptance is two rows at one instant",
		Issue: "https://github.com/jmrplens/ghchronicle/issues/96",
	},
	{
		ID: "2.9.0/gh_dependabot_alert_item/severity_relationship_scope", Release: "2.9.0",
		Measurement: "gh_dependabot_alert_item", Kind: Identity,
		// All three in one entry, since a shipped entry is never widened:
		// severity and relationship were seen to move (measured on
		// 2026-12-08, 462 rows for 456 alerts), and scope comes from the
		// dependency graph that resolves the relationship late.
		OldTags: []string{"relationship", "scope", "severity"}, Families: []string{"security"},
		Account: "owner", Item: []string{"full_name", "number"}, Reach: Whole,
		// Whole holds because of the carry: an alert whose advisory was
		// withdrawn is in no list in any state and answers 410 by number,
		// so the refill cannot read it back, and only the copy has it.
		Carry: map[string]string{
			"relationship": "alert_relationship", "scope": "alert_scope", "severity": "alert_severity",
		},
		Why: "severity, relationship and scope were tags, so an alert GitHub re-rated, or whose " +
			"relationship it resolved after raising it, is two rows at one instant",
	},
	// The four folds of 2.10.0. No identity changed: a row before it is the
	// item of its second that was written last, and a row since counts every
	// item of the second. Nothing is doubled, and none of the items a row
	// before it left out can be read again.
	{
		ID: "2.10.0/gh_artifact/fold", Release: release2100,
		Measurement: "gh_artifact", Kind: Value,
		Families: []string{"artifacts"}, Account: "owner", Reach: Current,
		Why: "rows dated before 2.10.0 hold one of the artifacts of one name created in one second; " +
			"a row since counts them in the new field artifacts and adds up their sizes, and GitHub " +
			"deletes artifacts at their retention, so the older rows are kept as they are",
	},
	{
		ID: "2.10.0/gh_code_scanning_analysis/fold", Release: release2100,
		Measurement: "gh_code_scanning_analysis", Kind: Value,
		Families: []string{"analyses"}, Account: "owner", Reach: Current,
		Why: "rows dated before 2.10.0 hold one of the analyses of one tool, ref and category made in one " +
			"second; a row since counts them in analyses, and GitHub prunes analyses, so the older rows " +
			"are kept as they are",
	},
	{
		ID: "2.10.0/gh_notification/fold", Release: release2100,
		Measurement: "gh_notification", Kind: Value,
		Families: []string{"notifs"}, Account: "owner", Reach: Current,
		Why: "rows dated before 2.10.0 hold one of the threads of one reason, repository and kind that " +
			"moved in one second (100 of the last 1,000 of the inbox were left out so); a row since " +
			"counts them in notifications, and the inbox forgets after three months",
	},
	{
		ID: "2.10.0/gh_rule_suite/fold", Release: release2100,
		Measurement: "gh_rule_suite", Kind: Value,
		Families: []string{"rulesets"}, Account: "owner", Reach: Current,
		Why: "the suites of one push past a rule were already one row that counts them; since 2.10.0 the " +
			"stores fold them, so the exporter counts each suite and Loki writes a line of each, and no " +
			"stored value changes",
	},
	// The two changes of what a tag holds of 2.10.0.
	{
		ID: "2.10.0/gh_ruleset_version/ruleset", Release: release2100,
		Measurement: "gh_ruleset_version", Kind: Value,
		Families: []string{"rulesets"}, Account: "owner", Reach: Current,
		// The tag keys are the same; what changed is which value they hold.
		// Measured on 2026-12-08: 49 of the 49 versions GitHub still served
		// carried the name they were saved under, so a store that has read
		// its rulesets since before any rename holds nothing to bring along.
		Why: "ruleset and target hold what the ruleset was called and aimed at when each version was " +
			"saved; before 2.10.0 they held what it was called when the version was read, so a store " +
			"that first read a ruleset after a rename keeps one more row for each earlier version GitHub still serves",
	},
	{
		ID: "2.10.0/gh_star_given/language", Release: release2100,
		Measurement: "gh_star_given", Kind: Identity,
		OldTags: []string{"language"}, Families: []string{"outbound"},
		Account: "user", Item: []string{"user", "full_name"}, Reach: Whole,
		// Whole holds because the whole copy is carried: GitHub lists no
		// star taken back (2 of the 98 repositories in production on
		// 2026-12-08), and of a repository starred again only the newest
		// star.
		Carry:    map[string]string{"language": "repo_language"},
		CarryAll: true,
		Unserved: "stars taken back, and the earlier star of a repository starred again",
		Why: "language was a tag holding the starred repository's language as last read, so a star " +
			"given to a repository whose language GitHub detected again is two rows at one instant",
	},
	// The two moves of 2.10.0. Current, because GitHub serves runs and their
	// jobs for ninety days and a store holds them back to its first: of
	// production's 78,142 runs and 525,656 jobs on 2026-12-08, 29,322 and
	// 181,949 were older than that and exist nowhere else, so nothing is
	// cleared and read again.
	{
		ID: "2.10.0/gh_workflow_job/instant", Release: release2100,
		Measurement: "gh_workflow_job", Kind: Instant, Moved: "job_id", MovedFrom: "url",
		Families: []string{"actions"}, Account: "owner", Reach: Current,
		Why: "two jobs of one name, workflow and attempt that finished in the same second in two runs were one " +
			"row; each job now has an instant of its own inside that second, taken from its id",
	},
	{
		ID: "2.10.0/gh_workflow_run/instant", Release: release2100,
		Measurement: "gh_workflow_run", Kind: Instant, Moved: "run_id",
		Families: []string{"actions"}, Account: "owner", Reach: Current,
		Why: "two runs of one workflow, event, conclusion and actor that finished in the same second were one " +
			"row (106 of 1,000 runs of one busy repository's week, about 2% of the account's November); each " +
			"run now has an instant of its own inside that second, taken from its id",
	},
	// Current, for the reason the moves are: of production's runs, 29,322
	// are older than GitHub's ninety days and exist nowhere else, so nothing
	// is cleared and read again. Measured on 2026-12-08 against production:
	// the candidate read returned 135 rows of 90 runs, and the rule named 44
	// of them (23 closed, 19 approved, 2 moved) and kept the 46 rows waiting
	// for approval that nothing replaces, 42 of them of runs GitHub has
	// deleted since (decision D3).
	{
		ID: "2.11.0/gh_workflow_run/superseded", Release: release2110,
		Measurement: "gh_workflow_run", Kind: Prune, Rule: ruleSupersededRun,
		Families: []string{"actions"}, Account: "owner", Reach: Current,
		Why: "a run waiting for approval was written as concluded action_required beside the row of its real " +
			"end, and a run whose end GitHub moved months later was written at both ends; 2.11.0 writes neither, " +
			"and a row is removed only where the store holds the row that replaces it",
	},
	// Reshaped in place and not cleared and read again: every gated commit
	// production held from before March 2026, 34 of 34 among 25,840 rows in
	// 67 repositories, answered no rollup and no check suite on 2026-12-14,
	// so a refill would write each of their gates as none. Of 1,603
	// stored commits asked again, none had another author today, and the one
	// stored twice keeps zgy, which sorts last and is what GitHub answers.
	// signature stays a tag: none of 1,595 served commits had another one,
	// 868 unverified among them.
	{
		ID: "2.12.0/gh_commit/author_branch", Release: release2120,
		Measurement: "gh_commit", Kind: Reshape,
		OldTags:  []string{"author", "branch"},
		Families: []string{"commits"},
		Account:  "owner", Item: []string{"full_name", "sha"},
		Reach: Current,
		Carry: map[string]string{"author": "commit_author", "branch": "default_branch"},
		Why: "author was a tag holding the account GitHub matched a commit's email to, or the name git " +
			"recorded when it matched none, and GitHub changes the match after the commit (one commit of " +
			"jmrplens/gitlab-mcp-server is two rows, bfs2021 and zgy); branch held the default branch's " +
			"name, which a rename or a switch changes; both are fields now, and every row is rewritten " +
			"where it is, since GitHub no longer serves the checks of older commits the rows hold",
	},
	// Measured on 2026-12-14 against production: of the table's 2,294 rows
	// (2021-04-03 to 2026-12-14), 20 (full_name, day) pairs held two rows,
	// one under each value of private, 19 of jmrplens/portainer-mcp and 1 of
	// kleidos-dev/meter. Current, because no year lists the days of a
	// repository since deleted, so the rows are rewritten where they are; the
	// next history pass rewrites every day GitHub still lists with today's
	// visibility. true sorts after false, so a doubled day keeps the private
	// row.
	{
		ID: "2.12.0/gh_contribution_day_repo/private", Release: release2120,
		Measurement: "gh_contribution_day_repo", Kind: Reshape,
		OldTags: []string{"private"}, Families: []string{"account", "history"},
		Account: "user", Item: []string{"full_name"}, Reach: Current,
		Carry: map[string]string{"private": "repo_private"}, CarryBool: []string{"repo_private"},
		Why: "private was a tag, and a repository whose visibility changes writes every day it holds " +
			"again under the other value, both kept at one instant (20 days of jmrplens/portainer-mcp and " +
			"kleidos-dev/meter here); it is the field repo_private now, each row rewritten where it is, " +
			"since no year lists the days of a repository since deleted",
	},
	// Logins of other accounts, each a field since 2.12.0, in this entry and
	// in every 2.12.0 entry below that names a login tag: GitHub frees a
	// renamed login at once, keeps no redirect from it and gives it to
	// whoever asks next, and as a tag an account renamed wrote every row a
	// later pass read again under its new login, beside the old one.
	// Measured on 2026-12-14 against production: six accounts renamed, eight
	// doubled rows (four stars, three forks, one issue), and one old login,
	// AntFi03, now another account's. Current for each, since GitHub no
	// longer lists the deleted stars, forks and issues, nor the runs past a
	// repository's retention: every row is rewritten where it is. One entry
	// per measurement, every login tag of it in that one, since a shipped
	// entry is never widened.
	{
		ID: "2.12.0/gh_discussion/author", Release: release2120,
		Measurement: "gh_discussion", Kind: Reshape,
		OldTags: []string{"author"}, Families: []string{"discussions"}, Account: "owner",
		Item: []string{"full_name", "number"}, Reach: Current,
		Carry: map[string]string{"author": "author_login"},
		Why:   "author was a tag holding a login, which a renamed account changes; the number names the discussion",
	},
	{
		ID: "2.12.0/gh_discussion_comment/author", Release: release2120,
		Measurement: "gh_discussion_comment", Kind: Reshape,
		OldTags: []string{"author"}, Families: []string{"discussions", "outbound"},
		Account: "user", Item: []string{"comment"}, Reach: Current,
		Carry: map[string]string{"author": "author_login"},
		Why:   "author was a tag holding a login, which a renamed account changes; the comment's id names it",
	},
	{
		ID: "2.12.0/gh_fork/by", Release: release2120,
		Measurement: "gh_fork", Kind: Reshape,
		OldTags: []string{"by"}, Families: []string{"forks"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"by": "forked_by"},
		Why: "by was a tag holding the fork owner's login, and an owner renamed is a second row of the fork at " +
			"the same instant (three here); it is the field forked_by now, and two forks made in one second " +
			"are one row that counts them and names both owners, by each fork's id",
	},
	// No tag changes: forks keeps its name and its key, and what it counts
	// changes. Measured on 2026-12-14 against production: 131 fork rows over
	// 17 repositories, 22 above GitHub's counts over six of them, 14 of
	// accounts GitHub hides and 10 of forks deleted since they were read
	// (two are both: listed by REST once and by neither now). A fork deleted
	// before the upgrade is in no read to compare with, so its row keeps 1.
	{
		ID: "2.12.0/gh_fork/forks", Release: release2120,
		Measurement: "gh_fork", Kind: Value,
		Families: []string{"forks"}, Account: "owner", Reach: Current,
		Why: "forks was 1 on every fork row; since 2.12.0 it is 0 for a fork GitHub hides or that was " +
			"deleted, beside the new fields listed and hidden, and the rows of forks deleted before the " +
			"upgrade keep 1 and no listed field, so the SQL panels leave them out and Graphite counts them",
	},
	{
		ID: "2.12.0/gh_issue/author", Release: release2120,
		Measurement: "gh_issue", Kind: Reshape,
		OldTags: []string{"author"}, Families: []string{"issues"}, Account: "owner",
		Item: []string{"full_name", "number"}, Reach: Current,
		Carry: map[string]string{"author": "author_login"},
		Why: "author was a tag, and an issue whose author renamed the account is two rows at one instant " +
			"(one here); the number names the issue, and the login is the field author_login",
	},
	// Measured on 2026-12-14: 182 seconds of 371 rows where one comment
	// mentions or subscribes two accounts, which fold into 182 rows whose
	// events add up to the 371.
	{
		ID: "2.12.0/gh_issue_event/logins", Release: release2120,
		Measurement: "gh_issue_event", Kind: Reshape,
		OldTags:  []string{"actor", "mentioned", "requested_reviewer", "review_requester"},
		Families: []string{"issueevents"}, Account: "owner", Reach: Current,
		Carry: map[string]string{
			"actor": "actor_login", "mentioned": "mentioned_login",
			"requested_reviewer": "requested_reviewer_login", "review_requester": "review_requester_login",
		},
		Why: "four tags held logins, which a renamed account changes; they are fields now, and the events of " +
			"one second that only a login kept apart (182 seconds of two mentions or subscriptions here) are " +
			"one row whose events field counts them and whose logins are joined, by each event's id",
	},
	// A daily snapshot is rewritten all day, so a tag that changes within
	// the day doubles that day. Measured on 2026-12-14 against production:
	// 620 rows over 88 days of one repository's 12 milestones, and 7
	// (full_name, milestone, day) keys held an OPEN and a CLOSED row at one
	// 00:00, 7 of the 9 closes stored. On all 7 the CLOSED row equals the
	// next day's row field by field, and no milestone ever reopened, so the
	// closed row is the day's last reading; but CLOSED sorts before OPEN, so
	// the fold is told the order. GitHub serves today's state of a
	// milestone and no day's progress, so a clear and a refill would lose
	// the 88 days.
	{
		ID: "2.12.0/gh_milestone/state", Release: release2120,
		Measurement: "gh_milestone", Kind: Reshape,
		OldTags: []string{"state"}, Families: []string{"planning"},
		Account: "owner", Item: []string{"full_name", "milestone"}, Reach: Current,
		Carry: map[string]string{"state": "milestone_state"},
		Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
		Why: "state was a tag on a row rewritten all day, so a milestone closed after the day's first " +
			"pass was written under both states at one 00:00 (7 days here); it is the field " +
			"milestone_state now, each row rewritten where it is and a doubled day kept as closed, " +
			"since GitHub serves today's state and no day's",
	},
	// No tag changes: tagged_versions keeps its name and what it counts
	// changes. Measured on 2026-12-14 against production and GitHub:
	// ghchronicle counted 23 for its 22 tagged versions, and
	// gitlab-mcp-server, 735 versions, read 35 in a sweep and 67 in the
	// backfill of that morning.
	// The same tag on the inbox: whether a thread's repository is private,
	// on a row dated at the thread's last update, so a repository made
	// public wrote every thread of it read again under the other value.
	// Measured on 2026-12-15 against production: 4 seconds stored twice,
	// once each way, 3 of jmrplens/portainer-mcp (the repository of the
	// days above) and 1 of kleidos-dev/boards, 8 rows each counting one
	// thread. Current, since the inbox lists a thread for three months only.
	// The two rows of a doubled second are one thread, and the fold that
	// makes them one row counts both, as the store counted them before: a
	// thread read again in the window rewrites its second with one.
	{
		ID: "2.12.0/gh_notification/private", Release: release2120,
		Measurement: "gh_notification", Kind: Reshape,
		OldTags: []string{"private"}, Families: []string{"notifs"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"private": "repo_private"}, CarryBool: []string{"repo_private"},
		Why: "private was a tag, and a repository whose visibility changes writes every thread of it read " +
			"again under the other value, both kept at one instant (4 seconds here, 3 of " +
			"jmrplens/portainer-mcp); it is the field repo_private now, each row rewritten where it is, " +
			"since the inbox no longer lists a thread past three months",
	},
	{
		ID: "2.12.0/gh_package/tagged_versions", Release: release2120,
		Measurement: "gh_package", Kind: Value,
		Families: []string{"profile"}, Account: "user", Reach: Current,
		Why: "tagged_versions counted container tags, latest included, and only on the versions the pass's walk " +
			"reached, so a package past five hundred versions read one count in a sweep and another in a backfill " +
			"(35 and 67 here); since 2.12.0 it counts versions that carry a tag, remembered past the walk, and the " +
			"rows before it are kept as they are",
	},
	{
		ID: "2.12.0/gh_package_version/tag_visibility", Release: release2120,
		Measurement: "gh_package_version", Kind: Identity,
		OldTags: []string{"tag", "visibility"}, Families: []string{"profile"},
		Account: "user", Item: []string{"user", "type", "package"}, Reach: Whole,
		// Whole holds because the whole copy is carried: GitHub lists no
		// version deleted from a package, and a moved tag is listed only on
		// the version it names now. Measured on 2026-12-14: the 185 stored
		// versions were the 185 GitHub lists with a tag, and 7 of the 64
		// latest rows named the version that carries it.
		Carry:    map[string]string{"tag": "version_tags", "visibility": "package_visibility"},
		CarryAll: true,
		Unserved: "versions deleted from a package since they were read, and the tags they carried",
		Why: "tag held one container tag of a version, so a version tagged twice was two rows at one instant and a " +
			"tag GitHub moves, latest to each new release, stayed on every version it had named (57 of 64 latest " +
			"rows here); a version is one row now, with every tag it carries in version_tags, and the package's " +
			"visibility is the field package_visibility",
	},
	{
		ID: "2.12.0/gh_pull_request/author", Release: release2120,
		Measurement: "gh_pull_request", Kind: Reshape,
		OldTags: []string{"author"}, Families: []string{"issues"}, Account: "owner",
		Item: []string{"full_name", "number"}, Reach: Current,
		Carry: map[string]string{"author": "author_login"},
		Why: "author was a tag, and a pull request whose author renamed the account is two rows at one " +
			"instant once read again; the number names it, and the login is the field author_login",
	},
	{
		ID: "2.12.0/gh_pull_request_review/author_reviewer", Release: release2120,
		Measurement: "gh_pull_request_review", Kind: Reshape,
		OldTags: []string{"author", "reviewer"}, Families: []string{"issues"}, Account: "owner",
		After: "2.12.0/gh_pull_request_review/instant", Reach: Current,
		Carry: map[string]string{"author": "author_login", "reviewer": "reviewer_login"},
		Why: "author and reviewer were tags holding logins, which a renamed account changes; each review has " +
			"its own instant now, and both logins are fields",
	},
	// Measured on 2026-12-14: 6 pairs of reviews of one pull request in one
	// second, two review bots each, and all 13,592 stored review rows carry
	// a url ending in #pullrequestreview-<id>, the review's databaseId.
	{
		ID: "2.12.0/gh_pull_request_review/instant", Release: release2120,
		Measurement: "gh_pull_request_review", Kind: Instant, Moved: "review_id", MovedFrom: "url",
		Families: []string{"issues"}, Account: "owner", Reach: Current,
		Why: "two reviews of one pull request submitted in the same second were kept apart only by the " +
			"reviewer's login (six pairs of review bots here); each review now has an instant of its own " +
			"inside that second, taken from its id",
	},
	// One second's entries of one activity, a row per actor until now, are
	// folded by the measurement's rule in Settle (sink.foldRules), as the
	// reshape folds the stored rows: events added up, every actor joined, and
	// every branch kept, in the order of the actors. Measured on 2026-12-14:
	// no second of production's 30,173 rows folds.
	{
		ID: "2.12.0/gh_repo_activity/actor", Release: release2120,
		Measurement: "gh_repo_activity", Kind: Reshape,
		OldTags: []string{"actor"}, Families: []string{"activity"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"actor": "actor_login"},
		Why: "actor was a tag holding a login, which a renamed account changes; one second's entries of one " +
			"activity are one row, events counting them and actor_login naming every actor",
	},
	{
		ID: "2.12.0/gh_review_thread/author", Release: release2120,
		Measurement: "gh_review_thread", Kind: Reshape,
		OldTags: []string{"author"}, Families: []string{"issues"}, Account: "owner",
		Item: []string{"full_name", "thread"}, Reach: Current,
		Carry: map[string]string{"author": "author_login"},
		Why:   "author was a tag holding a login, which a renamed account changes; the thread's id names it",
	},
	{
		ID: "2.12.0/gh_rule_failure/actor", Release: release2120,
		Measurement: "gh_rule_failure", Kind: Reshape,
		OldTags: []string{"actor"}, Families: []string{"rulesets"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"actor": "actor_login"},
		Why: "actor was a tag holding the pusher's login, which a rename changes; the failures of one second " +
			"are one row that counts them and joins their pushers, and the login is the field actor_login",
	},
	{
		ID: "2.12.0/gh_rule_suite/actor", Release: release2120,
		Measurement: "gh_rule_suite", Kind: Reshape,
		OldTags: []string{"actor"}, Families: []string{"rulesets"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"actor": "actor_login"},
		Why: "actor was a tag holding the pusher's login, which a rename changes; the suites of one second are " +
			"one row that counts them and joins their pushers, and the login is the field actor_login",
	},
	{
		ID: "2.12.0/gh_sponsorship/sponsorable", Release: release2120,
		Measurement: "gh_sponsorship", Kind: Reshape,
		OldTags: []string{"sponsorable"}, Families: []string{"account"}, Account: "user", Reach: Current,
		Carry: map[string]string{"sponsorable": "party"},
		Why: "sponsorable was a tag holding the other party's login, or private, and both a rename and a " +
			"change of privacy wrote the sponsorship again beside itself; it is the field party now, and " +
			"the sponsorships of one second (a bulk sponsorship) are one row that counts them and names " +
			"every party",
	},
	{
		ID: "2.12.0/gh_star/user", Release: release2120,
		Measurement: "gh_star", Kind: Reshape,
		OldTags: []string{"user"}, Families: []string{"stars"}, Account: "owner", Reach: Current,
		Carry: map[string]string{"user": "stargazer"},
		Why: "user was a tag holding the stargazer's login, and an account renamed is a second row of its star " +
			"at the same instant (four here); the login is the field stargazer now, and two stars given to " +
			"one repository in one second are one row that counts them and names both stargazers, by each " +
			"stargazer's id",
	},
	{
		ID: "2.12.0/gh_workflow_run/actor", Release: release2120,
		Measurement: "gh_workflow_run", Kind: Reshape,
		OldTags: []string{"actor"}, Families: []string{"actions"}, Account: "owner",
		After: "2.10.0/gh_workflow_run/instant", Reach: Current,
		Carry: map[string]string{"actor": "actor_login"},
		Why: "actor was a tag holding the triggering account's login, which a rename changes; each run has its " +
			"own instant since 2.10.0, and the login is the field actor_login",
	},
}

// noteOnly says whether nothing can ever apply the change: rows that cannot
// be told apart, or history GitHub no longer serves, are only spoken about.
//
// A move, a prune and a reshape are neither: their rows are told apart by
// their time, or rewritten where they are, and they read nothing again, so
// how much GitHub still serves is no bound on them.
func (m Migration) noteOnly() bool {
	return m.Kind == Value || m.Kind == Identity && m.Reach == Current
}

// reshapeSpec is what a store is asked to rewrite of a Reshape entry: the old
// tags and their carries, the fold of the measurement, the tags this release
// writes, which are the new identity, and the spool InfluxDB 3 writes every
// row to first beside the state file.
func (m Migration) reshapeSpec(cfg *config.Config) teardown.ReshapeSpec {
	tags, _ := Tags(m.Measurement)
	tags = slices.DeleteFunc(slices.Clone(tags), func(t string) bool { return slices.Contains(m.OldTags, t) })
	spec := teardown.ReshapeSpec{
		Measurement: m.Measurement, OldTags: m.OldTags, Carry: m.Carry, CarryBool: m.CarryBool, Order: m.Order,
		Fold: m.fold(), Tags: tags, Steps: []string{m.ID},
	}
	if cfg != nil {
		spec.Spool = cfg.ReshapeFile(m.Measurement)
	}
	return spec
}

// fold is how a Reshape entry folds the rows of one new identity: the
// measurement's rule where Settle folds it, so that a row the reshape wrote
// and a row a sweep writes since agree, or nothing, which picks one row.
func (m Migration) fold() teardown.ReshapeFold {
	if r, ok := sink.FoldRuleOf(m.Measurement); ok {
		return teardown.ReshapeFold{
			Count: r.Count, Summed: r.Summed, Largest: r.Largest, AnyTrue: r.AnyTrue,
			Joined: r.Joined, Concat: r.Concat, ConcatBy: r.ConcatBy,
		}
	}
	return teardown.ReshapeFold{}
}

// folds says whether the rows of one new identity are folded rather than one
// of them picked.
func (m Migration) folds() bool {
	_, settled := sink.FoldRuleOf(m.Measurement)
	return settled
}

// spec is what a store is asked about an Instant entry, and how a store
// moved writes its rows back: with the tags this release writes, and the
// spool InfluxDB 3 writes every row to first beside the state file.
func (m Migration) spec(cfg *config.Config) teardown.MoveSpec {
	tags, _ := Tags(m.Measurement)
	spec := teardown.MoveSpec{Measurement: m.Measurement, Moved: m.Moved, MovedFrom: m.MovedFrom, Tags: tags}
	if cfg != nil {
		spec.Spool = cfg.MoveFile(m.Measurement)
	}
	return spec
}

// writtenBy says whether a store first written by release was written in the
// new shape. An unknown release, "" or one that does not parse, says no.
func (m Migration) writtenBy(release string) bool {
	return compareRelease(release, m.Release) >= 0
}

// compareRelease orders two release numbers, major.minor.patch, and treats
// anything after the patch (a pre-release, a build) as that patch. A number
// that does not parse sorts before every release, which is what an unknown
// writer has to be read as: older than whatever is asked about.
func compareRelease(a, b string) int {
	pa, okA := parseRelease(a)
	pb, okB := parseRelease(b)
	switch {
	case !okA && !okB:
		return 0
	case !okA:
		return -1
	case !okB:
		return 1
	}
	return slices.Compare(pa, pb)
}

// parseRelease reads the three numbers of a release, with or without a
// leading v.
func parseRelease(s string) ([]int, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	parts := strings.SplitN(s, ".", 3)
	if len(parts) != 3 {
		return nil, false
	}
	// The patch may carry a suffix: 2.6.2-rc.1 or 2.6.2+dirty.
	if i := strings.IndexFunc(parts[2], func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		parts[2] = parts[2][:i]
	}
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}
