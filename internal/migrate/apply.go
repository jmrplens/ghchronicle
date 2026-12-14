package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// The messages of the log lines applying writes for each item, one text
// wherever an item ends that way, so that a person who searches the log for
// one finds every line of it.
const (
	renameFailed     = "rename failed"
	migrationFailed  = "migration failed"
	migrationApplied = "migration applied"
)

// Applier brings one store along for one migration: whatever that store's
// way of putting the old rows out of the new ones' way is, from a set-aside
// the store keeps for a day to a command printed for whoever runs it.
type Applier interface {
	// Apply brings the item's store along, and says what it did. An error
	// leaves the item pending. One that wraps teardown.ErrUntouched left the
	// store as it was; any other may have changed it, and the refill
	// recorded as owed before the attempt stays owed. An Outcome with Kept
	// beside an error is a copy made that the state file has to name, to
	// purge it in its turn.
	Apply(ctx context.Context, it Item) (Outcome, error)
}

// Outcome is what an Applier did.
type Outcome struct {
	// Did is what was done, one sentence for the log and the report.
	Did string
	// Aside is the name the old rows are kept under, empty where nothing is
	// kept.
	Aside string
	// Commands is what somebody else still has to run where ghchronicle
	// cannot.
	Commands []string
	// Kept is the record of the copy the old rows are kept in, for the state
	// file, which is what purges it once it has been kept its day. Nil
	// where nothing is kept.
	Kept *run.Aside
}

// Instructions is the Applier of a store ghchronicle cannot change itself,
// a Graphite, whose files are on its own host, and whatever is behind a
// Telegraf: it says what the plan says to do and counts that as applied,
// since whether it was run is something only whoever runs it knows. The plan
// marks every such store as needing somebody's word, so it is only ever
// applied by -migrate -yes, which is that word.
type Instructions struct{}

// Apply says it.
func (Instructions) Apply(_ context.Context, it Item) (Outcome, error) {
	return Outcome{Did: it.Action, Commands: it.Commands}, nil
}

// Chosen is one pending item picked to be applied, in its store.
type Chosen struct {
	Store string
	// Destination is where the store's sink points, which the record kept
	// for it has to match.
	Destination string
	Item        Item
	// Rename is the rename whose doubles this choice removes, nil for a
	// registry item; Item is then empty.
	Rename *RenameItem
	// Rewrite is the measurement whose table an earlier rewrite set aside in
	// InfluxDB 3 and did not write back, which this choice writes back from
	// its spool; Item is then empty.
	Rewrite string
}

// Label names what was chosen, as the report says it.
func (c Chosen) Label() string {
	switch {
	case c.Rename != nil:
		return c.Rename.Label()
	case c.Rewrite != "":
		return "the rewrite of " + c.Rewrite + " left unfinished"
	}
	return c.Item.Migration.ID
}

// Result is how one chosen item went.
type Result struct {
	Chosen
	Outcome Outcome
	Err     error
}

// Outcomes is what Apply did: every item, and the refill that followed, nil
// when no store was owed one.
type Outcomes struct {
	Results []Result
	Refill  *Refilled
}

// Applying is what applying needs besides the items: where to record each
// one, the way each store is brought along, and the refill.
type Applying struct {
	// Config is the configuration whose stores are brought along, which says
	// which records of the state file are about the stores its sinks write.
	Config *config.Config
	State  *run.State
	// Save writes State. Called after every item, so a stop between the
	// set-aside and the refill leaves the set-aside recorded, and the refill
	// owed with it.
	Save     func() error
	Appliers map[string]Applier
	// Refill reads the cleared history again. Nil is a build that cannot,
	// which leaves every store cleared owing its history and says so.
	Refill Refiller
	// Readers are the stores that can say which items a table holds, by the
	// sink's name, for the comparison with the copy of the old rows once the
	// refill ends. A store with none is not compared.
	Readers map[string]teardown.ItemReader
	// Rows are the stores that can read the rows of an item back from a
	// copy, and Carry writes them into one store: what a change with
	// Migration.Carry writes back of the items GitHub no longer served.
	Rows  map[string]teardown.RowReader
	Carry Carrier
	// Cleared, when set, is told of every item applied, once it is recorded
	// and before the refill, so that what this process remembers of the
	// measurement in that store is forgotten and the refill writes every row
	// again: the write ledger's entries, and the cache file's claims about
	// the families that write it.
	Cleared func(c Chosen)
	// Settled, when set, is called once every item before the refill is
	// applied and recorded, and before the refill writes anything: what
	// tells the run's sinks the shape and the instants each store holds now,
	// so that the refill and what it carries back from a copy are written
	// as the store holds them, the new shape in a store this run reshaped
	// and the old one in a store it did not.
	Settled func()
	Now     func() time.Time
	Log     *slog.Logger
	// Resume is the sentence a failure ends with: how to try again.
	Resume string
}

// ErrNoRefill is a build that cleared a store and has no way to read what
// it held back from GitHub.
var ErrNoRefill = errors.New("this build cannot read the history again: run a backfill of the families named, " +
	"writing to the stores cleared")

