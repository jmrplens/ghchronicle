package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// audienceRequests counts, over one slice of the fake's log, the REST reads of
// the star and fork lists and the GraphQL batches of each family.
func audienceRequests(requests []fakegh.Request) (stargazers, forks, starBatches, forkBatches int) {
	for _, req := range requests {
		switch {
		case strings.HasSuffix(req.Path, "/stargazers"):
			stargazers++
		case strings.HasSuffix(req.Path, "/forks"):
			forks++
		case strings.Contains(req.GraphQL, "fragment audience on Repository"):
			if strings.Contains(req.GraphQL, "stargazers(") {
				starBatches++
			}
			if strings.Contains(req.GraphQL, "forks(") {
				forkBatches++
			}
		}
	}
	return stargazers, forks, starBatches, forkBatches
}

// TestStarsAreBatchedOnceWalkedAndEveryForkListIsRead runs the two families
// three times in one process. Stars: the first sweep walks the list through
// REST, page by page, because the repository has never been seen; the next
// ordinary sweep asks GraphQL for the newest hundred in one batch and reads
// no REST list; a backfill walks REST again. Forks: every pass asks the batch
// for GraphQL's list and reads the REST list beside it, conditionally, since
// only the two together say which forks GitHub counts.
func TestStarsAreBatchedOnceWalkedAndEveryForkListIsRead(t *testing.T) {
	t.Parallel()
	r, fake, log := fakeRunner(t)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	stargazers, forks, starBatches, forkBatches := audienceRequests(fake.Requests())
	if stargazers == 0 || forks != 1 || starBatches != 0 || forkBatches != 1 {
		t.Fatalf("the first sweep read the stargazers %d times, the forks %d and sent %d star and %d fork batches, "+
			"want the stars walked and one of each for the forks", stargazers, forks, starBatches, forkBatches)
	}

	// Only stars and forks are due again: everything else was marked a
	// moment ago.
	before := len(fake.Requests())
	for _, family := range []string{"stars", "forks"} {
		every, _ := r.Cfg.Interval(family)
		r.State.LastRun[family] = time.Now().Add(-2 * every)
	}
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("second Once: %v\n%s", err, log)
	}
	stargazers, forks, starBatches, forkBatches = audienceRequests(fake.Requests()[before:])
	if stargazers != 0 || starBatches != 1 || forks != 1 || forkBatches != 1 {
		t.Errorf("an ordinary sweep read the stargazers %d times and the forks %d, and sent %d star and %d fork batches, "+
			"want the star batch, and the fork list beside the fork batch", stargazers, forks, starBatches, forkBatches)
	}
	if strings.Contains(log.String(), "batched collector failed") {
		t.Errorf("the batch failed:\n%s", log)
	}

	before = len(fake.Requests())
	for _, family := range []string{"stars", "forks"} {
		every, _ := r.Cfg.Interval(family)
		r.State.LastRun[family] = time.Now().Add(-2 * every)
	}
	r.Backfill, r.BackfillSince = true, time.Now().AddDate(-1, 0, 0)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("backfill Once: %v\n%s", err, log)
	}
	stargazers, forks, starBatches, forkBatches = audienceRequests(fake.Requests()[before:])
	if stargazers == 0 || starBatches != 0 || forks != 1 || forkBatches != 1 {
		t.Errorf("a backfill read the stargazers %d times and the forks %d, and sent %d star and %d fork batches, "+
			"want the stars walked and the forks read as ever", stargazers, forks, starBatches, forkBatches)
	}
}

// forkGitHub answers the forks family of the repositories of owner o: the
// batch with the forks GraphQL lists of each, or a 500 when batchFails, and
// each REST list with the forks REST lists of it. Every request is counted by
// path, and the batch's query text kept. restStatus, when set, is what every
// REST list answers instead.
type forkGitHub struct {
	graphQL    map[string][]string
	rest       map[string][]string
	batchFails bool
	restStatus int

	mu      sync.Mutex
	asked   map[string]int
	queries []string
}

// forkJSON is one fork of name, owned by its first path segment.
func forkJSON(name string, graphQL bool) string {
	owner, _, _ := strings.Cut(name, "/")
	if graphQL {
		return fmt.Sprintf(`{"nameWithOwner":%q,"createdAt":"2025-02-10T10:00:00Z","pushedAt":"2025-02-20T10:00:00Z",`+
			`"stargazerCount":1,"url":"https://github.com/%s","owner":{"login":%q}}`, name, name, owner)
	}
	return fmt.Sprintf(`{"full_name":%q,"created_at":"2025-02-10T10:00:00Z","pushed_at":"2025-02-20T10:00:00Z",`+
		`"stargazers_count":1,"html_url":"https://github.com/%s","owner":{"login":%q}}`, name, name, owner)
}

