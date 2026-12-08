package collect

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// sameSecondRuns is a listing of two runs of one workflow, event, conclusion
// and actor that finished in the same second, the larger id first, which is
// not always GitHub's order: measured on 2026-12-08, twelve inversions in one
// repository's newest hundred.
func sameSecondRuns(first, second int64) string {
	row := func(id int64) string {
		return fmt.Sprintf(`{"id": %d, "name": "CI", "path": ".github/workflows/ci.yml", "event": "push",
			"status": "completed", "conclusion": "startup_failure", "run_attempt": 1, "run_number": %d,
			"html_url": "https://github.com/octocat/hello-world/actions/runs/%d",
			"created_at": "2026-11-14T14:41:05Z", "run_started_at": "2026-11-14T14:41:05Z",
			"updated_at": "2026-11-14T14:41:07Z", "triggering_actor": {"login": "octocat"}}`, id, id%1000, id)
	}
	return `{"total_count": 2, "workflow_runs": [` + row(first) + `,` + row(second) + `]}`
}

// sameSecondJobs is one run's jobs: a job named build whose one step finished
// in the same second as the other run's.
func sameSecondJobs(job int64) string {
	return fmt.Sprintf(`{"jobs": [{"id": %d, "name": "build", "status": "completed", "conclusion": "failure",
		"started_at": "2026-11-14T14:41:06Z", "completed_at": "2026-11-14T14:41:07Z", "run_attempt": 1,
		"html_url": "https://github.com/octocat/hello-world/actions/runs/1/job/%d",
		"steps": [{"name": "Set up job", "number": 1, "conclusion": "failure",
			"started_at": "2026-11-14T14:41:06Z", "completed_at": "2026-11-14T14:41:07Z"}]}]}`, job, job)
}

// sameSecond serves two runs of one second and their jobs.
func sameSecond(t *testing.T, listing string) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(listing))
	})
	for run, job := range map[int64]int64{51: 7001, 52: 7002} {
		f.handle("/repos/octocat/hello-world/actions/runs/"+strconv.FormatInt(run, 10)+"/jobs",
			func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(sameSecondJobs(job))) })
	}
	return f
}

func TestJobsAndStepsNameTheirRunAndJob(t *testing.T) {
	t.Parallel()
	f := sameSecond(t, sameSecondRuns(52, 51))
	points, err := Actions{Jobs: true, Walk: Walk{Pages: 1}}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	jobs := only(t, points, "gh_workflow_job")
	if len(jobs) == 0 {
		t.Fatal("got no job")
	}
	for _, j := range jobs {
		if id := fieldInt(t, j, "job_id"); id != 7001 && id != 7002 {
			t.Errorf("job carries job_id %d, want its own", id)
		}
	}
	// A step names no run or job a store could tell two apart by, so the two
	// runs' steps are one row, the newest job's, whichever order the runs were
	// listed in.
	steps := only(t, points, "gh_workflow_step")
	if len(steps) != 1 || fieldInt(t, steps[0], "job_id") != 7002 || fieldInt(t, steps[0], "run_id") != 52 {
		t.Errorf("steps %v, want one row, the newest job's, naming its run and job", steps)
	}
	if len(sink.Distinct(points)) != len(points) {
		t.Errorf("the batch carries an item twice: %v", points)
	}
}

func TestTheFoldedItemsNameTheirMember(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/notifications", "notifications.json")
	f.file("/repos/octocat/hello-world/code-scanning/analyses", "code_scanning_analyses.json")
	f.file("/repos/octocat/hello-world/actions/artifacts", "artifacts.json")

	inbox, err := (&Notifications{}).Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	analyses, err := Analyses{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := Artifacts{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for measurement, points := range map[string][]sink.Point{
		"gh_notification": inbox, "gh_code_scanning_analysis": analyses, "gh_artifact": artifacts,
	} {
		rows := only(t, points, measurement)
		if len(rows) == 0 {
			t.Errorf("the fixture wrote no %s", measurement)
		}
		for _, p := range rows {
			if p.Member == "" {
				t.Errorf("a %s names no member, so two of one second would be one row counting one", measurement)
			}
		}
	}
	for _, p := range only(t, artifacts, "gh_artifact") {
		if fieldInt(t, p, "artifacts") != 1 {
			t.Errorf("an artifact counts %v, want 1", p.Fields["artifacts"])
		}
	}
}

func TestACutWalkLeavesItsOldestSecondAndOneThatRanOutKeepsIt(t *testing.T) {
	t.Parallel()
	at := func(sec int) sink.Point {
		return sink.Point{Measurement: "gh_notification", Time: testNow.Add(-time.Duration(sec) * time.Second), Member: strconv.Itoa(sec)}
	}
	points := []sink.Point{at(1), at(2), at(3), at(3), {Measurement: "gh_event", Time: testNow.Add(-9 * time.Second)}}
	got := withoutEdge(points, "gh_notification")
	if len(got) != 3 || got[2].Measurement != "gh_event" {
		t.Errorf("withoutEdge kept %v, want the two newer threads and the other measurement", got)
	}
}
