package collect

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// RuleSuites records every push the rules of a repository did not simply let
// through: each one somebody bypassed, and each one they blocked, dated when it
// was pushed, with the rules it failed and GitHub's reason for each.
//
// gh_ruleset_rule says who MAY walk past a rule. Nothing else collected says
// who DID, and GitHub keeps the answer for a month: the rule suites list,
// asked with time_period=month at 12:26 UTC on 2026-12-08, reached back to
// 15:50 UTC on 2026-11-08 on the busiest repository, which is pushed to every
// day, and to 2026-11-02 when asked on 2026-12-02. Measured on 2026-12-08 over
// the account's 83 repositories, 17 suites in the month were bypasses, 16 in
// one repository and 1 in another, none failed, and 333 passed.
//
// Passes are not read. GitHub often writes one suite per commit rather than
// one per push, up to six on main in one second with different commits, so a
// row per pass collides with its neighbors on every identity a series can
// afford, and the 242 passes of the busiest repository's month are three pages
// that change with every push, so their ETag never saves a request. A bypass
// or a failure is rare enough to be a row of its own.
//
// Every repository is asked, not only those with a ruleset. Classic branch
// protection is judged by the same machinery and its bypasses are listed
// here too, with the source protected_branch and no ruleset name: the one
// bypass of jmrplens/jmrp.io in the month was the classic rule requiring a
// pull request, in a repository whose ruleset passed.
//
// The list needs admin on the repository. A token with push alone, and one
// that cannot see the repository's settings at all, is answered 404 (measured
// on conda-forge/phonometry-feedstock and cli/cli on 2026-12-08), with no
// ETag, so the refusal is remembered for a day like every other one. The list
// and each suite's detail carry an ETag and answer 304 to it.
type RuleSuites struct {
	// Walk bounds the list. A sweep reads up to ten pages of each result,
	// which is the whole month of any repository measured many times over; a
	// backfill keeps paging and stops at its date. GitHub keeps a month, so
	// no walk reaches further back than that.
	Walk Walk
	// Refusals remembers the repositories whose rule suites this token may not
	// read.
	Refusals *Refusals
}

// ruleSuiteWindow is the time_period every list is asked with, the longest
// GitHub serves. It is sent every time because its absence is not an error:
// with none the list looks back a day, and so does any value it does not
// know, "year" and "Month" included, with a 200 and no word that the window
// was not the one asked for (measured 2026-12-08: 0 suites for no period,
// day, year, foo and Month on a repository with 68 in its month).
const ruleSuiteWindow = "month"

// ruleSuiteResults are the results read, one list each. A result GitHub does
// not know is ignored as quietly as the window: rule_suite_result=foo and
// BYPASS both answered every result, passes included, so the answer is
// checked against what was asked rather than trusted.
var ruleSuiteResults = []string{"bypass", "fail"}

// ruleSuitePages is the sweep's bound on each list.
const ruleSuitePages = 10

// ruleSuite is one row of the list, and the head of its detail.
type ruleSuite struct {
	ID               int64     `json:"id"`
	ActorID          int64     `json:"actor_id"`
	ActorName        string    `json:"actor_name"`
	BeforeSHA        string    `json:"before_sha"`
	AfterSHA         string    `json:"after_sha"`
	Ref              string    `json:"ref"`
	PushedAt         time.Time `json:"pushed_at"`
	Result           string    `json:"result"`
	EvaluationResult string    `json:"evaluation_result"`
}

// ruleSuiteDetail is the part of one suite's detail the rows need: every rule
// the push was judged by, passed or not.
type ruleSuiteDetail struct {
	RuleEvaluations []ruleEvaluation `json:"rule_evaluations"`
}

