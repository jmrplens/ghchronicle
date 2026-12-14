//go:build dockere2e

package docker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// What -migrate -yes, the binary itself, does about the configured account
// renamed, in the three stores that can be asked and in the SQL file: the
// start recorded octocat-old renamed octocat, by the account's id, and GitHub
// answers that id as octocat. Only the rows of the old login whose instant
// and every other tag the new login holds go: two contribution days read
// under both, and a commit day of the account's own repository, whose owner
// and full name were renamed with it. A day only the old login holds stays,
// as history, and so does every row of every other table. The state file
// records the rename in each store under its account key, and a second
// -migrate -yes removes nothing more.

const (
	accountRenameNamespace = "migrate20account"
	accountRenameReplay    = "migrate20accountsql"
	accountRenamedFrom     = "octocat-old"
)

// accountRenamedRows is what a store holds after the account was read under
// both logins, each row with a flag of whether the rename removes it.
func accountRenamedRows(at time.Time) (points []sink.Point, gone []bool) {
	add := func(p sink.Point, removed bool) {
		points, gone = append(points, p), append(gone, removed)
	}
	day := func(user string, d time.Time, n int64) sink.Point {
		return sink.Point{
			Measurement: "gh_contribution_day", Time: d, Tags: map[string]string{"user": user},
			Fields: map[string]any{"contributions": n},
		}
	}
	for i := range 2 {
		d := at.Add(-time.Duration(i+2) * 24 * time.Hour).Truncate(24 * time.Hour)
		add(day(accountRenamedFrom, d, int64(i+1)), true)
		add(day(fakegh.Login, d, int64(i+1)), false)
	}
	add(day(accountRenamedFrom, at.Add(-40*24*time.Hour).Truncate(24*time.Hour), 7), false)
	repoDay := func(user string) sink.Point {
		return sink.Point{
			Measurement: "gh_contribution_day_repo", Time: at.Add(-3 * 24 * time.Hour).Truncate(24 * time.Hour),
			Tags: map[string]string{
				"user": user, "owner": user, "repo": "hello-world", "full_name": user + "/hello-world", "own": "true",
			},
			Fields: map[string]any{"commits": int64(2), "repo_private": false},
		}
	}
	add(repoDay(accountRenamedFrom), true)
	add(repoDay(fakegh.Login), false)
	return points, gone
}

func TestAnAccountRenameRemovesOnlyTheRowsBothLoginsHold(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	points, gone := accountRenamedRows(at)
	seedRuns(ctx, t, s, accountRenameNamespace, points)
	all, kept := pointsAsSet(t, points), pointsAsSet(t, keptOf(points, gone))
	if len(all)-len(kept) != 3 {
		t.Fatalf("the seed names %d rows the rename removes, want 3", len(all)-len(kept))
	}

	dir, err := sqlStoresWorkDir("migrate-account-rename")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := renameConfigIn(t, s, dir, gh.URL(), accountRenameNamespace)
	recordAccountRename(t, dir, at)
	stores := []string{"influxdb", "postgres", "elasticsearch"}
	label := fmt.Sprintf("account rename %s to %s (id %d)", accountRenamedFrom, fakegh.Login, fakegh.AccountID)
	refresh := func() {
		storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+accountRenameNamespace+"-*/_refresh", "", "")
	}

	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	if n := strings.Count(stdout, "pending     "+label); n != 4 {
		t.Errorf("the plan finds the account rename pending in %d stores, want the three and the SQL file:\n%s", n, stdout)
	}
	holdExactly(t, "after the plan", heldSets(ctx, t, s, accountRenameNamespace, "", points), all, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	refresh()
	replayTheSQLFile(ctx, t, s, dir, accountRenameReplay, points)
	holdExactly(t, "after -migrate -yes", heldSets(ctx, t, s, accountRenameNamespace, accountRenameReplay, points), kept,
		append(slices.Clone(stores), "sql")...)

	state := run.LoadState(filepath.Join(dir, "state.json"))
	key := run.AccountRename{ID: fakegh.AccountID, From: accountRenamedFrom}.Key()
	for _, store := range append(slices.Clone(stores), "sql") {
		if rec := state.Stores[store]; rec == nil || rec.Renames[key].IsZero() {
			t.Errorf("the state file does not record the account rename removed in %s: %+v", store, rec)
		}
	}

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "pending     "+label) {
		t.Errorf("a second -migrate -yes still finds the account rename pending:\n%s", stdout)
	}
	refresh()
	holdExactly(t, "after a second -migrate -yes", heldSets(ctx, t, s, accountRenameNamespace, "", points), kept,
		stores...)
}

// recordAccountRename writes into the state file what a start that found the
// configured login renamed records: the account's id under both logins, and
// the rename, found after every seeded row.
func recordAccountRename(t *testing.T, dir string, at time.Time) {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	var state map[string]any
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	state["account_ids"] = map[string]int64{accountRenamedFrom: fakegh.AccountID, fakegh.Login: fakegh.AccountID}
	state["account_renames"] = []run.AccountRename{{
		Tag: "user", ID: fakegh.AccountID, From: accountRenamedFrom, To: fakegh.Login, Found: at.Add(time.Minute),
		By: "configured",
	}}
	if b, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
