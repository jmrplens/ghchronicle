package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// A store a migration cleared holds none of that measurement's history until
// it is read again from GitHub: the refill. It is owed from the moment the
// store is cleared, which the state file records before anything is read, and
// it is paid by one backfill of the families that write what was cleared,
// writing that and nothing else, into the stores that were cleared and no
// other. A refill cut short resumes from its own checkpoint.

// Owed is one store's refill, as the state file records it.
type Owed struct {
	Store  string
	Refill run.Refill
}

// OwedIn is every refill the state file records as owed to a store this
// configuration writes, in the order the configuration names its sinks. A
// record kept for a sink since pointed elsewhere, or no longer configured, is
// about a store no run can reach from here, and is left for when it can.
func OwedIn(state *run.State, cfg *config.Config) []Owed {
	var out []Owed
	for _, st := range storesOf(cfg) {
		rec := state.Stores[st.name]
		if rec == nil || rec.Refill == nil || rec.Destination != st.destination {
			continue
		}
		out = append(out, Owed{Store: st.name, Refill: *rec.Refill})
	}
	return out
}

// RefillWalk is what a refill reads again and where it writes it.
type RefillWalk struct {
	// Families is every family the walk runs, sorted.
	Families []string
	// Keep is, per store, the measurements written back to it: what was
	// cleared there, and nothing else.
	Keep map[string][]string
	// Since is how far back the walk reads: the furthest back any store is
	// owed. Zero is no bound.
	Since time.Time
}

// walkOf is the one walk that pays every refill owed. One walk rather than one
// per store, because every store is owed by the same families asking GitHub
// the same things, and a second walk would ask them again for nothing.
func walkOf(owed []Owed) RefillWalk {
	w := RefillWalk{Keep: map[string][]string{}}
	unbounded := false
	for _, o := range owed {
		for _, f := range o.Refill.Families {
			if !slices.Contains(w.Families, f) {
				w.Families = append(w.Families, f)
			}
		}
		w.Keep[o.Store] = slices.Clone(o.Refill.Measurements)
		switch since := o.Refill.Since; {
		case since.IsZero():
			unbounded = true
		case w.Since.IsZero() || since.Before(w.Since):
			w.Since = since
		}
	}
	if unbounded {
		w.Since = time.Time{}
	}
	slices.Sort(w.Families)
	return w
}

