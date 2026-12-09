package collect

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func jobLogRoutes(t *testing.T, f *fixtureServer) {
	t.Helper()
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs_failed.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs_failed.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163100/jobs", "actions_jobs_failed.json")
	// GitHub answers the log request with a redirect to object storage, which
	// is another host.
	storage := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(storage.Close)
	f.handle("/repos/octocat/hello-world/actions/jobs/2000000011/logs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/storage/2000000011.txt", http.StatusFound)
	})
	f.handle("/repos/octocat/hello-world/actions/jobs/2000000010/logs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/storage/2000000010.txt", http.StatusFound)
	})
	f.file("/storage/2000000011.txt", "job_log.txt")
	f.file("/storage/2000000010.txt", "job_log.txt")
}

func TestJobLogsOnlyFailedJobsTailOnly(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)

	points, err := JobLogs{Since: testNow.AddDate(0, 0, -30), Tail: 3}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	runs := f.calls("/repos/octocat/hello-world/actions/runs")
	if len(runs) != 1 || runs[0].Query["status"] != "failure" {
		t.Errorf("run list calls = %d, query %v: GitHub filters the failures, not this", len(runs), runs[0].Query)
	}
	// The January run predates Since, so its jobs are never asked for.
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163100/jobs")); n != 0 {
		t.Errorf("jobs of a run older than Since fetched %d times", n)
	}
	// Only the failed job's log is fetched; the successful build's is not.
	if n := len(f.calls("/repos/octocat/hello-world/actions/jobs/2000000010/logs")); n != 0 {
		t.Errorf("the successful job's log was fetched %d times", n)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/jobs/2000000011/logs")); n != 1 {
		t.Errorf("the failed job's log was fetched %d times, want 1", n)
	}
	// The redirect to storage must arrive without the token.
	storage := f.calls("/storage/2000000011.txt")
	if len(storage) != 1 {
		t.Fatalf("storage fetched %d times", len(storage))
	}
	if got := storage[0].Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization %q followed the redirect to storage", got)
	}

	lines := only(t, points, "gh_job_log")
	if len(lines) != 3 {
		t.Fatalf("got %d log lines, want the tail of 3", len(lines))
	}
	for _, p := range lines {
		if p.Tags["workflow"] != ".github/workflows/ci.yml" || p.Tags["job_name"] != "test" || p.Tags["run"] != "1000163134" {
			t.Errorf("log tags = %v", p.Tags)
		}
		line, _ := p.Fields["line"].(string)
		if strings.ContainsRune(line, 0x1b) {
			t.Errorf("ANSI escape survived in %q", line)
		}
		if strings.HasPrefix(line, "2026-") {
			t.Errorf("timestamp not peeled off the line: %q", line)
		}
	}
	if got := lines[0].Fields["line"]; got != "    client_test.go:42: second request did not send If-None-Match" {
		t.Errorf("first tail line = %q", got)
	}
	if got := lines[2].Fields["line"]; got != "Error: Process completed with exit code 1." {
		t.Errorf("last tail line = %q, color codes must be stripped", got)
	}
	// Stamped at the moment the line was printed, from the line itself.
	if want := time.Date(2026, 9, 6, 14, 5, 55, 0, time.UTC); !lines[2].Time.Equal(want) {
		t.Errorf("last line stamped %s, want %s from the line", lines[2].Time, want)
	}
	if want := time.Date(2026, 9, 6, 14, 5, 53, 0, time.UTC); !lines[0].Time.Equal(want) {
		t.Errorf("first tail line stamped %s, want %s", lines[0].Time, want)
	}
}

