package sink

import (
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Summarize turns the collectors' dated points into the far smaller set of
// current-state gauges that Prometheus can hold.
//
// The two stores want opposite things. InfluxDB keeps a row per fact, dated
// when the fact happened: one row per star, per pull request, per workflow run.
// Prometheus keeps a series per label combination and stamps every sample at
// scrape time, so feeding it the same rows would both lose the dates and
// create a series per star that never changes again.
//
// So each measurement gets a rule saying how to reduce it:
//
//   - keepLast: a snapshot. The most recent point per label set wins.
//   - sum: a window. Every row in the batch is added up, which is what makes
//     "views over GitHub's 14-day window" a single number. A row is what a
//     store would keep, so a point offered twice is added once: see rows. A
//     rate every row repeats, a price, is the highest of them: see highest.
//   - count: dated items. The points become a count plus the mean of each of
//     their numeric fields, so "how many pull requests merged and how long they
//     took" survives as two gauges instead of four hundred series. Each mean is
//     over the points that carried the field, not over the whole series: see
//     reduced.
//   - skip: history that has no honest current value at all.
//
// Anything not named here is skipped rather than guessed at, so a new collector
// cannot quietly flood an exporter with per-item series. That silence is safe
// but it is not free: a measurement nobody names here reaches InfluxDB and
// never reaches Prometheus or OTLP, with no error anywhere. Six of them did.
// TestEveryMeasurementHasAReductionRule reads the collectors' own source and
// fails when one is missing, so the choice has to be made rather than skipped
// into.
type reduce int

const (
	skip reduce = iota
	keepLast
	sum
	count
)

type rule struct {
	mode reduce
	// keep lists the tags that survive. Everything else is dropped, which is
	// what collapses the series count.
	keep []string
	// as renames the measurement when the reduction changes what it means:
	// counting pull requests is not the same thing as a pull request.
	as string
	// labels lists fields the reduction reads as labels, beside the tags in
	// keep. A value that moves after the fact, an alert's state or whether a
	// discussion has its answer, is a field in every store that keys a row by
	// its tags and its time: as a tag it opened a second series at the same
	// instant the moment it changed, and the stale row sat beside the new one
	// for ever. Here every gauge is stamped at the sweep and nothing is keyed
	// by the past, so the same value can be a label without a row ever
	// doubling, and it has to be one for "alerts by state" to exist at all.
	// That holds for a count, whose running total is the history, and a
	// label there is a series of its own on purpose. For a reading kept a
	// label is a value of the series and not its key (currentKey): the
	// newest point replaces the series, labels and all, so a milestone that
	// closes replaces its open series rather than leaving it republished by
	// the OTLP sink with its numbers frozen. A range query still sees both
	// series over the change, so a keepLast rule takes one only where its
	// panel reads the newest value (TestAReadingKeptCarriesNoLabelThatMoves):
	// gh_contributor's login and markers, and gh_milestone's state.
	labels []string
	// labelAs names, for a field in labels, the label it is published as
	// when that is not the field's own name: a tag a reshape made a field
	// takes a new name in the stores, since a store that holds the tag column
	// refuses a field of that name, and keeps the label it had here, so no
	// Prometheus series changes name at the upgrade and no panel reading it
	// loses its history. gh_commit's commit_author is still the label author
	// and gh_milestone's milestone_state the label state.
	labelAs map[string]string
	// flags lists boolean fields read as a label only when true, a marker on
	// the few rows it sets apart: false and absent are one series. As a label
	// of each value, the field a release adds would give every series it
	// does not mark a label it did not have, a new series in Prometheus for
	// every one the exporter served before the upgrade.
	flags []string
	// absentIsZero lists the fields whose absence is itself an answer, no or
	// none, rather than a value nobody knows. Every other field is averaged
	// over the points that carried it, which would make the mean of a marker
	// written only on a merge 1.0 wherever anything merged; these are
	// averaged over every point in the series, which is what makes that mean
	// the share merged. gh_external_contribution's `merged` is that marker,
	// and gh_fork writes `advanced` only beside a push date, which a fork
	// never pushed to does not have; the dashboards read the mean of each as
	// a share of every contribution and of every fork.
	absentIsZero []string
	// unless leaves out a point that says the item is no longer there, which
	// counted would be one more item: gh_fork's row of a fork gone, listed
	// false, would add the fork to the count of a process that never saw it
	// listed, after a restart or in every -once, as a fork gained the day it
	// was deleted.
	unless func(Point) bool
	// highest lists the fields a sum takes the largest of rather than adding
	// up: a rate that each row repeats rather than a quantity each row adds
	// to. The billing report prices every row of a SKU, one row per
	// repository and day, and added up the price of Linux minutes read 0.024
	// over three days where the row stores' MAX reads 0.008, so the
	// Prometheus Price column showed the price times the days billed.
	highest []string
}

// The three tags that name a repository travel together wherever a rule keeps
// one, the way gh_repo has always kept them. The short name is not an identity:
// four of these reduce measurements that hold other people's repositories as
// well as the account's own, and two owners can name a repository the same
// thing, which by `repo` alone collapses into one series that is the sum of
// two, or for a snapshot the newer of the two readings. They cost no extra
// series, since each of the three is decided by the others, and they let a
// panel group by whichever one it means. Until 2.6.1 forty-six rules kept `repo`
// alone, so alice/x and acme/x were one series before any query ran, and the
// two comment counts kept no repository at all, which drew every repository
// as one row in the tables that list them per repository.
// TestEveryRuleThatNamesARepositoryNamesItInFull holds the rules to it.
var promRules = map[string]rule{
	// Account-wide snapshots.
	"gh_account":             {mode: keepLast, keep: []string{"user"}},
	"gh_org":                 {mode: keepLast, keep: []string{"org"}},
	"gh_contributions_total": {mode: keepLast, keep: []string{"user"}},
	"gh_contribution_repo":   {mode: keepLast, keep: []string{"user", "owner", "repo", "full_name", "kind"}},
	"gh_social_account":      {mode: keepLast, keep: []string{"user", "provider"}},
	"gh_achievement":         {mode: keepLast, keep: []string{"user", "achievement"}},
	// The progress beside each badge: a daily snapshot like the badge, and
	// the newest row per badge is the whole answer.
	"gh_achievement_progress": {mode: keepLast, keep: []string{"user", "achievement"}},
	"gh_package":              {mode: keepLast, keep: []string{"user", "package", "type", "visibility"}},
	"gh_gist":                 {mode: keepLast, keep: []string{"user", "gist", "public"}},

	// What an organization allows, and what each app installed on it may do
	// and each of its secrets, all daily snapshots: the newest reading is
	// the one that means anything. Their words carry no series, the app's
	// selection of repositories included: a label of a reading kept is a
	// second series the moment an owner changes it in place, and the OTLP
	// sink republishes every series it has sent for as long as it runs, so
	// the old one would stand beside the new with its numbers frozen.
	"gh_org_policy": {mode: keepLast, keep: []string{"org"}},
	"gh_org_app":    {mode: keepLast, keep: []string{"org", "app"}},
	"gh_org_secret": {mode: keepLast, keep: []string{"org", "kind", "secret"}},
	// Installations, dated when each was made, counted rather than kept: a
	// gauge per organization of the apps ever installed on it, where keepLast
	// would publish a series per installation that can never move again.
	"gh_org_installation": {mode: count, as: "gh_org_installations", keep: []string{"org"}},

	// The profile's standing furniture. The collector stamps all of it now,
	// so the newest reading is the only one that means anything: which
	// repositories are pinned and where, which badges the account wears, and
	// what the sponsors page earns and is owed.
	"gh_pinned_item":      {mode: keepLast, keep: []string{"user", "owner", "repo", "full_name"}},
	"gh_profile_flag":     {mode: keepLast, keep: []string{"user", "flag"}},
	"gh_sponsors_listing": {mode: keepLast, keep: []string{"user"}},
	// Tiers are inventory rather than a stream. The collector anchors them to
	// the start of the UTC day so two sweeps converge on one row per tier;
	// counted, the same eight tiers would be eight more every day forever.
	"gh_sponsors_tier": {mode: keepLast, keep: []string{"user", "tier"}},
	// The lists the stars given are filed into: a daily snapshot anchored
	// like the tiers, so the newest reading per list is the whole answer.
	"gh_star_list": {mode: keepLast, keep: []string{"user", "list"}},
	// The repositories the outbound contributions went to, stamped at the
	// sweep, so the newest reading is the whole answer, the way
	// gh_pinned_item's is: a series per repository the account has worked
	// in, which grows only as the account reaches a new one.
	"gh_upstream_repo": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},

	// Repository snapshots.
	"gh_repo": {mode: keepLast, keep: []string{
		"owner", "repo", "full_name", "language", "visibility", "license",
		"archived", "fork", "default_branch",
	}},
	"gh_repo_language":  {mode: keepLast, keep: []string{"owner", "repo", "full_name", "language"}},
	"gh_repo_topic":     {mode: keepLast, keep: []string{"owner", "repo", "full_name", "topic"}},
	"gh_repo_community": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},
	"gh_workflow":       {mode: keepLast, keep: []string{"owner", "repo", "full_name", "workflow", "state"}},
	// These two, gh_release and the two alert counts are what the dashboards
	// add up across repositories, into the cache and artifact bytes, the
	// downloads and the open alerts: by `repo` alone two owners' repositories
	// of one name were one series, the newer reading replaced the other's,
	// and the sum lost it.
	"gh_actions_cache":  {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},
	"gh_artifact_total": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},
	// How many runs a repository has ever had. The walk only ever sees the
	// newest few hundred, so this is a current total in its own right, the
	// twin of gh_artifact_total above it.
	"gh_workflow_run_total": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},
	"gh_release":            {mode: keepLast, keep: []string{"owner", "repo", "full_name", "tag", "draft", "prerelease"}},

	// Security, which is a current state by definition.
	"gh_dependabot_alert":    {mode: keepLast, keep: []string{"owner", "repo", "full_name", "severity", "ecosystem"}},
	"gh_code_scanning_alert": {mode: keepLast, keep: []string{"owner", "repo", "full_name", "severity", "tool"}},
	"gh_security_feature":    {mode: keepLast, keep: []string{"owner", "repo", "full_name", "feature"}},

	// Windows that only mean anything added up.
	"gh_traffic":          {mode: sum, keep: []string{"owner", "repo", "full_name", "kind"}},
	"gh_traffic_referrer": {mode: sum, keep: []string{"owner", "repo", "full_name", "referrer"}},
	"gh_billing_usage": {
		mode: sum, keep: []string{"product", "sku", "unit", "owner", "repo", "full_name"},
		highest: []string{"price_per_unit"},
	},
	"gh_org_billing_usage": {
		mode: sum, keep: []string{"org", "product", "sku", "unit", "owner", "repo", "full_name"},
		highest: []string{"price_per_unit"},
	},
	// The same money as the bill's AI credit lines, split by model; a panel
	// reads one or the other, never both added up.
	"gh_ai_credit_usage": {
		mode: sum, keep: []string{"product", "sku", "model", "unit"},
		highest: []string{"price_per_unit"},
	},
	"gh_org_ai_credit_usage": {
		mode: sum, keep: []string{"org", "product", "sku", "model", "unit"},
		highest: []string{"price_per_unit"},
	},
	// The same split of the bill's premium request lines, a history that
	// ended when GitHub moved to AI credits on 2026-06-01: no sweep since
	// reads a day of it, so a window's sum would be zero on every one of
	// them, and the rows arrive only from a backfill, years in one batch.
	"gh_premium_request_usage":     {mode: skip},
	"gh_org_premium_request_usage": {mode: skip},
	// What each budget of an organization's bill is now, a daily snapshot.
	"gh_org_budget": {mode: keepLast, keep: []string{"org", "budget", "product", "scope", "entity"}},

	// Dated items, reduced to a count and the mean of their numbers.
	"gh_pull_request": {mode: count, as: "gh_pull_requests", keep: []string{"owner", "repo", "full_name", "state"}},
	"gh_issue":        {mode: count, as: "gh_issues", keep: []string{"owner", "repo", "full_name", "state"}, labels: []string{"resolution"}},
	// resolution is kept because closed says nothing about how: an issue
	// finished and an issue abandoned are the same tag without it, and a
	// mean time to close that mixes them answers a question nobody asked.
	"gh_workflow_run": {
		mode: count, as: "gh_workflow_runs",
		keep: []string{"owner", "repo", "full_name", "workflow", "conclusion"},
		// A run that ran no job, which a failure nobody approved is, counts
		// as neither a success nor a failure, and the dashboards need it
		// apart to say so.
		flags: []string{"jobless"},
		// A run lists the pull requests it ran for only when there are
		// any, so a run without the field ran for none.
		absentIsZero: []string{"pull_requests"},
	},
	"gh_workflow_job": {
		mode: count, as: "gh_workflow_jobs",
		keep: []string{"owner", "repo", "full_name", "job_name", "conclusion"},
	},
	"gh_star":         {mode: count, as: "gh_stars_gained", keep: []string{"owner", "repo", "full_name"}},
	"gh_event":        {mode: count, as: "gh_events", keep: []string{"type"}},
	"gh_notification": {mode: count, as: "gh_notifications", keep: []string{"reason", "subject_type"}},
	"gh_discussion":   {mode: count, as: "gh_discussions", keep: []string{"owner", "repo", "full_name", "category"}, labels: []string{"has_answer"}},
	// A sponsorship is a payment, dated when the money moved, and it is the
	// only dated record of it: gh_account.sponsoring counts as of now and
	// says neither when nor to whom. It reduces the way a star does, so
	// increase() can answer "sponsorships this month". Direction survives
	// because money out and money in are not the same series; the other
	// party does not, or every sponsor would be a series of its own.
	"gh_sponsorship": {mode: count, as: "gh_sponsorships", keep: []string{"user", "direction"}},
	// An activity of a sponsorship, dated when it happened: counted per
	// action, so increase() can answer "sponsorships canceled this year".
	// The other party is a field and is dropped, as gh_sponsorship drops it.
	"gh_sponsors_activity": {mode: count, as: "gh_sponsors_activities", keep: []string{"user", "direction", "action"}},
	// A task of Copilot's cloud agent, dated when it was created. Counted so
	// increase() can say how many were started in a range, and its state is
	// a label, since it moves for days after the row's date and a field is
	// what the stores that key by time keep it as.
	"gh_agent_task": {mode: count, as: "gh_agent_tasks", keep: []string{"user"}, labels: []string{"state"}},

	// History with no current value: the calendar, the weekly commit series,
	// the daily star history, per-day traffic paths, per-artifact rows and the
	// per-step timings.
	//
	// The star history in particular cannot be counted the way gh_star is. A
	// day's row is a number of stars, which a distinct-item count would weigh
	// as one; an unstar lowers a past day, which total would read as a counter
	// reset; and the first read would put years into a single increase().
	// github_repo_stars, from gh_repo, is already every repository's current
	// count, whether or not the token may read the list.
	"gh_contribution_day": {mode: skip},
	"gh_commits_week":     {mode: skip},
	"gh_star_day":         {mode: skip},
	"gh_traffic_path":     {mode: skip},
	"gh_artifact":         {mode: skip},
	"gh_workflow_step":    {mode: skip},

	// Two more that are skipped for size rather than meaning, measured on an
	// account with 18 repositories and 132 releases: the punch card is one
	// series per repository, weekday and hour (1,217 of them) and the release
	// assets one per file ever published (1,216). Both are distributions the
	// InfluxDB dashboard draws properly; as gauges they would be four fifths
	// of the exporter's whole output. gh_release keeps the per-release
	// download counts, which is what the assets were being read for.
	"gh_commit_punchcard": {mode: skip},
	"gh_release_asset":    {mode: skip},

	// The publication date of every container tag is history; the count of
	// them is already a field on gh_package.
	"gh_package_version": {mode: skip},
	// So is the publication date of every release, and gh_release already
	// serves a series per release, so how many there are is a count of
	// those.
	"gh_release_published": {mode: skip},
	// And so is the date every git tag was set: a tag moved is a new row
	// where it was set again, so there is no current value to reduce it to,
	// and gh_repo_total already counts the tags of each repository.
	"gh_tag": {mode: skip},
	// An advisory's rows are dated when it was published or closed, or are
	// a daily snapshot while it waits, and whether the store already holds
	// one is a question about the past: the exporter cannot answer it, and
	// a count of reports is not a rate anyone watches.
	"gh_repo_advisory":     {mode: skip},
	"gh_advisory_reported": {mode: skip},
	"gh_advisory_fix":      {mode: skip},

	// Text, not a number. It goes to a log store.
	"gh_job_log": {mode: skip},

	"gh_webhook":          {mode: keepLast, keep: []string{"owner", "repo", "full_name", "hook", "host", "active"}},
	"gh_webhook_delivery": {mode: count, as: "gh_webhook_deliveries", keep: []string{"owner", "repo", "full_name", "hook", "ok", "code"}},
	"gh_ruleset":          {mode: keepLast, keep: []string{"owner", "repo", "full_name", "ruleset", "enforcement"}},
	// Every saved version of a ruleset, dated when it was saved. Counted,
	// because the changelog is the history gh_ruleset.days_since_change only
	// summarizes, and a series per version id would never move again.
	"gh_ruleset_version": {mode: count, as: "gh_ruleset_versions", keep: []string{"owner", "repo", "full_name", "ruleset", "actor_type"}},
	// Every push the rules did not simply let through, and every rule it
	// failed, dated when it was pushed. Counted, like the versions: a series
	// per suite would never move again, and "bypassed how often, by whom, of
	// which rule" is the question. A ruleset is kept by its id, and its name
	// rides along as a label, as every gauge is stamped at the sweep: a
	// rename moves the label on the next sweep and leaves no row behind.
	// Who pushed is the field actor_login since 2.12.0, published under the
	// label it had as a tag, so no series changes at the upgrade.
	"gh_rule_suite": {
		mode: count, as: "gh_rule_suites", keep: []string{"owner", "repo", "full_name", "result", "ref_type"},
		labels: []string{"actor_login"}, labelAs: map[string]string{"actor_login": "actor"},
	},
	"gh_rule_failure": {mode: count, as: "gh_rule_failures", keep: []string{"owner", "repo", "full_name", "result", "source", "ruleset_id", "rule_type"}, labels: []string{"ruleset_name"}},
	"gh_environment":  {mode: keepLast, keep: []string{"owner", "repo", "full_name", "environment"}},
	"gh_deploy_key":   {mode: keepLast, keep: []string{"owner", "repo", "full_name", "key", "read_only"}},

	// Added with the coverage audit. The per-item ones become counts, the
	// standing ones keep their newest value, and the pure history is skipped.
	// The reviewer is the field reviewer_login since 2.12.0, published
	// under the label it had as a tag.
	"gh_pull_request_review": {
		mode: count, as: "gh_reviews", keep: []string{"owner", "repo", "full_name", "bot", "self"},
		labels: []string{"review_state", "reviewer_login"}, labelAs: map[string]string{"reviewer_login": "reviewer"},
	},
	// The gate's verdict is a field, since it lands after the commit's own
	// date; the dashboard's "commits by gate state" reads it as a label.
	"gh_commit": {
		mode: count, as: "gh_commits", keep: []string{"owner", "repo", "full_name", "signature"},
		labels: []string{"gate", "commit_author"}, labelAs: map[string]string{"commit_author": "author"},
	},
	"gh_repo_activity":          {mode: count, as: "gh_repo_activities", keep: []string{"owner", "repo", "full_name", "activity"}},
	"gh_code_scanning_analysis": {mode: count, as: "gh_code_scanning_analyses", keep: []string{"owner", "repo", "full_name", "tool"}},
	// A fork of an account GitHub hides is listed by REST and not counted by
	// GitHub: marked, so a panel can leave it out, and nothing else gains a
	// label. The row of a fork gone is no fork and is left out; a fork deleted
	// stays counted by the exporter that saw it listed, which cannot take a
	// count back.
	"gh_fork": {
		mode: count, as: "gh_forks_seen", keep: []string{"owner", "repo", "full_name"},
		flags: []string{"hidden"}, absentIsZero: []string{"advanced"},
		unless: func(p Point) bool { return p.Fields["listed"] == false },
	},
	// The language is kept because "Languages starred" groups by it, and
	// without it the grouping was one series with no label, which the bar
	// chart refused. It is bounded by the languages GitHub recognizes, a
	// series per language the account has starred in; the repository is not
	// kept, since that is a series per star. A field since 2.10.0, since
	// GitHub detects a language again after the star, and a label here as
	// every gauge is stamped at the sweep; the label is called what the field
	// is, and the panel maps the old label onto it.
	"gh_star_given":            {mode: count, as: "gh_stars_given", keep: []string{"user"}, labels: []string{"repo_language"}},
	"gh_external_contribution": {mode: count, as: "gh_external_contributions", keep: []string{"user", "owner", "repo", "full_name"}, absentIsZero: []string{"merged"}},
	// The severity is a field since 2.9.0, for the reason the state is: an
	// advisory re-rated after the alert was raised made it two rows. The
	// label is called what the field is.
	"gh_dependabot_alert_item": {mode: count, as: "gh_dependabot_alerts", keep: []string{"owner", "repo", "full_name"}, labels: []string{"alert_state", "alert_severity"}},
	"gh_label":                 {mode: keepLast, keep: []string{"owner", "repo", "full_name", "label"}},
	// A milestone's state is a field since 2.12.0, a value of its series
	// here: the newest reading replaces the series, so a milestone closed
	// while the process runs is one series, closed, and the label keeps
	// its name.
	"gh_milestone": {
		mode: keepLast, keep: []string{"owner", "repo", "full_name", "milestone"},
		labels: []string{"milestone_state"}, labelAs: map[string]string{"milestone_state": "state"},
	},
	"gh_contribution_year": {mode: keepLast, keep: []string{"user", "year"}},

	// Lifetime counts, which are already one row each: the exporter serves
	// them as they are. This is the one family that needs no reduction,
	// because it was built to be read without one.
	"gh_account_total": {mode: keepLast, keep: []string{"user"}},
	"gh_repo_total": {mode: keepLast, keep: []string{
		"owner", "repo", "full_name", "visibility", "archived", "fork",
	}},
	"gh_rate_limit": {mode: keepLast, keep: []string{"resource"}},
	// The sweep's report on itself, which is a snapshot by construction: one
	// row per family per sweep and one per repository it could not collect,
	// all of them stamped at the sweep, so the newest is the whole answer.
	// Every tag is kept, `reason` included, because the question this
	// measurement exists to answer is which family failed on which
	// repository and why, and a reduction that dropped any of the three
	// would answer a different one. The three that name the repository
	// travel together as everywhere else, and hold the sentinel on the row
	// that is about a family rather than about a repository.
	"gh_collector_family": {mode: keepLast, keep: []string{
		"family", "scope", "owner", "repo", "full_name", "reason",
	}},
	"gh_repo_policy": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},

	// Code scanning per item, the twin of the Dependabot rule above.
	"gh_code_scanning_alert_item": {mode: count, as: "gh_code_scanning_alerts", keep: []string{"owner", "repo", "full_name", "severity"}, labels: []string{"alert_state"}},
	// Secret scanning per item, the same twin: the state and the validity
	// GitHub checks again are fields on the row and labels here, where a
	// gauge is stamped at the sweep and nothing doubles. The secret type
	// stays out, a label per kind of credential for no panel that reads it.
	"gh_secret_scanning_alert_item": {mode: count, as: "gh_secret_scanning_alerts", keep: []string{"owner", "repo", "full_name"}, labels: []string{"alert_state", "validity"}},
	// Repositories created, including the forks a sweep never discovers.
	"gh_repo_created": {mode: count, as: "gh_repos_created", keep: []string{"user", "fork"}},

	// Comments, wherever they were left. `own` is what separates the work in
	// one's own repositories from the work in everybody else's. Whether a
	// comment is the accepted answer is not a label: it was the tag is_answer
	// until 2.6.1, and a comment accepted while the exporter ran was then an
	// item of two series, counted in both. The `answers` field's mean is the
	// share accepted. The repository is kept, since the tables that read these
	// list the comments per repository, and without it every repository was
	// one row: a series per repository commented in, which grows only as the
	// account comments somewhere new.
	"gh_discussion_comment": {mode: count, as: "gh_discussion_comments", keep: []string{"user", "own", "owner", "repo", "full_name"}},
	"gh_issue_comment":      {mode: count, as: "gh_issue_comments", keep: []string{"user", "own", "owner", "repo", "full_name"}},
	// Checks that are not Actions: the gate nothing else in here can see.
	"gh_commit_check": {mode: count, as: "gh_commit_checks", keep: []string{"owner", "repo", "full_name", "app", "conclusion"}},

	// Transitions, which are events rather than state.
	"gh_issue_event": {mode: count, as: "gh_issue_events", keep: []string{"owner", "repo", "full_name", "event", "kind", "bot"}},
	// One row per cache on each ref, its entries already summed by the
	// collector, so the newest per label set is the whole cache and not
	// whichever of its entries came last.
	"gh_actions_cache_entry": {mode: keepLast, keep: []string{"owner", "repo", "full_name", "cache", "ref"}},
	// The account's keys, which are a standing fact with an expiry date.
	"gh_key": {mode: keepLast, keep: []string{"user", "kind", "key"}},

	// The dependency graph: a photograph and a difference.
	"gh_dependency":         {mode: keepLast, keep: []string{"owner", "repo", "full_name", "ecosystem"}},
	"gh_dependency_license": {mode: keepLast, keep: []string{"owner", "repo", "full_name", "license"}},
	"gh_dependency_change":  {mode: sum, keep: []string{"owner", "repo", "full_name", "change", "ecosystem"}},

	// Added with the fourth metrics audit.
	//
	// The standing configuration of a repository, all of it stamped daily or
	// now by its collector, so the newest reading is the only one that means
	// anything. Each keeps the tags that carry the answer and the three that
	// name the repository.
	"gh_security_setting":     {mode: keepLast, keep: []string{"owner", "repo", "full_name", "setting", "status"}},
	"gh_actions_policy":       {mode: keepLast, keep: []string{"owner", "repo", "full_name", "permissions"}},
	"gh_secret":               {mode: keepLast, keep: []string{"owner", "repo", "full_name", "kind", "secret"}},
	"gh_code_scanning_setup":  {mode: keepLast, keep: []string{"owner", "repo", "full_name", "state", "query_suite", "schedule"}},
	"gh_policy_file":          {mode: keepLast, keep: []string{"owner", "repo", "full_name", "file"}},
	"gh_dependabot_ecosystem": {mode: keepLast, keep: []string{"owner", "repo", "full_name", "ecosystem", "interval"}},
	"gh_branch":               {mode: keepLast, keep: []string{"owner", "repo", "full_name", "branch", "is_default"}},
	"gh_branch_protection":    {mode: keepLast, keep: []string{"owner", "repo", "full_name", "pattern"}},
	"gh_ruleset_rule":         {mode: keepLast, keep: []string{"owner", "repo", "full_name", "ruleset", "rule"}},

	// A Pages site is one series per repository, its numbers alone. The
	// certificate's state and how the site is built change in place, a
	// renewal moving bad_authz to approved, and as labels of a gauge each
	// change opened a second series the OTLP sink republishes beside the new
	// one until the process restarts, and the exporter for a day: the site
	// listed twice, once with the alarm already cleared. So does the
	// certificate the site's host serves: its issuer changes with a renewal
	// through another authority or a proxy put in front of the site, and the
	// days it has left change every day, so served_days_left, served_valid
	// and served_by_github are values and served_issuer is text the exporter
	// does not carry.
	// TestAReadingKeptCarriesNoLabelThatMoves holds every keepLast rule to it.
	"gh_pages": {mode: keepLast, keep: []string{"owner", "repo", "full_name"}},
	// A repository's contributors list, a daily snapshot: each contributor's
	// newest count is the whole answer. The login is a label beside the id
	// the row is keyed by, so a panel can name the person, and the two
	// markers set the account and GitHub's apps apart.
	"gh_contributor": {
		mode: keepLast, keep: []string{"owner", "repo", "full_name", "contributor"},
		labels: []string{"login"}, flags: []string{"bot", "own"},
	},

	// Dated items, the same reduction their siblings get.
	//
	// A deployment reduces like a workflow run, and for the same reason: the
	// question is how often this environment is deployed to and how long it
	// takes, not what each individual deployment did. `state` is the stable
	// outcome the collector derives, not the raw enum, which is a field
	// precisely because it moves.
	"gh_deployment": {mode: count, as: "gh_deployments", keep: []string{"owner", "repo", "full_name", "environment"}, labels: []string{"outcome"}},
	// Review threads reduce to the size of the debt and to two shares: how
	// much of it is resolved and how much no longer applies to the current
	// code. Both are integer fields rather than tags, so the mean of each is
	// exactly that share. `bot` stays because a backlog of bot objections
	// reads differently from a backlog of human ones.
	"gh_review_thread": {mode: count, as: "gh_review_threads", keep: []string{"owner", "repo", "full_name", "bot"}},
	// Repositories archived, the dated twin of gh_repo_created. Counted and
	// not kept: every sweep re-emits the whole list, so the count is
	// "repositories ever archived" and stays one gauge per owner, where
	// keepLast would publish one series per archived repository that can
	// never move again.
	"gh_repo_archived": {mode: count, as: "gh_repos_archived", keep: []string{"owner"}},

	// The green calendar split per repository per day. Skipped for the same
	// reason gh_contribution_day is: it is history with no current value, and
	// counting it would mint a Prometheus series per repository per day.
	"gh_contribution_day_repo": {mode: skip},
}

