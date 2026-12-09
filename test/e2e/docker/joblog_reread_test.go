//go:build dockere2e

package docker

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// rereadNamespace is the schema, database and index prefix this test writes
// to, and drops when it ends.
const rereadNamespace = "joblogreread"

// rereadSQLFileSchema is the schema PostgreSQL reads this test's SQL file into.
const rereadSQLFileSchema = "joblogreread_sqlfile"

// rereadJobLog is a failed job's tail: two lines the tail cut the stamp of, a
// stamped line, a summary without timestamps whose closing lines repeat, with
// a line stamped a microsecond and a tenth after the one the summary follows
// in the middle of it, and stamped lines after it.
func rereadJobLog(printed time.Time) (text string, unstamped []bool) {
	var b strings.Builder
	for _, l := range []struct {
		after time.Duration
		text  string
	}{
		{-1, `  "cached": true`},
		{-1, `},`},
		{0, "Run ./scripts/check.sh"},
		{-1, `{`},
		{-1, `  "result": "failure",`},
		// Printed after the two lines above, and stamped 1.1 microseconds
		// after the line they follow, inside the microseconds a line each
		// after it would have taken.
		{1100 * time.Nanosecond, "  partial output"},
		{-1, `},`},
		{-1, `}`},
		{-1, `}`},
		{time.Second, "##[error]Process completed with exit code 1."},
		{2 * time.Second, "Cleaning up orphan processes"},
	} {
		if l.after >= 0 {
			b.WriteString(printed.Add(l.after).Format(time.RFC3339Nano) + " ")
		}
		b.WriteString(l.text + "\n")
		unstamped = append(unstamped, l.after < 0)
	}
	return b.String(), unstamped
}

// rereadRead is the job's log as this release reads it from GitHub, and which
// of its lines carry no timestamp.
//
// GitHub here is a server of its own rather than newSuiteGitHub's: the log is
// read in this process, by the collector's package, and no other process ever
// reads this server, so there is no second clock for the suite's instant to
// agree with; and the test compares two writes of its own, of a log the
// fixtures of the shared fake do not have. The job is still dated from
// suiteNow, so the package keeps one instant.
func rereadRead(ctx context.Context, t *testing.T, finished time.Time) ([]sink.Point, []bool) {
	t.Helper()
	text, unstamped := rereadJobLog(finished.Add(-30*time.Second + 123456700*time.Nanosecond))
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/actions/runs":
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":1,"path":".github/workflows/ci.yml","status":"completed",`+
				`"conclusion":"failure","updated_at":%q}]}`, finished.Format(time.RFC3339))
		case "/repos/o/r/actions/runs/1/jobs":
			_, _ = fmt.Fprintf(w, `{"jobs":[{"id":7,"name":"CI","conclusion":"failure","completed_at":%q}]}`,
				finished.Format(time.RFC3339))
		case "/repos/o/r/actions/jobs/7/logs":
			_, _ = w.Write([]byte(text))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)
	client := ghapi.New("t", 0)
	client.SetBaseURL(gh.URL)
	points, err := collect.JobLogs{Since: finished.Add(-time.Hour)}.Collect(ctx, client,
		collect.Repo{Owner: "o", Name: "r", FullName: "o/r"}, finished.Add(time.Hour))
	if err != nil || len(points) != len(unstamped) {
		t.Fatalf("read %d lines of %d: %v", len(points), len(unstamped), err)
	}
	return points, unstamped
}

// asRun is the points as the log of another run, so that two reads of one
// log sit side by side in one store.
func asRun(points []sink.Point, run string) []sink.Point {
	out := make([]sink.Point, len(points))
	for i, p := range points {
		p.Tags = maps.Clone(p.Tags)
		p.Tags["run"] = run
		out[i] = p
	}
	return out
}

// asBefore2_11 is the points as every release up to 2.10.0 dated them: each
// line without a timestamp at the job's completed_at, in every sink.
func asBefore2_11(points []sink.Point, unstamped []bool, completed time.Time) []sink.Point {
	out := make([]sink.Point, len(points))
	for i, p := range points {
		p.Event = time.Time{}
		if unstamped[i] {
			p.Time = completed
		}
		out[i] = p
	}
	return out
}

