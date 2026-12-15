package collect

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// commitRepoJSON is one repository of a commit breakdown: days commit days of
// one commit each from start onwards, the first page of them, and whether more
// follow at the shared cursor.
func commitRepoJSON(name string, total int, start time.Time, days int, more bool, cursor string) map[string]any {
	nodes := make([]any, 0, days)
	for i := range days {
		nodes = append(nodes, map[string]any{
			"occurredAt": start.AddDate(0, 0, i).Format("2006-01-02") + "T08:00:00Z", "commitCount": 1,
		})
	}
	return map[string]any{
		"repository": map[string]any{"nameWithOwner": name, "isPrivate": false},
		"contributions": map[string]any{
			"totalCount": total,
			"pageInfo":   map[string]any{"hasNextPage": more, "endCursor": cursor},
			"nodes":      nodes,
		},
	}
}

// pagedAccount is a fake GitHub for the account family whose commit days run
// past their first page: the account fixture with first as its commit
// breakdown, and pages answering the commit pages query by its cursor.
type pagedAccount struct {
	f     *fixtureServer
	first []any
	pages func(vars map[string]any) (body string, status int)

	mu          sync.Mutex
	accountVars map[string]any
	pageVars    []map[string]any
}

func newPagedAccount(t *testing.T, first []any, pages func(vars map[string]any) (string, int)) *pagedAccount {
	t.Helper()
	p := &pagedAccount{f: newFixtureServer(t), first: first, pages: pages}
	p.f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		switch {
		case strings.Contains(query, "query commitPages("):
			p.mu.Lock()
			p.pageVars = append(p.pageVars, vars)
			p.mu.Unlock()
			body, status := p.pages(vars)
			if status == http.StatusBadGateway {
				gatewayGaveUp(w)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		case isShadesQuery(query):
			p.f.write(w, "graphql_contribution_shades.json")
		default:
			p.mu.Lock()
			p.accountVars = vars
			p.mu.Unlock()
			var page map[string]any
			mustUnmarshal(t, fixture(t, "graphql_account.json"), &page)
			user := page["data"].(map[string]any)["user"].(map[string]any)
			user["commitDays"] = map[string]any{"commitContributionsByRepository": p.first}
			_ = json.NewEncoder(w).Encode(page)
		}
	})
	p.f.file("/users/octocat", "user_profile.json")
	return p
}

