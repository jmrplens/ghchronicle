package sink

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// recorder is a sink that remembers every batch it was given, and can be told
// to fail.
type recorder struct {
	name   string
	writes [][]Point
	fail   error
}

func (r *recorder) Name() string { return r.name }
func (r *recorder) Close() error { return nil }
func (r *recorder) Write(_ context.Context, points []Point) (int, error) {
	if r.fail != nil {
		return 0, r.fail
	}
	batch := make([]Point, len(points))
	copy(batch, points)
	r.writes = append(r.writes, batch)
	return len(points), nil
}

func point(measurement, repo string, value int, at time.Time) Point {
	return Point{
		Measurement: measurement,
		Tags:        map[string]string{"repo": repo},
		Fields:      map[string]any{"count": value},
		Time:        at,
	}
}

func TestUnchangedPointsAreWrittenOnceAndChangedOnesAgain(t *testing.T) {
	at := time.Date(2019, 4, 2, 0, 0, 0, 0, time.UTC)
	inner := &recorder{name: "influxdb"}
	s := OnlyChanged(inner, LoadLedger("", 0, 0))
	ctx := context.Background()

	batch := []Point{point("gh_star", "a", 1, at), point("gh_star", "b", 2, at)}
	if _, err := s.Write(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if len(inner.writes) != 1 || len(inner.writes[0]) != 2 {
		t.Fatalf("the same history was written twice: %v", inner.writes)
	}

	// A field that moved is a new observation, even at the same timestamp.
	moved := []Point{point("gh_star", "a", 1, at), point("gh_star", "b", 3, at)}
	if _, err := s.Write(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if len(inner.writes) != 2 || len(inner.writes[1]) != 1 {
		t.Fatalf("a changed point did not reach the sink: %v", inner.writes)
	}
	if inner.writes[1][0].Tags["repo"] != "b" {
		t.Fatalf("the wrong point was written: %v", inner.writes[1][0])
	}
}

func TestADifferentTimestampIsADifferentPoint(t *testing.T) {
	inner := &recorder{name: "influxdb"}
	s := OnlyChanged(inner, LoadLedger("", 0, 0))
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for i := range 3 {
		if _, err := s.Write(context.Background(), []Point{point("gh_traffic", "a", 7, day.AddDate(0, 0, i))}); err != nil {
			t.Fatal(err)
		}
	}
	if len(inner.writes) != 3 {
		t.Fatalf("three days should be three writes, got %d", len(inner.writes))
	}
}

func TestEachSinkGetsItsOwnAnswer(t *testing.T) {
	ledger := LoadLedger("", 0, 0)
	at := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	one := &recorder{name: "influxdb"}
	two := &recorder{name: "elasticsearch"}
	a, b := OnlyChanged(one, ledger), OnlyChanged(two, ledger)

	batch := []Point{point("gh_repo", "a", 1, at)}
	for _, s := range []Sink{a, b, a, b} {
		if _, err := s.Write(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
	}
	if len(one.writes) != 1 || len(two.writes) != 1 {
		t.Fatalf("a shared ledger starved a sink: influx %d, elasticsearch %d", len(one.writes), len(two.writes))
	}
}

func TestAFailedWriteIsNotRemembered(t *testing.T) {
	at := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	inner := &recorder{name: "influxdb", fail: errors.New("connection refused")}
	s := OnlyChanged(inner, LoadLedger("", 0, 0))
	batch := []Point{point("gh_repo", "a", 1, at)}

	if _, err := s.Write(context.Background(), batch); err == nil {
		t.Fatal("a failing sink reported success")
	}
	inner.fail = nil
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if len(inner.writes) != 1 {
		t.Fatal("the point lost to a failed write never arrived")
	}
}

func TestTheLedgerSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "written.bin")
	at := time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)
	batch := []Point{point("gh_star", "a", 1, at), point("gh_star", "b", 2, at)}

	first := LoadLedger(path, 0, 0)
	one := &recorder{name: "influxdb"}
	if _, err := OnlyChanged(one, first).Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the ledger was not written: %v", err)
	}

	second := LoadLedger(path, 0, 0)
	if second.Len() != 2 {
		t.Fatalf("read back %d points, wrote 2", second.Len())
	}
	two := &recorder{name: "influxdb"}
	if _, err := OnlyChanged(two, second).Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if len(two.writes) != 0 {
		t.Fatalf("a restart rewrote history: %v", two.writes)
	}
}

func TestAnUnreadableLedgerIsAFirstRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "written.bin")
	if err := os.WriteFile(path, []byte("not a ledger"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := LoadLedger(path, 0, 0).Len(); n != 0 {
		t.Fatalf("garbage was read as %d points", n)
	}
}

func TestSaveForgetsWhatNothingOffersAnyMore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "written.bin")
	l := LoadLedger(path, time.Hour, 0) // a one hour horizon, so a day is stale
	at := time.Date(2026, 5, 5, 0, 0, 0, 0, time.UTC)
	inner := &recorder{name: "influxdb"}
	if _, err := OnlyChanged(inner, l).Write(context.Background(), []Point{point("gh_star", "a", 1, at)}); err != nil {
		t.Fatal(err)
	}
	// Backdate the entry, which is what a collector that stopped producing it
	// looks like once a day has passed.
	l.mu.Lock()
	for id, e := range l.seen {
		l.seen[id] = entry{value: e.value, day: e.day - 2}
	}
	l.mu.Unlock()
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	if l.Len() != 0 {
		t.Fatalf("a stale entry survived the horizon: %d left", l.Len())
	}
}

func TestANilLedgerWritesEverything(t *testing.T) {
	inner := &recorder{name: "file"}
	s := OnlyChanged(inner, nil)
	at := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
	batch := []Point{point("gh_star", "a", 1, at)}
	for range 3 {
		if _, err := s.Write(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
	}
	if len(inner.writes) != 3 {
		t.Fatalf("a sink with no ledger dropped a write: %d", len(inner.writes))
	}
}

func TestAnEmptyTagIsNotPartOfIdentity(t *testing.T) {
	// The line protocol drops an empty tag, so two points that differ only
	// there are the same row in the store and must be the same to the ledger.
	at := time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC)
	a := point("gh_repo", "a", 1, at)
	b := point("gh_repo", "a", 1, at)
	b.Tags["branch"] = ""
	inner := &recorder{name: "influxdb"}
	s := OnlyChanged(inner, LoadLedger("", 0, 0))
	if _, err := s.Write(context.Background(), []Point{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(context.Background(), []Point{b}); err != nil {
		t.Fatal(err)
	}
	if len(inner.writes) != 1 {
		t.Fatalf("an empty tag made a second series: %v", inner.writes)
	}
}

func TestTheLedgerIsForThisProcessAlone(t *testing.T) {
	// The dump the File sink writes is meant to be read by something else, so
	// a mode an operator sets on it is kept. The ledger is the opposite case:
	// nothing else is meant to read it, so it is written closed and it stays
	// closed. Pinning both is what keeps the two from drifting into the same
	// answer by accident.
	//
	// The number is written out rather than compared against ledgerMode.
	// gosec used to check this value where it was passed to os.WriteFile and
	// no longer can, now that it arrives there as a constant, so a test that
	// agreed with whatever the constant said would leave nothing at all
	// between 0600 and 0644.
	//
	// storedPerm reads each number the way the platform stores it. On Windows
	// that is the read-only attribute alone, which is exactly what the chmod
	// below sets there, so the second half is the Windows case too: a
	// read-only ledger has to be replaced by the next save, not refuse it.
	path := filepath.Join(t.TempDir(), "written.bin")
	l := LoadLedger(path, 0, 0)
	at := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
	if _, err := OnlyChanged(&recorder{name: "influxdb"}, l).Write(
		context.Background(), []Point{point("gh_star", "a", 1, at)},
	); err != nil {
		t.Fatal(err)
	}
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := st.Mode().Perm(), storedPerm(0o600); got != want {
		t.Errorf("a saved ledger is mode %04o, want %04o", got, want)
	}

	// A mode set on the ledger by hand is not a grant to anybody, and the
	// next save puts it back.
	if err = os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err = l.Save(); err != nil {
		t.Fatalf("saving over a read-only ledger: %v", err)
	}
	if st, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if got, want := st.Mode().Perm(), storedPerm(0o600); got != want {
		t.Errorf("a resaved ledger is mode %04o, want %04o", got, want)
	}
}

// TestDayNumberCountsWholeDaysAndStaysInItsField divides by the length of a
// day, and clamps a clock before 1970 to day zero and one past the four-byte
// field to its largest value, rather than wrapping either.
func TestDayNumberCountsWholeDaysAndStaysInItsField(t *testing.T) {
	for _, tc := range []struct {
		at   time.Time
		want uint32
	}{
		{time.Unix(0, 0), 0},
		{time.Unix(3*86400+86399, 0), 3},
		{time.Date(2026, 9, 15, 23, 59, 59, 0, time.UTC), 20711},
		{time.Unix(-86400*10, 0), 0},
		{time.Unix(86400*(math.MaxUint32+10), 0), math.MaxUint32},
	} {
		if got := dayNumber(tc.at); got != tc.want {
			t.Errorf("dayNumber(%v) = %d, want %d", tc.at, got, tc.want)
		}
	}
}

// TestLoadLedgerFillsInOnlyWhatWasLeftOut gives a zero horizon and size their
// documented values and keeps the ones that were set.
func TestLoadLedgerFillsInOnlyWhatWasLeftOut(t *testing.T) {
	l := LoadLedger("", 0, 0)
	if l.horizon != 30*24*time.Hour || l.maxEntries != defaultMaxLen {
		t.Errorf("defaults = horizon %v, max %d, want thirty days and %d", l.horizon, l.maxEntries, defaultMaxLen)
	}
	l = LoadLedger("", time.Hour, 7)
	if l.horizon != time.Hour || l.maxEntries != 7 {
		t.Errorf("given = horizon %v, max %d, want 1h and 7 kept", l.horizon, l.maxEntries)
	}
}

// TestALedgerWithTheWrongHeaderIsAFirstRun reads nothing from a file that is
// long enough to hold records but does not start with the ledger's magic, nor
// from one too short to hold the magic at all.
func TestALedgerWithTheWrongHeaderIsAFirstRun(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string][]byte{
		"foreign": append([]byte("NOTLDG1\n"), make([]byte, 3*ledgerRecord)...),
		"short":   []byte("GHC"),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if n := LoadLedger(path, 0, 0).Len(); n != 0 {
			t.Errorf("%s: read %d points, want none", name, n)
		}
	}
}

// TestANilLedgerRemembersNothingAndSavesNothing lets a caller with no ledger
// call Reserve, commit and Save without branching.
func TestANilLedgerRemembersNothingAndSavesNothing(t *testing.T) {
	var l *Ledger
	batch := []Point{point("gh_star", "a", 1, time.Unix(1, 0))}
	keep, commit := l.Reserve("influxdb", batch)
	commit()
	if len(keep) != 1 {
		t.Errorf("Reserve on no ledger kept %d points, want all of them", len(keep))
	}
	if err := l.Save(); err != nil {
		t.Errorf("Save on no ledger = %v", err)
	}
	if err := LoadLedger("", 0, 0).Save(); err != nil {
		t.Errorf("Save on a ledger with no path = %v", err)
	}
}

// TestAnUnchangedPointStillOfferedIsNotPruned moves the day of an entry that is
// offered again with the same value, so an item the collectors still produce
// survives the horizon even though it is never written again.
func TestAnUnchangedPointStillOfferedIsNotPruned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "written.bin")
	l := LoadLedger(path, time.Hour, 0)
	inner := &recorder{name: "influxdb"}
	s := OnlyChanged(inner, l)
	batch := []Point{point("gh_star", "a", 1, time.Date(2026, 5, 5, 0, 0, 0, 0, time.UTC))}
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	for id, e := range l.seen {
		l.seen[id] = entry{value: e.value, day: e.day - 2}
	}
	l.mu.Unlock()
	if _, err := s.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	if l.Len() != 1 || len(inner.writes) != 1 {
		t.Errorf("ledger holds %d entries after %d writes, want the offered entry kept and written once", l.Len(), len(inner.writes))
	}
}

