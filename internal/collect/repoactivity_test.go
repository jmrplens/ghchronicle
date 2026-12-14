package collect

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

func repoActivityRoutes(f *fixtureServer) {
	f.file("/repos/octocat/hello-world/stats/participation", "stats_participation.json")
	f.file("/repos/octocat/hello-world/stats/punch_card", "stats_punch_card.json")
	f.file("/repos/octocat/hello-world/actions/workflows", "workflows.json")
}

func TestRepoActivityWeeksAreAnchoredToSunday(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)

	tuesday := testNow                 // 2026-09-08
	friday := testNow.AddDate(0, 0, 3) // 2026-09-11, same week
	sunday := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)

	fromTuesday, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, tuesday)
	if err != nil {
		t.Fatal(err)
	}
	fromFriday, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, friday)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, fromTuesday)
	checkPoints(t, fromFriday)

	weeksTue := only(t, fromTuesday, "gh_commits_week")
	weeksFri := only(t, fromFriday, "gh_commits_week")
	if len(weeksTue) != 52 || len(weeksFri) != 52 {
		t.Fatalf("got %d and %d weekly rows, want 52", len(weeksTue), len(weeksFri))
	}
	// Two sweeps in the same week must land on the same rows, or every
	// re-read writes a second copy of the year.
	for i := range weeksTue {
		if !weeksTue[i].Time.Equal(weeksFri[i].Time) {
			t.Errorf("week %d: Tuesday sweep stamped %s, Friday sweep %s", i, weeksTue[i].Time, weeksFri[i].Time)
		}
		if weeksTue[i].Time.Weekday() != time.Sunday {
			t.Errorf("week %d stamped on a %s, want Sunday", i, weeksTue[i].Time.Weekday())
		}
	}
	last := weeksTue[51]
	if !last.Time.Equal(sunday) {
		t.Errorf("current week stamped %s, want the Sunday that starts it, %s", last.Time, sunday)
	}
	if first := weeksTue[0]; !first.Time.Equal(sunday.AddDate(0, 0, -51*7)) {
		t.Errorf("oldest week stamped %s", first.Time)
	}
	if fieldInt(t, last, "commits") != 2 || fieldInt(t, last, "owner_commits") != 2 {
		t.Errorf("current week fields = %v", last.Fields)
	}
	if fieldInt(t, weeksTue[2], "commits") != 4 || fieldInt(t, weeksTue[2], "owner_commits") != 3 {
		t.Errorf("third week fields = %v", weeksTue[2].Fields)
	}
}

func TestRepoActivityPunchCardAndWorkflows(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	points, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	// Empty hours and the malformed row with weekday 7 are dropped.
	punch := only(t, points, "gh_commit_punchcard")
	if len(punch) != 5 {
		t.Errorf("got %d punch card cells, want 5 non-empty valid ones", len(punch))
	}
	mon := find(t, points, "gh_commit_punchcard", map[string]string{"weekday": "Mon", "hour": "09"})
	if fieldInt(t, mon, "commits") != 3 || !mon.Time.Equal(testNow) {
		t.Errorf("Mon 09 = %v at %s", mon.Fields, mon.Time)
	}
	for _, p := range punch {
		if len(p.Tags["hour"]) != 2 {
			t.Errorf("hour %q is not two digits, which breaks sorting", p.Tags["hour"])
		}
	}

	wf := only(t, points, "gh_workflow")
	if len(wf) != 2 {
		t.Fatalf("got %d workflows, want 2", len(wf))
	}
	ci := find(t, points, "gh_workflow", map[string]string{"workflow": "CI"})
	if ci.Fields["active"] != true || ci.Tags["path"] != ".github/workflows/ci.yml" || ci.Tags["state"] != "active" {
		t.Errorf("CI workflow = %v %v", ci.Tags, ci.Fields)
	}
	nightly := find(t, points, "gh_workflow", map[string]string{"workflow": "Nightly"})
	if nightly.Fields["active"] != false || nightly.Tags["state"] != "disabled_manually" {
		t.Errorf("Nightly workflow = %v %v", nightly.Tags, nightly.Fields)
	}
}

