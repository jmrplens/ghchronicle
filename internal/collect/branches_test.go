package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// branchRepos are the two repositories graphql_branches.json was captured
// from, in the alias order the fixture uses.
var branchRepos = []Repo{
	{Owner: "jmrplens", Name: "jmrp.io", FullName: "jmrplens/jmrp.io"},
	{Owner: "jmrplens", Name: "Cloudflare-DNS-Updater", FullName: "jmrplens/Cloudflare-DNS-Updater"},
}

func TestBranches(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var queries []string
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		queries = append(queries, query)
		f.write(w, "graphql_branches.json")
	})

	points, err := Branches{Repos: branchRepos}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_branch")

	// Two repositories in one query, which is the whole point of the alias
	// form: the nested form of the same question was measured at cost 101.
	if len(queries) != 1 {
		t.Fatalf("%d queries for 2 repositories, want 1", len(queries))
	}
	if strings.Contains(queries[0], "associatedPullRequests") {
		t.Error("the pull request connection turns cost 1 into cost 14; the join belongs in the panel")
	}
	if !strings.Contains(queries[0], `refPrefix: "refs/heads/"`) {
		t.Errorf("query does not ask for heads: %s", queries[0])
	}
	if !strings.Contains(queries[0], `refs(refPrefix: "refs/heads/", first: 100) {`) {
		t.Error("refs orderBy does not order heads, measured; the client sorts instead")
	}

	if got := len(only(t, points, "gh_branch")); got != 6 {
		t.Errorf("got %d branch rows, want 4 + 2", got)
	}
	checkBranchIdentity(t, points)
	checkBranchTipAge(t, points)
}

// checkBranchIdentity is the assertion the measurement exists for: every
// branch has to survive as its own row. The name is a tag because it is the
// identity, exactly as gh_pull_request tags its number; with the name in a
// field the four branches of jmrp.io share one series at one timestamp and
// InfluxDB keeps whichever was written last.
func checkBranchIdentity(t *testing.T, points []sink.Point) {
	t.Helper()
	seen := map[string]bool{}
	for _, p := range points {
		if p.Measurement != "gh_branch" {
			continue
		}
		// The series key is everything up to the first space of the line:
		// measurement and tag set, which is what InfluxDB keys a point by
		// together with its timestamp.
		key, _, _ := strings.Cut(sink.LineProtocol(p), " ")
		if seen[key] {
			t.Errorf("two branches share the series %q, so one of them is lost", key)
		}
		seen[key] = true
		if hasField(p, "branch") {
			t.Error("branch is a tag and must not also be a field: InfluxDB rejects the batch")
		}
	}
	def := find(t, points, "gh_branch", map[string]string{"repo": "jmrp.io", "branch": "main"})
	if def.Tags["is_default"] != "true" {
		t.Errorf("main is the default branch of jmrp.io: %v", def.Tags)
	}
	side := find(t, points, "gh_branch", map[string]string{"repo": "jmrp.io", "branch": "chore/deps-update"})
	if side.Tags["is_default"] != "false" {
		t.Errorf("is_default has to be written on every row, not only the default one: %v", side.Tags)
	}
	if side.Fields["oid"] != "94f0e6c2b850736885f8e3f1a66fb5ba35bbee4f" {
		t.Errorf("oid = %v", side.Fields["oid"])
	}
	if fieldInt(t, side, "branches") != 1 {
		t.Errorf("branches = %v", side.Fields)
	}
}

// checkBranchTipAge reads the number the measurement is for: how long a branch
// has been sitting there. Cloudflare-DNS-Updater's fix branch was last
// committed to on 2026-05-09, which is 122 days before testNow.
func checkBranchTipAge(t *testing.T, points []sink.Point) {
	t.Helper()
	stale := find(t, points, "gh_branch", map[string]string{
		"repo": "Cloudflare-DNS-Updater", "branch": "fix/prefer-local-ipv6-fallback",
	})
	if got := fieldInt(t, stale, "days_since_commit"); got != 122 {
		t.Errorf("days_since_commit = %d, want 122", got)
	}
	// An inventory row is stamped at the start of the UTC day, not at the
	// commit it points at: the tip moves and the branch is deleted, so a row
	// dated at the commit would scatter one branch across the year.
	day := startOfDay(testNow)
	for _, p := range only(t, points, "gh_branch") {
		if !p.Time.Equal(day) {
			t.Fatalf("branch %s stamped %s, want the start of the day %s", p.Tags["branch"], p.Time, day)
		}
	}
}

