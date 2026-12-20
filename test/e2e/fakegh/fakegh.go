// Package fakegh is the fake GitHub both end-to-end suites collect from.
//
// It serves the fixtures under test/e2e/testdata on the paths the collectors
// ask for, for one account (octocat) with one repository (hello-world). Every
// fixture is a real response shape; the only liberty is the tokens below,
// every one of them a date counted from the fake's own clock.
//
//   - "@NOW@" becomes the current time, so a family that only looks at the last
//     few minutes still finds something: job logs, for one, are fetched for runs
//     updated within twice their own cadence.
//   - "@TODAY@" becomes the start of the current UTC day, for a point whose date
//     is part of its identity, so that two sweeps of one test read the same date
//     rather than two timestamps seconds apart.
//   - "@SOON@" and "@SOON_EPOCH@" become an hour from now, as RFC 3339 and as
//     Unix seconds. A rate limit window that has already closed is not a window,
//     and a fixed one would publish a reset years in the past and a negative
//     countdown with it.
//   - "@DAYS_AGO_n@" and "@DAYS_AHEAD_n@" become the date n days either side of
//     today, so a fixture stays the same distance from the present; see
//     daysAgoMarker.
//   - "@WEEK_EPOCH_n@" becomes the Unix second of Sunday 00:00 UTC n weeks
//     before the current week's, which is how the daily star history labels
//     its weeks; see weekEpochMarker.
//   - "@PAGES_SITE@" becomes the address of a TLS server that stands for the
//     host of the Pages site, which the inventory family shakes hands with
//     for the certificate it serves; see PagesSite.
//
// It prices what it answers the way api.github.com does, so a suite can say
// what a sweep cost and hold the number: every REST fixture carries one ETag,
// a request that presents it is answered 304 and charged nothing, every other
// answer on the API charges its bucket one, the object storage a job log
// redirects to charges nothing and carries no headers at all, the
// x-ratelimit-* headers carry the running totals, and every GraphQL answer
// that asked for the budget block gets one.
//
// It is a package rather than a helper inside one suite because it used to be
// two. The original lived in a _test.go file of package e2e, which no other
// package can import, so test/e2e/docker carried a second copy of the route
// table; the audit's first group added three GraphQL fragments and four REST
// paths to the original and the copy never learned them, and every family
// behind those routes collected nothing in the containerized suite while
// passing in the other. One route table, imported twice, is what stops that
// happening again.
package fakegh

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// The account the fixtures describe, and its one repository. Login is what a
// config points targets.user at; repoPath is only ever a prefix in the table
// below.
const (
	Login    = "octocat"
	repoPath = "/repos/octocat/hello-world"
)

// Org is the organization a config lists in targets.orgs: one the account
// owns, so every part of gh_org answers, with no repositories of its own and
// a bill of its own.
const (
	Org     = "octo-org"
	orgPath = "/orgs/" + Org
)

// AccountID and OrgID are the GitHub ids of Login and Org, which the start
// check asks for and GET /user/{id} and /organizations/{id} answer.
const (
	AccountID = 583231
	OrgID     = 9919
)

// The two answers that are not a fixture. emptyPage is a page past the first:
// an empty JSON array, which is how the real API ends a paginated walk.
// graphQLUnknown is a query no marker matches, which GraphQL reports as a
// two-hundred carrying an errors array rather than as a status.
const (
	emptyPage      = "@empty"
	graphQLUnknown = "@graphql-unknown"
)

// graphQLNoFixture is the body graphQLUnknown writes.
const graphQLNoFixture = `{"errors":[{"type":"UNKNOWN","message":"no fixture for this query"}]}`

