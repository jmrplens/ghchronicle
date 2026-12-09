package collect

import (
	"bufio"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// JobLogs collects the text a failed job printed.
//
// This is the one thing here that is a log rather than a measurement, and it
// answers the question a chart never can: not "the build failed" but why. The
// duration of a failing job is a number; its last forty lines are the answer.
//
// Only failures, and only their tail. A successful job's output is thousands
// of lines nobody will read, GitHub deletes logs after the repository's
// retention period anyway, ninety days by default, and each one costs a
// request. Storing the tail of the failures is the whole value at a fraction
// of the cost.
type JobLogs struct {
	// Since bounds which runs are considered.
	Since time.Time
	// Tail is how many lines to keep from the end of each failed job. Zero
	// means 40.
	Tail int
	// MaxJobs caps how many failed jobs are fetched per repository per sweep.
	// Zero means sweepJobs.
	MaxJobs int
	// Walk bounds the failed-run list. GitHub keeps logs for the repository's
	// retention period, ninety days by default, so walking further is paying
	// for 410s.
	Walk Walk
	// Warn, when set, is told that a pass stopped at MaxJobs with failed runs
	// of its window still to look at. No later sweep reads them: each starts
	// again from the newest, and they are out of its window soon after. A
	// backfill does.
	Warn func(msg string, args ...any)
	// Logged is the failed jobs whose log an earlier pass already read, by
	// job id, with when a pass last saw each in its window, and Collect adds
	// to it. Their log is not asked for again. The window is two cadences
	// wide on purpose, so a run that failed in the last cadence is in the
	// next pass as well, and each log answers with a redirect that carries no
	// ETag, charged in full and followed by a download of the whole log:
	// between 2026-11-22 and 2026-12-09 the production proxy saw 2,345
	// fetches of 1,152 jobs, 943 of them fetched twice and 125 three times. A
	// job id is one attempt's, so the jobs of a re-run are read. Nil asks for
	// every log, which is what a backfill does.
	Logged map[int64]time.Time
}

// sweepJobs is how many failed jobs a sweep reads per repository.
//
// It was ten up to 2.8.0. Between 2026-11-21 and 2026-12-02, 28 passes stopped
// at ten, and 43 failed jobs near one of them were never read; the worst pass
// had about 33 in its window, so fifty would have read them all.
const sweepJobs = 50

// jobRef is the part of a run's job listing this collector needs: which job it
// was, and when it finished, which is the instant of the last line without a
// timestamp and the one Loki is sent every such line at (see lineInstants and
// lokiInstants).
type jobRef struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Conclusion  string    `json:"conclusion"`
	CompletedAt time.Time `json:"completed_at"`
}

func (j JobLogs) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	tail := j.Tail
	if tail <= 0 {
		tail = 40
	}
	maxJobs := j.MaxJobs
	if maxJobs <= 0 {
		maxJobs = sweepJobs
	}
	runs, err := j.failedRuns(ctx, c, repo)
	if err != nil {
		return nil, err
	}

	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point
	fetched := 0
	for i := range runs {
		run := &runs[i]
		if !j.Since.IsZero() && run.UpdatedAt.Before(j.Since) {
			continue
		}
		if fetched >= maxJobs {
			j.limitReached(repo, maxJobs)
			break
		}
		jobs, listErr := failedJobs(ctx, c, repo, run.ID)
		if listErr != nil {
			return points, listErr
		}
		for k := range jobs {
			job := &jobs[k]
			// Not counted against maxJobs, which bounds what a pass asks for.
			if j.readBefore(job.ID, now) {
				continue
			}
			if fetched >= maxJobs {
				j.limitReached(repo, maxJobs)
				return points, nil
			}
			fetched++
			pts, read, logErr := logTailPoints(ctx, c, repo, run, job, base, tail)
			if logErr != nil {
				return points, logErr
			}
			// Remembered beside the points that carry it, as Actions
			// remembers a run, since the runner keeps what a collector that
			// failed later returned.
			j.remember(job.ID, read, now)
			points = append(points, pts...)
		}
	}
	return points, nil
}

// readBefore reports whether an earlier pass read the log of the job, and
// marks it seen at now: seen again, it is still inside a window, and is kept
// for as long as a pass reaches it.
func (j JobLogs) readBefore(id int64, now time.Time) bool {
	if _, read := j.Logged[id]; !read {
		return false
	}
	j.Logged[id] = now
	return true
}

