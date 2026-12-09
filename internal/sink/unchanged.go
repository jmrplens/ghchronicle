package sink

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

// Ledger remembers the last value written for every point, so a sweep can
// offer the same history again and only what changed goes out.
//
// Rewriting a point that already exists is not a duplicate: a store that keys
// a row by measurement, tag set and timestamp overwrites it, which is what
// makes re-collection converge instead of accumulating and lets a sweep
// rewrite GitHub's fourteen-day traffic window in full.
//
// It is not free either. InfluxDB 3 Core never compacts, and every snapshot
// that rewrites a partition, a ten-minute window of time, leaves one more
// Parquet file in it, whether the rows changed or not: measured on 3.12.3 on
// 2026-12-09, three writes in one snapshot left one file, and an identical
// rewrite of every row added a file to every partition as a changed one did.
// So a sweep that offers a year of dated history every hour leaves a file per
// day per sweep. Measured on the account this was developed against:
// gh_notification held 27,131 rows in 17,270 files, and a query over fourteen
// days was refused outright with "Query would scan 10000 Parquet files,
// exceeding the file limit". The rows were right; the number of files they
// arrived in was not.
//
// Aggregating harder in the query does not help, because the limit counts the
// files the planner has to open, before any aggregation happens. The fix has
// to be at the write: a point whose fields have not moved since the last time
// it was written carries no new information, so it is not written.
//
// The ledger keys on measurement, tags, timestamp and sink name, and stores a
// hash of the fields. A changed field is a different hash, so it goes out. Two
// sinks each get their own answer, because one of them may have been down.
//
// The service and every -once keep it, a -once in the file it saves on its way
// out, since a -once on a schedule offers the same history at every run. Up to
// 2.10.0 it kept none, and on Core an hourly -once added about 366 files a run
// to gh_contribution_day alone, the trailing year the account family offers
// each pass, which passes 40,000 files in about four and a half days. One
// process at a time keeps a file: see the command's holdLedger.
type Ledger struct {
	mu   sync.Mutex
	seen map[uint64]entry
	// salts is, per sink and measurement, what Salt mixed into the identity
	// of that measurement's points in that sink.
	salts map[string]map[string]string
	// stores is, per sink, what SaltStore mixed into the identity of every
	// point in that sink.
	stores map[string]string
	// through is a ledger that holds nothing back: see WriteThrough.
	through bool

	// sweep is the instant the sweep in hand dates its current state by, and
	// passing the identities recorded at exactly that instant: see BeginSweep.
	sweep   time.Time
	passing []uint64

	path       string
	horizon    time.Duration
	maxEntries int
	started    time.Time
	saved      time.Time
	dirty      bool
	// failed is set while the file lags because writing it did not work.
	failed bool
	// timer saves what a batch recorded once its wait is over.
	timer *time.Timer

	// file is held by whatever writes to path, and taken before mu: a record
	// added while a whole save is being renamed into place would go to the
	// file that save replaces.
	file sync.Mutex
}

// entry is the last value seen for one point identity, and the day it was last
// offered. The day is what lets the file be pruned: an item the collectors
// have stopped producing stops being remembered.
type entry struct {
	value uint64
	// day counts whole days since the Unix epoch. It is the same unsigned
	// four bytes the file holds, so the record round trips without a
	// conversion in either direction.
	day uint32
}

// change is one point's new entry, as Reserve hands it to its commit.
type change struct {
	id uint64
	e  entry
}

const (
	ledgerMagic   = "GHCLDG1\n"
	ledgerRecord  = 20 // 8 id + 8 value + 4 day
	defaultMaxLen = 4_000_000
)