// TestRepoActivityWorkflowDates reads the two dates the listing has always
// carried and nothing ever emitted, so "did the definition change on the day
// the duration jumped" has an answer.
//
// The fixture keeps the local offsets GitHub actually sends for these two
// fields, which are not the Z the rest of the API uses.
func TestRepoActivityWorkflowDates(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/stats/participation", "stats_participation.json")
	f.file("/repos/octocat/hello-world/stats/punch_card", "stats_punch_card.json")
	f.file("/repos/octocat/hello-world/actions/workflows", "workflows_local_time.json")
	points, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	ci := find(t, points, "gh_workflow", map[string]string{"workflow": "CI"})
	// 2025-12-20T22:02:51+01:00 is 2025-12-20T21:02:51Z, 261 whole days before
	// testNow; the last edit, 2026-01-29T20:21:56+01:00, is 221. The offset is
	// read rather than ignored: taking the wall clock for UTC would move both
	// by an hour, which is a day at the wrong boundary.
	if got := fieldInt(t, ci, "age_days"); got != 261 {
		t.Errorf("age_days = %d, want 261", got)
	}
	if got := fieldInt(t, ci, "days_since_change"); got != 221 {
		t.Errorf("days_since_change = %d, want 221", got)
	}
	// A workflow never edited since it was added reads the same on both.
	mirror := find(t, points, "gh_workflow", map[string]string{"workflow": "GitLab Mirror"})
	if fieldInt(t, mirror, "age_days") != fieldInt(t, mirror, "days_since_change") {
		t.Errorf("untouched workflow = %v", mirror.Fields)
	}
}

