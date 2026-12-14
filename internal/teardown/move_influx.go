package teardown

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// partialSuffix names the file a durable write fills before it is renamed.
const partialSuffix = ".partial"

// InfluxDB 3 has no UPDATE and no way to delete a row, only a table. So a
// rewrite of a table, a move of its rows to their own instants or a prune of
// some of them, writes every row it keeps, as it keeps it, to a file beside
// the state file first, synced to the disk, with how many rows each day
// holds; then sets the table aside, which the server keeps, 72 hours by
// default; then writes the file back, newest day first, and checks every day
// against the file before it removes it. The file is line protocol, so
// whoever finds it after a failure can write it back by hand.
//
// A run cut short resumes from the file: once the table was set aside the
// file is the only whole copy outside the server's, and nothing deletes it
// until every day it holds is in the table again.

// spoolState is what the file beside the spool says of it, written once the
// spool is whole and again once the table is set aside.
type spoolState struct {
	Measurement string `json:"measurement"`
	// Kind is the rewrite that wrote the spool, kindMove, kindPrune or
	// kindReshape, which is what a run that resumes it finishes it as. A
	// spool written before the kinds were recorded is a move's or a
	// prune's, which their files tell apart.
	Kind string `json:"kind,omitempty"`
	// Rows is how many lines the spool holds.
	Rows int64 `json:"rows"`
	// Days is how many distinct rows each UTC day of the spool holds, which
	// the table holds at least once the spool is written back.
	Days map[string]int64 `json:"days"`
	// ClearSent is when the table was asked to be set aside. From then on the
	// spool is never written again: the table it was read from may be gone.
	ClearSent time.Time `json:"clear_sent,omitzero"`
	// Aside is the copy the server made, once it said so.
	Aside string `json:"aside,omitempty"`
	// Steps is what the rewrite applies: the registry IDs and the rename
	// keys of a prune, none for a move. A rewrite a later run resumes
	// applied exactly these, whatever that run has pending by then.
	Steps []string `json:"steps,omitempty"`
	// Drop is the rows a prune removes, and DropTags the tags each is held
	// to. A run cut short after ClearSent was saved and before the delete
	// reached the server leaves the table whole, and writing the spool back
	// into it removes nothing: a resumed prune asks for these again, and
	// says its steps applied only when none is there.
	Drop     []spooledIdentity `json:"drop,omitempty"`
	DropTags []string          `json:"drop_tags,omitempty"`
}

// spooledIdentity is an Identity as a spool's state keeps it.
type spooledIdentity struct {
	Time time.Time         `json:"time"`
	Tags map[string]string `json:"tags"`
}

// pruned is the drop a resumed prune asks for again, and whether the state
// named one: a state that names steps and no drop cannot say what it removed.
func (st *spoolState) pruned() (PruneSpec, bool) {
	spec := PruneSpec{Measurement: st.Measurement, Tags: st.DropTags}
	for _, id := range st.Drop {
		spec.Drop = append(spec.Drop, Identity{Time: id.Time, Tags: id.Tags})
	}
	return spec, len(spec.Drop) > 0
}

// spoolStatePath is where the state of a spool is kept.
func spoolStatePath(spool string) string { return spool + ".json" }

// errNoSpool is a move with no spool on disk: none began, or the last one
// ended.
var errNoSpool = errors.New("no spool")

// readSpoolState is the state of the spool, errNoSpool when there is none.
func readSpoolState(spool, measurement string) (*spoolState, error) {
	b, err := os.ReadFile(spoolStatePath(spool))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errNoSpool
	}
	if err != nil {
		return nil, err
	}
	var st spoolState
	if err = json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", spoolStatePath(spool), err)
	}
	if st.Measurement != measurement {
		return nil, fmt.Errorf("%s is about %s, not %s", spoolStatePath(spool), st.Measurement, measurement)
	}
	if _, err = os.Stat(spool); err != nil {
		return nil, fmt.Errorf("%s says the spool is whole, and the spool: %w", spoolStatePath(spool), err)
	}
	return &st, nil
}

// writeDurably writes a file under a temporary name, syncs it and renames it
// into place, so that a crash leaves either the old file or the new one.
func writeDurably(path string, write func(io.Writer) error) error {
	tmp := path + partialSuffix
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if dir, dirErr := os.Open(filepath.Dir(path)); dirErr == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (st *spoolState) save(spool string) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeDurably(spoolStatePath(spool), func(w io.Writer) error { _, writeErr := w.Write(b); return writeErr })
}