// Apply brings every chosen item along, store by store, in the order given,
// recording each one as it goes, and then pays every refill the state file
// records as owed: the ones these items left, and any an earlier run was
// stopped before it finished. An item that fails is reported and the rest go
// on, the way -uninstall goes on: stopping at the first would leave the rest
// unapplied for no reason of their own. The error is the refill's.
//
// The reshapes follow the clears and the moves, so that a reshape waiting for
// a move finds it applied, and precede the refill, which Settled tells the
// shape each store holds once they are recorded: a table cleared and then
// reshaped is empty, and refilled in the new shape; the prunes and the renames follow every other
// item, since they compare rows by the identity this release writes, which
// a reshaped table holds; and the moves and reshapes that wait for a rewrite
// of their table follow them. In a store whose refill carries a
// copy of a table with full_name back, all of those follow the refill (see
// afterCarry), and a rename whose carrying change is still not applied there
// is held back (see carryToCome).
func (a Applying) Apply(ctx context.Context, chosen []Chosen) (Outcomes, error) {
	done := Outcomes{Results: make([]Result, 0, len(chosen))}
	var prunes, waiting, reshapes, waitingReshapes []Chosen
	for _, c := range chosen {
		switch {
		case c.Rename != nil || c.Rewrite != "" || c.Item.Migration.Kind == Prune:
			// After every other item, the moves among them: a prune or a
			// rename removes rows by their whole identity, the instant
			// included, so it reads the table as the move left it.
			prunes = append(prunes, c)
		case c.Item.Migration.Kind == Instant && a.rewriteWaits(c):
			// A table a prune's or a rename's rewrite set aside is written
			// back by that rewrite's pass, which a move would be refused
			// before, so the move follows it.
			waiting = append(waiting, c)
		case c.Item.Migration.Kind == Reshape && a.rewriteWaits(c):
			waitingReshapes = append(waitingReshapes, c)
		case c.Item.Migration.Kind == Reshape:
			reshapes = append(reshapes, c)
		default:
			r := Result{Chosen: c}
			r.Outcome, r.Err = a.one(ctx, c)
			done.Results = append(done.Results, r)
		}
	}
	done.Results = append(done.Results, a.moved(ctx, reshapes)...)
	waiting = append(waiting, waitingReshapes...)
	// A store whose refill writes back a copy of a table with full_name
	// removes a rename's rows after it: the copy holds the old name's rows
	// as they were, and removed first they would be written back.
	// A rename whose carrying change was not applied waits for it whatever
	// it was found to hold.
	carried := map[string][]string{}
	var heldBack []Result
	prunes = slices.DeleteFunc(prunes, func(c Chosen) bool {
		if c.Rename == nil {
			return false
		}
		if owed := a.carryOwed(c.Store, a.State.Stores[c.Store]); len(owed) > 0 {
			carried[c.Store] = owed
			return false
		}
		if r := a.carryToCome(c); r != nil {
			heldBack = append(heldBack, *r)
			return true
		}
		return false
	})
	prunes, laterPrunes := split(prunes, carried)
	waiting, laterWaiting := split(waiting, carried)
	done.Results = append(done.Results, a.prune(ctx, prunes)...)
	done.Results = append(done.Results, heldBack...)
	done.Results = append(done.Results, a.moved(ctx, waiting)...)
	if a.Settled != nil {
		a.Settled()
	}
	done.Refill = a.refill(ctx)
	if len(carried) > 0 {
		var held []Result
		laterPrunes, held = a.afterCarry(laterPrunes, carried)
		done.Results = append(done.Results, a.prune(ctx, laterPrunes)...)
		done.Results = append(done.Results, held...)
		done.Results = append(done.Results, a.moved(ctx, laterWaiting)...)
	}
	if done.Refill != nil {
		return done, done.Refill.Err
	}
	return done, nil
}

// split is, in the order given, what was chosen in a store not named and
// what was chosen in one that is.
func split(chosen []Chosen, stores map[string][]string) (rest, named []Chosen) {
	for _, c := range chosen {
		if _, in := stores[c.Store]; in {
			named = append(named, c)
		} else {
			rest = append(rest, c)
		}
	}
	return rest, named
}

// moved applies, in the order given, the moves and reshapes that waited for
// what had to be applied before them.
func (a Applying) moved(ctx context.Context, waiting []Chosen) []Result {
	out := make([]Result, 0, len(waiting))
	for _, c := range waiting {
		r := Result{Chosen: c}
		r.Outcome, r.Err = a.one(ctx, c)
		out = append(out, r)
	}
	return out
}

// afterCarry is what a store whose refill was to write a copy back removes
// once the refill has run. Paid, each rename also reads the tables the carry
// wrote, where the old name's rows it wrote back are; still owed, the
// renames are held back, since the run that pays it writes them back again,
// and the rest of the store's prunes go on.
func (a Applying) afterCarry(later []Chosen, carried map[string][]string) (keep []Chosen, held []Result) {
	var out []Chosen
	for _, c := range later {
		if c.Rename == nil {
			out = append(out, c)
			continue
		}
		if owed := a.carryOwed(c.Store, a.State.Stores[c.Store]); len(owed) > 0 {
			err := fmt.Errorf("%w: held back while the refill of %s is owed in %s, since what pays it writes "+
				"the old name's rows of the copy back; run -migrate -yes again once it is paid",
				teardown.ErrUntouched, quoted(owed), c.Store)
			a.Log.Error(renameFailed, "sink", c.Store, "id", c.Rename.Rename.RepoID, "from", c.Rename.Rename.From,
				"to", c.Rename.Rename.To, "err", err, "resume", a.Resume)
			held = append(held, Result{Chosen: c, Err: err})
			continue
		}
		ri := *c.Rename
		ri.Doubled = maps.Clone(ri.Doubled)
		if ri.Doubled == nil {
			ri.Doubled = map[string]int{}
		}
		for _, m := range carried[c.Store] {
			if _, counted := ri.Doubled[m]; !counted {
				ri.Doubled[m] = 0
			}
		}
		c.Rename = &ri
		out = append(out, c)
	}
	return out, held
}

// rewriteWaits says a prune's or a rename's rewrite set the chosen item's
// table aside in InfluxDB 3 and has not written it back; for a move, a
// reshape's too, which the reshapes after the moves write back.
func (a Applying) rewriteWaits(c Chosen) bool {
	if c.Store != "influxdb" || a.Config == nil {
		return false
	}
	m := c.Item.Migration.Measurement
	spools := []string{a.Config.RewriteFile(m)}
	if c.Item.Migration.Kind == Instant {
		spools = append(spools, a.Config.ReshapeFile(m))
	}
	for _, spool := range spools {
		if why, err := teardown.Unfinished(spool, m); err == nil && why != "" {
			return true
		}
	}
	return false
}