// rest maps a request path to the fixture that answers it.
var rest = map[string]string{
	"/user/repos":                              "user_repos.json",
	repoPath:                                   "repo.json",
	repoPath + "/traffic/views":                "traffic_views.json",
	repoPath + "/traffic/clones":               "traffic_clones.json",
	repoPath + "/traffic/popular/referrers":    "traffic_referrers.json",
	repoPath + "/traffic/popular/paths":        "traffic_paths.json",
	repoPath + "/languages":                    "repo_languages.json",
	repoPath + "/community/profile":            "repo_community.json",
	repoPath + "/topics":                       "repo_topics.json",
	repoPath + "/releases":                     "releases.json",
	repoPath + "/stargazers":                   "stargazers_page1.json",
	repoPath + "/stargazers/history":           "stargazers_history.json",
	repoPath + "/actions/runs/1000163135/jobs": "actions_jobs.json",
	repoPath + "/actions/runs/1000163134/jobs": "actions_jobs_failed.json",
	repoPath + "/actions/runs/1000163136/jobs": "actions_jobs_twin.json",
	// A fork's pull request nobody approved, which GitHub expired after 30
	// days of waiting as a failure that ran no job: microsoft/vscode run
	// 42569215048 answered this listing with total_count 0 (2026-12-09).
	repoPath + "/actions/runs/1000163137/jobs": "actions_jobs_none.json",
	// A workflow file GitHub could not start lists no job, and it is a
	// failure, never jobless, which only a failure is: the suite holds the
	// success rate of every store to counting it and the timeout below. The
	// timeout's one job waited 35 seconds for a runner, the median of the
	// other waits: a wait of 15 left an even count whose two middle values
	// were 30 and 35, which the SQL stores' Queue wait read as 32.5 and
	// Graphite's as 30.
	repoPath + "/actions/runs/1000163138/jobs": "actions_jobs_none.json",
	repoPath + "/actions/runs/1000163139/jobs": "actions_jobs_timed_out.json",
	// The jobs of WaitingRun once approved: GitHub lists only the attempt
	// that ran, the second.
	repoPath + "/actions/runs/1000163140/jobs": "actions_jobs_approved.json",
	repoPath + "/actions/cache/usage":          "actions_cache.json",
	repoPath + "/actions/caches":               "actions_caches.json",
	repoPath + "/actions/artifacts":            "artifacts.json",
	repoPath + "/actions/workflows":            "workflows.json",
	repoPath + "/dependabot/alerts":            "dependabot_alerts.json",
	repoPath + "/security-advisories":          "repo_advisories.json",
	// The reported family's candidates: someone/elsewhere is named by an
	// inbox thread, the search and the contributions, someone/credited by
	// the global database alone.
	"/advisories": "global_advisories.json",
	"/repos/someone/elsewhere/security-advisories": "reported_advisories.json",
	"/repos/someone/credited/security-advisories":  "reported_advisories.json",
	// The temporary private fork of the third, where octocat sent two fixes.
	"/repos/someone/elsewhere-ghsa-e2e0-bbbb-0003/pulls": "advisory_fork_pulls.json",
	repoPath + "/code-scanning/alerts":                   "code_scanning_alerts.json",
	repoPath + "/code-scanning/analyses":                 "code_scanning_analyses.json",
	// One open alert, found in two places, and one resolved; route() answers
	// the list as GitHub does, see secretAlertsAnswer.
	repoPath + "/secret-scanning/alerts":             secretAlertsFixture,
	repoPath + "/secret-scanning/alerts/2/locations": "secret_scanning_locations.json",
	// The two settings that are endpoints of their own. Without them the
	// suites write unavailable, which would hide a broken enabled path.
	repoPath + "/private-vulnerability-reporting": "private_vulnerability_reporting.json",
	repoPath + "/immutable-releases":              "immutable_releases.json",
	repoPath + "/stats/participation":             "stats_participation.json",
	repoPath + "/stats/punch_card":                "stats_punch_card.json",
	repoPath + "/contributors":                    "repo_contributors.json",
	repoPath + "/activity":                        "repo_activity.json",
	repoPath + "/forks":                           "forks.json",
	repoPath + "/hooks":                           "hooks.json",
	repoPath + "/hooks/12345678/deliveries":       "hook_deliveries.json",
	repoPath + "/rulesets":                        "rulesets.json",
	repoPath + "/rulesets/21/history":             "ruleset_history.json",
	repoPath + "/rulesets/22/history":             "ruleset_history_single.json",
	repoPath + "/rulesets/21/history/48940500":    "ruleset_version_48940500.json",
	repoPath + "/rulesets/21/history/45163272":    "ruleset_version_45163272.json",
	repoPath + "/rulesets/21/history/36188810":    "ruleset_version_36188810.json",
	repoPath + "/rulesets/22/history/49010001":    "ruleset_version_49010001.json",
	repoPath + "/rulesets/rule-suites/5462078537": "rule_suite_5462078537.json",
	repoPath + "/rulesets/rule-suites/5277256979": "rule_suite_5277256979.json",
	repoPath + "/rulesets/rule-suites/5501234567": "rule_suite_5501234567.json",
	repoPath + "/rulesets/rule-suites/5501234568": "rule_suite_5501234568.json",
	repoPath + "/actions/permissions/workflow":    "actions_permissions_workflow.json",
	repoPath + "/actions/policies":                "actions_policies.json",
	repoPath + "/actions/policies/27121":          "actions_policy_27121.json",
	repoPath + "/actions/secrets":                 "actions_secrets.json",
	repoPath + "/dependabot/secrets":              "dependabot_secrets.json",
	repoPath + "/code-scanning/default-setup":     "code_scanning_setup.json",
	repoPath + "/environments":                    "environments.json",
	repoPath + "/environments/production/secrets": "environment_secrets.json",
	repoPath + "/pages":                           "pages.json",
	repoPath + "/keys":                            "deploy_keys.json",
	// The token's own account, which the account family reads its follow
	// count and its private numbers from.
	"/user": "user.json",
	// The account and the organization by id, which is how a renamed
	// configured login is followed: GitHub keeps no redirect from a login.
	"/user/583231":                                      "user.json",
	"/organizations/9919":                               "org.json",
	"/users/octocat/events":                             "events.json",
	"/notifications":                                    "notifications.json",
	"/users/octocat/settings/billing/usage":             "billing_usage.json",
	"/organizations/" + Org + "/settings/billing/usage": "billing_usage_org.json",
	// Asked about each day the bill above charged AI credits on.
	"/users/octocat/settings/billing/ai_credit/usage":             "ai_credit_usage.json",
	"/organizations/" + Org + "/settings/billing/ai_credit/usage": "ai_credit_usage_org.json",
	// And about each day it charged premium requests on.
	"/users/octocat/settings/billing/premium_request/usage":             "premium_request_usage.json",
	"/organizations/" + Org + "/settings/billing/premium_request/usage": "premium_request_usage_org.json",
	"/organizations/" + Org + "/settings/billing/budgets":               "org_budgets.json",
	orgPath:                            "org.json",
	orgPath + "/repos":                 emptyPage,
	orgPath + "/members":               "org_members.json",
	orgPath + "/teams":                 "org_teams.json",
	orgPath + "/outside_collaborators": emptyPage,
	orgPath + "/invitations":           emptyPage,
	orgPath + "/projectsV2":            emptyPage,
	orgPath + "/properties/schema":     emptyPage,
	orgPath + "/hooks":                 emptyPage,
	orgPath + "/installations":         "org_installations.json",
	orgPath + "/actions/runners":       "org_runners.json",
	orgPath + "/actions/secrets":       "org_secrets.json",
	orgPath + "/actions/variables":     "org_variables.json",
	orgPath + "/copilot/billing":       "org_copilot.json",
	orgPath + "/actions/cache/usage":   "org_cache_usage.json",
	orgPath + "/dependabot/secrets":    "org_dependabot_secrets.json",
	// The policy, every part as kleidos-dev answered it on 2026-12-14, the
	// allowed actions selected so the part only that asks for is asked too.
	orgPath + "/actions/permissions":                                 "org_actions_permissions.json",
	orgPath + "/actions/permissions/selected-actions":                "org_selected_actions.json",
	orgPath + "/actions/permissions/workflow":                        "org_workflow_permissions.json",
	orgPath + "/actions/permissions/artifact-and-log-retention":      "org_retention.json",
	orgPath + "/actions/permissions/fork-pr-contributor-approval":    "org_fork_approval.json",
	orgPath + "/actions/permissions/fork-pr-workflows-private-repos": "org_fork_private.json",
	orgPath + "/code-security/configurations/defaults":               "org_security_defaults.json",
	orgPath + "/dependabot/repository-access":                        "org_dependabot_access.json",
	orgPath + "/settings/immutable-releases":                         "org_immutable_releases.json",
	// How many repositories each installation of org_installations.json
	// reaches.
	"/user/installations/184747537/repositories":     "installation_repositories_selected.json",
	"/user/installations/189050968/repositories":     "installation_repositories_all.json",
	"/user/packages/container/ghchronicle/versions":  "package_versions.json",
	orgPath + "/packages/container/widgets/versions": "org_package_versions.json",
	// Copilot's cloud agent tasks, charged to mission_control.
	"/agents/tasks":                  "agent_tasks.json",
	"/gists":                         "gists.json",
	"/users/octocat/social_accounts": "social_accounts.json",
	"/user/starred":                  "user_starred.json",
	"/search/issues":                 "search_issues.json",
	"/search/commits":                "search_commits.json",
	"/storage/2000000011.txt":        "job_log.txt",
	repoPath + "/commits/HEAD":       "commit_head.txt",
	sbomStorage:                      "sbom_report.json",
	// The profile page beside the API: the one family no API answers reads
	// its badges off it. Off every bucket, like storage.
	profilePage: "achievements_page.html",
}

// profilePage is the account's public profile, which the achievements family
// reads with ?tab=achievements and no token.
const profilePage = "/" + Login

// jobLogPath is the one request the real API answers with a redirect to object
// storage, which the collector following it is part of what the suites prove.
const jobLogPath = repoPath + "/actions/jobs/2000000011/logs"

