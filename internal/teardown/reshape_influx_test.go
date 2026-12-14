package teardown

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// commitsWithAuthors fills the store with gh_commit as 2.11.0 left it: one
// commit stored twice under two authors, one once, both on one day, and a
// table of something else.
func (s *influx3Store) commitsWithAuthors() {
	tag := "Dictionary(Int32, Utf8)"
	s.types["gh_commit"] = map[string]string{
		"time": "Timestamp(ns)", "full_name": tag, "sha": tag, "author": tag, "branch": tag, "additions": "Int64",
	}
	at := time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC)
	s.tables["gh_commit"] = []fakeRow{
		{at, map[string]any{"full_name": "o/r", "sha": "3fa2", "author": "bfs2021", "branch": "main", "additions": int64(1)}},
		{at, map[string]any{"full_name": "o/r", "sha": "3fa2", "author": "zgy", "branch": "main", "additions": int64(2)}},
		{at.Add(time.Hour), map[string]any{"full_name": "o/r", "sha": "9c1d", "author": "Jose", "branch": "master", "additions": int64(3)}},
	}
	s.types["gh_repo"] = map[string]string{"time": "Timestamp(ns)", "full_name": tag, "stars": "Int64"}
	s.tables["gh_repo"] = []fakeRow{{at, map[string]any{"full_name": "o/r", "stars": int64(3)}}}
}

// commitsSpec is the commit author's reshape, spooled beside a state file.
func commitsSpec(t *testing.T) ReshapeSpec {
	t.Helper()
	cfg := &config.Config{StateFile: filepath.Join(t.TempDir(), "state.json")}
	spec := authorSpec()
	spec.Spool, spec.Steps = cfg.ReshapeFile("gh_commit"), []string{"2.12.0/gh_commit/author_branch"}
	return spec
}

// TestInfluxDB3ReshapesThroughItsOwnSpool: every row is spooled and folded
// before the table is set aside, the write back is held to the lines after
// the fold (two where the day counted three), only the table named is set
// aside and written, the table is asked again after the write back, and it
// holds no old tag's column once done. A second reshape finds nothing.
func TestInfluxDB3ReshapesThroughItsOwnSpool(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.commitsWithAuthors()
	spec := commitsSpec(t)
	store := &influx{sink: sink}
	aside, err := store.Reshape(t.Context(), spec, clearedAt)
	if err != nil || !aside.ByServer || !strings.HasPrefix(aside.Name, "gh_commit-") {
		t.Fatalf("Reshape = %+v, %v", aside, err)
	}
	rows := s.tables["gh_commit"]
	if len(rows) != 2 || len(s.tables[aside.Name]) != 3 || len(s.tables["gh_repo"]) != 1 {
		t.Fatalf("after the reshape the tables hold %d, %d (the copy) and %d rows", len(rows),
			len(s.tables[aside.Name]), len(s.tables["gh_repo"]))
	}
	for _, r := range rows {
		if r.cols["sha"] == "3fa2" && (r.cols["commit_author"] != "zgy" || r.cols["additions"] != int64(2)) {
			t.Errorf("the commit stored twice became %v, want zgy's row", r.cols)
		}
	}
	for _, old := range spec.OldTags {
		if _, has := s.types["gh_commit"][old]; has {
			t.Errorf("the table written back has a column %s", old)
		}
	}
	checkReshapeRequests(t, s.q.seen)
	if _, err = os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spool is still there after a reshape that ended: %v", err)
	}
	before := len(s.q.changes())
	if again, againErr := store.Reshape(t.Context(), spec, clearedAt.Add(time.Hour)); againErr != nil ||
		again.Name != "" || len(s.q.changes()) != before {
		t.Errorf("a second reshape = %+v, %v, and sent %v", again, againErr, s.q.changes()[before:])
	}
}

// checkReshapeRequests holds a reshape's requests to the table it reshapes:
// every write in the new shape, nothing else set aside, and the catalog asked
// again after the last write.
func checkReshapeRequests(t *testing.T, seen []string) {
	t.Helper()
	lastWrite, lastAsked := -1, -1
	for n, line := range seen {
		switch {
		case strings.HasPrefix(line, "POST /api/v2/write"):
			lastWrite = n
			if !strings.Contains(line, " gh_commit,") || strings.Contains(line, ",author=") {
				t.Errorf("the reshape wrote %.160s", line)
			}
		case strings.Contains(line, "information_schema.columns"):
			lastAsked = n
		case strings.HasPrefix(line, "DELETE ") && !strings.Contains(line, "table=gh_commit"):
			t.Errorf("the reshape set aside %.160s", line)
		}
	}
	if lastAsked < lastWrite {
		t.Error("the table was not asked again after it was written back")
	}
}

// TestAnInfluxDB3ReshapeHoldsEachDayToTheCountBeforeTheFold: a day that
// answers fewer rows than the server counted stops the reshape before the
// table is touched, though the fold would have spooled fewer lines still.
func TestAnInfluxDB3ReshapeHoldsEachDayToTheCountBeforeTheFold(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.commitsWithAuthors()
	s.shortDay = "2026-11-09"
	spec := commitsSpec(t)
	if _, err := (&influx{sink: sink}).Reshape(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
		!strings.Contains(err.Error(), "counted 3") {
		t.Fatalf("a short day gave %v, want the reshape refused untouched", err)
	}
	if c := s.q.changes(); len(c) > 0 {
		t.Errorf("a refused reshape sent %v", c)
	}
	if _, err := os.Stat(spec.Spool); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused reshape left its spool: %v", err)
	}
}

