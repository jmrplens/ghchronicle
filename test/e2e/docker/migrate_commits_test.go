//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What 2.12.0's reshape of the commits does to the real stores, through the
// binary. Each store is given gh_commit the way 2.11.0 wrote it, author and
// branch among its tags: 3fa2df962b9d of jmrplens/gitlab-mcp-server stored
// twice, once as bfs2021 and once as zgy, as GitHub changed which account the
// commit's email belongs to, and a commit read on master. A sweep of this
// release before the migration writes the old shape into every store that
// holds it, so nothing is doubled while the operator waits; -migrate changes
// nothing; -migrate -yes leaves one row of each commit, carrying the author
// and the branch as the fields commit_author and default_branch, keeps a copy
// in each store that can keep one and writes the SQL file its block; and
// "Commits by author" reads one row for the commit in every store but
// Graphite, which keeps the old shape of every reshape.

const commitsNamespace = "migrate212commits"

const commitsReshaped = "2.12.0/gh_commit/author_branch"

// The commit stored twice, and the one read on master.
const (
	twiceSHA  = "3fa2df962b9d"
	masterSHA = "9c1d00000000"
)

// oldCommits is what 2.11.0 wrote of the three readings, in the account's own
// repository so the dashboards' repository picker holds it.
func oldCommits(now time.Time) []sink.Point {
	at := now.Add(-48 * time.Hour).Truncate(time.Second)
	commit := func(when time.Time, sha, author, branch string, fields map[string]any) sink.Point {
		all := map[string]any{
			"additions": int64(3), "deletions": int64(1), "churn": int64(4), "commits": int64(1),
			"signed": false, "oid": sha + "0000", "headline": "fix: " + sha, "gate": "SUCCESS",
			"url": "https://github.com/" + sqlStoresLogin + "/hello-world/commit/" + sha,
		}
		for k, v := range fields {
			all[k] = v
		}
		return sink.Point{
			Measurement: "gh_commit", Time: when,
			Tags: map[string]string{
				"owner": sqlStoresLogin, "repo": "hello-world", "full_name": sqlStoresLogin + "/hello-world",
				"sha": sha, "signature": "unsigned", "author": author, "branch": branch,
			},
			Fields: all,
		}
	}
	return []sink.Point{
		commit(at, twiceSHA, "bfs2021", "main", map[string]any{"pull_request": int64(1735)}),
		commit(at, twiceSHA, "zgy", "main", nil),
		commit(at.Add(time.Hour), masterSHA, "Jose Manuel Requena Plens", "master", nil),
	}
}

func TestTheCommitsAreReshapedInEveryStore(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	dir, err := sqlStoresWorkDir("migrate-commits")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	n := seedPanels(ctx, t, s, commitsNamespace, oldCommits(suiteNow()), dir)
	n.replay(ctx, t, n.sqlBefore(t))
	gh := newSQLStoresGitHub(t)
	cfg := n.configWith(t, dir, gh.URL(), "every:\n  default: 0\n  families:\n    commits: 1m\n")

	stdout, stderr, err := panelsExec(ctx, t, binary, cfg, "-once")
	if err != nil {
		t.Fatalf("-once: %v\n%s\n%s", err, stdout, stderr)
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+commitsNamespace+"-*/_refresh", "", "")
	commitsHeldInTheOldShape(ctx, t, n)

	before := n.holds(ctx, t)
	stdout, stderr, err = panelsExec(ctx, t, binary, cfg, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql"} {
		if !strings.Contains(stdout, "\n"+store+"  ") ||
			!strings.Contains(sectionOf(stdout, store), "  pending     "+commitsReshaped+"\n") {
			t.Errorf("the plan does not find the reshape pending in %s:\n%s", store, stdout)
		}
	}
	if !strings.Contains(sectionOf(stdout, "graphite"), "  note        "+commitsReshaped+"\n") {
		t.Errorf("the plan does not say Graphite keeps the old shape:\n%s", stdout)
	}
	if after := n.holds(ctx, t); after != before {
		t.Errorf("-migrate changed the stores:\nbefore %s\nafter  %s", before, after)
	}

	stdout, stderr, err = panelsExec(ctx, t, binary, cfg, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+commitsNamespace+"-*/_refresh", "", "")
	appended, ok := strings.CutPrefix(readOrEmpty(t, n.sql), n.sqlBefore(t))
	if !ok || !strings.Contains(appended, "DO $ghchronicle_reshape$") {
		t.Fatalf("the SQL file does not go on with the reshape's block:\n%.600s", appended)
	}
	n.replay(ctx, t, appended)
	commitsReshapedEverywhere(ctx, t, n)
	commitsRecorded(t, filepath.Join(dir, commitsNamespace+"-state.json"))
	commitsByAuthor(ctx, t, n)
}

