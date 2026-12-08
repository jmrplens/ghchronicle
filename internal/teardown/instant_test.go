package teardown

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// influx3Runs is an InfluxDB 3 holding gh_workflow_run with run_id, one run
// on a whole second in November 2026, and gh_workflow_job as 2.9.0 left it,
// with no job_id column and no row on a whole second whose url names a job.
func influx3Runs(t *testing.T, a *asked) *config.InfluxSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.note(r, "")
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/ping":
			_, _ = io.WriteString(w, `{"product_name":"InfluxDB 3 Enterprise","version":"3.12.3"}`)
		case strings.Contains(q, "information_schema.columns") && strings.Contains(q, "'gh_workflow_run'"):
			_, _ = io.WriteString(w, `[{"column_name":"run_id","data_type":"Int64"},`+
				`{"column_name":"workflow","data_type":"Dictionary(Int32, Utf8)"}]`)
		case strings.Contains(q, "information_schema.columns") && strings.Contains(q, "'gh_workflow_job'"):
			// What production's table answered on 2026-12-08: no job_id.
			_, _ = io.WriteString(w, `[{"column_name":"run_id","data_type":"Int64"},`+
				`{"column_name":"url","data_type":"Utf8"}]`)
		case strings.Contains(q, "information_schema.columns"):
			_, _ = io.WriteString(w, `[]`)
		case strings.HasPrefix(q, "SELECT min(time)"):
			_, _ = io.WriteString(w, `[{"oldest":"2025-10-30T07:06:59"}]`)
		case strings.HasPrefix(q, "SELECT count(*)"):
			_, _ = io.WriteString(w, `[{"n":4}]`)
		case strings.Contains(q, `"run_id" IS NOT NULL`) && strings.Contains(q, `"gh_workflow_run"`) &&
			inWindow(q, time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)):
			_, _ = io.WriteString(w, `[{"time":"2026-11-14T10:00:00"}]`)
		case strings.HasPrefix(q, `SELECT "time" FROM`):
			_, _ = io.WriteString(w, `[]`)
		default:
			t.Errorf("an unexpected question: %s", q)
		}
	}))
	t.Cleanup(srv.Close)
	return &config.InfluxSink{URL: srv.URL, Token: "t", Bucket: "github"}
}

// TestInfluxDB3IsAskedAboutAMoveAMonthAtATime: rows on a whole second that
// carry an id are found in the month that holds them, every alternative is
// its own question with no OR, which InfluxDB 3 Enterprise has cut short, a
// column the table lacks is never named, the walk reaches the oldest row,
// and nothing but a SELECT is sent.
func TestInfluxDB3IsAskedAboutAMoveAMonthAtATime(t *testing.T) {
	t.Parallel()
	a := &asked{}
	store := &influx{sink: influx3Runs(t, a)}
	runs, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"})
	if err != nil || !runs.Exists || !runs.Movable || runs.Unmovable != 4 {
		t.Errorf("runs = %+v, %v, want movable", runs, err)
	}
	a.seen = nil
	jobs, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url"})
	if err != nil || !jobs.Exists || jobs.Movable {
		t.Errorf("jobs = %+v, %v, want none movable", jobs, err)
	}
	var windows int
	var reached bool
	for _, q := range a.seen {
		if strings.Contains(q, "job_id") {
			t.Errorf("a column the table lacks was named: %s", q)
		}
		if strings.Contains(q, " OR ") && !strings.HasPrefix(q, "GET /api/v3/query_sql SELECT count(*)") {
			t.Errorf("a question about a move holds an OR: %s", q)
		}
		if strings.Contains(q, `SELECT "time" FROM`) {
			windows++
			if !strings.Contains(q, `"url" ~ '/job/[0-9]+$'`) {
				t.Errorf("a job's id is not read from the end of its url: %s", q)
			}
			reached = reached || strings.Contains(q, `"time" >= '2025-10`)
		}
	}
	if windows < 13 || !reached {
		t.Errorf("the jobs were asked about in %d windows, reaching the oldest row: %v", windows, reached)
	}
	absent, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_step", Moved: "job_id"})
	if err != nil || absent.Exists {
		t.Errorf("a table that is not there reads as %+v, %v", absent, err)
	}
	a.onlyRead(t)
}

