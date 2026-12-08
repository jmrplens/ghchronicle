package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTheRowsThatNameAnotherRepositoryCarryItsID sweeps the fake GitHub into
// the file sink and reads the five account-wide measurements that name
// repositories the account may not own: each row carries the repository's id
// as an integer field, every row of one name carries one id, and the
// account's own repository carries the id its listing gives, which is what
// the per-repository discussion walk and the account-wide one must agree on
// for the comment both write.
func TestTheRowsThatNameAnotherRepositoryCarryItsID(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "points.lp")
	cfg := writeSinkConfig(t, dir, gh.URL(), "  file:\n    path: "+out+"\n    format: influx")
	sweepOnce(t, cfg)
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	points := parseLineProtocol(t, string(raw))

	idOf := map[string]int64{}
	for _, m := range []string{
		"gh_star_given", "gh_external_contribution", "gh_upstream_repo",
		"gh_discussion_comment", "gh_notification",
	} {
		rows := 0
		for _, p := range points {
			if p.Measurement != m {
				continue
			}
			rows++
			name := p.Tags["full_name"]
			id, isInt := p.Fields["repo_id"].(int64)
			if !isInt || id <= 0 {
				t.Errorf("%s of %s: repo_id = %#v, want a positive integer", m, name, p.Fields["repo_id"])
				continue
			}
			if _, isTag := p.Tags["repo_id"]; isTag {
				t.Errorf("%s: repo_id is a tag", m)
			}
			if seen, ok := idOf[name]; ok && seen != id {
				t.Errorf("%s names %s with id %d, another row with %d", m, name, id, seen)
			}
			idOf[name] = id
		}
		if rows == 0 {
			t.Errorf("the sweep wrote no %s, so its repo_id went unread", m)
		}
	}
	if got := idOf["octocat/hello-world"]; got != 1296269 {
		t.Errorf("octocat/hello-world carries repo_id %d, want the listing's 1296269", got)
	}
}
