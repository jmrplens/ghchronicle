package collect

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// commitsServer serves the first page to a query with no cursor and the
// second to one that carries it, recording every set of variables.
func commitsServer(t *testing.T, f *fixtureServer, record *[]map[string]any) {
	t.Helper()
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		if record != nil {
			*record = append(*record, vars)
		}
		if !strings.Contains(query, "history(first: $first, since: $since, after: $after, author: $author)") {
			t.Errorf("query does not page the history by cursor:\n%s", query)
		}
		if vars["after"] != nil {
			f.write(w, "graphql_commits_page2.json")
			return
		}
		f.write(w, "graphql_commits_page1.json")
	})
}

func TestCommitsPaginateByCursor(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var calls []map[string]any
	commitsServer(t, f, &calls)

	since := testNow.AddDate(0, 0, -30)
	points, err := Commits{Since: since, Walk: Walk{Pages: 3}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	// Two pages: the second carries the first's end cursor, and the walk
	// stops there because hasNextPage is false, page budget or not.
	if len(calls) != 2 {
		t.Fatalf("made %d queries, want 2", len(calls))
	}
	checkCommitQueries(t, calls, since)

	commits := only(t, points, "gh_commit")
	if len(commits) != 3 {
		t.Fatalf("got %d commits, want 3 across both pages", len(commits))
	}
	checkSignedCommit(t, points)
	// No signature at all is a different fact from one that failed to verify.
	unsigned := find(t, points, "gh_commit", map[string]string{"sha": "b2c3d4e5f607"})
	if unsigned.Tags["signature"] != "unsigned" || unsigned.Fields["signed"] != false {
		t.Errorf("null signature: tags %v fields %v", unsigned.Tags, unsigned.Fields)
	}
	// An author without a GitHub account keeps the name from the commit.
	if unsigned.Fields["commit_author"] != "Alice Example" {
		t.Errorf("author without user = %v", unsigned.Fields["commit_author"])
	}
	if hasField(unsigned, "pull_request") {
		t.Error("a commit with no associated pull request must not carry the field")
	}
	invalid := find(t, points, "gh_commit", map[string]string{"sha": "c3d4e5f60718"})
	if invalid.Tags["signature"] != "UNKNOWN_KEY" || invalid.Fields["signed"] != false {
		t.Errorf("unverified signature: tags %v fields %v", invalid.Tags, invalid.Fields)
	}
}

// checkCommitQueries reads the variables of the two page queries: the first
// bounded by since, the second resuming at the first's end cursor.
func checkCommitQueries(t *testing.T, calls []map[string]any, since time.Time) {
	t.Helper()
	// Fifty rather than a hundred: each commit brings up to a hundred check
	// contexts with it, and a hundred commits of a busy repository sits on the
	// gateway's ten second ceiling.
	if calls[0]["after"] != nil || calls[0]["first"] != float64(50) || calls[0]["owner"] != "octocat" || calls[0]["name"] != "hello-world" {
		t.Errorf("first query variables = %v", calls[0])
	}
	if calls[0]["since"] != since.UTC().Format(time.RFC3339) {
		t.Errorf("since = %v, want %s", calls[0]["since"], since.UTC().Format(time.RFC3339))
	}
	if calls[1]["after"] != "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678 1" {
		t.Errorf("second query after = %v, want the first page's endCursor", calls[1]["after"])
	}
}

// checkSignedCommit reads the commit with a valid signature, dated when it
// was committed.
func checkSignedCommit(t *testing.T, points []sink.Point) {
	t.Helper()
	signed := find(t, points, "gh_commit", map[string]string{"sha": "a1b2c3d4e5f6"})
	if want := map[string]string{
		"owner": "octocat", "repo": "hello-world", "full_name": "octocat/hello-world",
		"sha": "a1b2c3d4e5f6", "signature": "VALID",
	}; !reflect.DeepEqual(signed.Tags, want) {
		t.Errorf("signed commit tags = %v, want exactly %v", signed.Tags, want)
	}
	if signed.Fields["commit_author"] != "octocat" || signed.Fields["default_branch"] != "main" {
		t.Errorf("signed commit author and branch = %v and %v, want octocat and main",
			signed.Fields["commit_author"], signed.Fields["default_branch"])
	}
	if signed.Fields["signed"] != true || fieldInt(t, signed, "churn") != 45 || fieldInt(t, signed, "pull_request") != 42 || signed.Fields["headline"] != "feat: add thing" {
		t.Errorf("signed commit fields = %v", signed.Fields)
	}
	if want := time.Date(2026, 9, 7, 9, 14, 53, 0, time.UTC); !signed.Time.Equal(want) {
		t.Errorf("commit stamped %s, want committedDate %s", signed.Time, want)
	}
}

func TestCommitsOnePageByDefault(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var calls []map[string]any
	commitsServer(t, f, &calls)
	points, err := Commits{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Errorf("made %d queries, want 1: an increment does not walk", len(calls))
	}
	if _, set := calls[0]["since"]; set {
		t.Error("a zero Since must not be sent")
	}
	if got := len(only(t, points, "gh_commit")); got != 2 {
		t.Errorf("got %d commits from the first page", got)
	}
}

func TestCommitsPageIsCappedForTheChecksItCarries(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var calls []map[string]any
	commitsServer(t, f, &calls)
	if _, err := (Commits{First: 500}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	// GitHub caps a page at a hundred; the check contexts each commit brings
	// cap it lower. Fifty commits of a busy repository measured 5,050 nodes
	// and 3.8 seconds against a gateway that gives up at ten.
	if calls[0]["first"] != float64(50) {
		t.Errorf("first = %v, want 50", calls[0]["first"])
	}
}

func TestCommitsEmptyRepositoryIsNotAnError(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		// An empty repository has no default branch; GitHub reports it as an
		// error on the field.
		_, _ = w.Write([]byte(`{"data":{"repository":{"defaultBranchRef":null}},"errors":[{"type":"NOT_FOUND","message":"no default branch"}]}`))
	})
	points, err := Commits{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil || len(points) != 0 {
		t.Errorf("err=%v points=%d", err, len(points))
	}
}

func TestCommitsCarryTheGateStateAndTheChecksThatAreNotActions(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	commitsServer(t, f, nil)

	points, err := Commits{Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	// The rollup is what says whether the commit itself came out red. A
	// workflow run that failed says a job failed, which is not the same claim.
	failed := find(t, points, "gh_commit", map[string]string{"sha": "a1b2c3d4e5f6"})
	if failed.Fields["gate"] != "FAILURE" || fieldInt(t, failed, "checks_total") != 3 || fieldInt(t, failed, "checks_failed") != 1 {
		t.Errorf("commit with a failing gate = %v %v", failed.Tags, failed.Fields)
	}
	// The gate finishes after the commit's own date, so as a tag it opened a
	// second series at the same instant when PENDING became FAILURE.
	if _, isTag := failed.Tags["checks"]; isTag {
		t.Error("the gate state must be a field, not a tag")
	}
	if hasField(failed, "checks") {
		t.Error("the demoted gate must not reuse the old tag's column name")
	}
	// A commit nothing ran on is a different fact from one that passed.
	none := find(t, points, "gh_commit", map[string]string{"sha": "b2c3d4e5f607"})
	if none.Fields["gate"] != "none" || hasField(none, "checks_failed") {
		t.Errorf("commit with no checks = %v %v", none.Tags, none.Fields)
	}

	// Actions is collected in far more detail by its own family, so only the
	// checks that are not Actions get a row.
	checks := only(t, points, "gh_commit_check")
	if len(checks) != 2 {
		t.Fatalf("got %d check rows, want the two that are not Actions: %v", len(checks), checks)
	}
	sonar := find(t, points, "gh_commit_check", map[string]string{"app": "sonarqubecloud"})
	if sonar.Tags["check"] != "SonarQube Code Analysis" || sonar.Tags["conclusion"] != "FAILURE" || fieldInt(t, sonar, "failed") != 1 {
		t.Errorf("sonar check = %v %v", sonar.Tags, sonar.Fields)
	}
	if want := time.Date(2026, 9, 7, 9, 25, 0, 0, time.UTC); !sonar.Time.Equal(want) {
		t.Errorf("check stamped %s, want completedAt %s", sonar.Time, want)
	}
	// A commit status, the older mechanism, reports its state where a check
	// run reports a conclusion.
	status := find(t, points, "gh_commit_check", map[string]string{"app": "status"})
	if status.Tags["check"] != "continuous-integration/jenkins" || status.Tags["conclusion"] != "SUCCESS" {
		t.Errorf("commit status = %v", status.Tags)
	}
}

func TestCommitsRateLimitIsReported(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		// A spent budget arrives as an ordinary errors array, exactly like a
		// switched-off feature. Reporting it as no commits would let the rest
		// of the sweep run against a budget that is already gone.
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`))
	})
	_, err := Commits{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMITED") {
		t.Fatalf("err = %v, want the rate limit reported", err)
	}
}

// TestCommitsWalkOnPastAQuickRefusal is what happened to three commit walks
// in production on 2026-09-13 and 2026-09-18: a page answered 503 in about a
// second, the client read it as a query too large, and the walk took that
// for the end of the history, stopped there and reported success. Asked
// again, the page is read and the walk goes on; refused twice, it is a
// failure, handed up with the page read before it, which the runner reports
// and does not record as walked.
func TestCommitsWalkOnPastAQuickRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		refusals int
		failed   bool
		commits  int
	}{
		{"refused once", 1, false, 3},
		{"refused twice", 2, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			refused := 0
			f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, vars map[string]any) {
				if vars["after"] == nil {
					f.write(w, "graphql_commits_page1.json")
					return
				}
				if refused < tc.refusals {
					refused++
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"message":"Service Unavailable"}`))
					return
				}
				f.write(w, "graphql_commits_page2.json")
			})
			points, err := Commits{Walk: Unbounded}.Collect(ctx(t), f.Client, testRepo, testNow)
			if (err != nil) != tc.failed {
				t.Errorf("err = %v, want a failure: %v", err, tc.failed)
			}
			if got := len(only(t, points, "gh_commit")); got != tc.commits {
				t.Errorf("got %d commits, want %d", got, tc.commits)
			}
		})
	}
}