// one applies one item and records it.
//
// The refill is recorded as owed, and saved, before the store is touched. A
// store cleared looks, to anyone who asks it afterwards, like one that never
// held the old shape, so a record written after the clear is a record a kill
// between the two, or an answer lost on the way back from a store that did
// what it was asked, leaves unwritten, and the history is then never read
// again. Owed first, the worst a clear that did not happen costs is a refill
// read for nothing; and a failure the store says changed nothing takes the
// debt back.
func (a Applying) one(ctx context.Context, c Chosen) (Outcome, error) {
	m := c.Item.Migration
	failed := func(err error) (Outcome, error) {
		a.Log.Error(migrationFailed, "sink", c.Store, "measurement", m.Measurement, "migration", m.ID,
			"err", err, "resume", a.Resume)
		return Outcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	applier := a.Appliers[c.Store]
	if applier == nil {
		return failed(fmt.Errorf("this build has no way to bring %s along", c.Store))
	}
	if m.Kind == Instant {
		return a.move(ctx, c, applier, failed)
	}
	if m.Kind == Reshape {
		return a.reshape(ctx, c, applier, failed)
	}
	rec := a.State.Stores[c.Store]
	if rec == nil || rec.Destination != c.Destination {
		rec = &run.StoreRecord{Destination: c.Destination}
		a.State.Stores[c.Store] = rec
	}
	owedBefore := rec.Refill.Clone()
	if len(c.Item.Refill) > 0 {
		rec.OweRefill(m.ID, m.Measurement, c.Item.Refill, c.Item.Since)
		if err := a.Save(); err != nil {
			// Nothing has been touched yet, and nothing will be: a clear
			// whose refill the state file cannot hold is a clear nothing
			// may read back.
			rec.Refill = owedBefore
			return failed(fmt.Errorf("the refill it owes could not be recorded before the store was touched: %w", err))
		}
	}
	out, err := applier.Apply(ctx, c.Item)
	if err != nil {
		a.settleFailure(c, rec, owedBefore, out, err)
		return failed(err)
	}
	rec.MarkApplied(m.ID, a.now())
	if out.Kept != nil {
		rec.KeepAside(*out.Kept)
	}
	// Saved before this process forgets what it wrote there: the cache
	// file's rewrite is seconds on a large one, and the record is what a
	// stop inside them must not lose.
	a.save(c, m)
	if a.Cleared != nil {
		a.Cleared(c)
	}
	a.Log.Info(migrationApplied, "sink", c.Store, "measurement", m.Measurement, "migration", m.ID,
		"did", out.Did, "aside", out.Aside)
	return out, nil
}

// move applies an Instant entry, which only a Mover can: any other way of
// bringing the store along would clear what nothing can read again. It owes
// no refill, so nothing is recorded before the store is touched.
func (a Applying) move(ctx context.Context, c Chosen, applier Applier, failed func(error) (Outcome, error)) (Outcome, error) {
	m := c.Item.Migration
	mover, ok := applier.(Mover)
	if !ok {
		return failed(fmt.Errorf("%w: this build has no way to move the rows of %s in %s", teardown.ErrUntouched,
			m.Measurement, c.Store))
	}
	rec := a.State.Stores[c.Store]
	if rec == nil || rec.Destination != c.Destination {
		rec = &run.StoreRecord{Destination: c.Destination}
		a.State.Stores[c.Store] = rec
	}
	out, err := mover.Move(ctx, c.Item)
	if out.Kept != nil {
		rec.KeepAside(*out.Kept)
	}
	if err != nil {
		a.save(c, m)
		return failed(err)
	}
	rec.MarkApplied(m.ID, a.now())
	a.save(c, m)
	if a.Cleared != nil {
		a.Cleared(c)
	}
	a.Log.Info(migrationApplied, "sink", c.Store, "measurement", m.Measurement, "migration", m.ID,
		"did", out.Did, "aside", out.Aside)
	return out, nil
}

// reshape applies a Reshape entry, which only a Reshaper can: any other way of
// bringing the store along would clear what nothing can read again. It owes
// no refill, so nothing is recorded before the store is touched. One that
// waits for a move is refused, the store untouched, until that move is
// applied there or was found not needed: reshaped first, the items only the
// move's instants keep apart would be folded into one row. A reshape an
// earlier run left in InfluxDB 3's spool is written back first, and the
// steps that spool recorded are recorded with it.
func (a Applying) reshape(ctx context.Context, c Chosen, applier Applier, failed func(error) (Outcome, error)) (Outcome, error) {
	m := c.Item.Migration
	reshaper, ok := applier.(Reshaper)
	if !ok {
		return failed(fmt.Errorf("%w: this build has no way to rewrite the rows of %s in %s", teardown.ErrUntouched,
			m.Measurement, c.Store))
	}
	rec := a.State.Stores[c.Store]
	if rec == nil || rec.Destination != c.Destination {
		rec = &run.StoreRecord{Destination: c.Destination}
		a.State.Stores[c.Store] = rec
	}
	if m.After != "" && !c.Item.afterSettled && !settledOn(rec, m.After) {
		return failed(fmt.Errorf("%w: it waits for %s, which is not applied in %s yet", teardown.ErrUntouched,
			m.After, c.Store))
	}
	var resumed []string
	if c.Store == "influxdb" && a.Config != nil {
		resumed, _ = teardown.ReshapeSteps(a.Config.ReshapeFile(m.Measurement), m.Measurement)
	}
	out, err := reshaper.Reshape(ctx, c.Item)
	if out.Kept != nil {
		rec.KeepAside(*out.Kept)
	}
	if err != nil {
		a.save(c, m)
		return failed(err)
	}
	at := a.now()
	for _, step := range resumed {
		recordStep(rec, step, at)
	}
	rec.MarkApplied(m.ID, at)
	a.save(c, m)
	if a.Cleared != nil {
		a.Cleared(c)
	}
	a.Log.Info(migrationApplied, "sink", c.Store, "measurement", m.Measurement, "migration", m.ID,
		"did", out.Did, "aside", out.Aside)
	return out, nil
}

// pruning is an Applier that can remove the rows of a drop set: a store asked
// which rows they are, or one handed the SQL of each rule instead.
type pruning interface {
	// finder is how the store is asked which of its rows a rule removes, nil
	// for a store that cannot be asked.
	finder() teardown.Finder
	// prune removes what the set names from its measurement, in one pass.
	prune(ctx context.Context, set *dropSet) (Outcome, error)
}

// dropSet is every row one -migrate -yes removes from one measurement of one
// store, whatever the reason: each Prune entry chosen there, and each rename
// whose old name holds rows the new name holds too. One pass, so the table is
// set aside once however many reasons there are.
type dropSet struct {
	// spec is what a store that can be asked is handed: each row by its whole
	// identity, and the steps that named them, which a rewrite of InfluxDB 3
	// keeps with its spool.
	spec teardown.PruneSpec
	// deletes is what a store that cannot be asked is handed instead: one
	// DELETE of the measurement per step, the SQL form of what chose its rows.
	deletes []string
	// chosen is the registry items the set applies, each reported with it.
	// A rename is reported once for every set it is in, by its store.
	chosen []Chosen
	// rewrites is the rewrites left unfinished that the set's pass writes
	// back, each reported with it.
	rewrites []Chosen
	// named is how many rows each step named, by the step.
	named map[string]int
	// seen is every row spec.Drop names, by identityKey.
	seen map[string]bool
}

// dropSets is the drop set of each measurement a store loses rows of in this
// -migrate -yes, by measurement. The rows each chosen Prune entry's rule
// removes are read again from the live store now, never taken from the plan
// that was printed, which a sweep may have overtaken. A rule the store could
// not be asked about fails its item alone. The renames add their rows to the
// same sets through setFor, so that a table is set aside once.
func (a Applying) dropSets(ctx context.Context, p pruning, chosen []Chosen) (map[string]*dropSet, []Result) {
	sets := map[string]*dropSet{}
	var failed []Result
	for _, c := range chosen {
		if c.Rename != nil {
			if r := a.renameDrops(ctx, p, c, sets); r != nil {
				failed = append(failed, *r)
			}
			continue
		}
		if c.Rewrite != "" {
			// A set naming nothing, if nothing else names the table: the
			// pass finishes the spool before it reads anything.
			set := a.setFor(sets, c.Rewrite)
			set.rewrites = append(set.rewrites, c)
			continue
		}
		m := c.Item.Migration
		rule, known := pruneRules[m.Rule]
		if !known {
			failed = append(failed, Result{Chosen: c, Err: fmt.Errorf("%w: this build has no rule %q",
				teardown.ErrUntouched, m.Rule)})
			continue
		}
		var rows []teardown.Row
		if f := p.finder(); f != nil {
			var err error
			if rows, err = f.Superseded(ctx, m.Measurement); err != nil {
				failed = append(failed, Result{Chosen: c, Err: fmt.Errorf("%w: reading which rows of %s %s: %w",
					teardown.ErrUntouched, m.Measurement, rule.what, err)})
				continue
			}
		}
		set := a.setFor(sets, m.Measurement)
		if p.finder() != nil {
			found := rule.decide(rows)
			for _, s := range found.Pruned {
				set.add(teardown.IdentityOf(s.Row, set.spec.Tags))
			}
			set.named[m.ID] = len(found.Pruned)
		} else {
			set.deletes = append(set.deletes, rule.sql(`"`+m.Measurement+`"`))
		}
		set.spec.Steps = append(set.spec.Steps, m.ID)
		set.chosen = append(set.chosen, c)
	}
	return sets, failed
}

// renameDrops adds to the drop sets the rows a rename leaves under both names,
// each measurement's to its own set, and fails the rename alone, adding
// nothing, when a store could not say which rows they are. A store that can
// be asked is asked again now, about the measurements the plan found doubled
// there; one that cannot is handed the rule as SQL for every measurement
// with a full_name tag its record does not say the rename was settled in,
// since nothing says which of them it holds.
func (a Applying) renameDrops(ctx context.Context, p pruning, c Chosen, sets map[string]*dropSet) *Result {
	rn := c.Rename.Rename
	key := rn.Key()
	f := p.finder()
	if f == nil {
		for _, m := range renamedIn(c) {
			set := a.setFor(sets, m)
			set.deletes = append(set.deletes, renameSQLOf(m, rn))
			set.spec.Steps = append(set.spec.Steps, key)
		}
		return nil
	}
	// A table the plan counted short, set aside by a rewrite or by a move,
	// is asked again with the rest: a move's spool was written back by the
	// move, applied before this, so the table answers whole now, and a
	// table it answered short of is only ever read again here.
	asked := slices.Sorted(maps.Keys(c.Rename.Doubled))
	for _, m := range c.Rename.Waiting {
		if !slices.Contains(asked, m) {
			asked = append(asked, m)
		}
	}
	d, err := doubledIn(ctx, f, rn, asked)
	if err != nil {
		return &Result{Chosen: c, Err: fmt.Errorf("%w: %w", teardown.ErrUntouched, err)}
	}
	if d.late > 0 {
		return &Result{Chosen: c, Err: fmt.Errorf("%w: %d rows of %s dated after the rename was recorded are "+
			"also stored under %s, which another configuration may be writing into this store",
			teardown.ErrUntouched, d.late, rn.From, rn.To)}
	}
	// A waiting table gets a set whatever it was found to hold. Its pass
	// refuses while a move's spool is still unfinished, and writes a
	// rewrite's spool back alone, failing the rename with a ResumedError, so
	// that it is counted again from the whole table: either way the rename
	// is not recorded on a count of a short table.
	tables := slices.Sorted(maps.Keys(d.drop))
	for _, m := range c.Rename.Waiting {
		if !slices.Contains(tables, m) {
			tables = append(tables, m)
		}
	}
	for _, m := range tables {
		set := a.setFor(sets, m)
		for _, r := range d.drop[m] {
			set.add(teardown.IdentityOf(r, set.spec.Tags))
		}
		set.spec.Steps = append(set.spec.Steps, key)
		set.named[key] = len(d.drop[m])
	}
	return nil
}

// add names a row to the set once, however many steps name it: a run the
// prune removes may also be a row of a rename's old name, and the report
// counts the rows the set names.
func (set *dropSet) add(id teardown.Identity) {
	key := identityKey(id)
	if set.seen[key] {
		return
	}
	if set.seen == nil {
		set.seen = map[string]bool{}
	}
	set.seen[key] = true
	set.spec.Drop = append(set.spec.Drop, id)
}

// identityKey is an identity as one string: the instant, the document's _id
// and every tag, sorted.
func identityKey(id teardown.Identity) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(id.Time.UnixNano(), 10))
	b.WriteString("\x00")
	b.WriteString(id.ID)
	for _, t := range slices.Sorted(maps.Keys(id.Tags)) {
		b.WriteString("\x00" + t + "=" + id.Tags[t])
	}
	return b.String()
}