// ledgerMode is stricter than the mode the dump beside it ends up with, and
// deliberately so.
//
// The dump is an interface: it exists so a shipper running as its own user can
// read it, so the mode there is the operator's to widen and the File sink
// carries whatever they set across restarts and rotations. The ledger is not
// an interface. Nothing but this process reads it, its records are opaque
// hashes rather than content, and it is still a fingerprint of one account's
// activity. So there is no grant to preserve here and no reason to leave room
// for one: every save writes a fresh temporary file at this mode and renames
// it into place, which means a chmod on the ledger does not survive, because
// it was a mistake rather than a decision.
//
// Windows keeps less of this than the constant says. Its file modes carry the
// owner's write bit alone, as the read-only attribute, and who may read the
// file is decided by the ACL it inherits from its directory. So there the
// ledger is created writable and readable by whoever the directory lets in,
// and the chmod that does not survive is the one bit a chmod can set there: a
// read-only attribute set by hand is cleared by the next save.
const ledgerMode os.FileMode = 0o600

// dayNumber is the whole days between the Unix epoch and t.
//
// Four bytes, unsigned, because that is the width of the field in the file, and
// every clock this can read lands five orders of magnitude inside the range. A
// clock set before 1970 yields day zero rather than a value that wraps into the
// far future, where the entry would outlive every horizon and never be pruned.
func dayNumber(t time.Time) uint32 {
	const secondsPerDay = 86400
	days := t.Unix() / secondsPerDay
	if days < 0 {
		return 0
	}
	if days > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(days)
}

// LoadLedger reads the ledger at path, or returns an empty one when it is
// missing or unreadable. A ledger that cannot be read is a first run, not an
// error: the worst it costs is one sweep's worth of rewriting.
//
// horizon is how long an entry survives after the collectors stop offering it.
// Zero means thirty days. maxEntries bounds the entry count; zero means four
// million, which is about eighty megabytes of file and far more points than an
// account produces.
func LoadLedger(path string, horizon time.Duration, maxEntries int) *Ledger {
	if horizon <= 0 {
		horizon = 30 * 24 * time.Hour
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxLen
	}
	now := time.Now()
	l := &Ledger{
		seen: map[uint64]entry{}, path: path, horizon: horizon, maxEntries: maxEntries,
		started: now, saved: now,
	}
	if path == "" {
		return l
	}
	f, err := os.Open(path)
	if err != nil {
		return l
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 1<<16)
	head := make([]byte, len(ledgerMagic))
	if _, err = io.ReadFull(r, head); err != nil || string(head) != ledgerMagic {
		return l
	}
	buf := make([]byte, ledgerRecord)
	for {
		if _, err = io.ReadFull(r, buf); err != nil {
			break // a truncated tail costs one rewrite, so it is not worth an error
		}
		l.seen[binary.LittleEndian.Uint64(buf[0:8])] = entry{
			value: binary.LittleEndian.Uint64(buf[8:16]),
			day:   binary.LittleEndian.Uint32(buf[16:20]),
		}
	}
	return l
}