// commitPageBody is a commit pages answer of the repositories given.
func commitPageBody(repos ...any) string {
	b, err := json.Marshal(map[string]any{"data": map[string]any{"user": map[string]any{
		"contributionsCollection": map[string]any{"commitContributionsByRepository": repos},
	}}})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// dayRows is the gh_contribution_day_repo rows of one repository, by date.
func dayRowsOf(points []sink.Point, name string) map[string]int64 {
	out := map[string]int64{}
	for _, p := range points {
		if p.Measurement == "gh_contribution_day_repo" && p.Tags["full_name"] == name {
			n, _ := p.Fields["commits"].(int)
			out[p.Time.Format("2006-01-02")] += int64(n)
		}
	}
	return out
}

// commitTotal is the gh_contribution_repo row of commits of one repository.
func commitTotal(t *testing.T, points []sink.Point, name string) sink.Point {
	t.Helper()
	return find(t, points, "gh_contribution_repo", map[string]string{"full_name": name, "kind": "commits"})
}

var pagedStart = time.Date(2025, 12, 20, 0, 0, 0, 0, time.UTC)

// TestEveryCommitDayOfABusyRepositoryIsRead: GraphQL lists a repository's
// commit days a hundred at a time, by a cursor every repository of the window
// shares, and up to 2.11.0 only the first hundred were read. The page after
// it is asked once for every repository that has more, of the very window
// the account query asked, and a repository that had no more is not touched.
func TestEveryCommitDayOfABusyRepositoryIsRead(t *testing.T) {
	t.Parallel()
	first := []any{
		commitRepoJSON("octocat/busy", 130, pagedStart, 100, true, "MTAw"),
		commitRepoJSON("octocat/busier", 160, pagedStart.AddDate(0, 0, 1), 100, true, "MTAw"),
		commitRepoJSON("octocat/quiet", 3, pagedStart, 3, false, "Mw"),
	}
	p := newPagedAccount(t, first, func(vars map[string]any) (string, int) {
		if vars["after"] != "MTAw" {
			t.Errorf("page asked after %v, want the shared cursor MTAw", vars["after"])
		}
		return commitPageBody(
			commitRepoJSON("octocat/busy", 130, pagedStart.AddDate(0, 0, 100), 30, false, "MTMw"),
			commitRepoJSON("octocat/busier", 160, pagedStart.AddDate(0, 0, 101), 60, false, "MTYw"),
			// A repository with no more days answers none after the cursor;
			// a day answered here anyway is not read.
			commitRepoJSON("octocat/quiet", 3, pagedStart.AddDate(0, 0, 200), 1, false, "MTAx"),
		), http.StatusOK
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), p.f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if len(p.pageVars) != 1 {
		t.Fatalf("asked %d pages, want the one page every repository with more shares", len(p.pageVars))
	}
	for _, v := range []string{"from", "to", "login"} {
		if p.pageVars[0][v] != p.accountVars[v] {
			t.Errorf("the page asked %s %v, the account query %v: the cursor is an offset into that window",
				v, p.pageVars[0][v], p.accountVars[v])
		}
	}
	from, to := trailingYear(testNow)
	if p.accountVars["from"] != from.Format(time.RFC3339) || p.accountVars["to"] != to.Format(time.RFC3339) {
		t.Errorf("the account asked %v to %v, want the trailing year %s to %s",
			p.accountVars["from"], p.accountVars["to"], from, to)
	}
	for name, want := range map[string]int{"octocat/busy": 130, "octocat/busier": 160, "octocat/quiet": 3} {
		if got := len(dayRowsOf(points, name)); got != want {
			t.Errorf("%s: %d days written, want %d", name, got, want)
		}
		total := commitTotal(t, points, name)
		if fieldInt(t, total, "commits_dated") != fieldInt(t, total, "commits") || fieldInt(t, total, "days") != int64(want) {
			t.Errorf("%s: %v, want every commit dated", name, total.Fields)
		}
	}
}

// TestCommitPagesThatDisagreeStopTheWalk: the cursor being one offset for
// every repository is measured, not documented. Two repositories naming two
// cursors are not paged at either, and the first page goes out with the
// failure.
func TestCommitPagesThatDisagreeStopTheWalk(t *testing.T) {
	t.Parallel()
	first := []any{
		commitRepoJSON("octocat/busy", 130, pagedStart, 100, true, "MTAw"),
		commitRepoJSON("octocat/other", 150, pagedStart, 100, true, "OTk"),
	}
	p := newPagedAccount(t, first, func(map[string]any) (string, int) {
		t.Error("a page was asked at a cursor two repositories disagree on")
		return commitPageBody(), http.StatusOK
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), p.f.Client, testNow)
	if err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("err = %v, want the cursors that disagree", err)
	}
	if got := len(dayRowsOf(points, "octocat/busy")); got != 100 {
		t.Errorf("%d days written, want the first page's 100 with the failure", got)
	}
	if total := commitTotal(t, points, "octocat/busy"); fieldInt(t, total, "commits_dated") != 100 {
		t.Errorf("commits_dated = %v, want the 100 the first page dated", total.Fields["commits_dated"])
	}
}

// TestACommitPageGitHubGivesUpOnIsAskedSmaller: a page that meets GitHub's
// timeout is asked again at half the size on the same cursor, which an offset
// is valid at whatever the size, and the next page starts where it ended.
func TestACommitPageGitHubGivesUpOnIsAskedSmaller(t *testing.T) {
	t.Parallel()
	first := []any{commitRepoJSON("octocat/busy", 160, pagedStart, 100, true, "MTAw")}
	p := newPagedAccount(t, first, func(vars map[string]any) (string, int) {
		size := int(vars["first"].(float64))
		switch {
		case size == 100:
			return "", http.StatusBadGateway
		case vars["after"] == "MTAw":
			return commitPageBody(commitRepoJSON("octocat/busy", 160, pagedStart.AddDate(0, 0, 100), size, true, "MTUw")), http.StatusOK
		case vars["after"] == "MTUw":
			return commitPageBody(commitRepoJSON("octocat/busy", 160, pagedStart.AddDate(0, 0, 150), 10, false, "MTYw")), http.StatusOK
		}
		t.Errorf("page asked %v", vars)
		return commitPageBody(), http.StatusOK
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), p.f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	for _, v := range p.pageVars {
		asked = append(asked, fmt.Sprintf("%v@%v", v["after"], v["first"]))
	}
	if strings.Join(asked, " ") != "MTAw@100 MTAw@50 MTUw@50" {
		t.Errorf("pages asked %v, want 100 refused, then 50 on the same cursor, then the next at 50", asked)
	}
	if got := len(dayRowsOf(points, "octocat/busy")); got != 160 {
		t.Errorf("%d days written, want 160", got)
	}
}

// TestACommitPageThatFailsKeepsWhatWasRead: the rows are dated, so the next
// pass writes what a failure left out; this one writes the first page and
// hands the failure up.
func TestACommitPageThatFailsKeepsWhatWasRead(t *testing.T) {
	t.Parallel()
	first := []any{commitRepoJSON("octocat/busy", 130, pagedStart, 100, true, "MTAw")}
	p := newPagedAccount(t, first, func(map[string]any) (string, int) {
		return accountInternalError, http.StatusOK
	})
	points, err := Account{Login: "octocat"}.Collect(ctx(t), p.f.Client, testNow)
	if err == nil {
		t.Fatal("a failed page is a failure")
	}
	if got := len(dayRowsOf(points, "octocat/busy")); got != 100 {
		t.Errorf("%d days written, want the first page's 100", got)
	}
	if len(only(t, points, "gh_account")) != 1 || len(only(t, points, "gh_contribution_day")) == 0 {
		t.Error("the rest of the account went missing with the page")
	}
}

// splitBreakdown answers a window's commit breakdown the way GitHub would for
// an account with one commit day per repository per day in 2026: every
// repository whose day falls inside the window asked, at most a hundred of
// them, the rest left out. Repository i commits three times on day i of the
// year and on no other.
func splitBreakdown(from, to time.Time) []any {
	var repos []any
	for day := from.UTC().Truncate(24 * time.Hour); !day.After(to); day = day.AddDate(0, 0, 1) {
		at := day.Add(8 * time.Hour)
		if at.Before(from) || at.After(to) || day.Year() != 2026 {
			continue
		}
		name := fmt.Sprintf("octocat/r%03d", day.YearDay())
		repos = append(repos, map[string]any{
			"repository": map[string]any{"nameWithOwner": name, "isPrivate": false},
			"contributions": map[string]any{
				"totalCount": 3,
				"pageInfo":   map[string]any{"hasNextPage": false, "endCursor": "MQ"},
				"nodes":      []any{map[string]any{"occurredAt": at.Format(time.RFC3339), "commitCount": 3}},
			},
		})
	}
	if len(repos) > maxContributionRepos {
		repos = repos[:maxContributionRepos]
	}
	return repos
}

// TestAWindowAtAHundredRepositoriesIsAskedInHalves: past a hundred
// repositories GitHub leaves the least active of a window out, with no error.
// The commit days are then asked in halves, each in halves again while it
// still names a hundred, down to a month, so every day is dated once; the
// totals stay the whole window's, and the loss is said once.
func TestAWindowAtAHundredRepositoriesIsAskedInHalves(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var mu sync.Mutex
	var windows []string
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		if !strings.Contains(query, "query commitPages(") {
			t.Errorf("unexpected query %s", query)
			return
		}
		from, _ := time.Parse(time.RFC3339, vars["from"].(string))
		to, _ := time.Parse(time.RFC3339, vars["to"].(string))
		mu.Lock()
		windows = append(windows, vars["from"].(string)+" "+vars["to"].(string))
		mu.Unlock()
		_, _ = w.Write([]byte(commitPageBody(splitBreakdown(from, to)...)))
	})
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	var first commitContributionRepos
	mustUnmarshal(t, mustJSON(t, splitBreakdown(from, to)), &first)
	var warned []string
	warn := func(msg string, args ...any) { warned = append(warned, fmt.Sprint(append([]any{msg}, args...)...)) }
	repos, beyond, err := commitDaysOf(ctx(t), f.Client, "octocat", commitWindow{from, to, "2026"}, first, warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "100 repositories") {
		t.Errorf("warned %v, want the ceiling said once", warned)
	}
	if len(repos) != maxContributionRepos {
		t.Errorf("%d repositories with a total, want the hundred the whole window listed", len(repos))
	}
	days := map[string]int{}
	for _, r := range append(repos, beyond...) {
		for _, n := range r.Contributions.Nodes {
			days[r.Repository.NameWithOwner+" "+n.OccurredAt] += n.CommitCount
		}
	}
	if len(days) != 365 {
		t.Errorf("%d repository days dated, want every one of the 365", len(days))
	}
	for day, n := range days {
		if n != 3 {
			t.Errorf("%s counted %d, want 3: a day is in one half only", day, n)
		}
	}
	for _, w := range windows {
		parts := strings.Fields(w)
		a, _ := time.Parse(time.RFC3339, parts[0])
		b, _ := time.Parse(time.RFC3339, parts[1])
		if b.Sub(a) < 15*24*time.Hour {
			t.Errorf("window %s asked, past the month a window is split down to", w)
		}
	}
	points := commitDayPoints(append(repos, beyond...), "octocat")
	seen := map[string]bool{}
	for _, p := range points {
		id := sink.Identity(p)
		if seen[id] {
			t.Errorf("row %s written twice", id)
		}
		seen[id] = true
	}
}

