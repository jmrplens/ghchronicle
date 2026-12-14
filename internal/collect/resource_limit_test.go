package collect

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// resourceLimitsExceeded answers as GitHub answers a query past its resource
// limit, measured on 2026-12-14: HTTP 200, every alias null and an error for
// each field it gave up on, its path starting at the alias.
func resourceLimitsExceeded(w http.ResponseWriter, aliases int) {
	var data, errs []string
	for i := range aliases {
		data = append(data, fmt.Sprintf(`"r%d":null`, i))
		errs = append(errs, fmt.Sprintf(`{"type":"RESOURCE_LIMITS_EXCEEDED","path":["r%d","deployments"],`+
			`"locations":[{"line":3,"column":3}],"message":"Resource limits for this query exceeded."}`, i))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{%s},"errors":[%s]}`, strings.Join(data, ","), strings.Join(errs, ","))
}

// answerAliases answers every alias of an aliased query with the node its
// repository's name gives.
func answerAliases(w http.ResponseWriter, query string, node func(i int, name string) string) {
	var data []string
	for i, a := range aliasesOf(query) {
		data = append(data, fmt.Sprintf("%q:%s", a[0], node(i, a[1])))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{%s}}`, strings.Join(data, ","))
}

// named is the node of a repository that answers with its name.
func named(_ int, name string) string { return fmt.Sprintf(`{"name":%q}`, name) }

var aliasOfRepository = regexp.MustCompile(`r(\d+): repository\(owner: "[^"]*", name: "([^"]*)"`)

// aliasesOf is each alias of an aliased query with the repository name it
// asks about, in order.
func aliasesOf(query string) [][2]string {
	var out [][2]string
	for _, m := range aliasOfRepository.FindAllStringSubmatch(query, -1) {
		out = append(out, [2]string{"r" + m[1], m[2]})
	}
	return out
}

type namedNode struct {
	Name string `json:"name"`
}

// TestAResourceLimitHalvesTheBatch: GitHub's resource limit is about the
// query, as its timeout is, and an aliased batch is asked again in halves
// until it fits, every repository's answer kept. A repository that still
// meets it alone has no smaller query left and is a failure, while the
// batches around it keep theirs.
func TestAResourceLimitHalvesTheBatch(t *testing.T) {
	t.Parallel()
	repos := make([]Repo, 5)
	for i := range repos {
		name := fmt.Sprintf("r%d", i)
		repos[i] = Repo{Owner: "o", Name: name, FullName: "o/" + name}
	}
	build := func(batch []Repo) string {
		return aliasQuery(batch, func(int) string { return "...named" }, "\nfragment named on Repository { name }")
	}

	t.Run("down to a batch that fits", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		var sizes []int
		f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
			aliases := aliasesOf(query)
			sizes = append(sizes, len(aliases))
			if len(aliases) > 2 {
				resourceLimitsExceeded(w, len(aliases))
				return
			}
			answerAliases(w, query, named)
		})
		var got []string
		err := aliasBatch(ctx(t), f.Client, repos, 5, build, func(repo Repo, n namedNode) {
			got = append(got, n.Name)
		})
		if err != nil {
			t.Fatalf("a batch past the limit must be halved, not lost: %v", err)
		}
		if strings.Join(got, " ") != "r0 r1 r2 r3 r4" {
			t.Errorf("answered %v, want every repository once", got)
		}
		if fmt.Sprint(sizes) != "[5 2 2 1]" {
			t.Errorf("asked batches of %v, want five and then the halves of it that fit", sizes)
		}
	})

	t.Run("a repository that meets it alone", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
			if strings.Contains(query, `name: "r3"`) {
				resourceLimitsExceeded(w, len(aliasesOf(query)))
				return
			}
			answerAliases(w, query, named)
		})
		var got []string
		err := aliasBatch(ctx(t), f.Client, repos, 5, build, func(_ Repo, n namedNode) {
			got = append(got, n.Name)
		})
		if !ghapi.ResourceLimited(err) {
			t.Fatalf("err = %v, want the limit the one repository met alone", err)
		}
		if partial, ok := errors.AsType[*PartialError](err); !ok || partial.Asked != 4 {
			t.Errorf("err = %#v, want the four repositories that answered counted as asked", err)
		}
		if strings.Join(got, " ") != "r0 r1 r2 r4" {
			t.Errorf("answered %v, want every repository but the one past the limit", got)
		}
	})
}

// TestTheLimitIsReadBeforeANameThatLeadsNowhere: an answer carrying a
// NOT_FOUND for one alias first and the limit for the rest is halved, not
// asked one repository at a time as a batch with a repository gone is, and a
// batch of one past the limit is a failure, never a repository dropped.
func TestTheLimitIsReadBeforeANameThatLeadsNowhere(t *testing.T) {
	t.Parallel()
	mixed := &ghapi.QueryError{Errors: []ghapi.GraphQLError{
		{Type: "NOT_FOUND", Message: "Could not resolve to a Repository", Path: []any{"r0"}},
		{Type: "RESOURCE_LIMITS_EXCEEDED", Message: "Resource limits for this query exceeded.", Path: []any{"r1", "deployments"}},
	}}
	if size, ok := aliasRetry(mixed, 6); size != 3 || !ok {
		t.Errorf("aliasRetry(limit, 6) = %d, %v, want 3, true", size, ok)
	}
	limited := &ghapi.QueryError{Errors: mixed.Errors[1:]}
	if size, ok := aliasRetry(limited, 1); size != 0 || ok {
		t.Errorf("aliasRetry(limit, 1) = %d, %v, want a failure", size, ok)
	}
}