// Len reports how many points the ledger remembers.
func (l *Ledger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// Salt makes the ledger forget one measurement in one sink, and that one
// alone: every point of it there gets a new identity, which the ledger has
// never seen, so every one is written again, while every other measurement,
// and the same measurement in every other sink, keeps the identity it had.
//
// A migration sets the table aside and reads its history again, and a ledger
// that remembered what the old table held would hold the new one back from
// the store: the rows written since the release that changed the shape are
// the ones it remembers, and the same ones the refill offers. Entries cannot
// be taken out by measurement, since an identity is a hash the measurement
// cannot be read back out of, and a new file format would make every store
// rewrite everything once, which on InfluxDB 3 Core is the file count the
// ledger exists to avoid. So the migration's name is mixed into the identity
// instead, the forgotten entries age out with the horizon, and nothing else
// is written twice.
//
// The salt is the same for as long as the migration is recorded as applied
// there, which is every start after it: an empty salt changes nothing.
func (l *Ledger) Salt(sink, measurement, salt string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.salts == nil {
		l.salts = map[string]map[string]string{}
	}
	if l.salts[sink] == nil {
		l.salts[sink] = map[string]string{}
	}
	if salt == "" {
		delete(l.salts[sink], measurement)
		return
	}
	l.salts[sink][measurement] = salt
}

// SaltStore makes the ledger forget everything it remembers of one sink, and
// of that sink alone, the way Salt does for one measurement: every point
// there gets an identity the ledger has never seen.
//
// A sink pointed at another store, another InfluxDB, bucket or database, is
// keyed by the same name, so without it every row the old store took would be
// held back from the new one, which has been sent none of them. The command
// gives it the salt the state file's record of the store keeps from the start
// that saw the sink point elsewhere; an empty salt, every store never pointed
// elsewhere since 2.11.0, changes nothing, so the identities a ledger already
// holds are kept.
func (l *Ledger) SaltStore(sink, salt string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stores == nil {
		l.stores = map[string]string{}
	}
	if salt == "" {
		delete(l.stores, sink)
		return
	}
	l.stores[sink] = salt
}

// WriteThrough makes the ledger hold nothing back: every point offered goes
// out, and a point the ledger already remembers is recorded at the value it
// went out with, while one it does not is left out.
//
// It is what a backfill keeps, which writes everything it walks because that
// is how a store missing rows is filled. Holding the ledger without recording
// would leave it remembering a value the backfill wrote over, and a later run
// offering that value again, a star day unstarred and starred again, would
// hold it back from a store that holds the backfill's. Recording what the
// ledger never held would fill it with years of rows no sweep offers, under
// the same cap the service's rows live in, for nothing: a row it does not
// hold is written by the next run anyway.
func (l *Ledger) WriteThrough() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.through = true
}

// WritesThrough says whether WriteThrough was called.
func (l *Ledger) WritesThrough() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.through
}

// BeginSweep tells the ledger the instant a sweep dates its current state by,
// and forgets what it recorded at the instant of the sweep before.
//
// A row stamped with the sweep's own clock has an identity no later sweep can
// offer, so remembering it for the horizon spares no write and costs its place
// in memory, in the file and under the entry cap. They were half of it:
// measured on 2026-12-02, 3.38 million entries of a cap of four million, a
// file of 67 MB, and about 55,000 of the 110,000 rows a day were such rows.
// Until the next sweep they are kept, so a family that offers one twice is
// still answered.
//
// Safe on a nil ledger, which is a run that keeps none.
func (l *Ledger) BeginSweep(now time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range l.passing {
		delete(l.seen, id)
	}
	l.dirty = l.dirty || len(l.passing) > 0
	l.passing = l.passing[:0]
	l.sweep = now
}

// Reserve splits points into the ones that carry something new and a commit
// function that records them.
//
// The two are separate because a write can fail. Recording before the store
// has accepted the batch would drop those points from the next sweep too, and
// the observation would be lost until its values changed again.
func (l *Ledger) Reserve(sink string, points []Point) (keep []Point, commit func()) {
	if l == nil {
		return points, func() {
			// Nothing was remembered, so there is nothing to record. The
			// commit exists so a caller with no ledger need not branch.
		}
	}
	day := dayNumber(time.Now())
	changes := make([]change, 0, len(points))
	var moved []change
	var passing []uint64

	l.mu.Lock()
	salts, store := l.salts[sink], l.stores[sink]
	for _, p := range points {
		id, value := digest(sink, p, storeSalt(store, salts[p.Measurement]))
		prev, ok := l.seen[id]
		if l.through {
			keep = append(keep, p)
			if ok && prev.value != value {
				moved = append(moved, change{id, entry{value, day}})
				changes = append(changes, change{id, entry{value, day}})
			}
			continue
		}
		if ok && prev.value == value {
			if prev.day != day {
				// Still being offered, so keep it from being pruned. This is
				// not a change to write, only a change to remember.
				changes = append(changes, change{id, entry{value, day}})
			}
			continue
		}
		keep = append(keep, p)
		changes = append(changes, change{id, entry{value, day}})
		switch {
		case !l.sweep.IsZero() && p.Time.Equal(l.sweep):
			passing = append(passing, id)
		case ok:
			moved = append(moved, change{id, entry{value, day}})
		}
	}
	l.mu.Unlock()

	return keep, func() {
		l.mu.Lock()
		for _, c := range changes {
			l.seen[c.id] = c.e
		}
		l.passing = append(l.passing, passing...)
		l.dirty = len(changes) > 0 || l.dirty
		l.mu.Unlock()
		l.add(moved)
		l.maybeSave()
	}
}

