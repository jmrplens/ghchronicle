package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// TestARenamedRepositoryIsNotReadWholeAgain runs the binary twice with -once,
// the fake renaming the account's repository in between, as jmrplens/cxxward
// became jmrplens/safekeel on 2026-12-06. Up to 2.10.0 every mark was kept
// by name, so the second run read the repository as a new one: the stargazer
// list walked whole through REST, the month of commits read and every commit
// of it written again under the new name. The listing's id says it is the
// same repository, and its marks follow it.
func TestARenamedRepositoryIsNotReadWholeAgain(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	// Cadences under the loop's half tick of slack, so the second process
	// finds every family due again.
	cfg := writeConfigWithCadence(t, dir, gh.URL(), "e2e-token", login, "1s", "")
	points := filepath.Join(dir, "points.jsonl")

	sweepOnce(t, cfg)
	firstAsked := len(gh.Requests())
	firstWrote := len(readPoints(t, points))
	if !askedREST(gh.Requests(), "/repos/octocat/hello-world/stargazers") {
		t.Fatal("the first run did not walk the stargazer list, so this proves nothing about the second")
	}

	gh.Rename("hello-there")
	out := sweepOnce(t, cfg)
	second := gh.Requests()[firstAsked:]
	wrote := readPoints(t, points)[firstWrote:]

	if !strings.Contains(out, "repository renamed") || !strings.Contains(out, "to=octocat/hello-there") {
		t.Errorf("the second run did not say it found the rename:\n%s", out)
	}
	if askedREST(second, "/repos/octocat/hello-there/stargazers") {
		t.Error("the second run walked the stargazer list again under the new name")
	}
	for _, req := range second {
		if strings.Contains(req.GraphQL, "history(") {
			t.Errorf("the second run read the commit history again under the new name: %.120s", req.GraphQL)
		}
		if strings.HasPrefix(req.Path, "/repos/octocat/hello-world") {
			t.Errorf("the second run asked the old name: %s %s", req.Method, req.Path)
		}
	}
	under := 0
	for _, p := range wrote {
		if p.Measurement == "gh_commit" {
			t.Errorf("the second run wrote a commit the first had delivered: %v", p.Tags)
		}
		if p.Tags["repo"] == "hello-there" {
			under++
		}
	}
	if under == 0 {
		t.Error("the second run wrote nothing under the new name, so it did not collect the repository at all")
	}
	assertTheMarksFollowedTheID(t, filepath.Join(dir, "state.json"))
}

// askedREST reports whether a GET of path was made.
func askedREST(requests []fakegh.Request, path string) bool {
	for _, r := range requests {
		if r.Method == http.MethodGet && r.Path == path {
			return true
		}
	}
	return false
}

// assertTheMarksFollowedTheID reads the state file the second run left: the
// id names the new name, the rename is recorded once, and every mark kept by
// name is under the new name and none under the old.
func assertTheMarksFollowedTheID(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		RepoIDs map[string]string `json:"repo_ids"`
		Renames []struct {
			RepoID int64  `json:"repo_id"`
			From   string `json:"from"`
			To     string `json:"to"`
			By     string `json:"by"`
		} `json:"renames"`
		FirstSaw    map[string]any `json:"first_saw"`
		HistoryRead map[string]any `json:"history_read"`
		CommitHead  map[string]any `json:"commit_head"`
		LastFull    map[string]any `json:"last_full"`
	}
	if err = json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	if got := state.RepoIDs[strconv.Itoa(fakegh.RepoID)]; got != "octocat/hello-there" {
		t.Errorf("repo_ids names the repository %q", got)
	}
	if len(state.Renames) != 1 || state.Renames[0].RepoID != fakegh.RepoID || state.Renames[0].By != "listing" ||
		state.Renames[0].From != "octocat/hello-world" || state.Renames[0].To != "octocat/hello-there" {
		t.Errorf("renames = %+v, want the one the listing found", state.Renames)
	}
	for field, m := range map[string]map[string]any{
		"first_saw": state.FirstSaw, "history_read": state.HistoryRead, "commit_head": state.CommitHead,
	} {
		if _, carried := m["octocat/hello-there"]; !carried {
			t.Errorf("%s holds nothing under the new name: %v", field, m)
		}
		if _, left := m["octocat/hello-world"]; left {
			t.Errorf("%s still holds the old name", field)
		}
	}
	if _, left := state.LastFull["issues/octocat/hello-world"]; left {
		t.Error("last_full still holds the old name's day")
	}
}