// remember keeps the job whose log a pass read. A log GitHub answered 404 or
// 410 for was not read, so one it had not finished storing is asked for again.
func (j JobLogs) remember(id int64, read bool, now time.Time) {
	if read && j.Logged != nil {
		j.Logged[id] = now
	}
}

// limitReached says that the rest of the window was not looked at. Whether it
// held a failed job is not known without the listing the limit saves.
func (j JobLogs) limitReached(repo Repo, limit int) {
	if j.Warn != nil {
		j.Warn("job log limit reached, the rest of this window is not looked at",
			"repo", repo.FullName, "limit", limit)
	}
}

// failedRuns lists the runs that failed, newest first.
//
// Asking GitHub for the failures rather than filtering here: it is one query
// parameter and it saves walking pages of successes.
//
// runRow is the same type actions.go decodes, because this is the same
// endpoint with a status filter. Sharing it is what keeps the two measurements
// taggable by the same identity: a second local struct is how gh_job_log came
// to tag the run's name long after gh_workflow_run stopped.
func (j JobLogs) failedRuns(ctx context.Context, c *ghapi.Client, repo Repo) ([]runRow, error) {
	var runs []runRow
	most := j.Walk.limit(1)
	for page := 1; page <= most; page++ {
		var batch struct {
			Runs []runRow `json:"workflow_runs"`
		}
		path := fmt.Sprintf("/repos/%s/actions/runs?status=failure&per_page=100&page=%d%s",
			repo.FullName, page, j.createdFilter())
		if _, _, err := c.GetJSON(ctx, path, &batch, ""); err != nil {
			if isSkippable(err) || isPaginationLimit(err) {
				break
			}
			return nil, err
		}
		runs = append(runs, batch.Runs...)
		if len(batch.Runs) < 100 || j.Walk.past(batch.Runs[len(batch.Runs)-1].UpdatedAt) {
			break
		}
	}
	return runs, nil
}

// rerunReach is how long before it finished a failure may have been created.
// GitHub lets a run be re-run for thirty days after its first attempt, and a
// re-run keeps the run's created_at: the newest failure of this account's
// busiest repository, measured on 2026-09-11, was the third attempt of a run
// created two hours before it finished, and a run re-run on the last day
// allowed may still take a day to fail. A margin the length of a job would
// have missed every re-run of a failure older than a morning.
const rerunReach = 31 * 24 * time.Hour

// createdFilter is the query that asks GitHub for the failures created since
// a re-run could still reach, rather than for its whole failure history.
//
// Without it the listing is the newest hundred failures the repository ever
// had, six hundred kilobytes a repository, for a window of an hour that is
// nearly always empty; with it, a month of failures, which on the busiest
// repository measured was sixty eight rows, a megabyte decompressed and sixty
// one kilobytes on the wire, and on most repositories a few rows or none.
// The bound is rounded down to the day so the URL, and with it the ETag,
// stays the same across the sweeps of that day: every distinct URL is a fresh
// 200 charged to the budget, forty eight a day per repository unrounded, one
// rounded, and within the day the page changes only when a failure is created
// or re-run, which is exactly when there is something to fetch. Collect still
// cuts at Since exactly, by when the run finished; the filter only decides
// what is worth downloading.
func (j JobLogs) createdFilter() string {
	if j.Since.IsZero() {
		return ""
	}
	from := j.Since.Add(-rerunReach).UTC().Truncate(24 * time.Hour)
	return "&created=" + url.QueryEscape(">="+from.Format(time.RFC3339))
}

// failedJobs is the jobs of one run that failed. A run whose job listing is
// gone answers with none, which is not a failure of the sweep.
func failedJobs(ctx context.Context, c *ghapi.Client, repo Repo, runID int64) ([]jobRef, error) {
	var res struct {
		Jobs []jobRef `json:"jobs"`
	}
	path := fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=100", repo.FullName, runID)
	if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
		if isSkippable(err) {
			return nil, nil
		}
		return nil, err
	}
	var failed []jobRef
	for _, job := range res.Jobs {
		if job.Conclusion == "failure" {
			failed = append(failed, job)
		}
	}
	return failed, nil
}

