package collect

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

const (
	actionsPoliciesPath = "/repos/octocat/hello-world/actions/policies"
	actionsPolicyPath   = actionsPoliciesPath + "/27121"
)

func actionsPolicyRoutes(f *fixtureServer) {
	f.file(actionsPoliciesPath, "actions_policies.json")
	f.file(actionsPolicyPath, "actions_policy_27121.json")
}

// TestAnActionsPolicyIsARulesetOfTargetActions is the shape of the rows: the
// policy is a gh_ruleset at the day's instant with the tag keys the GraphQL
// rulesets carry, and its rule a gh_ruleset_rule naming the workflows and the
// events it allows.
func TestAnActionsPolicyIsARulesetOfTargetActions(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	actionsPolicyRoutes(f)

	points, err := ActionsRules{Refusals: &Refusals{}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_ruleset", "gh_ruleset_rule")
	const name = "Allow pull_request_target for labeler and auto-assign"
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)

	rs := find(t, points, "gh_ruleset", map[string]string{
		"ruleset": name, "target": "actions", "enforcement": "active", "full_name": "octocat/hello-world",
	})
	if !rs.Time.Equal(day) {
		t.Errorf("the policy is dated %s, want the day's snapshot at %s", rs.Time, day)
	}
	if want := []string{"enforcement", "full_name", "owner", "repo", "ruleset", "target"}; !slices.Equal(policyTagKeys(rs), want) {
		t.Errorf("tag keys %v, want the GraphQL rulesets' %v", policyTagKeys(rs), want)
	}
	if rs.Fields["active"] != true || fieldInt(t, rs, "rulesets") != 1 {
		t.Errorf("fields = %v", rs.Fields)
	}
	// Saved on 8 August at 15:45 UTC, read on 8 September at 15:04.
	if got := fieldInt(t, rs, "days_since_change"); got != 30 {
		t.Errorf("days_since_change = %d, want 30", got)
	}
	if got := rs.Fields["source_type"]; got != "Repository" {
		t.Errorf("source_type = %v, want Repository", got)
	}
	if got := rs.Fields["url"]; got != "https://github.com/octocat/hello-world/settings/actions/rules/27121" {
		t.Errorf("url = %v, want the policy's own settings page, which GitHub's _links.html names", got)
	}

	rule := find(t, points, "gh_ruleset_rule", map[string]string{"ruleset": name, "rule": "restrict_action_events"})
	if !rule.Time.Equal(day) {
		t.Errorf("the rule is dated %s, want %s", rule.Time, day)
	}
	if want := []string{"full_name", "owner", "repo", "rule", "ruleset"}; !slices.Equal(policyTagKeys(rule), want) {
		t.Errorf("tag keys %v, want the GraphQL rules' %v", policyTagKeys(rule), want)
	}
	want := map[string]any{
		"allowed_events":   "pull_request_target workflow_dispatch issues",
		"workflow_include": ".github/workflows/labeler.yml .github/workflows/auto-assign.yml",
		"workflow_exclude": "",
	}
	for k, v := range want {
		if rule.Fields[k] != v {
			t.Errorf("%s = %q, want %q", k, rule.Fields[k], v)
		}
	}
	// A policy has no bypass actors in GitHub's answer, and a zero would
	// claim one was read.
	for _, k := range []string{"bypass_actors", "bypass_always", "bypass_sampled"} {
		if _, ok := rule.Fields[k]; ok {
			t.Errorf("the policy's rule carries %s", k)
		}
	}
	if got := len(points); got != 2 {
		t.Errorf("got %d points, want the policy and its one rule", got)
	}
}

// TestARepositoryThatRefusesItsPoliciesIsAskedOnceADay: a token without
// admin on the repository is answered 404, which writes nothing, fails
// nothing and is remembered, so the next pass that day asks nothing.
func TestARepositoryThatRefusesItsPoliciesIsAskedOnceADay(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.status(actionsPoliciesPath, http.StatusNotFound, "Not Found")
	refusals := &Refusals{}
	ar := ActionsRules{Refusals: refusals}

	for range 2 {
		points, err := ar.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil || len(points) != 0 {
			t.Fatalf("points %v, err %v: want nothing and no failure", points, err)
		}
	}
	if got := len(f.calls(actionsPoliciesPath)); got != 1 {
		t.Errorf("the refused list was asked %d times, want once", got)
	}
	if got := refusals.Standing(); len(got) != 1 {
		t.Errorf("standing refusals = %v, want the list's", got)
	}
}

