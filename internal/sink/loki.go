package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/httpx"
)

// Loki writes the events, not the numbers.
//
// Some of what GitHub reports is a measurement and some of it is an event. "The
// repository has 283 stars" is a measurement. "Someone starred it at 03:03,
// this release was published, that workflow failed on main, this alert was
// raised" are events: each happened once, at a known moment, and what you want
// later is to read them in order and search them, not to average them.
//
// Metrics stores answer the first kind badly for the second. A log store
// answers it directly, and the two sit side by side in the same Grafana. So
// the measurements go to InfluxDB and Prometheus, and the events come here.
//
// Only measurements with a rule are sent. Everything else is a gauge in
// disguise and would turn the log into a slow, expensive copy of the metrics.
type Loki struct {
	// URL is the push endpoint, for example http://loki:3100/loki/api/v1/push
	URL string
	// TenantID sets X-Scope-OrgID for a multi-tenant Loki.
	TenantID string
	// Labels are added to every stream. Keep them few: Loki indexes labels and
	// a high cardinality label costs far more than a wide log line.
	Labels map[string]string
	Batch  int
	// MaxAge is how far behind an entry may be before it is left out.
	//
	// Two Loki limits make this necessary, and the second is the one that
	// actually bites. `reject_old_samples_max_age` refuses anything older than
	// a week, and half of what this collects is older than that by design: a
	// star from 2020, a pull request from 2024. But Loki also refuses an entry
	// more than its out-of-order window behind the newest entry already in
	// that stream, which is half the ingester's max_chunk_age, one hour by
	// default. Measured against a real Loki 3: once a stream held an entry
	// from 19:14, one from 00:35 the same day came back as "entry too far
	// behind", and against Loki 3.7.7 with its default limits, a stream
	// holding an entry five minutes old took one 55 minutes old and refused
	// one 75 minutes old.
	//
	// So the horizon is applied twice: against the wall clock, and against the
	// newest entry each stream has already been sent. Zero means one hour,
	// which is the default window.
	MaxAge time.Duration

	// Lookback reaches the wall-clock horizon of one stream further back
	// than MaxAge, keyed by kind. An entry dated when the thing happened is
	// first seen by the pass after it, and a stream whose family runs about
	// as often as MaxAge loses whatever happened just after one pass read it
	// by the time the next pass writes. Loki does not refuse such an entry
	// for its age, only for being behind a newer one in the same stream,
	// which the check against what was sent still makes. An entry inside the
	// lookback is sent again by the next pass, the same line at the same
	// instant, and Loki keeps it once: measured against Loki 3.7.7, a line
	// sent again after another line, and again after its chunk was flushed,
	// came back once from a query. A line whose tail moved in between is not
	// the same line: measured against Loki 3.7.7 on 2026-09-28, a merged
	// contribution sent with comments=1 and then comments=2 at the same
	// instant came back as two lines.
	Lookback map[string]time.Duration

	// watermarks remembers the newest entry sent per stream, so the second
	// push is judged by the same rule Loki will judge it by.
	wmMu       sync.Mutex
	watermarks map[string]time.Time

	client *http.Client
}