// The kinds of rewrite a spool's state records.
const (
	kindMove    = "move"
	kindPrune   = "prune"
	kindReshape = "reshape"
)

// rewrite is what one rewrite does to the rows of an InfluxDB 3 table.
type rewrite struct {
	// kind is which rewrite this is, recorded with the spool.
	kind        string
	measurement string
	// spool is the file the rows kept are written to first.
	spool string
	// steps is what the rewrite applies, kept with the spool.
	steps []string
	// drop is the rows a prune removes, kept with the spool; none for a move.
	drop PruneSpec
	// lines is one day's rows as the lines the table keeps of them.
	lines func(types map[string]string, rows []Row) ([]string, error)
	// spooled is told once the spool is whole and before the table is
	// touched; an error stops the rewrite there, the store as it was, and
	// errNothingLeft stops it as a rewrite with nothing to do.
	spooled func() error
}

// errNothingLeft is a spool that, once whole, changed no row of the table:
// what it was to remove went between the question and the read.
var errNothingLeft = errors.New("nothing left to rewrite")

// Move moves every row of InfluxDB 3's table to its own instant, through the
// spool, as described above. InfluxDB 2 cannot be moved.
func (i *influx) Move(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error) {
	if err := i.rewritable(ctx, spec.Measurement, spec.Spool, "move"); err != nil {
		return Aside{}, untouched(err)
	}
	st, err := readSpoolState(spec.Spool, spec.Measurement)
	switch {
	case errors.Is(err, errNoSpool):
	case err != nil:
		return Aside{}, untouched(err)
	case !st.ofKind(kindMove):
		return Aside{}, untouched(st.otherKind(spec.Spool, kindMove))
	case !st.ClearSent.IsZero():
		return i.resume(ctx, spec, st, at)
	}
	return i.moveLive(ctx, spec, at)
}

// Prune removes the rows spec names from InfluxDB 3's table, through the
// spool, as described above: every other row is written to it, the table is
// set aside and the spool written back. A table that holds none of them is
// never spooled. Once it is written back, the rows named are asked for again
// and none may be there. InfluxDB 2 cannot be pruned.
//
// A rewrite an earlier run left unfinished is finished first and alone, and
// said with a ResumedError: the rows spec names were read while the table was
// missing the rows that spool held.
func (i *influx) Prune(ctx context.Context, spec PruneSpec, at time.Time) (Aside, error) {
	if err := i.rewritable(ctx, spec.Measurement, spec.Spool, "prune"); err != nil {
		return Aside{}, untouched(err)
	}
	st, err := readSpoolState(spec.Spool, spec.Measurement)
	switch {
	case errors.Is(err, errNoSpool):
	case err != nil:
		return Aside{}, untouched(err)
	case !st.ofKind(kindPrune):
		return Aside{}, untouched(st.otherKind(spec.Spool, kindPrune))
	case !st.ClearSent.IsZero():
		return i.resumePrune(ctx, spec, st)
	}
	drops := newDropSet(spec)
	types, err := i.typesOf(ctx, spec.Measurement)
	if err != nil {
		return Aside{}, untouched(err)
	}
	held := 0
	if !drops.empty() && len(types) > 0 {
		if held, err = i.dropsHeld(ctx, spec.Measurement, types, drops); err != nil {
			return Aside{}, untouched(err)
		}
	}
	if held == 0 {
		removeSpool(spec.Spool)
		return Aside{}, nil
	}
	drops.recount()
	aside, err := i.rewriteLive(ctx, rewrite{
		kind: kindPrune, measurement: spec.Measurement, spool: spec.Spool, steps: spec.Steps, drop: spec,
		lines: func(types map[string]string, rows []Row) ([]string, error) {
			return keptLines(spec.Measurement, types, rows, drops.names)
		},
		spooled: func() error {
			n, foundErr := drops.found(spec.Measurement)
			if foundErr == nil && n == 0 {
				return errNothingLeft
			}
			return foundErr
		},
	}, at)
	if err != nil {
		return aside, err
	}
	// A failure here is said, and changes nothing: the spool held every row
	// that was kept, and it is written back.
	left, err := i.dropsLeft(ctx, spec.Measurement, drops)
	if err != nil {
		return aside, err
	}
	if left > 0 {
		return aside, fmt.Errorf("%s still holds %d of the rows the prune removed once it was written back",
			spec.Measurement, left)
	}
	return aside, nil
}