// sectionOf is what the plan says of one store: its lines up to the next
// store's heading or the summary.
func sectionOf(plan, store string) string {
	_, rest, ok := strings.Cut(plan, "\n"+store+"  ")
	if !ok {
		return ""
	}
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		return rest[:end+1]
	}
	return rest
}

// commitsHeldInTheOldShape: the sweep, started against stores that hold the
// old shape, wrote every commit with author and branch back as tags beside
// their fields, so the commits it read again are no second row. PostgreSQL's
// table, keyed by both, took every insert.
func commitsHeldInTheOldShape(ctx context.Context, t *testing.T, n *panelsNS) {
	t.Helper()
	var influx []struct {
		All   int `json:"all_rows"`
		Old   int `json:"old_rows"`
		Swept int `json:"swept"`
	}
	asideInfluxSQL(ctx, t, n.s, n.name, `SELECT count(*) AS all_rows,`+
		` sum(CASE WHEN author <> '' AND branch <> '' THEN 1 ELSE 0 END) AS old_rows,`+
		` count(commit_author) AS swept FROM "gh_commit"`, &influx)
	if len(influx) != 1 || influx[0].All <= 3 || influx[0].Old != influx[0].All || influx[0].Swept != influx[0].All-3 {
		t.Errorf("InfluxDB holds %+v after the sweep, want every row in the old shape and the sweep's with "+
			"commit_author too", influx)
	}
	pg := strings.Fields(n.psql(ctx, t, `SELECT count(*), count(*) FILTER (WHERE author <> '' AND branch <> ''),`+
		` count(commit_author) FROM gh_commit`))
	if len(pg) != 1 || strings.Count(pg[0], "|") != 2 {
		t.Fatalf("PostgreSQL answers %v", pg)
	}
	if parts := strings.Split(pg[0], "|"); parts[0] != parts[1] || parts[0] == "3" ||
		atoi(t, parts[:1])-3 != atoi(t, parts[2:]) {
		t.Errorf("PostgreSQL holds %v after the sweep (rows, old shape, with commit_author), want every row "+
			"in the old shape and the sweep's beside the three seeded", pg)
	}
	index := n.name + "-gh_commit"
	if all, old := asideESCount(ctx, t, n.s, index, ""), asideESCount(ctx, t, n.s, index,
		"_exists_:author AND _exists_:branch"); all <= 3 || old != all {
		t.Errorf("Elasticsearch holds %d documents, %d in the old shape, after the sweep", all, old)
	}
}