// TestInfluxDB2IsNotAskedAboutAMove: it cannot make one, so it is left as
// it was.
func TestInfluxDB2IsNotAskedAboutAMove(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ping" {
			t.Errorf("InfluxDB 2 was asked %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("X-Influxdb-Version", "v2.7.12")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	store := &influx{sink: &config.InfluxSink{URL: srv.URL, Token: "t", Org: "o", Bucket: "github"}}
	if _, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"}); !errors.Is(err, ErrUntouched) {
		t.Errorf("InfluxDB 2 answered a move with %v", err)
	}
}

// TestElasticsearchIsAskedAboutAMoveByScript: the documents on a whole
// second are found by a script, and a cluster that refuses scripts is a
// store that did not answer, never one that holds none.
func TestElasticsearchIsAskedAboutAMoveByScript(t *testing.T) {
	t.Parallel()
	refuse := false
	a := &asked{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.note(r, "")
		switch {
		case r.URL.Path != "/gh-gh_workflow_run/_count":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"type":"index_not_found_exception"},"status":404}`)
		case len(body) == 0:
			_, _ = io.WriteString(w, `{"count":10}`)
		case refuse:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"illegal_argument_exception","reason":"cannot execute [inline] scripts"},"status":400}`)
		case !strings.Contains(string(body), "toEpochMilli() % 1000 == 0"):
			t.Errorf("a count about a move is not of the whole second: %s", body)
		case strings.Contains(string(body), `"must_not"`):
			_, _ = io.WriteString(w, `{"count":1}`)
		default:
			_, _ = io.WriteString(w, `{"count":4}`)
		}
	}))
	t.Cleanup(srv.Close)
	store := &elastic{sink: &config.ElasticsearchSink{URL: srv.URL, Prefix: "GH"}}
	spec := MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"}
	got, err := store.Whole(t.Context(), spec)
	if err != nil || !got.Exists || !got.Movable || got.Unmovable != 1 {
		t.Errorf("Whole = %+v, %v", got, err)
	}
	absent, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id"})
	if err != nil || absent.Exists {
		t.Errorf("an index that is not there reads as %+v, %v", absent, err)
	}
	refuse = true
	if _, err = store.Whole(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "scripts") {
		t.Errorf("a refused script reads as %v, want the store's reason", err)
	}
	a.onlyRead(t)
}

// windowOf is the span of rows a question reads, its end optional.
var windowOf = regexp.MustCompile(`"time" >= '([^']+)'(?: AND "time" < '([^']+)')?`)

// inWindow says whether a question reads the rows of instant at.
func inWindow(q string, at time.Time) bool {
	m := windowOf.FindStringSubmatch(q)
	if m == nil {
		return true
	}
	from, _ := time.Parse(time.RFC3339Nano, m[1])
	if at.Before(from) {
		return false
	}
	if m[2] == "" {
		return true
	}
	to, _ := time.Parse(time.RFC3339Nano, m[2])
	return at.Before(to)
}

// TestAnInfluxDB3BucketNothingWroteHoldsNothingToMove: a bucket no sweep has
// created yet answers 404 to every query, which is a store that holds no run
// on the second, not one that did not answer; any other 404 is still a
// failure.
func TestAnInfluxDB3BucketNothingWroteHoldsNothingToMove(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		body string
		ok   bool
	}{
		{`{"error":"query error: database not found: github"}`, true},
		{`{"error":"no such route"}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ping" {
				_, _ = io.WriteString(w, `{"product_name":"InfluxDB 3 Core","version":"3.12.3"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, c.body)
		}))
		store := &influx{sink: &config.InfluxSink{URL: srv.URL, Token: "t", Bucket: "github"}}
		w, err := store.Whole(t.Context(), MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"})
		srv.Close()
		if c.ok && (err != nil || w.Exists) {
			t.Errorf("a bucket nothing wrote answers %+v, %v, want nothing held", w, err)
		}
		if !c.ok && err == nil {
			t.Errorf("a 404 that is not a missing database was read as nothing held: %+v", w)
		}
	}
}
