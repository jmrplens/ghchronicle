package teardown

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// pruneSteps is what the prunes of these tests apply.
var pruneSteps = []string{"2.11.0/gh_workflow_run/superseded"}

// waitingPrune is the prune of waitingThenFailed's waiting row, spooled in
// a directory of the test's own.
func waitingPrune(t *testing.T) PruneSpec {
	t.Helper()
	return PruneSpec{
		Measurement: "gh_workflow_run", Tags: runTags, Drop: []Identity{waitingRow()},
		Spool: (&config.Config{StateFile: filepath.Join(t.TempDir(), "state.json")}).RewriteFile("gh_workflow_run"),
		Steps: pruneSteps,
	}
}

// noSpool fails the test when a spool or its state is left on disk.
func noSpool(t *testing.T, spool string) {
	t.Helper()
	for _, path := range []string{spool, spoolStatePath(spool), spool + partialSuffix} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
}

// afterAWrite is a gate that does what then says once the fake has taken a
// write, and passes every request.
func afterAWrite(then func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool) influxGate {
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		s.mu.Lock()
		written := s.writes > 0
		s.mu.Unlock()
		return written && then(s, w, r)
	}
}

// TestAPruneTheStoreWillNotAnswerTouchesNothing: a question refused at any
// point before the table is set aside, while the rows to remove are counted,
// while the table is spooled or while the copies are listed, leaves the
// table as it was and no spool on disk.
func TestAPruneTheStoreWillNotAnswerTouchesNothing(t *testing.T) {
	t.Parallel()
	for name, gate := range map[string]influxGate{
		"the catalog":                 refusingNth("information_schema.columns", 1),
		"the column types":            refusingNth("information_schema.columns", 2),
		"the column types to spool":   refusingNth("information_schema.columns", 3),
		"the rows to remove":          refusingNth("SELECT * FROM", 1),
		"the oldest row":              refusingNth("SELECT min(time)", 1),
		"the rows of each day":        refusingNth("SELECT date_trunc('day'", 1),
		"a day's rows":                refusingNth("SELECT * FROM", 2),
		"the copies before the clear": refusingNth("information_schema.tables", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := gatedInflux3(t, gate)
			s.waitingThenFailed()
			before := heldRows(s, "gh_workflow_run")
			spec := waitingPrune(t)
			aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
			if !errors.Is(err, ErrUntouched) || aside.Name != "" || !strings.Contains(err.Error(), "the server refused this one") {
				t.Errorf("Prune = %+v, %v, want it refused with the store as it was", aside, err)
			}
			if c := s.q.changes(); len(c) > 0 {
				t.Errorf("a refused prune sent %v", c)
			}
			if got := heldRows(s, "gh_workflow_run"); !slices.Equal(got, before) {
				t.Errorf("a refused prune left %v, want %v", got, before)
			}
			noSpool(t, spec.Spool)
		})
	}
}