// How long the ledger waits between two saves while running: ledgerSaveEarly
// for the first ledgerSettles after a start, and ledgerSaveEvery from then on.
//
// Every save is the whole file, so the interval is what the file costs the
// disk. Measured on 2026-12-02 in production: at five minutes throughout, 67
// MB written about 120 times a day, 8.1 GB of the 8.4 GB a day the process
// wrote, to keep about 2 MB of new records.
//
// What a longer wait costs is a crash: a process killed outright, which a stop
// is not, offers again the rows it wrote first since the last save, and a
// store that keys a row by its identity takes them as the same rows. That is
// all it costs because a row already known whose value changed does not wait;
// see add. The first hour keeps the short wait because the first sweep after a
// start is the one with the most to remember, and because a process that never
// lives an hour, one killed by the out-of-memory killer and started again,
// would otherwise save nothing at all and offer everything at each start.
const (
	ledgerSaveEarly = 5 * time.Minute
	ledgerSaveEvery = time.Hour
	ledgerSettles   = time.Hour
)

// maybeSave writes the ledger if anything changed and its wait is over, and
// leaves it to a timer otherwise. The file is only there to survive a restart,
// so what it lags behind by costs those rewrites once more. Close saves it
// whatever the wait says, and after a write that failed the wait is the short
// one again.
//
// A timer, because the next batch may be as far off as the next family due:
// the first batch of a sweep would save the file and the rest of the sweep
// would wait for the next one, which is six hours under every.default: 6h.
func (l *Ledger) maybeSave() {
	if l.saveOrWait() && l.Save() != nil {
		l.saveOrWait()
	}
}

// saveOrWait reports whether a save is due now, and sets the timer for one
// that is due later.
func (l *Ledger) saveOrWait() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" || !l.dirty {
		return false
	}
	wait := ledgerSaveEvery
	if l.failed || time.Since(l.started) < ledgerSettles {
		wait = ledgerSaveEarly
	}
	left := wait - time.Since(l.saved)
	if left <= 0 {
		return true
	}
	if l.timer == nil {
		l.timer = time.AfterFunc(left, l.maybeSave)
	} else {
		l.timer.Reset(left)
	}
	return false
}

// add puts rows already known, whose value changed, at the end of the file
// without waiting for the next whole save. The loader lets a later record of a
// point win, so the format is the same.
//
// A file that lags is safe for a row it does not hold, which is only sent
// again. One it holds at the value before the last is the other way around: a
// process killed after writing 2 over 3, and offered 3 again, would read that
// 3 was sent already, hold it back, and leave the store with 2 until the value
// moved again, which for a row of a past day is never.
//
// A file that is not there holds nothing, and one that ends in part of a
// record would make every record after it read from the wrong byte. That one,
// like one that cannot be written, is left to the next whole save.
func (l *Ledger) add(moved []change) {
	if l.path == "" || len(moved) == 0 {
		return
	}
	l.file.Lock()
	err := appendRecords(l.path, moved)
	l.file.Unlock()
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return
	}
	l.mu.Lock()
	l.failed = true
	l.mu.Unlock()
}

// appendRecords adds records to the ledger at path.
func appendRecords(path string, records []change) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, ledgerMode)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err == nil && (st.Size()-int64(len(ledgerMagic)))%ledgerRecord != 0 {
		err = errTornLedger
	}
	if err == nil {
		out := make([]byte, 0, len(records)*ledgerRecord)
		for _, c := range records {
			out = appendRecord(out, c.id, c.e)
		}
		_, err = f.Write(out)
	}
	return errors.Join(err, f.Close())
}

