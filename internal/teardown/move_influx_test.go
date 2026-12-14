package teardown

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	gsink "github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// fakeRow is one row of the fake InfluxDB 3: its time and every column, each
// value typed the way the server answers it.
type fakeRow struct {
	at   time.Time
	cols map[string]any
}

// influx3Store is an InfluxDB 3 that holds rows: enough of 3.12 for a move
// to read a table a month at a time, set it aside, write it back and count
// it, and to fail a write when told.
type influx3Store struct {
	t      *testing.T
	mu     sync.Mutex
	tables map[string][]fakeRow
	types  map[string]map[string]string
	writes int
	// failWrite fails the write of that number, counted from one.
	failWrite int
	// refuseOldest refuses min(time), as Core does past its file limit.
	refuseOldest bool
	// shortDay answers a day's rows one short of what it counts.
	shortDay string
	q        requests
}

func newInflux3Store(t *testing.T) (*influx3Store, *config.InfluxSink) {
	t.Helper()
	s := &influx3Store{t: t, tables: map[string][]fakeRow{}, types: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return s, &config.InfluxSink{URL: srv.URL, Token: "t", Org: "o", Bucket: "github"}
}

var tableOf = regexp.MustCompile(`FROM "([^"]+)"`)

func (s *influx3Store) serve(w http.ResponseWriter, r *http.Request) {
	body := s.q.note(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query().Get("q")
	switch {
	case r.URL.Path == "/ping":
		_, _ = io.WriteString(w, `{"product_name":"InfluxDB 3 Enterprise","version":"3.12.3"}`)
	case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/configure/table":
		name := r.URL.Query().Get("table")
		rows, ok := s.tables[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		aside := name + "-" + time.Now().UTC().Format(stampLayout)
		s.tables[aside], s.types[aside] = rows, s.types[name]
		delete(s.tables, name)
		delete(s.types, name)
	case r.URL.Path == "/api/v2/write":
		s.writes++
		if s.writes == s.failWrite {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.writeLines(body)
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/api/v3/query_sql" && r.URL.Query().Get("db") == "_internal":
		_, _ = io.WriteString(w, `[]`)
	case strings.Contains(q, "information_schema.tables"):
		var out []map[string]string
		for name := range s.tables {
			out = append(out, map[string]string{"table_name": name})
		}
		s.encode(w, out)
	case strings.Contains(q, "information_schema.columns"):
		var out []map[string]string
		for name, typ := range s.types[strings.Split(strings.Split(q, "table_name = '")[1], "'")[0]] {
			out = append(out, map[string]string{"column_name": name, "data_type": typ})
		}
		s.encode(w, out)
	default:
		s.query(w, q)
	}
}

// query answers the few SELECTs a move sends.
func (s *influx3Store) query(w http.ResponseWriter, q string) {
	m := tableOf.FindStringSubmatch(q)
	if m == nil {
		s.t.Errorf("an unexpected question: %s", q)
		return
	}
	rows := s.tables[m[1]]
	var in []fakeRow
	for _, r := range rows {
		if inWindow(q, r.at) {
			in = append(in, r)
		}
	}
	rows = in
	answer := s.answer(q, rows)
	if answer == nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"Query would scan 433 Parquet files, exceeding the file limit"}`)
		return
	}
	s.encode(w, answer)
}

// encode writes a fake answer.
func (s *influx3Store) encode(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.t.Error(err)
	}
}

func onTheWholeSecond(r fakeRow) bool { return r.at.Equal(r.at.Truncate(time.Second)) }

// answer is the rows a SELECT of a move gets.
func (s *influx3Store) answer(q string, rows []fakeRow) []map[string]any {
	out := []map[string]any{}
	switch {
	case strings.HasPrefix(q, "SELECT min(time)") && s.refuseOldest:
		return nil
	case strings.HasPrefix(q, "SELECT min(time)"):
		if len(rows) > 0 {
			oldest := slices.MinFunc(rows, func(a, b fakeRow) int { return a.at.Compare(b.at) }).at
			out = append(out, map[string]any{"oldest": oldest.Format("2006-01-02T15:04:05.999999999")})
		}
	case strings.HasPrefix(q, "SELECT count(*)"):
		n := 0
		for _, r := range rows {
			if onTheWholeSecond(r) && r.cols["run_id"] == nil {
				n++
			}
		}
		out = append(out, map[string]any{"n": n})
	case strings.HasPrefix(q, `SELECT "time" FROM`), strings.HasPrefix(q, "SELECT time FROM"):
		if i := slices.IndexFunc(rows, func(r fakeRow) bool { return onTheWholeSecond(r) && r.cols["run_id"] != nil }); i >= 0 {
			out = append(out, map[string]any{"time": rows[i].at.Format("2006-01-02T15:04:05")})
		}
	case strings.HasPrefix(q, "SELECT date_trunc('day'"):
		days := map[string]int{}
		for _, r := range rows {
			days[r.at.Format(time.DateOnly)+"T00:00:00"]++
		}
		for d, n := range days {
			out = append(out, map[string]any{"d": d, "n": n})
		}
	case strings.HasPrefix(q, "SELECT run_id, attempt"), strings.HasPrefix(q, "SELECT full_name, date_trunc"),
		strings.HasPrefix(q, "SELECT repo_id, full_name"):
		return s.found(q, rows)
	case strings.HasPrefix(q, "SELECT * FROM"):
		sorted := slices.DeleteFunc(slices.Clone(rows), func(r fakeRow) bool { return !inList(q, r) })
		sort.Slice(sorted, func(a, b int) bool { return sorted[a].at.After(sorted[b].at) })
		if len(sorted) > 0 && sorted[0].at.Format(time.DateOnly) == s.shortDay {
			sorted = sorted[1:]
		}
		for _, r := range sorted {
			row := map[string]any{"time": r.at.Format("2006-01-02T15:04:05.999999999")}
			maps.Copy(row, r.cols)
			out = append(out, row)
		}
	default:
		s.t.Errorf("an unexpected question: %s", q)
	}
	return out
}

// writeLines stores line protocol as rows, one row per series and instant.
func (s *influx3Store) writeLines(body string) {
	for line := range strings.SplitSeq(strings.TrimSpace(body), "\n") {
		head, rest, _ := strings.Cut(line, " ")
		fields, stamp, _ := strings.Cut(rest, " ")
		parts := strings.Split(head, ",")
		table := parts[0]
		ns, _ := strconv.ParseInt(stamp, 10, 64)
		row := fakeRow{at: time.Unix(0, ns).UTC(), cols: map[string]any{}}
		if s.types[table] == nil {
			s.types[table] = map[string]string{"time": "Timestamp(ns)"}
		}
		for _, tag := range parts[1:] {
			k, v, _ := strings.Cut(tag, "=")
			row.cols[k] = v
			s.types[table][k] = "Dictionary(Int32, Utf8)"
		}
		for f := range strings.SplitSeq(fields, ",") {
			k, v, _ := strings.Cut(f, "=")
			switch {
			case strings.HasSuffix(v, "i"):
				n, _ := strconv.ParseInt(strings.TrimSuffix(v, "i"), 10, 64)
				row.cols[k], s.types[table][k] = n, "Int64"
			case strings.HasPrefix(v, `"`):
				row.cols[k], s.types[table][k] = strings.Trim(v, `"`), "Utf8"
			case v == "true" || v == "false":
				row.cols[k], s.types[table][k] = v == "true", "Boolean"
			}
		}
		kept := s.tables[table][:0]
		for _, r := range s.tables[table] {
			if !r.at.Equal(row.at) || !sameTags(r, row, s.types[table]) {
				kept = append(kept, r)
			}
		}
		s.tables[table] = append(kept, row)
	}
}