// TestAForksHistoryIsTheAccountsCommitsAlone: a fork's default branch is its
// upstream's history, synced in, so its commits are asked of GitHub filtered
// by the account's node id; a repository of the account's own is asked
// unfiltered.
func TestAForksHistoryIsTheAccountsCommitsAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		author string
		want   any
	}{
		{"a fork", "U_kgDOAAAAAQ", map[string]any{"id": "U_kgDOAAAAAQ"}},
		{"its own", "", nil},
	} {
		f := newFixtureServer(t)
		var calls []map[string]any
		commitsServer(t, f, &calls)
		if _, err := (Commits{Author: tc.author}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
			t.Fatal(err)
		}
		if got := calls[0]["author"]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: history asked with author %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestAForksHistoryStartsWhenItWasForked: a history filtered by author is not
// read from before the repository was created, which for a fork is when the
// account forked it; GitHub walks the whole upstream history to filter it
// otherwise, and a long one does not finish. A repository's own history keeps
// the bound it was given.
func TestAForksHistoryStartsWhenItWasForked(t *testing.T) {
	t.Parallel()
	forked := time.Date(2026, 7, 8, 0, 10, 27, 0, time.UTC)
	repo := testRepo
	repo.CreatedAt = forked
	for _, tc := range []struct {
		name   string
		author string
		since  time.Time
		want   any
	}{
		{"a fork's backfill", "U_kgDOAAAAAQ", time.Time{}, "2026-07-08T00:10:27Z"},
		{"a fork's sweep", "U_kgDOAAAAAQ", testNow.Add(-2 * time.Hour), testNow.Add(-2 * time.Hour).UTC().Format(time.RFC3339)},
		{"its own backfill", "", time.Time{}, nil},
	} {
		f := newFixtureServer(t)
		var calls []map[string]any
		commitsServer(t, f, &calls)
		if _, err := (Commits{Author: tc.author, Since: tc.since}).Collect(ctx(t), f.Client, repo, testNow); err != nil {
			t.Fatal(err)
		}
		if got := calls[0]["since"]; got != tc.want {
			t.Errorf("%s: history asked since %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCommitsSayWhichHeadTheyReadDownFrom: the head is handed over by a walk
// that came to its end and by no other, because whoever records it will not
// ask for those commits again.
func TestCommitsSayWhichHeadTheyReadDownFrom(t *testing.T) {
	t.Parallel()
	const head = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	for _, tc := range []struct {
		name  string
		walk  Walk
		page2 string
		want  string
	}{
		{"the whole history", Unbounded, "", head},
		{"as many pages as it took", Walk{Pages: 2}, "", head},
		{"stopped at its pages", Walk{Pages: 1}, "", ""},
		{"a page that failed", Unbounded, `{"errors":[{"type":"INTERNAL","message":"boom"}]}`, ""},
		{"a branch deleted between pages", Unbounded, `{"data":{"repository":{"defaultBranchRef":null}}}`, ""},
		{"a page with nothing here", Unbounded, `{"data":null,"errors":[{"type":"NOT_FOUND","message":"gone"}]}`, ""},
	} {
		f := newFixtureServer(t)
		f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, vars map[string]any) {
			switch {
			case vars["after"] == nil:
				f.write(w, "graphql_commits_page1.json")
			case tc.page2 != "":
				_, _ = w.Write([]byte(tc.page2))
			default:
				f.write(w, "graphql_commits_page2.json")
			}
		})
		got := ""
		_, _ = Commits{Walk: tc.walk, Head: &got}.Collect(ctx(t), f.Client, testRepo, testNow)
		if got != tc.want {
			t.Errorf("%s: head %q, want %q", tc.name, got, tc.want)
		}
	}

	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_, _ = w.Write([]byte(`{"data":{"repository":{"defaultBranchRef":null}}}`))
	})
	got := "before"
	if _, err := (Commits{Walk: Unbounded, Head: &got}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil || got != "before" {
		t.Errorf("an empty repository: head %q, err %v, want nothing handed over", got, err)
	}
}

// TestABranchDeletedMidWalkEndsIt: GitHub answers a null ref once the branch
// has gone. Decoded over the page before, the null left that page's commits
// and its cursor in place, and the walk read it again on every page it was
// allowed.
func TestABranchDeletedMidWalkEndsIt(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	asked := 0
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, vars map[string]any) {
		asked++
		if vars["after"] == nil {
			f.write(w, "graphql_commits_page1.json")
			return
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"defaultBranchRef":null}}}`))
	})
	points, err := Commits{Walk: Walk{Pages: 4}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(only(t, points, "gh_commit")); asked != 2 || n != 2 {
		t.Errorf("%d queries and %d commits, want the page that answered and the one that ended it", asked, n)
	}
}

// oneCommit is a page of one commit made at when, by the author given as
// GraphQL's author object, with the rollup given or null.
func oneCommit(t *testing.T, when time.Time, author, rollup string) commitRef {
	t.Helper()
	var ref commitRef
	page := `{"name":"main","target":{"oid":"3fa2df962b9d00","history":{"nodes":[{"oid":"3fa2df962b9d00",` +
		`"committedDate":"` + when.UTC().Format(time.RFC3339) + `","author":` + author +
		`,"statusCheckRollup":` + rollup + `}]}}}`
	if err := json.Unmarshal([]byte(page), &ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

// TestACommitGitHubStopsMatchingIsOneRow reads one commit as GitHub answered
// it when its email matched an account and again once it matched none:
// 3fa2df962b9d of jmrplens/gitlab-mcp-server was stored as bfs2021 and as zgy
// while the author was a tag. The two readings are one row whose author
// changed.
func TestACommitGitHubStopsMatchingIsOneRow(t *testing.T) {
	t.Parallel()
	base := repoTags("o", "r")
	at := testNow.Add(-time.Hour)
	matched, _ := commitPoints(oneCommit(t, at, `{"name":"zgy","user":{"login":"bfs2021"}}`, "null"), base, PushReach(testNow))
	unmatched, _ := commitPoints(oneCommit(t, at, `{"name":"zgy","user":null}`, "null"), base, PushReach(testNow))
	if len(matched) != 1 || len(unmatched) != 1 {
		t.Fatalf("got %d and %d points, want one commit each", len(matched), len(unmatched))
	}
	if sink.Key(matched[0]) != sink.Key(unmatched[0]) {
		t.Errorf("one commit is two rows:\n%s\n%s", sink.Key(matched[0]), sink.Key(unmatched[0]))
	}
	if matched[0].Fields["commit_author"] != "bfs2021" || unmatched[0].Fields["commit_author"] != "zgy" {
		t.Errorf("commit_author = %v then %v, want the login and then the name git recorded",
			matched[0].Fields["commit_author"], unmatched[0].Fields["commit_author"])
	}
}

// TestAnOldCommitWithNoChecksKeepsTheGateItHad reads a commit older than the
// push reach that GitHub answers with no rollup, as it answers every gated
// commit from before March 2026 now: the row carries no gate and no check
// count, so a store that merges fields keeps what it held.
func TestAnOldCommitWithNoChecksKeepsTheGateItHad(t *testing.T) {
	t.Parallel()
	old := PushReach(testNow).Add(-time.Second)
	points, _ := commitPoints(oneCommit(t, old, `{"name":"a"}`, "null"), repoTags("o", "r"), PushReach(testNow))
	for _, f := range []string{"gate", "checks_total", "checks_failed"} {
		if hasField(points[0], f) {
			t.Errorf("an old commit with no rollup carries %s = %v", f, points[0].Fields[f])
		}
	}
	// A rollup GitHub still answers is written however old the commit.
	points, _ = commitPoints(oneCommit(t, old, `{"name":"a"}`,
		`{"state":"SUCCESS","contexts":{"totalCount":2}}`), repoTags("o", "r"), PushReach(testNow))
	if points[0].Fields["gate"] != "SUCCESS" || fieldInt(t, points[0], "checks_total") != 2 {
		t.Errorf("an old commit with a rollup = %v", points[0].Fields)
	}
}

// TestARecentCommitWithNoChecksIsNone reads a commit inside the push reach
// with no rollup: nothing ran on it, which is a fact, and it is written.
func TestARecentCommitWithNoChecksIsNone(t *testing.T) {
	t.Parallel()
	recent := PushReach(testNow).Add(time.Second)
	points, _ := commitPoints(oneCommit(t, recent, `{"name":"a"}`, "null"), repoTags("o", "r"), PushReach(testNow))
	if points[0].Fields["gate"] != "none" || hasField(points[0], "checks_total") || hasField(points[0], "checks_failed") {
		t.Errorf("a recent commit with no rollup = %v", points[0].Fields)
	}
}