func NewLoki(url, tenant string, labels map[string]string, batch int, maxAge, timeout time.Duration) *Loki {
	if batch <= 0 {
		batch = 1000
	}
	// An hour rather than a day: the binding limit is the out-of-order window,
	// an hour by default, not reject_old_samples_max_age. A day would let a
	// push carry an entry Loki refuses, and Loki answers the push with a 400,
	// so the cost of guessing high is the whole write reported as failed and
	// not just the old entry. Zero is the config layer saying nothing, which
	// lands here.
	if maxAge <= 0 {
		maxAge = time.Hour
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if labels == nil {
		labels = map[string]string{}
	}
	if _, ok := labels["job"]; !ok {
		labels["job"] = "ghchronicle"
	}
	return &Loki{
		URL: url, TenantID: tenant, Labels: labels, Batch: batch, MaxAge: maxAge,
		watermarks: map[string]time.Time{},
		client:     &http.Client{Timeout: timeout, Transport: httpx.OwnTransport()},
	}
}

// lokiOldest is as far back as a lookback may reach. Loki answers a push with
// a 400, which fails the whole write here, when an entry is older than
// reject_old_samples_max_age, a week by default: measured against Loki 3.7.7,
// an entry eight days old was refused with "timestamp too old" and one six
// days old taken. A day inside the week leaves room for a pass that runs late.
const lokiOldest = 6 * 24 * time.Hour

// horizon is how old an entry of this kind may be against the wall clock.
// MaxAge is never shortened, so a max_age set past the cap is still the
// operator's call.
func (l *Loki) horizon(kind string) time.Duration {
	return max(l.MaxAge, min(l.Lookback[kind], lokiOldest))
}

func (l *Loki) Name() string { return "loki" }
func (l *Loki) Close() error { return nil }

// lokiEvent says how one measurement becomes a log line.
type lokiEvent struct {
	// kind is the stream label, the thing you filter on first.
	kind string
	// family is the one that writes the measurement, whose cadence is how
	// late its line can be when it is first seen: see LokiStreams.
	family string
	// message builds the human-readable half of the line. The structured half
	// is every tag and field, attached as JSON.
	message func(p Point) string
	// only says which rows of the measurement are events, for one that
	// writes rows of both kinds; nil is every row. A row it turns away is not
	// counted as dropped, since no horizon kept it out: it was never a line.
	only func(p Point) bool
	// unsaid names the fields the line leaves out while they are false: a
	// field a release adds to every row of a measurement would otherwise
	// make every line of an item read again a new text at the same instant,
	// which Loki keeps beside the line an earlier release sent.
	unsaid []string
}

// LokiStream is the stream a measurement's events go to, and the family
// that writes them.
type LokiStream struct{ Kind, Family string }

// LokiStreams is, for every measurement that has events, its stream and the
// family that writes it. Every line is dated when the thing happened, which
// the family sees only at its next pass, so a stream looks back its family's
// cadence: internal/migrate's sweep of the fake holds each family here to the
// one that writes the measurement.
func LokiStreams() map[string]LokiStream {
	out := make(map[string]LokiStream, len(lokiEvents))
	for m, e := range lokiEvents {
		out[m] = LokiStream{Kind: e.kind, Family: e.family}
	}
	return out
}

// A tag or field is quoted into the message by name. The rendering is
// deliberately plain: a line has to be readable in a terminal tail as well as
// in Grafana.
func tagOf(p Point, k string) string { return p.Tags[k] }

func fieldOf(p Point, k string) string {
	v, ok := p.Fields[k]
	if !ok {
		return ""
	}
	return fmt.Sprint(v)
}

// shortSHA is a commit's id as git abbreviates it, which names it well enough
// in a line a reader scans, while the field keeps the whole id.
func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Every sentence that names a repository names it in full. `repo` is the short
// name on every measurement now, and these four are about other people's
// repositories more often than the account's own: "octocat starred go" says
// nothing a reader can act on, and two owners can name a repository the same.
var lokiEvents = map[string]lokiEvent{
	"gh_star": {kind: "star", family: "stars", message: func(p Point) string {
		return fmt.Sprintf("%s starred %s", fieldOf(p, "stargazer"), tagOf(p, "full_name"))
	}},
	"gh_star_given": {kind: "star_given", family: "outbound", message: func(p Point) string {
		return fmt.Sprintf("%s starred %s", tagOf(p, "user"), tagOf(p, "full_name"))
	}},
	// A row with listed false says a fork is gone, which is no fork made.
	"gh_fork": {kind: "fork", family: "forks", message: func(p Point) string {
		return fmt.Sprintf("%s forked %s", fieldOf(p, "forked_by"), tagOf(p, "full_name"))
	}, only: func(p Point) bool { return fieldOf(p, "listed") != "false" }},
	// The publication, not gh_release. That row is stamped at the sweep
	// because its download count moves, so rendered it pushed every release
	// again on every repository pass, each line saying a release had happened
	// at the hour of a pass: measured on 2.5.1 in production, over 30.9 hours
	// and 27 repo passes, 4,313 of the 10,467 lines the sink sent, 41 per
	// cent, for the 2 releases published in those hours. The download count
	// is a gauge, and the stream keeps its name so a query written against it
	// still reads it.
	"gh_release_published": {kind: "release", family: "repo", message: func(p Point) string {
		what := "release"
		if fieldOf(p, "prerelease") == "true" {
			what = "prerelease"
		}
		return fmt.Sprintf("published %s %s of %s", what, tagOf(p, "tag"), tagOf(p, "full_name"))
	}},
	// A tag moved to another commit is a line for each place it was set,
	// which is what happened: v2, the Action's major tag, is a line per
	// release.
	"gh_tag": {kind: "tag", family: "branches", message: func(p Point) string {
		return fmt.Sprintf("tag %s in %s at %s", tagOf(p, "tag"), tagOf(p, "full_name"), shortSHA(fieldOf(p, "commit")))
	}},
	// The installation, dated when it was made. The app is named by its
	// slug, a field, and the line goes out only from the passes inside the
	// stream's horizon, the orgs cadence plus MaxAge: an owner who renames the
	// app within those hours gives the same instant a second line, which Loki
	// keeps beside the first, and a rename after them changes nothing here,
	// a cost against a stream keyed by a number nobody reads.
	"gh_org_installation": {kind: "app_installed", family: "orgs", message: func(p Point) string {
		return fmt.Sprintf("%s installed the GitHub App %s", tagOf(p, "org"), fieldOf(p, "app"))
	}},
	// The owner leads, the way a container image is named: an organization's
	// package can share the account's name, and the stream's labels name
	// neither. One line per version, every tag it carries, and none for a
	// version written again because its tags all left it or it was deleted.
	"gh_package_version": {kind: "package", family: "profile", message: func(p Point) string {
		return fmt.Sprintf("published %s/%s:%s", tagOf(p, "user"), tagOf(p, "package"),
			strings.ReplaceAll(fieldOf(p, "version_tags"), ",", ", "))
	}, only: func(p Point) bool { return fieldOf(p, "tag_count") != "0" }},
	"gh_pull_request": {kind: "pull_request", family: "issues", message: func(p Point) string {
		return fmt.Sprintf("pull request %s#%s %s by %s, %s lines changed",
			tagOf(p, "full_name"), tagOf(p, "number"), strings.ToLower(tagOf(p, "state")),
			fieldOf(p, "author_login"), fieldOf(p, "churn"))
	}},
	// The state is a field: a dismissal moves it after the review's own date.
	"gh_pull_request_review": {kind: "review", family: "issues", message: func(p Point) string {
		return fmt.Sprintf("%s reviewed %s#%s: %s", fieldOf(p, "reviewer_login"),
			tagOf(p, "full_name"), tagOf(p, "number"), strings.ToLower(fieldOf(p, "review_state")))
	}},
	"gh_issue": {kind: "issue", family: "issues", message: func(p Point) string {
		return fmt.Sprintf("issue %s#%s %s by %s", tagOf(p, "full_name"),
			tagOf(p, "number"), strings.ToLower(tagOf(p, "state")), fieldOf(p, "author_login"))
	}},
	// The author is a field: GitHub matches a commit's email to an account
	// after the commit, so as a tag it made one commit two rows.
	"gh_commit": {kind: "commit", family: "commits", message: func(p Point) string {
		return fmt.Sprintf("%s %s: %s (+%s -%s)", tagOf(p, "sha"), fieldOf(p, "commit_author"),
			fieldOf(p, "headline"), fieldOf(p, "additions"), fieldOf(p, "deletions"))
	}},
	// The workflow tag is the file path now, not the human name, and the
	// sentence keeps it. The name is one fieldOf away, but it is the value the
	// collectors just demoted for being unstable: 35 distinct names for 7
	// workflows on one repository, and on a dynamic run it is the pull request
	// title, so "PR #495 on o/r: failure" would name the pull request and not
	// the workflow that failed. A log line is read by tailing and grepping, and
	// the path is what makes both work. Nothing is lost either way: logLine
	// appends every tag and field, so name="CI" is already on the same line.
	"gh_workflow_run": {kind: "workflow_run", family: "actions", message: func(p Point) string {
		msg := fmt.Sprintf("%s on %s: %s", tagOf(p, "workflow"), tagOf(p, "full_name"), tagOf(p, "conclusion"))
		// Absent from a run GitHub moved whose timing it no longer serves.
		if d := fieldOf(p, "duration_seconds"); d != "" {
			msg += " after " + d + "s"
		}
		// A failure that ran no job is what a run nobody approved becomes,
		// and it has no duration to say instead.
		if tagOf(p, "conclusion") == "failure" && fieldOf(p, "jobless") == "true" {
			msg += " without running a job"
		}
		return msg
	}, unsaid: []string{"jobless"}},
	"gh_repo_activity": {kind: "repo_activity", family: "activity", message: func(p Point) string {
		return fmt.Sprintf("%s %s on %s by %s", tagOf(p, "activity"), fieldOf(p, "ref_name"),
			tagOf(p, "full_name"), fieldOf(p, "actor_login"))
	}},
	"gh_dependabot_alert_item": {kind: "alert", family: "security", message: func(p Point) string {
		return fmt.Sprintf("%s alert on %s in %s (%s), state %s", fieldOf(p, "alert_severity"),
			tagOf(p, "package"), tagOf(p, "full_name"), tagOf(p, "ecosystem"), fieldOf(p, "alert_state"))
	}},
	// Named by what leaked and never by where: the line carries every tag
	// and field of the row, none of which is the secret or its location.
	"gh_secret_scanning_alert_item": {kind: "secret_alert", family: "security", message: func(p Point) string {
		return fmt.Sprintf("%s secret alert in %s, state %s, validity %s", fieldOf(p, "secret_name"),
			tagOf(p, "full_name"), fieldOf(p, "alert_state"), fieldOf(p, "validity"))
	}},
	// An advisory is an event when it is published or closed. The rows of
	// one still in triage or a draft are a daily snapshot, the same row
	// rewritten through the day, and a line for each would say every day
	// that nothing happened.
	"gh_repo_advisory": {kind: "advisory", family: "advisories", message: func(p Point) string {
		return fmt.Sprintf("%s advisory %s %s in %s", orUnknown(fieldOf(p, "severity")), tagOf(p, "ghsa"),
			fieldOf(p, "advisory_state"), tagOf(p, "full_name"))
	}, only: advisoryConcluded},
	"gh_advisory_reported": {kind: "advisory_reported", family: "reported", message: func(p Point) string {
		return fmt.Sprintf("%s's report %s %s in %s", tagOf(p, "user"), tagOf(p, "ghsa"),
			fieldOf(p, "advisory_state"), tagOf(p, "full_name"))
	}, only: advisoryConcluded},
	// A fix is an event when it is merged or closed; open, its rows are a
	// daily snapshot like a report's in triage.
	"gh_advisory_fix": {kind: "advisory_fix", family: "reported", message: func(p Point) string {
		return fmt.Sprintf("%s's fix #%s for %s %s in %s", tagOf(p, "user"), tagOf(p, "number"),
			tagOf(p, "ghsa"), fieldOf(p, "fix_state"), tagOf(p, "full_name"))
	}, only: func(p Point) bool { return fieldOf(p, "fix_state") != "open" }},
	"gh_code_scanning_analysis": {kind: "code_scanning", family: "analyses", message: func(p Point) string {
		return fmt.Sprintf("%s analyzed %s (%s): %s results", tagOf(p, "tool"),
			tagOf(p, "full_name"), tagOf(p, "ref"), fieldOf(p, "results"))
	}},
	// No actor: the feed is the account's own, so the actor is the login on
	// every row and the collector stopped writing it.
	"gh_event": {kind: "event", family: "events", message: func(p Point) string {
		return fmt.Sprintf("%s on %s", tagOf(p, "type"), tagOf(p, "full_name"))
	}},
	"gh_notification": {kind: "notification", family: "notifs", message: func(p Point) string {
		return fmt.Sprintf("%s: %s (%s)", tagOf(p, "full_name"), fieldOf(p, "title"), tagOf(p, "reason"))
	}},
	"gh_discussion": {kind: "discussion", family: "discussions", message: func(p Point) string {
		return fmt.Sprintf("discussion in %s (%s), answered %s", tagOf(p, "full_name"),
			tagOf(p, "category"), fieldOf(p, "has_answer"))
	}},
	"gh_webhook_delivery": {kind: "webhook", family: "settings", message: func(p Point) string {
		return fmt.Sprintf("%s delivered %s to %s: HTTP %s in %ss", tagOf(p, "hook"),
			tagOf(p, "event"), tagOf(p, "host"), tagOf(p, "code"),
			fieldOf(p, "duration_seconds"))
	}},
	"gh_job_log": {kind: "job_log", family: "joblogs", message: func(p Point) string {
		return fieldOf(p, "line")
	}},
	// A closing, at the second the item closed. The collector also writes a
	// row for every item still open, stamped at 00:00 UTC of each day it is
	// seen open, and that row is a reading, not something that happened:
	// rendered, it reached Loki only when an outbound pass fell in the first
	// hour of the UTC day, and on 2026-09-28 in production none did. Opening
	// the item is already a line of the account's event feed.
	"gh_external_contribution": {kind: "external_contribution", family: "outbound", message: contributionMessage, only: contributionClosed},
	// The environment is what a reader is looking for here, so it goes in the
	// sentence rather than only in the logfmt tail: "which of my environments
	// moved, and did it come up" is the question a deployment log answers.
	// `state` is the collector's own stable outcome and not the raw enum,
	// which becomes INACTIVE the moment the next deployment replaces this one
	// and would rewrite the past of a line that was true when it was written.
	// The outcome is a field: it moves after the deployment's own date.
	"gh_deployment": {kind: "deployment", family: "deployments", message: func(p Point) string {
		return fmt.Sprintf("%s deployed %s to %s: %s", fieldOf(p, "creator"),
			tagOf(p, "full_name"), tagOf(p, "environment"), fieldOf(p, "outcome"))
	}},
	// A thread is dated at its first comment, which is when the objection was
	// raised, so the line reads as the objection and not as its resolution:
	// `resolved` and `outdated` move for weeks afterwards and ride in the
	// logfmt tail, where a reader can see they are the state at collection
	// time rather than at the moment the line describes.
	"gh_review_thread": {kind: "review_thread", family: "issues", message: func(p Point) string {
		return fmt.Sprintf("%s opened a thread on %s#%s (%s), %s comments",
			fieldOf(p, "author_login"), tagOf(p, "full_name"), tagOf(p, "number"),
			fieldOf(p, "path"), fieldOf(p, "comments"))
	}},
	// The moment a protection changed, which is the one thing gh_ruleset's
	// days_since_change cannot say afterwards. GitHub names the actor by type
	// and id only, so the line does too; the login is not in the response.
	"gh_ruleset_version": {kind: "ruleset", family: "rulesets", message: func(p Point) string {
		return fmt.Sprintf("ruleset %s of %s saved by %s %s", tagOf(p, "ruleset"),
			tagOf(p, "full_name"), tagOf(p, "actor_type"), fieldOf(p, "actor_id"))
	}},
	// The push, naming every rule it failed. A bypass is the one moment a
	// protection did not hold, and GitHub lists it for a month.
	"gh_rule_suite": {kind: "rule_suite", family: "rulesets", message: func(p Point) string {
		verb := "bypassed"
		if tagOf(p, "result") == "fail" {
			verb = "was blocked by"
		}
		rules := strings.ReplaceAll(fieldOf(p, "failed_rules"), ",", ", ")
		if rules == "" {
			rules = "the rules"
		}
		return fmt.Sprintf("%s %s %s pushing %s of %s", fieldOf(p, "actor_login"), verb, rules,
			fieldOf(p, "ref"), tagOf(p, "full_name"))
	}},
}

// contributionState is what the outbound searches fix about an item: which
// search found it, and whether GitHub says it was merged.
type contributionState struct {
	kind, state string
	merged      bool
}

// contributionPredicates is what can truthfully be said about an item the
// account opened in someone else's repository and that has since closed, by
// the combinations the three closed outbound searches and the account's
// discussions produce. The account opened the item, and that is all the row
// says it did: who merged or closed it is not in the row, and in someone
// else's repository it is usually a maintainer, so those are said of the item
// and not put in the account's name. A closed discussion's reason, resolved,
// outdated or a duplicate, stays in the logfmt tail as state_reason.
var contributionPredicates = map[contributionState]string{
	{"pull_request", "merged", true}:  "was merged",
	{"pull_request", "closed", false}: "was closed without merging",
	{"issue", "closed", false}:        "was closed",
	{"discussion", "closed", false}:   "was closed",
}

// contributionClosed is whether a row is its item's closing: its state names
// one of the closed searches. A row of an open search is not an event, and a
// state nobody wrote is not known to be one.
func contributionClosed(p Point) bool {
	state := tagOf(p, "state")
	return state == "merged" || state == "closed"
}

// advisoryConcluded keeps the rows of an advisory that was published,
// withdrawn or closed, each dated at that moment.
func advisoryConcluded(p Point) bool {
	switch fieldOf(p, "advisory_state") {
	case "published", "withdrawn", "closed":
		return true
	}
	return false
}

// orUnknown names a severity a draft has not been given, which the
// collector writes as (none).
func orUnknown(s string) string {
	if s == "" || s == "(none)" {
		return "unrated"
	}
	return s
}

// contributionMessage renders a sentence only where the state tag and the
// merged field agree. Every line used to say "merged", open issues included,
// and a sentence a reader has to check against the logfmt tail is worse than
// none, so a closing where they disagree names the item and says nothing
// about it. GitHub itself does not produce one: measured on 2026-09-26, the 33
// items of the merged search all had mergedAt, and none of the 69 of the
// other four.
func contributionMessage(p Point) string {
	kind := tagOf(p, "kind")
	merged, _ := numeric(p.Fields["merged"])
	item := tagOf(p, "full_name") + "#" + tagOf(p, "number")
	if predicate, ok := contributionPredicates[contributionState{kind, tagOf(p, "state"), merged != 0}]; ok {
		return fmt.Sprintf("%s's %s %s %s", tagOf(p, "user"), strings.ReplaceAll(kind, "_", " "), item, predicate)
	}
	return fmt.Sprintf("%s's contribution %s", tagOf(p, "user"), item)
}

// lokiNotEvents is the other half of the decision lokiEvents records: the
// dated measurements that are deliberately not rendered, and why.
//
// eventsByStream drops a measurement with no rule silently, which is the right
// behavior for a gauge and the wrong one for an event nobody has got round
// to: gh_deployment and gh_review_thread were dated events for months with no
// line, and nothing anywhere said so. So the reduction's own list of dated
// items is the domain, and every one of them has to appear here or in
// lokiEvents. TestEveryDatedItemIsRenderedOrRefused is what makes absence
// impossible; a reason is what makes the refusal readable.
//
// Every entry here can be reversed by writing a rendering and deleting the
// line, which is the point of writing the reason down.
var lokiNotEvents = map[string]string{
	"gh_workflow_job": "the run is the event and it is rendered; a run of a dozen jobs " +
		"would be a dozen lines saying what the run's own line says once, and which job " +
		"was slow is a question for the metrics",
	"gh_commit_check": "the commit is rendered and carries the gate's verdict in `checks`; " +
		"a line per checking app repeats that verdict once per app",
	"gh_code_scanning_alert_item": "the analysis that raised it is rendered and carries how " +
		"many results each scan found, which is the line a reader tails; Dependabot has no " +
		"analysis measurement, which is why its alerts are rendered and these are not",
	"gh_discussion_comment": "the collector counts comments and never reads their text, so " +
		"the line would carry nothing the discussion's own line does not",
	"gh_issue_comment": "the same as the discussion comment: a count with no text behind it",
	"gh_issue_event": "the account's own event feed is rendered and carries these transitions " +
		"while they are recent; this measurement exists to hold them after the feed has " +
		"forgotten them, which is history rather than a tail",
	"gh_repo_created": "the repository list is re-emitted whole on every sweep, so this is " +
		"inventory dated at its creation rather than an event arriving once",
	"gh_repo_archived": "the twin of gh_repo_created and out for the same reason: every sweep " +
		"re-emits every archived repository",
	"gh_sponsorship": "a payment rather than something that happened in a repository, a " +
		"handful a year, and every value a line would carry is already a gauge",
	"gh_sponsors_activity": "a handful a year, as gh_sponsorship, and each value is a column " +
		"of the Sponsorship activity table",
	"gh_agent_task": "a few a year (seven from December 2025 to July 2026 on the account " +
		"measured, none in the five months after) whose state moves after its row's date, " +
		"which a line written once cannot follow, and the pull requests they open are already " +
		"the copilot_work events of gh_issue_event",
	"gh_rule_failure": "the push is rendered and names every rule it failed; a line per " +
		"rule would repeat the push once for each, and the reason GitHub gives is a value " +
		"the tables show beside the rule",
}

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

type lokiPush struct {
	Streams []lokiStream `json:"streams"`
}

// lokiEntry is one rendered log line and the moment it describes.
type lokiEntry struct {
	at   time.Time
	line string
}

// A write is three steps, and the middle one is the reason this is not a
// single loop: what Loki accepts depends on the newest entry in each stream,
// which is not known until every point has been read.
// Write pushes the points that have an event rendering and are recent enough
// for the stream they belong to.
//
// Most of a sweep is not counted as written here, and that is the point of the
// count. This sink renders about a dozen measurements of the ninety the
// collectors produce, and it says so nowhere else: a measurement with no rule
// is dropped inside eventsByStream without a word. A caller that counted what
// it handed over would credit Loki with storing every point of every family,
// which is what the runner used to do.
func (l *Loki) Write(ctx context.Context, points []Point) (int, error) {
	grouped, old := l.eventsByStream(points)
	values, behind := l.admit(grouped)
	dropped := old + behind

	written := 0
	for _, entries := range values {
		written += len(entries)
	}
	if len(values) > 0 {
		ignored, err := l.push(ctx, values)
		if err != nil {
			return 0, err
		}
		written -= ignored
		dropped += ignored
	}
	if dropped > 0 {
		return written, &DroppedError{N: dropped, Older: l.MaxAge}
	}
	return written, nil
}

// eventsByStream turns the points that have an event rule into log lines,
// keyed by the stream they belong to.
//
// Grouping is not an optimization: a Loki stream is defined by its label set,
// and pushing one stream per line would be pathological. Anything already past
// the wall-clock horizon is counted and left out, because the dated history
// belongs in the metrics store and what a log answers is "what happened
// recently, in order".
func (l *Loki) eventsByStream(points []Point) (grouped map[string][]lokiEntry, dropped int) {
	grouped = map[string][]lokiEntry{}
	now := time.Now()
	for _, p := range points {
		ev, ok := lokiEvents[p.Measurement]
		if !ok || (ev.only != nil && !ev.only(p)) {
			continue
		}
		stamp := lokiStampOf(p)
		if stamp.Before(now.Add(-l.horizon(ev.kind))) {
			dropped++
			continue
		}
		grouped[ev.kind] = append(grouped[ev.kind], lokiEntry{stamp, logLine(ev.message(p), ev.said(p))})
	}
	return grouped, dropped
}

// lokiStampOf is the instant a point's line is pushed at: its Event when it
// has one, and otherwise the instant every sink dates it by.
func lokiStampOf(p Point) time.Time {
	if !p.Event.IsZero() {
		return p.Event
	}
	return stampOf(p)
}

// admit drops what Loki would refuse for being too far behind the newest entry
// already in its own stream, and renders the survivors as the timestamp and
// line pairs the push API takes.
//
// The mark is what earlier pushes sent, and not the newest entry of this one.
// push sends each stream oldest first and Loki judges each entry against the
// newest before it, so nothing inside one push is behind: measured against
// Loki 3.7.7 with its default limits, one push of a stream's entries from 23
// hours, 12 hours and a minute ago was taken whole, while entries from a
// minute and 23 hours ago sent newest first lost the older one. Judging a
// batch by its own newest entry
// cost nothing while no horizon was longer than MaxAge, and a lookback is: it
// would leave out the older of two releases one slow pass carries.
func (l *Loki) admit(grouped map[string][]lokiEntry) (values map[string][][2]string, dropped int) {
	values = map[string][][2]string{}
	l.wmMu.Lock()
	defer l.wmMu.Unlock()
	for kind, entries := range grouped {
		floor := l.watermarks[kind].Add(-l.MaxAge)
		for _, e := range entries {
			if e.at.Before(floor) {
				dropped++
				continue
			}
			values[kind] = append(values[kind], [2]string{
				strconv.FormatInt(e.at.UnixNano(), 10), e.line,
			})
			if e.at.After(l.watermarks[kind]) {
				l.watermarks[kind] = e.at
			}
		}
	}
	return values, dropped
}

// push sends the streams, flushing once a batch has filled. Streams go in name
// order so two runs over the same points make the same requests.
func (l *Loki) push(ctx context.Context, values map[string][][2]string) (ignored int, err error) {
	kinds := make([]string, 0, len(values))
	for k := range values {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)

	var streams []lokiStream
	batched := 0
	flush := func() error {
		if len(streams) == 0 {
			return nil
		}
		postErr := l.post(ctx, lokiPush{Streams: streams})
		streams, batched = nil, 0
		if behind, ok := errors.AsType[*lokiBehindError](postErr); ok {
			ignored += behind.n
			return nil
		}
		return postErr
	}
	for _, kind := range kinds {
		entries := values[kind]
		// Loki rejects a stream whose entries are not in ascending time order.
		// Stable, so the entries of one instant, which a job's lines without
		// a timestamp are at its completed_at, are pushed in the order they
		// were printed. Loki promises no order for them on a query, only that
		// its increment_duplicate_timestamp keeps the received one, so the
		// push is what can give them one to keep.
		sort.SliceStable(entries, func(i, j int) bool { return entries[i][0] < entries[j][0] })
		labels := map[string]string{"kind": kind}
		maps.Copy(labels, l.Labels)
		streams = append(streams, lokiStream{Stream: labels, Values: entries})
		batched += len(entries)
		if batched >= l.Batch {
			if flushErr := flush(); flushErr != nil {
				return ignored, flushErr
			}
		}
	}
	return ignored, flush()
}

// lokiBehindError is a push Loki took all of but the entries it ignored for being
// behind the newest entry of their stream. A process that starts knows no
// stream's newest entry, so a stream that looks back further than max_age
// sends, on its first pass, what the process before it already sent newer
// than: measured in production on 2026-12-08, the first workflow_run push of
// 2.9.0 after a restart had 1 of 26 entries ignored, and Loki answered the
// whole push with a 400. It keeps the rest, which a write of each stream's
// other entries after one too far behind read back: against Loki 3.7.11 the
// fresh entry of that stream and the one entry of another stream in the same
// push were both there.
type lokiBehindError struct{ n int }

func (b *lokiBehindError) Error() string { return fmt.Sprintf("%d entries behind their stream", b.n) }

var (
	lokiReason  = regexp.MustCompile(`reason: '([^']*)'`)
	lokiIgnored = regexp.MustCompile(`total ignored: (\d+) out of \d+`)
)

// behindOnly reads a 400's body as the entries Loki ignored for being behind
// their stream, and nil when any reason it gives is another, or it names
// none: a push refused for anything else is a failure.
func behindOnly(body []byte) *lokiBehindError {
	reasons := lokiReason.FindAllSubmatch(body, -1)
	if len(reasons) == 0 {
		return nil
	}
	for _, r := range reasons {
		if !bytes.HasPrefix(r[1], []byte("entry too far behind")) && !bytes.HasPrefix(r[1], []byte("entry out of order")) {
			return nil
		}
	}
	n := 0
	for _, m := range lokiIgnored.FindAllSubmatch(body, -1) {
		// The expression matched digits alone, so only a count past an int
		// fails, and that one reads as the largest there is.
		c, _ := strconv.Atoi(string(m[1]))
		n += c
	}
	if n == 0 {
		return nil
	}
	return &lokiBehindError{n: n}
}

// DroppedError reports entries a sink refused to send. It is not a failure: the
// caller wrote everything it could. It exists so a silent horizon does not
// become an afternoon spent wondering where the old stars went.
type DroppedError struct {
	N     int
	Older time.Duration
}

func (d *DroppedError) Error() string {
	return fmt.Sprintf("%d entries older than %s were not sent, which Loki would have rejected outright", d.N, d.Older)
}

// said is the point as its line tells it: without the unsaid fields that
// hold false.
func (ev lokiEvent) said(p Point) Point {
	var quiet []string
	for _, k := range ev.unsaid {
		if v, ok := p.Fields[k].(bool); ok && !v {
			quiet = append(quiet, k)
		}
	}
	if len(quiet) == 0 {
		return p
	}
	p.Fields = maps.Clone(p.Fields)
	for _, k := range quiet {
		delete(p.Fields, k)
	}
	return p
}

// logLine puts the human sentence first and the structured data after it, in
// logfmt. Loki parses that on read, so the same line is both greppable and
// queryable without a second copy of the data.
func logLine(msg string, p Point) string {
	var b strings.Builder
	b.WriteString(msg)
	for _, k := range sortedKeys2(p.Tags) {
		fmt.Fprintf(&b, " %s=%q", k, p.Tags[k])
	}
	for _, k := range sortedKeys(p.Fields) {
		switch v := p.Fields[k].(type) {
		case string:
			fmt.Fprintf(&b, " %s=%q", k, v)
		default:
			fmt.Fprintf(&b, " %s=%v", k, v)
		}
	}
	return b.String()
}

func (l *Loki) post(ctx context.Context, body lokiPush) error {
	endpoint, err := pushURL(l.URL)
	if err != nil {
		return fmt.Errorf("loki push: %w", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.TenantID != "" {
		req.Header.Set("X-Scope-OrgID", l.TenantID)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		// Read whole enough to hold every stream's count of what it ignored.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode == http.StatusBadRequest {
			if behind := behindOnly(b); behind != nil {
				return behind
			}
		}
		if len(b) > 512 {
			b = b[:512]
		}
		return fmt.Errorf("loki push: %s: %s", resp.Status, bytes.TrimSpace(b))
	}
	return nil
}