// TestSaveKeepsAnEntryOnTheCutoffDay prunes what is older than the horizon and
// nothing on its last day. The cutoff is read before and after the save, and
// the check is repeated if midnight fell in between.
func TestSaveKeepsAnEntryOnTheCutoffDay(t *testing.T) {
	const horizon = 48 * time.Hour
	for range 3 {
		l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), horizon, 0)
		cutoff := dayNumber(time.Now().Add(-horizon))
		l.seen[1] = entry{value: 1, day: cutoff}
		l.seen[2] = entry{value: 2, day: cutoff - 1}
		if err := l.Save(); err != nil {
			t.Fatal(err)
		}
		if dayNumber(time.Now().Add(-horizon)) != cutoff {
			continue
		}
		if _, kept := l.seen[1]; !kept || l.Len() != 1 {
			t.Errorf("ledger = %v, want only the entry on the cutoff day", l.seen)
		}
		return
	}
	t.Fatal("the day changed during every attempt")
}

// TestSaveTrimsTheLedgerToItsMostRecentEntries keeps the entries offered most
// recently once there are more than the limit, and none of the older ones.
func TestSaveTrimsTheLedgerToItsMostRecentEntries(t *testing.T) {
	l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 2)
	today := dayNumber(time.Now())
	for i := range uint32(4) {
		l.seen[uint64(i)] = entry{value: 1, day: today - 3 + i}
	}
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	_, second := l.seen[2]
	_, newest := l.seen[3]
	if l.Len() != 2 || !second || !newest {
		t.Errorf("ledger = %v, want the two most recent days kept", l.seen)
	}
}