// TestJobLogsAskForTheFailuresOfTheWindowOnly: the failure list is filtered
// on the server by creation date, from the day thirty one days before the
// window opened, which is as far back as a re-run can reach; the URL repeats
// within the day so the ETag holds; and the exact cut at Since, by when the
// run finished, still happens here.
func TestJobLogsAskForTheFailuresOfTheWindowOnly(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)

	// The 8th of September at 15:04:05, minus two hours, minus thirty one
	// days, is the 8th of August at 13:04:05: the filter asks from that day's
	// midnight so that every sweep of the day asks for the same URL.
	since := testNow.Add(-2 * time.Hour)
	if _, err := (JobLogs{Since: since}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	calls := f.calls("/repos/octocat/hello-world/actions/runs")
	if len(calls) != 1 {
		t.Fatalf("made %d run list requests, want 1", len(calls))
	}
	if got, want := calls[0].Query["created"], ">=2026-08-08T00:00:00Z"; got != want {
		t.Errorf("created = %q, want %q: the day a re-run could still reach back to", got, want)
	}
	if calls[0].Query["status"] != "failure" {
		t.Errorf("status = %q, the filter must not replace the failure filter", calls[0].Query["status"])
	}
	// The window is two hours and the fixture's failure is two days old: the
	// server would have served it, and the cut at Since drops it.
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163134/jobs")); n != 0 {
		t.Errorf("jobs of a run that finished before Since fetched %d times", n)
	}

	// Since ten hours later, before the day turns: same URL.
	if _, err := (JobLogs{Since: since.Add(10 * time.Hour)}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	calls = f.calls("/repos/octocat/hello-world/actions/runs")
	if len(calls) != 2 || calls[1].Query["created"] != calls[0].Query["created"] {
		t.Errorf("a sweep ten hours later asked created=%q, want the same %q so the ETag holds",
			calls[1].Query["created"], calls[0].Query["created"])
	}

	// No window, no filter: a backfill without a bound wants the whole list.
	if _, err := (JobLogs{}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	calls = f.calls("/repos/octocat/hello-world/actions/runs")
	if _, filtered := calls[2].Query["created"]; filtered {
		t.Errorf("a collector without Since filtered by created=%q", calls[2].Query["created"])
	}
}

// TestJobLogsStillSeeTheReRunOfAnOldFailure: a re-run keeps the created_at
// of its first attempt, so a failure that finished inside the window may
// have been created weeks ago. The fake refuses a bound that would have
// hidden it, as GitHub would silently have.
func TestJobLogsStillSeeTheReRunOfAnOldFailure(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)
	// Created three weeks before the sweep, re-run and failed ten minutes ago.
	created := testNow.AddDate(0, 0, -21)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		bound := strings.TrimPrefix(r.URL.Query().Get("created"), ">=")
		from, err := time.Parse(time.RFC3339, bound)
		if err != nil || from.After(created) {
			// What GitHub answers a bound past the run: nothing.
			_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
			return
		}
		_, _ = w.Write(repeat(t, "actions_runs_failed.json", "workflow_runs", 1, func(_ int, row map[string]any) {
			row["id"] = 1000163134
			row["run_attempt"] = 3
			row["created_at"] = created.Format(time.RFC3339)
			row["updated_at"] = testNow.Add(-10 * time.Minute).Format(time.RFC3339)
		}))
	})
	points, err := JobLogs{Since: testNow.Add(-2 * time.Hour)}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(only(t, points, "gh_job_log")) == 0 {
		t.Error("the re-run of a three week old failure, which failed inside the window, produced no log lines")
	}
}

// The tag set has to be the one gh_workflow_run publishes, or the log lines
// cannot be grouped with the run they came from, and it has to stay bounded:
// the fixture's run is dynamically named after a pull request, which is the
// value that made the old tag one series per pull request.
func TestJobLogsAreTaggedByWorkflowPathAndNeverByBranch(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)

	points, err := JobLogs{Since: testNow.AddDate(0, 0, -30), Tail: 3}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, points, "gh_job_log") {
		if got := p.Tags["workflow"]; got != ".github/workflows/ci.yml" {
			t.Errorf("workflow tag = %q, want the path the run list carries", got)
		}
		if got := p.Tags["workflow"]; strings.Contains(got, "PR #495") {
			t.Errorf("workflow tag = %q, which is the run's dynamic name", got)
		}
		if _, isTag := p.Tags["branch"]; isTag {
			t.Errorf("branch is a tag again: %v", p.Tags)
		}
		// Demoted rather than dropped, and renamed because InfluxDB 3 would
		// reject a field that reuses the old tag's column name.
		if got, _ := p.Fields["head_branch"].(string); got != "feature/x" {
			t.Errorf("head_branch field = %q, want the run's branch as a value", got)
		}
	}
}

