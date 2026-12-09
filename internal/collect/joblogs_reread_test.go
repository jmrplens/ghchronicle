package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// rereadLog is a failed job's tail as GitHub serves it: two lines whose stamp
// the tail cut off, a stamped line, a summary printed without timestamps whose
// closing lines repeat, with a line stamped a microsecond and a tenth after
// the one the summary follows in the middle of it, and two stamped lines after
// it. Its last line without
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
		// Printed after the two lines above, and stamped 1.1 microseconds
		// after the line they follow, inside the microseconds a line each
		// after it would have taken.
		{1100 * time.Nanosecond, "  partial output"},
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
// last written, with time kept as the store keeps it.
type rowStore struct {
	keep func(time.Time) time.Time
	rows map[string]string
}

func (r *rowStore) Name() string { return "rows" }
func (r *rowStore) Close() error { return nil }
func (r *rowStore) Write(_ context.Context, points []sink.Point) (int, error) {
	for _, p := range points {
		p.Time = r.keep(p.Time)
		r.rows[sink.Identity(p)], _ = p.Fields["line"].(string)
	}
	return len(points), nil
}

// rowStores is how each store that keeps rows keeps a line's time: pgx sends
// PostgreSQL the microsecond it truncates to, PostgreSQL reads the SQL file's
// text to the microsecond it rounds to, and Elasticsearch's id and InfluxDB
// keep the nanosecond.
var rowStores = []struct {
	name string
	keep func(time.Time) time.Time
}{
	{"postgres", func(at time.Time) time.Time { return at.Truncate(time.Microsecond) }},
	{"the SQL file", func(at time.Time) time.Time { return at.Round(time.Microsecond) }},
	{"elasticsearch and influxdb", func(at time.Time) time.Time { return at }},
}

// sqlFileRows is the rows PostgreSQL holds once it has read the statements
// the SQL file sink wrote at path: one line per value of the conflict key,
// the last, with the time rounded to a microsecond as PostgreSQL reads it.
func sqlFileRows(t *testing.T, path string) map[string]string {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	insert := regexp.MustCompile(`^INSERT INTO "gh_job_log" \((.*?)\) VALUES \((.*)\) ON CONFLICT \((.*?)\) DO UPDATE`)
	rows := map[string]string{}
	for stmt := range strings.SplitSeq(string(text), "\n") {
		m := insert.FindStringSubmatch(stmt)
		if m == nil {
			continue
		}
		cols, vals := strings.Split(m[1], ", "), sqlValues(m[2])
		if len(cols) != len(vals) {
			t.Fatalf("%d columns and %d values in %s", len(cols), len(vals), stmt)
		}
		value := map[string]string{}
		for i, c := range cols {
			value[c] = vals[i]
		}
		var key []string
		for c := range strings.SplitSeq(m[3], ", ") {
			v := value[c]
			if c == `"time"` {
				at, bad := time.Parse(time.RFC3339Nano, v)
				if bad != nil {
					t.Fatal(bad)
				}
				v = at.Round(time.Microsecond).Format(time.RFC3339Nano)
			}
			key = append(key, v)
		}
		rows[strings.Join(key, "\x00")] = value[`"line"`]
	}
	return rows
}

// sqlValues splits the literals of a VALUES list, each string unquoted and
// any cast dropped.
func sqlValues(list string) []string {
	var out []string
	var b strings.Builder
	quoted := false
	for i := 0; i < len(list); i++ {
		switch c := list[i]; {
		case c == '\'' && quoted && i+1 < len(list) && list[i+1] == '\'':
			b.WriteByte('\'')
			i++
		case c == '\'':
			quoted = !quoted
		case c == ',' && !quoted:
			out = append(out, b.String())
			b.Reset()
			i++ // the space after it
		case !quoted && c == ':':
			for i+1 < len(list) && list[i+1] != ',' {
				i++
			}
		default:
			b.WriteByte(c)
		}
	}
	return append(out, b.String())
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
		for _, store := range rowStores {
			once := &rowStore{keep: store.keep, rows: map[string]string{}}
			twice := &rowStore{keep: store.keep, rows: map[string]string{}}
			handTo(t, sink.Settle(once, nil), points)
			handTo(t, sink.Settle(twice, nil), earlier)
			handTo(t, sink.Settle(twice, nil), points)
			sameRows(t, store.name, len(points), once.rows, twice.rows)
		}
	})

	t.Run("sql file", func(t *testing.T) {
		t.Parallel()
		// The sink's own statements, so that what reaches PostgreSQL is the
		// time the file writes and the key it declares.
		dir := t.TempDir()
		rows := map[string]map[string]string{}
		for name, batches := range map[string][][]sink.Point{"once": {points}, "twice": {earlier, points}} {
			path := filepath.Join(dir, name+".sql")
			file := sink.Settle(sink.NewSQL("postgres", path, 0, 0), nil)
			for _, batch := range batches {
				handTo(t, file, batch)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			rows[name] = sqlFileRows(t, path)
		}
		sameRows(t, "the SQL file read by PostgreSQL", len(points), rows["once"], rows["twice"])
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

// sameRows fails unless one read left a row per line and a read again left
// exactly the rows one read left.
func sameRows(t *testing.T, store string, lines int, once, twice map[string]string) {
	t.Helper()
	if len(once) != lines {
		t.Errorf("in %s, one read leaves %d rows of %d lines: each line wants its own", store, len(once), lines)
	}
	for id, line := range twice {
		if got, ok := once[id]; !ok || got != line {
			t.Errorf("in %s, read again the store holds %q at %q, which one read leaves as %q (held %v)",
				store, line, id, got, ok)
		}
	}
	if len(twice) != len(once) {
		t.Errorf("in %s, read again the store holds %d rows, one read %d", store, len(twice), len(once))
	}
}

func handTo(t *testing.T, s sink.Sink, points []sink.Point) {
	t.Helper()
	if n, err := s.Write(context.Background(), points); err != nil || n == 0 {
		t.Fatalf("%s took %d points: %v", s.Name(), n, err)
	}
}
