package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// rereadLog is a failed job's tail as GitHub serves it: two lines whose stamp
// the tail cut off, a stamped line, a summary printed without timestamps whose
// closing lines repeat, and two stamped lines after it. Its last line without
// a timestamp is followed by stamped ones, so the line that keeps
// completed_at is not the tail's last.
func rereadLog(printed time.Time) (text string, unstamped []bool) {
	lines := []struct {
		at   time.Duration
		text string
	}{
		{-1, `  "cached": true`},
		{-1, `},`},
		{0, "Run ./scripts/check.sh"},
		{-1, `{`},
		{-1, `  "result": "failure",`},
		{-1, `},`},
		{-1, `}`},
		{-1, `}`},
		{time.Second, "##[error]Process completed with exit code 1."},
		{2 * time.Second, "Cleaning up orphan processes"},
	}
	var b strings.Builder
	for _, l := range lines {
		if l.at >= 0 {
			b.WriteString(printed.Add(l.at).Format(time.RFC3339Nano) + " ")
		}
		b.WriteString(l.text + "\n")
		unstamped = append(unstamped, l.at < 0)
	}
	return b.String(), unstamped
}

// rereadPoints is the job's log as this release reads it, from a fake GitHub.
func rereadPoints(t *testing.T, finished, printed time.Time) (points []sink.Point, unstamped []bool) {
	t.Helper()
	f := newFixtureServer(t)
	text, unstamped := rereadLog(printed)
	f.handle("/repos/octocat/hello-world/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":1,"path":".github/workflows/ci.yml","status":"completed",`+
			`"conclusion":"failure","updated_at":%q}]}`, finished.Format(time.RFC3339))
	})
	f.handle("/repos/octocat/hello-world/actions/runs/1/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"jobs":[{"id":7,"name":"CI","conclusion":"failure","completed_at":%q}]}`,
			finished.Format(time.RFC3339))
	})
	f.handle("/repos/octocat/hello-world/actions/jobs/7/logs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(text))
	})
	points, err := JobLogs{Since: finished.Add(-time.Hour)}.Collect(ctx(t), f.Client, testRepo, finished.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != len(unstamped) {
		t.Fatalf("read %d lines, want %d", len(points), len(unstamped))
	}
	return points, unstamped
}

// asAnEarlierReleaseRead is the same lines as every release up to 2.10.0
// dated them: a line without a timestamp at the job's completed_at, in every
// sink.
func asAnEarlierReleaseRead(points []sink.Point, unstamped []bool, completed time.Time) []sink.Point {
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

// rowStore is what a store that keeps rows holds: one line per identity, the
// last written, with time kept to the precision the store keeps.
type rowStore struct {
	precision time.Duration
	rows      map[string]string
}

func (r *rowStore) Name() string { return "rows" }
func (r *rowStore) Close() error { return nil }
func (r *rowStore) Write(_ context.Context, points []sink.Point) (int, error) {
	for _, p := range points {
		p.Time = p.Time.Truncate(r.precision)
		r.rows[sink.Identity(p)], _ = p.Fields["line"].(string)
	}
	return len(points), nil
}

// lokiStore is what Loki holds: an entry per stream, instant and text, one
// that matches another's in all three being the same entry.
type lokiStore struct {
	mu      sync.Mutex
	entries map[string]bool
}

func (l *lokiStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var push struct {
		Streams []struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range push.Streams {
		for _, v := range s.Values {
			l.entries[s.Stream["kind"]+"\x00"+v[0]+"\x00"+v[1]] = true
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (l *lokiStore) held() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.entries))
	for e := range l.entries {
		out = append(out, e)
	}
	slices.Sort(out)
	return out
}

// TestALogReadAgainLeavesWhatOneReadLeaves: a log an earlier release stored,
// read again by this one, in the pass after the upgrade or in a backfill,
// leaves every store and Loki holding exactly what one read of this release
// leaves, and that is every line. Up to the fix, the row an earlier release
// stored at completed_at stayed beside the line's new instant in every store
// that keeps rows, and Loki held each line without a timestamp twice.
func TestALogReadAgainLeavesWhatOneReadLeaves(t *testing.T) {
	t.Parallel()
	// Loki takes an entry no older than its horizon, so the job is recent.
	finished := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	printed := finished.Add(-30*time.Second + 123456700*time.Nanosecond)
	points, unstamped := rereadPoints(t, finished, printed)
	earlier := asAnEarlierReleaseRead(points, unstamped, finished)

	t.Run("rows", func(t *testing.T) {
		t.Parallel()
		// A microsecond is what PostgreSQL and the SQL file keep, and a
		// nanosecond what Elasticsearch's id and InfluxDB keep.
		for _, precision := range []time.Duration{time.Microsecond, time.Nanosecond} {
			once := &rowStore{precision: precision, rows: map[string]string{}}
			twice := &rowStore{precision: precision, rows: map[string]string{}}
			handTo(t, sink.Settle(once, nil), points)
			handTo(t, sink.Settle(twice, nil), earlier)
			handTo(t, sink.Settle(twice, nil), points)
			if len(once.rows) != len(points) {
				t.Errorf("to %s, one read leaves %d rows of %d lines: each line wants its own",
					precision, len(once.rows), len(points))
			}
			for id, line := range twice.rows {
				if got, ok := once.rows[id]; !ok || got != line {
					t.Errorf("to %s, read again the store holds %s %q, which one read leaves as %q (held %v)",
						precision, id, line, got, ok)
				}
			}
			if len(twice.rows) != len(once.rows) {
				t.Errorf("to %s, read again the store holds %d rows, one read %d", precision, len(twice.rows), len(once.rows))
			}
		}
	})

	t.Run("loki", func(t *testing.T) {
		t.Parallel()
		once, twice := &lokiStore{entries: map[string]bool{}}, &lokiStore{entries: map[string]bool{}}
		for _, store := range []struct {
			into    *lokiStore
			batches [][]sink.Point
		}{{once, [][]sink.Point{points}}, {twice, [][]sink.Point{earlier, points}}} {
			srv := httptest.NewServer(store.into)
			t.Cleanup(srv.Close)
			loki := sink.NewLoki(srv.URL, "", nil, 0, 0, 0)
			for _, batch := range store.batches {
				handTo(t, loki, batch)
			}
		}
		if got := once.held(); len(got) != len(points) {
			t.Errorf("one read leaves %d entries of %d lines: Loki keeps one entry per instant and text, "+
				"so a repeated line needs an instant of its own\n%s", len(got), len(points), strings.Join(got, "\n"))
		}
		if a, b := once.held(), twice.held(); !slices.Equal(a, b) {
			t.Errorf("read again Loki holds %d entries, one read %d:\nagain:\n%s\nonce:\n%s",
				len(b), len(a), strings.Join(b, "\n"), strings.Join(a, "\n"))
		}
	})
}

func handTo(t *testing.T, s sink.Sink, points []sink.Point) {
	t.Helper()
	if n, err := s.Write(context.Background(), points); err != nil || n == 0 {
		t.Fatalf("%s took %d points: %v", s.Name(), n, err)
	}
}