// notAveraged is every field the count reduction publishes no mean of, because
// the number carries no quantity to average.
//
// Two kinds land here. A marker exists only so a point has a field at all, so
// its mean is 1.0 for ever and says nothing `count` has not already said. An
// identifier is worse than saying nothing: the arithmetic mean of a set of
// workflow run ids is a number shaped exactly like a run id that belongs to no
// run, and a reader has no way to tell it from one. gh_deployment published
// `run_id_mean` that way, and gh_workflow_run, gh_workflow_job,
// gh_repo_activity, gh_issue_event, gh_issue, gh_commit and gh_pull_request
// each published one or two of their own.
//
// Keyed by field name and not by measurement, deliberately: an identifier is
// an identifier wherever it is written, and the same name means the same thing
// in every collector here. A future field that genuinely counts something must
// not be given one of these names.
var notAveraged = map[string]bool{
	"events": true, "notifications": true, "starred": true, "present": true,
	// The counters the audit's new per-item measurements carry so that a
	// point always has a field. Their mean is 1.0 for ever.
	"deployments": true, "archived": true,
	// gh_sponsorship carries this so a sponsorship with a hidden tier still
	// has a field. Averaged it is 1.0 for ever, which is what `count` already
	// says honestly.
	"sponsorship": true,
	// gh_sponsors_activity's marker, 1 for every activity, and the other
	// party's id, which names an account and measures nothing.
	"activities": true, "party_id": true,
	// gh_org_installation's marker, and the app it installed, a number GitHub
	// names an app by rather than a quantity.
	"installed": true, "app_id": true,

	// Identifiers. Each is a field rather than a tag because it is unbounded,
	// which is right, and each is there so one row can be joined to another:
	// a job to its run, a commit to the pull request that carried it, a
	// deployment to the workflow run that performed it.
	"run_id": true, "job_id": true, "workflow_id": true, "id": true, "repo_id": true,
	"commit_id": true, "number": true, "pull_request": true,
	// The issue an issue sits under, or zero: a number, not a quantity. It
	// was the tag `parent` until it became a field for moving after the
	// row's date, and a field on a counted measurement is averaged unless
	// named here.
	"parent_issue": true,
	// The "#1483" a run is quoted by: a serial, not a quantity, and its
	// mean is a run number that belongs to no run.
	"run_number": true,
	// The stack a pull request belongs to, which is the stack's own number and
	// not a size: stack_size and stack_position are quantities and keep their
	// means.
	"stack": true,
	// A ruleset version names three things and measures none: the version,
	// the ruleset it belongs to and the actor that saved it. `versions` is
	// its marker.
	"version_id": true, "ruleset_id": true, "actor_id": true, "versions": true,
	// A rule suite is GitHub's serial for one evaluated push, and the two
	// counters are its markers: a row counts more than one only when two
	// suites share its second.
	"suite_id": true, "suites": true, "failures": true,
}