// TestSaveCreatesTheDirectoryTheLedgerLivesIn makes a missing parent directory,
// and writes a bare file name into the working directory.
func TestSaveCreatesTheDirectoryTheLedgerLivesIn(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "state", "written.bin")
	if err := LoadLedger(nested, 0, 0).Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Errorf("no ledger in a directory that had to be made: %v", err)
	}
	t.Chdir(dir)
	if err := LoadLedger("written.bin", 0, 0).Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "written.bin")); err != nil {
		t.Errorf("no ledger in the working directory: %v", err)
	}
}

// TestSaveReportsWhereItCannotWrite fails when the directory is a file, and
// when the temporary name is taken by a directory.
func TestSaveReportsWhereItCannotWrite(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadLedger(filepath.Join(blocker, "written.bin"), 0, 0).Save(); err == nil {
		t.Error("Save succeeded under a path that is a file")
	}
	path := filepath.Join(dir, "written.bin")
	if err := os.Mkdir(path+".tmp", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := LoadLedger(path, 0, 0).Save(); err == nil {
		t.Error("Save succeeded with its temporary name taken by a directory")
	}
}

// TestTheLedgerSavesOnlyWhenSomethingChangedAndAWhileHasPassed writes the file
// from a commit only once the interval has gone by since the last save and the
// commit had something to record, so a sweep does not rewrite the whole file
// per family: five minutes for the first hour after a start, and an hour from
// then on.
func TestTheLedgerSavesOnlyWhenSomethingChangedAndAWhileHasPassed(t *testing.T) {
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	saved := func(l *Ledger) bool {
		_, err := os.Stat(l.path)
		return err == nil
	}

	for _, tc := range []struct {
		name                string
		sinceStart, sinceIt time.Duration
		want                bool
	}{
		{"a moment after it was loaded", 0, 0, false},
		{"four minutes into a start", 4 * time.Minute, 4 * time.Minute, false},
		{"six minutes into a start, which a process killed early keeps", 6 * time.Minute, 6 * time.Minute, true},
		{"again within the first hour", 50 * time.Minute, 6 * time.Minute, true},
		{"six minutes after a save, past the first hour", 2 * time.Hour, 6 * time.Minute, false},
		{"just under an hour after a save", 2 * time.Hour, 59 * time.Minute, false},
		{"an hour after a save", 2 * time.Hour, 61 * time.Minute, true},
	} {
		l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
		l.started = l.started.Add(-tc.sinceStart)
		l.saved = l.saved.Add(-tc.sinceIt)
		_, commit := l.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
		commit()
		if saved(l) != tc.want {
			t.Errorf("%s: saved = %v, want %v", tc.name, saved(l), tc.want)
		}
	}

	idle := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
	_, commit := idle.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	if err := idle.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(idle.path); err != nil {
		t.Fatal(err)
	}
	idle.saved = idle.saved.Add(-6 * time.Minute)
	keep, commit := idle.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	if len(keep) != 0 || saved(idle) {
		t.Errorf("a commit with nothing new kept %d points and saved %v, want neither", len(keep), saved(idle))
	}
}

// TestAValueThatChangedAndChangedBackIsSentAfterACrash. The file waits up to
// an hour for its next save, and one that still held the value before the
// last would hold the row back: a process killed after writing 2 over 3,
// offered 3 again, has to send it or the store keeps 2.
func TestAValueThatChangedAndChangedBackIsSentAfterACrash(t *testing.T) {
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "written.bin")
	offer := func(l *Ledger, value int) int {
		keep, commit := l.Reserve("influxdb", []Point{point("gh_star_day", "a", value, at), point("gh_star_day", "b", 1, at)})
		commit()
		return len(keep)
	}
	l := LoadLedger(path, 0, 0)
	l.started = l.started.Add(-5 * time.Hour)
	offer(l, 3)
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	whole, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := offer(l, 2); n != 1 {
		t.Fatalf("a changed value sent %d points, want 1", n)
	}
	// Killed here: nothing is saved or closed.
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if grown := after.Size() - whole.Size(); grown != ledgerRecord {
		t.Errorf("one changed value added %d bytes to the file, want one record of %d", grown, ledgerRecord)
	}
	killed := LoadLedger(path, 0, 0)
	if killed.Len() != 2 {
		t.Errorf("the file remembers %d points, want 2", killed.Len())
	}
	if n := offer(killed, 3); n != 1 {
		t.Errorf("the value it changed back to sent %d points, want 1, or the store keeps the other", n)
	}
	// The next whole save leaves one record a point again.
	if err = killed.Save(); err != nil {
		t.Fatal(err)
	}
	if after, err = os.Stat(path); err != nil || after.Size() != whole.Size() {
		t.Errorf("a whole save left %v bytes (%v), want %d", after.Size(), err, whole.Size())
	}
}