func TestBranchesBatchesAndSurvivesAMissingRepository(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var queries []string
	// r1 of any batch is a repository that was renamed away: GraphQL answers
	// 200 with an errors array, which the client reports as an error for the
	// whole query. The collector has to halve and keep the others.
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		queries = append(queries, query)
		data := map[string]any{}
		aliases := 0
		for strings.Contains(query, fmt.Sprintf(" r%d:", aliases)) {
			aliases++
		}
		body := map[string]any{"data": data}
		for i := range aliases {
			if strings.Contains(query, fmt.Sprintf(`r%d: repository(owner: "octocat", name: "gone")`, i)) {
				data[fmt.Sprintf("r%d", i)] = nil
				body["errors"] = []any{map[string]string{
					"type":    "NOT_FOUND",
					"message": "Could not resolve to a Repository with the name 'octocat/gone'.",
				}}
				continue
			}
			data[fmt.Sprintf("r%d", i)] = map[string]any{
				"defaultBranchRef": map[string]string{"name": "main"},
				"refs": map[string]any{"totalCount": 1, "nodes": []any{
					map[string]any{"name": "main", "target": map[string]string{
						"oid": "abc123", "committedDate": "2026-09-01T00:00:00Z",
					}},
				}},
			}
		}
		_ = json.NewEncoder(w).Encode(body)
	})

	repos := []Repo{
		{Owner: "octocat", Name: "a", FullName: "octocat/a"},
		{Owner: "octocat", Name: "gone", FullName: "octocat/gone"},
		{Owner: "octocat", Name: "b", FullName: "octocat/b"},
		{Owner: "octocat", Name: "c", FullName: "octocat/c"},
	}
	points, err := Branches{Repos: repos, Batch: 4}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	// Three of the four repositories still produce their row.
	if got := len(only(t, points, "gh_branch")); got != 3 {
		t.Errorf("got %d rows, want one for each repository that still exists", got)
	}
	for _, name := range []string{"a", "b", "c"} {
		find(t, points, "gh_branch", map[string]string{"repo": name, "branch": "main"})
	}
	if len(queries) < 2 {
		t.Errorf("%d queries: the failed batch was never halved", len(queries))
	}
}

func TestBranchesWithoutRepositories(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	points, err := Branches{}.Collect(ctx(t), f.Client, testNow)
	if err != nil || len(points) != 0 {
		t.Errorf("empty sweep = %d points, %v", len(points), err)
	}
	if len(f.calls("/graphql")) != 0 {
		t.Error("no repositories must mean no query")
	}
}

func TestBranchesWithoutCommits(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	// A repository with no commits has no defaultBranchRef at all. Reading
	// the name off a missing object would mark every branch as the default.
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"r0": map[string]any{
				"defaultBranchRef": nil,
				"refs": map[string]any{"totalCount": 1, "nodes": []any{
					map[string]any{"name": "wip", "target": map[string]any{}},
				}},
			},
		}})
	})
	points, err := Branches{Repos: []Repo{testRepo}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	p := only(t, points, "gh_branch")[0]
	if p.Tags["is_default"] != "false" {
		t.Errorf("no default branch means no row claims to be it: %v", p.Tags)
	}
	// A ref whose target is not a Commit has no date, and an age computed
	// from a zero time would read as twenty thousand days.
	if hasField(p, "days_since_commit") || hasField(p, "oid") {
		t.Errorf("a ref with no commit must not invent one: %v", p.Fields)
	}
	if !p.Time.Equal(startOfDay(testNow)) {
		t.Errorf("stamped %s", p.Time)
	}
}

// tagRepos are the two repositories graphql_branches_tags.json answers for:
// one that is not a fork and holds tags, and a fork, whose tags are its
// upstream's history and are not asked for.
var tagRepos = []Repo{
	{Owner: "jmrplens", Name: "ghchronicle", FullName: "jmrplens/ghchronicle"},
	{Owner: "jmrplens", Name: "Trilium", FullName: "jmrplens/Trilium", Fork: true},
}