type acc struct {
	measurement string
	mode        reduce
	tags        map[string]string
	fields      map[string]float64
	n           int
	total       int
	newest      time.Time
	last        map[string]any
	// carried is, per field, how many of the n points had a number for it,
	// which is what a mean divides by; absentIsZero is the rule's list of
	// the fields that divide by n instead.
	carried      map[string]int
	absentIsZero []string
}

// Reducer turns batches of dated points into current-state gauges, and
// remembers enough between batches to publish counters.
//
// A stateless reduction can say how many pull requests were in the last sweep
// window. It cannot say how many there have been, and "how many per day" is
// the question a dashboard actually asks. Prometheus answers that from a
// monotonically increasing total and increase(), so the reducer keeps the
// identity of every item it has seen, per reduced label set, and publishes
// the running distinct count as `total`. It resets when the process does,
// which is the counter reset Prometheus is built to handle.
type Reducer struct {
	mu sync.Mutex
	// seen holds, per reduced series key, the identities already counted
	// and how many events each stands for; totals is the sum of those, kept
	// as it goes rather than added up on every point.
	seen   map[string]map[string]int
	totals map[string]int
}

// NewReducer returns an empty reducer.
func NewReducer() *Reducer {
	return &Reducer{seen: map[string]map[string]int{}, totals: map[string]int{}}
}