// dropsLeft is how many of the rows a prune names the table holds once its
// spool is written back.
func (i *influx) dropsLeft(ctx context.Context, measurement string, drops *dropSet) (int, error) {
	left := 0
	types, err := i.typesOf(ctx, measurement)
	if err == nil && len(types) > 0 {
		left, err = i.dropsHeld(ctx, measurement, types, drops)
	}
	if err != nil {
		return 0, fmt.Errorf("asking %s again for the rows it removed: %w", measurement, err)
	}
	return left, nil
}

// resumePrune writes back a prune's spool an earlier run left after it saved
// ClearSent, and says with a ResumedError which of its steps that applied.
// The spool alone does not say the table was ever set aside: a run killed
// before the delete reached the server, or whose delete failed with the
// listing after it, left the table whole, and the spool written back into it
// removed nothing. So the rows the spool's state names are asked for again,
// and its steps are said applied only when none is there.
func (i *influx) resumePrune(ctx context.Context, spec PruneSpec, st *spoolState) (Aside, error) {
	aside, err := i.finish(ctx, spec.Measurement, spec.Spool, st)
	if err != nil {
		return aside, err
	}
	resumed := &ResumedError{Measurement: spec.Measurement, Steps: st.Steps}
	if len(st.Steps) == 0 {
		return aside, resumed
	}
	named, ok := st.pruned()
	if !ok {
		resumed.Steps, resumed.Unapplied = nil, st.Steps
		return aside, resumed
	}
	left, err := i.dropsLeft(ctx, spec.Measurement, newDropSet(named))
	if err != nil {
		return aside, fmt.Errorf("a rewrite of %s an earlier run left unfinished was written back, and %w; "+
			"run -migrate -yes again", spec.Measurement, err)
	}
	if left > 0 {
		resumed.Steps, resumed.Unapplied, resumed.Left = nil, st.Steps, left
	}
	return aside, resumed
}

// typesOf is each column of a live table and its data type, none when there
// is no such table.
func (i *influx) typesOf(ctx context.Context, measurement string) (map[string]string, error) {
	cols, err := i.catalog(ctx, measurement)
	if err != nil || len(cols) == 0 {
		return nil, err
	}
	return i.columnTypes(ctx, measurement)
}

// dropsHeld is how many of the rows a prune names the table holds, reading
// each day one is dated in. One named twice is an error.
func (i *influx) dropsHeld(ctx context.Context, measurement string, types map[string]string, drops *dropSet) (int, error) {
	drops.recount()
	for _, day := range drops.days() {
		rows, err := i.window(ctx, quoteIdent(measurement), types, timeWindow{from: day, to: day.Add(24 * time.Hour)}, "")
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			drops.names(r)
		}
	}
	return drops.found(measurement)
}

// keptLines is a day's rows as the lines the spool keeps: every row the prune
// does not name, as it was, one line per identity.
func keptLines(measurement string, types map[string]string, rows []Row, named func(Row) bool) ([]string, error) {
	out := make([]string, 0, len(rows))
	written := map[uint64]bool{}
	for _, r := range rows {
		if named(r) {
			continue
		}
		p := influxPoint(measurement, types, r)
		line := sink.LineProtocol(p)
		if line == "" {
			return nil, fmt.Errorf("a row of %s at %s has no field line protocol can carry", measurement,
				r.Time.Format(time.RFC3339Nano))
		}
		if key := seriesHash(p); !written[key] {
			written[key] = true
			out = append(out, line)
		}
	}
	return out, nil
}

// rewritable refuses a rewrite this store cannot make, or must not make yet:
// InfluxDB 2, no state file to spool beside, and a table another kind of
// rewrite set aside and has not written back. A move, a prune and a reshape
// spool to three files, and a rewrite that read the table while another's
// rows were still in its spool would set aside a table missing them, and the
// other would then write rows back that it had moved, removed or reshaped.
func (i *influx) rewritable(ctx context.Context, measurement, spool, what string) error {
	if err := clearable(measurement); err != nil {
		return err
	}
	if _, err := i.Describe(ctx); err != nil {
		return err
	}
	if i.v2 {
		return fmt.Errorf("InfluxDB 2 keeps no copy of a table and cannot %s a row", what)
	}
	if spool == "" {
		return fmt.Errorf("a %s of InfluxDB 3 needs a state file to write its spool beside", what)
	}
	for _, other := range siblingSpools(spool, measurement) {
		if unfinished, err := Unfinished(other, measurement); err != nil || unfinished != "" {
			return errors.Join(err, errorIf(unfinished != "", unfinished+"; the -migrate -yes that began it finishes it first"))
		}
	}
	return nil
}