func sameTags(a, b fakeRow, types map[string]string) bool {
	for k, typ := range types {
		if strings.HasPrefix(typ, "Dictionary(") && fmt.Sprint(a.cols[k]) != fmt.Sprint(b.cols[k]) {
			return false
		}
	}
	return true
}

// runsOnTheSecond fills the store with runs as 2.9.0 left them: two runs of
// a busy workflow over two days, one on a whole second with no run_id, and a
// table of something else.
func (s *influx3Store) runsOnTheSecond() {
	typ := map[string]string{
		"time": "Timestamp(ns)", "workflow": "Dictionary(Int32, Utf8)", "full_name": "Dictionary(Int32, Utf8)",
		"run_id": "Int64", "url": "Utf8",
	}
	s.types["gh_workflow_run"] = typ
	s.tables["gh_workflow_run"] = []fakeRow{
		{time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("19400000001"), "url": "https://github.com/o/r/actions/runs/19400000001"}},
		{time.Date(2026, 11, 15, 9, 30, 5, 0, time.UTC), map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("19400000777")}},
		{time.Date(2026, 11, 15, 9, 30, 6, 0, time.UTC), map[string]any{"workflow": "ci", "full_name": "o/old", "url": "https://github.com/o/old"}},
	}
	s.types["gh_repo"] = map[string]string{"time": "Timestamp(ns)", "full_name": "Dictionary(Int32, Utf8)", "stars": "Int64"}
	s.tables["gh_repo"] = []fakeRow{{time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), map[string]any{"full_name": "o/r", "stars": json.Number("3")}}}
}