// Summarize reduces a batch statelessly. Counters are not produced; use a
// Reducer for those.
func Summarize(points []Point) []Point {
	gauges, _ := NewReducer().Reduce(points)
	return gauges
}

// Reduce reduces a batch of points to gauges, and reports how many of the
// points it took. A measurement with no rule, or one whose rule is skip, has
// no honest current value and is left out entirely, so an exporter can say
// what it holds rather than what it was offered.
func (rd *Reducer) Reduce(points []Point) (gauges []Point, taken int) {
	rd.mu.Lock()
	defer rd.mu.Unlock()

	var s series
	distinct, taken := rows(points)
	for _, p := range distinct {
		rd.fold(&s, p)
	}
	return s.gauges(time.Now()), taken
}

// rows is the batch as the stores hold it: one point per identity, the
// measurement, the tags that are set and the time, in the order each identity
// first appeared. InfluxDB, PostgreSQL, Graphite and Elasticsearch each keep a
// point offered twice as one row, so a reduction over the raw batch would
// count, add up or average it twice. Measured on the containerised suite,
// where the fake GitHub answers both months the billing collector reads with
// the same rows: the four row stores showed 214 Actions minutes and the
// exporter 428. Across batches the reduction already agrees with them: a
// gauge is replaced by the next sweep's rather than added to, and total
// remembers identities.
//
// An item is what Key says, not the store's identity alone: the reduction is
// not wrapped in Settle, so it sees each thread, analysis, artifact and rule
// suite a store folds into one row as an item of its own, and each run and job
// at its own instant whatever a store not yet moved receives. Counted by the
// fold's own count, a member that left a second would lower total, which
// increase() reads as a counter reset.
//
// The row takes a field both points carry from the later one and keeps a
// field only the earlier one carried, which is what InfluxDB, PostgreSQL's
// upsert and Graphite's path per field keep. Elasticsearch indexes the later
// point as the whole document, so a field only the earlier one carried is
// gone there, and the union is the answer of the other three.
//
// Taken counts every point with a rule, the repeated ones too, the way a
// store accepts a write that rewrites a row it already has. A point that is
// Past is not taken: a month of commits read again after a restart, with the
// identities this process had counted gone, would raise total by all of them.
func rows(points []Point) (out []Point, taken int) {
	at := map[string]int{}
	for _, p := range points {
		if r, known := promRules[p.Measurement]; !known || r.mode == skip || p.Past || r.unless != nil && r.unless(p) {
			continue
		}
		taken++
		id := Key(p)
		i, seen := at[id]
		if !seen {
			at[id] = len(out)
			out = append(out, p)
			continue
		}
		// The larger of the two is a size hint no sum can overflow, and the
		// union is rarely larger: the two are one row's fields read twice.
		fields := make(map[string]any, max(len(out[i].Fields), len(p.Fields)))
		maps.Copy(fields, out[i].Fields)
		maps.Copy(fields, p.Fields)
		out[i].Fields = fields
	}
	return out, taken
}