func TestRepoActivityNotReadyIsSkipped(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// The stats endpoints answer 202 with an empty body while GitHub computes.
	f.handle("/repos/octocat/hello-world/stats/participation", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	f.handle("/repos/octocat/hello-world/stats/punch_card", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	f.file("/repos/octocat/hello-world/actions/workflows", "workflows.json")
	points, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("202 must be skipped: %v", err)
	}
	if got := measurements(points); len(got) != 1 || got[0] != "gh_workflow" {
		t.Errorf("got %v, want only gh_workflow", got)
	}
}

// TestRepoActivityAFailureKeepsTheReadsBeforeIt pins what a real failure on
// the second read hands back: the weeks already read, and no request after it.
func TestRepoActivityAFailureKeepsTheReadsBeforeIt(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	f.status("/repos/octocat/hello-world/stats/punch_card", 500, "boom")
	points, err := RepoActivity{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("a 500 on the punch card must be returned")
	}
	if got := measurements(points); len(got) != 1 || got[0] != "gh_commits_week" {
		t.Errorf("got %v, want only the weeks read before the failure", got)
	}
	if calls := f.calls("/repos/octocat/hello-world/actions/workflows"); len(calls) != 0 {
		t.Errorf("workflows read %d times after the failure", len(calls))
	}
}

// contributorsPath is the contributors list of the one fixture repository.
const contributorsPath = "/repos/octocat/hello-world/contributors"

// TestTheContributorsListIsADailySnapshotKeyedByID reads the list's shape as
// jmrplens/gitlab-mcp-server answered it on 2026-12-14: the account, two of
// GitHub's apps and two people. Each is a row of the day at 00:00 UTC, keyed
// by the account's id, with the login a field, so a rename moves a value and
// never opens a second row.
func TestTheContributorsListIsADailySnapshotKeyedByID(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	f.file(contributorsPath, "repo_contributors.json")
	points, err := RepoActivity{Login: "OctoCat"}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	rows := only(t, points, "gh_contributor")
	if len(rows) != 5 {
		t.Fatalf("got %d contributors, want 5", len(rows))
	}
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	for _, p := range rows {
		if !p.Time.Equal(day) {
			t.Errorf("%v stamped %s, want the day's midnight %s", p.Tags, p.Time, day)
		}
		if _, isTag := p.Tags["user"]; isTag {
			t.Errorf("the login is a tag: %v", p.Tags)
		}
		if p.Tags["full_name"] != "octocat/hello-world" || p.Fields["contributors"] != 1 {
			t.Errorf("row %v %v", p.Tags, p.Fields)
		}
	}
	checkContributorRows(t, points)
	if calls := f.calls(contributorsPath); len(calls) != 1 || calls[0].Query["per_page"] != "100" {
		t.Errorf("the list was asked %d times: %v", len(calls), calls)
	}
}

// checkContributorRows holds the fixture's three kinds of row to what each
// says: the account's own, an app's and a person's.
func checkContributorRows(t *testing.T, points []sink.Point) {
	t.Helper()
	// Compared with the configured login whatever its case, which GitHub
	// does not keep apart.
	own := find(t, points, "gh_contributor", map[string]string{"contributor": "1"})
	if own.Fields["own"] != true || own.Fields["bot"] != false || own.Fields["login"] != "octocat" ||
		fieldInt(t, own, "contributions") != 1338 || own.Fields["url"] != "https://github.com/octocat" {
		t.Errorf("the account's own row = %v", own.Fields)
	}
	bot := find(t, points, "gh_contributor", map[string]string{"contributor": "49699333"})
	if bot.Fields["bot"] != true || bot.Fields["own"] != false || bot.Fields["login"] != "dependabot[bot]" ||
		bot.Fields["url"] != "https://github.com/apps/dependabot" {
		t.Errorf("an app's row = %v", bot.Fields)
	}
	person := find(t, points, "gh_contributor", map[string]string{"contributor": "2"})
	if person.Fields["bot"] != false || person.Fields["own"] != false || fieldInt(t, person, "contributions") != 2 {
		t.Errorf("a person's row = %v", person.Fields)
	}
}

// TestAForkHasNoContributorsOfItsOwn: a fork's list is its upstream's, and
// none of it is asked for.
func TestAForkHasNoContributorsOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	f.file(contributorsPath, "repo_contributors.json")
	fork := testRepo
	fork.Fork = true
	points, err := RepoActivity{Login: "octocat"}.Collect(ctx(t), f.Client, fork, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(byMeasurement(points)["gh_contributor"]); n != 0 {
		t.Errorf("a fork wrote %d contributors", n)
	}
	if n := len(f.calls(contributorsPath)); n != 0 {
		t.Errorf("a fork's contributors were asked for %d times", n)
	}
}

// TestAnEmptyRepositoryHasNoContributors: GitHub answers a repository with
// no commits 204 with no body, which is no row and no failure.
func TestAnEmptyRepositoryHasNoContributors(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	f.handle(contributorsPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	points, err := RepoActivity{Login: "octocat"}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("a 204 is not a failure: %v", err)
	}
	if n := len(byMeasurement(points)["gh_contributor"]); n != 0 {
		t.Errorf("an empty repository wrote %d contributors", n)
	}
	wantMeasurements(t, points, "gh_commits_week", "gh_commit_punchcard", "gh_workflow")
}

// TestAHistoryTooLargeToListIsRefusedOnceADay: GitHub answers 403 for a
// repository whose history is too large to list contributors. It is nothing
// here, the other reads keep their rows, and the refusal is not asked again
// within the day, since a 403 carries no ETag and is charged every time.
func TestAHistoryTooLargeToListIsRefusedOnceADay(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	f.status(contributorsPath, http.StatusForbidden,
		"The history or contributor list is too large to list contributors for this repository via the API.")
	refusals := &Refusals{}
	collector := RepoActivity{Login: "octocat", Refusals: refusals}
	for range 2 {
		points, err := collector.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatalf("a 403 is skipped: %v", err)
		}
		if n := len(byMeasurement(points)["gh_contributor"]); n != 0 {
			t.Errorf("a refused list wrote %d contributors", n)
		}
		wantMeasurements(t, points, "gh_commits_week", "gh_commit_punchcard", "gh_workflow")
	}
	if n := len(f.calls(contributorsPath)); n != 1 {
		t.Errorf("a refused list was asked %d times in a day, want 1", n)
	}
}