// mustJSON is v as JSON.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestHistoryPagesEachYearByItsOwnBounds: the history family pages a year's
// commit days and its creations the same way, at the year's bounds, which are
// the window its cursors are offsets into.
func TestHistoryPagesEachYearByItsOwnBounds(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var mu sync.Mutex
	var pages, created []map[string]any
	year := func(vars map[string]any) string {
		return fmt.Sprint(vars["from"])[:4]
	}
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(query, "query commitPages("):
			pages = append(pages, vars)
			start, _ := time.Parse(time.RFC3339, vars["from"].(string))
			_, _ = w.Write([]byte(commitPageBody(commitRepoJSON("octocat/busy", 110, start.AddDate(0, 0, 100), 10, false, "MTEw"))))
		case strings.Contains(query, "query createdPages("):
			created = append(created, vars)
			_, _ = w.Write([]byte(`{"data":{"user":{"contributionsCollection":{"repositoryContributions":{` +
				`"totalCount":2,"pageInfo":{"hasNextPage":false,"endCursor":"Mg"},"nodes":[` +
				`{"occurredAt":"` + year(vars) + `-06-01T10:00:00Z","repository":{"nameWithOwner":"octocat/second","isFork":true,"isPrivate":false}}]}}}}}`))
		case isHistoryQuery(query):
			start, _ := time.Parse(time.RFC3339, vars["from"].(string))
			b, _ := json.Marshal(map[string]any{"data": map[string]any{"user": map[string]any{
				"contributionsCollection": map[string]any{
					"totalCommitContributions": 110,
					"commitContributionsByRepository": []any{
						commitRepoJSON("octocat/busy", 110, start, 100, true, "MTAw"),
					},
					"repositoryContributions": map[string]any{
						"totalCount": 2, "pageInfo": map[string]any{"hasNextPage": true, "endCursor": "MQ"},
						"nodes": []any{map[string]any{
							"occurredAt": year(vars) + "-02-01T10:00:00Z",
							"repository": map[string]any{"nameWithOwner": "octocat/first", "isFork": false, "isPrivate": true},
						}},
					},
				},
			}}})
			_, _ = w.Write(b)
		default:
			t.Errorf("unexpected query %s", query)
		}
	})
	points, err := History{Login: "octocat", From: 2025}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || len(created) != 2 {
		t.Fatalf("asked %d commit pages and %d creation pages, want one of each a year", len(pages), len(created))
	}
	for i, y := range []string{"2025", "2026"} {
		from, to := calendarYear(2025 + i)
		for _, v := range []map[string]any{pages[i], created[i]} {
			if v["from"] != from.Format(time.RFC3339) || v["to"] != to.Format(time.RFC3339) {
				t.Errorf("%s page asked %v to %v, want the year's bounds", y, v["from"], v["to"])
			}
		}
		if created[i]["after"] != "MQ" {
			t.Errorf("%s creations asked after %v, want MQ", y, created[i]["after"])
		}
	}
	if got := len(dayRowsOf(points, "octocat/busy")); got != 220 {
		t.Errorf("%d days of the busy repository, want 110 in each year", got)
	}
	rows := only(t, points, "gh_repo_created")
	if len(rows) != 4 {
		t.Fatalf("got %d creations, want two a year", len(rows))
	}
	fork := find(t, points, "gh_repo_created", map[string]string{"full_name": "octocat/second", "fork": "true"})
	if fork.Tags["user"] != "octocat" || fork.Fields["private"] != false {
		t.Errorf("creation = %v %v", fork.Tags, fork.Fields)
	}
}