// Identity is what makes a point one row in a store: its measurement, the
// tags that are set, and its own time. A tag with an empty value is no tag in
// the line protocol, in PostgreSQL, whose tag column reads the empty string
// either way, and in Elasticsearch's document id. Graphite writes it as the
// node `none`, so there the point with it and the point without it are two
// paths, and the identity is the other three's.
func Identity(p Point) string {
	return p.Measurement + "|" + tagKey(presentTags(p.Tags)) + "@" + strconv.FormatInt(p.Time.UnixNano(), 10)
}

// series is the set of accumulators a reduction is building, in the order each
// one first appeared. The order is kept because the output would otherwise
// depend on map iteration, and a caller comparing two runs would see the same
// gauges shuffled.
type series struct {
	byKey map[string]*acc
	order []string
}

// at returns the accumulator for one reduced series, creating it on the first
// point that lands in it.
func (s *series) at(key, name string, r rule, tags map[string]string) *acc {
	if a, seen := s.byKey[key]; seen {
		return a
	}
	if s.byKey == nil {
		s.byKey = map[string]*acc{}
	}
	a := &acc{
		measurement: name, mode: r.mode, tags: tags,
		fields: map[string]float64{}, carried: map[string]int{}, absentIsZero: r.absentIsZero,
	}
	s.byKey[key] = a
	s.order = append(s.order, key)
	return a
}