// TestAChangeIsNeverAddedToATornFile. A record added after half of one would
// be read from the wrong byte, and so would every record after it.
func TestAChangeIsNeverAddedToATornFile(t *testing.T) {
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
	l.started = l.started.Add(-5 * time.Hour)
	offer := func(value int) {
		_, commit := l.Reserve("influxdb", []Point{point("gh_star_day", "a", value, at)})
		commit()
	}
	offer(3)
	if err := l.Save(); err != nil {
		t.Fatal(err)
	}
	torn := int64(len(ledgerMagic) + ledgerRecord - 3)
	if err := os.Truncate(l.path, torn); err != nil {
		t.Fatal(err)
	}
	offer(2)
	if st, err := os.Stat(l.path); err != nil || st.Size() != torn {
		t.Errorf("the torn file of %d bytes is now %v (%v), want it left alone", torn, st, err)
	}
	// And written whole after the short wait, not the long one.
	l.saved = l.saved.Add(-6 * time.Minute)
	offer(4)
	killed := LoadLedger(l.path, 0, 0)
	if keep, _ := killed.Reserve("influxdb", []Point{point("gh_star_day", "a", 4, at)}); len(keep) != 0 {
		t.Error("the file was not written whole six minutes after it could not be added to")
	}
}

// TestASaveThatFailedIsTriedAgainSoon, since an hour more without the file is
// what the hour between two saves was never meant to cost.
func TestASaveThatFailedIsTriedAgainSoon(t *testing.T) {
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
	l.started = l.started.Add(-5 * time.Hour)
	l.saved = l.saved.Add(-2 * time.Hour)
	if err := os.Mkdir(l.path+".tmp", 0o750); err != nil {
		t.Fatal(err)
	}
	_, commit := l.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	if err := os.Remove(l.path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	// Nothing new to record: what is unsaved is what the failed save held.
	_, commit = l.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	if _, err := os.Stat(l.path); err == nil {
		t.Error("a failed save was tried again at once, which on a full disk is every batch")
	}
	l.saved = l.saved.Add(-6 * time.Minute)
	commit()
	if _, err := os.Stat(l.path); err != nil {
		t.Errorf("a failed save was not tried again six minutes later: %v", err)
	}
}

// TestWhatABatchLeftUnsavedIsSavedWithNoOtherBatch. The batch that finds the
// wait over saves what came before it, and the rest of its sweep had to wait
// for another: six hours, when every family is six hours apart.
func TestWhatABatchLeftUnsavedIsSavedWithNoOtherBatch(t *testing.T) {
	at := time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC)
	l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
	l.started = l.started.Add(-5 * time.Hour)
	l.saved = l.saved.Add(50*time.Millisecond - ledgerSaveEvery)
	_, commit := l.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(l.path); err == nil {
			// Taken so that the save is over before its directory goes.
			l.file.Lock()
			defer l.file.Unlock()
			return
		}
	}
	t.Error("nothing was saved once the wait was over, with no other batch to do it")
}