// TestARefusedSetAsideLeavesNoSpool: a server that refuses the delete of the
// table keeps it whole, so the spool of it is no copy of anything and goes.
func TestARefusedSetAsideLeavesNoSpool(t *testing.T) {
	t.Parallel()
	s, sink := gatedInflux3(t, func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		s.q.note(r)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"this token may not delete a table"}`)
		return true
	})
	s.waitingThenFailed()
	before := heldRows(s, "gh_workflow_run")
	spec := waitingPrune(t)
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if !errors.Is(err, ErrUntouched) || aside.Name != "" || !strings.Contains(err.Error(), "curl -X DELETE") {
		t.Errorf("Prune = %+v, %v, want it refused, saying the delete by hand", aside, err)
	}
	if got := heldRows(s, "gh_workflow_run"); !slices.Equal(got, before) {
		t.Errorf("after a refused delete the table holds %v, want %v", got, before)
	}
	for _, c := range s.q.changes() {
		if !strings.HasPrefix(c, "DELETE ") {
			t.Errorf("a prune whose delete was refused sent %.160s", c)
		}
	}
	noSpool(t, spec.Spool)
}

// TestASetAsideWhoseAnswerWasLostIsFinishedNextRun: the delete reached the
// server and its answer did not, and the list that would have said so was
// refused too. The prune says so and keeps its spool, the plan's question
// finds the rewrite unfinished, and the next prune finds the copy the server
// made, writes the spool back and says which steps that applied.
func TestASetAsideWhoseAnswerWasLostIsFinishedNextRun(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	deleted, listRefused := false, false
	s, sink := gatedInflux3(t, func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodDelete && !deleted:
			deleted = true
			s.serve(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return true
		case deleted && !listRefused && strings.Contains(askedAs(r), "information_schema.tables"):
			listRefused = true
			refuseInflux(s, w, r)
			return true
		}
		return false
	})
	s.waitingThenFailed()
	before := heldRows(s, "gh_workflow_run")
	spec := waitingPrune(t)
	store := &influx{sink: sink}
	aside, err := store.Prune(t.Context(), spec, clearedAt)
	if err == nil || errors.Is(err, ErrUntouched) || !strings.Contains(err.Error(), spec.Spool) {
		t.Fatalf("Prune = %+v, %v, want a failure naming the spool that holds the rows", aside, err)
	}
	if why, unfinishedErr := Unfinished(spec.Spool, spec.Measurement); unfinishedErr != nil || why == "" {
		t.Errorf("the rewrite left reads as unfinished = %q, %v", why, unfinishedErr)
	}
	s.mu.Lock()
	_, live := s.tables["gh_workflow_run"]
	var copied string
	for name := range s.tables {
		if strings.HasPrefix(name, "gh_workflow_run-") {
			copied = name
		}
	}
	s.mu.Unlock()
	if live || copied == "" {
		t.Fatalf("the server holds the table %v and the copy %q, want the copy alone", live, copied)
	}
	later := spec
	later.Steps, later.Drop = []string{"rename/2/o/other"}, nil
	aside, err = store.Prune(t.Context(), later, clearedAt.Add(time.Hour))
	var resumed *ResumedError
	if !errors.As(err, &resumed) || !slices.Equal(resumed.Steps, pruneSteps) || aside.Name != copied {
		t.Fatalf("the next prune = %+v, %v, want it to finish the rewrite into %s and say it applied %v", aside, err,
			copied, pruneSteps)
	}
	if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
		t.Errorf("after the rewrite was finished the table holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	noSpool(t, spec.Spool)
}

// TestATableGoneBeforeItsSetAsideComesBackFromTheSpool: a table another hand
// dropped between the spool and the delete is not deleted again; the spool,
// all that is left of its rows, is written back, and no copy is claimed.
func TestATableGoneBeforeItsSetAsideComesBackFromTheSpool(t *testing.T) {
	t.Parallel()
	var spool string
	var once sync.Once
	s, sink := gatedInflux3(t, func(s *influx3Store, _ http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(askedAs(r), "information_schema.tables") {
			return false
		}
		if _, err := os.Stat(spoolStatePath(spool)); err == nil {
			once.Do(func() {
				s.mu.Lock()
				delete(s.tables, "gh_workflow_run")
				delete(s.types, "gh_workflow_run")
				s.mu.Unlock()
			})
		}
		return false
	})
	s.waitingThenFailed()
	before := heldRows(s, "gh_workflow_run")
	spec := waitingPrune(t)
	spool = spec.Spool
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if err != nil || aside.Name != "" {
		t.Fatalf("Prune = %+v, %v, want the spool written back with no copy claimed", aside, err)
	}
	if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
		t.Errorf("after the prune the table holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, c := range s.q.changes() {
		if strings.HasPrefix(c, "DELETE ") {
			t.Errorf("a table already gone was deleted: %s", c)
		}
	}
	noSpool(t, spec.Spool)
}

// TestAPruneWhoseRowsWentBeforeTheSpoolChangesNothing: the row to remove was
// there when it was asked for and gone by the time the table was spooled, so
// the spool would change no row, and nothing is set aside or written.
func TestAPruneWhoseRowsWentBeforeTheSpoolChangesNothing(t *testing.T) {
	t.Parallel()
	var once sync.Once
	s, sink := gatedInflux3(t, func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(askedAs(r), "SELECT * FROM") {
			return false
		}
		taken := false
		once.Do(func() {
			s.serve(w, r)
			s.mu.Lock()
			s.tables["gh_workflow_run"] = s.tables["gh_workflow_run"][1:]
			s.mu.Unlock()
			taken = true
		})
		return taken
	})
	s.waitingThenFailed()
	spec := waitingPrune(t)
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if err != nil || aside.Name != "" {
		t.Errorf("Prune = %+v, %v, want nothing done", aside, err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a prune with nothing left to remove sent %v", c)
	}
	noSpool(t, spec.Spool)
}

// TestAPruneThatFindsItsRowsAgainSaysSo: once the spool is written back the
// rows removed are asked for again, and a row there again, written by a sweep
// meanwhile, or a question refused, is said rather than taken for done.
func TestAPruneThatFindsItsRowsAgainSaysSo(t *testing.T) {
	t.Parallel()
	waiting := func(s *influx3Store) fakeRow {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tables["gh_workflow_run"][0]
	}
	for name, c := range map[string]struct {
		gate func(row func() fakeRow) influxGate
		want string
	}{
		"written again": {
			gate: func(row func() fakeRow) influxGate {
				return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/api/v2/write" {
						return false
					}
					s.serve(w, r)
					s.mu.Lock()
					s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"], row())
					s.mu.Unlock()
					return true
				}
			},
			want: "gh_workflow_run still holds 1 of the rows the prune removed",
		},
		"asked again and refused": {
			gate: func(func() fakeRow) influxGate {
				return afterAWrite(refusingNth("SELECT * FROM", 1))
			},
			want: "asking gh_workflow_run again for the rows it removed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var row fakeRow
			s, sink := gatedInflux3(t, c.gate(func() fakeRow { return row }))
			s.waitingThenFailed()
			row = waiting(s)
			spec := waitingPrune(t)
			aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
			if err == nil || errors.Is(err, ErrUntouched) || !strings.Contains(err.Error(), c.want) ||
				!strings.HasPrefix(aside.Name, "gh_workflow_run-") {
				t.Errorf("Prune = %+v, %v, want the copy and a failure saying %q", aside, err, c.want)
			}
			noSpool(t, spec.Spool)
		})
	}
}

// losingADay passes every write while lose is set but the lines dated in the
// UTC day named: a server that acknowledged a write it did not keep whole.
func losingADay(day string, lose *atomic.Bool) influxGate {
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v2/write" || !lose.Load() {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		var kept []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			ns, _ := strconv.ParseInt(line[strings.LastIndexByte(line, ' ')+1:], 10, 64)
			if time.Unix(0, ns).UTC().Format(time.DateOnly) != day {
				kept = append(kept, line)
			}
		}
		r.Body = io.NopCloser(strings.NewReader(strings.Join(kept, "\n")))
		s.serve(w, r)
		return true
	}
}

// refusingCountsAfterAWrite refuses, while refuse is set, every count of the
// days once the fake has taken a write.
func refusingCountsAfterAWrite(refuse *atomic.Bool) influxGate {
	return afterAWrite(func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !refuse.Load() || !strings.Contains(askedAs(r), "SELECT date_trunc('day'") {
			return false
		}
		refuseInflux(s, w, r)
		return true
	})
}

// TestAWriteBackTheServerDidNotKeepKeepsTheSpool: every day is counted once
// the spool is written back, and a day holding fewer rows than the spool
// held, or a count the server refuses, keeps the spool, which the next prune
// writes back whole.
func TestAWriteBackTheServerDidNotKeepKeepsTheSpool(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate func(failing *atomic.Bool) influxGate
		want string
	}{
		"a day it lost": {
			gate: func(failing *atomic.Bool) influxGate { return losingADay("2026-10-17", failing) },
			want: "gh_workflow_run holds 0 rows on 2026-10-17 after the move, and the spool held 1",
		},
		"a count refused": {gate: refusingCountsAfterAWrite, want: "counting what was written back"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var failing atomic.Bool
			failing.Store(true)
			s, sink := gatedInflux3(t, c.gate(&failing))
			s.waitingThenFailed()
			before := heldRows(s, "gh_workflow_run")
			spec := waitingPrune(t)
			store := &influx{sink: sink}
			aside, err := store.Prune(t.Context(), spec, clearedAt)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), spec.Spool+" is kept") ||
				!strings.HasPrefix(aside.Name, "gh_workflow_run-") {
				t.Fatalf("Prune = %+v, %v, want a failure saying %q and that the spool is kept", aside, err, c.want)
			}
			if why, unfinishedErr := Unfinished(spec.Spool, spec.Measurement); unfinishedErr != nil || why == "" {
				t.Errorf("the rewrite left reads as unfinished = %q, %v", why, unfinishedErr)
			}
			failing.Store(false)
			_, err = store.Prune(t.Context(), spec, clearedAt.Add(time.Hour))
			var resumed *ResumedError
			if !errors.As(err, &resumed) || !slices.Equal(resumed.Steps, pruneSteps) {
				t.Fatalf("the next prune = %v, want it to finish the rewrite and say it applied %v", err, pruneSteps)
			}
			if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
				t.Errorf("after the rewrite was finished the table holds\n%s\nwant\n%s", strings.Join(got, "\n"),
					strings.Join(want, "\n"))
			}
			noSpool(t, spec.Spool)
		})
	}
}

// TestAWriteBackRefusedOnAFullBatchResumes: a spool longer than one write is
// sent a batch at a time, and the first batch refused keeps the spool, which
// the next prune writes back whole.
func TestAWriteBackRefusedOnAFullBatchResumes(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	for n := range replayBatch + 10 {
		s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"], fakeRow{
			time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second),
			map[string]any{
				"workflow": "ci", "full_name": "o/r", "conclusion": "success",
				"run_id": json.Number(strconv.Itoa(1000 + n)), "attempt": json.Number("1"),
			},
		})
	}
	before := heldRows(s, "gh_workflow_run")
	s.failWrite = 1
	spec := waitingPrune(t)
	store := &influx{sink: sink}
	if _, err := store.Prune(t.Context(), spec, clearedAt); err == nil ||
		!strings.Contains(err.Error(), "run -migrate -yes again to resume") {
		t.Fatalf("a prune whose first batch was refused = %v", err)
	}
	if s.writes != 1 {
		t.Errorf("the prune sent %d writes after the first was refused, want none", s.writes-1)
	}
	var resumed *ResumedError
	if _, err := store.Prune(t.Context(), spec, clearedAt.Add(time.Hour)); !errors.As(err, &resumed) {
		t.Fatalf("the next prune = %v, want it to finish the rewrite", err)
	}
	if got, want := heldRows(s, "gh_workflow_run"), before[1:]; !slices.Equal(got, want) {
		t.Errorf("after the rewrite was finished the table holds %d rows, want the %d kept", len(got), len(want))
	}
}

// TestASpoolStateThatCannotBeTrustedStopsTheRewrite: a state file that is
// not JSON, that is about another table, that is not a file, or whose spool
// is gone is never taken for no rewrite under way, and nothing is changed;
// one left beside the other kind of rewrite stops that one too.
func TestASpoolStateThatCannotBeTrustedStopsTheRewrite(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		write func(t *testing.T, spool string)
		want  string
	}{
		"not JSON": {func(t *testing.T, spool string) {
			t.Helper()
			writeFile(t, spool, "")
			writeFile(t, spoolStatePath(spool), "{")
		}, "unexpected end of JSON input"},
		"about another table": {func(t *testing.T, spool string) {
			t.Helper()
			writeFile(t, spool, "")
			writeFile(t, spoolStatePath(spool), `{"measurement":"gh_workflow_job","rows":1}`)
		}, "is about gh_workflow_job, not gh_workflow_run"},
		"not a file": {func(t *testing.T, spool string) {
			t.Helper()
			if err := os.Mkdir(spoolStatePath(spool), 0o700); err != nil {
				t.Fatal(err)
			}
			// The reason is the system's own words, "is a directory" on Unix
			// and "Incorrect function." on Windows, so the error is held to
			// naming the state file it could not read.
		}, ".lp.gz.json: "},
		"its spool gone": {func(t *testing.T, spool string) {
			t.Helper()
			writeFile(t, spoolStatePath(spool), `{"measurement":"gh_workflow_run","rows":1}`)
		}, "says the spool is whole, and the spool"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := newInflux3Store(t)
			s.runsOnTheSecond()
			cfg := &config.Config{StateFile: filepath.Join(t.TempDir(), "state.json")}
			move, prune := runsSpec, waitingPrune(t)
			move.Spool, prune.Spool = cfg.MoveFile("gh_workflow_run"), cfg.RewriteFile("gh_workflow_run")
			store := &influx{sink: sink}

			c.write(t, move.Spool)
			if _, err := Unfinished(move.Spool, move.Measurement); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Unfinished = %v, want %q", err, c.want)
			}
			if _, err := store.Move(t.Context(), move, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("Move = %v, want it refused saying %q", err, c.want)
			}
			if _, err := store.Prune(t.Context(), prune, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("a prune beside it = %v, want it refused saying %q", err, c.want)
			}

			removeSpool(move.Spool)
			_ = os.Remove(spoolStatePath(move.Spool))
			c.write(t, prune.Spool)
			if _, err := store.Prune(t.Context(), prune, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("Prune = %v, want it refused saying %q", err, c.want)
			}
			if c := s.q.changes(); len(c) > 0 {
				t.Errorf("a rewrite stopped by its spool's state sent %v", c)
			}
		})
	}
}

// writeFile writes a file a test needs on disk.
func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestASpoolStateNotYetSentIsNoRewriteUnderWay: a spool whose table was never
// asked to be set aside holds no row the table lacks, so it is not said
// unfinished, nor is a rewrite with no spool named.
func TestASpoolStateNotYetSentIsNoRewriteUnderWay(t *testing.T) {
	t.Parallel()
	spool := filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	writeFile(t, spool, "")
	if err := (&spoolState{Measurement: "gh_workflow_run", Rows: 3}).save(spool); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{spool, ""} {
		if why, err := Unfinished(path, "gh_workflow_run"); why != "" || err != nil {
			t.Errorf("Unfinished(%q) = %q, %v, want no rewrite under way", path, why, err)
		}
	}
}

// TestARewriteNeedsAStateFileAndAMeasurementOfOurs: a rewrite with nowhere to
// spool, or of a table that is not this project's, is refused before a
// question; a spool named some other way than beside a state file has no
// other kind of rewrite to wait for, and goes ahead.
func TestARewriteNeedsAStateFileAndAMeasurementOfOurs(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	store := &influx{sink: sink}
	nowhere := waitingPrune(t)
	nowhere.Spool = ""
	if _, err := store.Prune(t.Context(), nowhere, clearedAt); !errors.Is(err, ErrUntouched) ||
		!strings.Contains(err.Error(), "needs a state file") {
		t.Errorf("a prune with nowhere to spool = %v", err)
	}
	notOurs := waitingPrune(t)
	notOurs.Measurement = "workflow_run"
	if _, err := store.Prune(t.Context(), notOurs, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a prune of a table that is not ours = %v", err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Fatalf("a refused prune sent %v", c)
	}
	elsewhere := waitingPrune(t)
	elsewhere.Spool = filepath.Join(t.TempDir(), "spool.lp.gz")
	if siblingSpool(elsewhere.Spool, elsewhere.Measurement) != "" {
		t.Fatalf("a spool named some other way has a sibling, %s", siblingSpool(elsewhere.Spool, elsewhere.Measurement))
	}
	aside, err := store.Prune(t.Context(), elsewhere, clearedAt)
	if err != nil || !strings.HasPrefix(aside.Name, "gh_workflow_run-") || len(s.tables["gh_workflow_run"]) != 2 {
		t.Errorf("a prune spooled elsewhere = %+v, %v, and left %d rows", aside, err, len(s.tables["gh_workflow_run"]))
	}
}

// TestARowTheSpoolCannotCarryTouchesNothing: a row line protocol cannot
// write back, because no field of it can be carried or because a column is of
// a type ghchronicle never writes, stops the rewrite before anything is set
// aside, whether a move or a prune.
func TestARowTheSpoolCannotCarryTouchesNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		odd  func(s *influx3Store)
		want string
	}{
		"no field": {func(s *influx3Store) {
			s.types["gh_workflow_run"]["url"] = "Utf8"
			s.tables["gh_workflow_run"] = append(s.tables["gh_workflow_run"], fakeRow{
				time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC),
				map[string]any{"workflow": "ci", "full_name": "o/r", "conclusion": "skipped", "url": ""},
			})
		}, "has no field line protocol can carry"},
		"a boolean holding a string": {func(s *influx3Store) {
			s.types["gh_workflow_run"]["rerun"] = "Boolean"
			s.tables["gh_workflow_run"][1].cols["rerun"] = "yes"
		}, "Boolean holds a string"},
		"a list column": {func(s *influx3Store) {
			s.types["gh_workflow_run"]["labels"] = "List(Utf8)"
			s.tables["gh_workflow_run"][1].cols["labels"] = "ubuntu-latest"
		}, "a column of type List(Utf8), which ghchronicle never writes"},
		"a tag holding a number": {func(s *influx3Store) {
			s.tables["gh_workflow_run"][1].cols["workflow"] = json.Number("5")
		}, "Dictionary(Int32, Utf8) holds a json.Number"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			prune, pruneSink := newInflux3Store(t)
			prune.waitingThenFailed()
			c.odd(prune)
			spec := waitingPrune(t)
			if _, err := (&influx{sink: pruneSink}).Prune(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("Prune = %v, want it refused saying %q", err, c.want)
			}
			noSpool(t, spec.Spool)

			move, moveSink := newInflux3Store(t)
			move.waitingThenFailed()
			move.tables["gh_workflow_run"][0].at = move.tables["gh_workflow_run"][0].at.Truncate(time.Second)
			c.odd(move)
			moveSpec := runsSpec
			moveSpec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
			if _, err := (&influx{sink: moveSink}).Move(t.Context(), moveSpec, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("Move = %v, want it refused saying %q", err, c.want)
			}
			noSpool(t, moveSpec.Spool)
			if ch := append(prune.q.changes(), move.q.changes()...); len(ch) > 0 {
				t.Errorf("a rewrite of a row it cannot carry sent %v", ch)
			}
		})
	}
}

// TestAFloatAndABooleanAreWrittenBackAsTheyWere: a field InfluxDB 3 answers
// as a float or a boolean goes back as one, not as an integer or a string,
// which the table's column would refuse.
func TestAFloatAndABooleanAreWrittenBackAsTheyWere(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.runsOnTheSecond()
	s.types["gh_workflow_run"]["ratio"] = "Float64"
	s.types["gh_workflow_run"]["rerun"] = "Boolean"
	s.tables["gh_workflow_run"][0].cols["ratio"] = json.Number("0.25")
	s.tables["gh_workflow_run"][0].cols["rerun"] = true
	spec := runsSpec
	spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
	if _, err := (&influx{sink: sink}).Move(t.Context(), spec, clearedAt); err != nil {
		t.Fatalf("Move: %v", err)
	}
	var line string
	for _, c := range s.q.changes() {
		for l := range strings.SplitSeq(c, "\n") {
			if strings.Contains(l, "run_id=19400000001i") {
				line = l
			}
		}
	}
	if !strings.Contains(line, "ratio=0.25") || !strings.Contains(line, "rerun=true") {
		t.Errorf("the run was written back as %q, want ratio=0.25 and rerun=true", line)
	}
}

// TestAWindowThatAnswersNothingHoldsNoRow: an empty answer is a window with no
// row, as InfluxDB 3 answers a query that matched none in some formats.
func TestAWindowThatAnswersNothingHoldsNoRow(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	store := &influx{sink: &config.InfluxSink{URL: srv.URL, Bucket: "github"}}
	rows, err := store.window(t.Context(), `"gh_workflow_run"`, runTypes, timeWindow{from: clearedAt}, "")
	if err != nil || rows != nil {
		t.Errorf("window = %v, %v, want no row", rows, err)
	}
	if typesOf, typesErr := store.columnTypes(t.Context(), "gh_workflow_run"); typesErr == nil {
		t.Errorf("columnTypes of a table the catalog lists nothing of = %v, want a failure", typesOf)
	}
}

// TestAPruneInTheSecondOfAnotherCopyMakesItsOwn: InfluxDB 3 names a copy by
// the second of its delete, so a prune whose delete would fall in the second
// of a copy made already waits for the next, and the copy it reports is its
// own, the earlier one left as it was.
func TestAPruneInTheSecondOfAnotherCopyMakesItsOwn(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	earlier := "gh_workflow_run-" + time.Now().UTC().Format(stampLayout)
	s.types[earlier] = maps.Clone(runTypes)
	s.tables[earlier] = []fakeRow{{clearedAt, map[string]any{"workflow": "ci", "full_name": "o/r", "run_id": json.Number("1")}}}
	spec := waitingPrune(t)
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if err != nil || aside.Name == earlier || !strings.HasPrefix(aside.Name, "gh_workflow_run-") {
		t.Fatalf("Prune = %+v, %v, want a copy of its own beside %s", aside, err, earlier)
	}
	if len(s.tables[earlier]) != 1 || len(s.tables[aside.Name]) != 3 {
		t.Errorf("the earlier copy holds %d rows and the prune's %d, want 1 and 3", len(s.tables[earlier]),
			len(s.tables[aside.Name]))
	}
}

// TestAResumedRewriteSaysWhatItApplied: the error a resumed prune returns says
// the steps it applied, or none, and when it applied nothing how many rows
// are left and that the prune is to be run again.
func TestAResumedRewriteSaysWhatItApplied(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  *ResumedError
		want []string
	}{
		{
			&ResumedError{Measurement: "gh_workflow_run", Steps: []string{"a", "b"}},
			[]string{"a rewrite of gh_workflow_run", "which applied a, b;", "run -migrate -yes again"},
		},
		{&ResumedError{Measurement: "gh_workflow_run"}, []string{"which applied no step;"}},
		{
			&ResumedError{Measurement: "gh_workflow_run", Unapplied: []string{"a"}, Left: 2},
			[]string{"not set aside, which still holds 2 of the rows", "a was not applied", "run -migrate -yes again"},
		},
	} {
		for _, want := range c.want {
			if !strings.Contains(c.err.Error(), want) {
				t.Errorf("%#v says %q, want it to hold %q", c.err, c.err.Error(), want)
			}
		}
	}
}

// TestAPruneWithNoStepsResumedSaysItAppliedNone: a prune killed before its
// delete whose state recorded no step says it applied none, and leaves no
// spool.
func TestAPruneWithNoStepsResumedSaysItAppliedNone(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	spec := waitingPrune(t)
	spec.Steps = nil
	store := &influx{sink: sink}
	killedBeforeDelete(t, store, spec, true)
	_, err := store.Prune(t.Context(), spec, clearedAt)
	var resumed *ResumedError
	if !errors.As(err, &resumed) || len(resumed.Steps) > 0 || len(resumed.Unapplied) > 0 ||
		!strings.Contains(err.Error(), "applied no step") {
		t.Errorf("the resumed prune = %v, want it to say it applied no step", err)
	}
	noSpool(t, spec.Spool)
}

// TestAnAnswerNoInfluxDBWritesStopsTheRewrite: a day, a row's time or a whole
// answer in a shape InfluxDB 3 does not write is a failure before anything is
// set aside, never a day or a row read as empty.
func TestAnAnswerNoInfluxDBWritesStopsTheRewrite(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		gate influxGate
		want string
	}{
		"a day that is no date": {
			answeringWith("SELECT date_trunc('day'", `[{"d":"someday","n":1}]`),
			`a day of "gh_workflow_run" counted as "someday"`,
		},
		"rows that are no JSON": {answeringWith("SELECT * FROM", `<html>bad gateway</html>`), `reading "gh_workflow_run"`},
		"a row that is no time": {answeringWith("SELECT * FROM", `[{"time":"yesterday","run_id":1}]`), `dated "yesterday"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, sink := gatedInflux3(t, c.gate)
			s.waitingThenFailed()
			before := heldRows(s, "gh_workflow_run")
			spec := waitingPrune(t)
			if _, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
				!strings.Contains(err.Error(), c.want) {
				t.Errorf("Prune = %v, want it refused saying %q", err, c.want)
			}
			if got := heldRows(s, "gh_workflow_run"); !slices.Equal(got, before) || len(s.q.changes()) > 0 {
				t.Errorf("a refused prune left %v and sent %v", got, s.q.changes())
			}
			noSpool(t, spec.Spool)
		})
	}
}