// fold adds one point to the series its rule reduces it to. rows has already
// left out every point whose rule is skip or that has none.
func (rd *Reducer) fold(s *series, p Point) {
	r := promRules[p.Measurement]
	name := p.Measurement
	if r.as != "" {
		name = r.as
	}
	tags := keptTags(p.Tags, r.keep)
	// A reading kept is keyed by its kept tags alone: its labels are values
	// of the series, taken from the newest point (see labels).
	key := name + "|" + tagKey(tags)
	promote(tags, p.Fields, r.labels, r.labelAs)
	for _, k := range r.flags {
		if p.Fields[k] == true {
			tags[k] = "true"
		}
	}
	if r.mode != keepLast {
		key = name + "|" + tagKey(tags)
	}

	a := s.at(key, name, r, tags)
	a.n++
	switch r.mode {
	case keepLast:
		if p.Time.After(a.newest) || a.last == nil {
			a.newest, a.last, a.tags = p.Time, p.Fields, tags
		}
	case count:
		a.total = rd.countDistinct(key, p)
		a.addNumbers(p.Fields)
	case sum:
		a.addNumbers(p.Fields, r.highest...)
	}
}

// keptTags is the reduced label set: the tags the rule names and nothing else,
// which is what collapses a series per item into a series per thing.
func keptTags(tags map[string]string, keep []string) map[string]string {
	out := map[string]string{}
	for _, k := range keep {
		if v, ok := tags[k]; ok && v != "" {
			out[k] = v
		}
	}
	return out
}