func TestBranchesDateEveryTagOfARepositoryThatIsNotAFork(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var queries []string
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		queries = append(queries, query)
		f.write(w, "graphql_branches_tags.json")
	})
	points, err := Branches{Repos: tagRepos}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	wantMeasurements(t, points, "gh_branch", "gh_tag")

	// The tags ride on the branches query: still one query for the batch.
	if len(queries) != 1 {
		t.Fatalf("%d queries for 2 repositories, want 1", len(queries))
	}
	q := queries[0]
	if !strings.Contains(q, `r0: repository(owner: "jmrplens", name: "ghchronicle") { ...branchInventory ...tagInventory }`) {
		t.Errorf("the repository that is not a fork is not asked for its tags: %s", q)
	}
	if !strings.Contains(q, `r1: repository(owner: "jmrplens", name: "Trilium") { ...branchInventory }`) {
		t.Errorf("a fork's tags are its upstream's and must not be asked for: %s", q)
	}
	if !strings.Contains(q, `orderBy: {field: TAG_COMMIT_DATE, direction: DESC}`) {
		t.Errorf("the tags are not asked newest first: %s", q)
	}

	checkTagRows(t, points)
	checkTagDates(t, points)

	// The branch rows are untouched by the tags beside them.
	if got := len(only(t, points, "gh_branch")); got != 2 {
		t.Errorf("got %d branch rows, want one per repository", got)
	}
}

// checkTagRows: one row per tag that names a commit, all of them of the
// repository that is not a fork.
func checkTagRows(t *testing.T, points []sink.Point) {
	t.Helper()
	tags := only(t, points, "gh_tag")
	// Seven tags, three of which name no commit: a tag of a tree, a tag of a
	// blob and a tag of a tag.
	if len(tags) != 4 {
		t.Fatalf("got %d tag rows, want 4: %v", len(tags), tags)
	}
	for _, skipped := range []string{"tree-snapshot", "signing-key", "tag-of-a-tag"} {
		for _, p := range tags {
			if p.Tags["tag"] == skipped {
				t.Errorf("%s names no commit and must be skipped: %v", skipped, p)
			}
		}
	}
	for _, p := range tags {
		if p.Tags["repo"] != "ghchronicle" {
			t.Errorf("a tag row for %s, which is a fork: %v", p.Tags["full_name"], p)
		}
		if fieldInt(t, p, "tags") != 1 {
			t.Errorf("tags = %v", p.Fields)
		}
		if p.Time.Location() != time.UTC {
			t.Errorf("%s dated in %s, want UTC", p.Tags["tag"], p.Time.Location())
		}
	}
}

// checkTagDates: an annotated tag at its tagger's date, a lightweight one at
// its commit's, and each with its release page.
func checkTagDates(t *testing.T, points []sink.Point) {
	t.Helper()

	// An annotated tag is dated by its tagger, normalised to UTC, not by its
	// commit, which was made seven minutes earlier.
	v2 := find(t, points, "gh_tag", map[string]string{"full_name": "jmrplens/ghchronicle", "tag": "v2"})
	if want := time.Date(2026, 9, 1, 7, 47, 51, 0, time.UTC); !v2.Time.Equal(want) {
		t.Errorf("v2 dated %s, want its tagger's date %s", v2.Time, want)
	}
	if v2.Fields["annotated"] != true {
		t.Errorf("v2 is annotated: %v", v2.Fields)
	}
	if v2.Fields["commit"] != "3ac4206489b419f00a8b9a5fe86d5aa877773900" {
		t.Errorf("an annotated tag's commit is the one it points at, not the tag object: %v", v2.Fields["commit"])
	}
	if v2.Fields["url"] != "https://github.com/jmrplens/ghchronicle/releases/tag/v2" {
		t.Errorf("url = %v", v2.Fields["url"])
	}

	// A lightweight tag carries no date of its own: its commit's is the
	// nearest GitHub serves.
	light := find(t, points, "gh_tag", map[string]string{"tag": "v1.4.0"})
	if want := time.Date(2026, 8, 20, 17, 5, 0, 0, time.UTC); !light.Time.Equal(want) {
		t.Errorf("v1.4.0 dated %s, want its commit's date %s", light.Time, want)
	}
	if light.Fields["annotated"] != false {
		t.Errorf("v1.4.0 is lightweight: %v", light.Fields)
	}

	// An annotated tag with no tagger date falls back to its commit's.
	bare := find(t, points, "gh_tag", map[string]string{"tag": "untagged-date"})
	if want := time.Date(2026, 7, 8, 15, 1, 2, 0, time.UTC); !bare.Time.Equal(want) {
		t.Errorf("untagged-date dated %s, want its commit's date %s", bare.Time, want)
	}

	// A tag name with a slash is two path segments of the release page.
	slash := find(t, points, "gh_tag", map[string]string{"tag": "release/1.0"})
	if slash.Fields["url"] != "https://github.com/jmrplens/ghchronicle/releases/tag/release/1.0" {
		t.Errorf("url = %v", slash.Fields["url"])
	}
}

