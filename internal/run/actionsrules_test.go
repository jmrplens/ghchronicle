package run

import (
	"net/http"
	"testing"
)

// TestAFailedPolicyReadKeepsTheRulesetsFamilysOtherRows: the rulesets family
// reads three things a repository, the rulesets' changelog, the rule suites
// and the Actions policies, and one of them failing keeps the rows of the
// other two while the family is still left unmarked, so it is asked again.
func TestAFailedPolicyReadKeepsTheRulesetsFamilysOtherRows(t *testing.T) {
	t.Parallel()
	store := &kept{}
	r, fake, log := fakeRunner(t, store)
	r.Cfg.Every = everyOnly("rulesets")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	fake.Fail("/repos/octocat/hello-world/actions/policies", http.StatusInternalServerError)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	if n := store.measured("gh_ruleset_version"); n == 0 {
		t.Errorf("no changelog row reached the sink:\n%s", log)
	}
	if n := store.measured("gh_rule_suite"); n == 0 {
		t.Errorf("no rule suite reached the sink:\n%s", log)
	}
	if n := store.measured("gh_ruleset"); n != 0 {
		t.Errorf("%d policy rows from a list that failed", n)
	}
	if _, marked := r.State.LastRun["rulesets"]; marked {
		t.Errorf("a family whose policy read failed was marked as run:\n%s", log)
	}
}

// TestTheRulesetsFamilyWritesTheActionsPolicies is the other side: answered,
// the same pass writes the policy as a ruleset of target actions and its rule.
func TestTheRulesetsFamilyWritesTheActionsPolicies(t *testing.T) {
	t.Parallel()
	store := &kept{}
	r, _, log := fakeRunner(t, store)
	r.Cfg.Every = everyOnly("rulesets")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	rows := store.rows("gh_ruleset")
	if len(rows) != 1 || rows[0].Tags["target"] != "actions" {
		t.Fatalf("gh_ruleset rows = %v, want the one Actions policy", rows)
	}
	if n := store.measured("gh_ruleset_rule"); n != 1 {
		t.Errorf("%d rule rows, want the policy's one", n)
	}
	if _, marked := r.State.LastRun["rulesets"]; !marked {
		t.Errorf("the family was not marked:\n%s", log)
	}
}