func TestJobLogsStripsTheByteOrderMark(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)
	points, err := JobLogs{Since: testNow.AddDate(0, 0, -30)}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	lines := only(t, points, "gh_job_log")
	// Six non-empty lines in the fixture; the default tail of 40 keeps all.
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want 6", len(lines))
	}
	first := lines[0]
	// Without the BOM stripped the first line would be the only one whose
	// date fails to parse and it would fall back to the job's completion.
	if want := time.Date(2026, 9, 6, 14, 5, 50, 123456700, time.UTC); !first.Time.Equal(want) {
		t.Errorf("first line stamped %s, want %s parsed from the line", first.Time, want)
	}
	if line, _ := first.Fields["line"].(string); strings.HasPrefix(line, "\ufeff") || !strings.HasSuffix(line, "Run go test ./...") {
		t.Errorf("first line = %q", line)
	}
}

func TestJobLogsMaxJobs(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	jobLogRoutes(t, f)
	// Both runs inside the window, so two failed jobs are candidates. A cap
	// of one stops after the first.
	points, err := JobLogs{Since: testNow.AddDate(-1, 0, 0), MaxJobs: 1}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/jobs/2000000011/logs")); n != 1 {
		t.Errorf("fetched the log %d times with MaxJobs 1", n)
	}
	if n := len(f.calls("/repos/octocat/hello-world/actions/runs/1000163100/jobs")); n != 0 {
		t.Errorf("the second run's jobs were listed %d times after the cap was hit", n)
	}
	if len(points) != 6 {
		t.Errorf("got %d lines", len(points))
	}
}

func TestJobLogsExpiredLogIsSkipped(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/repos/octocat/hello-world/actions/runs", "actions_runs_failed.json")
	f.file("/repos/octocat/hello-world/actions/runs/1000163134/jobs", "actions_jobs_failed.json")
	f.handle("/repos/octocat/hello-world/actions/jobs/2000000011/logs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGone) // GitHub deletes logs after ninety days
	})
	points, err := JobLogs{Since: testNow.AddDate(0, 0, -30)}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatalf("a 410 is a deleted log, not a failure: %v", err)
	}
	if len(points) != 0 {
		t.Errorf("got %d points", len(points))
	}
}

