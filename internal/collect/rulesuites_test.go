package collect

import (
	"encoding/json"
	"net/http"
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
	main := find(t, points, "gh_rule_suite", map[string]string{"result": "bypass", "ref_type": "branch", "actor": "octocat"})
	if want := time.Date(2026, 8, 30, 16, 0, 24, 0, time.UTC); !main.Time.Equal(want) {
		t.Errorf("newest bypass is dated %s, want %s", main.Time, want)
	}
	if got := fieldInt(t, main, "suite_id"); got != 5462078537 {
		t.Errorf("suite_id = %d", got)
	}
	if main.Fields["ref"] != "refs/heads/main" || main.Fields["after_sha"] != "2bde80c2774c2db77282cd3b719b2852aa8f3093" {
		t.Errorf("fields = %v", main.Fields)
	}
	if got := main.Fields["rules"]; got != "pull_request,required_status_checks" {
		t.Errorf("rules = %v, want the two the push failed, in GitHub's order", got)
	}
	if got := main.Fields["url"]; got != "https://github.com/octocat/hello-world/commit/2bde80c2774c2db77282cd3b719b2852aa8f3093" {
		t.Errorf("a branch push links to %v, want the commit pushed", got)
	}

	// One push failing two rules of one ruleset is two rows, told apart by
	// the rule, with GitHub's reason as a value.
	pr := find(t, points, "gh_rule_failure", map[string]string{"source": "ruleset", "ruleset": "protect main", "rule_type": "pull_request", "result": "bypass"})
	checks := find(t, points, "gh_rule_failure", map[string]string{"source": "ruleset", "ruleset": "protect main", "rule_type": "required_status_checks"})
	if !pr.Time.Equal(checks.Time) || !pr.Time.Equal(main.Time) {
		t.Errorf("the two rules of one push are at %s and %s, want both at the push, %s", pr.Time, checks.Time, main.Time)
	}
	if got := checks.Fields["reason"]; got != `Required status check "CI" is expected.` {
		t.Errorf("reason = %v", got)
	}
	if got := fieldInt(t, checks, "ruleset_id"); got != 21 {
		t.Errorf("ruleset_id = %d", got)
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
	if classic.Tags["ruleset"] != noneTag || classic.Tags["rule_type"] != "pull_request" {
		t.Errorf("classic protection row tags = %v", classic.Tags)
	}
	if hasField(classic, "ruleset_id") {
		t.Errorf("classic protection has no ruleset, and the row carries ruleset_id %v", classic.Fields["ruleset_id"])
	}

	// A tag's after_sha is the tag object, which no commit page shows.
	tag := find(t, points, "gh_rule_suite", map[string]string{"ref_type": "tag"})
	if got := tag.Fields["url"]; got != "https://github.com/octocat/hello-world/tree/v3.8.0" {
		t.Errorf("a tag push links to %v, want the tag's tree", got)
	}
	creation := find(t, points, "gh_rule_failure", map[string]string{"ref_type": "tag"})
	if creation.Tags["rule_type"] != "creation" || creation.Tags["ruleset"] != "tag policy" {
		t.Errorf("tag rule tags = %v", creation.Tags)
	}

	blocked := find(t, points, "gh_rule_failure", map[string]string{"result": "fail"})
	if blocked.Tags["actor"] != "hubot" || blocked.Tags["rule_type"] != "non_fast_forward" {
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

// TestRuleSuitesOfOneSecondAreOneRow is the merge a batch owes: GitHub writes
// a suite per commit, so a push of two commits past a rule is two suites with
// one identity, and a batch must carry that row once, counted twice.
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

// TestRuleSuitesADetailThatFailsLosesOnlyItsRules: a detail aged out between
// the list and the read is nothing, and one that fails is a failure, but in
// both the suites already listed keep their rows.
func TestRuleSuitesADetailThatFailsLosesOnlyItsRules(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	ruleSuiteRoutes(f)
	f.status(ruleSuitesPath+"/5462078537", http.StatusNotFound, "Not Found")
	f.status(ruleSuitesPath+"/5292579994", http.StatusUnprocessableEntity, "Unprocessable")

	points, err := RuleSuites{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Error("a detail answered 422 is a failure, and the pass reported none")
	}
	if got := len(only(t, points, "gh_rule_suite")); got != 4 {
		t.Errorf("got %d suites, want all four whatever their details answered", got)
	}
	if got := len(only(t, points, "gh_rule_failure")); got != 2 {
		t.Errorf("got %d failed rules, want the two of the suites whose detail answered", got)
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
	f.handle(ruleSuitesPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("rule_suite_result") != "bypass" || q.Get("page") != "1" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		rows := make([]map[string]any, 100)
		for i := range rows {
			rows[i] = map[string]any{
				"id": 1000 + i, "actor_name": "octocat", "ref": "refs/heads/main",
				"pushed_at": time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute),
				"result":    "bypass",
			}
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