// errTornLedger is a file whose last record is not whole.
var errTornLedger = errors.New("the ledger ends in part of a record")

// appendRecord is one entry as the file holds it.
func appendRecord(out []byte, id uint64, e entry) []byte {
	out = binary.LittleEndian.AppendUint64(out, id)
	out = binary.LittleEndian.AppendUint64(out, e.value)
	return binary.LittleEndian.AppendUint32(out, e.day)
}

// Save writes the ledger through a temporary file, pruning entries nothing has
// offered for a horizon.
func (l *Ledger) Save() error {
	if l == nil || l.path == "" {
		return nil
	}
	l.file.Lock()
	defer l.file.Unlock()
	l.mu.Lock()
	cutoff := dayNumber(time.Now().Add(-l.horizon))
	for id, e := range l.seen {
		if e.day < cutoff {
			delete(l.seen, id)
		}
	}
	if len(l.seen) > l.maxEntries {
		l.trimLocked()
	}
	// What this sweep stamped with its own instant stays in memory, where a
	// family that offers it twice is still answered, and out of the file: the
	// next process dates its sweep by another instant, so it can never offer
	// them, and a -once on a schedule, which saves at every exit, would keep
	// each run's for the whole horizon.
	passing := make(map[uint64]bool, len(l.passing))
	for _, id := range l.passing {
		passing[id] = true
	}
	out := make([]byte, 0, len(ledgerMagic)+len(l.seen)*ledgerRecord)
	out = append(out, ledgerMagic...)
	for id, e := range l.seen {
		if !passing[id] {
			out = appendRecord(out, id, e)
		}
	}
	// Before the file is written, so that what is recorded meanwhile counts
	// as not saved.
	l.saved, l.dirty = time.Now(), false
	l.mu.Unlock()

	err := l.replace(out)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed = err != nil
	l.dirty = l.dirty || l.failed
	return err
}

// Flush saves the ledger when something was recorded since the last save, or
// the last save failed. Every sink behind the ledger closes it, so a run with
// three such stores would otherwise write the whole file three times on its
// way out, which for a -once on a schedule is at every exit.
func (l *Ledger) Flush() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	due := l.dirty || l.failed
	l.mu.Unlock()
	if !due {
		return nil
	}
	return l.Save()
}

// replace puts a whole ledger in the place of the one there.
func (l *Ledger) replace(out []byte) error {
	if dir := filepath.Dir(l.path); dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, out, ledgerMode); err != nil {
		return err
	}
	// replaceFile rather than os.Rename, because on Windows a ledger somebody
	// marked read-only would otherwise refuse every save from then on.
	return replaceFile(tmp, l.path)
}

// trimLocked keeps the most recently offered entries and forgets the rest.
// Forgetting is always safe: it costs one rewrite of those points.
func (l *Ledger) trimLocked() {
	days := make([]uint32, 0, len(l.seen))
	for _, e := range l.seen {
		days = append(days, e.day)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] > days[j] })
	cut := days[l.maxEntries-1]
	for id, e := range l.seen {
		if e.day < cut {
			delete(l.seen, id)
		}
	}
}

// storeSalt is the salt of one measurement in one sink, SaltStore's mixed with
// Salt's. Both empty is the empty salt, so that a ledger nobody salted keeps
// the identities it always had.
func storeSalt(store, measurement string) string {
	if store == "" {
		return measurement
	}
	return store + "\x00" + measurement
}