var runsSpec = MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id", Tags: []string{"full_name", "workflow"}}

// TestInfluxDB3MovesThroughASpool: every row is written to the spool before
// the table is set aside, the table set aside is the one named, every row
// comes back, the movable ones at their own instants and the rest where they
// were, nothing else is written to or deleted, and the spool goes once every
// day is back. A second move finds nothing to move and sends no change.
func TestInfluxDB3MovesThroughASpool(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.runsOnTheSecond()
	spec := runsSpec
	spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	store := &influx{sink: sink}
	aside, err := store.Move(t.Context(), spec, clearedAt)
	if err != nil || !aside.ByServer || !strings.HasPrefix(aside.Name, "gh_workflow_run-") {
		t.Fatalf("Move = %+v, %v", aside, err)
	}
	got := map[string]bool{}
	for _, r := range s.tables["gh_workflow_run"] {
		got[r.at.Format(time.RFC3339Nano)] = true
	}
	for _, want := range []string{
		gsink.Within(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001).Format(time.RFC3339Nano),
		gsink.Within(time.Date(2026, 11, 15, 9, 30, 5, 0, time.UTC), 19400000777).Format(time.RFC3339Nano),
		"2026-11-15T09:30:06Z",
	} {
		if !got[want] {
			t.Errorf("the table lacks a row at %s after the move: %v", want, got)
		}
	}
	if len(s.tables["gh_workflow_run"]) != 3 || len(s.tables[aside.Name]) != 3 || len(s.tables["gh_repo"]) != 1 {
		t.Errorf("after the move the tables hold %d, %d (the copy) and %d rows", len(s.tables["gh_workflow_run"]),
			len(s.tables[aside.Name]), len(s.tables["gh_repo"]))
	}
	for _, c := range s.q.changes() {
		if !strings.HasPrefix(c, "DELETE /api/v3/configure/table?db=github&table=gh_workflow_run ") &&
			c != "DELETE /api/v3/configure/table?db=github&table=gh_workflow_run" &&
			!strings.HasPrefix(c, "POST /api/v2/write?bucket=github&org=o&precision=ns gh_workflow_run,") {
			t.Errorf("the move sent %.160s", c)
		}
	}
	if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spool is still there after a move that ended: %v", err)
	}
	before := len(s.q.changes())
	again, err := store.Move(t.Context(), spec, clearedAt.Add(time.Hour))
	if err != nil || again.Name != "" || len(s.q.changes()) != before {
		t.Errorf("a second move = %+v, %v, and sent %v", again, err, s.q.changes()[before:])
	}
}