// ofKind says whether a spool was written by the kind of rewrite named: its
// state says so, or, written before the state said, the rewrite is a move or
// a prune, which spooled to files of their own then too.
func (st *spoolState) ofKind(kind string) bool {
	return st.Kind == kind || st.Kind == "" && kind != kindReshape
}

// otherKind is the refusal of a spool another kind of rewrite wrote, which
// finishing as this one would write back as the wrong thing.
func (st *spoolState) otherKind(spool, kind string) error {
	return fmt.Errorf("%s was written by a %s of %s, not a %s: it is finished by the -migrate -yes that "+
		"applies that", spool, firstOf(st.Kind, "rewrite"), st.Measurement, kind)
}

// errorIf is an error of the text when cond holds, nil otherwise.
func errorIf(cond bool, text string) error {
	if !cond {
		return nil
	}
	return errors.New(text)
}

// The spools of the three kinds of rewrite, as config.MoveFile,
// config.RewriteFile and config.ReshapeFile name them beside the state file.
const (
	moveInfix    = "-move-"
	rewriteInfix = "-rewrite-"
	reshapeInfix = "-reshape-"
	spoolSuffix  = ".lp.gz"
)

// siblingSpools is the spools the other kinds of rewrite of the measurement
// write, beside this one: a prune's and a reshape's for a move's, and so on.
// None for a spool named some other way.
func siblingSpools(spool, measurement string) []string {
	infixes := []string{moveInfix, rewriteInfix, reshapeInfix}
	for _, infix := range infixes {
		base, ok := strings.CutSuffix(spool, infix+measurement+spoolSuffix)
		if !ok {
			continue
		}
		var out []string
		for _, other := range infixes {
			if other != infix {
				out = append(out, base+other+measurement+spoolSuffix)
			}
		}
		return out
	}
	return nil
}

// Unfinished says why a rewrite of the measurement through the spool named is
// not over, empty when it is: it set the table aside and has not written all
// of the spool back yet, so the table is missing rows only the spool holds,
// and anything that reads it, to plan a prune among other things, reads it
// short.
func Unfinished(spool, measurement string) (string, error) {
	if spool == "" {
		return "", nil
	}
	st, err := readSpoolState(spool, measurement)
	switch {
	case errors.Is(err, errNoSpool):
		return "", nil
	case err != nil:
		return "", err
	case st.ClearSent.IsZero():
		return "", nil
	}
	return fmt.Sprintf("a rewrite set %s aside on %s and has not written all of %s back yet: %d rows",
		measurement, st.ClearSent.Format(time.DateTime), spool, st.Rows), nil
}

// resume finishes a move whose table was asked to be set aside, so the spool
// may be the only copy of its rows: it is written back first, whatever the
// table holds now, and never written over. A row the service wrote on the
// second since is moved by the pass after it, in this same call.
func (i *influx) resume(ctx context.Context, spec MoveSpec, st *spoolState, at time.Time) (Aside, error) {
	aside, err := i.finish(ctx, spec.Measurement, spec.Spool, st)
	if err != nil {
		return aside, err
	}
	again, err := i.moveLive(ctx, spec, at)
	if err != nil || again.Name != "" {
		return again, err
	}
	return aside, nil
}

// finish writes back a spool whose table was asked to be set aside, after
// recording the copy the server made of it.
func (i *influx) finish(ctx context.Context, measurement, spool string, st *spoolState) (Aside, error) {
	if err := i.asideSince(ctx, measurement, spool, st); err != nil {
		return Aside{}, untouched(err)
	}
	return i.writeBack(ctx, measurement, spool, st)
}

