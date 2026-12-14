package collect

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

const ruleSuitesPath = "/repos/octocat/hello-world/rulesets/rule-suites"

// ruleSuiteRoutes answers each list with the fixture of the result it asked
// for and every detail with its own, the way GitHub filters: a list asked for
// any other result, or for none, gets the passes no row may carry.
func ruleSuiteRoutes(f *fixtureServer) {
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("rule_suite_result") {
		case "bypass":
			f.write(w, "rule_suites_bypass.json")
		case "fail":
			f.write(w, "rule_suites_fail.json")
		default:
			_, _ = w.Write([]byte(`[{"id": 1, "actor_name": "octocat", "ref": "refs/heads/main", "pushed_at": "2026-09-03T10:00:00Z", "result": "pass"}]`))
		}
	})
	for _, id := range []string{"5462078537", "5292579994", "5277256979", "5501234567"} {
		f.file(ruleSuitesPath+"/"+id, "rule_suite_"+id+".json")
	}
}

// ruleSuitePage is a list of n bypasses on main from id first, a minute apart
// and newest first, every one of which answers a detail failing one rule.
func ruleSuitePage(f *fixtureServer, first, n int) []map[string]any {
	detail := []byte(`{"rule_evaluations": [{"rule_source": {"type": "ruleset", "id": 21, "name": "protect main"}, "enforcement": "active", "result": "fail", "rule_type": "pull_request"}]}`)
	rows := make([]map[string]any, n)
	for i := range rows {
		id := first + i
		rows[i] = map[string]any{
			"id": id, "actor_name": "octocat", "ref": "refs/heads/main",
			"pushed_at": time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).Add(-time.Duration(id-1000) * time.Minute),
			"result":    "bypass",
		}
		f.handle(ruleSuitesPath+"/"+strconv.Itoa(id), func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(detail) })
	}
	return rows
}

// TestRuleSuitesAreThePushesTheRulesDidNotLetThrough is the shape of both
// measurements: one row per bypassed or blocked push at the second it was
// pushed, and one per rule it failed, the rules that passed left out.
func TestRuleSuitesAreThePushesTheRulesDidNotLetThrough(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_rule_suite", "gh_rule_failure")
	if got := len(only(t, points, "gh_rule_suite")); got != 4 {
		t.Errorf("got %d suites, want the three bypasses and the one failure", got)
	}
	// Two rules of one push, one each of two more, one of the failure; the
	// eight rules that passed are no row.
	if got := len(only(t, points, "gh_rule_failure")); got != 5 {
		t.Errorf("got %d failed rules, want 5", got)
	}

	// Pushed at 18:00:24 two hours ahead of UTC: the row is at that instant.
	main := findWith(t, points, "gh_rule_suite", map[string]string{"result": "bypass", "ref_type": "branch", "actor_login": "octocat"})
	if want := time.Date(2026, 8, 30, 16, 0, 24, 0, time.UTC); !main.Time.Equal(want) {
		t.Errorf("newest bypass is dated %s, want %s", main.Time, want)
	}
	if got := fieldInt(t, main, "suite_id"); got != 5462078537 {
		t.Errorf("suite_id = %d", got)
	}
	if main.Fields["ref"] != "refs/heads/main" || main.Fields["after_sha"] != "2bde80c2774c2db77282cd3b719b2852aa8f3093" {
		t.Errorf("fields = %v", main.Fields)
	}
	if got := main.Fields["failed_rules"]; got != "pull_request,required_status_checks" {
		t.Errorf("rules = %v, want the two the push failed, in GitHub's order", got)
	}
	if got := main.Fields["url"]; got != "https://github.com/octocat/hello-world/commit/2bde80c2774c2db77282cd3b719b2852aa8f3093" {
		t.Errorf("a branch push links to %v, want the commit pushed", got)
	}

	// One push failing two rules of one ruleset is two rows, told apart by
	// the rule, with GitHub's reason as a value.
	pr := find(t, points, "gh_rule_failure", map[string]string{"source": "ruleset", "ruleset_id": "21", "rule_type": "pull_request", "result": "bypass"})
	checks := find(t, points, "gh_rule_failure", map[string]string{"source": "ruleset", "ruleset_id": "21", "rule_type": "required_status_checks"})
	if !pr.Time.Equal(checks.Time) || !pr.Time.Equal(main.Time) {
		t.Errorf("the two rules of one push are at %s and %s, want both at the push, %s", pr.Time, checks.Time, main.Time)
	}
	if got := checks.Fields["reason"]; got != `Required status check "CI" is expected.` {
		t.Errorf("reason = %v", got)
	}
	// The name is what the ruleset was called that day, a value: a rename
	// keeps the id and must not open a second row.
	if got := checks.Fields["ruleset_name"]; got != "protect main" {
		t.Errorf("ruleset_name = %v", got)
	}
	if checks.Fields["enforcement"] != "active" || fieldInt(t, checks, "suite_id") != 5462078537 {
		t.Errorf("fields = %v", checks.Fields)
	}
}