// setFor is the drop set of a measurement, made the first time a step wants
// it: keyed by the tags this release writes, and spooled, in InfluxDB 3,
// beside the state file.
func (a Applying) setFor(sets map[string]*dropSet, measurement string) *dropSet {
	if s := sets[measurement]; s != nil {
		return s
	}
	tags, _ := Tags(measurement)
	s := &dropSet{spec: teardown.PruneSpec{Measurement: measurement, Tags: tags}, named: map[string]int{}}
	if a.Config != nil {
		s.spec.Spool = a.Config.RewriteFile(measurement)
	}
	sets[measurement] = s
	return s
}

// prune applies every chosen Prune entry, store by store in the order they
// were chosen, and in each store every measurement's drop set in one pass.
func (a Applying) prune(ctx context.Context, chosen []Chosen) []Result {
	var stores []string
	byStore := map[string][]Chosen{}
	for _, c := range chosen {
		if _, seen := byStore[c.Store]; !seen {
			stores = append(stores, c.Store)
		}
		byStore[c.Store] = append(byStore[c.Store], c)
	}
	var out []Result
	for _, name := range stores {
		items := byStore[name]
		p, ok := a.Appliers[name].(pruning)
		var failed []Result
		switch {
		case ctx.Err() != nil:
			failed = failedAll(items, ctx.Err())
		case !ok:
			failed = failedAll(items, fmt.Errorf("%w: this build has no way to remove chosen rows in %s",
				teardown.ErrUntouched, name))
		}
		if failed == nil {
			var sets map[string]*dropSet
			sets, failed = a.dropSets(ctx, p, items)
			done := map[string]dropped{}
			for _, m := range slices.Sorted(maps.Keys(sets)) {
				results, d := a.drop(ctx, name, items[0].Destination, p, sets[m])
				out = append(out, results...)
				done[m] = d
			}
			out = append(out, a.renamed(name, items, sets, done, failed)...)
		}
		for _, r := range failed {
			if r.Rewrite != "" {
				a.Log.Error("rewrite not written back", "sink", r.Store, "measurement", r.Rewrite, "err", r.Err,
					"resume", a.Resume)
				continue
			}
			if r.Rename != nil {
				a.Log.Error(renameFailed, "sink", r.Store, "id", r.Rename.Rename.RepoID, "from", r.Rename.Rename.From,
					"to", r.Rename.Rename.To, "err", r.Err, "resume", a.Resume)
				continue
			}
			m := r.Item.Migration
			a.Log.Error(migrationFailed, "sink", r.Store, "measurement", m.Measurement, "migration", m.ID,
				"err", r.Err, "resume", a.Resume)
		}
		out = append(out, failed...)
	}
	return out
}