// TestAnInfluxDB3ReshapeCutShortResumesAsAReshape: a write refused after the
// table was set aside keeps the spool, which says it is a reshape's and the
// step it applies; the next reshape writes it back without reading the table
// again; and a move handed that spool refuses it rather than finish it as
// its own.
func TestAnInfluxDB3ReshapeCutShortResumesAsAReshape(t *testing.T) {
	t.Parallel()
	s, sink := newInflux3Store(t)
	s.commitsWithAuthors()
	s.failWrite = 1
	spec := commitsSpec(t)
	store := &influx{sink: sink}
	if _, err := store.Reshape(t.Context(), spec, clearedAt); err == nil || errors.Is(err, ErrUntouched) {
		t.Fatalf("a reshape whose write was refused = %v", err)
	}
	st, err := readSpoolState(spec.Spool, spec.Measurement)
	if err != nil || st.Kind != kindReshape || len(st.Steps) != 1 || st.ClearSent.IsZero() {
		t.Fatalf("the spool's state is %+v, %v", st, err)
	}
	if steps, stepsErr := ReshapeSteps(spec.Spool, spec.Measurement); stepsErr != nil || len(steps) != 1 {
		t.Errorf("the steps a resumed reshape applies are %v, %v", steps, stepsErr)
	}
	if why, unfinishedErr := Unfinished(spec.Spool, spec.Measurement); unfinishedErr != nil || why == "" {
		t.Errorf("a reshape cut short reads as finished: %q, %v", why, unfinishedErr)
	}
	moved := MoveSpec{Measurement: "gh_commit", Moved: "id", Spool: spec.Spool}
	if _, err = store.Move(t.Context(), moved, clearedAt); !errors.Is(err, ErrUntouched) ||
		!strings.Contains(err.Error(), "reshape") {
		t.Errorf("a move handed a reshape's spool gave %v, want it refused", err)
	}
	s.q.mu.Lock()
	s.q.seen = nil
	s.q.mu.Unlock()
	if _, err = store.Reshape(t.Context(), spec, clearedAt.Add(time.Hour)); err != nil {
		t.Fatalf("the resumed reshape: %v", err)
	}
	for _, seen := range s.q.seen {
		if strings.Contains(seen, "SELECT *") || strings.HasPrefix(seen, "DELETE ") {
			t.Errorf("the resumed reshape read or set aside the table again: %.160s", seen)
		}
	}
	if len(s.tables["gh_commit"]) != 2 {
		t.Errorf("the resumed reshape wrote back %d rows, want 2", len(s.tables["gh_commit"]))
	}
}

// TestAReshapeWaitsForAMoveOrAPruneOfItsTable: a reshape refuses a table a
// move's or a prune's rewrite set aside and has not written back, and a move
// or a prune refuses one a reshape left so.
func TestAReshapeWaitsForAMoveOrAPruneOfItsTable(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{StateFile: filepath.Join(t.TempDir(), "state.json")}
	waiting := &spoolState{Measurement: "gh_commit", Rows: 3, ClearSent: clearedAt}
	for _, other := range []string{cfg.MoveFile("gh_commit"), cfg.RewriteFile("gh_commit")} {
		s, sink := newInflux3Store(t)
		s.commitsWithAuthors()
		writeSpool(t, other, waiting)
		spec := authorSpec()
		spec.Spool = cfg.ReshapeFile("gh_commit")
		if _, err := (&influx{sink: sink}).Reshape(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
			!strings.Contains(err.Error(), "has not written all of") {
			t.Errorf("a reshape beside %s gave %v", other, err)
		}
		if c := s.q.changes(); len(c) > 0 {
			t.Errorf("a refused reshape sent %v", c)
		}
		removeSpool(other)
	}
	s, sink := newInflux3Store(t)
	s.commitsWithAuthors()
	reshaping := *waiting
	reshaping.Kind = kindReshape
	writeSpool(t, cfg.ReshapeFile("gh_commit"), &reshaping)
	move := MoveSpec{Measurement: "gh_commit", Moved: "id", Spool: cfg.MoveFile("gh_commit")}
	if _, err := (&influx{sink: sink}).Move(t.Context(), move, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Errorf("a move beside a reshape's spool gave %v", err)
	}
}

// TestInfluxDB2IsNeverReshaped: it keeps no copy and cannot rename.
func TestInfluxDB2IsNeverReshaped(t *testing.T) {
	t.Parallel()
	q := &requests{}
	sink := influx2Ping(t, q)
	spec := commitsSpec(t)
	if _, err := (&influx{sink: sink}).Reshape(t.Context(), spec, clearedAt); !errors.Is(err, ErrUntouched) ||
		!strings.Contains(err.Error(), "InfluxDB 2") {
		t.Errorf("a reshape of InfluxDB 2 gave %v", err)
	}
	if c := q.changes(); len(c) > 0 {
		t.Errorf("a refused reshape sent %v", c)
	}
}

// writeSpool leaves a spool and its state as a rewrite cut short does.
func writeSpool(t *testing.T, spool string, st *spoolState) {
	t.Helper()
	if err := os.WriteFile(spool, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.save(spool); err != nil {
		t.Fatal(err)
	}
}