// TestASweepReadsTheFirstHundredContributorsAndABackfillReadsThemAll: the
// list is ordered by commits, so the first page is the hundred who wrote the
// most; a backfill pages to the end.
func TestASweepReadsTheFirstHundredContributorsAndABackfillReadsThemAll(t *testing.T) {
	t.Parallel()
	page := func(from, n int) string {
		var b strings.Builder
		b.WriteString("[")
		for i := range n {
			if i > 0 {
				b.WriteString(",")
			}
			id := from + i
			fmt.Fprintf(&b, `{"login":"person%d","id":%d,"type":"User","contributions":1,"html_url":"https://github.com/person%d"}`, id, id, id)
		}
		b.WriteString("]")
		return b.String()
	}
	for _, tc := range []struct {
		name  string
		walk  Walk
		rows  int
		pages int
	}{
		{"sweep", Walk{}, 100, 1},
		{"backfill", Unbounded, 130, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			repoActivityRoutes(f)
			f.handle(contributorsPath, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					_, _ = io.WriteString(w, page(1100, 30))
					return
				}
				_, _ = io.WriteString(w, page(1000, 100))
			})
			points, err := RepoActivity{Login: "octocat", Walk: tc.walk}.Collect(ctx(t), f.Client, testRepo, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if n := len(byMeasurement(points)["gh_contributor"]); n != tc.rows {
				t.Errorf("got %d contributors, want %d", n, tc.rows)
			}
			if n := len(f.calls(contributorsPath)); n != tc.pages {
				t.Errorf("asked %d pages, want %d", n, tc.pages)
			}
		})
	}
}

