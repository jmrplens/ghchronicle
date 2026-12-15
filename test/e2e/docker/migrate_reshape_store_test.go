//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// What a reshape does to the real stores, at the level of teardown: each
// Reshaper rewrites gh_commit with author and branch as fields, one commit
// stored under two authors folded into the row of the author that sorts
// last, keeps a copy, and leaves every other table and the same table in a
// second namespace as they were. A second reshape finds nothing. And the
// fold's Go and SQL are held to agree against this PostgreSQL, whose default
// collation is not "C".

const (
	reshapeNamespace = "migrate16reshape"
	reshapeOther     = "migrate16reshapeother"
)

// reshapable is one commit stored twice, under two authors, as a matched
// account changed after it was first read; one stored once; and a row of
// another measurement.
func reshapable(now time.Time) []sink.Point {
	at := now.Add(-48 * time.Hour).Truncate(time.Second)
	commit := func(when time.Time, sha, author, branch string, additions int64) sink.Point {
		return sink.Point{
			Measurement: "gh_commit", Time: when,
			Tags: map[string]string{
				"owner": "o", "repo": "r", "full_name": "o/r", "sha": sha, "author": author, "branch": branch,
			},
			Fields: map[string]any{"additions": additions},
		}
	}
	return []sink.Point{
		commit(at, "3fa2", "bfs2021", "main", 1), commit(at, "3fa2", "zgy", "main", 2),
		commit(at.Add(time.Hour), "9c1d", "Jose Manuel", "master", 3),
		{Measurement: "gh_repo", Time: at, Tags: map[string]string{"full_name": "o/r"}, Fields: map[string]any{"stars": int64(3)}},
	}
}

// reshapedHeld is what each store of a namespace holds of gh_commit and
// gh_repo, one string so a before and an after compare in one go.
func reshapedHeld(ctx context.Context, t *testing.T, s *Stack, ns string) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "influxdb commits=%d repos=%d ", asideInfluxCount(ctx, t, s, ns, "gh_commit"),
		asideInfluxCount(ctx, t, s, ns, "gh_repo"))
	fmt.Fprintf(&b, "postgres %v ", asidePsql(ctx, t, s, "SELECT count(*) FROM "+ns+".gh_commit"))
	fmt.Fprintf(&b, "elasticsearch commits=%d repos=%d", asideESCount(ctx, t, s, ns+"-gh_commit", ""),
		asideESCount(ctx, t, s, ns+"-gh_repo", ""))
	return b.String()
}

func TestTheReshaperRewritesEveryRowInItsNewShape(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	points := reshapable(time.Now().UTC())
	seedRuns(ctx, t, s, reshapeNamespace, points)
	seedRuns(ctx, t, s, reshapeOther, points)
	cfg := instantsConfig(t, s, reshapeNamespace, filepath.Join(t.TempDir(), "state.json"))
	other := reshapedHeld(ctx, t, s, reshapeOther)
	spec := teardown.ReshapeSpec{
		Measurement: "gh_commit", OldTags: []string{"author", "branch"},
		Carry: map[string]string{"author": "commit_author", "branch": "default_branch"},
		Tags:  []string{"full_name", "owner", "repo", "sha"}, Spool: cfg.ReshapeFile("gh_commit"),
		Steps: []string{"2.12.0/gh_commit/test"},
	}
	at := time.Now().UTC()
	reshapers := teardown.Reshapers(teardown.Clearers(cfg))
	if len(reshapers) != 3 {
		t.Fatalf("the stores that reshape are %v", reshapers)
	}
	for name, r := range reshapers {
		aside, err := r.Reshape(ctx, spec, at)
		if err != nil || aside.Name == "" {
			t.Fatalf("%s: Reshape = %+v, %v", name, aside, err)
		}
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+reshapeNamespace+"-*/_refresh", "", "")
	if got, want := reshapedHeld(ctx, t, s, reshapeNamespace),
		"influxdb commits=2 repos=1 postgres [2] elasticsearch commits=2 repos=1"; got != want {
		t.Errorf("after the reshape the stores hold %s, want %s", got, want)
	}
	var influx []struct {
		Sha    string `json:"sha"`
		Author string `json:"commit_author"`
		Branch string `json:"default_branch"`
	}
	asideInfluxSQL(ctx, t, s, reshapeNamespace, `SELECT sha, commit_author, default_branch FROM "gh_commit" ORDER BY sha`,
		&influx)
	if fmt.Sprint(influx) != "[{3fa2 zgy main} {9c1d Jose Manuel master}]" {
		t.Errorf("InfluxDB holds %v", influx)
	}
	if got := asidePsql(ctx, t, s, "SELECT sha || '/' || commit_author FROM "+reshapeNamespace+
		".gh_commit WHERE sha = '3fa2'"); fmt.Sprint(got) != "[3fa2/zgy]" {
		t.Errorf("PostgreSQL holds %v", got)
	}
	if n := asideESCount(ctx, t, s, reshapeNamespace+"-gh_commit", "_exists_:author OR _exists_:branch"); n != 0 {
		t.Errorf("Elasticsearch holds %d documents with an old tag", n)
	}
	if got := reshapedHeld(ctx, t, s, reshapeOther); got != other {
		t.Errorf("the other namespace changed:\nbefore %s\nafter  %s", other, got)
	}
	for name, r := range reshapers {
		if aside, err := r.Reshape(ctx, spec, at.Add(time.Hour)); err != nil || aside.Name != "" {
			t.Errorf("%s: a second reshape = %+v, %v, want nothing to rewrite", name, aside, err)
		}
	}
}

// TestTheReshapeFoldAgreesAgainstTheSuitesPostgres runs the agreement of the
// fold in Go and in SQL, the PostgreSQL Reshaper, the SQL file's block and the
// block handed for the store behind Telegraf, against this suite's PostgreSQL,
// through the teardown package's own tests.
func TestTheReshapeFoldAgreesAgainstTheSuitesPostgres(t *testing.T) {
	s := Start(t)
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), goTool, "test", "-count=1", "-run",
		"TestTheReshapeFoldAgreesInGoAndSQL|TestAPostgreSQLReshapeIsOneTransactionAfterACopy|"+
			"TestTheReshapeBlockRunsWhereTheFileIsReplayed|TestTheTelegrafBlockFitsTheTableTelegrafMakes|"+
			"TestTheTelegrafBlockRefusesTagsKeptApart", "-v", "./internal/teardown")
	cmd.Dir = filepath.Join("..", "..", "..")
	cmd.Env = append(os.Environ(), "GHC_TEST_POSTGRES="+pgSinkDSN(s))
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "--- SKIP") || strings.Count(string(out), "--- PASS") != 5 {
		t.Errorf("the agreement against PostgreSQL: %v\n%s", err, out)
	}
}
