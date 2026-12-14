//go:build dockere2e

package docker

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// What 2.12.0's reshapes of the logins do to the real stores, through the
// binary: each store is given rows the way 2.11.0 wrote them, a login of
// another account in a tag, and -migrate changes nothing, while -migrate -yes
// leaves, in InfluxDB 3, PostgreSQL, Elasticsearch and the SQL file replayed:
//
//   - a star given under a login since renamed and again under the new one,
//     AntFi03 and antonfm-itx in one second, one row that counts two and
//     names both, and a star of another second one row of its own;
//   - a fork listed under its owner's old login and its new one, one row
//     counting two, the larger stars, listed, and both logins;
//   - two reviews of one pull request submitted in one second by two review
//     bots, each moved to an instant of its own inside the second, taken from
//     the id its url ends in and written as review_id, and then reshaped:
//     InfluxDB 3 sets the table aside twice in one run;
//   - two mentions of one comment in one second, one row whose events still
//     add up to two;
//   - two actors' force pushes in one second, one row adding their events up,
//     naming both actors and every branch in the order of the actors, which
//     is the concatenation no other test runs against a store;
//   - an issue stored under two authors, one row.

const (
	loginsNamespace = "migrate212logins"
	loginsReplay    = "migrate212loginssql"
)

// The entries this test applies, beside the others a store holds no table of.
var loginEntries = []string{
	"2.12.0/gh_star/user", "2.12.0/gh_fork/by", "2.12.0/gh_pull_request_review/instant",
	"2.12.0/gh_pull_request_review/author_reviewer", "2.12.0/gh_issue_event/logins",
	"2.12.0/gh_repo_activity/actor", "2.12.0/gh_issue/author",
}