// TestAFieldTheLineProtocolDropsIsNotAChange hashes the value the way the line
// protocol writes it, so a nil field added to a point does not make it new.
func TestAFieldTheLineProtocolDropsIsNotAChange(t *testing.T) {
	at := time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC)
	a := point("gh_repo", "a", 1, at)
	b := point("gh_repo", "a", 1, at)
	b.Fields["note"] = nil
	inner := &recorder{name: "influxdb"}
	s := OnlyChanged(inner, LoadLedger("", 0, 0))
	for _, p := range []Point{a, b} {
		if _, err := s.Write(context.Background(), []Point{p}); err != nil {
			t.Fatal(err)
		}
	}
	if len(inner.writes) != 1 {
		t.Errorf("a nil field made the point new: %v", inner.writes)
	}
}

// TestUnchangedCountsThePointsItSpared reports nothing spared for a batch that
// was all new, and every point of a batch offered again.
func TestUnchangedCountsThePointsItSpared(t *testing.T) {
	at := time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC)
	u := &Unchanged{inner: &recorder{name: "influxdb"}, ledger: LoadLedger("", 0, 0)}
	if u.Name() != "influxdb" {
		t.Errorf("Name = %q, want the wrapped sink's", u.Name())
	}
	batch := []Point{point("gh_star", "a", 1, at), point("gh_star", "b", 1, at)}
	if _, err := u.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if n := u.Dropped(); n != 0 {
		t.Errorf("Dropped = %d after a new batch, want 0", n)
	}
	if _, err := u.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if n := u.Dropped(); n != 2 {
		t.Errorf("Dropped = %d after the same batch again, want 2", n)
	}
	if err := u.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestAPartlyRefusedWriteIsRemembered commits a batch the store answered with
