package run

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// deployAlias is one repository of a deployments batch: its alias, its name
// and the connection's arguments.
var deployAlias = regexp.MustCompile(`r(\d+): repository\(owner: "[^"]+", name: "([^"]+)"\) \{ deployments\(([^)]*)\)`)

// deployServer answers the deployments batches of two repositories: o/shipped,
// whose list is two pages of one deployment each, and o/never, which has
// never deployed. It keeps every query it was asked.
type deployServer struct {
	mu      sync.Mutex
	queries []string
}

func (s *deployServer) serve(w http.ResponseWriter, req *http.Request) {
	var env struct {
		Query string `json:"query"`
	}
	if req.URL.Path != "/graphql" || json.NewDecoder(req.Body).Decode(&env) != nil || !strings.Contains(env.Query, "deployments(") {
		http.NotFound(w, req)
		return
	}
	s.mu.Lock()
	s.queries = append(s.queries, env.Query)
	s.mu.Unlock()
	data := map[string]any{}
	for _, m := range deployAlias.FindAllStringSubmatch(env.Query, -1) {
		alias, name, args := "r"+m[1], m[2], m[3]
		conn := map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}
		if name == "shipped" {
			id, created, next := 2, "2026-12-14T10:00:00Z", true
			if strings.Contains(args, `after: "page-2"`) {
				id, created, next = 1, "2026-12-13T10:00:00Z", false
			}
			conn = map[string]any{
				"totalCount": 2,
				"pageInfo":   map[string]any{"hasNextPage": next, "endCursor": "page-2"},
				"nodes": []any{map[string]any{
					"databaseId": id, "createdAt": created, "environment": "production", "state": "ACTIVE", "task": "deploy",
					"latestStatus": map[string]any{"state": "SUCCESS", "createdAt": strings.Replace(created, "10:00:00", "10:01:00", 1)},
					"statuses": map[string]any{"nodes": []any{
						map[string]any{"state": "SUCCESS", "createdAt": strings.Replace(created, "10:00:00", "10:01:00", 1)},
						map[string]any{"state": "IN_PROGRESS", "createdAt": strings.Replace(created, "10:00:00", "10:00:10", 1)},
						map[string]any{"state": "QUEUED", "createdAt": strings.Replace(created, "10:00:00", "10:00:02", 1)},
					}},
				}},
			}
		}
		data[alias] = map[string]any{"deployments": conn}
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// asked is the queries since the n-th, and how many of them follow a cursor
// or carry the bare fragment.
func (s *deployServer) asked(from int) (queries []string, paged, bare int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queries = slices.Clone(s.queries[from:])
	for _, q := range queries {
		if strings.Contains(q, `after: "page-2"`) {
			paged++
		}
		if strings.Contains(q, "fragment deploypagebare on") {
			bare++
		}
	}
	return queries, paged, bare
}

// deployRunner is a runner of the deployments family alone over the two
// repositories deployServer answers for.
func deployRunner(t *testing.T) (*Runner, *deployServer) {
	t.Helper()
	srv := &deployServer{}
	r := sweepRunner(t, srv.serve)
	r.Cfg.Every = everyOnly("deployments")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{
		{Owner: "o", Name: "shipped", FullName: "o/shipped"},
		{Owner: "o", Name: "never", FullName: "o/never"},
	}
	return r, srv
}

// TestDeploymentsReadIsMarkedOnceEverySinkTookTheRows: deployments_read
// claims the stores hold what every deployment's statuses say, and a sweep
// reads only the newest page once it is recorded. A store that refused the
// whole walk's rows leaves it unrecorded, and the next pass walks the list
// whole again; the pass the store takes records it, and the one after reads
// the newest page alone.
func TestDeploymentsReadIsMarkedOnceEverySinkTookTheRows(t *testing.T) {
	t.Parallel()
	r, srv := deployRunner(t)
	down := errors.New("503 Service Unavailable")
	store := &captured{name: "store", fail: func() error { return down }}
	r.Sinks = []sink.Sink{store}
	now := time.Now()

	if err := r.repoFamilies(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if _, paged, _ := srv.asked(0); paged != 1 {
		t.Fatalf("the first pass followed the cursor %d times, want the whole list walked once", paged)
	}
	if got := store.measured("gh_deployment"); got != 2 {
		t.Fatalf("the first pass offered %d deployments, want both pages' two", got)
	}
	if len(r.State.DeploymentsRead) != 0 {
		t.Fatalf("deployments_read recorded %v although the store refused the rows", r.State.DeploymentsRead)
	}

	store.fail = nil
	first := len(srv.queries)
	later := now.Add(time.Hour)
	if err := r.repoFamilies(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if _, paged, _ := srv.asked(first); paged != 1 {
		t.Errorf("the pass after a refusal followed the cursor %d times, want the whole list walked again", paged)
	}
	if got := r.State.DeploymentsRead["o/shipped"]; !got.Equal(later) {
		t.Errorf("deployments_read of o/shipped = %s, want the pass the store took, %s", got, later)
	}
	if _, read := r.State.DeploymentsRead["o/never"]; read {
		t.Error("a repository asked bare was recorded as read with its statuses")
	}

	second := len(srv.queries)
	if err := r.repoFamilies(t.Context(), later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, paged, _ := srv.asked(second); paged != 0 {
		t.Errorf("a recorded repository's list was walked past its newest page %d times", paged)
	}
}

// TestUndeployedSurvivesARestart: a repository that has never deployed is
// asked without its statuses, five to a point, and the next process knows it
// from the cache file. A file that says nothing asks it with its statuses
// once, which is what an upgrade's first pass does.
func TestUndeployedSurvivesARestart(t *testing.T) {
	t.Parallel()
	r, srv := deployRunner(t)
	dir := t.TempDir()
	r.CacheFile = filepath.Join(dir, "state-cache.bin")
	r.Sinks = []sink.Sink{&captured{name: "store"}}
	now := time.Now()
	if err := r.repoFamilies(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	queries, _, bare := srv.asked(0)
	if bare != 0 || len(queries) == 0 {
		t.Fatalf("the first pass asked %d bare batches of %d, want none: nothing said o/never had not deployed", bare, len(queries))
	}
	if !r.undeployed["o/never"] || r.undeployed["o/shipped"] {
		t.Fatalf("undeployed = %v, want o/never alone", r.undeployed)
	}
	r.cacheDirty = true
	if err := r.SaveCache(); err != nil {
		t.Fatal(err)
	}

	next, srv2 := deployRunner(t)
	next.CacheFile = r.CacheFile
	next.State = r.State
	next.Sinks = r.Sinks
	next.loadCache(now)
	if !next.undeployed["o/never"] || len(next.undeployed) != 1 {
		t.Fatalf("the next process read undeployed %v, want o/never alone", next.undeployed)
	}
	if err := next.repoFamilies(t.Context(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	queries, _, bare = srv2.asked(0)
	if bare != 1 {
		t.Fatalf("%d bare batches in %d queries, want o/never asked bare once", bare, len(queries))
	}
	for _, q := range queries {
		if strings.Contains(q, "fragment deploypagebare on") && strings.Contains(q, `name: "shipped"`) {
			t.Errorf("a repository that has deployed was asked bare: %s", q)
		}
		if !strings.Contains(q, "fragment deploypagebare on") && strings.Contains(q, `name: "never"`) {
			t.Errorf("a repository that never deployed was asked with its statuses: %s", q)
		}
	}
}

// TestABackfillSettlesTheBatchMarksWithTheBatch: a backfill that keeps a
// checkpoint writes the batch on its own and then each repository, which a
// batch-only family writes nothing for. The marks the batch learned went with
// the first repository's empty write, delivered whatever became of the batch,
// so a refused batch would have recorded its lists as read.
func TestABackfillSettlesTheBatchMarksWithTheBatch(t *testing.T) {
	t.Parallel()
	r, _ := deployRunner(t)
	r.Backfill = true
	progress, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r.Cfg, ""), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r.Progress = progress
	down := errors.New("503 Service Unavailable")
	store := &captured{name: "store", fail: func() error { return down }}
	r.Sinks = []sink.Sink{store}
	if onceErr := r.Once(t.Context()); onceErr != nil {
		t.Fatal(onceErr)
	}
	if store.measured("gh_deployment") == 0 {
		t.Fatal("the backfill offered no deployment, so this proves nothing")
	}
	if len(r.State.DeploymentsRead) != 0 {
		t.Errorf("a refused batch recorded deployments_read %v", r.State.DeploymentsRead)
	}

	r2, _ := deployRunner(t)
	r2.Backfill = true
	progress2, err := OpenProgress(filepath.Join(t.TempDir(), "progress.json"), "test-build", ScopeOf(r2.Cfg, ""), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r2.Progress = progress2
	r2.Sinks = []sink.Sink{&captured{name: "store"}}
	if onceErr := r2.Once(t.Context()); onceErr != nil {
		t.Fatal(onceErr)
	}
	if _, read := r2.State.DeploymentsRead["o/shipped"]; !read {
		t.Errorf("a backfill whose batch every sink took did not record the list it walked to the end: %v", r2.State.DeploymentsRead)
	}
}