// moveLive moves the table as it is: spooled, set aside, written back.
func (i *influx) moveLive(ctx context.Context, spec MoveSpec, at time.Time) (Aside, error) {
	live := spec
	live.Spool = ""
	w, err := i.Whole(ctx, live)
	if err != nil {
		return Aside{}, untouched(err)
	}
	if !w.Exists || !w.Movable {
		removeSpool(spec.Spool)
		return Aside{}, nil
	}
	return i.rewriteLive(ctx, rewrite{
		kind: kindMove, measurement: spec.Measurement, spool: spec.Spool,
		lines: func(types map[string]string, rows []Row) ([]string, error) { return spoolLines(spec, types, rows) },
	}, at)
}

// rewriteLive rewrites the table as it is: spooled, set aside, written back.
func (i *influx) rewriteLive(ctx context.Context, rw rewrite, at time.Time) (Aside, error) {
	st, err := i.spool(ctx, rw)
	if err != nil {
		removeSpool(rw.spool)
		return Aside{}, untouched(fmt.Errorf("writing the spool: %w", err))
	}
	if rw.spooled != nil {
		if err = rw.spooled(); err != nil {
			removeSpool(rw.spool)
			if errors.Is(err, errNothingLeft) {
				return Aside{}, nil
			}
			return Aside{}, untouched(err)
		}
	}
	st.Kind, st.Steps = rw.kind, rw.steps
	st.DropTags = rw.drop.Tags
	for _, id := range rw.drop.Drop {
		st.Drop = append(st.Drop, spooledIdentity{Time: id.Time, Tags: id.Tags})
	}
	if err = i.secondOfItsOwn(ctx, rw.measurement); err != nil {
		removeSpool(rw.spool)
		return Aside{}, untouched(err)
	}
	st.ClearSent = time.Now().UTC()
	if err = st.save(rw.spool); err != nil {
		removeSpool(rw.spool)
		return Aside{}, untouched(err)
	}
	aside, held, err := i.Clear(ctx, rw.measurement, at)
	switch {
	case errors.Is(err, ErrUntouched):
		// Nothing was set aside: the spool is of a table that is still
		// there, and the next run reads it again.
		removeSpool(rw.spool)
		return Aside{}, err
	case err != nil:
		return aside, fmt.Errorf("%w; the rows are in %s, which the next -migrate -yes writes back", err, rw.spool)
	}
	if !held {
		// The table went between the spool and the delete, by another
		// hand: the spool is all that is left of its rows, and goes back.
		aside = Aside{}
	}
	st.Aside = aside.Name
	if err = st.save(rw.spool); err != nil {
		return aside, fmt.Errorf("%w; the rows are in %s", err, rw.spool)
	}
	// The copy as Clear read it back, with when the server purges it.
	_, err = i.writeBack(ctx, rw.measurement, rw.spool, st)
	return aside, err
}