// TestAnInfluxDB3MoveCutShortResumesFromItsSpool: a write refused after the
// table was set aside leaves the spool and says so; the plan's question
// finds the move unfinished; the next move reads nothing of the table again
// and writes the whole spool back.
func TestAnInfluxDB3MoveCutShortResumesFromItsSpool(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.runsOnTheSecond()
	s.failWrite = 1
	spec := runsSpec
	spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	store := &influx{sink: sink}
	aside, err := store.Move(t.Context(), spec, clearedAt)
	if err == nil || errors.Is(err, ErrUntouched) || aside.Name == "" || !strings.Contains(err.Error(), "run -migrate -yes again") {
		t.Fatalf("a move whose write was refused = %+v, %v", aside, err)
	}
	if _, held := s.tables["gh_workflow_run"]; held {
		t.Errorf("the refused write wrote a table")
	}
	lines := readSpool(t, spec.Spool)
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "gh_workflow_run,full_name=o/old,workflow=ci url=") {
		t.Errorf("the spool holds, newest first:\n%s", strings.Join(lines, "\n"))
	}
	w, err := store.Whole(t.Context(), spec)
	if err != nil || !w.Movable || w.Unfinished == "" {
		t.Errorf("an unfinished move reads as %+v, %v", w, err)
	}
	s.q.mu.Lock()
	s.q.seen = nil
	s.q.mu.Unlock()
	if _, err = store.Move(t.Context(), spec, clearedAt.Add(time.Hour)); err != nil {
		t.Fatalf("the resumed move: %v", err)
	}
	for _, seen := range s.q.seen {
		if strings.Contains(seen, "SELECT *") || strings.HasPrefix(seen, "DELETE ") {
			t.Errorf("the resumed move read or set aside the table again: %.160s", seen)
		}
	}
	if len(s.tables["gh_workflow_run"]) != 3 {
		t.Errorf("the resumed move wrote back %d rows, want 3", len(s.tables["gh_workflow_run"]))
	}
	if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spool is still there after the move ended: %v", err)
	}
}

// TestAnInfluxDB3MoveResumedAfterItsCopyWentKeepsTheSpool: a move stopped
// before it recorded the copy, whose copy the server has since purged, and
// whose table the service has since written a run on the second into, still
// writes back every row the spool holds, and moves the new run beside them:
// the table holding rows to move is no sign the delete never happened.
func TestAnInfluxDB3MoveResumedAfterItsCopyWentKeepsTheSpool(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.runsOnTheSecond()
	s.failWrite = 1
	spec := runsSpec
	spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	store := &influx{sink: sink}
	if _, err := store.Move(t.Context(), spec, clearedAt); err == nil {
		t.Fatal("a move whose write was refused ended")
	}
	st, err := readSpoolState(spec.Spool, spec.Measurement)
	if err != nil || st == nil {
		t.Fatalf("the spool's state: %+v, %v", st, err)
	}
	st.Aside = ""
	if err = st.save(spec.Spool); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	for name := range s.tables {
		if strings.HasPrefix(name, "gh_workflow_run-") {
			delete(s.tables, name)
		}
	}
	later := fakeRow{time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), map[string]any{
		"workflow": "ci", "full_name": "o/r", "run_id": json.Number("19400009999"),
	}}
	s.tables["gh_workflow_run"] = []fakeRow{later}
	s.types["gh_workflow_run"] = map[string]string{
		"time": "Timestamp(ns)", "workflow": "Dictionary(Int32, Utf8)", "full_name": "Dictionary(Int32, Utf8)",
		"run_id": "Int64", "url": "Utf8",
	}
	s.mu.Unlock()
	if _, err = store.Move(t.Context(), spec, clearedAt.Add(time.Hour)); err != nil {
		t.Fatalf("the resumed move: %v", err)
	}
	rows := s.tables["gh_workflow_run"]
	if len(rows) != 4 {
		t.Fatalf("the table holds %d rows after the resumed move, want the spool's 3 and the later run", len(rows))
	}
	for _, r := range rows {
		if _, id := r.cols["run_id"]; id && r.at.Truncate(time.Second).Equal(r.at) {
			t.Errorf("a run is still on its second: %v %v", r.at, r.cols)
		}
	}
	if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spool is still there after the move ended: %v", err)
	}
}