func (g *forkGitHub) handler(w http.ResponseWriter, req *http.Request) {
	g.mu.Lock()
	if g.asked == nil {
		g.asked = map[string]int{}
	}
	g.asked[req.URL.Path]++
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if req.URL.Path == "/graphql" {
		if g.batchFails {
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
			return
		}
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		g.mu.Lock()
		g.queries = append(g.queries, body.Query)
		g.mu.Unlock()
		var aliases []string
		for i := 0; ; i++ {
			at := strings.Index(body.Query, fmt.Sprintf("r%d: repository(owner: ", i))
			if at < 0 {
				break
			}
			var owner, name string
			_, _ = fmt.Sscanf(body.Query[at:], "r%d: repository(owner: %q, name: %q)", new(int), &owner, &name)
			var nodes []string
			for _, f := range g.graphQL[owner+"/"+name] {
				nodes = append(nodes, forkJSON(f, true))
			}
			aliases = append(aliases, fmt.Sprintf(`"r%d":{"forks":{"totalCount":%d,"nodes":[%s]}}`,
				i, len(nodes), strings.Join(nodes, ",")))
		}
		_, _ = fmt.Fprintf(w, `{"data":{%s}}`, strings.Join(aliases, ","))
		return
	}
	if full, ok := strings.CutSuffix(strings.TrimPrefix(req.URL.Path, "/repos/"), "/forks"); ok {
		if g.restStatus != 0 {
			http.Error(w, `{"message":"refused"}`, g.restStatus)
			return
		}
		var rows []string
		for _, f := range g.rest[full] {
			rows = append(rows, forkJSON(f, false))
		}
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
		return
	}
	_, _ = w.Write([]byte("[]"))
}

// forksRunner is a runner over g with only the forks family enabled, marked a
// moment ago, and the repositories given.
func forksRunner(t *testing.T, g *forkGitHub, repos ...collect.Repo) *Runner {
	t.Helper()
	r := sweepRunner(t, g.handler)
	r.Cfg.Every = everyOnly("forks")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.State.LastRun["forks"] = time.Now().Add(-time.Hour)
	r.repos = repos
	return r
}