// commitsReshapedEverywhere: InfluxDB, PostgreSQL, Elasticsearch and the SQL
// file replayed hold one row of the commit stored twice, the author that
// sorts last, and the commit read on master with its branch as a field; no
// row carries author or branch, and every row carries both fields.
func commitsReshapedEverywhere(ctx context.Context, t *testing.T, n *panelsNS) {
	t.Helper()
	var influx []struct {
		SHA    string `json:"sha"`
		Author string `json:"commit_author"`
		Branch string `json:"default_branch"`
	}
	asideInfluxSQL(ctx, t, n.s, n.name, `SELECT sha, commit_author, default_branch FROM "gh_commit"`+
		` WHERE sha IN ('`+twiceSHA+`', '`+masterSHA+`') ORDER BY sha`, &influx)
	if got := fmt.Sprint(influx); got != "[{"+twiceSHA+" zgy main} {"+masterSHA+" Jose Manuel Requena Plens master}]" {
		t.Errorf("InfluxDB holds the two commits as %s", got)
	}
	var cols []struct {
		Name string `json:"column_name"`
	}
	asideInfluxSQL(ctx, t, n.s, n.name, "SELECT column_name FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = 'gh_commit'", &cols)
	for _, c := range cols {
		if c.Name == "author" || c.Name == "branch" {
			t.Errorf("InfluxDB's gh_commit still has the column %s", c.Name)
		}
	}
	var missing []struct {
		N int `json:"n"`
	}
	asideInfluxSQL(ctx, t, n.s, n.name, `SELECT count(*) AS n FROM "gh_commit"`+
		` WHERE commit_author IS NULL OR default_branch IS NULL`, &missing)
	if len(missing) != 1 || missing[0].N != 0 {
		t.Errorf("InfluxDB holds rows without the fields: %+v", missing)
	}
	for _, db := range []string{n.name, n.name + "_sql"} {
		q := `SELECT sha || '/' || commit_author || '/' || default_branch FROM gh_commit WHERE sha IN ('` +
			twiceSHA + `', '` + masterSHA + `') ORDER BY sha`
		out, err := n.s.Exec(ctx, "postgres", "psql", "--username", postgresUser, "--dbname", db,
			"--no-align", "--tuples-only", "--quiet", "--command", q)
		if err != nil {
			t.Fatalf("%s: %v\n%s", q, err, out)
		}
		if got := strings.TrimSpace(out); got != twiceSHA+"/zgy/main\n"+masterSHA+"/Jose Manuel Requena Plens/master" {
			t.Errorf("PostgreSQL's %s holds the two commits as %q", db, got)
		}
		cols, err := n.s.Exec(ctx, "postgres", "psql", "--username", postgresUser, "--dbname", db,
			"--no-align", "--tuples-only", "--quiet", "--command",
			"SELECT column_name FROM information_schema.columns WHERE table_name = 'gh_commit' AND column_name IN ('author', 'branch')")
		if err != nil || strings.TrimSpace(cols) != "" {
			t.Errorf("PostgreSQL's %s still has %q (%v)", db, cols, err)
		}
	}
	index := n.name + "-gh_commit"
	if old := asideESCount(ctx, t, n.s, index, "_exists_:author OR _exists_:branch"); old != 0 {
		t.Errorf("Elasticsearch holds %d documents in the old shape", old)
	}
	if twice := asideESCount(ctx, t, n.s, index, "sha:"+twiceSHA); twice != 1 {
		t.Errorf("Elasticsearch holds %d documents of the commit stored twice", twice)
	}
	if zgy := asideESCount(ctx, t, n.s, index, "sha:"+twiceSHA+" AND commit_author:zgy"); zgy != 1 {
		t.Errorf("Elasticsearch's document of the commit stored twice is not zgy's")
	}
	if all, both := asideESCount(ctx, t, n.s, index, ""), asideESCount(ctx, t, n.s, index,
		"_exists_:commit_author AND _exists_:default_branch"); both != all {
		t.Errorf("Elasticsearch holds %d documents, %d with both fields", all, both)
	}
}

// commitsRecorded: the state file records the reshape applied in the four
// stores, and a copy of gh_commit in each of the three that keep one.
func commitsRecorded(t *testing.T, path string) {
	t.Helper()
	state := run.LoadState(path)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql"} {
		rec := state.Stores[store]
		if rec == nil || rec.Applied[commitsReshaped].IsZero() {
			t.Errorf("the state file does not record the reshape applied in %s: %+v", store, rec)
			continue
		}
		if store != "sql" && !slices.ContainsFunc(rec.SetAside, func(a run.Aside) bool {
			return a.Measurement == "gh_commit"
		}) {
			t.Errorf("%s keeps no copy of gh_commit: %+v", store, rec.SetAside)
		}
	}
	if _, err := os.Stat(strings.TrimSuffix(path, ".json") + "-reshape-gh_commit.lp.gz"); !os.IsNotExist(err) {
		t.Errorf("the reshape's spool is still beside the state file: %v", err)
	}
}

// commitsByAuthor: "Commits by author" draws one row for zgy and none for
// bfs2021 in every store the reshape was applied in; Graphite, which keeps
// the old shape, draws both.
func commitsByAuthor(ctx context.Context, t *testing.T, n *panelsNS) {
	t.Helper()
	requireTheSuiteDay(t, "the range Commits by author is asked over")
	for _, store := range n.stores(true) {
		pics := n.drawnPanels(ctx, t, store, []string{"Commits by author"}, "commit", nil)
		authors := map[string]float64{}
		pic := pics["Commits by author"]
		var names, counts []any
		for _, col := range pic.Columns {
			switch firstNonEmpty(col.Display, col.Name) {
			case "Author":
				names = col.Values
			case "Commits":
				counts = col.Values
			}
		}
		for i := range names {
			name, _ := names[i].(string)
			if i < len(counts) {
				authors[name], _ = number(counts[i])
			}
		}
		want := map[string]float64{"zgy": 1, "Jose Manuel Requena Plens": 1}
		if store == "graphite" {
			// A node holds no space, and the old shape keeps both authors.
			want = map[string]float64{"zgy": 1, "Jose_Manuel_Requena_Plens": 1, "bfs2021": 1}
		}
		for author, count := range want {
			if authors[author] != count {
				t.Errorf("%s's Commits by author counts %s %v times, want %v: %v", store, author, authors[author],
					count, authors)
			}
		}
		if _, listed := authors["bfs2021"]; listed && store != "graphite" {
			t.Errorf("%s's Commits by author still lists bfs2021: %v", store, authors)
		}
	}
}