// TestRuleSuitesNameWhereEachRuleCameFrom: classic branch protection, a tag
// ruleset and a blocked push each keep their own source, ruleset and link.
func TestRuleSuitesNameWhereEachRuleCameFrom(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}

	// Classic branch protection is judged by the same machinery, has no
	// ruleset, and is a row like any other.
	classic := find(t, points, "gh_rule_failure", map[string]string{"source": "protected_branch"})
	if classic.Tags["ruleset_id"] != noneTag || classic.Tags["rule_type"] != "pull_request" {
		t.Errorf("classic protection row tags = %v", classic.Tags)
	}
	if hasField(classic, "ruleset_name") {
		t.Errorf("classic protection has no ruleset, and the row carries ruleset_name %v", classic.Fields["ruleset_name"])
	}

	// A tag's after_sha is the tag object, which no commit page shows.
	tag := find(t, points, "gh_rule_suite", map[string]string{"ref_type": "tag"})
	if got := tag.Fields["url"]; got != "https://github.com/octocat/hello-world/tree/v3.8.0" {
		t.Errorf("a tag push links to %v, want the tag's tree", got)
	}
	creation := find(t, points, "gh_rule_failure", map[string]string{"ref_type": "tag"})
	if creation.Tags["rule_type"] != "creation" || creation.Tags["ruleset_id"] != "22" || creation.Fields["ruleset_name"] != "tag policy" {
		t.Errorf("tag rule tags = %v, fields = %v", creation.Tags, creation.Fields)
	}

	blocked := find(t, points, "gh_rule_failure", map[string]string{"result": "fail"})
	if blocked.Fields["actor_login"] != "hubot" || blocked.Tags["rule_type"] != "non_fast_forward" {
		t.Errorf("blocked push tags = %v", blocked.Tags)
	}
}

// TestRuleSuitesAskForTheMonthAndTheResult: every list names the month and
// the result, the only window and filter GitHub does not quietly replace, and
// nothing asks for the passes.
func TestRuleSuitesAskForTheMonthAndTheResult(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)

	if _, err := (RuleSuites{}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}

	lists := f.calls(ruleSuitesPath)
	if len(lists) != 2 {
		t.Fatalf("listed %d times, want once per result", len(lists))
	}
	for _, r := range lists {
		if r.Query["time_period"] != "month" {
			t.Errorf("a list asked time_period=%q, want month: with none GitHub looks back a day", r.Query["time_period"])
		}
		if res := r.Query["rule_suite_result"]; res != "bypass" && res != "fail" {
			t.Errorf("a list asked rule_suite_result=%q", res)
		}
	}
}