// measurements is every measurement the walk writes, sorted, each once.
func (w RefillWalk) measurements() []string {
	var out []string
	for _, ms := range w.Keep {
		out = append(out, ms...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stores is every store the walk writes to, sorted.
func (w RefillWalk) stores() []string {
	out := make([]string, 0, len(w.Keep))
	for s := range w.Keep {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// Refiller reads again what a walk names and writes it where the walk says.
// An error is a walk that did not reach the end of every family, whose
// checkpoint is kept for the next run to resume.
type Refiller func(ctx context.Context, walk RefillWalk) error

// Refilled is what paying the refills owed came to.
type Refilled struct {
	Walk RefillWalk
	// Err is why the walk did not reach the end. The refills stay owed.
	Err error
	// Reconciled is, per store and measurement whose copy of the old rows
	// could be read, how the copy compares with what was read back.
	Reconciled []Reconciliation
	// NotCarried is every store held back from the walk because the copy a
	// CarryAll change set aside there could not be written back first.
	NotCarried []Uncarried
}

// refill pays every refill the state file records as owed, and forgets each
// one only once the walk has reached the end of every family, which is the
// only moment it is known that nothing more is coming.
func (a Applying) refill(ctx context.Context) *Refilled {
	owed := OwedIn(a.State, a.Config)
	if len(owed) == 0 {
		return nil
	}
	if a.Refill == nil {
		// Nothing is carried when nothing can walk, so a copy is never
		// written back twice around a walk.
		w := walkOf(owed)
		out := &Refilled{Walk: w, Err: ErrNoRefill}
		a.Log.Error("refill owed and not read: this build has no way to", append(walkArgs(w), "err", out.Err)...)
		return out
	}
	ready, notCarried, err := a.carryWhole(ctx, owed)
	if err != nil || len(ready) == 0 {
		out := &Refilled{Walk: walkOf(owed), NotCarried: notCarried, Err: err}
		if out.Err == nil {
			out.Err = errNotCarried
		}
		return out
	}
	w := walkOf(ready)
	out := &Refilled{Walk: w, NotCarried: notCarried}
	args := walkArgs(w)
	owed = ready
	a.Log.Info("refill starting", args...)
	if out.Err = a.Refill(ctx, w); out.Err != nil {
		a.Log.Error("refill did not finish, and is still owed", append(args, "err", out.Err, "resume", a.Resume)...)
		return out
	}
	a.Log.Info("refill complete", args...)
	// Before the refill is forgotten: a store whose rows could not be carried
	// over from the copy still owes them, and the copy is kept while it does.
	out.Reconciled = a.reconcile(ctx, owed)
	for _, o := range owed {
		if stillOwed(out.Reconciled, o.Store) {
			a.Log.Warn("refill still owed: what GitHub no longer serves was not carried over from the copy",
				"sink", o.Store, "resume", a.Resume)
			continue
		}
		if rec := a.State.Stores[o.Store]; rec != nil {
			rec.Refill = nil
		}
	}
	if err = a.Save(); err != nil {
		// The next run reads the refill as still owed and walks it again,
		// which rewrites the same rows: time lost, nothing else.
		a.Log.Warn("refill complete and not recorded: the state file was not saved", "err", err)
	}
	return out
}

// walkArgs is a walk as log attributes.
func walkArgs(w RefillWalk) []any {
	return []any{
		"families", strings.Join(w.Families, ","), "measurements", strings.Join(w.measurements(), ","),
		"sinks", strings.Join(w.stores(), ","), "since", sinceAttr(w.Since),
	}
}

// errNotCarried is a refill no store could walk, because each store's copy
// could not be written back whole first.
var errNotCarried = errors.New("the copy could not be carried over first")

// Uncarried is a store whose copy a CarryAll change could not write back
// before the walk: its refill stays owed, and its copy kept, until a later
// run carries it.
type Uncarried struct {
	Store, Measurement, Aside string
	Err                       error
}

// carryWhole writes back, into each store owed a refill, every row of each
// copy a CarryAll change set aside there, in the new shape, before the walk
// reads anything: the walk then rewrites at the same identity every row
// GitHub still serves, and what it no longer serves is already in the table.
// It says which stores may walk.
//
// A copy is carried once, oldest first so a newer copy wins at one identity,
// and named in the refill's record before any walk, saved: a resumed walk
// would otherwise carry again over rows it had refreshed, and its
// checkpoint would not rewrite them. A copy that is not there, a ByServer
// one past its day, and a store this build cannot carry into are said and
// recorded, since no later run would do better. Any other failure holds
// back that store alone, its refill owed and its copy kept; the others walk.
func (a Applying) carryWhole(ctx context.Context, owed []Owed) ([]Owed, []Uncarried, error) {
	var ready []Owed
	var held []Uncarried
	recorded := false
	for _, o := range owed {
		rec := a.State.Stores[o.Store]
		if rec == nil || rec.Refill == nil {
			ready = append(ready, o)
			continue
		}
		failed, carried := a.carryStore(ctx, o, rec)
		recorded = recorded || carried
		if failed != nil {
			held = append(held, *failed)
			continue
		}
		o.Refill = *rec.Refill.Clone()
		ready = append(ready, o)
	}
	if recorded {
		if err := a.Save(); err != nil {
			a.Log.Error("refill held back: what was carried over could not be recorded before the walk",
				"err", err, "resume", a.Resume)
			return nil, held, fmt.Errorf("what was carried over could not be recorded: %w", err)
		}
	}
	return ready, held, nil
}

// carryStore carries every copy one store's CarryAll changes set aside and
// its refill has not carried, naming each in the refill's record as it goes.
// It stops at the first copy that fails, and says which, and whether it
// recorded any.
func (a Applying) carryStore(ctx context.Context, o Owed, rec *run.StoreRecord) (failed *Uncarried, recorded bool) {
	for _, id := range o.Refill.Migrations {
		m, known := registered(id)
		if !known || !m.CarryAll {
			continue
		}
		for _, aside := range uncarried(rec, m) {
			n, items, err := a.carryCopy(ctx, o.Store, aside, m)
			args := []any{"sink", o.Store, "measurement", m.Measurement, "aside", aside.Name}
			switch {
			case err == nil:
				a.Log.Info("carried over whole", append(args, "items", items, "rows", n)...)
			case errors.Is(err, errCannotCarry), errors.Is(err, teardown.ErrNotThere):
				a.Log.Warn("nothing carried over from the copy", append(args, "err", err, "lost", m.Unserved)...)
			default:
				a.Log.Error("refill held back: the copy could not be carried over first",
					append(args, "err", err, "resume", a.Resume)...)
				return &Uncarried{Store: o.Store, Measurement: m.Measurement, Aside: aside.Name, Err: err}, recorded
			}
			rec.Refill.Carried = append(rec.Refill.Carried, aside.Name)
			recorded = true
		}
	}
	return nil, recorded
}

// uncarried is every copy of a migration in a store that its refill has not
// carried yet, oldest first.
func uncarried(rec *run.StoreRecord, m Migration) []run.Aside {
	var out []run.Aside
	for _, a := range rec.SetAside {
		if madeBy(a, m) && !slices.Contains(rec.Refill.Carried, a.Name) {
			out = append(out, a)
		}
	}
	slices.SortStableFunc(out, func(x, y run.Aside) int { return x.At.Compare(y.At) })
	return out
}

// madeBy says a copy is one a migration's clear kept: named by its ID, or of
// its measurement by a record older than the ID. A copy a store listed with
// no record of what made it is no migration's: a rename's removal and a prune
// set aside tables of the same names, holding rows a carry must not write
// back.
func madeBy(a run.Aside, m Migration) bool {
	return !a.Found && (a.Migration == m.ID || a.Migration == "" && a.Measurement == m.Measurement)
}

// carryCopy writes back every row of one copy, and says how many rows and
// items it wrote.
func (a Applying) carryCopy(ctx context.Context, store string, aside run.Aside, m Migration) (rows, items int, err error) {
	if due := PurgedFrom(aside); aside.ByServer && !aside.ForGood && a.now().After(due) {
		return 0, 0, fmt.Errorf("%s was due to be purged at %s, so it is %w", aside.Name,
			due.UTC().Format(timeLayout), teardown.ErrNotThere)
	}
	reader := a.Readers[store]
	if reader == nil {
		return 0, 0, errCannotCarry
	}
	all, err := reader.Items(ctx, aside.Name, m.Item)
	if err != nil {
		return 0, 0, fmt.Errorf("reading the copy: %w", err)
	}
	rows, err = a.carry(ctx, store, aside.Name, m, all)
	return rows, len(all), err
}

// stillOwed says a store's carry failed while its copy is there to carry
// from, which the next run tries again.
func stillOwed(reconciled []Reconciliation, store string) bool {
	return slices.ContainsFunc(reconciled, func(r Reconciliation) bool { return r.Store == store && r.Owed })
}

// Reconciliation is one cleared measurement in one store, compared, once
// the refill ended, with the copy of its old rows the migration kept aside.
type Reconciliation struct {
	Store       string
	Measurement string
	// Aside is the copy compared with.
	Aside string
	// Before is how many items the copy holds, and After how many the table
	// holds now.
	Before, After int
	// Gone is every item the copy holds and the table does not: what GitHub
	// no longer served, whose rows are only in the copy until it is purged,
	// unless the change carries them over.
	Gone []string
	// Carried is how many rows of those items were written back from the
	// copy in the new shape, for a change with Migration.Carry.
	Carried int
	// Err is why the two could not be compared, or the rows not carried.
	Err error
	// Owed says the rows were not carried over while the copy is there to
	// carry them from, so the refill stays owed and the copy is kept.
	Owed bool
}

// reconcile compares, where the store keeps a copy and can say which items a
// table holds, each cleared measurement with its copy. A refill cannot bring
// back what GitHub no longer serves: a repository deleted or no longer
// covered, an alert whose feature was switched off. Those rows are in the
// copy for its day, and this is the one moment they can still be named.
func (a Applying) reconcile(ctx context.Context, owed []Owed) []Reconciliation {
	var out []Reconciliation
	for _, o := range owed {
		reader := a.Readers[o.Store]
		rec := a.State.Stores[o.Store]
		if reader == nil || rec == nil {
			continue
		}
		for _, id := range o.Refill.Migrations {
			m, known := registered(id)
			// A CarryAll change wrote its whole copy into the table before
			// the walk, so the comparison would never find an item gone;
			// the carry said what it wrote, and the plan what GitHub no
			// longer serves.
			if !known || len(m.Item) == 0 || m.CarryAll {
				continue
			}
			aside, kept := newestAside(rec, m)
			if !kept {
				continue
			}
			r := Reconciliation{Store: o.Store, Measurement: m.Measurement, Aside: aside.Name}
			// Only a copy the server removes on its own is gone at its
			// day. One ghchronicle purges itself is kept past its day for
			// as long as the refill it backs is owed (see backs), so it is
			// read whatever its age, and the store says if it is gone.
			if due := PurgedFrom(aside); aside.ByServer && !aside.ForGood && a.now().After(due) {
				r.Err = fmt.Errorf("the copy was due to be purged at %s", due.UTC().Format(timeLayout))
			} else {
				r.Before, r.After, r.Gone, r.Err = compareItems(ctx, reader, aside.Name, m)
				if len(m.Carry) > 0 && (r.Err != nil || len(r.Gone) > 0) {
					a.carryGone(ctx, &r, aside.Name, m)
				}
			}
			a.logReconciled(r)
			out = append(out, r)
		}
	}
	return out
}

// carryGone writes back what the comparison found gone. A failure, of the
// comparison or of the carry, leaves the store owing the refill, so the next
// run reads it again and carries what is still gone, unless no run could.
func (a Applying) carryGone(ctx context.Context, r *Reconciliation, aside string, m Migration) {
	if r.Err == nil {
		var err error
		if r.Carried, err = a.carry(ctx, r.Store, aside, m, r.Gone); err != nil {
			r.Err = fmt.Errorf("not carried over: %w", err)
		}
	}
	// A copy the store no longer holds is not coming back either.
	r.Owed = r.Err != nil && !errors.Is(r.Err, errCannotCarry) && !errors.Is(r.Err, teardown.ErrNotThere)
}

// owed says the refill is still owed after this run: the walk did not end, or
// a carry failed while its copy is there to carry from.
func (r *Refilled) owed() bool {
	return r != nil && (r.Err != nil || len(r.NotCarried) > 0 ||
		slices.ContainsFunc(r.Reconciled, func(c Reconciliation) bool { return c.Owed }))
}

// compareItems reads the items of the copy and of the table.
func compareItems(ctx context.Context, reader teardown.ItemReader, aside string, m Migration) (
	before, after int, gone []string, err error,
) {
	was, err := reader.Items(ctx, aside, m.Item)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("reading the copy: %w", err)
	}
	now, err := reader.Items(ctx, m.Measurement, m.Item)
	if err != nil && !errors.Is(err, teardown.ErrNotThere) {
		// A table not there is a refill that wrote nothing back: every
		// item of the copy is gone.
		return 0, 0, nil, fmt.Errorf("reading %s: %w", m.Measurement, err)
	}
	for _, item := range was {
		if _, found := slices.BinarySearch(now, item); !found {
			gone = append(gone, item)
		}
	}
	return len(was), len(now), gone, nil
}

// logReconciled says one comparison.
func (a Applying) logReconciled(r Reconciliation) {
	if r.Err != nil {
		a.Log.Warn("not reconciled: the copy and the table could not be compared", "sink", r.Store,
			"measurement", r.Measurement, "aside", r.Aside, "err", r.Err)
		return
	}
	args := []any{
		"sink", r.Store, "measurement", r.Measurement, "aside", r.Aside,
		"items_before", r.Before, "items_after", r.After, "not_served", len(r.Gone),
	}
	if len(r.Gone) == 0 {
		a.Log.Info("reconciled", args...)
		return
	}
	if r.Carried > 0 {
		a.Log.Info("reconciled", append(args, "first", sample(r.Gone), "carried_over", r.Carried)...)
		return
	}
	// A warning, since those rows go with the copy: carrying them over by
	// hand is the reader's to decide while it is there.
	a.Log.Warn("reconciled", append(args, "first", sample(r.Gone), "only_in", r.Aside)...)
}

// sinceAttr is a refill's bound as a log attribute.
func sinceAttr(since time.Time) string {
	if since.IsZero() {
		return "none"
	}
	return since.UTC().Format(time.DateOnly)
}

// registered is the migration of an ID.
func registered(id string) (Migration, bool) {
	i := slices.IndexFunc(Registry, func(m Migration) bool { return m.ID == id })
	if i < 0 {
		return Migration{}, false
	}
	return Registry[i], true
}

// newestAside is the latest copy a migration kept in a store.
func newestAside(rec *run.StoreRecord, m Migration) (run.Aside, bool) {
	var found run.Aside
	for _, a := range rec.SetAside {
		if madeBy(a, m) && a.At.After(found.At) {
			found = a
		}
	}
	return found, found.Name != ""
}