// TestOneCreationIsOneRowWhicheverFamilyWroteIt: the account and history both
// write gh_repo_created, from the same connection of two windows, so one
// creation has to come out of both as one identity, also when targets.user
// is spelled in another case than GitHub's login, which the account family
// tags with.
func TestOneCreationIsOneRowWhicheverFamilyWroteIt(t *testing.T) {
	t.Parallel()
	var created createdRepos
	mustUnmarshal(t, []byte(`{"nodes":[{"occurredAt":"2026-03-10T09:12:00Z",`+
		`"repository":{"nameWithOwner":"octocat/new-thing","isFork":false,"isPrivate":true}}]}`), &created)
	account, history := accountServer(t), newFixtureServer(t)
	history.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"user": map[string]any{
			"login":                   "octocat",
			"contributionsCollection": map[string]any{"repositoryContributions": created},
		}}})
		_, _ = w.Write(b)
	})
	fromAccount, err := Account{Login: "octocat"}.Collect(ctx(t), account.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	fromHistory, err := History{Login: "OctoCat", From: 2026}.Collect(ctx(t), history.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	a := only(t, fromAccount, "gh_repo_created")
	h := only(t, fromHistory, "gh_repo_created")
	if len(a) != 1 || len(h) != 1 || sink.Identity(a[0]) != sink.Identity(h[0]) {
		t.Fatalf("account %v, history %v: want one identity", a, h)
	}
	if fmt.Sprint(a[0].Fields) != fmt.Sprint(h[0].Fields) {
		t.Errorf("account wrote %v, history %v", a[0].Fields, h[0].Fields)
	}
}

// TestCreationPagesAreFollowedOnce: past a hundred creations in a window the
// next page is asked by its cursor, once, and a page that names no more ends
// the walk.
func TestCreationPagesAreFollowedOnce(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var asked []map[string]any
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		asked = append(asked, vars)
		_, _ = w.Write([]byte(`{"data":{"user":{"contributionsCollection":{"repositoryContributions":{` +
			`"totalCount":2,"pageInfo":{"hasNextPage":false,"endCursor":"Mg"},"nodes":[` +
			`{"occurredAt":"2026-06-01T10:00:00Z","repository":{"nameWithOwner":"octocat/b","isFork":false,"isPrivate":false}}]}}}}}`))
	})
	var first createdRepos
	mustUnmarshal(t, []byte(`{"totalCount":2,"pageInfo":{"hasNextPage":true,"endCursor":"MQ"},"nodes":[`+
		`{"occurredAt":"2026-02-01T10:00:00Z","repository":{"nameWithOwner":"octocat/a","isFork":false,"isPrivate":false}}]}`), &first)
	from, to := trailingYear(testNow)
	got, err := moreCreated(ctx(t), f.Client, "octocat", from, to, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0]["after"] != "MQ" || len(got.Nodes) != 2 {
		t.Errorf("asked %v, read %d creations, want one page after MQ and both", asked, len(got.Nodes))
	}
}

// TestACommitPageThatAlwaysTimesOutIsHandedUp: a page GitHub gives up on at
// every size is asked smaller down to the floor and the timeout handed up
// with the first page, never read as the end of the days.
func TestACommitPageThatAlwaysTimesOutIsHandedUp(t *testing.T) {
	t.Parallel()
	first := []any{commitRepoJSON("octocat/busy", 160, pagedStart, 100, true, "MTAw")}
	p := newPagedAccount(t, first, func(map[string]any) (string, int) { return "", http.StatusBadGateway })
	points, err := Account{Login: "octocat"}.Collect(ctx(t), p.f.Client, testNow)
	if _, tooLarge := errors.AsType[*ghapi.TooLargeError](err); !tooLarge {
		t.Fatalf("err = %v, want GitHub's timeout handed up", err)
	}
	var sizes []string
	for _, v := range p.pageVars {
		sizes = append(sizes, fmt.Sprint(v["first"]))
	}
	if strings.Join(sizes, " ") != "100 50 25 12 6" {
		t.Errorf("asked at %v, want each half down to the floor", sizes)
	}
	if got := len(dayRowsOf(points, "octocat/busy")); got != 100 {
		t.Errorf("%d days written, want the first page's 100", got)
	}
}