func TestEscapedSegmentsKeepATagNameOnePath(t *testing.T) {
	t.Parallel()
	got := pageURL("https://github.com/o/r", append([]string{"releases", "tag"}, escapedSegments("rc 1/v1.0#2")...)...)
	if want := "https://github.com/o/r/releases/tag/rc%201/v1.0%232"; got != want {
		t.Errorf("url = %s, want %s", got, want)
	}
	// No url to build on means no url at all, never a relative one.
	if bare := pageURL("", append([]string{"releases", "tag"}, escapedSegments("v1")...)...); bare != "" {
		t.Errorf("url without a repository = %q", bare)
	}
}

// TestATagMovedIsANewRowWhereItWasSetAgain: the Action's v2 moves at each
// release. Each place it was set is its own row, dated when it was set there,
// and the row of where it was stays.
func TestATagMovedIsANewRowWhereItWasSetAgain(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var mu sync.Mutex
	read := 0
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		mu.Lock()
		read++
		date, oid := "2026-08-01T10:00:00Z", "aaaa"
		if read > 1 {
			date, oid = "2026-09-01T10:00:00Z", "bbbb"
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"r0": map[string]any{
			"refs": map[string]any{"totalCount": 0, "nodes": []any{}},
			"url":  "https://github.com/octocat/hello-world",
			"tags": map[string]any{"totalCount": 1, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{
				map[string]any{"name": "v2", "target": map[string]any{
					"__typename": "Tag", "oid": "tag-" + oid, "tagger": map[string]string{"date": date},
					"target": map[string]string{"__typename": "Commit", "oid": oid, "committedDate": date},
				}},
			}},
		}}})
	})
	before, err := Branches{Repos: []Repo{testRepo}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	after, err := Branches{Repos: []Repo{testRepo}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	was, is := only(t, before, "gh_tag")[0], only(t, after, "gh_tag")[0]
	if sink.LineProtocol(was) == sink.LineProtocol(is) || was.Time.Equal(is.Time) {
		t.Fatalf("a moved tag must be a new row where it was set again: %s and %s", sink.LineProtocol(was), sink.LineProtocol(is))
	}
	if was.Fields["commit"] != "aaaa" || is.Fields["commit"] != "bbbb" {
		t.Errorf("each row carries the commit it was set on: %v, %v", was.Fields, is.Fields)
	}
}

// tagPage answers one page of a repository's tags, n of them from a number on,
// each a lightweight tag on a commit a day older than the one before.
func tagPage(from, n int, more bool) map[string]any {
	nodes := []any{}
	for i := from; i < from+n; i++ {
		at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i)
		nodes = append(nodes, map[string]any{"name": fmt.Sprintf("v0.%d", i), "target": map[string]any{
			"__typename": "Commit", "oid": fmt.Sprintf("%040d", i), "committedDate": at.Format(time.RFC3339),
		}})
	}
	return map[string]any{
		"totalCount": 130,
		"pageInfo":   map[string]any{"hasNextPage": more, "endCursor": strconv.Itoa(from + n)},
		"nodes":      nodes,
	}
}

