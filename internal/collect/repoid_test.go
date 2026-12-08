package collect

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// fixtureRepoIDs is the id each fixture answers for each repository: GitHub's
// own for the real ones, made up for the two the fixtures invent.
var fixtureRepoIDs = map[string]int64{
	"influxdata/influxdb":     13124802,
	"sindresorhus/awesome":    21737465,
	"golang/go":               23096959,
	"someone/else":            4000001,
	"another/project":         4000002,
	"ThrowTheSwitch/Ceedling": 3276877,
	"octocat/hello-world":     1296269,
	"fosrl/pangolin":          863835427,
}

// TestEveryRowNamingAnotherRepositoryCarriesItsID reads the five account-wide
// measurements that name somebody else's repository, from every collector that
// writes them. The full name on such a row is the one the repository had when
// the row was read, and GitHub lets anyone rename or transfer a repository at
// any time: MadsLorentzen/ai-job-search, starred, is now
// ai-job-search-dev/ai-job-search, and production held that one star under
// both names on 2026-12-08. repo_id is what lets a store say the two are one.
func TestEveryRowNamingAnotherRepositoryCarriesItsID(t *testing.T) {
	t.Parallel()
	points, err := Outbound{Login: "octocat"}.Collect(ctx(t), outboundFixture(t, nil, nil).Client, testNow)
	if err != nil {
		t.Fatal(err)
	}

	inbox := newFixtureServer(t)
	inbox.file("/notifications", "notifications.json")
	threads, err := (&Notifications{All: true}).Collect(ctx(t), inbox.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	points = append(points, threads...)

	forum := newFixtureServer(t)
	forum.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		// Asked of the repository, not taken from the listing: see
		// Discussions.Collect.
		wantSelected(t, query, "databaseId\n    discussions(")
		forum.write(w, "graphql_discussions_answered.json")
	})
	own, err := Discussions{Login: "octocat"}.Collect(ctx(t), forum.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	points = append(points, own...)

	for _, m := range []string{
		"gh_star_given", "gh_external_contribution", "gh_upstream_repo",
		"gh_discussion_comment", "gh_notification",
	} {
		for _, p := range only(t, points, m) {
			checkRepoID(t, p)
		}
	}
	// Both families that write gh_discussion_comment are read: only fails on
	// a walk that wrote none.
	only(t, own, "gh_discussion_comment")
}

// checkRepoID holds one row to the id its fixture answered, as an int64: the
// two walks that write gh_discussion_comment must agree on the type as well,
// or a store that typed the column on the first refuses the second.
func checkRepoID(t *testing.T, p sink.Point) {
	t.Helper()
	want, known := fixtureRepoIDs[p.Tags["full_name"]]
	if !known {
		t.Fatalf("%s names %s, which the fixtures give no id", p.Measurement, p.Tags["full_name"])
	}
	got, isInt64 := p.Fields["repo_id"].(int64)
	if !isInt64 || got != want {
		t.Errorf("%s of %s: repo_id = %#v, want int64 %d", p.Measurement, p.Tags["full_name"], p.Fields["repo_id"], want)
	}
	if _, isTag := p.Tags["repo_id"]; isTag {
		t.Errorf("%s: repo_id is a tag; a tag added to a stored measurement changes every row's identity", p.Measurement)
	}
}

// TestARepositoryIDGitHubDidNotAnswerIsLeftOut: a zero is not an id, and
// written as one it would join every row that lacks one into one repository.
// The per-repository walk falls back on the id the listing gave.
func TestARepositoryIDGitHubDidNotAnswerIsLeftOut(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_, _ = w.Write([]byte(strings.Replace(string(fixture(t, "graphql_discussions_answered.json")),
			`"databaseId": 1296269,`, "", 1)))
	})
	unknown, err := Discussions{Login: "octocat"}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, unknown, "gh_discussion_comment") {
		if hasField(p, "repo_id") {
			t.Errorf("comment %s: repo_id = %v with no id answered", p.Tags["comment"], p.Fields["repo_id"])
		}
	}

	listed := testRepo
	listed.ID = 1296269
	known, err := Discussions{Login: "octocat"}.Collect(ctx(t), f.Client, listed, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, known, "gh_discussion_comment") {
		if got, _ := p.Fields["repo_id"].(int64); got != listed.ID {
			t.Errorf("comment %s: repo_id = %v, want the listing's %d", p.Tags["comment"], p.Fields["repo_id"], listed.ID)
		}
	}

	// An inbox thread whose repository came without an id.
	inbox := newFixtureServer(t)
	inbox.handle("/notifications", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.ReplaceAll(string(fixture(t, "notifications.json")), `"id": 1296269, `, "")))
	})
	threads, err := (&Notifications{All: true}).Collect(ctx(t), inbox.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, threads, "gh_notification") {
		if hasField(p, "repo_id") {
			t.Errorf("thread at %s: repo_id = %v with no id answered", p.Time, p.Fields["repo_id"])
		}
	}
}