func TestJobLogsActionsDisabled(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	points, err := JobLogs{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil || len(points) != 0 {
		t.Errorf("err=%v points=%d", err, len(points))
	}
}

func TestStripANSI(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{"\x1b[36;1m=== RUN   TestETag\x1b[0m", "=== RUN   TestETag"},
		{"\x1b[91mError:\x1b[0m done", "Error: done"},
		{"a\x1b[1;32;40mb\x1b[mc", "abc"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := stripANSI(tc.in); got != tc.want {
			t.Errorf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLastLines(t *testing.T) {
	t.Parallel()
	text := "\ufeffone\r\ntwo\r\n\r\n   \r\nthree\r\nfour\r\n"
	got := lastLines(text, 2)
	if len(got) != 2 || got[0] != "three" || got[1] != "four" {
		t.Errorf("lastLines = %q", got)
	}
	all := lastLines(text, 40)
	if len(all) != 4 || all[0] != "one" {
		t.Errorf("blank lines must be dropped and the BOM stripped: %q", all)
	}
	if empty := lastLines("", 5); len(empty) != 0 {
		t.Errorf("empty text gave %q", empty)
	}
}

func TestSplitLogLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, wantMsg string
		wantTime          time.Time
	}{
		{"timestamped", "2026-09-06T14:05:55.0000000Z FAIL", "FAIL", time.Date(2026, 9, 6, 14, 5, 55, 0, time.UTC)},
		{"no timestamp", "FAIL", "FAIL", time.Time{}},
		{"not a date", "hello world", "hello world", time.Time{}},
		{"leading space", " 2026-09-06T14:05:55Z x", " 2026-09-06T14:05:55Z x", time.Time{}},
		{"long token", strings.Repeat("x", 50) + " y", strings.Repeat("x", 50) + " y", time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			at, msg := splitLogLine(tc.in)
			if msg != tc.wantMsg || !at.Equal(tc.wantTime) {
				t.Errorf("splitLogLine(%q) = (%s, %q), want (%s, %q)", tc.in, at, msg, tc.wantTime, tc.wantMsg)
			}
		})
	}
}

// failedJobsServer serves runs failed runs of perRun failed jobs each, all
// finished an hour before testNow, every job with a log of one line.
func failedJobsServer(t *testing.T, runs, perRun int) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	finished := testNow.Add(-time.Hour).Format(time.RFC3339)
	var list []string
	for run := 1; run <= runs; run++ {
		list = append(list, fmt.Sprintf(`{"id":%d,"path":".github/workflows/ci.yml","status":"completed",`+
			`"conclusion":"failure","updated_at":%q}`, run, finished))
		var jobs []string
		for job := 1; job <= perRun; job++ {
			id := run*1000 + job
			jobs = append(jobs, fmt.Sprintf(`{"id":%d,"name":"job","conclusion":"failure","completed_at":%q}`, id, finished))
			f.handle(fmt.Sprintf("/repos/octocat/hello-world/actions/jobs/%d/logs", id), func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("boom\n"))
			})
		}
		body := `{"jobs":[` + strings.Join(jobs, ",") + `]}`
		f.handle(fmt.Sprintf("/repos/octocat/hello-world/actions/runs/%d/jobs", run), func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		})
	}
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"workflow_runs":[` + strings.Join(list, ",") + `]}`))
	})
	return f
}

// TestASweepReadsFiftyFailedJobsAndSaysWhenItStopsThere: ten was too few, 43
// failed jobs of the eleven days to 2026-12-02 were never read behind it, and
// nothing said so. Fifty are read now, and one line says when older failures
// of the window were left, which is when there were any and not when the last
// one was the fiftieth.
func TestASweepReadsFiftyFailedJobsAndSaysWhenItStopsThere(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		runs, perRun, max    int
		lines, warned, limit int
	}{
		{"the worst pass measured", 33, 1, 0, 33, 0, 0},
		{"exactly the limit", 10, 5, 0, 50, 0, 0},
		{"a run past it", 11, 5, 0, 50, 1, 50},
		{"a job past it", 1, 51, 0, 50, 1, 50},
		{"a limit of its own", 3, 1, 2, 2, 1, 2},
	} {
		f := failedJobsServer(t, tc.runs, tc.perRun)
		var warned [][]any
		points, err := JobLogs{
			Since: testNow.Add(-2 * time.Hour), MaxJobs: tc.max,
			Warn: func(_ string, args ...any) { warned = append(warned, args) },
		}.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		if len(points) != tc.lines || len(warned) != tc.warned {
			t.Errorf("%s: %d jobs read and %d lines logged, want %d and %d", tc.name, len(points), len(warned), tc.lines, tc.warned)
		}
		if tc.warned > 0 && fmt.Sprint(warned[0]) != fmt.Sprintf("[repo octocat/hello-world limit %d]", tc.limit) {
			t.Errorf("%s: the line says %v", tc.name, warned)
		}
	}
	// Nobody to tell is not a crash.
	f := failedJobsServer(t, 2, 1)
	if points, err := (JobLogs{MaxJobs: 1}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil || len(points) != 1 {
		t.Errorf("without Warn: %d points, %v", len(points), err)
	}
}

// TestJobLogsSkipTheJobsAlreadyLogged: the window is two cadences wide, so
// the failures of the last cadence are in the next pass too, and each of
// their logs was asked for again, a charged redirect and a download of the
// whole log every time. A job a pass already read is not asked for, does not
// take one of the pass's slots, and is kept for as long as a pass sees it; a
// job whose log GitHub has not got is asked for again.
func TestJobLogsSkipTheJobsAlreadyLogged(t *testing.T) {
	t.Parallel()
	const logs = "/repos/octocat/hello-world/actions/jobs/%d/logs"
	earlier := testNow.Add(-30 * time.Minute)

	f := failedJobsServer(t, 1, 2)
	logged := map[int64]time.Time{1001: earlier}
	points, err := JobLogs{Since: testNow.Add(-2 * time.Hour), Logged: logged}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls(fmt.Sprintf(logs, 1001))); n != 0 {
		t.Errorf("the log of a job already read was asked for %d times", n)
	}
	if n := len(f.calls(fmt.Sprintf(logs, 1002))); n != 1 || len(points) != 1 {
		t.Errorf("the other job's log was asked for %d times and gave %d lines, want once and one", n, len(points))
	}
	if !logged[1001].Equal(testNow) || !logged[1002].Equal(testNow) {
		t.Errorf("logged = %v, want both jobs seen at this pass", logged)
	}

	// One slot, and the job already read does not take it.
	f = failedJobsServer(t, 1, 2)
	points, err = JobLogs{
		Since: testNow.Add(-2 * time.Hour), MaxJobs: 1, Logged: map[int64]time.Time{1001: earlier},
	}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.calls(fmt.Sprintf(logs, 1002))); n != 1 || len(points) != 1 {
		t.Errorf("with one slot, the job not yet read was asked for %d times and gave %d lines", n, len(points))
	}

	// A log GitHub answers 404 for is not one this pass read.
	f = failedJobsServer(t, 1, 1)
	f.status(fmt.Sprintf(logs, 1001), http.StatusNotFound, "Not Found")
	logged = map[int64]time.Time{}
	if _, err = (JobLogs{Since: testNow.Add(-2 * time.Hour), Logged: logged}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil {
		t.Fatal(err)
	}
	if len(logged) != 0 {
		t.Errorf("logged = %v after a 404, want nothing, so the log is asked for again", logged)
	}

	// Nil, which is a backfill's, asks for every log.
	f = failedJobsServer(t, 1, 2)
	if points, err = (JobLogs{Since: testNow.Add(-2 * time.Hour)}).Collect(ctx(t), f.Client, testRepo, testNow); err != nil || len(points) != 2 {
		t.Errorf("without Logged: %d lines, %v, want both jobs", len(points), err)
	}
}

// TestJobLogsLinesWithoutATimestampFollowThePreviousLine: a JSON summary a
// step prints is one timestamp and many lines without one. They were all
// stored at completed_at, where Loki kept one of each identical text and a
// store kept one row of the instant; each now follows the line before it, far
// enough after it that PostgreSQL, which keeps a microsecond, keeps both, but
// the last, which keeps completed_at so that a log read again overwrites the
// row an earlier release left there. Loki is sent every one of them at
// completed_at, where it already holds them, a repeated text a nanosecond
// after the one before it.
func TestJobLogsLinesWithoutATimestampFollowThePreviousLine(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	finished := testNow.Add(-time.Hour)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":1,"path":".github/workflows/ci.yml","status":"completed",`+
			`"conclusion":"failure","updated_at":%q}]}`, finished.Format(time.RFC3339))
	})
	f.handle("/repos/octocat/hello-world/actions/runs/1/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"jobs":[{"id":7,"name":"CI","conclusion":"failure","completed_at":%q}]}`,
			finished.Format(time.RFC3339))
	})
	printed := time.Date(2026, 9, 6, 14, 5, 50, 123456700, time.UTC)
	f.handle("/repos/octocat/hello-world/actions/jobs/7/logs", func(w http.ResponseWriter, _ *http.Request) {
		// A stamped line, then three identical lines without a stamp.
		_, _ = w.Write([]byte(printed.Format(time.RFC3339Nano) + " {\n},\n},\n},\n"))
	})
	points, err := JobLogs{Since: testNow.Add(-2 * time.Hour)}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 4 {
		t.Fatalf("got %d lines, want 4", len(points))
	}
	if !points[0].Time.Equal(printed) {
		t.Errorf("the stamped line is at %s, want %s", points[0].Time, printed)
	}
	for i := 1; i < len(points); i++ {
		if !points[i].Time.After(points[i-1].Time) || points[i].Fields["line"] != "}," {
			t.Errorf("line %d %q is at %s, after %s: want its own instant after the line before it",
				i, points[i].Fields["line"], points[i].Time, points[i-1].Time)
		}
		if want := finished.Add(time.Duration(i - 1)); !points[i].Event.Equal(want) {
			t.Errorf("line %d is sent to Loki at %s, want %s", i, points[i].Event, want)
		}
	}
	if !points[0].Event.IsZero() {
		t.Errorf("the stamped line is sent to Loki at %s, want its own instant", points[0].Event)
	}
	if last := points[len(points)-1]; !last.Time.Equal(finished) {
		t.Errorf("the last line without a timestamp is at %s, want completed_at %s", last.Time, finished)
	}
	// PostgreSQL keeps a microsecond: pgx truncates to it, and the SQL file's
	// text is rounded to it. The lines share every tag, so two that land on
	// one microsecond are one row there, the last overwriting the other.
	for _, reduce := range []struct {
		name string
		to   func(time.Time) time.Time
	}{
		{"truncated", func(at time.Time) time.Time { return at.Truncate(time.Microsecond) }},
		{"rounded", func(at time.Time) time.Time { return at.Round(time.Microsecond) }},
	} {
		for i := 1; i < len(points); i++ {
			if a, b := reduce.to(points[i-1].Time), reduce.to(points[i].Time); !b.After(a) {
				t.Errorf("%s to a microsecond, line %d is at %s and the line before it at %s: want each its own row",
					reduce.name, i, b, a)
			}
		}
	}
}