// dropped is how one drop set's pass went.
type dropped struct {
	out Outcome
	err error
}

// renamed is the result of each rename chosen in a store, once every drop
// set of the store has been applied: it is recorded done only when every set
// that carried its rows was, since a rename's rows are in many tables and
// the record says none of them is left. One that failed before any set was
// made, in failed, is reported there.
func (a Applying) renamed(store string, items []Chosen, sets map[string]*dropSet, done map[string]dropped,
	failed []Result,
) []Result {
	var out []Result
	for _, c := range items {
		if c.Rename == nil || slices.ContainsFunc(failed, func(r Result) bool { return r.Rename == c.Rename }) {
			continue
		}
		key := c.Rename.Rename.Key()
		removed, asides, err := renameSets(key, sets, done)
		r := Result{Chosen: c, Err: err}
		if r.Err != nil {
			a.Log.Error(renameFailed, "sink", store, "id", c.Rename.Rename.RepoID, "from", c.Rename.Rename.From,
				"to", c.Rename.Rename.To, "err", r.Err, "resume", a.Resume)
			out = append(out, r)
			continue
		}
		rec := a.State.Stores[store]
		if rec == nil || rec.Destination != c.Destination {
			rec = &run.StoreRecord{Destination: c.Destination}
			a.State.Stores[store] = rec
		}
		r.Outcome = renameOutcome(c, removed, asides, sets)
		rec.MarkRenamed(key, settledWith(rec, key, renamedIn(c)), a.now())
		if err = a.Save(); err != nil {
			a.Log.Error("rename not recorded: the state file was not saved", "sink", store, "rename", key, "err", err)
		}
		a.Log.Info("rename applied", "sink", store, "id", c.Rename.Rename.RepoID, "from", c.Rename.Rename.From,
			"to", c.Rename.Rename.To, "did", r.Outcome.Did)
		out = append(out, r)
	}
	return out
}

// renamedIn is the measurements a chosen rename is looked for in, and settled
// in once applied: what the plan named, which a plan always does, and every
// one with a full_name tag for a choice made without one.
func renamedIn(c Chosen) []string {
	if len(c.Rename.In) > 0 {
		return c.Rename.In
	}
	return lookedIn(c.Rename.Rename)
}

// settledWith is what applying a rename settles it in: the measurements it
// was looked for in, and for a rename the record already held removed, every
// one outside relisted as well, which that earlier removal settled whatever
// its record names. A store that cannot be asked is handed relisted alone,
// and its record still names every measurement after.
func settledWith(rec *run.StoreRecord, key string, in []string) []string {
	if _, before := rec.Renames[key]; !before {
		return in
	}
	return append(slices.Clone(in), slices.DeleteFunc(Named(), func(m string) bool {
		return slices.Contains(relisted, m)
	})...)
}