// readSpool is the lines of a spool.
func readSpool(t *testing.T, spool string) []string {
	t.Helper()
	f, err := os.Open(spool)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	sc := bufio.NewScanner(gz)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// TestAnInfluxDB3MoveSpoolsEveryRowWhateverItsDate: a run dated before GitHub
// Actions opened to everyone and one dated ahead of the clock are spooled and
// written back with the rest, a run 2.10.0 already wrote at its own instant
// keeps its values over the row 2.9.0 left at its second, and the move then
// holds one row per run.
func TestAnInfluxDB3MoveSpoolsEveryRowWhateverItsDate(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.runsOnTheSecond()
	beta := time.Date(2019, 8, 20, 12, 0, 0, 0, time.UTC)
	ahead := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)
	twin := gsink.Within(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), 19400000001)
	s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"],
		fakeRow{beta, map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("1234567")}},
		fakeRow{ahead, map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("19400000900")}},
		fakeRow{twin, map[string]any{
			"workflow": "ci", "full_name": "o/r", "run_id": json.Number("19400000001"),
			"url": "NEW",
		}},
	)
	spec := runsSpec
	spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	store := &influx{sink: sink}
	if _, err := store.Move(t.Context(), spec, clearedAt); err != nil {
		t.Fatalf("Move: %v", err)
	}
	at := map[time.Time]fakeRow{}
	for _, r := range s.tables["gh_workflow_run"] {
		at[r.at] = r
	}
	for _, want := range []time.Time{gsink.Within(beta, 1234567), gsink.Within(ahead, 19400000900), twin} {
		if _, ok := at[want]; !ok {
			t.Errorf("the table lacks the run at %s after the move", want.Format(time.RFC3339Nano))
		}
	}
	if got := at[twin].cols["url"]; got != "NEW" {
		t.Errorf("the run 2.10.0 wrote at its own instant holds url %v after the move, want its own", got)
	}
	if len(s.tables["gh_workflow_run"]) != 5 {
		t.Errorf("the table holds %d rows after the move, want 5: one per run and the run with no id",
			len(s.tables["gh_workflow_run"]))
	}
}

// TestAnInfluxDB3MoveThatCannotSeeEveryRowTouchesNothing: a server that will
// not say which row is the oldest, and one that answers a day with fewer rows
// than it counts in it, leave the table as it was, with no spool, rather than
// set aside a table the spool does not hold whole.
func TestAnInfluxDB3MoveThatCannotSeeEveryRowTouchesNothing(t *testing.T) {
	t.Parallel()
	for name, break_ := range map[string]func(*influx3Store){
		"the oldest row unanswered": func(s *influx3Store) { s.refuseOldest = true },
		"a day answered short":      func(s *influx3Store) { s.shortDay = "2026-11-15" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := newInflux3Store(t)
			s.runsOnTheSecond()
			break_(s)
			spec := runsSpec
			spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
			store := &influx{sink: sink}
			aside, err := store.Move(t.Context(), spec, clearedAt)
			if !errors.Is(err, ErrUntouched) || aside.Name != "" {
				t.Errorf("Move = %+v, %v, want the store left as it was", aside, err)
			}
			if changes := s.q.changes(); len(changes) > 0 {
				t.Errorf("the move sent %v", changes)
			}
			if len(s.tables["gh_workflow_run"]) != 3 {
				t.Errorf("the table holds %d rows, want the 3 it held", len(s.tables["gh_workflow_run"]))
			}
			if _, statErr := os.Stat(spec.Spool); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("a refused move left its spool: %v", statErr)
			}
		})
	}
}