// TestLineInstants: lines before the first stamp count back from it, a tail
// with no stamp counts back from completed_at, the last line without a stamp
// is at completed_at, and every instant is distinct and, but for that line,
// in the order the lines were printed.
func TestLineInstants(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 9, 6, 14, 6, 0, 0, time.UTC)
	stamp := time.Date(2026, 9, 6, 14, 5, 50, 0, time.UTC)
	stamped := stamp.Format(time.RFC3339Nano) + " a"
	const us = time.Microsecond
	later := stamp.Add(time.Second).Format(time.RFC3339Nano) + " c"
	near := time.Date(2026, 9, 6, 14, 5, 50, 123455600, time.UTC)
	for _, tc := range []struct {
		name  string
		lines []string
		want  []time.Time
	}{
		{"all stamped", []string{stamped, later}, []time.Time{stamp, stamp.Add(time.Second)}},
		{
			"cut before the first stamp",
			[]string{"x", "y", stamped, later},
			[]time.Time{stamp.Add(-us), completed, stamp, stamp.Add(time.Second)},
		},
		{
			"cut before the first stamp, and a summary after it",
			[]string{"x", "y", stamped, "b", "}", "}", later},
			[]time.Time{
				stamp.Add(-2 * us), stamp.Add(-us), stamp, stamp.Add(us), stamp.Add(2 * us), completed,
				stamp.Add(time.Second),
			},
		},
		{"no stamp at all", []string{"x", "x", "x"}, []time.Time{completed.Add(-2 * us), completed.Add(-us), completed}},
		{
			// A stamped line less than a microsecond after the one the
			// unstamped lines follow holds the microsecond after it, and the
			// one it rounds to, so the line printed ahead of it goes past both.
			"a stamped line inside the microseconds after the line before",
			[]string{near.Format(time.RFC3339Nano) + " one", "two", "three", near.Add(1100).Format(time.RFC3339Nano) + " four"},
			[]time.Time{near, near.Truncate(us).Add(3 * us), completed, near.Add(1100)},
		},
		{
			// Only a stamped line inside completed_at's microsecond moves the
			// last unstamped line, to the first microsecond it does not hold.
			"a stamped line inside completed_at's microsecond",
			[]string{completed.Add(300).Format(time.RFC3339Nano) + " a", "x"},
			[]time.Time{completed.Add(300), completed.Add(us)},
		},
		{
			"a stamped line that rounds up to completed_at",
			[]string{completed.Add(-400).Format(time.RFC3339Nano) + " a", "x"},
			[]time.Time{completed.Add(-400), completed.Add(us)},
		},
		{"nothing", nil, []time.Time{}},
	} {
		got := lineInstants(tc.lines, completed)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if !got[i].Equal(tc.want[i]) {
				t.Errorf("%s: line %d at %s, want %s", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

// TestEveryLineWithoutATimestampHasAMicrosecondOfItsOwn: whatever the tail,
// no line without a timestamp shares a microsecond, truncated as pgx sends it
// or rounded as PostgreSQL reads the SQL file's text, with any other line, so
// each is a row of its own in every store; and the last of them keeps
// completed_at unless a stamped line holds that microsecond.
func TestEveryLineWithoutATimestampHasAMicrosecondOfItsOwn(t *testing.T) {
	t.Parallel()
	// Seeded, so that a failure is the same tail on every run.
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a reproducible fixture, not a secret
	completed := time.Date(2026, 9, 6, 14, 6, 0, 0, time.UTC)
	for range 20000 {
		lines, stamped := randomTail(random, completed)
		got := lineInstants(lines, completed)
		if i, j, ok := sharedMicrosecond(got, stamped); ok {
			t.Fatalf("lines %d and %d of %q share a microsecond (%s, %s)", i, j, lines, got[i], got[j])
		}
		last := -1
		for i := range stamped {
			if !stamped[i] {
				last = i
			}
		}
		if last >= 0 && !completedHeld(got, stamped, completed) && !got[last].Equal(completed) {
			t.Fatalf("the last line without a timestamp of %q is at %s, want completed_at %s", lines, got[last], completed)
		}
	}
}

// randomTail is a burst of lines up to fifty microseconds before completed,
// stamped to a tenth of a microsecond as GitHub stamps them, a few tenths
// apart, about half of them without a timestamp.
func randomTail(random *rand.Rand, completed time.Time) (lines []string, stamped []bool) {
	at := completed.Add(-time.Duration(random.IntN(50)) * time.Microsecond)
	for range 1 + random.IntN(12) {
		at = at.Add(time.Duration(random.IntN(25)) * 100)
		if random.IntN(2) == 0 {
			lines = append(lines, at.Format(time.RFC3339Nano)+" s")
			stamped = append(stamped, true)
			continue
		}
		lines = append(lines, "u")
		stamped = append(stamped, false)
	}
	return lines, stamped
}

// microsecondsKept is the microsecond a store keeps of an instant: truncated,
// as pgx sends it, and rounded, as PostgreSQL reads the SQL file's text.
var microsecondsKept = []func(time.Time) time.Time{
	func(at time.Time) time.Time { return at.Truncate(time.Microsecond) },
	func(at time.Time) time.Time { return at.Round(time.Microsecond) },
}

// sharedMicrosecond is two lines, one of them without a timestamp, that a
// store keeping microseconds would keep as one row.
func sharedMicrosecond(instants []time.Time, stamped []bool) (i, j int, shared bool) {
	for i = range instants {
		for j = range instants {
			if i == j || stamped[i] && stamped[j] {
				continue
			}
			for _, keep := range microsecondsKept {
				if keep(instants[i]).Equal(keep(instants[j])) {
					return i, j, true
				}
			}
		}
	}
	return 0, 0, false
}

// completedHeld says whether a stamped line holds completed_at's microsecond,
// the one case its last unstamped line moves.
func completedHeld(instants []time.Time, stamped []bool, completed time.Time) bool {
	for i := range instants {
		for _, keep := range microsecondsKept {
			if stamped[i] && keep(instants[i]).Equal(completed) {
				return true
			}
		}
	}
	return false
}

// TestLokiInstants: every line without a stamp is sent to Loki at
// completed_at, where every release before 2.11.0 sent it, a text that
// repeats a nanosecond after the one before it, and a stamped line at its
// own instant.
func TestLokiInstants(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 9, 6, 14, 6, 0, 0, time.UTC)
	stamped := time.Date(2026, 9, 6, 14, 5, 50, 0, time.UTC).Format(time.RFC3339Nano) + " a"
	got := lokiInstants([]string{"}", stamped, "{", "}", "},", "}"}, completed)
	want := []time.Time{completed, {}, completed, completed.Add(1), completed, completed.Add(2)}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("sent at %v, want %v", got, want)
	}
	if zero := lokiInstants([]string{"}"}, time.Time{}); !zero[0].IsZero() {
		t.Errorf("a job with no completed_at is sent at %s, want the row's own instant", zero[0])
	}
}