// secondOfItsOwn waits out the second when the table was set aside already in
// it. InfluxDB 3 names the copy of a table it deletes by the second of the
// delete, and a move and a prune of one small table in one -migrate -yes can
// fall in the same second: Clear finds the copy it made as the one name that
// was not listed before the delete, which a second delete in that second
// would not add.
func (i *influx) secondOfItsOwn(ctx context.Context, measurement string) error {
	names, err := i.tables(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if !slices.Contains(names, measurement+"-"+now.Format(stampLayout)) {
		return nil
	}
	wait := time.NewTimer(time.Until(now.Truncate(time.Second).Add(time.Second)))
	defer wait.Stop()
	select {
	case <-wait.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// asideSince records in the spool's state the copy the server made of the
// table since the delete was sent, when it lists one: what the rewrite
// reports as kept aside. A delete that never happened leaves none, and the
// spool is written back all the same, beside rows a later pass moves.
func (i *influx) asideSince(ctx context.Context, measurement, spool string, st *spoolState) error {
	if st.Aside != "" {
		return nil
	}
	names, err := i.tables(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if a, ok := asideOf(name, []string{measurement}); ok && !a.At.Before(st.ClearSent.Add(-time.Minute)) {
			st.Aside = a.Name
			return st.save(spool)
		}
	}
	return nil
}

// removeSpool deletes a spool and its state, which only ever happens before
// the table was asked to be set aside or once every row is back in it.
func removeSpool(spool string) {
	_ = os.Remove(spool)
	_ = os.Remove(spool + partialSuffix)
	_ = os.Remove(spoolStatePath(spool))
	_ = os.Remove(spoolStatePath(spool) + partialSuffix)
}

// spool reads the whole table and writes the lines the rewrite keeps of it to
// the spool. It counts the rows of each day of a month first, newest first,
// and then reads each day that holds any on its own, which keeps one answer
// to a day's rows rather than a month's: 130,376 jobs in production's last
// thirty days, some 74 MB of JSON, against a query pool that has refused a
// large read before. A day that answers fewer rows than it counted stops the
// rewrite before anything is touched.
func (i *influx) spool(ctx context.Context, rw rewrite) (*spoolState, error) {
	types, err := i.columnTypes(ctx, rw.measurement)
	if err != nil {
		return nil, err
	}
	table := quoteIdent(rw.measurement)
	oldest, found, err := i.oldest(ctx, table)
	if err != nil {
		return nil, err
	}
	st := &spoolState{Measurement: rw.measurement, Days: map[string]int64{}}
	if !found {
		return nil, fmt.Errorf("%s holds no row to spool", rw.measurement)
	}
	err = writeDurably(rw.spool, func(f io.Writer) error {
		gz := gzip.NewWriter(f)
		buf := bufio.NewWriter(gz)
		for _, win := range influxWindows(oldest, time.Now()) {
			days, countErr := i.dayCounts(ctx, table, win)
			if countErr != nil {
				return countErr
			}
			for _, day := range days {
				n, dayErr := i.spoolDay(ctx, buf, rw, table, types, day)
				if dayErr != nil {
					return dayErr
				}
				st.Rows += n
				st.Days[day.at.Format(time.DateOnly)] += n
			}
		}
		if flushErr := buf.Flush(); flushErr != nil {
			return flushErr
		}
		return gz.Close()
	})
	if err != nil {
		return nil, err
	}
	return st, nil
}

// spoolDay reads one day of a table, holds it to the rows the server counted
// in it, and writes the lines kept of it to the spool, saying how many.
func (i *influx) spoolDay(ctx context.Context, buf *bufio.Writer, rw rewrite, table string,
	types map[string]string, day spooledDay,
) (int64, error) {
	rows, err := i.window(ctx, table, types, timeWindow{from: day.at, to: day.at.Add(24 * time.Hour)}, "")
	if err != nil {
		return 0, err
	}
	if int64(len(rows)) < day.n {
		return 0, fmt.Errorf("%s counted %d rows on %s and answered %d", rw.measurement, day.n,
			day.at.Format(time.DateOnly), len(rows))
	}
	lines, err := rw.lines(types, rows)
	if err != nil {
		return 0, err
	}
	for _, line := range lines {
		if _, err = buf.WriteString(line + "\n"); err != nil {
			return 0, err
		}
	}
	return int64(len(lines)), nil
}

// spooledDay is a day of a table and how many rows the server counted in it.
type spooledDay struct {
	at time.Time
	n  int64
}

// dayCounts is every day of a window that holds a row, newest first, with
// the rows the server counts in it.
func (i *influx) dayCounts(ctx context.Context, table string, win timeWindow) ([]spooledDay, error) {
	var counted []struct {
		D string `json:"d"`
		N int64  `json:"n"`
	}
	q := fmt.Sprintf(`SELECT date_trunc('day', "time") AS d, count(*) AS n FROM %s WHERE %s GROUP BY 1`, table,
		win.where())
	if err := i.sql(ctx, q, &counted); err != nil {
		return nil, fmt.Errorf("counting the rows of %s: %w", table, err)
	}
	out := make([]spooledDay, 0, len(counted))
	for _, c := range counted {
		at, err := time.Parse(time.DateOnly, strings.SplitN(c.D, "T", 2)[0])
		if err != nil {
			return nil, fmt.Errorf("a day of %s counted as %q: %w", table, c.D, err)
		}
		out = append(out, spooledDay{at: at, n: c.N})
	}
	slices.SortFunc(out, func(a, b spooledDay) int { return b.at.Compare(a.at) })
	return out, nil
}

// spoolLines is a day's rows as the lines the spool keeps, one per identity.
// A row moved onto an instant a row of the table already holds, a run 2.10.0
// wrote at its own instant beside the row 2.9.0 left at its second, gives way
// to it: that row is the newer read, and the stores that move in place keep it
// too (PostgreSQL's ON CONFLICT DO NOTHING, Elasticsearch's create). Written
// in the order read, newest first, the moved row came last and overwrote it.
func spoolLines(spec MoveSpec, types map[string]string, rows []Row) ([]string, error) {
	type spooled struct {
		line  string
		key   uint64
		moved bool
	}
	all := make([]spooled, 0, len(rows))
	held := map[uint64]bool{}
	for _, r := range rows {
		moved, ok := moveRow(spec, r)
		p := influxPoint(spec.Measurement, types, moved)
		line := sink.LineProtocol(p)
		if line == "" {
			return nil, fmt.Errorf("a row of %s at %s has no field line protocol can carry", spec.Measurement,
				r.Time.Format(time.RFC3339Nano))
		}
		key := seriesHash(p)
		all = append(all, spooled{line: line, key: key, moved: ok})
		if !ok {
			held[key] = true
		}
	}
	out := make([]string, 0, len(all))
	written := map[uint64]bool{}
	for _, s := range all {
		if s.moved && held[s.key] || written[s.key] {
			continue
		}
		written[s.key] = true
		out = append(out, s.line)
	}
	return out, nil
}

// seriesHash is a point's identity, its measurement, tags and time, which is
// what InfluxDB keeps one row of. It is taken from the point and never cut out
// of its line: a tag value's space is escaped there, and cutting the line at
// its first space folded every billing row of one repository and day whose
// SKU began "Actions" into one, 2,430 rows of production on 2026-12-09.
func seriesHash(p sink.Point) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(sink.Identity(p)))
	return h.Sum64()
}

// columnTypes is each column of a table and its data type.
func (i *influx) columnTypes(ctx context.Context, measurement string) (map[string]string, error) {
	var cols []struct {
		Name string `json:"column_name"`
		Type string `json:"data_type"`
	}
	if err := i.sql(ctx, "SELECT column_name, data_type FROM information_schema.columns "+
		"WHERE table_schema = 'iox' AND table_name = "+sqlString(measurement), &cols); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(cols))
	for _, c := range cols {
		out[c.Name] = c.Type
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the catalog lists no column of %s", measurement)
	}
	return out, nil
}