// The two calls behind the dependency photograph, and the storage the second
// redirects to. GitHub makes a report of its own for every generate-report,
// answers fetch-report 202 until that report is built, and then redirects.
const (
	sbomPath    = repoPath + "/dependency-graph/sbom"
	sbomStorage = storagePrefix + "sbom_report.json"
)

// graphQL picks a fixture from the query text, first marker wins.
//
// Order matters: the history query also mentions the calendar, the creation
// probe is a subset of the account query, and the totals fragment mentions
// pullRequests( as well.
//
// The fragment names below are matched first because a fragment name cannot
// appear in any other query, so they can neither be shadowed nor shadow
// anything. The archived fragment has to be: it carries the lifetime counts,
// pullRequests( among them, and would otherwise be answered with pull
// requests.
var graphQL = []struct{ marker, fixture string }{
	// Which account each configured login is, asked once a process. Named,
	// since it asks user(login:) as the account query does.
	{"query accountCheck(", "graphql_account_check.json"},
	{"fragment archived on Repository", "graphql_repo_archived.json"},
	{"fragment branchInventory on Repository", "graphql_branches.json"},
	// The page after the first ends every list it is asked for, since a
	// repository whose deployments no store holds with their statuses yet
	// is walked to the end of its list on a sweep too, and the first page
	// says there is more. Before the fragments, which every page spells.
	{`after: "deploy-cursor-1"`, "graphql_deployments_page2.json"},
	{"fragment deploypage on DeploymentConnection", "graphql_deployments.json"},
	// A repository that has never deployed is asked without its statuses,
	// and the collector reads none of what this answers.
	{"fragment deploypagebare on DeploymentConnection", "graphql_deployments.json"},
	{"fragment policyfiles on Repository", "graphql_policy_files.json"},
	{"fragment audience on Repository", "graphql_audience.json"},
	// The movement query asks each repository for its newest pull request,
	// so it spells the pull request query's marker too. It answers with the
	// newest dates the fixtures behind the three families it stands in for
	// carry: the head of graphql_commits_page1.json, the issue opened a day
	// ago, and the review comment left on the open pull request later that
	// morning.
	{"fragment moved on Repository", "graphql_moved.json"},
	// The accepted answers the outbound family remembers and the list no
	// longer names, asked by id. Only a state file seeded with such ids asks
	// it: the comment AnswerTakenBack, its answer taken back, and
	// AnswerDeleted, which GitHub serves nowhere, in that order.
	{"nodes(ids:", "graphql_discussion_nodes.json"},
	// The two queries of the achievements family are named, so the name is
	// the marker: the counts also search ISSUE and ask how many accepted
	// answers there are, and the walk also pages a search, and neither may
	// fall through to those.
	{"query achievementCounts(", "graphql_achievement_counts.json"},
	{"query coauthoredPulls(", "graphql_coauthored_pulls.json"},
	// The accepted answers are the comments connection filtered, so the
	// filter is the marker, and it has to come before the connection's.
	{"onlyAnswers: true", "graphql_discussion_answers.json"},
	{"repositoryDiscussionComments", "graphql_discussion_comments.json"},
	// The discussions the account opened anywhere, which the outbound family
	// keeps where the configuration collects nothing. Before the
	// repository's "discussions(", which the capital D keeps it from
	// spelling anyway.
	{"repositoryDiscussions(first:", "graphql_discussions_elsewhere.json"},
	{"issueComments(", "graphql_issue_comments.json"},
	// The account query mentions starredRepositories too, as a count; the
	// argument list is what only the starred walk carries. Likewise the
	// totals counters search ISSUE as well, with no page: the page size is
	// what only an outbound search carries.
	{"starredRepositories(first:", "graphql_starred.json"},
	// The reported family's two queries ask for nothing but repository
	// names, which is what tells them from every other search.
	{"... on Issue { repository { nameWithOwner } }", "graphql_reported_search.json"},
	{"repositoriesContributedTo(", "graphql_contributed.json"},
	{"search(type: ISSUE, first: $first", outboundSearchFixture},
	{"search(type: REPOSITORY", "graphql_search_counts.json"},
	{"fragment totals on Repository", "graphql_repo_totals.json"},
	{"fragment detail on Repository", "graphql_repo_detail.json"},
	// The account's shades ask each calendar year by its range, as the
	// history query does, so the operation's name is the marker and has to
	// come before the history's.
	{"query contributionShades(", "graphql_contribution_shades.json"},
	// The account query asks its commit days and creations of a range too,
	// and so does the page after a busy repository's first hundred days,
	// so both are told from the history query by their names.
	{"query commitPages(", "graphql_commit_pages.json"},
	{"query account(", "graphql_account.json"},
	{"contributionsCollection(from:", "graphql_history.json"},
	{"user(login: $login) { createdAt } }", "graphql_created_at.json"},
	{"contributionCalendar", "graphql_account.json"},
	{"pullRequests(", pullsFixture},
	{"discussions(", "graphql_discussions.json"},
	{"history(", "graphql_commits_page1.json"},
	{"milestones(", "graphql_planning.json"},
}

// Request is one call the fake was asked to answer, and what the answer cost.
type Request struct {
	Method, Path, Query, Auth string
	// Status is what was answered. 304 is the one that costs nothing: the
	// request carried the validator of the fixture it would have been served,
	// which is how a second sweep of the same account is mostly free.
	Status int
	// Cost is what the answer charged the bucket it came from, priced as
	// GitHub prices them: one for an answer that carried a body, nothing for
	// a 304 and nothing for the budget probe.
	Cost int
	// GraphQL is the query text when the call was one, so a test can tell
	// the batches of one family from another: every one of them is a POST
	// to the same path.
	GraphQL string
}

// Server is the running fake.
type Server struct {
	tb  testing.TB
	srv *httptest.Server
	// storage is the object storage, on a host of its own as GitHub's is: a
	// redirect that stays on the API keeps the token.
	storage *httptest.Server
	// bodies is the fixture directory, read once at start-up and keyed by file
	// name. Nothing here opens a file named by a request: the names come from
	// the directory, and a request only ever looks one up.
	bodies map[string][]byte
	// perRepo answers for repositories other than hello-world; New sets it
	// only when it is given an overlay.
	perRepo bool
	// now is what the fixtures' relative dates are resolved against. It is the
	// real clock unless a suite froze it; see FreezeAt.
	now func() time.Time

	mu       sync.Mutex
	requests []Request
	// failing is the paths a test has asked the fake to break, and the status
	// each answers with.
	failing map[string]int
	// used is what each bucket has been charged since the fake started. It is
	// what the x-ratelimit-used header and the budget block report, so a
	// sweep's cost can be read the way it is read against api.github.com:
	// from the answers, never by subtracting two readings.
	used map[string]int
	// reports is how often each SBOM report was asked after, by its id. The
	// first ask is answered 202, which is what makes the collector wait.
	reports map[string]int
	// renamed is the name hello-world is served under since Rename, empty
	// while it has its own.
	renamed string
	// taken is each name answered as another repository's: see TakeName.
	taken map[string]int64
	// approval is what has become of WaitingRun: see SetApproval.
	approval Approval
}

