package fakegh

import (
	"path/filepath"
	"testing"
)

// EveryMeasurement is the overlays under which one sweep of the fake writes
// every measurement a collector writes, for the one reader that needs all of
// them: internal/migrate's identity.json, which is what a renamed
// repository's rows are looked for in and what the registry's gate compares
// every tag set with.
//
// The base fixtures leave four of them unwritten on purpose. An account with
// no repository created in the window, no archived repository, no issue
// transition and no key is the ordinary account, and the suites that assert
// on the stores hold the dashboards to it (Unanswered says why for the last
// two). Commit days by repository were a fifth until 2.12.0, when the base
// fixture gained them so that the containerised suite runs "Commits the
// profile hides" over a private and a public repository; what is added here
// for them is a page past the first. Up to 2.11.0 identity.json was
// made from that account alone, so it lacked gh_repo_created,
// gh_contribution_day_repo, gh_repo_archived and gh_issue_event, and a rename
// was never looked for in them: production kept nine rows of
// jmrplens/cxxward under jmrplens/safekeel after -migrate -yes reported the
// rename removed.
//
// Each part is the base fixture with what the account lacks added to it, so
// it cannot fall out of step with the fixture the other suites read.
func EveryMeasurement(tb testing.TB, fixtures string) []string {
	tb.Helper()
	dir := tb.TempDir()

	var account map[string]any
	readJSON(tb, filepath.Join(fixtures, "graphql_account.json"), &account)
	user := dig(tb, account, "data", "user")
	// A repository created in the window, which is gh_repo_created.
	user["created"] = map[string]any{"repositoryContributions": map[string]any{
		"totalCount": 1,
		"nodes": []any{map[string]any{
			"occurredAt": "@DAYS_AGO_40@T09:12:00Z",
			"repository": map[string]any{"nameWithOwner": Login + "/hello-world", "isFork": false, "isPrivate": false},
		}},
	}}
	// The days of the commits by repository, which is
	// gh_contribution_day_repo: the first repository has more days than its
	// first page, which graphql_commit_pages.json answers, so the walk that
	// pages them writes as well.
	byRepo, _ := dig(tb, user, "commitDays")["commitContributionsByRepository"].([]any)
	if len(byRepo) == 0 {
		tb.Fatal("graphql_account.json carries no commitContributionsByRepository to give days to")
	}
	first, _ := byRepo[0].(map[string]any)
	contributions, _ := first["contributions"].(map[string]any)
	if contributions == nil {
		tb.Fatal("graphql_account.json's first commitContributionsByRepository has no contributions")
	}
	contributions["nodes"] = []any{map[string]any{"occurredAt": "@DAYS_AGO_2@T07:00:00Z", "commitCount": 3}}
	contributions["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "MQ"}
	writeJSON(tb, filepath.Join(dir, "graphql_account.json"), account)

	// A repository created in a past year, which the history family writes
	// to gh_repo_created too, in the shape the account writes it.
	var history map[string]any
	readJSON(tb, filepath.Join(fixtures, "graphql_history.json"), &history)
	dig(tb, history, "data", "user", "contributionsCollection")["repositoryContributions"] = map[string]any{
		"totalCount": 1,
		"pageInfo":   map[string]any{"hasNextPage": false, "endCursor": "MQ"},
		"nodes": []any{map[string]any{
			"occurredAt": "2024-04-02T10:20:00Z",
			"repository": map[string]any{"nameWithOwner": Login + "/hello-world", "isFork": false, "isPrivate": false},
		}},
	}
	// A repository's commit days in a past year, which the history family
	// writes to gh_contribution_day_repo, in the shape the account writes it.
	dig(tb, history, "data", "user", "contributionsCollection")["commitContributionsByRepository"] = []any{
		map[string]any{
			"repository": map[string]any{"nameWithOwner": Login + "/hello-world", "isPrivate": false},
			"contributions": map[string]any{
				"totalCount": 1,
				"pageInfo":   map[string]any{"hasNextPage": false, "endCursor": nil},
				"nodes":      []any{map[string]any{"occurredAt": "2024-04-02T07:00:00Z", "commitCount": 2}},
			},
		},
	}
	writeJSON(tb, filepath.Join(dir, "graphql_history.json"), history)

	// A labeled issue, which is gh_issue_event: the timeline query is
	// answered with the pulls fixture, whose issues carry no timeline.
	var pulls map[string]any
	readJSON(tb, filepath.Join(fixtures, pullsFixture), &pulls)
	issues, _ := dig(tb, pulls, "data", "repository", "issues")["nodes"].([]any)
	if len(issues) == 0 {
		tb.Fatalf("%s carries no issue to give a timeline to", pullsFixture)
	}
	issue, _ := issues[0].(map[string]any)
	issue["updatedAt"] = "@DAYS_AGO_1@T10:00:00Z"
	issue["timelineItems"] = map[string]any{
		"pageInfo": map[string]any{"hasNextPage": false},
		"nodes": []any{map[string]any{
			"__typename": "LabeledEvent", "id": "LE_kwDOe2e00001", "createdAt": "@DAYS_AGO_1@T09:30:00Z",
			"actor": map[string]any{"login": Login, "__typename": "User", "databaseId": AccountID},
			"label": map[string]any{"name": "bug"},
		}},
	}
	writeJSON(tb, filepath.Join(dir, pullsFixture), pulls)

	// The account's keys, which is gh_key; see overlaid.
	writeJSON(tb, filepath.Join(dir, overlaid["/user/keys"]), []any{map[string]any{
		"id": 1, "title": "laptop", "created_at": "@DAYS_AGO_200@T10:00:00Z",
		"last_used": "@DAYS_AGO_3@T08:00:00Z", "verified": true, "read_only": false,
	}})
	writeJSON(tb, filepath.Join(dir, overlaid["/user/ssh_signing_keys"]), []any{map[string]any{
		"id": 2, "title": "laptop", "created_at": "@DAYS_AGO_200@T10:00:00Z",
		"key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFAKEFAKEFAKE",
	}})
	writeJSON(tb, filepath.Join(dir, overlaid["/user/gpg_keys"]), []any{map[string]any{
		"key_id": "FCF653391E2C91FC", "created_at": "@DAYS_AGO_200@T16:02:14Z", "expires_at": nil,
		"revoked": false, "can_sign": true, "emails": []any{map[string]any{"email": "octocat@example.com", "verified": true}},
	}})

	// An archived repository the filter sets aside, which is
	// gh_repo_archived.
	return []string{ArchivedOverlay(tb, fixtures, 3), dir}
}

// overlaid is the paths answered only when an overlay carries their fixture:
// without one, a 404, as GitHub answers an account with nothing there, so no
// base suite comes to depend on them.
var overlaid = map[string]string{
	"/user/keys":             "user_keys.json",
	"/user/gpg_keys":         "user_gpg_keys.json",
	"/user/ssh_signing_keys": "user_ssh_signing_keys.json",
}

// dig is the object at a path of keys in a decoded fixture.
func dig(tb testing.TB, doc map[string]any, keys ...string) map[string]any {
	tb.Helper()
	at := doc
	for _, k := range keys {
		next, ok := at[k].(map[string]any)
		if !ok {
			tb.Fatalf("the fixture has no object at %v", keys)
		}
		at = next
	}
	return at
}