// digest hashes a point's identity and its value separately. Identity is what
// a store keys a row by, plus the sink, so two destinations never share an
// answer, plus the salt when there is one (see Salt). Value is every field,
// in the form the line protocol would write, so a float that renders
// identically counts as unchanged.
func digest(sink string, p Point, salt string) (id, value uint64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(sink))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(p.Measurement))
	if salt != "" {
		// Every tag follows the measurement after a 0, so a salted identity
		// is never the bytes of an unsalted one.
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(salt))
	}
	keys := make([]string, 0, len(p.Tags))
	for k, v := range p.Tags {
		if v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(p.Tags[k]))
	}
	var stamp [8]byte
	binary.LittleEndian.PutUint64(stamp[:], uint64(stampOf(p).UnixNano()))
	_, _ = h.Write(stamp[:])
	id = h.Sum64()

	v := fnv.New64a()
	fkeys := make([]string, 0, len(p.Fields))
	for k := range p.Fields {
		fkeys = append(fkeys, k)
	}
	sort.Strings(fkeys)
	for _, k := range fkeys {
		s, ok := formatField(p.Fields[k])
		if !ok {
			continue
		}
		_, _ = v.Write([]byte(k))
		_, _ = v.Write([]byte{'='})
		_, _ = v.Write([]byte(s))
		_, _ = v.Write([]byte{0})
	}
	return id, v.Sum64()
}

// Unchanged wraps a sink so it only sees points that carry something new.
type Unchanged struct {
	inner  Sink
	ledger *Ledger
	// Dropped counts the points not written, for the log line that says the
	// filter is doing something.
	dropped uint64
	mu      sync.Mutex
}

// Excluder is a sink that drops some measurements whatever it is handed, as
// InfluxDB does gh_job_log by default.
type Excluder interface {
	// Excludes reports whether the sink drops every point of measurement.
	Excludes(measurement string) bool
}

// withoutExcluded is points less those inner drops, so the ledger does not
// remember rows no store behind it keeps: up to 2.10.0 every gh_job_log line
// offered to InfluxDB took an entry, and a pass that offered the same lines
// again counted them as unchanged. The caller's slice is shared with every
// other sink, so a batch with something to drop is copied.
func withoutExcluded(inner Sink, points []Point) []Point {
	x, ok := inner.(Excluder)
	if !ok || !slices.ContainsFunc(points, func(p Point) bool { return x.Excludes(p.Measurement) }) {
		return points
	}
	kept := make([]Point, 0, len(points))
	for i := range points {
		if !x.Excludes(points[i].Measurement) {
			kept = append(kept, points[i])
		}
	}
	return kept
}

// OnlyChanged wraps a sink with a ledger. A nil ledger returns the sink
// untouched, so a caller can decide per sink without branching.
func OnlyChanged(s Sink, l *Ledger) Sink {
	if l == nil {
		return s
	}
	return &Unchanged{inner: s, ledger: l}
}

func (u *Unchanged) Name() string { return u.inner.Name() }

// Write passes on what the ledger has not already sent and reports what the
// sink behind it took. The points the ledger held back are not accepted here:
// they were accepted by an earlier write, and the caller counts them
// separately as unchanged.
func (u *Unchanged) Write(ctx context.Context, points []Point) (int, error) {
	points = withoutExcluded(u.inner, points)
	if len(points) == 0 {
		return 0, nil
	}
	keep, commit := u.ledger.Reserve(u.inner.Name(), points)
	if spared := len(points) - len(keep); spared > 0 {
		u.mu.Lock()
		u.dropped += uint64(spared)
		u.mu.Unlock()
	}
	if len(keep) == 0 {
		commit()
		return 0, nil
	}
	accepted, err := u.inner.Write(ctx, keep)
	if err != nil {
		// RejectedError and DroppedError both mean everything writable was written, so
		// the batch counts as delivered. Not committing here would offer the
		// same points again on every sweep for as long as the store kept
		// refusing that one line.
		var rejected *RejectedError
		var dropped *DroppedError
		if errors.As(err, &rejected) || errors.As(err, &dropped) {
			commit()
		}
		return accepted, err
	}
	commit()
	return accepted, nil
}

// Dropped reports how many points this sink was spared since it started.
func (u *Unchanged) Dropped() uint64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.dropped
}

func (u *Unchanged) Close() error {
	return errors.Join(u.ledger.Flush(), u.inner.Close())
}