// window is every row of a table in a window, newest first, and of those
// only the ones a further condition holds of when one is given.
func (i *influx) window(ctx context.Context, table string, types map[string]string, win timeWindow,
	and string,
) ([]Row, error) {
	where := win.where()
	if and != "" {
		where += " AND " + and
	}
	endpoint := strings.TrimSuffix(i.sink.URL, "/") + "/api/v3/query_sql?" + url.Values{
		"db": {i.sink.Bucket}, "format": {"json"},
		"q": {fmt.Sprintf(`SELECT * FROM %s WHERE %s ORDER BY "time" DESC`, table, where)},
	}.Encode()
	body, _, err := i.call(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw []map[string]any
	if err = dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("reading %s: %w", table, err)
	}
	out := make([]Row, 0, len(raw))
	for _, cols := range raw {
		stamp, _ := cols["time"].(string)
		at, parseErr := time.Parse("2006-01-02T15:04:05.999999999", stamp)
		if parseErr != nil {
			return nil, fmt.Errorf("a row of %s dated %q: %w", table, stamp, parseErr)
		}
		r := Row{Time: at.UTC(), Columns: map[string]any{}}
		for k, v := range cols {
			if k == "time" || v == nil {
				continue
			}
			typed, valueErr := influxValue(types[k], v)
			if valueErr != nil {
				return nil, fmt.Errorf("%s.%s: %w", table, k, valueErr)
			}
			r.Columns[k] = typed
		}
		out = append(out, r)
	}
	return out, nil
}

// influxValue is a value of the JSON InfluxDB 3 answers, typed as the column
// it came from is, so that it is written back as the same type.
func influxValue(typ string, v any) (any, error) {
	n, isNumber := v.(json.Number)
	switch {
	case strings.HasPrefix(typ, "Dictionary("), typ == "Utf8":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s holds a %T", typ, v)
		}
		return s, nil
	case typ == "Int64" && isNumber:
		return n.Int64()
	case typ == "Float64" && isNumber:
		return n.Float64()
	case typ == "Boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("%s holds a %T", typ, v)
		}
		return b, nil
	}
	return nil, fmt.Errorf("a column of type %s, which ghchronicle never writes", typ)
}