// TestABackfillThatFailsPastThePageItReadKeepsThoseContributors pins what a
// failure on the contributors list's second page hands back: the first
// page's rows with the error, as every walk that fails does, and not the
// error alone, which threw away a hundred rows already in hand.
func TestABackfillThatFailsPastThePageItReadKeepsThoseContributors(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	var b strings.Builder
	b.WriteString("[")
	for i := range 100 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"login":"person%d","id":%d,"type":"User","contributions":1,"html_url":"https://github.com/person%d"}`, i, 1000+i, i)
	}
	b.WriteString("]")
	f.handle(contributorsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, b.String())
	})
	points, err := RepoActivity{Login: "octocat", Walk: Unbounded}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil {
		t.Fatal("a 500 on the second page must be returned")
	}
	if n := len(byMeasurement(points)["gh_contributor"]); n != 100 {
		t.Errorf("got %d contributors with the error, want the first page's 100", n)
	}
	if n := len(byMeasurement(points)["gh_commits_week"]); n == 0 {
		t.Error("the weeks read before the contributors list were dropped")
	}
}

func TestDiscussions(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var gotVars map[string]any
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		gotVars = vars
		if !strings.Contains(query, "discussions(") {
			t.Errorf("query does not ask for discussions:\n%s", query)
		}
		f.write(w, "graphql_discussions.json")
	})
	points, err := Discussions{First: 25}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if gotVars["owner"] != "octocat" || gotVars["name"] != "hello-world" || gotVars["first"] != float64(25) {
		t.Errorf("variables = %v", gotVars)
	}
	discussions := only(t, points, "gh_discussion")
	if len(discussions) != 2 {
		t.Fatalf("got %d discussions, want 2", len(discussions))
	}
	answered := find(t, points, "gh_discussion", map[string]string{"category": "Q&A"})
	if answered.Fields["author_login"] != "erin" || answered.Fields["has_answer"] != true {
		t.Errorf("answered discussion = %v %v", answered.Tags, answered.Fields)
	}
	// The answer comes after the date the row carries, so as a tag it
	// opened a second series at the same instant the day it was chosen.
	if _, isTag := answered.Tags["answered"]; isTag {
		t.Error("answered must be a field, not a tag")
	}
	if hasField(answered, "answered") {
		t.Error("the demoted flag must not reuse the old tag's column name")
	}
	if fieldInt(t, answered, "seconds_to_answer") != int64(4.5*3600) || fieldInt(t, answered, "upvotes") != 3 {
		t.Errorf("answered fields = %v", answered.Fields)
	}
	if want := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC); !answered.Time.Equal(want) {
		t.Errorf("discussion stamped %s, want createdAt %s", answered.Time, want)
	}
	idea := find(t, points, "gh_discussion", map[string]string{"category": "Ideas"})
	if idea.Fields["author_login"] != "(ghost)" || idea.Fields["has_answer"] != false || hasField(idea, "seconds_to_answer") {
		t.Errorf("idea = %v %v", idea.Tags, idea.Fields)
	}
}

// TestDiscussionsHonourTheCommentAndReplyPages checks the two knobs that,
// with First, are the whole cost of the query: measured on 2026-09-11 the
// 50/20/20 shape costs eleven points on a repository with no discussions and
// the 10/10/10 one costs one. Both have to be variables, because a literal
// in the query text is a page size the runner cannot choose per sweep.
func TestDiscussionsHonourTheCommentAndReplyPages(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var gotVars map[string]any
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		gotVars = vars
		for _, want := range []string{"comments(first: $comments)", "replies(first: $replies)"} {
			if !strings.Contains(query, want) {
				t.Errorf("the query does not page by %s:\n%s", want, query)
			}
		}
		f.write(w, "graphql_discussions.json")
	})
	if _, err := (Discussions{First: 10, Comments: 7, Replies: 3}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if gotVars["first"] != float64(10) || gotVars["comments"] != float64(7) || gotVars["replies"] != float64(3) {
		t.Errorf("variables = %v, want first 10, comments 7, replies 3", gotVars)
	}
	// The zero value keeps the shape the backfill and the probe rely on.
	if _, err := (Discussions{}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if gotVars["first"] != float64(50) || gotVars["comments"] != float64(20) || gotVars["replies"] != float64(20) {
		t.Errorf("default variables = %v, want 50, 20 and 20", gotVars)
	}
}

// TestDiscussionsCommentsCarryTheSameContextAsTheAccountWalk is the check that
// gh_discussion_comment has one shape.
//
// Two collectors write that measurement: this one, over the account's own
// repositories, and Outbound's walk over everything the account wrote
// anywhere. Extending one query and not the other would publish the thread's
// context on half the rows and zero-valued fields on the rest.
func TestDiscussionsCommentsCarryTheSameContextAsTheAccountWalk(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		for _, field := range []string{"answerChosenBy", "answer {", "closed", "stateReason", "isAnswerable"} {
			if !strings.Contains(query, field) {
				t.Errorf("query does not ask for %s:\n%s", field, query)
			}
		}
		f.write(w, "graphql_discussions_answered.json")
	})
	// Private, so the visibility the account walk reads off each comment's
	// repository is seen coming from the listing that found this one.
	private := testRepo
	private.Private = true
	points, err := Discussions{Login: "octocat"}.Collect(ctx(t), f.Client, private, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	comments := only(t, points, "gh_discussion_comment")
	if len(comments) != 3 {
		t.Fatalf("got %d comments, want two comments and one reply", len(comments))
	}
	checkEveryCommentCarriesTheThread(t, comments)
	for _, c := range comments {
		if c.Fields["private"] != true {
			t.Errorf("comment %s in a private repository: private = %v", c.Tags["comment"], c.Fields["private"])
		}
	}
	// The account's own comment lost the thread: it is not the answer, and
	// only discussion_answered tells that apart from nobody answering.
	mine := find(t, points, "gh_discussion_comment", map[string]string{"comment": "9724102"})
	if fieldInt(t, mine, "answers") != 0 || mine.Fields["author_login"] != "octocat" || mine.Tags["own"] != "true" {
		t.Errorf("own comment = %v %v", mine.Tags, mine.Fields)
	}
	reply := find(t, points, "gh_discussion_comment", map[string]string{"comment": "9724110"})
	if reply.Tags["is_reply"] != "true" || fieldInt(t, reply, "reply_to") != 9724102 {
		t.Errorf("reply = %v %v", reply.Tags, reply.Fields)
	}

	// The thread's own row keeps what closing says, which answering does not.
	thread := only(t, points, "gh_discussion")[0]
	if thread.Fields["closed"] != true || thread.Fields["state_reason"] != "RESOLVED" {
		t.Errorf("discussion = %v", thread.Fields)
	}
	if fieldInt(t, thread, "seconds_to_close") != 3*86400 || fieldInt(t, thread, "seconds_to_answer") != 2*86400 {
		t.Errorf("discussion = %v", thread.Fields)
	}
}

// checkEveryCommentCarriesTheThread reads the thread's own state off every row
// of the answered fixture, the answer and the reply included.
func checkEveryCommentCarriesTheThread(t *testing.T, comments []sink.Point) {
	t.Helper()
	for _, c := range comments {
		if c.Fields["discussion_answered"] != true || c.Fields["answered_by"] != "mvandervoord" {
			t.Errorf("comment %s = %v", c.Tags["comment"], c.Fields)
		}
		if c.Fields["answer_chosen_by"] != "lapo4719" || c.Fields["category"] != "Q&A" {
			t.Errorf("comment %s = %v", c.Tags["comment"], c.Fields)
		}
		if c.Fields["discussion_answerable"] != true {
			t.Errorf("comment %s sits in a Q&A category: %v", c.Tags["comment"], c.Fields)
		}
		if c.Fields["discussion_closed"] != true || c.Fields["state_reason"] != "RESOLVED" {
			t.Errorf("comment %s = %v", c.Tags["comment"], c.Fields)
		}
		if fieldInt(t, c, "seconds_to_answer") != 2*86400 || fieldInt(t, c, "seconds_to_close") != 3*86400 {
			t.Errorf("comment %s = %v", c.Tags["comment"], c.Fields)
		}
	}
}

func TestDiscussionsSwitchedOffIsNotAnError(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_, _ = w.Write([]byte(`{"data":{"repository":null},"errors":[{"type":"FORBIDDEN","message":"Discussions are not enabled"}]}`))
	})
	points, err := Discussions{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil || len(points) != 0 {
		t.Errorf("err=%v points=%d, want nil and none", err, len(points))
	}
}

func TestDiscussionsWalkByCursorDuringABackfill(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var calls []map[string]any
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, vars map[string]any) {
		calls = append(calls, vars)
		var page map[string]any
		mustUnmarshal(t, fixture(t, "graphql_discussions.json"), &page)
		conn := page["data"].(map[string]any)["repository"].(map[string]any)["discussions"].(map[string]any)
		if vars["after"] == nil {
			conn["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "disc-cursor-1"}
		} else {
			conn["pageInfo"] = map[string]any{"hasNextPage": false, "endCursor": "disc-cursor-2"}
		}
		_, _ = w.Write(mustMarshal(t, page))
	})
	points, err := Discussions{Walk: Unbounded}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if len(calls) != 2 || calls[1]["after"] != "disc-cursor-1" {
		t.Errorf("calls = %v, want a second query carrying the cursor", calls)
	}
	if len(points) != 4 {
		t.Errorf("got %d discussions over two pages, want 4", len(points))
	}
}

func TestDiscussionsRateLimitIsReported(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`))
	})
	_, err := Discussions{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMITED") {
		t.Fatalf("err = %v, want the rate limit reported", err)
	}
}

// TestAForksStatisticsAreTheAccountsAlone: a fork's weekly commits are the
// owner's, the account's, since "all" is its upstream's history synced in,
// and a fork writes no punch card, which GitHub does not split by author and
// which is its upstream's whole life.
func TestAForksStatisticsAreTheAccountsAlone(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	repoActivityRoutes(f)
	fork := testRepo
	fork.Fork = true
	points, err := RepoActivity{}.Collect(ctx(t), f.Client, fork, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(byMeasurement(points)["gh_commit_punchcard"]); n != 0 {
		t.Errorf("a fork wrote %d punch card cells", n)
	}
	if n := len(f.calls("/repos/octocat/hello-world/stats/punch_card")); n != 0 {
		t.Errorf("a fork's punch card was asked for %d times", n)
	}
	weeks := only(t, points, "gh_commits_week")
	differ := 0
	for _, w := range weeks {
		if w.Fields["commits"] != w.Fields["owner_commits"] {
			differ++
		}
	}
	if differ != 0 {
		t.Errorf("%d of a fork's weeks count commits that are not the owner's", differ)
	}
}