// TestBranchesHalveABatchPastTheResourceLimit: the branch inventory's own
// aliased batch halves on the limit as aliasBatch does.
func TestBranchesHalveABatchPastTheResourceLimit(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var sizes []int
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		aliases := aliasesOf(query)
		sizes = append(sizes, len(aliases))
		if len(aliases) > 1 {
			resourceLimitsExceeded(w, len(aliases))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"r0":{"defaultBranchRef":{"name":"main"},"refs":{"totalCount":1,"nodes":[` +
			`{"name":"main","target":{"oid":"abc123","committedDate":"2026-09-01T00:00:00Z"}}]}}}}`))
	})
	repos := []Repo{
		{Owner: "octocat", Name: "a", FullName: "octocat/a"},
		{Owner: "octocat", Name: "b", FullName: "octocat/b"},
	}
	points, err := Branches{Repos: repos, Batch: 2}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("a batch past the limit must be halved: %v", err)
	}
	checkPoints(t, points)
	find(t, points, "gh_branch", map[string]string{"repo": "a", "branch": "main"})
	find(t, points, "gh_branch", map[string]string{"repo": "b", "branch": "main"})
	if fmt.Sprint(sizes) != "[2 1 1]" {
		t.Errorf("asked batches of %v, want the two and then each alone", sizes)
	}
}

// TestFollowNamesHalveABatchPastTheResourceLimit: the limit is no name that
// leads nowhere, though each of its errors has a path at an alias, so the
// batch is halved rather than read as every name gone.
func TestFollowNamesHalveABatchPastTheResourceLimit(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	queries := 0
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		queries++
		aliases := aliasesOf(query)
		if len(aliases) > 2 {
			resourceLimitsExceeded(w, len(aliases))
			return
		}
		answerAliases(w, query, func(i int, name string) string {
			return fmt.Sprintf(`{"nameWithOwner":"octocat/%s","databaseId":%d}`, name, i+1)
		})
	})
	names := []string{"octocat/a", "octocat/b", "octocat/c", "octocat/d"}
	got, err := FollowNames(ctx(t), f.Client, names)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["octocat/c"].Name != "octocat/c" {
		t.Errorf("answered %v, want every name", got)
	}
	if queries != 3 {
		t.Errorf("%d queries, want the batch of four and its two halves", queries)
	}
}

// TestCoauthoredWalkHalvesABatchPastTheResourceLimit: the co-authored walk's
// batch of pull requests halves on the limit as it does on the timeout.
func TestCoauthoredWalkHalvesABatchPastTheResourceLimit(t *testing.T) {
	t.Parallel()
	f, asked := pullCommitsServer(t, []string{
		bigPull("PR_a", "2020-01-01T10:00:00Z", 150),
		bigPull("PR_b", "2020-01-01T11:00:00Z", 250),
	}, map[string]string{
		"PR_a@MTAw": `{"pageInfo":{"hasNextPage":false,"endCursor":"MTUw"},"nodes":[{"commit":{"message":"work"}},` +
			`{"commit":{"message":"pair\n\nCo-authored-by: A <a@example.com>"}}]}`,
		"PR_b@MTAw": `{"pageInfo":{"hasNextPage":true,"endCursor":"MjAw"},"nodes":[{"commit":{"message":"work"}}]}`,
		"PR_b@MjAw": `{"pageInfo":{"hasNextPage":false,"endCursor":"MjUw"},"nodes":[{"commit":{"message":"work"}}]}`,
	})
	inner := f.graphql
	f.graphQL(func(w http.ResponseWriter, r *http.Request, query string, vars map[string]any) {
		if strings.Contains(query, "query coauthoredCommits(") && strings.Contains(query, "p1:") {
			resourceLimitsExceeded(w, 2)
			return
		}
		inner(w, r, query, vars)
	})
	day := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := coauthoredWalk{login: "o", today: day.AddDate(0, 0, 1)}
	if err := w.walk(ctx(t), f.Client, day, day); err != nil {
		t.Fatal(err)
	}
	if w.pulls != 1 || w.settled != 1 || w.truncated != 0 {
		t.Errorf("pulls = %d, settled = %d, truncated = %d, want 1, 1 and 0, as one batch would have", w.pulls, w.settled, w.truncated)
	}
	if got := strings.Join(asked(), " "); got != "PR_a@MTAw PR_b@MTAw PR_b@MjAw" {
		t.Errorf("asked for the commits of %s, want each pull request alone and the longer one on", got)
	}
}