// influxPoint is a row as a point: the dictionary columns its tags, as the
// line protocol made them, the rest its fields.
func influxPoint(measurement string, types map[string]string, r Row) sink.Point {
	p := sink.Point{Measurement: measurement, Time: r.Time, Tags: map[string]string{}, Fields: map[string]any{}}
	for k, v := range r.Columns {
		if strings.HasPrefix(types[k], "Dictionary(") {
			p.Tags[k], _ = v.(string)
			continue
		}
		p.Fields[k] = v
	}
	return p
}

// replayBatch is how many lines one write sends.
const replayBatch = 5000

// writeBack writes the spool into the table, in the order it was written,
// newest first, and removes it once every day it holds is there.
func (i *influx) writeBack(ctx context.Context, measurement, spool string, st *spoolState) (Aside, error) {
	aside := Aside{
		Name: st.Aside, Measurement: measurement, At: st.ClearSent.Truncate(time.Second), ByServer: true,
	}
	f, err := os.Open(spool)
	if err != nil {
		return aside, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return aside, fmt.Errorf("%s: %w", spool, err)
	}
	lines := bufio.NewScanner(gz)
	lines.Buffer(make([]byte, 0, 1<<20), 16<<20)
	var batch bytes.Buffer
	n := 0
	flush := func() error {
		if n == 0 {
			return nil
		}
		writeErr := i.writeLines(ctx, batch.Bytes())
		batch.Reset()
		n = 0
		return writeErr
	}
	for lines.Scan() {
		batch.Write(lines.Bytes())
		batch.WriteByte('\n')
		n++
		if n >= replayBatch {
			if err = flush(); err != nil {
				return aside, fmt.Errorf("writing %s back: %w; run -migrate -yes again to resume", spool, err)
			}
		}
	}
	if err = lines.Err(); err != nil {
		return aside, fmt.Errorf("reading %s: %w", spool, err)
	}
	if err = flush(); err != nil {
		return aside, fmt.Errorf("writing %s back: %w; run -migrate -yes again to resume", spool, err)
	}
	// Closed before it is removed: Windows refuses to remove a file still
	// open, and the deferred Close then only meets one already closed.
	_ = f.Close()
	if err = i.checkDays(ctx, measurement, st.Days); err != nil {
		return aside, fmt.Errorf("%w; %s is kept", err, spool)
	}
	removeSpool(spool)
	return aside, nil
}

// writeLines sends line protocol where the sink sends it.
func (i *influx) writeLines(ctx context.Context, lines []byte) error {
	endpoint := strings.TrimSuffix(i.sink.URL, "/") + "/api/v2/write?" + url.Values{
		"org": {i.sink.Org}, "bucket": {i.sink.Bucket}, "precision": {"ns"},
	}.Encode()
	_, err := exchange(ctx, request{
		method: http.MethodPost, endpoint: endpoint, payload: lines,
		prepare: func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain; charset=utf-8")
			if i.sink.Token != "" {
				r.Header.Set("Authorization", "Bearer "+i.sink.Token)
			}
		},
	}, nil)
	return err
}

// checkDays holds the table to the spool: every day holds at least the rows
// the spool held that day. More is a sweep's own rows.
func (i *influx) checkDays(ctx context.Context, measurement string, days map[string]int64) error {
	if len(days) == 0 {
		return nil
	}
	keys := make([]string, 0, len(days))
	for d := range days {
		keys = append(keys, d)
	}
	slices.Sort(keys)
	first, _ := time.Parse(time.DateOnly, keys[0])
	last, _ := time.Parse(time.DateOnly, keys[len(keys)-1])
	held := map[string]int64{}
	for from := first; !from.After(last); from = from.Add(influxWindow) {
		var counted []struct {
			D string `json:"d"`
			N int64  `json:"n"`
		}
		q := fmt.Sprintf(`SELECT date_trunc('day', "time") AS d, count(*) AS n FROM %s WHERE "time" >= '%s' AND "time" < '%s' GROUP BY 1`,
			quoteIdent(measurement), from.Format(time.RFC3339), from.Add(influxWindow).Format(time.RFC3339))
		if err := i.sql(ctx, q, &counted); err != nil {
			return fmt.Errorf("counting what was written back: %w", err)
		}
		for _, c := range counted {
			held[strings.SplitN(c.D, "T", 2)[0]] += c.N
		}
	}
	for _, d := range keys {
		if held[d] < days[d] {
			return fmt.Errorf("%s holds %d rows on %s after the move, and the spool held %d", measurement, held[d], d, days[d])
		}
	}
	return nil
}