// budgets is the limit of each bucket the fake prices. Search has its own
// small budget, and the collector scales its reserve to it.
var budgets = map[string]int{"core": 5000, "graphql": 5000, "search": 30, "dependency_sbom": 100, "mission_control": 60}

// New starts a fake serving the fixtures in dir, which is testdata relative to
// the calling suite's own directory. It stops when the test ends.
//
// Each overlay is a directory whose fixtures replace the ones of the same name
// in dir, and nothing else. It exists for the pictures of the card: they want
// an account with a year of contributions and a repository in several
// languages, and every other suite here asserts on the smaller account the
// base fixtures describe, so the richer one cannot simply replace it.
//
// With an overlay, the fake also answers for repositories other than
// hello-world. A request under /repos/octocat/<name>/ is routed as if it named
// hello-world, and answered with the fixture "<name>~<fixture>" when the
// overlay has one, which is how each repository of the gallery gets its own
// stars and language, and with hello-world's otherwise. Without an overlay
// such a request is a 404, exactly as before, so no base suite can come to
// depend on a repository it never listed.
func New(tb testing.TB, dir string, overlays ...string) *Server {
	tb.Helper()
	bodies := readFixtures(tb, dir)
	for _, overlay := range overlays {
		maps.Copy(bodies, readFixtures(tb, overlay))
	}
	s := &Server{
		tb: tb, bodies: bodies, used: map[string]int{},
		perRepo: len(overlays) > 0, failing: map[string]int{}, reports: map[string]int{},
		now: func() time.Time { return time.Now().UTC() },
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	tb.Cleanup(s.srv.Close)
	s.storage = httptest.NewServer(http.HandlerFunc(s.serve))
	tb.Cleanup(s.storage.Close)
	return s
}

// readFixtures reads the fixture directory into memory.
func readFixtures(tb testing.TB, dir string) map[string][]byte {
	tb.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatalf("the fixtures the suites drive themselves with: %v", err)
	}
	bodies := make(map[string][]byte, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		body, readErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if readErr != nil {
			tb.Fatalf("fixture %s: %v", e.Name(), readErr)
		}
		bodies[e.Name()] = body
	}
	return bodies
}

// URL is the base URL to point github.base_url at.
func (s *Server) URL() string { return s.srv.URL }

// Fail makes one path answer with a status instead of with its fixture, and
// keeps answering that way until Fail is called again for the same path.
//
// It exists for one shape of test and it is worth naming it: on the author's
// own account, one 502 from /repos/<repo>/actions/runs/<id>/jobs, once per
// repository, cost five repositories every workflow run and job they had.
// Nothing here can be made to answer that by arranging fixtures, because the
// fixtures are what a working GitHub says. A status of zero restores the
// fixture, so a test can break a path for one sweep and mend it for the next.
func (s *Server) Fail(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == 0 {
		delete(s.failing, path)
		return
	}
	s.failing[path] = status
}

// Requests returns a copy of everything served so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	asked := r.URL.Path
	r, moved := s.underItsName(r)
	bucket := bucketOf(r.URL.Path)
	var a answer
	if moved {
		a = s.movedPermanently(r)
	} else {
		a = s.answer(r, body)
	}
	a = s.renamedAnswer(a)
	// A validator that still names the fixture the request would be served
	// is answered 304 with no body, as GitHub does, and is charged nothing.
	// The ETag is per fixture and not per rendering, so the tokens a fixture
	// carries do not turn every repeat into a 200.
	if a.etag != "" && r.Header.Get("If-None-Match") == a.etag {
		a = answer{status: http.StatusNotModified, etag: a.etag, cost: 0}
	}

	s.mu.Lock()
	s.used[bucket] += a.cost
	used := s.used[bucket]
	s.requests = append(s.requests, Request{
		Method: r.Method, Path: asked, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization"),
		Status: a.status, Cost: a.cost, GraphQL: a.graphQL,
	})
	s.mu.Unlock()

	soon := resetAt
	if a.graphQL != "" && strings.Contains(a.graphQL, ghapi.RateLimitAlias) {
		a.body = withBudget(a.body, used, soon)
	}
	h := w.Header()
	if bucket != "" {
		// The collector reads the bucket the response declares to decide
		// what it has left, so search has to say search, with search's own
		// small budget. Object storage is off the API and says nothing.
		h.Set("x-ratelimit-resource", bucket)
		h.Set("x-ratelimit-limit", strconv.Itoa(budgets[bucket]))
		h.Set("x-ratelimit-used", strconv.Itoa(used))
		h.Set("x-ratelimit-remaining", strconv.Itoa(budgets[bucket]-used))
		h.Set("x-ratelimit-reset", strconv.FormatInt(soon.Unix(), 10))
	}
	if a.etag != "" {
		h.Set("ETag", a.etag)
	}
	if a.location != "" {
		h.Set("Location", a.location)
	}
	if a.retryAfter != "" {
		h.Set("Retry-After", a.retryAfter)
	}
	if a.contentType != "" {
		h.Set("Content-Type", a.contentType)
	}
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// storagePrefix is where the job log and the SBOM report redirect to: object
// storage, which is not api.github.com. It charges no bucket and carries
// neither the rate headers nor a validator, and the client reads the budget
// off the redirect on the way through rather than off this answer.
const storagePrefix = "/storage/"

// OffAPI says whether a path is served beside the API rather than by it:
// the object storage a job log or a report redirects to, and the public
// profile page the achievements family reads. Neither is charged, validated,
// nor sent the token, and the suites hold both to that.
func OffAPI(path string) bool {
	return strings.HasPrefix(path, storagePrefix) || path == profilePage
}

// bucketOf names the budget a path is charged to, the way the client infers
// it: GraphQL has its own, anything under /search has its own, asking for an
// SBOM report has its own, Copilot's agent tasks have theirs (mission_control),
// everything else on the API is core, the fetching of
// that report included, and object storage is no bucket at all.
func bucketOf(path string) string {
	switch {
	case path == "/graphql":
		return "graphql"
	case strings.HasPrefix(path, "/search/"):
		return "search"
	case path == sbomPath+"/generate-report":
		return "dependency_sbom"
	case strings.HasPrefix(path, "/agents/"):
		return "mission_control"
	case OffAPI(path):
		return ""
	}
	return "core"
}

// answer is one response before it is written: what a request would be
// served if it carried no validator.
type answer struct {
	status      int
	contentType string
	body        []byte
	// etag is the validator of the fixture behind the body, empty for an
	// answer GitHub does not validate: a 404, a redirect, a GraphQL answer.
	etag       string
	location   string
	retryAfter string
	// cost is what the answer charges its bucket unless it becomes a 304.
	cost int
	// graphQL is the query text when the answer is to one, so the budget
	// block can be put under the alias the client asked for it by.
	graphQL string
}