// loginRows is what 2.11.0 wrote of each item, and what -migrate -yes leaves of
// them, at instants from at on.
func loginRows(at time.Time) (old, reshaped []sink.Point) {
	repo := map[string]string{"owner": sqlStoresLogin, "repo": "hello-world", "full_name": sqlStoresLogin + "/hello-world"}
	with := func(tags map[string]string) map[string]string {
		out := maps.Clone(repo)
		maps.Copy(out, tags)
		return out
	}
	point := func(m string, when time.Time, tags map[string]string, fields map[string]any) sink.Point {
		return sink.Point{Measurement: m, Time: when, Tags: with(tags), Fields: fields}
	}
	page := func(login string) string { return "https://github.com/" + login }
	starred, alone := at, at.Add(time.Minute)
	forked := at.Add(2 * time.Minute)
	reviewed := at.Add(3 * time.Minute)
	mentioned := at.Add(4 * time.Minute)
	pushed := at.Add(5 * time.Minute)
	opened := at.Add(6 * time.Minute)
	reviewURL := func(id string) string {
		return "https://github.com/" + sqlStoresLogin + "/hello-world/pull/9#pullrequestreview-" + id
	}
	noOne := map[string]string{"requested_reviewer": "(none)", "review_requester": "(none)", "actor": "(none)"}
	event := func(who string) map[string]string {
		tags := map[string]string{
			"event": "mentioned", "kind": "issue", "bot": "false", "label": "(none)", "milestone": "(none)",
			"mentioned": who,
		}
		maps.Copy(tags, noOne)
		return tags
	}
	review := map[string]string{"number": "9", "bot": "true", "self": "false", "author": "carol"}
	withReviewer := func(login string) map[string]string {
		tags := maps.Clone(review)
		tags["reviewer"] = login
		return tags
	}
	old = []sink.Point{
		point("gh_star", starred, map[string]string{"user": "AntFi03"},
			map[string]any{"starred": int64(1), "user_url": page("AntFi03")}),
		point("gh_star", starred, map[string]string{"user": "antonfm-itx"},
			map[string]any{"starred": int64(1), "user_url": page("antonfm-itx")}),
		point("gh_star", alone, map[string]string{"user": "alice"},
			map[string]any{"starred": int64(1), "user_url": page("alice")}),
		point("gh_fork", forked, map[string]string{"by": "santo-git-glitch"},
			map[string]any{"stars": int64(1), "listed": true, "url": page("santo-git-glitch") + "/hello-world"}),
		point("gh_fork", forked, map[string]string{"by": "arifulislamsanto"},
			map[string]any{"stars": int64(3), "listed": false, "url": page("arifulislamsanto") + "/hello-world"}),
		point("gh_pull_request_review", reviewed, withReviewer("coderabbitai[bot]"),
			map[string]any{"comments": int64(2), "url": reviewURL("1001")}),
		point("gh_pull_request_review", reviewed, withReviewer("sourcery-ai[bot]"),
			map[string]any{"comments": int64(1), "url": reviewURL("1002")}),
		point("gh_issue_event", mentioned, event("bob"), map[string]any{"events": int64(1), "number": int64(3)}),
		point("gh_issue_event", mentioned, event("Alice"), map[string]any{"events": int64(1), "number": int64(3)}),
		point("gh_repo_activity", pushed, map[string]string{"activity": "force_push", "actor": "Bob"},
			map[string]any{"events": int64(2), "id": int64(3), "ref_name": "a,b"}),
		point("gh_repo_activity", pushed, map[string]string{"activity": "force_push", "actor": "alice"},
			map[string]any{"events": int64(1), "id": int64(1), "ref_name": "c"}),
		point("gh_issue", opened, map[string]string{"number": "182", "state": "OPEN", "author": "new-login"},
			map[string]any{"comments": int64(1)}),
		point("gh_issue", opened, map[string]string{"number": "182", "state": "OPEN", "author": "old-login"},
			map[string]any{"comments": int64(4)}),
	}
	eventTags := event("")
	for k := range noOne {
		delete(eventTags, k)
	}
	delete(eventTags, "mentioned")
	reviewTags := maps.Clone(review)
	delete(reviewTags, "author")
	reshaped = []sink.Point{
		// The row whose old tag sorts last gives every field the fold does
		// not: antonfm-itx sorts after AntFi03, bytewise.
		point("gh_star", starred, nil, map[string]any{
			"starred": int64(2), "user_url": page("antonfm-itx"), "stargazer": "AntFi03,antonfm-itx",
		}),
		point("gh_star", alone, nil, map[string]any{"starred": int64(1), "user_url": page("alice"), "stargazer": "alice"}),
		point("gh_fork", forked, nil, map[string]any{
			"forked": int64(2), "stars": int64(3), "listed": true, "url": page("santo-git-glitch") + "/hello-world",
			"forked_by": "arifulislamsanto,santo-git-glitch",
		}),
		point("gh_pull_request_review", sink.Within(reviewed, 1001), reviewTags, map[string]any{
			"comments": int64(2), "url": reviewURL("1001"), "review_id": int64(1001), "author_login": "carol",
			"reviewer_login": "coderabbitai[bot]",
		}),
		point("gh_pull_request_review", sink.Within(reviewed, 1002), reviewTags, map[string]any{
			"comments": int64(1), "url": reviewURL("1002"), "review_id": int64(1002), "author_login": "carol",
			"reviewer_login": "sourcery-ai[bot]",
		}),
		point("gh_issue_event", mentioned, eventTags, map[string]any{
			"events": int64(2), "number": int64(3), "actor_login": "(none)", "mentioned_login": "Alice,bob",
			"requested_reviewer_login": "(none)", "review_requester_login": "(none)",
		}),
		// Bob sorts before alice, bytewise, so his branches come first, and
		// alice's row, whose old tag sorts last, gives the id.
		point("gh_repo_activity", pushed, map[string]string{"activity": "force_push"}, map[string]any{
			"events": int64(3), "id": int64(1), "ref_name": "a,b,c", "actor_login": "Bob,alice",
		}),
		point("gh_issue", opened, map[string]string{"number": "182", "state": "OPEN"},
			map[string]any{"comments": int64(4), "author_login": "old-login"}),
	}
	return old, reshaped
}