// TestRuleSuitesKeepOnlyTheResultAsked is what stands between a filter GitHub
// ignores and a row per pass: measured, rule_suite_result=foo answers every
// result with a 200.
func TestRuleSuitesKeepOnlyTheResultAsked(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// Every list answers the same mixed page, as an unknown filter does.
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"id": 1, "actor_name": "octocat", "ref": "refs/heads/main", "pushed_at": "2026-09-03T10:00:00Z", "result": "pass"},
			{"id": 5277256979, "actor_name": "octocat", "ref": "refs/heads/main", "pushed_at": "2026-08-21T14:06:39+02:00", "result": "bypass"}
		]`))
	})
	f.file(ruleSuitesPath+"/5277256979", "rule_suite_5277256979.json")

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	suites := only(t, points, "gh_rule_suite")
	if len(suites) != 1 || suites[0].Tags["result"] != "bypass" {
		t.Errorf("got %d suites (%v), want the bypass once and no pass", len(suites), suites)
	}
	if got := len(f.calls(ruleSuitesPath + "/1")); got != 0 {
		t.Errorf("read the detail of a pass %d times", got)
	}
}

// TestRuleSuitesOfOneSecondAreOneRow: GitHub writes a suite per commit, so a
// push of two commits past a rule is two suites with one identity. Each is a
// member of its own, so the batch carries no row twice and the Reducer counts
// two, and a store receives the one row sink.Fold makes of them, counted
// twice.
func TestRuleSuitesOfOneSecondAreOneRow(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("rule_suite_result") != "bypass" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[
			{"id": 12, "actor_name": "octocat", "ref": "refs/heads/main", "after_sha": "bbb", "pushed_at": "2026-09-03T10:00:00Z", "result": "bypass"},
			{"id": 11, "actor_name": "octocat", "ref": "refs/heads/main", "after_sha": "aaa", "pushed_at": "2026-09-03T10:00:00Z", "result": "bypass"}
		]`))
	})
	detail := `{"rule_evaluations": [{"rule_source": {"type": "ruleset", "id": 21, "name": "protect main"}, "enforcement": "active", "result": "fail", "rule_type": "pull_request", "details": "Changes must be made through a pull request."}]}`
	for _, id := range []string{"11", "12"} {
		f.handle(ruleSuitesPath+"/"+id, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(detail)) })
	}

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(sink.Distinct(points)) != len(points) {
		t.Fatalf("the batch carries a row twice: %v", points)
	}
	for _, p := range points {
		if p.Member != strconv.FormatInt(fieldInt(t, p, "suite_id"), 10) {
			t.Errorf("%s of suite %v names member %q, want its suite", p.Measurement, p.Fields["suite_id"], p.Member)
		}
	}
	points = sink.Fold(points)
	suite := only(t, points, "gh_rule_suite")
	if len(suite) != 1 || fieldInt(t, suite[0], "suites") != 2 || fieldInt(t, suite[0], "suite_id") != 12 {
		t.Errorf("suites = %v, want one row counting two, with the newest suite's id", suite)
	}
	rule := only(t, points, "gh_rule_failure")
	if len(rule) != 1 || fieldInt(t, rule[0], "failures") != 2 {
		t.Errorf("failed rules = %v, want one row counting two", rule)
	}
}

// TestRuleSuitesARepositoryThatRefusesIsAskedOnceADay: a token without admin
// on the repository is answered 404, carries no ETag, and is charged every
// time, so the refusal is remembered and the second list is not asked.
func TestRuleSuitesARepositoryThatRefusesIsAskedOnceADay(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(ruleSuitesPath, http.StatusNotFound, "Not Found")
	memory := &Refusals{}

	for range 2 {
		points, err := RuleSuites{Refusals: memory}.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil || len(points) != 0 {
			t.Fatalf("a 404 gave %d points and %v, want nothing and no error", len(points), err)
		}
	}
	if got := len(f.calls(ruleSuitesPath)); got != 1 {
		t.Errorf("asked %d times over two passes, want once: the first refusal stands for both lists and the next pass", got)
	}
	if got := len(memory.Standing()); got != 1 {
		t.Errorf("remembered %d refusals, want 1", got)
	}
}

// TestRuleSuitesADetailThatFailsWritesNothingOfItsSuite: a suite whose
// detail GitHub did not answer is no row that pass, neither the push nor its
// rules, and the pass says it failed with the other suites' rows in hand; the
// next pass that reads the detail writes the suite whole.
func TestRuleSuitesADetailThatFailsWritesNothingOfItsSuite(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)
	var down atomic.Bool
	down.Store(true)
	f.handle(ruleSuitesPath+"/5462078537", func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message": "Service Unavailable"}`))
			return
		}
		f.write(w, "rule_suite_5462078537.json")
	})
	rs := RuleSuites{Refusals: &Refusals{}}

	points, err := rs.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("a detail answered 503 twice is a failure, and the pass reported none")
	}
	for _, p := range points {
		if fieldInt(t, p, "suite_id") == 5462078537 {
			t.Errorf("the suite whose detail failed wrote a %s row: %v", p.Measurement, p)
		}
	}
	if got := len(only(t, points, "gh_rule_suite")); got != 3 {
		t.Errorf("got %d suites, want the three whose detail answered", got)
	}
	if got := len(only(t, points, "gh_rule_failure")); got != 3 {
		t.Errorf("got %d failed rules, want the three of the suites whose detail answered", got)
	}

	down.Store(false)
	points, err = rs.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(only(t, points, "gh_rule_suite")); got != 4 {
		t.Errorf("the next pass got %d suites, want all four", got)
	}
	main := findWith(t, points, "gh_rule_suite", map[string]string{"result": "bypass", "ref_type": "branch", "actor_login": "octocat"})
	if main.Fields["failed_rules"] != "pull_request,required_status_checks" {
		t.Errorf("the suite read on the next pass names rules %v", main.Fields["failed_rules"])
	}
	if got := len(only(t, points, "gh_rule_failure")); got != 5 {
		t.Errorf("the next pass got %d failed rules, want 5", got)
	}
}