// TestAPolicyWhoseRulesAreGoneKeepsItsRuleset: the list names the policy,
// so a 404 on its detail, a policy deleted between the two reads, still
// writes its ruleset row, writes no rule and is no failure. Any other answer
// is a failure, handed up beside the same ruleset row.
func TestAPolicyWhoseRulesAreGoneKeepsItsRuleset(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code int
		fail bool
	}{{http.StatusNotFound, false}, {http.StatusUnprocessableEntity, true}} {
		f := newFixtureServer(t)
		f.file(actionsPoliciesPath, "actions_policies.json")
		f.status(actionsPolicyPath, tc.code, "gone")

		points, err := ActionsRules{Refusals: &Refusals{}}.Collect(ctx(t), f.Client, testRepo, testNow)
		if tc.fail != (err != nil) {
			t.Errorf("%d: err = %v, want a failure %v", tc.code, err, tc.fail)
		}
		if tc.fail && !strings.Contains(err.Error(), "actions policy 27121") {
			t.Errorf("%d: err = %v, want the policy named", tc.code, err)
		}
		wantMeasurements(t, points, "gh_ruleset")
		find(t, points, "gh_ruleset", map[string]string{"target": "actions"})
	}
}

// policyTagKeys is a row's tag keys, sorted, which is what makes two rows
// one shape.
func policyTagKeys(p sink.Point) []string {
	return slices.Sorted(maps.Keys(p.Tags))
}

// TestEveryPageOfPoliciesIsRead: the list pages by number, a hundred at a
// time, and a repository with more than a hundred policies has every one of
// them written, the second page asked by number.
func TestEveryPageOfPoliciesIsRead(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	page := func(from, to, total int) []byte {
		var listed struct {
			TotalCount int              `json:"total_count"`
			Policies   []map[string]any `json:"policies"`
		}
		listed.TotalCount = total
		for id := from; id <= to; id++ {
			listed.Policies = append(listed.Policies, map[string]any{
				"id": id, "name": "policy " + strconv.Itoa(id), "enforcement": "evaluate",
				"source_type": "Organization", "updated_at": "2026-08-08T00:00:00Z",
			})
		}
		// Called from the server's goroutine, where only Error may report.
		b, err := json.Marshal(listed)
		if err != nil {
			t.Error(err)
		}
		return b
	}
	f.handle(actionsPoliciesPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write(page(101, 101, 101))
			return
		}
		_, _ = w.Write(page(1, 100, 101))
	})

	points, err := ActionsRules{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(only(t, points, "gh_ruleset")); got != 101 {
		t.Errorf("got %d policies, want the 101 of both pages", got)
	}
	last := find(t, points, "gh_ruleset", map[string]string{"ruleset": "policy 101"})
	if last.Tags["enforcement"] != "evaluate" || last.Fields["active"] != false || last.Fields["source_type"] != "Organization" {
		t.Errorf("the second page's policy is %v %v", last.Tags, last.Fields)
	}
	if got := len(f.calls(actionsPoliciesPath)); got != 2 {
		t.Errorf("the list was asked %d times, want its two pages", got)
	}
}

// TestARuleOfActorsCountsThem: restrict_actions_actors names an id per
// person or app that may start a workflow, so the row counts them, and names
// no events, which only restrict_action_events does.
func TestARuleOfActorsCountsThem(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file(actionsPoliciesPath, "actions_policies.json")
	f.handle(actionsPolicyPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":27121,"rules":[` +
			`{"type":"restrict_actions_actors","parameters":{"allowed_actors":[{"id":1,"type":"User"},{"id":2,"type":"App"}]}},` +
			`{"type":"require_lockfile"}]}`))
	})

	points, err := ActionsRules{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	actors := find(t, points, "gh_ruleset_rule", map[string]string{"rule": "restrict_actions_actors"})
	if got := fieldInt(t, actors, "allowed_actors"); got != 2 {
		t.Errorf("allowed_actors = %d, want 2", got)
	}
	lockfile := find(t, points, "gh_ruleset_rule", map[string]string{"rule": "require_lockfile"})
	for _, p := range []sink.Point{actors, lockfile} {
		if _, ok := p.Fields["allowed_events"]; ok {
			t.Errorf("%s carries allowed_events", p.Tags["rule"])
		}
	}
	if _, ok := lockfile.Fields["allowed_actors"]; ok {
		t.Error("require_lockfile carries allowed_actors")
	}
	// No conditions in the answer: the patterns are empty, not missing,
	// as a ruleset's refs are.
	if lockfile.Fields["workflow_include"] != "" {
		t.Errorf("workflow_include = %q", lockfile.Fields["workflow_include"])
	}
}
