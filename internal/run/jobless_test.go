package run

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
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

// expiredBehind is a repository whose newest runs are newer successes, as
// many as given, and whose oldest by creation is a run nobody approved that
// GitHub expired a few minutes ago, which is where a listing ordered by
// creation puts it.
func expiredBehind(t *testing.T, newer int, listed *atomic.Int32) (*Runner, *kept) {
	t.Helper()
	now := time.Now().UTC()
	created := now.Add(-30*24*time.Hour - time.Hour)
	expired := created.Add(30*24*time.Hour + 8*time.Second)
	run := `{"id":%d,"run_attempt":1,"status":"completed","conclusion":%q,"event":"pull_request",` +
		`"path":".github/workflows/ci.yml","created_at":%q,"run_started_at":%q,"updated_at":%q}`
	var runs []string
	for i := 1; i <= newer; i++ {
		at := now.Add(-time.Duration(i) * time.Hour)
		runs = append(runs, fmt.Sprintf(run, 100+i, "success",
			at.Format(time.RFC3339), at.Format(time.RFC3339), at.Add(time.Minute).Format(time.RFC3339)))
	}
	runs = append(runs, fmt.Sprintf(run, 11, "failure",
		created.Format(time.RFC3339), created.Format(time.RFC3339), expired.Format(time.RFC3339)))
	handler := func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/repos/o/a/actions/runs":
			if req.URL.Query().Get("status") != "" {
				_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
				return
			}
			per, _ := strconv.Atoi(req.URL.Query().Get("per_page"))
			page, _ := strconv.Atoi(req.URL.Query().Get("page"))
			lo, hi := min((page-1)*per, len(runs)), min(page*per, len(runs))
			_, _ = fmt.Fprintf(w, `{"total_count":%d,"workflow_runs":[%s]}`, len(runs), strings.Join(runs[lo:hi], ","))
		case req.URL.Path == "/repos/o/a/actions/runs/11/jobs":
			listed.Add(1)
			_, _ = w.Write([]byte(`{"total_count":0,"jobs":[]}`))
		case strings.HasSuffix(req.URL.Path, "/jobs"):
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
	r.Sinks, r.CacheFile = []sink.Sink{store}, filepath.Join(t.TempDir(), "state-cache.bin")
	r.loadCache(time.Now())
	return r, store
}

// TestAnExpiredRunPastTheCapRanNothing: the first sweep, which is every run of
// the Action, lists the jobs of twenty runs a repository, and a run nobody
// approved is behind every run created in its 30 days. Left unlisted, it was
// written as a failure of 30 days, and on a busy repository, whose next sweep
// does not page back to it, it stayed one. A failure is listed past the cap.
func TestAnExpiredRunPastTheCapRanNothing(t *testing.T) {
	t.Parallel()
	for _, newer := range []int{24, 45} {
		t.Run(strconv.Itoa(newer), func(t *testing.T) {
			t.Parallel()
			var listed atomic.Int32
			r, store := expiredBehind(t, newer, &listed)
			if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			var rows []sink.Point
			for _, p := range store.rows("gh_workflow_run") {
				if p.Own == 11 {
					rows = append(rows, p)
				}
			}
			if len(rows) != 1 {
				t.Fatalf("%d rows of the expired run, want 1", len(rows))
			}
			if rows[0].Fields["jobless"] != true {
				t.Errorf("the expired run past the cap was written with jobless %v", rows[0].Fields["jobless"])
			}
			if d, ok := rows[0].Fields["duration_seconds"]; ok {
				t.Errorf("the expired run past the cap lasted %v s", d)
			}
			if n := listed.Load(); n != 1 {
				t.Errorf("its jobs were listed %d times, want once", n)
			}
		})
	}
}

// TestABackfillWithoutJobsKnowsARunThatRanNothing: a backfill told not to read
// jobs, in a process whose cache file no longer remembers the run, writes the
// run a sweep found had run nothing the same way, from its listing, and not
// as a failure of 30 days, which Elasticsearch, replacing the document whole,
// would keep.
func TestABackfillWithoutJobsKnowsARunThatRanNothing(t *testing.T) {
	t.Parallel()
	var listed atomic.Int32
	r, store := joblessProcess(t, filepath.Join(t.TempDir(), "state-cache.bin"), &listed)
	if err := r.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	theRunRanNothing(t, store, "the sweep")

	backfill, stored := joblessProcess(t, filepath.Join(t.TempDir(), "other-cache.bin"), &listed)
	no := false
	backfill.Cfg.Backfill.Jobs = &no
	backfill.Backfill = true
	if err := backfill.repoFamilies(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	theRunRanNothing(t, stored, "the backfill")
	if jobs := stored.rows("gh_workflow_job"); len(jobs) != 0 {
		t.Errorf("a backfill told not to read jobs wrote %d", len(jobs))
	}
}