// TestRuleSuitesADetailThatAgedOutIsNothing: a 404 for a suite the list just
// named is one aged out between the two reads. It is no row and no failure,
// on that pass and the next, which does not ask again.
func TestRuleSuitesADetailThatAgedOutIsNothing(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)
	gone := ruleSuitesPath + "/5277256979"
	f.status(gone, http.StatusNotFound, "Not Found")
	rs := RuleSuites{Refusals: &Refusals{}}

	for pass := range 2 {
		points, err := rs.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		for _, p := range points {
			if fieldInt(t, p, "suite_id") == 5277256979 {
				t.Errorf("pass %d: the suite that aged out wrote a %s row", pass, p.Measurement)
			}
		}
		if got := len(only(t, points, "gh_rule_suite")); got != 3 {
			t.Errorf("pass %d: got %d suites, want the other three", pass, got)
		}
	}
	if got := len(f.calls(gone)); got != 1 {
		t.Errorf("asked the aged-out detail %d times over two passes, want once", got)
	}
}

// TestRuleSuitesASuiteListedTwiceIsReadOnce: the list pages by number while
// pushes arrive at its head, so the last suite of one page can open the next.
// It is one suite, counted once, and its detail is asked once.
func TestRuleSuitesASuiteListedTwiceIsReadOnce(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	first := ruleSuitePage(f, 1000, 100)
	// The second page opens with the first page's last suite again.
	second := ruleSuitePage(f, 1099, 2)
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("rule_suite_result") != "bypass":
			_, _ = w.Write([]byte(`[]`))
		case q.Get("page") == "1":
			_ = json.NewEncoder(w).Encode(first)
		case q.Get("page") == "2":
			_ = json.NewEncoder(w).Encode(second)
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	})

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	suites := only(t, points, "gh_rule_suite")
	if len(suites) != 101 {
		t.Errorf("got %d suites, want the hundred of page one and the one new on page two", len(suites))
	}
	for _, s := range suites {
		if fieldInt(t, s, "suites") != 1 {
			t.Errorf("suite %d is counted %d times", fieldInt(t, s, "suite_id"), fieldInt(t, s, "suites"))
		}
	}
	if got := len(f.calls(ruleSuitesPath + "/1099")); got != 1 {
		t.Errorf("asked the repeated suite's detail %d times, want once", got)
	}
}

// TestRuleSuitesStopAtTheWalkBound: a backfill walks every page, newest
// first, until it passes its date.
func TestRuleSuitesStopAtTheWalkBound(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)

	since := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	points, err := RuleSuites{Walk: Walk{Pages: -1, Since: since}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range points {
		if p.Time.Before(since) {
			t.Errorf("a %s row dated %s is older than the bound %s", p.Measurement, p.Time, since)
		}
	}
	if got := len(only(t, points, "gh_rule_suite")); got != 2 {
		t.Errorf("got %d suites inside the bound, want the newest bypass and the failure", got)
	}
	if got := len(f.calls(ruleSuitesPath + "/5277256979")); got != 0 {
		t.Errorf("read the detail of a suite past the bound %d times", got)
	}
}

// TestRuleSuitesPageUntilAShortPage: a full page of a hundred asks the next,
// with the window and the filter on it too.
func TestRuleSuitesPageUntilAShortPage(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	rows := ruleSuitePage(f, 1000, 100)
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("rule_suite_result") != "bypass" || q.Get("page") != "1" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_ = json.NewEncoder(w).Encode(rows)
	})

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(only(t, points, "gh_rule_suite")); got != 100 {
		t.Errorf("got %d suites, want the hundred of the full page", got)
	}
	var pages []string
	for _, r := range f.calls(ruleSuitesPath) {
		if r.Query["rule_suite_result"] == "bypass" {
			pages = append(pages, r.Query["page"])
			if r.Query["time_period"] != "month" {
				t.Errorf("page %s asked time_period=%q", r.Query["page"], r.Query["time_period"])
			}
		}
	}
	if len(pages) != 2 || pages[1] != "2" {
		t.Errorf("asked pages %v, want 1 and then 2", pages)
	}
}