// logTailPoints turns the tail of one failed job's log into one point per
// line, and says whether GitHub still had the log: one it has deleted yields
// none and was not read.
func logTailPoints(ctx context.Context, c *ghapi.Client, repo Repo, run *runRow, job *jobRef,
	base map[string]string, tail int,
) (points []sink.Point, read bool, err error) {
	text, err := c.GetText(ctx, fmt.Sprintf("/repos/%s/actions/jobs/%d/logs", repo.FullName, job.ID))
	if err != nil {
		if isSkippable(err) {
			return nil, false, nil // GitHub deletes logs after the retention period
		}
		return nil, false, err
	}
	lines := lastLines(text, tail)
	instants := lineInstants(lines, job.CompletedAt)
	events := lokiInstants(lines, job.CompletedAt)
	for i, line := range lines {
		_, msg := splitLogLine(line)
		points = append(points, sink.Point{
			Measurement: "gh_job_log",
			Tags: merge(base, map[string]string{
				// The workflow file path, through the same helper
				// gh_workflow_run uses. The run's name is the pull
				// request title on a dynamically named run, so
				// tagging it minted a series per pull request here
				// too, and it left the two measurements keyed on
				// values that could not be joined.
				"workflow": workflowTag(run), "job_name": job.Name,
				// A series per run, which a log line genuinely is:
				// this is the only thing that says which run printed
				// it, and the family is off by default.
				"run": strconv.FormatInt(run.ID, 10),
			}),
			Fields: map[string]any{
				"line": msg,
				// Was a tag, and unbounded for the reason the run's
				// own branch was demoted: every pull request and
				// every Dependabot bump mints a name that is never
				// reused. Published under the API's own name, as on
				// gh_workflow_run, because InfluxDB 3 fixes a column
				// as a tag or a field the first time it sees it and
				// rejects every later write that disagrees, so
				// reusing "branch" would have meant dropping the
				// table (docs/sinks.md).
				"head_branch": run.Branch,
			},
			Time:  instants[i],
			Event: events[i],
		})
	}
	return points, true, nil
}

// lineInstants is the instant each line of a tail is stored at: its own
// timestamp, and for a line without one, such as the second and later lines
// of a JSON summary a step printed, the first microsecond after the line
// before it that no other line of the tail holds, except the last such line
// of the tail, which is stored at completed_at.
//
// Up to 2.10.0 every line without a timestamp was stored at the job's
// completed_at, so the lines of one summary fell on one instant, after
// everything else the job printed. A store behind sink.Settle keeps one row
// per identity, which here is one line per instant, and kept the last of them:
// of the 4,554 jobs Loki held from 2026-09-10 to 2026-12-09, 645 had lines on
// their completed_at, 4,393 lines, of which a store that keeps rows held one
// a job.
//
// That last line stays at completed_at so that a log an earlier release
// stored and this one reads again, in the pass after the upgrade or in a
// backfill, writes the same row over it rather than leaving it beside the
// line's new instant for good. What it costs is that line's place: it sorts
// after every line the job printed, as it did, where the others now sort
// where they were printed. GitHub's completed_at is a whole second, and in 5
// of those 645 jobs it fell up to 0.2 s before the last stamped line, which
// then sorts after it. Only a stamped line inside completed_at's microsecond
// moves it, to the first free one after, since the two would otherwise be one
// row in PostgreSQL and the SQL file; a store that keeps nanoseconds then
// keeps the row an earlier release left at completed_at beside it. None of
// those 645 jobs had such a line.
//
// Whole microseconds, because a microsecond is the finest instant PostgreSQL
// keeps: pgx truncates to it and the SQL file's text is rounded to it, and the
// lines of a job share every tag, so two lines in one microsecond are one row
// there, the last overwriting the other. GitHub stamps to a tenth of a
// microsecond, so a stamped line holds the microsecond it truncates to and the
// one it rounds to, and a line without a timestamp takes neither: a
// microsecond after the line before it, whatever was there, put it in the
// microsecond of a stamped line printed less than that after it (173 of those
// 645 jobs had two stamped lines under 40 microseconds apart). Such a stamped
// line sorts before the unstamped lines printed ahead of it, and every line
// keeps its row. Two stamped lines in one microsecond still share one in
// PostgreSQL and the SQL file, 4 of the 176,256 stamped lines Loki held: they
// stay at their own instants, since moving one would leave the row an earlier
// release stored at its own instant beside the moved one in every store that
// keeps nanoseconds.
//
// The lines before the first one with a timestamp, the end of output whose
// stamped first line the tail cut off, count back from that one; a tail with
// no timestamp at all counts back from completed_at, the only date the job
// gives it, which its last line keeps.
func lineInstants(lines []string, completed time.Time) []time.Time {
	instants := make([]time.Time, len(lines))
	stamped := make([]bool, len(lines))
	// taken is every microsecond, since the epoch, a line of the tail holds in
	// a store that keeps microseconds: the one it truncates to, and the next
	// when it rounds up to that, a tie included, whichever way a tie goes.
	taken := map[int64]bool{}
	roundsUp := func(at time.Time) bool { return at.Nanosecond()%int(time.Microsecond) >= int(time.Microsecond)/2 }
	take := func(at time.Time) {
		us := at.UnixMicro()
		taken[us] = true
		if roundsUp(at) {
			taken[us+1] = true
		}
	}
	free := func(us, step int64) int64 {
		for taken[us] {
			us += step
		}
		taken[us] = true
		return us
	}
	first, last := -1, -1
	for i, line := range lines {
		at, _ := splitLogLine(line)
		if at.IsZero() {
			last = i
			continue
		}
		instants[i], stamped[i] = at, true
		take(at)
		if first < 0 {
			first = i
		}
	}
	if last < 0 {
		return instants
	}
	if us := completed.UnixMicro(); taken[us] || roundsUp(completed) && taken[us+1] {
		instants[last] = time.UnixMicro(free(us+1, 1)).UTC()
	} else {
		instants[last] = completed
		take(completed)
	}
	var cursor int64
	for i := range lines {
		switch {
		case stamped[i]:
			cursor = instants[i].UnixMicro()
		case i != last && i > first && first >= 0:
			cursor = free(cursor+1, 1)
			instants[i] = time.UnixMicro(cursor).UTC()
		}
	}
	end, anchor := len(lines), instants[last]
	if first >= 0 {
		end, anchor = first, instants[first]
	}
	cursor = anchor.UnixMicro()
	for i := end - 1; i >= 0; i-- {
		if i == last {
			continue
		}
		cursor = free(cursor-1, -1)
		instants[i] = time.UnixMicro(cursor).UTC()
	}
	return instants
}