// promote copies the fields a rule names into the reduced label set, as
// text: a string as it is, a boolean as true or false, a number in decimal,
// each under the label as names for it, or its own name. A field the point
// does not carry, or carries empty, adds no label, the same way keptTags
// treats a tag.
func promote(tags map[string]string, fields map[string]any, labels []string, as map[string]string) {
	for _, k := range labels {
		v, ok := fields[k]
		if !ok {
			continue
		}
		var text string
		switch t := v.(type) {
		case string:
			text = t
		case bool:
			text = strconv.FormatBool(t)
		default:
			if n, isNumber := numeric(v); isNumber {
				text = strconv.FormatFloat(n, 'g', -1, 64)
			}
		}
		if text == "" {
			continue
		}
		if label := as[k]; label != "" {
			tags[label] = text
			continue
		}
		tags[k] = text
	}
}

// LabelFields is, for a measurement, the field each label its rule
// publishes from a field is read from, by label: a field under its own name,
// or under the one labelAs gives it. The dashboards' checker feeds the
// exporter the fields a panel's labels come from through it.
func LabelFields(measurement string) map[string]string {
	r := promRules[measurement]
	out := map[string]string{}
	for _, f := range slices.Concat(r.labels, r.flags) {
		label := f
		if as := r.labelAs[f]; as != "" {
			label = as
		}
		out[label] = f
	}
	return out
}