// ruleEvaluation is one rule's verdict on one push. The source is a ruleset,
// classic branch protection (protected_branch, with no id or name) or a
// feature that judges pushes on its own, such as secret_scanning.
type ruleEvaluation struct {
	RuleSource struct {
		Type string `json:"type"`
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"rule_source"`
	Enforcement string `json:"enforcement"`
	Result      string `json:"result"`
	RuleType    string `json:"rule_type"`
	Details     string `json:"details"`
}

// zeroSHA is what before_sha says of a ref the push created and after_sha of
// one it deleted.
const zeroSHA = "0000000000000000000000000000000000000000"

// Collect takes the sweep time like every per-repository collector and does
// not use it: every row is dated when the push happened.
func (rs RuleSuites) Collect(ctx context.Context, c *ghapi.Client, repo Repo, _ time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)
	var (
		points []sink.Point
		failed []error
	)
	for _, result := range ruleSuiteResults {
		suites, err := rs.list(ctx, c, repo, result)
		if err != nil {
			if isSkippable(err) {
				// One answer for the repository: a token that may not read
				// the bypasses may not read the failures either.
				return points, errors.Join(failed...)
			}
			failed = append(failed, err)
		}
		for _, s := range suites {
			// Who pushed is the field actor_login and no tag: GitHub frees a
			// renamed login and gives it to whoever asks, and as a tag a
			// rename made the push a second row.
			tags := merge(base, map[string]string{"result": result, "ref_type": refType(s.Ref)})
			page := suitePage(repo.FullName, s)
			pts, answered, detailErr := rs.failures(ctx, c, repo, tags, s, page)
			if detailErr != nil {
				// One suite GitHub will not detail does not lose the rest,
				// and writes nothing itself: a row without the rules it
				// failed would be counted as a push that failed none, and
				// a later pass that reads the detail would add its rules
				// beside it, so the pass says it failed and the next one
				// writes the suite whole.
				failed = append(failed, detailErr)
				continue
			}
			if !answered {
				continue
			}
			// The suite id is no tag, since it is a new series per push, so
			// two suites of one repository, result and ref kind in one second
			// are one row: GitHub writes a suite per commit, and a push of
			// several commits past a rule is one bypass to whoever reads the
			// row. Each is a member, and sink.Settle folds them into the row
			// that counts them, keeping the newest suite's details and naming
			// every pusher of the second in actor_login.
			who := member(s.ID)
			row := suiteRow(tags, s, page, pts)
			row.Member = who
			points = append(points, row)
			for _, p := range pts {
				p.Member = who
				points = append(points, p)
			}
		}
	}
	return points, errors.Join(failed...)
}

// list reads one result's suites of the month, newest first, keeping only
// those GitHub says have the result asked for.
func (rs RuleSuites) list(ctx context.Context, c *ghapi.Client, repo Repo, result string) ([]ruleSuite, error) {
	prefix := "/repos/" + repo.FullName + "/rulesets/rule-suites?time_period=" + ruleSuiteWindow +
		"&rule_suite_result=" + result + "&per_page=100&page="
	var out []ruleSuite
	// The list pages by number over a month that grows at its head, so a
	// push between two pages moves the last suite of one onto the next: a
	// suite read twice would be asked for its detail twice and counted
	// twice in its row.
	seen := map[int64]bool{}
	for page := 1; page <= rs.Walk.limit(ruleSuitePages); page++ {
		var batch []ruleSuite
		if _, _, err := rs.Refusals.GetJSON(ctx, c, prefix+strconv.Itoa(page), &batch, ""); err != nil {
			if page > 1 && (isSkippable(err) || isPaginationLimit(err)) {
				return out, nil
			}
			return withoutEdgeSuites(out), err
		}
		for _, s := range batch {
			if rs.Walk.past(s.PushedAt) {
				// The suites of this one's second that are inside the bound
				// are the edge: the rest of that second is not read.
				sec := s.PushedAt.Truncate(time.Second)
				return slices.DeleteFunc(out, func(kept ruleSuite) bool {
					return kept.PushedAt.Truncate(time.Second).Equal(sec)
				}), nil
			}
			if s.Result != result || s.PushedAt.IsZero() || seen[s.ID] {
				continue
			}
			seen[s.ID] = true
			out = append(out, s)
		}
		if len(batch) < 100 {
			return out, nil
		}
	}
	// The cap, on a full page.
	return withoutEdgeSuites(out), nil
}

// withoutEdgeSuites leaves out the suites of the oldest second of a list that
// stopped with suites still to read, for the reason withoutEdge gives.
func withoutEdgeSuites(suites []ruleSuite) []ruleSuite {
	if len(suites) == 0 {
		return suites
	}
	oldest := suites[0].PushedAt.Truncate(time.Second)
	for _, s := range suites[1:] {
		if sec := s.PushedAt.Truncate(time.Second); sec.Before(oldest) {
			oldest = sec
		}
	}
	return slices.DeleteFunc(suites, func(s ruleSuite) bool { return s.PushedAt.Truncate(time.Second).Equal(oldest) })
}

// failures reads one suite's detail and makes a row of every rule that
// failed. The rules that passed are left out: they say nothing a pass would
// not, and the detail lists every rule the push was judged by, secret
// scanning's included. The bool is false when there is no detail to read,
// and then the suite is no row either.
func (rs RuleSuites) failures(ctx context.Context, c *ghapi.Client, repo Repo, tags map[string]string, s ruleSuite, page string) ([]sink.Point, bool, error) {
	var detail ruleSuiteDetail
	path := "/repos/" + repo.FullName + "/rulesets/rule-suites/" + strconv.FormatInt(s.ID, 10)
	if _, _, err := rs.Refusals.GetJSON(ctx, c, path, &detail, ""); err != nil {
		if isSkippable(err) {
			// Aged out between the list and the read.
			return nil, false, nil
		}
		return nil, false, err
	}
	var points []sink.Point
	for _, e := range detail.RuleEvaluations {
		if e.Result != "fail" {
			continue
		}
		fields := withURL(map[string]any{"failures": 1, "suite_id": s.ID}, page)
		pusher(fields, s)
		setNonEmpty(fields, "ref", s.Ref)
		// The reason is free text and differs from push to push ("is
		// expected" or "is failing", and the check's own name), so it is a
		// value and never part of the row's identity.
		setNonEmpty(fields, "reason", e.Details)
		// Enforcement is the ruleset's, one per rule, and can be "evaluate"
		// on an enterprise, where a failure blocked nothing.
		setNonEmpty(fields, "enforcement", e.Enforcement)
		// A ruleset is renamed in place and keeps its id, and a repository's
		// ruleset and its organization's can share a name, so the row is
		// told apart by the id and the name is only what it was called on
		// the day. Classic branch protection and a feature such as secret
		// scanning have no id.
		rulesetID := noneTag
		if e.RuleSource.ID != 0 {
			rulesetID = strconv.FormatInt(e.RuleSource.ID, 10)
		}
		setNonEmpty(fields, "ruleset_name", e.RuleSource.Name)
		// The rule and where it came from are tags: one push that fails two
		// rules, pull_request and required_status_checks of one ruleset as
		// measured, is two rows, and without them the second would overwrite
		// the first.
		points = append(points, sink.Point{
			Measurement: "gh_rule_failure",
			Tags: merge(tags, map[string]string{
				"source":     strings.ToLower(orNone(e.RuleSource.Type)),
				"ruleset_id": rulesetID,
				"rule_type":  orNone(e.RuleType),
			}),
			Fields: fields,
			Time:   s.PushedAt,
		})
	}
	return points, true, nil
}

// suiteRow is the push itself, naming the rules it failed so that one line
// says what was walked past: the log renders this row and not each rule.
func suiteRow(tags map[string]string, s ruleSuite, page string, failures []sink.Point) sink.Point {
	fields := withURL(map[string]any{"suites": 1, "suite_id": s.ID}, page)
	var rules []string
	for _, f := range failures {
		if r := f.Tags["rule_type"]; !slices.Contains(rules, r) {
			rules = append(rules, r)
		}
	}
	setNonEmpty(fields, "failed_rules", strings.Join(rules, ","))
	setNonEmpty(fields, "ref", s.Ref)
	setNonEmpty(fields, "before_sha", s.BeforeSHA)
	setNonEmpty(fields, "after_sha", s.AfterSHA)
	// Only an enterprise ruleset in evaluate mode sets it: what the push
	// would have met had every rule been enforced.
	setNonEmpty(fields, "evaluation_result", s.EvaluationResult)
	pusher(fields, s)
	return sink.Point{Measurement: "gh_rule_suite", Tags: tags, Fields: fields, Time: s.PushedAt}
}

// pusher writes who pushed: the login on every row with the fallback the tag
// had, and the id beside it, which gh_rule_suite has carried since 2.9.0 and
// gh_rule_failure since 2.12.0.
func pusher(fields map[string]any, s ruleSuite) {
	fields["actor_login"] = orNone(s.ActorName)
	withID(fields, "actor_id", s.ActorID)
}

// refType is the kind of ref a suite judged, from its full name. A ref of
// another namespace is "other" rather than guessed at.
func refType(ref string) string {
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		return "branch"
	case strings.HasPrefix(ref, "refs/tags/"):
		return "tag"
	case ref == "":
		return noneTag
	}
	return "other"
}

// suitePage is the page that shows what the push put there. GitHub's own page
// for a suite is in the repository's settings and has no documented address,
// so a branch links to the commit pushed, or to the one a deletion removed,
// and a tag to the tag's tree: a tag's after_sha is the tag object, which the
// commit page answers 404 for (measured on four release tags). A deleted tag,
// and a ref of another kind, links nowhere.
func suitePage(fullName string, s ruleSuite) string {
	switch refType(s.Ref) {
	case "branch":
		sha := s.AfterSHA
		if sha == zeroSHA {
			sha = s.BeforeSHA
		}
		if sha == zeroSHA {
			return ""
		}
		return githubPage(fullName, "commit", sha)
	case "tag":
		if s.AfterSHA == zeroSHA || s.AfterSHA == "" {
			return ""
		}
		name := strings.TrimPrefix(s.Ref, "refs/tags/")
		parts := strings.Split(name, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return githubPage(fullName, "tree", strings.Join(parts, "/"))
	}
	return ""
}