// lokiInstants is the instant Loki is sent each line of a tail at, which for
// a line without a timestamp is not its row's: completed_at, where every
// release before 2.11.0 sent it.
//
// Loki is handed every point rather than one per row, and keeps an entry per
// instant and text, the querier dropping one that matches another's instant,
// labels and text (Loki's documentation, "Timestamp ordering" and
// "Querier"). So such a line sent at its row's instant was a second entry
// beside the one Loki already held at completed_at, for every log read again,
// while at completed_at it is the same entry. Lines of one text are one entry
// there too, so the second and later of them go a nanosecond apart, after it:
// up to 2.10.0 Loki kept one line of each text, and 387 of the 631 jobs it
// held more than one line of at completed_at (2026-09-10 to 2026-12-09) held
// fewer than the tail's forty, 1,905 short in all, the closing braces of a
// summary among them. Zero for a stamped line, which Loki is sent at its own
// instant.
func lokiInstants(lines []string, completed time.Time) []time.Time {
	instants := make([]time.Time, len(lines))
	if completed.IsZero() {
		return instants
	}
	seen := map[string]int{}
	for i, line := range lines {
		if at, _ := splitLogLine(line); !at.IsZero() {
			continue
		}
		instants[i] = completed.Add(time.Duration(seen[line]))
		seen[line]++
	}
	return instants
}

// lastLines keeps the tail, which is where a failure explains itself.
func lastLines(text string, n int) []string {
	// GitHub writes a byte order mark before the first timestamp, which would
	// otherwise make the first line the only one that fails to parse its date.
	text = strings.TrimPrefix(text, "\ufeff")
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	ring := make([]string, 0, n)
	for sc.Scan() {
		line := stripANSI(strings.TrimRight(sc.Text(), "\r"))
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(ring) == n {
			ring = ring[1:]
		}
		ring = append(ring, line)
	}
	return ring
}

// stripANSI removes the color codes Actions writes into its logs.
//
// They are noise in a log store, they make a search for a word fail when the
// word happens to be colored, and the escape character itself is a control
// byte that has no business in a stored field.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			continue
		}
		// Skip to the end of the sequence: ESC [ params letter.
		i++
		if i < len(s) && s[i] == '[' {
			i++
			for i < len(s) && (s[i] == ';' || (s[i] >= '0' && s[i] <= '9')) {
				i++
			}
		}
		// i now points at the final letter, which the loop increment drops.
	}
	return b.String()
}

// splitLogLine peels off the RFC 3339 timestamp GitHub puts at the start of
// every line, so the log lands in the store at the moment it was printed
// rather than at the moment it was read.
func splitLogLine(line string) (at time.Time, text string) {
	space := strings.IndexByte(line, ' ')
	if space <= 0 || space > 40 {
		return time.Time{}, line
	}
	at, err := time.Parse(time.RFC3339Nano, line[:space])
	if err != nil {
		return time.Time{}, line
	}
	return at, line[space+1:]
}
