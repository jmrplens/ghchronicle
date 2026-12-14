package collect

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// privateFieldNames is every number GET /user gives only the account itself.
var privateFieldNames = []string{
	"private_repos", "owned_private_repos", "private_gists", "disk_usage_kb",
	"collaborators", "two_factor", "plan",
}

// accountWithUser runs the account family against a GET /user answered by
// user, nil for a refusal.
func accountWithUser(t *testing.T, user func(w http.ResponseWriter)) (sink.Point, *fixtureServer) {
	t.Helper()
	f := accountServer(t)
	if user != nil {
		f.handle("/user", func(w http.ResponseWriter, _ *http.Request) { user(w) })
	}
	points, err := Account{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return only(t, points, "gh_account")[0], f
}

// TestTheAccountsOwnTokenReadsItsPrivateNumbers: GET /user is the token's own
// account, and when that is the configured login it carries the follow count
// and the numbers GitHub gives nobody else, in the one request a pass the
// profile already cost.
func TestTheAccountsOwnTokenReadsItsPrivateNumbers(t *testing.T) {
	t.Parallel()
	acc, f := accountWithUser(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(strings.Replace(string(fixture(t, "user.json")), `"octocat"`, `"OctoCat"`, 1)))
	})
	for name, want := range map[string]any{
		"private_repos": 19, "owned_private_repos": 18, "private_gists": 1, "disk_usage_kb": 3741012,
		"collaborators": 1, "two_factor": true, "plan": "pro", "following": 9,
	} {
		if acc.Fields[name] != want {
			t.Errorf("%s = %v, want %v", name, acc.Fields[name], want)
		}
	}
	if n := len(f.calls("/users/octocat")); n != 0 {
		t.Errorf("asked GET /users/octocat %d times beside GET /user, which says it all", n)
	}
	for _, personal := range []string{"email", "name", "notification_email"} {
		if hasField(acc, personal) {
			t.Errorf("the row carries %s, a personal string", personal)
		}
	}
}

// TestAnotherAccountsTokenReadsNoPrivateNumbers: a token of another account
// is asked about the configured login as before, and writes none of them.
func TestAnotherAccountsTokenReadsNoPrivateNumbers(t *testing.T) {
	t.Parallel()
	for name, user := range map[string]func(w http.ResponseWriter){
		"another account": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(strings.Replace(string(fixture(t, "user.json")), `"octocat"`, `"someone"`, 1)))
		},
		"refused": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			acc, f := accountWithUser(t, user)
			for _, field := range privateFieldNames {
				if hasField(acc, field) {
					t.Errorf("%s = %v from a token that is not the account's", field, acc.Fields[field])
				}
			}
			if fieldInt(t, acc, "following") != 9 || len(f.calls("/users/octocat")) != 1 {
				t.Errorf("following = %v after %d profile requests, want the public profile's 9",
					acc.Fields["following"], len(f.calls("/users/octocat")))
			}
		})
	}
}

// TestAPrivateNumberNotServedIsLeftOut: which scopes serve the plan and
// two-factor is not measured, and a field GitHub did not send is absent from
// the row, never a 0 or a false that reads as an answer.
func TestAPrivateNumberNotServedIsLeftOut(t *testing.T) {
	t.Parallel()
	acc, _ := accountWithUser(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"login":"octocat","following":9,"total_private_repos":0,"disk_usage":12}`))
	})
	if hasField(acc, "plan") || hasField(acc, "two_factor") || hasField(acc, "private_gists") {
		t.Errorf("fields not served were written: %v", acc.Fields)
	}
	if acc.Fields["private_repos"] != 0 || acc.Fields["disk_usage_kb"] != 12 {
		t.Errorf("a 0 GitHub sent is a 0: %v", acc.Fields)
	}
}