// TestABackfillPagesTheTagsOfARepositoryPastAHundred: a sweep reads the
// newest hundred and stops; a backfill pages on from the batch's cursor, the
// repository alone, and asks a page the gateway gave up on again smaller on
// the same cursor.
func TestABackfillPagesTheTagsOfARepositoryPastAHundred(t *testing.T) {
	t.Parallel()
	serve := func(f *fixtureServer, asked *commitPagesAsked) {
		f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
			if strings.Contains(query, "branchInventory") {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"r0": map[string]any{
					"refs": map[string]any{"totalCount": 0, "nodes": []any{}},
					"url":  "https://github.com/octocat/hello-world",
					"tags": tagPage(0, 100, true),
				}}})
				return
			}
			asked.note(vars)
			if vars["first"] == float64(100) {
				gatewayGaveUp(w)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"tags": tagPage(100, 30, false),
			}}})
		})
	}

	f := newFixtureServer(t)
	sweepAsked := &commitPagesAsked{}
	serve(f, sweepAsked)
	sweep, err := Branches{Repos: []Repo{testRepo}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(only(t, sweep, "gh_tag")); got != 100 || sweepAsked.String() != "" {
		t.Errorf("a sweep read %d tags and paged %q, want the newest hundred alone", got, sweepAsked)
	}

	f = newFixtureServer(t)
	asked := &commitPagesAsked{}
	serve(f, asked)
	backfill, err := Branches{Repos: []Repo{testRepo}, Walk: Unbounded}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("a page the gateway gave up on must be asked again smaller: %v", err)
	}
	checkPoints(t, backfill)
	if got := len(only(t, backfill, "gh_tag")); got != 130 {
		t.Errorf("a backfill read %d tags, want all 130", got)
	}
	if want := "100 100, 50 100"; asked.String() != want {
		t.Errorf("pages asked = %s, want %s", asked, want)
	}
	find(t, backfill, "gh_tag", map[string]string{"tag": "v0.129"})
}

// TestABoundedBackfillPagesEveryTag: the tags come in the order of the commits
// they point at, and an annotated tag is dated when it was set, so a tag set
// inside a backfill's bound on a commit older than it sits on a page past one
// whose every commit is older than the bound. The walk pages on to the end.
func TestABoundedBackfillPagesEveryTag(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	f := newFixtureServer(t)
	asked := &commitPagesAsked{}
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		if strings.Contains(query, "branchInventory") {
			// Every commit of the newest hundred, three months back, is
			// before the bound.
			page := tagPage(0, 100, true)
			for _, n := range page["nodes"].([]any) {
				target := n.(map[string]any)["target"].(map[string]any)
				at, _ := time.Parse(time.RFC3339, target["committedDate"].(string))
				target["committedDate"] = at.AddDate(0, -3, 0).Format(time.RFC3339)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"r0": map[string]any{
				"refs": map[string]any{"totalCount": 0, "nodes": []any{}},
				"url":  "https://github.com/octocat/hello-world",
				"tags": page,
			}}})
			return
		}
		asked.note(vars)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
			"tags": map[string]any{"totalCount": 101, "pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{
				map[string]any{"name": "v0.1-lts", "target": map[string]any{
					"__typename": "Tag", "oid": "tag-old", "tagger": map[string]string{"date": "2026-11-02T09:00:00Z"},
					"target": map[string]string{"__typename": "Commit", "oid": "old", "committedDate": "2026-01-05T09:00:00Z"},
				}},
			}},
		}}})
	})
	points, err := Branches{Repos: []Repo{testRepo}, Walk: Walk{Pages: -1, Since: since}}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if want := "100 100"; asked.String() != want {
		t.Errorf("pages asked = %q, want %q: the page after the newest hundred", asked, want)
	}
	got := find(t, points, "gh_tag", map[string]string{"tag": "v0.1-lts"})
	if want := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC); !got.Time.Equal(want) {
		t.Errorf("the tag is dated %s, want %s, inside the bound", got.Time, want)
	}
}

// TestATagPageStillTooLargeAtTheSmallestIsAFailure: the walk hands the
// timeout up with the rows it read, never takes it for the end of the tags.
func TestATagPageStillTooLargeAtTheSmallestIsAFailure(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		if strings.Contains(query, "branchInventory") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"r0": map[string]any{
				"refs": map[string]any{"totalCount": 0, "nodes": []any{}},
				"url":  "https://github.com/octocat/hello-world",
				"tags": tagPage(0, 100, true),
			}}})
			return
		}
		gatewayGaveUp(w)
	})
	points, err := Branches{Repos: []Repo{testRepo}, Walk: Unbounded}.Collect(ctx(t), f.Client, testNow)
	if !isTimeout(err) {
		t.Fatalf("err = %v, want GitHub's timeout handed up", err)
	}
	if got := len(only(t, points, "gh_tag")); got != 100 {
		t.Errorf("the rows read before the timeout are kept: %d", got)
	}
}