// currentKey is what a reduced point replaces in a sink that keeps the
// current state, the OTLP sink's republished series and the exporter's page:
// the measurement and its labels, less those a reading kept holds as values
// (see labels). Keyed by every label, a milestone closed while the process
// ran left its open series beside the closed one, republished until a
// restart. A count is keyed by every label, each one a series on purpose.
func currentKey(p Point) string {
	r, known := promRules[p.Measurement]
	if !known || r.mode != keepLast || len(r.labels)+len(r.flags) == 0 {
		return p.Measurement + "|" + tagKey(p.Tags)
	}
	kept := maps.Clone(p.Tags)
	for _, k := range r.labels {
		delete(kept, k)
		delete(kept, r.labelAs[k])
	}
	for _, k := range r.flags {
		delete(kept, k)
	}
	return p.Measurement + "|" + tagKey(kept)
}

// countDistinct remembers this item under its reduced series and reports how
// many distinct items that series has seen since the process started. An item
// is the one rows dedups a batch by, Key: a store's row, or one member of the
// row a store folds several into.
//
// An item that stands for several events counts as that many: gh_repo_activity
// folds the branches one push moved in one second into one row whose `events`
// says how many, because the stores key by tags and time and would have kept
// one of them, and its members have no id GitHub gives to tell them apart by.
// Every other counted measurement writes `events` as 1 or not at all, so
// nothing else changes. The identity is remembered with the newest
// weight it was seen with, so a row rewritten with a larger count corrects
// the total rather than adding to it.
func (rd *Reducer) countDistinct(key string, p Point) int {
	ident := Key(p)
	if rd.seen[key] == nil {
		rd.seen[key] = map[string]int{}
	}
	weight := 1
	if n, ok := IntField(p.Fields["events"]); ok && n > 0 {
		weight = n
	}
	rd.totals[key] += weight - rd.seen[key][ident]
	rd.seen[key][ident] = weight
	return rd.totals[key]
}

// addNumbers adds every numeric field into the running total, and counts the
// point as one that carried it; a field named in highest keeps the largest
// value instead. A string field has no total, so it is passed over rather
// than coerced.
func (a *acc) addNumbers(fields map[string]any, highest ...string) {
	for f, v := range fields {
		n, ok := numeric(v)
		switch {
		case !ok:
			continue
		case slices.Contains(highest, f) && a.carried[f] > 0:
			a.fields[f] = max(a.fields[f], n)
		default:
			a.fields[f] += n
		}
		a.carried[f]++
	}
}

// gauges renders each accumulator as the one point that now stands for it, all
// stamped with the same now: these are current values, and Prometheus and OTLP
// both read them as of the moment they were produced.
func (s *series) gauges(now time.Time) []Point {
	out := make([]Point, 0, len(s.order))
	for _, key := range s.order {
		a := s.byKey[key]
		fields := a.reduced()
		if len(fields) == 0 {
			continue
		}
		out = append(out, Point{Measurement: a.measurement, Tags: a.tags, Fields: fields, Time: now})
	}
	return out
}

// reduced is the accumulator's fields in the shape its mode publishes.
func (a *acc) reduced() map[string]any {
	fields := map[string]any{}
	switch a.mode {
	case keepLast:
		maps.Copy(fields, a.last)
	case count:
		// The count itself, then the mean of each number the items carried.
		// A sum of "seconds to merge" would be meaningless; the average is
		// the thing a maintainer reads.
		//
		// Over the items that carried the number, not over the count. A
		// collector leaves a field out when it has no honest value: a job
		// with no start time has no queue time, and one GitHub stopped
		// serving steps for has no step count. Dividing by the count read
		// every such item as a zero, so a series of jobs half of which had
		// lost their steps published half their mean number of steps. It is
		// also what AVG does with a null in the SQL stores.
		fields["count"] = a.n
		fields["total"] = a.total
		for f, total := range a.fields {
			if notAveraged[f] {
				continue // a marker or an identifier: see notAveraged
			}
			over := a.carried[f]
			if slices.Contains(a.absentIsZero, f) {
				over = a.n
			}
			fields[f+"_mean"] = total / float64(over)
		}
	default:
		for f, total := range a.fields {
			fields[f] = total
		}
	}
	return fields
}

func tagKey(tags map[string]string) string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(tags[k])
		b.WriteByte(',')
	}
	return b.String()
}