const jsonType = "application/json; charset=utf-8"

// answer decides what a request is served.
func (s *Server) answer(r *http.Request, body []byte) answer {
	s.mu.Lock()
	broken := s.failing[r.URL.Path]
	s.mu.Unlock()
	if broken != 0 {
		// Charged, because a request that was made was made, and with no
		// validator, because there is no fixture behind it to validate.
		return answer{
			status: broken, contentType: jsonType, cost: 1,
			body: []byte(`{"message":"` + http.StatusText(broken) + `"}`),
		}
	}
	if r.URL.Path == jobLogPath {
		return answer{status: http.StatusFound, location: s.storage.URL + "/storage/2000000011.txt", cost: 1}
	}
	if a, ok := s.report(r.URL.Path); ok {
		return a
	}
	if a, ok := s.waiting(r); ok {
		return a
	}
	var query string
	if r.URL.Path == "/graphql" {
		query = graphQLQuery(body)
		if followAlias.MatchString(query) {
			return s.followed(query)
		}
	}
	routed, repo := r, ""
	if s.perRepo {
		routed, repo = asHelloWorld(r)
	}
	name := route(routed, body)
	if name == "" {
		name = s.overlaidRoute(routed)
	}
	switch name {
	case "":
		return answer{
			status: http.StatusNotFound, contentType: jsonType, cost: 1,
			body: []byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`),
		}
	case emptyPage:
		return answer{status: http.StatusOK, contentType: jsonType, body: []byte("[]"), etag: etagOf([]byte(emptyPage)), cost: 1}
	case graphQLUnknown:
		return answer{status: http.StatusOK, contentType: jsonType, body: []byte(graphQLNoFixture), cost: 1, graphQL: query}
	default:
		if _, own := s.bodies[repo+"~"+name]; repo != "" && own {
			name = repo + "~" + name
		}
		a := s.render(name)
		a.graphQL = query
		if name == outboundSearchFixture {
			a.body = s.narrowSearch(a.body, graphQLVariable(body, "query"))
		}
		a.body = s.narrowed(name, query, r.URL.Query(), a.body)
		switch {
		case OffAPI(r.URL.Path):
			// Off the API: nothing to charge and nothing to validate.
			a.cost, a.etag = 0, ""
		case query != "":
			// A POST is never conditional, and the gateway sends no
			// validator with a GraphQL answer.
			a.etag = ""
			// The budget probe is the one query GitHub does not charge
			// for (measured, see ghapi.GraphQLRate), and the block it
			// carries is still priced at one.
			if strings.TrimSpace(query) == ghapi.BudgetQuery {
				a.cost = 0
			}
		}
		return a
	}
}

// overlaidRoute is the fixture of a path answered only when an overlay
// carries it (see overlaid), or empty, a 404.
func (s *Server) overlaidRoute(r *http.Request) string {
	fixture, ok := overlaid[r.URL.Path]
	if !ok || s.bodies[fixture] == nil {
		return ""
	}
	if p := r.URL.Query().Get("page"); p != "" && p != "1" {
		return emptyPage
	}
	return fixture
}

// report answers the two calls behind the dependency photograph, as measured
// on api.github.com on 2026-12-02. The address of the report names that host
// and not the fake's, which is what a client behind a proxy is handed too.
func (s *Server) report(path string) (answer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path == sbomPath+"/generate-report" {
		id := "report-" + strconv.Itoa(len(s.reports)+1)
		s.reports[id] = 0
		return answer{
			status: http.StatusCreated, contentType: jsonType, cost: 1,
			body: []byte(`{"sbom_url":"https://api.github.com` + sbomPath + "/fetch-report/" + id + `"}`),
		}, true
	}
	id, ok := strings.CutPrefix(path, sbomPath+"/fetch-report/")
	if !ok {
		return answer{}, false
	}
	asked, made := s.reports[id]
	switch {
	case !made:
		return answer{
			status: http.StatusNotFound, contentType: jsonType, cost: 1,
			body: []byte(`{"message":"SBOM report not found or has expired."}`),
		}, true
	case asked == 0:
		s.reports[id]++
		return answer{status: http.StatusAccepted, contentType: jsonType, cost: 1, body: []byte(`{}`), retryAfter: "1"}, true
	default:
		return answer{status: http.StatusFound, contentType: jsonType, cost: 1, body: []byte(`{}`), location: s.storage.URL + sbomStorage}, true
	}
}

// graphQLQuery reads the query text out of a GraphQL request body.
func graphQLQuery(body []byte) string {
	var env struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	return env.Query
}

// graphQLVariable reads one string variable out of a GraphQL request body.
func graphQLVariable(body []byte, name string) string {
	var env struct {
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return ""
	}
	v, _ := env.Variables[name].(string)
	return v
}

// outboundSearchFixture answers the searches for the account's work in other
// people's repositories. It holds every such item, and each search is served
// the ones its qualifiers select; see narrowSearch.
const outboundSearchFixture = "graphql_search_issues.json"

// pullsFixture answers both reads of pull requests and issues: what moved, and
// the day's read of every open item.
const pullsFixture = "graphql_pulls.json"

// narrowed is a fixture's body as GitHub answers the request's own filters:
// the open items of the pulls answer to a query that asks for those alone,
// and the secret scanning list as secretAlertsAnswer says.
func (s *Server) narrowed(name, query string, q map[string][]string, body []byte) []byte {
	switch {
	case strings.HasSuffix(name, pullsFixture) && strings.Contains(query, "states: OPEN"):
		return s.openOnly(body)
	case strings.HasSuffix(name, secretAlertsFixture):
		return secretAlertsAnswer(body, q)
	}
	return body
}

// secretAlertsFixture answers a repository's secret scanning alert list.
const secretAlertsFixture = "secret_scanning_alerts.json"

// Secret is the value the fake hands back as each alert's secret to a
// request that does not hide it, as GitHub does; no suite may find it in a
// store.
const Secret = "ghp_FAKEGHSECRETTHATNOSTOREMAYHOLD000000" //nolint:gosec // made up, so a leak of it can be looked for

// secretAlertsAnswer is the secret scanning list as GitHub answers it, which
// the collector depends on in two ways: a `state` filters the alerts, and
// each alert carries its secret unless the request says hide_secret=true. The
// fixture is already in the order sort=updated&direction=desc asks for.
func secretAlertsAnswer(body []byte, q map[string][]string) []byte {
	var alerts []map[string]any
	if err := json.Unmarshal(body, &alerts); err != nil {
		return body
	}
	state, hidden := "", false
	if v := q["state"]; len(v) > 0 {
		state = v[0]
	}
	if v := q["hide_secret"]; len(v) > 0 {
		hidden = v[0] == "true"
	}
	out := alerts[:0]
	for _, a := range alerts {
		if state != "" && a["state"] != state {
			continue
		}
		if !hidden {
			a["secret"] = Secret
		}
		out = append(out, a)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return b
}

// openOnly keeps the open pull requests and issues of a pulls answer, which
// is what GitHub answers connections asked with states: OPEN. Served whole,
// the day's read of every open item would write the closed ones as well, and
// the suite could not tell a read that asks for the open items from one that
// asks for everything.
func (s *Server) openOnly(body []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var env map[string]any
	if err := dec.Decode(&env); err != nil {
		s.tb.Errorf("%s is not a pulls answer: %v", pullsFixture, err)
		return body
	}
	data, _ := env["data"].(map[string]any)
	repo, _ := data["repository"].(map[string]any)
	for _, conn := range []string{"pullRequests", "issues"} {
		c, ok := repo[conn].(map[string]any)
		if !ok {
			continue
		}
		nodes, _ := c["nodes"].([]any)
		kept := make([]any, 0, len(nodes))
		for _, n := range nodes {
			if node, _ := n.(map[string]any); node["state"] == "OPEN" {
				kept = append(kept, n)
			}
		}
		c["nodes"] = kept
	}
	out, err := json.Marshal(env)
	if err != nil {
		s.tb.Errorf("keeping the open items of %s: %v", pullsFixture, err)
		return body
	}
	return out
}

// narrowSearch is an issue search's answer cut to the items its query
// selects, by kind and by state, the way GitHub's search does.
//
// The collector runs five of these, one per kind and state, and writes each
// item with the kind and the state of the search that found it. Until 2.6.2
// the fake answered all five with every item, so a sweep wrote the merged pull
// request five times, as an open issue among them, and the dashboards drew
// those rows: two states of one item at one instant, which GitHub cannot
// produce, read as a tie the SQL broke differently in each store.
//
// The count is the fixture's less what the qualifiers left out, so an overlay
// that counts more than it serves, the way GitHub does past its thousandth
// result, still does after narrowing. A qualifier that selects by state or
// kind and is not one of those below fails the test rather than being read as
// "everything", which is how the old answers stayed wrong unnoticed.
func (s *Server) narrowSearch(body []byte, query string) []byte {
	keep, ok := s.searchSelects(query)
	if !ok {
		return body
	}
	var env struct {
		Data struct {
			Search map[string]json.RawMessage `json:"search"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		s.tb.Errorf("%s is not a search answer: %v", outboundSearchFixture, err)
		return body
	}
	var nodes []searchNode
	var count int
	if err := json.Unmarshal(env.Data.Search["nodes"], &nodes); err != nil {
		s.tb.Errorf("the nodes of %s: %v", outboundSearchFixture, err)
		return body
	}
	if err := json.Unmarshal(env.Data.Search["issueCount"], &count); err != nil {
		s.tb.Errorf("the issueCount of %s: %v", outboundSearchFixture, err)
		return body
	}
	kept := make([]searchNode, 0, len(nodes))
	for _, n := range nodes {
		if keep(n) {
			kept = append(kept, n)
		}
	}
	env.Data.Search["issueCount"] = json.RawMessage(strconv.Itoa(count - (len(nodes) - len(kept))))
	raw, err := json.Marshal(kept)
	if err != nil {
		s.tb.Errorf("narrowing %s: %v", outboundSearchFixture, err)
		return body
	}
	env.Data.Search["nodes"] = raw
	out, err := json.Marshal(map[string]any{"data": env.Data})
	if err != nil {
		s.tb.Errorf("narrowing %s: %v", outboundSearchFixture, err)
		return body
	}
	return out
}

// searchNode is one item of a search answer, kept whole so a narrowed answer
// serves it exactly as the fixture spells it.
type searchNode map[string]json.RawMessage

// pull reports whether the item is a pull request. GitHub's own url for it
// says so, and a pull request the fixture spells without mergedAt, one still
// open, is still one.
func (n searchNode) pull() bool {
	var url string
	_ = json.Unmarshal(n["url"], &url)
	return strings.Contains(url, "/pull/")
}

// set reports whether a timestamp of the item is there: a closedAt or a
// mergedAt that is null, or absent, is an item not yet closed or merged.
func (n searchNode) set(key string) bool {
	raw, ok := n[key]
	return ok && string(raw) != "null"
}

// searchSelects is the test an item has to pass to be in the answer to query,
// and false when the query names no kind or state at all, which is a search
// the fake answers whole.
func (s *Server) searchSelects(query string) (func(searchNode) bool, bool) {
	var tests []func(searchNode) bool
	for q := range strings.FieldsSeq(query) {
		switch q {
		case "is:pr", "type:pr":
			tests = append(tests, searchNode.pull)
		case "is:issue", "type:issue":
			tests = append(tests, func(n searchNode) bool { return !n.pull() })
		case "is:open":
			tests = append(tests, func(n searchNode) bool { return !n.set("closedAt") })
		case "is:closed":
			tests = append(tests, func(n searchNode) bool { return n.set("closedAt") })
		case "is:merged":
			tests = append(tests, func(n searchNode) bool { return n.pull() && n.set("mergedAt") })
		case "is:unmerged":
			// Open or closed without a merge: GitHub's is:unmerged, which
			// is why the collector pairs it with is:closed.
			tests = append(tests, func(n searchNode) bool { return n.pull() && !n.set("mergedAt") })
		default:
			if strings.HasPrefix(q, "is:") || strings.HasPrefix(q, "type:") || strings.HasPrefix(q, "state:") {
				s.tb.Errorf("the fake does not know the search qualifier %s in %q, so it cannot "+
					"say which of its items the search selects", q, query)
			}
		}
	}
	if len(tests) == 0 {
		return nil, false
	}
	return func(n searchNode) bool {
		for _, test := range tests {
			if !test(n) {
				return false
			}
		}
		return true
	}, true
}

// etagOf is the validator of a fixture: a digest of the file as it is on
// disk, before any token is rendered, so it is the same for every request
// that lands on the fixture and different for every other fixture. Strong
// rather than weak, quoted, the way GitHub sends them.
func etagOf(fixture []byte) string {
	sum := sha256.Sum256(fixture)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// withBudget puts the budget block under the alias the client selects it by,
// beside whatever the fixture's data already holds, so every GraphQL answer
// prices itself the way api.github.com's do: this query cost one, and the
// bucket has been charged used so far. A body that is not a data envelope,
// an errors-only answer for one, is left as it is.
func withBudget(body []byte, used int, reset time.Time) []byte {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil || len(env["data"]) == 0 {
		return body
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(env["data"], &data); err != nil || data == nil {
		return body
	}
	block, err := json.Marshal(map[string]any{
		"limit": budgets["graphql"], "cost": 1, "used": used,
		"remaining": budgets["graphql"] - used, "resetAt": reset.Format(time.RFC3339),
	})
	if err != nil {
		return body
	}
	data[ghapi.RateLimitAlias] = block
	if env["data"], err = json.Marshal(data); err != nil {
		return body
	}
	out, err := json.Marshal(env)
	if err != nil {
		return body
	}
	return out
}

// route names the fixture that answers this request, "" for a 404 and
// emptyPage for a page past the first.
func route(r *http.Request, body []byte) string {
	q := r.URL.Query()
	switch r.URL.Path {
	case "/graphql":
		return graphQLFixture(body)
	case repoPath + "/actions/runs":
		switch q.Get("status") {
		case "failure":
			return "actions_runs_failed.json"
		case "action_required":
			// No run of the fixtures waits for approval unless a test says
			// one does: see SetApproval.
			return "actions_runs_none_waiting.json"
		}
		return "actions_runs.json"
	case "/user/packages":
		if q.Get("package_type") == "container" {
			return "packages_container.json"
		}
		return emptyPage
	case orgPath + "/packages":
		// The organization's own package, attached to no repository, read
		// by the profile family under user octo-org.
		if q.Get("package_type") == "container" {
			return "org_packages_container.json"
		}
		return emptyPage
	case repoPath + "/rulesets/rule-suites":
		// GitHub filters by result and looks back a day without a window,
		// so the fake answers only the month, and each result its own.
		if q.Get("time_period") != "month" || (q.Get("page") != "" && q.Get("page") != "1") {
			return emptyPage
		}
		switch q.Get("rule_suite_result") {
		case "bypass":
			return "rule_suites_bypass.json"
		case "fail":
			return "rule_suites_fail.json"
		}
		return emptyPage
	}
	name, ok := rest[r.URL.Path]
	switch {
	case !ok:
		return ""
	case q.Get("page") != "" && q.Get("page") != "1":
		return emptyPage
	default:
		return name
	}
}

// graphQLFixture reads the query out of the body and matches it against the
// markers.
func graphQLFixture(body []byte) string {
	query := graphQLQuery(body)
	if query == "" {
		return graphQLUnknown
	}
	// The budget probe is matched by equality against the constant the client
	// sends, because no substring of it identifies the probe: the same block is
	// injected into the root of every other query as well.
	if strings.TrimSpace(query) == ghapi.BudgetQuery {
		return "graphql_rate_limit.json"
	}
	for _, q := range graphQL {
		if strings.Contains(query, q.marker) {
			return q.fixture
		}
	}
	return graphQLUnknown
}

// render is a fixture as it is served: its tokens replaced, its type set by
// its extension, and the validator of the file it came from beside it.
func (s *Server) render(name string) answer {
	body, ok := s.bodies[name]
	if !ok {
		s.tb.Errorf("no fixture named %s", name)
		return answer{status: http.StatusInternalServerError, cost: 1}
	}
	// The tokens are replaced whatever the file is. A job log is plain text
	// and every line of it starts with a timestamp the collector parses, so a
	// fixture served without its tokens resolved reaches a collector as the
	// literal "@DAYS_AGO_5@" and is read as the zero time, quietly.
	a := answer{
		status: http.StatusOK, etag: etagOf(body), cost: 1,
		body: s.resolve(body),
	}
	switch {
	case strings.HasSuffix(name, ".json"):
		a.contentType = jsonType
	case strings.HasSuffix(name, ".html"):
		a.contentType = "text/html; charset=utf-8"
	default:
		a.contentType = "text/plain; charset=utf-8"
	}
	return a
}

// resolve is a fixture with its tokens replaced: the moment this ran, the day
// it ran on, and every date a fixture spelled as an offset from that day.
//
// "@TODAY@" is the start of that day and not the moment this ran because a
// dated point carries its own date as part of its identity, so a fixture that
// spells one "@NOW@" gives two sweeps of the same test two different points.
// TestFileSinkWritesTheSamePointsInBothFormats caught that on a sponsorship
// whose two renderings were sixteen seconds apart. The start of the day is
// recent enough for any dashboard window and is the same string for both
// sweeps, except across midnight, which is rare and loud.
func (s *Server) resolve(body []byte) []byte {
	now := s.now()
	soon := now.Add(time.Hour)
	today := now.Truncate(24 * time.Hour)
	out := strings.ReplaceAll(string(body), "@NOW@", now.Format(time.RFC3339))
	out = strings.ReplaceAll(out, "@TODAY@", today.Format(time.RFC3339))
	out = strings.ReplaceAll(out, "@SOON_EPOCH@", strconv.FormatInt(soon.Unix(), 10))
	out = strings.ReplaceAll(out, "@SOON@", soon.Format(time.RFC3339))
	out = weekEpochMarker.ReplaceAllStringFunc(out, s.weekEpoch)
	if strings.Contains(out, pagesSiteMarker) {
		out = strings.ReplaceAll(out, pagesSiteMarker, PagesSite())
	}
	return []byte(daysAgoMarker.ReplaceAllStringFunc(out, s.agoDate))
}

// pagesSiteMarker is the token a fixture names the Pages site's host by.
const pagesSiteMarker = "@PAGES_SITE@"

// pagesSite is the TLS server PagesSite names, one per test binary.
var pagesSite struct {
	once    sync.Once
	address string
}

// PagesSite is the address, 127.0.0.1 and a port, of the TLS server the
// fixtures name as the host of the account's Pages site, so that the handshake
// the inventory family makes with that host never leaves the machine. It
// presents the certificate net/http/httptest presents, which no system trusts:
// a sweep writes the site as served a certificate of unknown authority, issued
// by Acme Co, the same on every machine.
//
// One for the whole test binary and never closed, as the rate limits' reset is
// one instant per binary: the address is part of the site's url and domain,
// and the three sweeps behind the containerised suite's stores, each with its
// own fake, have to write the same ones.
func PagesSite() string {
	pagesSite.once.Do(func() {
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		// The collector hangs up after the handshake and refuses the
		// certificate, which the server would otherwise print every sweep.
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
		pagesSite.address = srv.Listener.Addr().String()
	})
	return pagesSite.address
}

// daysAgoMarker matches "@DAYS_AGO_12@" and "@DAYS_AHEAD_90@", which become
// the date twelve days before or ninety days after the fake's today, without a
// time, so a fixture spells the hour itself: "@DAYS_AGO_12@T16:00:00Z".
//
// A dashboard asks for the last day, week or month, and a fixture that writes
// the date it was authored on drifts out of those windows one panel at a time.
// The day a pull request merged on crossed now-30d between one scheduled run
// and the next, and four panels of every store went blank with nothing having
// changed in the code. Counting back from today keeps a fixture the same
// distance from the present for as long as it exists, which is what the
// fixture meant in the first place. Ahead is the same argument pointed the
// other way: an artifact that expires, a milestone that is due and a payout
// that has not happened yet are all wrong once the day they name goes past.
var daysAgoMarker = regexp.MustCompile(`@DAYS_(AGO|AHEAD)_(\d+)@`)

// agoDate is that replacement, against whatever clock this fake was given. It
// counts whole days from the start of that day for the reason a dated point
// gives: a point carries its own date, so two sweeps of one test have to spell
// it identically.
func (s *Server) agoDate(marker string) string {
	m := daysAgoMarker.FindStringSubmatch(marker)
	n, err := strconv.Atoi(m[2])
	if err != nil {
		// Unreachable through the regexp, which matches digits and nothing
		// else, and said out loud rather than returned quietly: a marker served
		// as itself is a fixture that arrives with "@DAYS_AGO_10@" where a date
		// should be, and what fails then is a collector three packages away.
		s.tb.Errorf("fixture marker %s: %v", marker, err)
		return marker
	}
	if m[1] == "AGO" {
		n = -n
	}
	return s.now().Truncate(24*time.Hour).AddDate(0, 0, n).Format(time.DateOnly)
}

// weekEpochMarker matches "@WEEK_EPOCH_2@", which becomes the week two before
// the fake's current one as the star history spells a week: the Unix second
// of its Sunday at 00:00 UTC, a bare number rather than a date.
//
// A token rather than a number written out for the reason the day offsets
// have one, and more so: a week is a row in every star panel, and a literal
// epoch drifts out of the window a dashboard asks for without anything in
// the fixture looking like a date. TestNoFixtureWritesOutARecentEpoch is the
// guard that makes a written-out one fail.
var weekEpochMarker = regexp.MustCompile(`@WEEK_EPOCH_(\d+)@`)

// weekEpoch is that replacement, against whatever clock this fake was given.
// It starts from the day, not the moment, so two sweeps of one test in the
// same week spell every week identically.
func (s *Server) weekEpoch(marker string) string {
	m := weekEpochMarker.FindStringSubmatch(marker)
	n, err := strconv.Atoi(m[1])
	if err != nil {
		// Unreachable through the regexp, and said out loud for the reason
		// agoDate gives.
		s.tb.Errorf("fixture marker %s: %v", marker, err)
		return marker
	}
	today := s.now().Truncate(24 * time.Hour)
	sunday := today.AddDate(0, 0, -int(today.Weekday())-7*n)
	return strconv.FormatInt(sunday.Unix(), 10)
}

// FreezeAt stops the fake's clock, so every relative date in its fixtures
// resolves to the same day however long from now this runs.
//
// Three suites need this. The card gallery draws the pictures committed under
// site/src/assets and a test compares them byte for byte, so the data behind
// them has to be the same data every day. The sweep test in internal/run that
// runs two sweeps days apart needs the fixtures to stand still between them,
// so that only the runner's clock moves. And the containerised suite freezes
// every fake it starts at its one instant, the one each collector it runs
// dates itself by, so that the three processes that load its stores read the
// same fixtures as of the same moment. Everywhere else the point of a
// relative date is that it moves. Call it before the first request.
//
// The rate limits' reset does not follow it (see resetAt), so no test of the
// reserve may rely on a reset that moves.
func (s *Server) FreezeAt(at time.Time) {
	s.now = at.UTC
}

// resetAt is the instant every fake of one test binary says its buckets reset
// at. A reset computed per request moved seconds_to_reset between two sweeps
// of one instant; one computed from a frozen clock would sit in the past of
// the wall clock the client's brake reads, which would take the window for
// turned over. One instant an hour from the binary's start is neither.
var resetAt = time.Now().UTC().Truncate(time.Second).Add(time.Hour)

// The offsets the fixtures spell their dates with, for the assertions that
// have to name one. A test that wrote the date out instead would be checking a
// day the fixture had stopped mentioning: that is how the release of 2.4.0
// came to fail with four dashboard panels of every store answering nothing,
// twelve hours after the same suite had passed.
const (
	// TrafficDaysAgo is the traffic day carrying 120 views (traffic_views.json).
	TrafficDaysAgo = 12
	// RunDaysAgo is the workflow run that finished at 10:04:10
	// (actions_runs.json).
	RunDaysAgo = 4
)

// DaysAgo is the UTC midnight n days before today, for a test that has to name
// the day a fixture spelled as an offset. Resolving it here rather than
// writing the date out is what stops the assertion and the fixture drifting
// apart.
func DaysAgo(n int) time.Time { return DaysAgoFrom(time.Now(), n) }

// DaysAgoDate is that day as a fixture spells it.
func DaysAgoDate(n int) string { return DaysAgo(n).Format(time.DateOnly) }

// DaysAgoFrom is the UTC midnight n days before the day of at, for a test whose
// fakes are frozen at at rather than reading the wall clock.
func DaysAgoFrom(at time.Time, n int) time.Time {
	return at.UTC().Truncate(24*time.Hour).AddDate(0, 0, -n)
}

// DaysAgoDateFrom is that day as a fixture spells it.
func DaysAgoDateFrom(at time.Time, n int) string { return DaysAgoFrom(at, n).Format(time.DateOnly) }

// asHelloWorld reads a request for another of octocat's repositories as the
// same request for hello-world, and returns the name it replaced. A request
// that names hello-world, or no repository, comes back as it went in.
func asHelloWorld(r *http.Request) (routed *http.Request, repo string) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/"+Login+"/")
	if !ok {
		return r, ""
	}
	name, suffix, _ := strings.Cut(rest, "/")
	if name == "" || repoPath == "/repos/"+Login+"/"+name {
		return r, ""
	}
	routed = r.Clone(r.Context())
	routed.URL.Path = repoPath
	if suffix != "" {
		routed.URL.Path += "/" + suffix
	}
	return routed, name
}

// TwinRun is the run of the fixtures that finished in the same second as run
// 1000163135, of the same workflow, event, conclusion and actor, with a job
// of the same name: the pair 2.10.0 gives an instant of its own each.
const TwinRun = 1000163136

// DropTwinRun takes TwinRun out of the run listing. A Graphite path holds one
// value a second, so Graphite keeps one run of the pair by construction and
// every other store two, and a suite that compares what the stores draw would
// read that as a difference on every panel over runs or jobs. It is called
// before the first request.
func (s *Server) DropTwinRun() {
	s.tb.Helper()
	dec := json.NewDecoder(bytes.NewReader(s.bodies["actions_runs.json"]))
	dec.UseNumber()
	var listing struct {
		Total json.Number      `json:"total_count"`
		Runs  []map[string]any `json:"workflow_runs"`
	}
	if err := dec.Decode(&listing); err != nil {
		s.tb.Fatalf("actions_runs.json: %v", err)
	}
	kept := listing.Runs[:0]
	for _, r := range listing.Runs {
		if id, _ := r["id"].(json.Number); id.String() != strconv.Itoa(TwinRun) {
			kept = append(kept, r)
		}
	}
	if len(kept) == len(listing.Runs) {
		s.tb.Fatalf("actions_runs.json holds no run %d", TwinRun)
	}
	body, err := json.Marshal(map[string]any{"total_count": len(kept), "workflow_runs": kept})
	if err != nil {
		s.tb.Fatal(err)
	}
	s.bodies["actions_runs.json"] = body
}