// TestTheForksBatchAsksOnlyRepositoriesWithForksOrAMemory: a repository whose
// listing counts no fork and of which nothing is remembered has nothing to
// read, and on 2026-12-14 that was 65 of the 73 repositories collected. One
// with forks remembered is asked, so that the deletion of its last fork is
// seen.
func TestTheForksBatchAsksOnlyRepositoriesWithForksOrAMemory(t *testing.T) {
	t.Parallel()
	g := &forkGitHub{
		graphQL: map[string][]string{"o/a": {"alice/a"}},
		rest:    map[string][]string{"o/a": {"alice/a"}, "o/c": nil},
	}
	r := forksRunner(t, g,
		collect.Repo{ID: 1, Owner: "o", Name: "a", FullName: "o/a", Forks: 1},
		collect.Repo{ID: 2, Owner: "o", Name: "b", FullName: "o/b"},
		collect.Repo{ID: 3, Owner: "o", Name: "c", FullName: "o/c"},
	)
	r.State.ForkLists["3"] = collect.ForkList{Read: time.Now().Add(-time.Hour), Forks: []collect.ForkSeen{
		{FullName: "carol/c", By: "carol", CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
	}}
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(g.queries) != 1 || !strings.Contains(g.queries[0], `name: "a"`) ||
		!strings.Contains(g.queries[0], `name: "c"`) || strings.Contains(g.queries[0], `name: "b"`) {
		t.Errorf("the batch asked %q, want o/a and o/c and not o/b", g.queries)
	}
	if g.asked["/repos/o/b/forks"] != 0 || g.asked["/repos/o/a/forks"] != 1 || g.asked["/repos/o/c/forks"] != 1 {
		t.Errorf("the REST lists asked: %v", g.asked)
	}
	// carol's fork, the last of o/c, is gone: written once as such.
	rows := store.rows("gh_fork")
	if len(rows) != 2 {
		t.Fatalf("wrote %d fork rows, want alice's and carol's", len(rows))
	}
	for _, p := range rows {
		if listed := p.Fields["forked_by"] == "alice"; p.Fields["listed"] != listed {
			t.Errorf("%s's fork is listed %v", p.Fields["forked_by"], p.Fields["listed"])
		}
	}
	if _, marked := r.State.LastRun["forks"]; !marked {
		t.Error("the family was not marked as run")
	}
}

// TestAForksBatchThatFailsLeavesTheFamilyUnmarked: without the batch no
// repository can say which of its forks GitHub counts, so none writes a row,
// and a pass whose batch answered for none did nothing. Marking it would hide
// that until the family's next cadence, half a day, the way a family that
// failed on every repository would be hidden.
func TestAForksBatchThatFailsLeavesTheFamilyUnmarked(t *testing.T) {
	t.Parallel()
	g := &forkGitHub{batchFails: true, rest: map[string][]string{"o/n": {"alice/n"}}}
	r := forksRunner(t, g, collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n", Forks: 1})
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	before := r.State.LastRun["forks"]
	if err := r.repoFamilies(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if when := r.State.LastRun["forks"]; !when.Equal(before) {
		t.Errorf("a sweep whose batch failed marked forks as run at %s", when)
	}
	if n := store.measured("gh_fork"); n != 0 || g.asked["/repos/o/n/forks"] != 0 {
		t.Errorf("a repository the batch did not answer for wrote %d rows and read its REST list %d times",
			n, g.asked["/repos/o/n/forks"])
	}
	if _, kept := r.State.ForkLists["7"]; kept {
		t.Error("a repository the batch did not answer for has a fork list on record")
	}
}

// TestAGoneForkIsRememberedUntilEverySinkTookItsRow: the row that says a fork
// is gone is written once, and only once it reached every sink does the state
// file forget the fork: one a sink refused is written as gone again, a day of
// refusals later too, when the family is marked as run whatever the sink
// says, since forgotten then the fork would be counted in that store for good.
func TestAGoneForkIsRememberedUntilEverySinkTookItsRow(t *testing.T) {
	t.Parallel()
	g := &forkGitHub{
		graphQL: map[string][]string{"o/n": {"alice/n"}},
		rest:    map[string][]string{"o/n": {"alice/n"}},
	}
	repo := collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n", Forks: 1}
	r := forksRunner(t, g, repo)
	erin := collect.ForkSeen{FullName: "erin/n", By: "erin", CreatedAt: time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)}
	r.State.ForkLists["7"] = collect.ForkList{Forks: []collect.ForkSeen{erin}}
	remembers := func() bool {
		return slices.ContainsFunc(r.State.ForkLists["7"].Forks, func(f collect.ForkSeen) bool { return f.FullName == "erin/n" })
	}

	r.Sinks = []sink.Sink{refusing{}}
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if !remembers() {
		t.Fatal("a fork whose gone row a sink refused was forgotten")
	}
	if !slices.ContainsFunc(r.State.ForkLists["7"].Forks, func(f collect.ForkSeen) bool { return f.FullName == "alice/n" }) {
		t.Error("a fork the pass listed was not remembered at once")
	}

	// The sink has refused for more than a day: the family is marked as
	// run, and the fork is still remembered.
	r.State.LastRun["forks"+refusedSince] = time.Now().Add(-25 * time.Hour)
	delete(r.State.LastRun, "forks"+refusedLast)
	before := r.State.LastRun["forks"]
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if !r.State.LastRun["forks"].After(before) {
		t.Fatal("a family refused for a day was not marked as run, so this does not test the day")
	}
	if !remembers() {
		t.Fatal("a fork whose gone row a sink refused for a day was forgotten")
	}

	// The store is back, and the wait a refusal sets is over.
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	r.State.LastRun["forks"] = time.Now().Add(-time.Hour)
	delete(r.State.LastRun, "forks"+refusedLast)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	gone := slices.DeleteFunc(store.rows("gh_fork"), func(p sink.Point) bool { return p.Fields["forked_by"] != "erin" })
	if len(gone) != 1 || gone[0].Fields["listed"] != false || gone[0].Fields["forks"] != 0 {
		t.Fatalf("erin's fork was written %v, want once as gone", gone)
	}
	if remembers() {
		t.Error("a fork whose gone row every sink took is still remembered")
	}
}

// TestAForkListReadInPartKeepsWhatWasRemembered: a REST list GitHub refused
// to show, or one past the walk's bound, says nothing of the forks it does not
// hold, so the forks remembered of it stay, and the repository is on record.
func TestAForkListReadInPartKeepsWhatWasRemembered(t *testing.T) {
	t.Parallel()
	// The REST list answers 404, so it is never read to its end.
	g := &forkGitHub{graphQL: map[string][]string{"o/n": {"alice/n"}}, restStatus: http.StatusNotFound}
	r := forksRunner(t, g, collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n", Forks: 1})
	erin := collect.ForkSeen{FullName: "erin/n", By: "erin", CreatedAt: time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)}
	r.State.ForkLists["7"] = collect.ForkList{Forks: []collect.ForkSeen{erin}}
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	list, ok := r.State.ForkLists["7"]
	if !ok || list.Read.IsZero() || len(list.Forks) != 1 || list.Forks[0].FullName != "erin/n" {
		t.Errorf("fork list after a list read in part = %+v, want erin still remembered and the read on record", list)
	}
	for _, p := range store.rows("gh_fork") {
		if p.Tags["by"] == "erin" {
			t.Errorf("a list read in part wrote erin's fork as %v", p.Fields)
		}
	}
}

// TestTheForksFamilyIsDueWhileARepositoryLacksItsList: until a repository
// with forks has its list on record, its rows carry no listed and the SQL
// panels leave them out, so the family is due whatever its cadence, once a
// process: a repository that keeps failing waits for the cadence like any.
func TestTheForksFamilyIsDueWhileARepositoryLacksItsList(t *testing.T) {
	t.Parallel()
	g := &forkGitHub{graphQL: map[string][]string{"o/n": {"alice/n"}}, rest: map[string][]string{"o/n": {"alice/n"}}}
	r := forksRunner(t, g, collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n", Forks: 1})
	now := time.Now()
	r.State.LastRun["forks"] = now
	every, _ := r.Cfg.Interval("forks")
	if !r.due("forks", every, now) {
		t.Fatal("a repository with forks and no list on record left the family waiting for its cadence")
	}
	if err := r.repoFamilies(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if _, kept := r.State.ForkLists["7"]; !kept || r.due("forks", every, now) {
		t.Errorf("after a pass the list is on record %v and the family due %v, want on record and not due", kept, r.due("forks", every, now))
	}

	// One the batch could not answer for is not asked again in the process.
	g = &forkGitHub{batchFails: true}
	r = forksRunner(t, g, collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n", Forks: 1})
	r.State.LastRun["forks"] = now.Add(-2 * every)
	if err := r.repoFamilies(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	r.State.LastRun["forks"] = now
	if r.due("forks", every, now) {
		t.Error("a repository the batch failed for keeps the family due on every tick")
	}
}

// TestAForkListKeptUnderANameMovesToTheID: a list kept while the repository's
// id was not known moves under the id once it is, so a rename after that does
// not leave it behind.
func TestAForkListKeptUnderANameMovesToTheID(t *testing.T) {
	t.Parallel()
	r := forksRunner(t, &forkGitHub{})
	r.State.ForkLists["o/n"] = collect.ForkList{Forks: []collect.ForkSeen{{FullName: "erin/n", By: "erin"}}}
	repo := collect.Repo{ID: 7, Owner: "o", Name: "n", FullName: "o/n"}
	if !r.asksForks(repo) {
		t.Fatal("a repository with forks remembered under its name is not asked")
	}
	if _, byName := r.State.ForkLists["o/n"]; byName || len(r.State.ForkLists["7"].Forks) != 1 {
		t.Errorf("fork lists after the id was known: %v", r.State.ForkLists)
	}
}

// TestABatchThatFailsLeavesUnmarkedOnlyTheFamiliesItWas: a failed batch is
// the whole of branches, which collects nowhere else, and the whole of stars
// for a repository already walked, so both are left unmarked the way a family
// that failed on every repository is. It is none of repo, whose per-repository
// read asks the same thing again, and that family is still marked.
func TestABatchThatFailsLeavesUnmarkedOnlyTheFamiliesItWas(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		family string
		marked bool
	}{{"stars", false}, {"branches", false}, {"repo", true}} {
		r := sweepRunner(t, func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/graphql" {
				// An error GraphQL answers with a 200, which no batch skips:
				// a 5xx reads as a query too large, and some batches shrink
				// and carry on from that.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"errors":[{"type":"INTERNAL","message":"boom"}]}`))
				return
			}
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		})
		r.Cfg.Every = everyOnly(tc.family)
		if err := r.Cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		log, buf := debugLog()
		r.Log = log
		r.State.LastRun[tc.family] = time.Now().Add(-time.Hour)
		r.State.FirstSaw["o/n"] = time.Now().Add(-time.Hour)
		before := r.State.LastRun[tc.family]
		if err := r.repoFamilies(context.Background(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), `msg="batched collector failed" family=`+tc.family) {
			t.Fatalf("%s: the batch did not fail, so this case proves nothing:\n%s", tc.family, buf)
		}
		if marked := !r.State.LastRun[tc.family].Equal(before); marked != tc.marked {
			t.Errorf("%s: a sweep whose batch failed was marked %v, want %v", tc.family, marked, tc.marked)
		}
	}
}

// historyAnchor is the Sunday the newest week of starGitHub's history is
// labeled with, fixed and in the past, so every day of it is one a sweep may
// write whenever the test runs.
var historyAnchor = time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)

// starGitHub answers the stars family for every repository of owner o: a
// daily star history of full pages thirty weeks each and then a short last
// page of three, one star on the Monday of every week; a stargazer list of
// one page holding listBody, empty when that is, or the status listStatus,
// or when listPages is set that many pages of one star each, whose page
// listFailPage answers 502; and an audience batch whose connections are
// empty, or an error when batchFails. failPage is a page of the history that
// answers failStatus instead, 502 when that is zero, or a spent budget when
// spent is set; zero for none. Every REST request is counted by path.
type starGitHub struct {
	full         int
	failPage     int
	failStatus   int
	spent        bool
	listStatus   int
	listBody     string
	listPages    int
	listFailPage int
	batchFails   bool

	mu    sync.Mutex
	asked map[string]int
	pages []string
}

func (g *starGitHub) handler(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	g.mu.Lock()
	if g.asked == nil {
		g.asked = map[string]int{}
	}
	g.asked[req.URL.Path]++
	if strings.HasSuffix(req.URL.Path, "/stargazers/history") {
		g.pages = append(g.pages, req.URL.Path+"?"+req.URL.RawQuery)
	}
	full, failPage, failStatus, spent := g.full, g.failPage, g.failStatus, g.spent
	listStatus, listBody, batchFails := g.listStatus, g.listBody, g.batchFails
	listPages, listFailPage := g.listPages, g.listFailPage
	g.mu.Unlock()
	switch {
	case req.URL.Path == "/graphql":
		if batchFails {
			_, _ = w.Write([]byte(`{"errors":[{"type":"INTERNAL","message":"boom"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"r0":{"stargazers":{"edges":[]}},"r1":{"stargazers":{"edges":[]}}}}`))
	case strings.HasSuffix(req.URL.Path, "/stargazers") && listPages > 0:
		page := 1
		if p := req.URL.Query().Get("page"); p != "" {
			page, _ = strconv.Atoi(p)
		}
		if page == listFailPage {
			failHistory(w, http.StatusBadGateway, false)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=100&page=%d>; rel="last"`,
			req.Host, req.URL.Path, listPages))
		_, _ = fmt.Fprintf(w, `[{"starred_at":"2026-08-%02dT10:00:00Z","user":{"login":"u%d"}}]`, page, page)
	case strings.HasSuffix(req.URL.Path, "/stargazers"):
		if listStatus != 0 {
			http.Error(w, `{"message":"`+http.StatusText(listStatus)+`"}`, listStatus)
			return
		}
		if listBody == "" {
			listBody = "[]"
		}
		_, _ = w.Write([]byte(listBody))
	case strings.HasSuffix(req.URL.Path, "/stargazers/history"):
		page := 1
		if p := req.URL.Query().Get("page"); p != "" {
			page, _ = strconv.Atoi(p)
		}
		if page == failPage {
			failHistory(w, failStatus, spent)
			return
		}
		_, _ = w.Write(historyPage(page, full))
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

// failHistory answers a page of the history that fails: with status, 502 when
// it is zero, and as a spent budget when spent is set, which GitHub tells
// from a feature switched off only by its headers.
func failHistory(w http.ResponseWriter, status int, spent bool) {
	if spent {
		w.Header().Set("x-ratelimit-remaining", "0")
		w.Header().Set("x-ratelimit-reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
		return
	}
	if status == 0 {
		status = http.StatusBadGateway
	}
	http.Error(w, `{"message":"`+http.StatusText(status)+`"}`, status)
}

// historyPage is page n of a history of full thirty-week pages and a short
// last one, newest first as GitHub serves it, and an empty array past it.
func historyPage(n, full int) []byte {
	weeks := 30
	switch {
	case n == full+1:
		weeks = 3
	case n > full+1:
		return []byte("[]")
	}
	rows := make([]string, 0, weeks)
	for i := range weeks {
		sunday := historyAnchor.AddDate(0, 0, -7*((n-1)*30+i))
		rows = append(rows, fmt.Sprintf(`{"week":%d,"total":1,"days":[0,1,0,0,0,0,0]}`, sunday.Unix()))
	}
	return []byte("[" + strings.Join(rows, ",") + "]")
}

// historyRequests is how many pages of the history each repository was asked
// for, and how many requests read a stargazer list.
func (g *starGitHub) historyRequests() (history map[string]int, lists int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	history = map[string]int{}
	for path, n := range g.asked {
		switch {
		case strings.HasSuffix(path, "/stargazers/history"):
			history[strings.TrimSuffix(strings.TrimPrefix(path, "/repos/"), "/stargazers/history")] += n
		case strings.HasSuffix(path, "/stargazers"):
			lists += n
		}
	}
	return history, lists
}

// forget clears the count, so the next pass is read on its own.
func (g *starGitHub) forget() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked, g.pages = nil, nil
}

// starsRunner is a runner over g with only the stars family enabled, two
// repositories already discovered and nothing yet in its state, keeping every
// point it sends.
func starsRunner(t *testing.T, g *starGitHub) (*Runner, *kept) {
	t.Helper()
	r := sweepRunner(t, g.handler)
	r.Cfg.Every = everyOnly("stars")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{
		{Owner: "o", Name: "a", FullName: "o/a"},
		{Owner: "o", Name: "b", FullName: "o/b"},
	}
	store := &kept{}
	r.Sinks = []sink.Sink{store}
	return r, store
}

// due makes the stars family due again, as the next sweep would find it.
func due(r *Runner) { r.State.LastRun["stars"] = time.Now().Add(-time.Hour) }

// TestTheStarHistoryIsReadWholeOnceAndThenByItsNewestPage: a repository seen
// for the first time has its list walked and its history read back to its
// first week, and is then remembered, so the next sweep asks for page one of
// its history alone and reads no list at all.
func TestTheStarHistoryIsReadWholeOnceAndThenByItsNewestPage(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 2}
	r, store := starsRunner(t, g)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	history, lists := g.historyRequests()
	for _, repo := range []string{"o/a", "o/b"} {
		if history[repo] != 3 {
			t.Errorf("the first sweep read %d pages of %s's history, want the two full ones and the short last one", history[repo], repo)
		}
		if r.State.HistoryDue(repo) {
			t.Errorf("a whole walk of %s's history was not recorded", repo)
		}
	}
	if lists != 2 {
		t.Errorf("the first sweep read %d stargazer lists, want both walked once", lists)
	}
	if store.measured("gh_star_day") == 0 {
		t.Fatal("no gh_star_day row reached the sink")
	}

	g.forget()
	due(r)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	history, lists = g.historyRequests()
	for _, repo := range []string{"o/a", "o/b"} {
		if history[repo] != 1 {
			t.Errorf("the next sweep read %d pages of %s's history, want page one alone", history[repo], repo)
		}
	}
	if lists != 0 {
		t.Errorf("the next sweep read %d stargazer lists, which the batch serves now", lists)
	}
	for _, page := range g.pages {
		if strings.Contains(page, "page=") {
			t.Errorf("a sweep asked for %s, beyond the page it re-reads", page)
		}
	}
}

// TestAnUpgradeReadsEveryHistoryWholeAndNoListAgain: a state file written
// before the history was read has every repository in first_saw and nothing
// in history_read. The first sweep after the upgrade reads each history back
// to its first week, once, and leaves the lists to the batch as before.
func TestAnUpgradeReadsEveryHistoryWholeAndNoListAgain(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 1}
	r, _ := starsRunner(t, g)
	for _, repo := range r.repos {
		r.State.FirstSaw[repo.FullName] = time.Now().AddDate(0, -3, 0)
	}
	due(r)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	history, lists := g.historyRequests()
	if history["o/a"] != 2 || history["o/b"] != 2 {
		t.Errorf("the first sweep after the upgrade read %v pages, want both histories whole", history)
	}
	if lists != 0 {
		t.Errorf("the upgrade walked %d stargazer lists again", lists)
	}

	g.forget()
	due(r)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if history, _ = g.historyRequests(); history["o/a"] != 1 || history["o/b"] != 1 {
		t.Errorf("the sweep after the upgrade read %v pages, want one each", history)
	}
}

// TestAStarHistoryCutShortIsReadWholeAgain: a 502 part way through the whole
// walk keeps the rows of the pages already read, counts the repository as
// failed, and leaves it unrecorded, so the next sweep walks it whole again
// rather than leaving the older weeks unread until somebody runs a backfill.
func TestAStarHistoryCutShortIsReadWholeAgain(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 2, failPage: 2}
	r, store := starsRunner(t, g)
	r.repos = r.repos[:1]
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	// Page one's thirty weeks, every day of them.
	if n := store.measured("gh_star_day"); n != 30*7 {
		t.Errorf("%d gh_star_day rows reached the sink, want page one's %d", n, 30*7)
	}
	if !r.State.HistoryDue("o/a") {
		t.Error("a history cut short was recorded as read whole")
	}
	if row := r.health.runs["stars"]; row == nil || row.Failed != 1 {
		t.Errorf("the family row = %+v, want the repository counted as failed", row)
	}
	if _, marked := r.State.LastRun["stars"]; marked {
		t.Error("a family whose one repository failed was marked as run")
	}

	g.mu.Lock()
	g.failPage = 0
	g.mu.Unlock()
	g.forget()
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if history, _ := g.historyRequests(); history["o/a"] != 3 {
		t.Errorf("the next sweep read %d pages, want the whole history again", history["o/a"])
	}
	if r.State.HistoryDue("o/a") {
		t.Error("the walk that reached the end was not recorded")
	}
}

// TestAStarHistoryThatSaysNothingIsHerePartWayIsReadWholeAgain: a 403 or a
// 404 past page one is not where a history ends, which is a short page, an
// empty one or a 422. It is a secondary limit GitHub sent without the headers
// that would name it, or a repository that went away mid-walk. The pages read
// are kept and nothing has failed, as with any answer that there is nothing
// here, but the walk is not recorded as whole, so the next sweep reads the
// history back to its first week again rather than leaving the older weeks to
// a backfill.
func TestAStarHistoryThatSaysNothingIsHerePartWayIsReadWholeAgain(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests} {
		g := &starGitHub{full: 3, failPage: 2, failStatus: status}
		r, store := starsRunner(t, g)
		r.repos = r.repos[:1]
		if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if n := store.measured("gh_star_day"); n != 30*7 {
			t.Errorf("%d on page two: %d gh_star_day rows reached the sink, want page one's %d", status, n, 30*7)
		}
		if row := r.health.runs["stars"]; row == nil || row.Failed != 0 {
			t.Errorf("%d on page two: the family row = %+v, want nothing failed", status, row)
		}
		if !r.State.HistoryDue("o/a") {
			t.Errorf("%d on page two: a history read to page one of four was recorded as read whole", status)
		}

		g.mu.Lock()
		g.failPage = 0
		g.mu.Unlock()
		g.forget()
		due(r)
		if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if history, _ := g.historyRequests(); history["o/a"] != 4 {
			t.Errorf("%d on page two: the next sweep read %d pages, want the whole history again", status, history["o/a"])
		}
		if r.State.HistoryDue("o/a") {
			t.Errorf("%d on page two: the walk that reached the end was not recorded", status)
		}
	}
}

// TestAStarHistoryNotServedIsAskedWholeUntilItIs: GitHub Enterprise Server
// does not serve the history, and every repository answers page one with a
// 404. That is nothing here, not a failure, and not a history read either:
// recorded, a server upgraded to one that serves it would have only its
// newest thirty weeks read until somebody ran a backfill. Asking whole again
// costs the one request a sweep makes anyway, and the first sweep that finds
// the history reads it back to its first week.
func TestAStarHistoryNotServedIsAskedWholeUntilItIs(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 2, failPage: 1, failStatus: http.StatusNotFound}
	r, store := starsRunner(t, g)
	r.repos = r.repos[:1]
	for sweep := range 2 {
		g.forget()
		due(r)
		if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if history, _ := g.historyRequests(); history["o/a"] != 1 {
			t.Errorf("sweep %d asked %d pages of a history that is not served, want page one", sweep+1, history["o/a"])
		}
		if !r.State.HistoryDue("o/a") {
			t.Fatalf("sweep %d recorded a history it never read as read whole", sweep+1)
		}
		if row := r.health.runs["stars"]; row == nil || row.Failed != 0 {
			t.Errorf("sweep %d: the family row = %+v, want nothing failed", sweep+1, row)
		}
	}
	if n := store.measured("gh_star_day"); n != 0 {
		t.Errorf("%d gh_star_day rows from a history that is not served", n)
	}

	g.mu.Lock()
	g.failPage = 0
	g.mu.Unlock()
	g.forget()
	due(r)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if history, _ := g.historyRequests(); history["o/a"] != 3 {
		t.Errorf("the first sweep to find the history read %d pages, want all of it", history["o/a"])
	}
	if r.State.HistoryDue("o/a") {
		t.Error("the whole walk was not recorded")
	}
}

// TestAStarHistoryBackfillWalksBackToItsDate: a backfill of a history already
// read whole walks back to BackfillSince and no further; one never read whole
// is read whole, and recorded.
func TestAStarHistoryBackfillWalksBackToItsDate(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 3}
	r, _ := starsRunner(t, g)
	r.State.HistoryRead["o/a"] = time.Now().AddDate(0, -1, 0)
	r.Backfill = true
	// Page one reaches back twenty-nine weeks and page two fifty-nine, so a
	// bound forty-five weeks back is passed on page two.
	r.BackfillSince = historyAnchor.AddDate(0, 0, -7*45)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	history, lists := g.historyRequests()
	if history["o/a"] != 2 {
		t.Errorf("the backfill read %d pages of a history already read, want the two that reach its date", history["o/a"])
	}
	if history["o/b"] != 4 {
		t.Errorf("the backfill read %d pages of a history never read whole, want all four", history["o/b"])
	}
	if r.State.HistoryDue("o/b") {
		t.Error("the whole walk of o/b was not recorded")
	}
	if lists != 2 {
		t.Errorf("the backfill read %d stargazer lists, want both", lists)
	}
}

// TestAHiddenStargazerListStillHasItsDailyStars is the case the history is
// read everywhere for: GitHub answers the list with a 404 to a token that is
// not an admin or a collaborator of the repository, and the sweep still has
// the repository's stars from its daily history.
func TestAHiddenStargazerListStillHasItsDailyStars(t *testing.T) {
	t.Parallel()
	store := &kept{}
	r, fake, log := fakeRunner(t, store)
	r.Cfg.Every = everyOnly("stars")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	fake.Fail("/repos/octocat/hello-world/stargazers", http.StatusNotFound)
	if err := r.Once(t.Context()); err != nil {
		t.Fatalf("Once: %v\n%s", err, log)
	}
	if n := store.measured("gh_star"); n != 0 {
		t.Errorf("%d gh_star rows from a list GitHub hid", n)
	}
	stars := 0
	for _, p := range store.rows("gh_star_day") {
		n, _ := p.Fields["stars"].(int)
		stars += n
	}
	if stars != 4 {
		t.Errorf("the daily history counted %d stars, want the fixture's four", stars)
	}
	if _, marked := r.State.LastRun["stars"]; !marked {
		t.Errorf("a list that is hidden failed the family:\n%s", log)
	}
}

// TestAFirstSightKeepsWhicheverHalfAnswered: a repository seen for the first
// time has its stargazer list walked and its history read in the same sweep,
// and either can fail while the other answers. The rows of the half that
// answered still reach the sink, and the half that failed still counts the
// repository as failed and leaves the family unmarked. A list that failed
// uncounted is the worse loss of the two: the family would be marked as run,
// so the walk that is still owed waits a whole cadence for its next try, and
// nothing would say it was cut short.
func TestAFirstSightKeepsWhicheverHalfAnswered(t *testing.T) {
	t.Parallel()
	oneStar := `[{"starred_at":"2026-08-01T10:00:00Z","user":{"login":"u"}}]`
	for _, tc := range []struct {
		name        string
		g           *starGitHub
		stars, days int
	}{
		// Page one's thirty weeks, every day of them, and then a 502.
		{"the history cut short", &starGitHub{full: 2, failPage: 2, listBody: oneStar}, 1, 30 * 7},
		// A history of one short page, read whole.
		{"the list refused", &starGitHub{full: 0, listStatus: http.StatusBadGateway}, 0, 3 * 7},
	} {
		r, store := starsRunner(t, tc.g)
		r.repos = r.repos[:1]
		if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if n := store.measured("gh_star"); n != tc.stars {
			t.Errorf("%s: %d gh_star rows reached the sink, want %d", tc.name, n, tc.stars)
		}
		if n := store.measured("gh_star_day"); n != tc.days {
			t.Errorf("%s: %d gh_star_day rows reached the sink, want %d", tc.name, n, tc.days)
		}
		if row := r.health.runs["stars"]; row == nil || row.Failed != 1 {
			t.Errorf("%s: the family row = %+v, want the repository counted as failed", tc.name, row)
		}
		if _, marked := r.State.LastRun["stars"]; marked {
			t.Errorf("%s: a family whose one repository failed was marked as run", tc.name)
		}
	}
}

// TestAStargazerWalkCutShortIsWalkedWholeAgain: the first sweep to see a
// repository walks its whole stargazer list, and a 502 part way through
// leaves the repository unrecorded, so the next sweep walks every page again
// instead of handing the repository to the batch, which reads only the newest
// hundred and would leave the older stars unread until somebody ran a
// backfill, the one other thing that walks a list whole. Once a walk came back
// whole the repository is recorded, and the sweep after that reads no list at
// all.
func TestAStargazerWalkCutShortIsWalkedWholeAgain(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 0, listPages: 3, listFailPage: 2}
	r, store := starsRunner(t, g)
	r.repos = r.repos[:1]
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	// The page that failed is asked twice: the client asks a 502 once more
	// before handing it back.
	if _, lists := g.historyRequests(); lists != 3 {
		t.Fatalf("the first sweep asked %d pages of the list, want page one and the page that failed, twice", lists)
	}
	if !r.State.FirstSight("o/a") {
		t.Error("a walk a 502 cut short recorded the repository as walked whole")
	}
	if row := r.health.runs["stars"]; row == nil || row.Failed != 1 {
		t.Errorf("the family row = %+v, want the repository counted as failed", row)
	}
	if _, marked := r.State.LastRun["stars"]; marked {
		t.Error("a family whose one repository failed was marked as run")
	}

	g.mu.Lock()
	g.listFailPage = 0
	g.mu.Unlock()
	g.forget()
	due(r)
	before := store.measured("gh_star")
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	// Three, and not the two an ordinary read of page one and the last page
	// would also come to, is what says the walk was whole.
	if _, lists := g.historyRequests(); lists != 3 {
		t.Errorf("the next sweep asked %d pages of the list, want all three", lists)
	}
	if n := store.measured("gh_star") - before; n != 3 {
		t.Errorf("the next sweep sent %d gh_star rows, want one for each page", n)
	}
	if r.State.FirstSight("o/a") {
		t.Error("the walk that came back whole was not recorded")
	}

	g.forget()
	due(r)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, lists := g.historyRequests(); lists != 0 {
		t.Errorf("the sweep after the whole walk asked %d pages of the list, which the batch serves now", lists)
	}
}

// TestABackfillWalksARecordedStargazerListWhole. A repository 2.5.0 recorded
// after a first walk that failed had its older stars unread, and a backfill,
// which read a recorded list by page one and the last, never reached them.
// Running one is what the release notes tell such a reader to do, so it has to
// read every page, and leaves the record as it was.
func TestABackfillWalksARecordedStargazerListWhole(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 0, listPages: 5}
	r, store := starsRunner(t, g)
	r.repos = r.repos[:1]
	seen := time.Now().AddDate(0, -1, 0)
	r.State.MarkSeen("o/a", seen)
	r.Backfill = true
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, lists := g.historyRequests(); lists != 5 {
		t.Errorf("the backfill of a recorded repository asked %d pages of its list, want all five", lists)
	}
	if n := store.measured("gh_star"); n != 5 {
		t.Errorf("the backfill sent %d gh_star rows, want one for each page", n)
	}
	if got := r.State.FirstSaw["o/a"]; !got.Equal(seen) {
		t.Errorf("first_saw moved from %v to %v; the backfill has nothing to record", seen, got)
	}
}

// TestAFailedBatchAndAFailedHistoryCountARepositoryOnce: when the batch fails
// it has already counted every repository it served, and the history of one
// of them failing as well must not count that repository again. Counted
// twice, a family where everything failed reads as one where not everything
// did, and is marked as run with nothing collected.
//
// A repository seen for the first time in the same sweep is the other side of
// that line: the batch never served it, so its failed history is the only
// count it gets. Whether a repository was served is asked before MarkSeen
// records it; asked after, the new one reads as served, goes uncounted, and a
// family whose batch and every history failed is marked as run.
func TestAFailedBatchAndAFailedHistoryCountARepositoryOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		repos, seen int
	}{{"one repository", 1, 1}, {"two repositories", 2, 2}, {"one seen and one new", 2, 1}} {
		g := &starGitHub{full: 0, failPage: 1, batchFails: true}
		r, _ := starsRunner(t, g)
		r.repos = r.repos[:tc.repos]
		log, buf := debugLog()
		r.Log = log
		for _, repo := range r.repos[:tc.seen] {
			r.State.FirstSaw[repo.FullName] = time.Now().Add(-time.Hour)
			r.State.HistoryRead[repo.FullName] = time.Now().Add(-time.Hour)
		}
		due(r)
		before := r.State.LastRun["stars"]
		if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		row := r.health.runs["stars"]
		if row == nil {
			t.Fatalf("%s: the family wrote no row about itself", tc.name)
		}
		if row.Failed > row.Repos {
			t.Errorf("%s: %d failures counted over %d repositories", tc.name, row.Failed, row.Repos)
		}
		if row.Failed != tc.repos {
			t.Errorf("%s: %d failures counted, want every repository once", tc.name, row.Failed)
		}
		if when := r.State.LastRun["stars"]; !when.Equal(before) {
			t.Errorf("%s: a family that failed everywhere was marked as run at %s", tc.name, when)
		}
		// Counted or not, still said: the log and the family's row both name
		// every repository whose history failed.
		for _, repo := range r.repos {
			if !strings.Contains(buf.String(), `msg="collector failed" family=stars repo=`+repo.FullName) {
				t.Errorf("%s: the failure of %s's history was not reported:\n%s", tc.name, repo.FullName, buf)
			}
		}
		if len(row.Failures) != tc.repos {
			t.Errorf("%s: the family row names %d failed repositories, want %d", tc.name, len(row.Failures), tc.repos)
		}
	}
}

// TestAFailedBatchStillDeliversTheDailyStars: the batch is the names of the
// newest stars and the history is the counts, and one failing takes nothing
// from the other. The family stays due, as it did before the history, so the
// names are asked for again on the next tick.
func TestAFailedBatchStillDeliversTheDailyStars(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 0, batchFails: true}
	r, store := starsRunner(t, g)
	for _, repo := range r.repos {
		r.State.FirstSaw[repo.FullName] = time.Now().Add(-time.Hour)
		r.State.HistoryRead[repo.FullName] = time.Now().Add(-time.Hour)
	}
	due(r)
	before := r.State.LastRun["stars"]
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := store.measured("gh_star_day"); n != 2*3*7 {
		t.Errorf("%d gh_star_day rows reached the sink, want both repositories' three weeks", n)
	}
	if when := r.State.LastRun["stars"]; !when.Equal(before) {
		t.Errorf("a family whose batch brought back nothing was marked as run at %s", when)
	}
}

// TestASpentBudgetAfterAFailedBatchStillStopsTheFamily: audienceWalk keeps a
// failed history from counting a repository the failed batch has counted
// already, and a spent budget is the one error it must not keep back.
// collectFamily stops the family on it, leaves it unmarked and counts every
// repository, and it can only do that if it sees the error: swallowed, the
// sweep would go on asking the next repository's history on a budget that is
// gone and report the first as one more repository that failed.
func TestASpentBudgetAfterAFailedBatchStillStopsTheFamily(t *testing.T) {
	t.Parallel()
	g := &starGitHub{full: 0, failPage: 1, spent: true, batchFails: true}
	r, _ := starsRunner(t, g)
	log, buf := debugLog()
	r.Log = log
	for _, repo := range r.repos {
		r.State.FirstSaw[repo.FullName] = time.Now().Add(-time.Hour)
		r.State.HistoryRead[repo.FullName] = time.Now().Add(-time.Hour)
	}
	due(r)
	before := r.State.LastRun["stars"]
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `msg="batched collector failed" family=stars`) {
		t.Fatalf("the batch did not fail, so this case proves nothing:\n%s", buf)
	}
	if !strings.Contains(buf.String(), `msg="budget spent mid-family" family=stars at=o/a`) {
		t.Errorf("the spent budget did not reach collectFamily:\n%s", buf)
	}
	if strings.Contains(buf.String(), `msg="collector failed" family=stars repo=o/a`) {
		t.Errorf("the spent budget was reported as the repository failing:\n%s", buf)
	}
	if history, _ := g.historyRequests(); history["o/b"] != 0 {
		t.Errorf("the next repository's history was asked %d times on a spent budget", history["o/b"])
	}
	if row := r.health.runs["stars"]; row == nil || row.Failed != row.Repos {
		t.Errorf("the family row = %+v, want every repository counted", row)
	}
	if when := r.State.LastRun["stars"]; !when.Equal(before) {
		t.Errorf("a family stopped by a spent budget was marked as run at %s", when)
	}
}