// a RejectedError or a DroppedError, which both mean every writable point was
// written, so the refused line is not offered again on every sweep.
func TestAPartlyRefusedWriteIsRemembered(t *testing.T) {
	at := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	for _, partial := range []error{&RejectedError{N: 1}, &DroppedError{N: 1, Older: time.Hour}} {
		inner := &recorder{name: "influxdb", fail: partial}
		s := OnlyChanged(inner, LoadLedger("", 0, 0))
		batch := []Point{point("gh_repo", "a", 1, at)}
		if _, err := s.Write(context.Background(), batch); !errors.Is(err, partial) {
			t.Fatalf("Write = %v, want %v passed on", err, partial)
		}
		inner.fail = nil
		if _, err := s.Write(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
		if len(inner.writes) != 0 {
			t.Errorf("after %T the same batch was written again: %v", partial, inner.writes)
		}
	}
}

// TestASaltForgetsOneMeasurementInOneSink: after a migration sets a table
// aside, the ledger must let every row of that measurement through to that
// store again, and nothing else: every other measurement there, and the same
// measurement in every other store, is still held back as written.
func TestASaltForgetsOneMeasurementInOneSink(t *testing.T) {
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ledger := LoadLedger("", 0, 0)
	comment, repo := point("gh_discussion_comment", "a", 1, at), point("gh_repo", "a", 1, at)
	for _, sink := range []string{"influxdb", "postgres"} {
		_, commit := ledger.Reserve(sink, []Point{comment, repo})
		commit()
	}
	ledger.Salt("influxdb", "gh_discussion_comment", "2.6.1/gh_discussion_comment/is_answer")
	if keep, _ := ledger.Reserve("influxdb", []Point{comment, repo}); len(keep) != 1 || keep[0].Measurement != "gh_discussion_comment" {
		t.Errorf("influxdb offered %v after the salt, want the comment alone", keep)
	}
	if keep, _ := ledger.Reserve("postgres", []Point{comment, repo}); len(keep) != 0 {
		t.Errorf("postgres, which was not migrated, offered %v", keep)
	}
	// Once written under the salt, it is remembered under it.
	_, commit := ledger.Reserve("influxdb", []Point{comment})
	commit()
	if keep, _ := ledger.Reserve("influxdb", []Point{comment}); len(keep) != 0 {
		t.Errorf("a salted point written once was offered again: %v", keep)
	}
	ledger.Salt("influxdb", "gh_discussion_comment", "")
	if keep, _ := ledger.Reserve("influxdb", []Point{comment}); len(keep) != 0 {
		t.Errorf("an empty salt is the identity the point had before, which was written: %v", keep)
	}
}

// TestAnUnsaltedIdentityIsWhatItWasBefore, to the bit: the ledger file of
// every running service is keyed by these numbers, and an identity that
// moved would have every store rewrite everything once.
func TestAnUnsaltedIdentityIsWhatItWasBefore(t *testing.T) {
	p := Point{
		Measurement: "gh_discussion_comment", Tags: map[string]string{"comment": "1", "user": "octocat", "empty": ""},
		Fields: map[string]any{"answers": 1, "is_answer": true}, Time: time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
	}
	// What 2.6.2 before the salt computed for this point, measured.
	const was, value = uint64(0x446b3ca8ce7af8df), uint64(0x5babc7eb0a18b35b)
	if id, v := digest("influxdb", p, ""); id != was || v != value {
		t.Errorf("digest = %#x %#x, want %#x %#x", id, v, was, value)
	}
	if id, _ := digest("influxdb", p, "x"); id == was {
		t.Error("a salt left the identity as it was")
	}
}

// TestARowOfTheSweepsOwnInstantIsForgottenByTheNextSweep: no later sweep can
// offer it again, so it is kept only while its own sweep might. A row with a
// date of its own stays, and so does the memory of a sink told of no sweep.
func TestARowOfTheSweepsOwnInstantIsForgottenByTheNextSweep(t *testing.T) {
	t.Parallel()
	l := LoadLedger(filepath.Join(t.TempDir(), "written.bin"), 0, 0)
	first := time.Date(2026, 12, 2, 10, 0, 0, 123, time.UTC)
	offer := func(at time.Time) int {
		keep, commit := l.Reserve("influxdb", []Point{{
			Measurement: "gh_repo", Tags: map[string]string{"repo": "r"}, Fields: map[string]any{"stars": 1}, Time: at,
		}})
		commit()
		return len(keep)
	}
	dated := first.Add(-time.Hour)
	l.BeginSweep(first)
	if offer(first) != 1 || offer(first) != 0 {
		t.Error("within its sweep the row is new once and unchanged after")
	}
	offer(dated)
	if l.Len() != 2 {
		t.Fatalf("%d entries, want the sweep's row and the dated one", l.Len())
	}
	l.BeginSweep(first.Add(time.Minute))
	if l.Len() != 1 {
		t.Errorf("%d entries after the next sweep began, want the dated row alone", l.Len())
	}
	if offer(dated) != 0 {
		t.Error("the dated row was forgotten with the sweep's")
	}
	var none *Ledger
	none.BeginSweep(first)
}

// TestTheFileKeepsNoRowOfTheSweepsOwnInstant: a -once saves the ledger at
// every exit, and the next process dates its sweep by another instant, so a
// row stamped with this sweep's own would never be offered again and would
// sit in the file for the whole horizon. The process that wrote it still
// answers for it until its next sweep begins.
func TestTheFileKeepsNoRowOfTheSweepsOwnInstant(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "written.bin")
	l := LoadLedger(path, 0, 0)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	l.BeginSweep(now)
	batch := []Point{point("gh_repo", "r", 1, now), point("gh_star_day", "r", 2, now.Truncate(24*time.Hour))}
	rec := &recorder{name: "influxdb"}
	u := OnlyChanged(rec, l)
	if _, err := u.Write(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if l.Len() != 2 {
		t.Errorf("%d entries in memory, want both until the next sweep begins", l.Len())
	}
	if again, _ := l.Reserve("influxdb", batch[:1]); len(again) != 0 {
		t.Error("the process forgot its own sweep's row before the sweep ended")
	}
	next := LoadLedger(path, 0, 0)
	if next.Len() != 1 {
		t.Fatalf("the file holds %d entries, want the dated row alone", next.Len())
	}
	if keep, _ := next.Reserve("influxdb", batch[1:]); len(keep) != 0 {
		t.Error("the dated row was left out of the file with the sweep's")
	}
}

// TestFlushSavesOnlyWhatWasRecorded: every sink behind the ledger closes it,
// and a -once closes them all on its way out, so a ledger that recorded
// nothing since its last save is not written again, and one that did is.
func TestFlushSavesOnlyWhatWasRecorded(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "written.bin")
	l := LoadLedger(path, 0, 0)
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a ledger that recorded nothing was written: %v", err)
	}
	at := time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)
	_, commit := l.Reserve("influxdb", []Point{point("gh_star", "a", 1, at)})
	commit()
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("a ledger that recorded a row was not written: %v", err)
	}
	if err = os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	if err = l.Flush(); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.Stat(path); !again.ModTime().Equal(at) || again.Size() != st.Size() {
		t.Error("a second flush with nothing new wrote the file again")
	}
	var none *Ledger
	if err = none.Flush(); err != nil {
		t.Errorf("a nil ledger's flush: %v", err)
	}
}