func TestTheLoginsAreReshapedInEveryStore(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	at := suiteNow().Add(-48 * time.Hour).Truncate(time.Second)
	old, reshaped := loginRows(at)
	seedRuns(ctx, t, s, loginsNamespace, old)
	all, want := pointsAsSet(t, old), pointsAsSet(t, reshaped)

	dir, err := sqlStoresWorkDir("migrate-logins")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := sqlStoresBuild(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	gh := newSQLStoresGitHub(t)
	cfgPath := renameConfigIn(t, s, dir, gh.URL(), loginsNamespace)
	stores := []string{"influxdb", "postgres", "elasticsearch"}

	stdout, stderr, err := collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate")
	if err != nil {
		t.Fatalf("-migrate: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, store := range append(slices.Clone(stores), "sql") {
		for _, id := range []string{
			"2.12.0/gh_star/user", "2.12.0/gh_fork/by", "2.12.0/gh_pull_request_review/instant",
			"2.12.0/gh_issue_event/logins", "2.12.0/gh_repo_activity/actor",
		} {
			if !strings.Contains(sectionOf(stdout, store), "  pending     "+id+"\n") {
				t.Errorf("the plan does not find %s pending in %s:\n%s", id, store, stdout)
			}
		}
	}
	holdExactly(t, "after the plan", heldSets(ctx, t, s, loginsNamespace, "", old), all, stores...)

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("-migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	t.Logf("-migrate -yes:\n%s", stdout)
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+loginsNamespace+"-*/_refresh", "", "")
	replayTheSQLFile(ctx, t, s, dir, loginsReplay, old)
	holdExactly(t, "after -migrate -yes", heldSets(ctx, t, s, loginsNamespace, loginsReplay, old), want,
		append(slices.Clone(stores), "sql")...)
	loginsRecorded(t, filepath.Join(dir, "state.json"))

	stdout, stderr, err = collectorExec(ctx, t, binary, "-config", cfgPath, "-migrate", "-yes")
	if err != nil {
		t.Fatalf("a second -migrate -yes: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, id := range loginEntries {
		if strings.Contains(stdout, "pending     "+id+"\n") {
			t.Errorf("a second -migrate -yes still finds %s pending:\n%s", id, stdout)
		}
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+loginsNamespace+"-*/_refresh", "", "")
	holdExactly(t, "after a second -migrate -yes", heldSets(ctx, t, s, loginsNamespace, "", old), want, stores...)
}

// loginsRecorded: the state file records every entry applied in the four
// stores, InfluxDB 3 set the review table aside twice, once for the move and
// once for the reshape, and no spool is left beside the state file.
func loginsRecorded(t *testing.T, path string) {
	t.Helper()
	state := run.LoadState(path)
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql"} {
		rec := state.Stores[store]
		if rec == nil {
			t.Errorf("the state file keeps no record of %s", store)
			continue
		}
		for _, id := range loginEntries {
			if rec.Applied[id].IsZero() {
				t.Errorf("the state file does not record %s applied in %s", id, store)
			}
		}
	}
	if rec := state.Stores["influxdb"]; rec != nil {
		asides := 0
		for _, a := range rec.SetAside {
			if a.Measurement == "gh_pull_request_review" {
				asides++
			}
		}
		if asides != 2 {
			t.Errorf("InfluxDB set the review table aside %d times, want twice, the move's and the reshape's: %+v",
				asides, rec.SetAside)
		}
	}
	base := strings.TrimSuffix(path, ".json")
	for _, spool := range []string{
		"-move-gh_pull_request_review", "-reshape-gh_pull_request_review",
		"-reshape-gh_star", "-reshape-gh_repo_activity",
	} {
		if _, err := os.Stat(base + spool + ".lp.gz"); !os.IsNotExist(err) {
			t.Errorf("the spool %s is still beside the state file: %v", spool, err)
		}
	}
}