// TestAJobLogReadAgainLeavesWhatOneReadLeaves: run "once" is a log 2.11.0
// read; run "again" is the same log stored by an earlier release and read
// again by 2.11.0, as the first joblogs pass after an upgrade and a backfill
// do. Every store, and Loki, ends holding the same lines of both, one per
// line: up to the fix, the row an earlier release kept at completed_at stayed
// beside the line's new instant, and Loki held every line without a timestamp
// twice.
func TestAJobLogReadAgainLeavesWhatOneReadLeaves(t *testing.T) {
	ctx := t.Context()
	s := Start(t)
	// Ten minutes before the suite's instant: Loki takes no entry older than
	// its horizon.
	finished := suiteNow().Add(-10 * time.Minute)
	points, unstamped := rereadRead(ctx, t, finished)
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	once, again := "1"+stamp, "2"+stamp

	if _, err := s.Psql(ctx, "DROP SCHEMA IF EXISTS "+rereadNamespace+" CASCADE; CREATE SCHEMA "+rereadNamespace+";"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		_, _ = s.Psql(bg, "DROP SCHEMA IF EXISTS "+rereadNamespace+" CASCADE;")
		_, _ = s.Psql(bg, "DROP SCHEMA IF EXISTS "+rereadSQLFileSchema+" CASCADE;")
		storeCall(bg, t, "DELETE", s.InfluxURL+"/api/v3/configure/database?db="+rereadNamespace, "", "")
		storeCall(bg, t, "DELETE", s.ElasticsearchURL+"/"+rereadNamespace+"-gh_job_log", "", "")
	})
	// The SQL file is written here and read by PostgreSQL below, into a schema
	// of its own: it is the one store that receives a line's time as text,
	// which PostgreSQL rounds to the microsecond where pgx truncates.
	sqlFile := filepath.Join(t.TempDir(), "gh_job_log.sql")
	stores := []sink.Sink{
		sink.Settle(sink.NewSQL("postgres", sqlFile, 0, 0), nil),
		sink.Settle(sink.NewPostgres(pgSinkDSN(s)+"&search_path="+rereadNamespace, 100), nil),
		sink.Settle(sink.NewElasticsearch(s.ElasticsearchURL, rereadNamespace, "", "", "", 100, 30*time.Second), nil),
		// Unless its exclude is changed InfluxDB leaves gh_job_log out; a
		// sink built here excludes nothing.
		sink.Settle(sink.NewInflux(s.InfluxURL, s.InfluxToken, "", rereadNamespace, 100, 30*time.Second), nil),
		sink.NewLoki(s.LokiURL+"/loki/api/v1/push", "", nil, 0, 0, 30*time.Second),
	}
	for _, batch := range [][]sink.Point{
		asRun(points, once),
		asRun(asBefore2_11(points, unstamped, finished), again),
		asRun(points, again),
	} {
		for _, w := range stores {
			if _, err := w.Write(ctx, batch); err != nil {
				t.Fatalf("%s: %v", w.Name(), err)
			}
		}
	}
	for _, w := range stores {
		_ = w.Close()
	}
	storeCall(ctx, t, "POST", s.ElasticsearchURL+"/"+rereadNamespace+"-gh_job_log/_refresh", "", "")
	statements, err := os.ReadFile(sqlFile)
	if err != nil {
		t.Fatal(err)
	}
	if out, loadErr := s.LoadSQL(ctx, strings.NewReader("DROP SCHEMA IF EXISTS "+rereadSQLFileSchema+" CASCADE; CREATE SCHEMA "+
		rereadSQLFileSchema+"; SET search_path TO "+rereadSQLFileSchema+";\n"+string(statements))); loadErr != nil {
		t.Fatalf("%v\n%s", loadErr, out)
	}

	postgresIn := func(schema string) func(run string) []string {
		return func(run string) []string {
			return strings.Split(strings.TrimSpace(asidePsqlRaw(ctx, t, s, `SELECT to_char("time" AT TIME ZONE 'UTC', `+
				`'YYYY-MM-DD"T"HH24:MI:SS.US') || ' ' || line FROM `+schema+`.gh_job_log WHERE run = '`+run+
				`' ORDER BY 1`)), "\n")
		}
	}
	held := map[string]func(run string) []string{
		"postgres":     postgresIn(rereadNamespace),
		"the SQL file": postgresIn(rereadSQLFileSchema),
		"influxdb": func(run string) []string {
			var rows []struct {
				Time string `json:"time"`
				Line string `json:"line"`
			}
			asideInfluxSQL(ctx, t, s, rereadNamespace, `SELECT "time", line FROM gh_job_log WHERE run = '`+run+
				`' ORDER BY "time"`, &rows)
			var out []string
			for _, r := range rows {
				out = append(out, r.Time+" "+r.Line)
			}
			return out
		},
		"elasticsearch": func(run string) []string {
			n := asideESCount(ctx, t, s, rereadNamespace+"-gh_job_log", "run:"+run)
			return slices.Repeat([]string{"document"}, max(n, 0))
		},
		"loki": func(run string) []string {
			return rereadLoki(ctx, t, s, finished, run, len(points))
		},
	}
	for name, read := range held {
		a, b := read(once), read(again)
		if len(a) != len(points) {
			t.Errorf("%s holds %d lines of one read of a log of %d:\n%s", name, len(a), len(points), strings.Join(a, "\n"))
		}
		if !slices.Equal(a, b) {
			t.Errorf("%s holds %d lines of a log read again, %d of one read:\nagain:\n%s\nonce:\n%s",
				name, len(b), len(a), strings.Join(b, "\n"), strings.Join(a, "\n"))
		}
	}
}

// asidePsqlRaw is psql's answer as it printed it, one row a line.
func asidePsqlRaw(ctx context.Context, t *testing.T, s *Stack, q string) string {
	t.Helper()
	out, err := s.Psql(ctx, q)
	if err != nil {
		t.Fatalf("%s: %v\n%s", q, err, out)
	}
	return out
}

// rereadLoki is the entries Loki holds of one run, their run left out so two
// runs compare, once at least want of them are queryable.
func rereadLoki(ctx context.Context, t *testing.T, s *Stack, finished time.Time, run string, want int) []string {
	t.Helper()
	var got []string
	err := WaitUntil(ctx, "the job_log entries of run "+run, 2*time.Minute, func(ctx context.Context) error {
		reads, err := lokiRange(ctx, s, "job_log", finished.Add(-time.Hour), finished.Add(time.Minute))
		if err != nil {
			return err
		}
		got = got[:0]
		for _, r := range reads {
			if strings.Contains(r.line, ` run="`+run+`"`) {
				got = append(got, strconv.FormatInt(r.at.UnixNano(), 10)+" "+strings.Replace(r.line, ` run="`+run+`"`, "", 1))
			}
		}
		if len(got) < want {
			return errNotYet(reads)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Loki never held the %d lines of run %s: %v", want, run, err)
	}
	slices.Sort(got)
	return got
}