// TestAStoreSaltForgetsEverythingOfOneSink: a sink pointed at another store
// keeps its name, and the new store has been sent nothing, so every point the
// ledger remembers of that sink goes out again, while the other sinks, and a
// measurement salted by a migration as well, keep what they remember.
func TestAStoreSaltForgetsEverythingOfOneSink(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ledger := LoadLedger("", 0, 0)
	day, repo := point("gh_contribution_day", "a", 1, at), point("gh_repo", "a", 1, at)
	for _, sink := range []string{"influxdb", "postgres"} {
		_, commit := ledger.Reserve(sink, []Point{day, repo})
		commit()
	}
	ledger.SaltStore("influxdb", "url=http://b:8181 bucket=github")
	if keep, _ := ledger.Reserve("influxdb", []Point{day, repo}); len(keep) != 2 {
		t.Errorf("influxdb, pointed elsewhere, offered %d of 2 rows", len(keep))
	}
	if keep, _ := ledger.Reserve("postgres", []Point{day, repo}); len(keep) != 0 {
		t.Errorf("postgres, which was not pointed elsewhere, offered %v", keep)
	}
	_, commit := ledger.Reserve("influxdb", []Point{day, repo})
	commit()
	if keep, _ := ledger.Reserve("influxdb", []Point{day, repo}); len(keep) != 0 {
		t.Errorf("a row written to the new store was offered again: %v", keep)
	}
	// A migration's salt still forgets its measurement in the new store.
	ledger.Salt("influxdb", "gh_repo", "2.6.1/gh_repo/x")
	if keep, _ := ledger.Reserve("influxdb", []Point{day, repo}); len(keep) != 1 || keep[0].Measurement != "gh_repo" {
		t.Errorf("influxdb offered %v after a migration's salt, want gh_repo alone", keep)
	}
	ledger.Salt("influxdb", "gh_repo", "")
	// And an empty store salt is the identity the points had before it.
	ledger.SaltStore("influxdb", "")
	if keep, _ := ledger.Reserve("influxdb", []Point{day, repo}); len(keep) != 0 {
		t.Errorf("an empty store salt is the identity written first, which was written: %v", keep)
	}
	var none *Ledger
	none.SaltStore("influxdb", "x")
}

// TestAWriteThroughLedgerHoldsNothingBackAndRecordsWhatItKnew: a backfill
// writes every row it walks, and where it writes over a value the ledger
// remembers, the ledger follows it, so a later run that offers the value the
// ledger held before is not held back from a store that holds the backfill's.
// A row the ledger never held is not added: the next run writes it anyway.
func TestAWriteThroughLedgerHoldsNothingBackAndRecordsWhatItKnew(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "written.bin")
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	ledger := LoadLedger(path, 0, 0)
	_, commit := ledger.Reserve("influxdb", []Point{point("gh_star_day", "a", 3, at)})
	commit()
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}

	backfill := LoadLedger(path, 0, 0)
	backfill.WriteThrough()
	if !backfill.WritesThrough() {
		t.Fatal("WritesThrough says no")
	}
	offered := []Point{point("gh_star_day", "a", 4, at), point("gh_star_day", "b", 1, at), point("gh_repo", "a", 1, at)}
	keep, commit := backfill.Reserve("influxdb", offered)
	if len(keep) != len(offered) {
		t.Fatalf("a write-through ledger held back %d of %d rows", len(offered)-len(keep), len(offered))
	}
	commit()
	again, commit := backfill.Reserve("influxdb", offered)
	if len(again) != len(offered) {
		t.Errorf("offered again, a write-through ledger held back %d rows", len(offered)-len(again))
	}
	commit()
	if err := backfill.Flush(); err != nil {
		t.Fatal(err)
	}

	next := LoadLedger(path, 0, 0)
	if next.Len() != 1 {
		t.Errorf("the file holds %d entries after the backfill, want the one it held", next.Len())
	}
	if back, _ := next.Reserve("influxdb", []Point{point("gh_star_day", "a", 3, at)}); len(back) != 1 {
		t.Error("the value the backfill wrote over was held back from the next run")
	}
	if sent, _ := next.Reserve("influxdb", []Point{point("gh_star_day", "a", 4, at)}); len(sent) != 0 {
		t.Error("the value the backfill wrote was not recorded")
	}
	var none *Ledger
	none.WriteThrough()
	if none.WritesThrough() {
		t.Error("a nil ledger writes through")
	}
}
