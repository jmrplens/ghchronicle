package run

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// joblessProcess is one process of the service against a repository with one
// run GitHub concluded failure without running a job, the way it expires a
// run nobody approved, and the cache file beside its state.
func joblessProcess(t *testing.T, cacheFile string, listed *atomic.Int32) (*Runner, *kept) {
	t.Helper()
	created := time.Now().Add(-30*24*time.Hour - time.Hour).UTC()
	expired := created.Add(30*24*time.Hour + 8*time.Second)
	handler := func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/o/a/actions/runs":
			if req.URL.Query().Get("status") != "" {
				_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[{"id":11,"run_attempt":1,"status":"completed",`+
				`"conclusion":"failure","event":"pull_request","path":".github/workflows/ci.yml",`+
				`"created_at":%q,"run_started_at":%q,"updated_at":%q}]}`,
				created.Format(time.RFC3339), created.Format(time.RFC3339), expired.Format(time.RFC3339))
		case "/repos/o/a/actions/runs/11/jobs":
			listed.Add(1)
			_, _ = w.Write([]byte(`{"total_count":0,"jobs":[]}`))
		default:
			http.NotFound(w, req)
		}
	}
	r := sweepRunner(t, handler)
	r.Cfg.Every = everyOnly("actions")
	if err := r.Cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r.repos = []collect.Repo{{Owner: "o", Name: "a", FullName: "o/a"}}
	store := &kept{}
	r.Sinks, r.CacheFile = []sink.Sink{store}, cacheFile
	r.loadCache(time.Now())
	return r, store
}

// theRunRanNothing fails unless every row of the run the store took says it
// ran no job and carries no duration.
func theRunRanNothing(t *testing.T, store *kept, process string) {
	t.Helper()
	rows := store.rows("gh_workflow_run")
	if len(rows) == 0 {
		t.Fatalf("%s wrote no row of the run", process)
	}
	for _, row := range rows {
		if row.Fields["jobless"] != true {
			t.Errorf("%s wrote the run with jobless %v, want true", process, row.Fields["jobless"])
		}
		if d, ok := row.Fields["duration_seconds"]; ok {
			t.Errorf("%s wrote the run that ran nothing as lasting %v s", process, d)
		}
	}
}

// TestARunThatRanNothingSaysSoAfterARestart: what the job listing answered
// crosses the restart in the cache file beside the runs whose jobs were
// written, so the next process writes the row of a run nobody approved the
// same way without listing its jobs again. Written without the field, the
// run would be a failure again in Elasticsearch, which replaces a document.
func TestARunThatRanNothingSaysSoAfterARestart(t *testing.T) {
	t.Parallel()
	var listed atomic.Int32
	cacheFile := filepath.Join(t.TempDir(), "state-cache.bin")

	first, store := joblessProcess(t, cacheFile, &listed)
	if err := first.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	theRunRanNothing(t, store, "the first process")
	if err := first.SaveCache(); err != nil {
		t.Fatal(err)
	}
	head, _, err := readCache(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(head.Expanded) != 1 || head.Expanded[0].Jobs != jobsNone {
		t.Fatalf("the cache file keeps %+v, want the run and that its listing named no job", head.Expanded)
	}

	second, store2 := joblessProcess(t, cacheFile, &listed)
	if err = second.repoFamilies(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	theRunRanNothing(t, store2, "the second process")
	if n := listed.Load(); n != 1 {
		t.Errorf("the jobs were listed %d times across the two processes, want once", n)
	}
}

// TestACacheFileOfAnEarlierReleaseListsAFailureAgain: a file written before
// the listings' answers were kept says which runs' jobs were written and not
// whether they ran any. Production's four runs of jmrplens/TFG-TFM_EPS were
// listed by 2.10.0 while they waited, under the attempt GitHub will fail them
// in, and without a second listing they would be written as failures.
func TestACacheFileOfAnEarlierReleaseListsAFailureAgain(t *testing.T) {
	t.Parallel()
	var listed atomic.Int32
	cacheFile := filepath.Join(t.TempDir(), "state-cache.bin")
	head := cacheHeader{
		Written:  time.Now(),
		Expanded: []expandedRun{{ID: 11, Attempt: 1, Listed: time.Now().Add(-time.Hour).Unix()}},
		Stores:   []string{"kept"},
	}
	if err := writeCache(cacheFile, &head, nil); err != nil {
		t.Fatal(err)
	}
	r, store := joblessProcess(t, cacheFile, &listed)
	if _, remembered := r.expanded[collect.RunKey{ID: 11, Attempt: 1}]; !remembered {
		t.Fatal("the run of the earlier file is not remembered, so this proves nothing")
	}
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	theRunRanNothing(t, store, "the process after the upgrade")
	if n := listed.Load(); n != 1 {
		t.Errorf("the failed run of the earlier file was listed %d times, want once", n)
	}
}