// carryOwed is the measurements with a full_name tag that a refill still owed
// in the store writes back from a copy of its old rows, the old name's rows
// of a rename among them: none in a store no copy can be read back from,
// whose refill writes only what GitHub serves.
func (a Applying) carryOwed(store string, rec *run.StoreRecord) []string {
	if rec == nil || rec.Refill == nil || a.Rows[store] == nil {
		return nil
	}
	var out []string
	for _, id := range rec.Refill.Migrations {
		if m, ok := carriesNamed(id); ok && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// carriesNamed is the measurement a change writes back from a copy of its old
// rows once its refill is paid, when that measurement has a full_name tag,
// so that the copy holds a renamed repository's rows under its old name.
func carriesNamed(id string) (string, bool) { return carriesIn(id, Named()) }

// carriesIn is carriesNamed for the measurements a rename is looked for in,
// a repository's or an account's: the measurement the change writes back a
// copy of, when it is one of them.
func carriesIn(id string, looked []string) (string, bool) {
	m, known := registered(id)
	if !known || len(m.Carry) == 0 || !slices.Contains(looked, m.Measurement) {
		return "", false
	}
	return m.Measurement, true
}

// carryToCome fails a rename the plan found a carrying change pending for, in
// a store a copy can be read back from, when that change is still not applied
// there: this -migrate -yes did not apply it, held back or refused, so no
// refill of it is owed yet, and whatever applies it later writes the old
// name's rows of its copy back after the rename was recorded removed. Nil
// once every such change is applied.
func (a Applying) carryToCome(c Chosen) *Result {
	if len(c.Rename.Carries) == 0 || a.Rows[c.Store] == nil {
		return nil
	}
	rec := a.State.Stores[c.Store]
	if rec != nil && rec.Destination != c.Destination {
		rec = nil
	}
	var toCome []string
	for _, id := range c.Rename.Carries {
		if _, applied := appliedOn(rec, id); applied {
			continue
		}
		if m, ok := carriesNamed(id); ok && !slices.Contains(toCome, m) {
			toCome = append(toCome, m)
		}
	}
	if len(toCome) == 0 {
		return nil
	}
	slices.Sort(toCome)
	err := fmt.Errorf("%w: held back while the change of %s is pending in %s, since applying it writes the old "+
		"name's rows of its copy back; run -migrate -yes again once it is applied", teardown.ErrUntouched,
		quoted(toCome), c.Store)
	a.Log.Error(renameFailed, "sink", c.Store, "id", c.Rename.Rename.RepoID, "from", c.Rename.Rename.From,
		"to", c.Rename.Rename.To, "err", err, "resume", a.Resume)
	return &Result{Chosen: c, Err: err}
}

// renameSets is what the sets that carried a rename's rows did: the rows each
// removed, the copies kept, and every set that failed.
func renameSets(key string, sets map[string]*dropSet, done map[string]dropped) (removed map[string]int,
	asides []string, err error,
) {
	removed = map[string]int{}
	var errs []error
	for _, m := range slices.Sorted(maps.Keys(sets)) {
		switch {
		case !slices.Contains(sets[m].spec.Steps, key):
		case done[m].err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", m, done[m].err))
		default:
			if n := sets[m].named[key]; n > 0 {
				removed[m] = n
			}
			if done[m].out.Aside != "" {
				asides = append(asides, done[m].out.Aside)
			}
		}
	}
	return removed, asides, errors.Join(errs...)
}

// renameOutcome is what applying a rename did in one store.
func renameOutcome(c Chosen, removed map[string]int, asides []string, sets map[string]*dropSet) Outcome {
	rn := c.Rename.Rename
	if c.Store == "telegraf" {
		// The SQL file's block, not the bare DELETE: the store behind
		// Telegraf holds only some of the measurements, and a bare
		// statement against a table it never made fails, once per table.
		var commands []string
		for _, m := range slices.Sorted(maps.Keys(sets)) {
			if slices.Contains(sets[m].spec.Steps, rn.Key()) {
				if block, err := teardown.PruneBlock(m, []string{renameSQLOf(m, rn)}); err == nil && block != "" {
					commands = append(commands, block)
				}
			}
		}
		return Outcome{Did: "in the store behind Telegraf, remove the rows of " + rn.From + " that " + rn.To +
			" also holds, which in PostgreSQL is, a block per measurement that does nothing where the table is " +
			"not there:", Commands: commands}
	}
	if c.Store == "sql" {
		// An account's rename is looked for where its login is a tag, not
		// where a repository's name is.
		tagged := "full_name"
		if rn.Account() {
			tagged = "user or org"
		}
		return Outcome{Did: fmt.Sprintf("wrote into the file a DO block for each of the %d measurements with a "+
			"%s tag, which removes the rows of %s that %s also holds wherever the file is replayed",
			len(renamedIn(c)), tagged, rn.From, rn.To)}
	}
	if len(removed) == 0 {
		return Outcome{Did: "no row of " + rn.From + " was also stored under " + rn.To + " any more, so nothing " +
			"was removed"}
	}
	out := Outcome{Did: "removed " + removedSaid(rn, removed)}
	if len(asides) > 0 {
		out.Did += "; each table was kept as it was first: " + strings.Join(asides, ", ")
	}
	return out
}

// failedAll is every item failed for one reason.
func failedAll(items []Chosen, err error) []Result {
	out := make([]Result, len(items))
	for i, c := range items {
		out[i] = Result{Chosen: c, Err: err}
	}
	return out
}

// drop removes one drop set's rows and records each step it applied. The
// record follows the store's answer, unlike a clear's refill, which is owed
// before: a prune owes nothing afterwards, and one whose answer was lost is
// asked of the store again at the next -migrate, which finds what is left.
// A rewrite an earlier run left unfinished is finished instead, and records
// the steps its spool named.
func (a Applying) drop(ctx context.Context, store, destination string, p pruning, set *dropSet) ([]Result, dropped) {
	rec := a.State.Stores[store]
	if rec == nil || rec.Destination != destination {
		rec = &run.StoreRecord{Destination: destination}
		a.State.Stores[store] = rec
	}
	out, err := p.prune(ctx, set)
	if out.Kept != nil {
		rec.KeepAside(*out.Kept)
	}
	at := a.now()
	var resumed *teardown.ResumedError
	switch {
	case err == nil:
		for _, step := range set.spec.Steps {
			recordStep(rec, step, at)
		}
	case errors.As(err, &resumed):
		for _, step := range resumed.Steps {
			recordStep(rec, step, at)
		}
	}
	if saveErr := a.Save(); saveErr != nil {
		a.Log.Error("migration not recorded: the state file was not saved", "sink", store,
			"measurement", set.spec.Measurement, "steps", strings.Join(set.spec.Steps, ","), "err", saveErr)
	}
	results := make([]Result, 0, len(set.chosen)+len(set.rewrites))
	for _, c := range set.rewrites {
		results = append(results, a.writtenBack(store, c, out, err))
	}
	for _, c := range set.chosen {
		m := c.Item.Migration
		results = append(results, Result{Chosen: c, Outcome: out, Err: err})
		if err != nil {
			a.Log.Error(migrationFailed, "sink", store, "measurement", m.Measurement, "migration", m.ID,
				"err", err, "resume", a.Resume)
			continue
		}
		if a.Cleared != nil {
			a.Cleared(c)
		}
		a.Log.Info(migrationApplied, "sink", store, "measurement", m.Measurement, "migration", m.ID,
			"rows", set.named[m.ID], "did", out.Did, "aside", out.Aside)
	}
	return results, dropped{out: out, err: err}
}

// writtenBack is how a rewrite left unfinished went, which the pass of its
// table finishes before anything else (teardown.ResumedError): written back,
// whatever the steps it had recorded came to, it succeeded, and the steps are
// reported with the items they are of.
func (a Applying) writtenBack(store string, c Chosen, out Outcome, err error) Result {
	r := Result{Chosen: c, Outcome: out}
	var resumed *teardown.ResumedError
	switch {
	case errors.As(err, &resumed):
		r.Outcome.Did = "wrote back every row its spool held"
		if len(resumed.Steps) > 0 {
			r.Outcome.Did += ", which applied " + quoted(resumed.Steps)
		}
		if len(resumed.Unapplied) > 0 {
			r.Outcome.Did += fmt.Sprintf(", into a table it had not set aside, which still holds %d of the rows "+
				"it was to remove, so %s is pending still", resumed.Left, quoted(resumed.Unapplied))
		}
	case err != nil:
		r.Err = err
		a.Log.Error("rewrite not written back", "sink", store, "measurement", c.Rewrite, "err", err,
			"resume", a.Resume)
		return r
	default:
		// Finished between the plan and now, or never set the table aside:
		// the pass found no spool to write back.
		r.Outcome.Did = "nothing was left to write back"
	}
	a.Log.Info("rewrite written back", "sink", store, "measurement", c.Rewrite, "did", r.Outcome.Did)
	return r
}

// recordStep records one step of a drop set as applied in a store's record,
// a registry entry by its ID. A rename's key, run.Rename.Key, is not: its
// rows are in many tables, and it is recorded once every one of them is done
// (see renamed), which a set, or a rewrite resumed from a spool, cannot say.
// A step that names no entry, left in a spool by another release, is not
// recorded either.
func recordStep(rec *run.StoreRecord, step string, at time.Time) {
	if slices.ContainsFunc(Registry, func(m Migration) bool { return m.ID == step }) {
		rec.MarkApplied(step, at)
		return
	}
}

// stepsOf is how many rows each step of a set named, as a clause.
func (set *dropSet) stepsOf() string {
	parts := make([]string, 0, len(set.spec.Steps))
	for _, s := range set.spec.Steps {
		if n, counted := set.named[s]; counted {
			parts = append(parts, fmt.Sprintf("%s: %s", s, thousands(int64(n))))
		} else {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

// keptBy is the record of the copy a drop set's pass made, nil when it made
// none. It names every step, so that no refill is ever taken to depend on it.
func keptBy(set *dropSet, aside teardown.Aside) *run.Aside {
	if aside.Name == "" {
		return nil
	}
	return &run.Aside{
		Name: aside.Name, Measurement: set.spec.Measurement, Migration: strings.Join(set.spec.Steps, " "),
		At: aside.At, ByServer: aside.ByServer, Until: aside.Until, ForGood: aside.ForGood,
	}
}

// finder is the store's Finder, nil for one that cannot be asked.
func (c Clearing) finder() teardown.Finder {
	f, _ := c.Store.(teardown.Finder)
	return f
}

// prune removes the rows the set names, through the store's Pruner, which
// keeps a copy first.
func (c Clearing) prune(ctx context.Context, set *dropSet) (Outcome, error) {
	m := set.spec.Measurement
	pruner, ok := c.Store.(teardown.Pruner)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s cannot remove a chosen row", teardown.ErrUntouched, c.Store.Name())
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	aside, err := pruner.Prune(ctx, set.spec, now())
	out := Outcome{Aside: aside.Name, Kept: keptBy(set, aside)}
	if err != nil {
		return out, err
	}
	if c.Forget != nil {
		c.Forget(m)
	}
	n := len(set.spec.Drop)
	removed := fmt.Sprintf("removed the %s %s of %s named (%s)", thousands(int64(n)), plural(n, "row", "rows"), m,
		set.stepsOf())
	switch {
	case aside.Name == "":
		out.Did = "the store held no row of " + m + " to remove any more, so nothing was set aside"
	case aside.ByServer:
		out.Did = removed + "; InfluxDB keeps the table as it was as " + aside.Name + " until " +
			PurgedFrom(run.Aside{At: aside.At, ByServer: true, Until: aside.Until}).UTC().Format(timeLayout)
	default:
		out.Did = removed + "; the rows as they were are kept as " + aside.Name + ", which ghchronicle purges " +
			"once 24 hours have passed"
	}
	return out, nil
}

// finder is nil: the file cannot be asked what it was replayed into.
func (Dropping) finder() teardown.Finder { return nil }

// prune writes one DO block that removes, wherever the file is replayed, the
// rows each step's rule names there.
func (d Dropping) prune(_ context.Context, set *dropSet) (Outcome, error) {
	block, err := teardown.PruneBlock(set.spec.Measurement, set.deletes)
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: %w", teardown.ErrUntouched, err)
	}
	if block != "" {
		if written := d.Sink.Statement(block); written != nil {
			return Outcome{}, written
		}
	}
	return Outcome{Did: fmt.Sprintf("wrote into %s one DO block that removes, wherever the file is replayed, the "+
		"rows of %s %s (%s)", d.Path, set.spec.Measurement, plural(len(set.spec.Steps), "its step names",
		"its steps name"), set.stepsOf())}, nil
}

// finder is nil: whatever stands behind Telegraf, or holds Graphite's files,
// cannot be asked from here.
func (Instructions) finder() teardown.Finder { return nil }

// prune says what to run in the store behind Telegraf, and counts that as
// applied: -migrate -yes is the operator's word that it was run.
// A set with no statement to give is refused rather than recorded: the record
// would be the operator's word for something nobody was told to do.
func (Instructions) prune(_ context.Context, set *dropSet) (Outcome, error) {
	if len(set.deletes) == 0 {
		return Outcome{}, fmt.Errorf("%w: no statement removes the rows of %s %s", teardown.ErrUntouched,
			set.spec.Measurement, plural(len(set.spec.Steps), "this step names", "these steps name"))
	}
	return Outcome{
		Did: fmt.Sprintf("in the store behind Telegraf, remove the rows of %s %s (%s), which in PostgreSQL "+
			"is:", set.spec.Measurement, plural(len(set.spec.Steps), "this step names", "these steps name"),
			set.stepsOf()),
		Commands: set.deletes,
	}, nil
}

// settleFailure records what a failed item leaves: the copy a failed clear
// made, which only the record purges, and the refill, taken back when the
// store says it was left as it was and kept owed when it cannot say, since the
// store may have been cleared behind an answer that did not arrive.
func (a Applying) settleFailure(c Chosen, rec *run.StoreRecord, owedBefore *run.Refill, out Outcome, err error) {
	m := c.Item.Migration
	if out.Kept != nil {
		rec.KeepAside(*out.Kept)
	}
	switch {
	case errors.Is(err, teardown.ErrUntouched):
		rec.Refill = owedBefore
	case len(c.Item.Refill) > 0:
		a.Log.Warn("the store may have been cleared, so the refill stays owed", "sink", c.Store,
			"measurement", m.Measurement, "migration", m.ID, "families", strings.Join(c.Item.Refill, ","))
		if a.Cleared != nil {
			a.Cleared(c)
		}
	}
	a.save(c, m)
}

// save writes the state file after an item, and says when it could not.
func (a Applying) save(c Chosen, m Migration) {
	if err := a.Save(); err != nil {
		// A store that can be asked shows it cleared at the next start, a
		// store that cannot is asked to be cleared again; the refill owed
		// was saved before the store was touched.
		a.Log.Error("migration not recorded: the state file was not saved", "sink", c.Store,
			"migration", m.ID, "err", err)
	}
}

// now is the clock records are dated by.
func (a Applying) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Pending is every pending item of the plan in the order it prints them,
// split into what -migrate -yes applies and what it holds back: an item in a
// store that holds rows of accounts this configuration does not collect, or
// that could not say whose rows it holds, waits for -migrate-others, because
// set aside those rows come back only when whoever collects them reads them
// again.
func (p Plan) Pending(others bool) (apply, held []Chosen) {
	for _, st := range p.Stores {
		for _, it := range st.Items {
			if it.Status != Pending {
				continue
			}
			c := Chosen{Store: st.Name, Destination: st.Destination, Item: it}
			if !others && it.shared() {
				held = append(held, c)
				continue
			}
			apply = append(apply, c)
		}
		// Never held back: what goes is a row the new name holds the same
		// item of, whoever's it is.
		for _, ri := range st.Renames {
			if ri.Status == Pending {
				apply = append(apply, Chosen{Store: st.Name, Destination: st.Destination, Rename: &ri})
			}
		}
		// Never held back either: writing a spool back restores rows the
		// table held, and the server's copy of it does not stay.
		for _, u := range st.Unwritten {
			apply = append(apply, Chosen{Store: st.Name, Destination: st.Destination, Rewrite: u.Measurement})
		}
	}
	return apply, held
}

// shared says whether the item's store may hold rows of somebody else's: it
// does, or it could be asked and was not.
func (it Item) shared() bool {
	return len(it.Others) > 0 || it.Asked && !it.AccountsChecked
}

// Unreached is every store, and every item, the plan could not ask, one
// sentence each.
func (p Plan) Unreached() []string {
	var out []string
	for _, st := range p.Stores {
		if st.Err != nil {
			out = append(out, st.Name+" did not answer: "+oneLine(st.Err.Error()))
			continue
		}
		for _, it := range st.Items {
			if it.Status == Unreachable {
				out = append(out, fmt.Sprintf("%s did not answer about %s: %s", st.Name, it.Migration.ID,
					oneLine(it.Evidence)))
			}
		}
		for _, ri := range st.Renames {
			if ri.Status == Unreachable {
				out = append(out, fmt.Sprintf("%s: the %s was not settled: %s", st.Name, ri.Label(),
					oneLine(ri.Evidence)))
			}
		}
	}
	return out
}

// HeldBack is why -migrate -yes left an item for -migrate-others.
func (c Chosen) HeldBack() string {
	if len(c.Item.Others) > 0 {
		return fmt.Sprintf("it holds rows of %s, which this configuration does not collect",
			quoted(named(c.Item.Others, c.Item.Migration.Account)))
	}
	return firstOf(c.Item.Unchecked, "whose rows it holds could not be read")
}

// joinReasons is a list of reasons as one attribute.
func joinReasons(why []string) string { return strings.Join(why, "; ") }