// refusingListsOnceSet refuses every list of the tables once refusing is
// set, and passes everything else.
func refusingListsOnceSet(refusing *atomic.Bool) influxGate {
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !refusing.Load() || !strings.Contains(askedAs(r), "information_schema.tables") {
			return false
		}
		refuseInflux(s, w, r)
		return true
	}
}

// TestAResumedRewriteThatCannotListTheCopiesWritesNothing: a rewrite resumed
// from its spool first looks for the copy the server made, and a list the
// server refuses leaves the spool where it is and writes none of it, for a
// prune and for a move alike.
func TestAResumedRewriteThatCannotListTheCopiesWritesNothing(t *testing.T) {
	t.Parallel()
	t.Run("a prune", func(t *testing.T) {
		t.Parallel()
		var refusing atomic.Bool
		s, sink := gatedInflux3(t, refusingListsOnceSet(&refusing))
		s.waitingThenFailed()
		spec := waitingPrune(t)
		store := &influx{sink: sink}
		killedBeforeDelete(t, store, spec, true)
		refusing.Store(true)
		if _, err := store.Prune(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) {
			t.Errorf("the resumed prune = %v, want it to leave the store as it was", err)
		}
		if c := s.q.changes(); len(c) > 0 {
			t.Errorf("the resumed prune sent %v", c)
		}
		if why, err := Unfinished(spec.Spool, spec.Measurement); why == "" || err != nil {
			t.Errorf("the spool reads as %q, %v, want it still unfinished", why, err)
		}
	})
	t.Run("a move", func(t *testing.T) {
		t.Parallel()
		var refusing atomic.Bool
		s, sink := gatedInflux3(t, refusingListsOnceSet(&refusing))
		s.runsOnTheSecond()
		s.failWrite = 1
		spec := runsSpec
		spec.Spool = filepath.Join(t.TempDir(), "state-move-gh_workflow_run.lp.gz")
		store := &influx{sink: sink}
		if _, err := store.Move(t.Context(), spec, clearedAt); err == nil {
			t.Fatal("a move whose write was refused ended")
		}
		st, err := readSpoolState(spec.Spool, spec.Measurement)
		if err != nil {
			t.Fatal(err)
		}
		st.Aside = ""
		if err = st.save(spec.Spool); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		writes := s.writes
		s.mu.Unlock()
		refusing.Store(true)
		if _, err = store.Move(t.Context(), spec, clearedAt.Add(time.Hour)); !errors.Is(err, ErrUntouched) {
			t.Errorf("the resumed move = %v, want it to leave the store as it was", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.writes != writes {
			t.Errorf("the resumed move wrote %d times", s.writes-writes)
		}
		if lines := readSpool(t, spec.Spool); len(lines) != 3 {
			t.Errorf("the spool holds %d lines after the resumed move stopped, want its 3", len(lines))
		}
	})
}

// TestAResumedPruneThatCannotAskAgainSaysSo: a prune resumed from its spool
// asks for the rows it removed once the spool is back, and a question refused
// there is said, with the spool gone since every row it held is back.
func TestAResumedPruneThatCannotAskAgainSaysSo(t *testing.T) {
	t.Parallel()
	s, sink := gatedInflux3(t, afterAWrite(refusingNth("SELECT * FROM", 1)))
	s.waitingThenFailed()
	spec := waitingPrune(t)
	store := &influx{sink: sink}
	killedBeforeDelete(t, store, spec, true)
	_, err := store.Prune(t.Context(), spec, clearedAt)
	var resumed *ResumedError
	if err == nil || errors.As(err, &resumed) || !strings.Contains(err.Error(), "left unfinished was written back, and asking") {
		t.Errorf("the resumed prune = %v, want it to say the rows it removed could not be asked for", err)
	}
	noSpool(t, spec.Spool)
}

// TestASpoolThatIsNotGzipIsKept: a spool damaged on disk is not written back
// and not removed: it may be the only copy of the table's rows.
func TestASpoolThatIsNotGzipIsKept(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	spec := waitingPrune(t)
	writeFile(t, spec.Spool, "gh_workflow_run,full_name=o/r run_id=1i 1\n")
	if err := (&spoolState{
		Measurement: spec.Measurement, Rows: 1, ClearSent: clearedAt, Aside: "gh_workflow_run-20260929T101010",
		Steps: pruneSteps,
	}).save(spec.Spool); err != nil {
		t.Fatal(err)
	}
	_, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if err == nil || !strings.Contains(err.Error(), spec.Spool) {
		t.Errorf("a prune resumed from a damaged spool = %v, want a failure naming it", err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a damaged spool was written back: %v", c)
	}
	if _, statErr := os.Stat(spec.Spool); statErr != nil {
		t.Errorf("the damaged spool is gone: %v", statErr)
	}
}

// TestAPruneOfEveryRowLeavesNoTable: a prune that removes every row of its
// table spools nothing, writes nothing back, and holds the table to no day;
// the copy keeps the rows.
func TestAPruneOfEveryRowLeavesNoTable(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	s.tables["gh_workflow_run"] = s.tables["gh_workflow_run"][:1]
	spec := waitingPrune(t)
	aside, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt)
	if err != nil || !strings.HasPrefix(aside.Name, "gh_workflow_run-") {
		t.Fatalf("Prune = %+v, %v", aside, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, live := s.tables["gh_workflow_run"]; live || len(s.tables[aside.Name]) != 1 || s.writes != 0 {
		t.Errorf("after the prune the table is there %v, the copy holds %d rows and %d writes were sent", live,
			len(s.tables[aside.Name]), s.writes)
	}
	noSpool(t, spec.Spool)
}

// TestASpoolWhoseDirectoryIsGoneTouchesNothing: a spool that cannot be
// written, its state file's directory gone, stops the rewrite before the
// table is set aside.
func TestASpoolWhoseDirectoryIsGoneTouchesNothing(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.waitingThenFailed()
	spec := waitingPrune(t)
	spec.Spool = filepath.Join(t.TempDir(), "gone", "state-rewrite-gh_workflow_run.lp.gz")
	if _, err := (&influx{sink: sink}).Prune(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
		!strings.Contains(err.Error(), "writing the spool") {
		t.Errorf("Prune = %v, want it refused saying the spool could not be written", err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a prune with no spool sent %v", c)
	}
}
