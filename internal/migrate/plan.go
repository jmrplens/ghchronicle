package migrate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// holdsNo opens the evidence of a store with no row of the measurement.
const holdsNo = "the store holds no "

// Status is what the planner found for one migration in one store.
type Status int

const (
	// NotNeeded: the store holds nothing of the old shape.
	NotNeeded Status = iota + 1
	// Pending: the store holds, or may hold, the old shape, and applying the
	// migration would bring it along.
	Pending
	// Applied: the state file records the migration as applied to this
	// store, and the store, where it can be asked, agrees.
	Applied
	// Frozen: the old shape is there and nothing this configuration runs
	// writes the measurement any more, so its rows are history.
	Frozen
	// Noted: the old rows are there and nothing can put them right, so the
	// plan says what they mean and changes nothing.
	Noted
	// Unreachable: the store did not answer, so nothing is known.
	Unreachable
)

// String is the word the plan prints in its status column.
func (s Status) String() string {
	switch s {
	case NotNeeded:
		return "not needed"
	case Pending:
		return "pending"
	case Applied:
		return "applied"
	case Frozen:
		return "frozen"
	case Noted:
		return "note"
	case Unreachable:
		return "unreachable"
	}
	return "unknown"
}

// Item is one migration in one store.
type Item struct {
	Migration Migration
	Status    Status
	// Evidence is what decided the status, as a sentence.
	Evidence string
	// Rows is how many rows the store holds of the measurement, -1 when it
	// was not counted. Oldest is when the earliest is dated.
	Rows   int64
	Oldest time.Time
	// Action is what applying would do to this store, and Commands what
	// somebody else has to run where ghchronicle cannot.
	Action   string
	Commands []string
	// Refill is the families that would read the measurement again, and
	// Since how far back; zero is no bound.
	Refill []string
	Since  time.Time
	// Lost is what a refill cannot bring back, one sentence each.
	Lost []string
	// Others is the accounts whose rows the store holds and this
	// configuration does not collect, the empty string for rows that name no
	// account, and AccountsChecked whether the store could be compared with
	// the configuration at all: a store that can be asked and was not is no
	// more known to be this configuration's alone than one that holds
	// somebody else's rows. Unchecked is why it was not.
	Others          []string
	AccountsChecked bool
	Unchecked       string
	// Recorded says the record settled the item and the store was not asked.
	// Asked says the store was asked, which is the only kind of store whose
	// rows can be told apart by account.
	Recorded bool
	Asked    bool
	// Safe says applying needs nobody's word: GitHub serves the whole
	// history, the old rows are set aside for at least 24 hours rather than
	// destroyed, and every row is this configuration's. Unsafe is why not.
	Safe   bool
	Unsafe []string
	// Unfinished says a move set the store's table aside and has not
	// written every row back yet: the store holds only rows at their own
	// instants, and what is missing is in the spool.
	Unfinished bool
	// unanswered says the store was asked which of its rows a move would
	// move and gave no answer: Undecided names the measurement.
	unanswered bool
	// Pruned is what a Prune entry's rule found among the rows the store
	// answered with, nil where no store was asked.
	Pruned *pruneFindings
	// provisional says a not needed holds for now only, so a start does not
	// record it: the store answered a start's narrower question, or kept rows
	// a later row of the same item can still come to replace.
	provisional bool
	// afterSettled says, of a Reshape entry that waits for a move, that the
	// plan found the move applied or not needed in the store.
	afterSettled bool
}

// StorePlan is one configured store and what the planner found in it.
type StorePlan struct {
	Name        string
	Destination string
	// Server is what the store said it is, for the stores that can be asked.
	Server string
	// Quiet is why nothing kept here ever needs a migration.
	Quiet string
	// Err is why the store could not be asked at all.
	Err   error
	Items []Item
	// Renames is every rename found, anywhere, and what this store holds of
	// each, after the registry's items.
	Renames []RenameItem
	// Kept is the copies of old rows a migration, a prune or a rename's
	// removal set aside here that nobody has purged yet: what undoing it
	// needs. -migrate asks the store, so a copy is here whether the state
	// file names it or not, and Unrecorded says, by the copy's name, which
	// it does not. Where the store keeps a copy for good, Stays says why and
	// what removes it.
	Kept       []run.Aside
	Unrecorded map[string]bool
	Stays      map[string]string
	// Owed is the history a migration cleared here and has not read back,
	// nil when there is none.
	Owed *run.Refill
	// Elsewhere is the records of the stores this sink pointed at before
	// that still owe a refill there, which nothing reads while it points
	// here.
	Elsewhere []*run.StoreRecord
	// Unwritten is every table of InfluxDB 3 that a prune's or a rename's
	// rewrite set aside and has not written back from its spool, whether or
	// not anything pending names it now: a rename found by a table that is
	// short of its rows is found no more, and the spool would otherwise wait
	// past the server's copy.
	Unwritten []Unwritten
}

// Unwritten is one table a rewrite left set aside, and why it is said so.
type Unwritten struct {
	Measurement, Evidence string
}

// Plan is every configured store and what this release would change in it.
type Plan struct {
	Release string
	// Notes are what the planner could not find out, said before the stores.
	Notes  []string
	Stores []StorePlan
}

// Count is how many items of the plan are in a status, renames included.
func (p Plan) Count(s Status) int {
	n := 0
	for _, st := range p.Stores {
		for _, it := range st.Items {
			if it.Status == s {
				n++
			}
		}
		for _, ri := range st.Renames {
			if ri.Status == s {
				n++
			}
		}
		if s == Pending {
			n += len(st.Unwritten)
		}
	}
	return n
}

// Input is what the planner reads. Nothing in it is written.
type Input struct {
	Config  *config.Config
	State   *run.State
	Release string
	Now     time.Time
	// Inspectors are the stores that can be asked; nil asks teardown for the
	// configuration's own.
	Inspectors []teardown.Inspector
	// Repos is every repository the configuration covers, owner/name, and
	// ReposKnown whether the list could be read at all. ReposWhy is why it
	// could not, for the plan to say.
	Repos      []string
	ReposKnown bool
	ReposWhy   string
	// LoadRepos, when set, reads the repository list the first time a store
	// needs it rather than before planning, and fills the three above. A
	// start whose stores hold nothing old then asks GitHub nothing for it.
	LoadRepos func(context.Context) ([]string, error)
	// TrustRecord settles a migration the record says was applied to a
	// store, found not needed there or noted there, without asking the store
	// again. A start sets it, so that once every store is settled a start
	// costs nothing; the dry run does not, because the store is the
	// authority and the dry run is where a reader asks it.
	TrustRecord bool
	// Resolve asks GitHub what each repository name is now, which is how a
	// rename's old name is checked before anything is removed under it, and
	// how a rename of somebody else's repository is found. Nil asks GitHub
	// nothing, which is what a start does.
	Resolve Resolver
	// Accounts asks GitHub which login a renamed account has now, by its id,
	// which is how an account rename is checked before anything is removed
	// under its old login. Nil asks GitHub nothing, which is what a start
	// does.
	Accounts AccountResolver
	// StoreTimeout bounds the questions put to each store. Zero is no bound.
	// A start sets one, so that a store that does not answer delays it by
	// that much and is then said to be unreachable.
	StoreTimeout time.Duration

	// repos is LoadRepos's answer, read once and shared by every store.
	repos *lazyRepos
}

// lazyRepos is the repository list read at most once.
type lazyRepos struct {
	load  func(context.Context) ([]string, error)
	asked bool
}

// list is the repository list and whether it is known, reading it the first
// time it is wanted.
func (in *Input) list(ctx context.Context) ([]string, bool) {
	if in.repos != nil && !in.repos.asked {
		in.repos.asked = true
		repos, err := in.repos.load(ctx)
		if err != nil {
			in.ReposWhy = err.Error()
		} else {
			in.Repos, in.ReposKnown = repos, true
		}
	}
	return in.Repos, in.ReposKnown
}

// Make plans every configured store. It only reads: the stores are asked
// questions, the state file is read as it is, and nothing is recorded.
func Make(ctx context.Context, in Input) Plan {
	return in.make(ctx)
}

// make is Make on a pointer, so that the repository list read for one store
// is there for the next.
func (in *Input) make(ctx context.Context) Plan {
	inspectors := in.Inspectors
	if inspectors == nil {
		inspectors = teardown.Inspectors(in.Config)
	}
	byName := map[string]teardown.Inspector{}
	for _, i := range inspectors {
		byName[i.Name()] = i
	}
	p := Plan{Release: in.Release}
	if in.LoadRepos != nil {
		in.repos = &lazyRepos{load: in.LoadRepos}
	}
	for _, st := range storesOf(in.Config) {
		p.Stores = append(p.Stores, in.plan(ctx, st, byName[st.name]))
	}
	in.renames(ctx, &p, byName)
	// After the stores, because a list read lazily is only known to be
	// missing once a store has wanted it; one nobody wanted is not a gap.
	if !in.ReposKnown && (in.repos == nil || in.repos.asked) {
		p.Notes = append(p.Notes, "the repository list was not read ("+firstOf(in.ReposWhy, "no reason given")+
			"), so rows of repositories this configuration no longer covers are not counted, and owners are "+
			"not compared with it")
	}
	return p
}

// plan is one store.
func (in *Input) plan(ctx context.Context, st store, asker teardown.Inspector) StorePlan {
	sp := StorePlan{Name: st.name, Destination: st.destination}
	if st.reach == untouched {
		sp.Quiet = st.quiet
		return sp
	}
	if rec := in.State.Stores[st.name]; rec != nil {
		if rec.Destination == st.destination {
			sp.Kept, sp.Owed = rec.SetAside, rec.Refill
		} else if rec.Refill != nil {
			sp.Elsewhere = append(sp.Elsewhere, rec)
		}
		for _, f := range rec.Former {
			if f.Refill != nil && f.Destination != st.destination {
				sp.Elsewhere = append(sp.Elsewhere, f)
			}
		}
	}
	if in.StoreTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.StoreTimeout)
		defer cancel()
	}
	settled := make([]*Item, len(Registry))
	open := 0
	for i, m := range Registry {
		if settled[i] = in.settledByRecord(st, m); settled[i] == nil {
			open++
		}
	}
	switch {
	case open == 0:
		// Every change is settled by the record, so the store is not asked
		// about any of them. The rename search after the registry's items
		// still asks it, at a start too, which server it is (one /ping or
		// version read, since InfluxDB 2 cannot be searched) and which ids
		// it holds under two names lately, both within one StoreTimeout.
	case st.reach == asked && asker == nil:
		sp.Err = fmt.Errorf("no way to ask %s was built", st.name)
		return sp
	case st.reach == asked:
		server, err := asker.Describe(ctx)
		if err != nil {
			sp.Err = err
			return sp
		}
		sp.Server = server
	}
	for i, m := range Registry {
		if settled[i] != nil {
			sp.Items = append(sp.Items, *settled[i])
			continue
		}
		sp.Items = append(sp.Items, in.item(ctx, st, asker, sp.Server, m))
	}
	markAfterSettled(sp.Items)
	if st.name == "influxdb" && st.reach == asked {
		sp.Unwritten = in.unwritten()
	}
	in.keptInStore(ctx, &sp, asker)
	return sp
}

// unwritten is every table a prune's or a rename's rewrite set aside in
// InfluxDB 3 and has not written back. A move's own spool is not here: the
// move's item finds it (teardown.WholeAsker) and finishing it is applying
// the move. A spool whose state cannot be read is here too, with why, since
// the table may be short of what it holds.
func (in *Input) unwritten() []Unwritten {
	if in.Config == nil {
		return nil
	}
	var out []Unwritten
	for _, m := range rewritten() {
		why, err := teardown.Unfinished(in.Config.RewriteFile(m), m)
		switch {
		case err != nil:
			out = append(out, Unwritten{Measurement: m, Evidence: err.Error()})
		case why != "":
			out = append(out, Unwritten{Measurement: m, Evidence: why})
		}
	}
	return out
}

// rewritten is every measurement a drop set can be made of, so every one a
// rewrite's spool can be about: each Prune entry's, and each with a
// full_name tag, whose rows a rename removes.
func rewritten() []string {
	out := Named()
	for _, m := range Registry {
		if m.Kind == Prune && !slices.Contains(out, m.Measurement) {
			out = append(out, m.Measurement)
		}
	}
	slices.Sort(out)
	return out
}

// unpurger is a store that can say which copies nothing will ever purge on
// its own: InfluxDB 3.
type unpurger interface {
	Unpurged(ctx context.Context, measurements []string) ([]teardown.Aside, error)
}

// lister is a store that can list the copies it holds of the measurements
// named, whatever set them aside: PostgreSQL, Elasticsearch and InfluxDB 3.
type lister interface {
	Asides(ctx context.Context, measurements []string) ([]teardown.Aside, error)
}

// keptInStore adds to what the plan says is kept aside every copy the store
// holds that the state file does not name, and says of each copy the store
// keeps for good why it stays. A rename's removal and a prune set aside
// tables of measurements no migration names, which a new state file never
// knew and the record of InfluxDB 3 forgets once the server's day is past.
// A store that does not answer leaves the list as the state file has it: the
// plan's own questions already say whether the store answers, and these only
// add to them. Only -migrate asks them, since only -migrate prints the list.
func (in *Input) keptInStore(ctx context.Context, sp *StorePlan, asker teardown.Inspector) {
	if asker == nil || sp.Server == "" || in.TrustRecord {
		return
	}
	kept := slices.Clone(sp.Kept)
	unrecorded := map[string]bool{}
	add := func(a run.Aside) int {
		k := slices.IndexFunc(kept, func(r run.Aside) bool { return r.Name == a.Name })
		if k < 0 {
			kept = append(kept, a)
			unrecorded[a.Name] = true
			k = len(kept) - 1
		}
		return k
	}
	if l, ok := asker.(lister); ok {
		if found, err := l.Asides(ctx, copied()); err == nil {
			for _, a := range found {
				add(run.Aside{
					Name: a.Name, Measurement: a.Measurement, At: a.At, ByServer: a.ByServer, Until: a.Until,
					Found: true,
				})
			}
		}
	}
	sp.Kept, sp.Unrecorded = kept, unrecorded
	u, ok := asker.(unpurger)
	if !ok {
		return
	}
	found, err := u.Unpurged(ctx, copied())
	if err != nil {
		return
	}
	stays := map[string]string{}
	for k := range kept {
		kept[k].ForGood = false
	}
	for _, a := range found {
		stays[a.Name] = a.Stays
		k := add(run.Aside{Name: a.Name, Measurement: a.Measurement, At: a.At, ByServer: true, Found: true})
		kept[k].ForGood = true
	}
	sp.Kept, sp.Stays = kept, stays
}

// settledByRecord is the item the record settles without asking the store,
// or nil. Only a start trusts the record this way, and only for a record
// kept for the store the sink points at now.
func (in *Input) settledByRecord(st store, m Migration) *Item {
	if !in.TrustRecord {
		return nil
	}
	rec := in.State.Stores[st.name]
	if rec == nil || rec.Destination != st.destination {
		return nil
	}
	it := &Item{Migration: m, Rows: -1, Recorded: true}
	if when, ok := rec.Applied[m.ID]; ok {
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
		return it
	}
	if when, ok := rec.NotNeeded[m.ID]; ok {
		it.Status, it.Evidence = NotNeeded, "found not needed on "+when.UTC().Format(time.DateOnly)
		return it
	}
	// A change nothing can apply is a note for good: what it says of the
	// store cannot change. Any other change noted was frozen, which lasts
	// only as long as its families are off, so the store is asked again.
	if when, ok := rec.Noted[m.ID]; ok && m.noteOnly() {
		it.Status, it.Evidence = Noted, "noted on "+when.UTC().Format(time.DateOnly)
		return it
	}
	return nil
}

// item is one migration in one store: first whether the old shape is there,
// then what would be done about it.
func (in *Input) item(ctx context.Context, st store, asker teardown.Inspector, server string, m Migration) Item {
	it := Item{Migration: m, Rows: -1, Asked: st.reach == asked}
	rec := in.State.Stores[st.name]
	// A record kept for another destination is about another store, and a
	// sink pointed at a store the state file has no history of cannot say
	// who wrote it first.
	retargeted := rec != nil && rec.Destination != st.destination
	if retargeted {
		rec = nil
	}
	var held bool
	switch {
	case m.Kind == Instant:
		held = in.instant(ctx, &it, st, asker, server, rec)
	case m.Kind == Prune:
		held = in.prune(ctx, &it, st, asker, server, rec, retargeted)
	case m.Kind == Reshape:
		held = in.reshape(ctx, &it, st, asker, server, rec)
	case st.reach == asked:
		held = in.ask(ctx, &it, asker, rec)
	default:
		held = in.recall(&it, st, rec, retargeted)
	}
	if held {
		in.decide(ctx, &it, st, asker, server)
	}
	return it
}

// ask lets the store decide. It reports whether the old shape is there, and
// otherwise settles the item.
func (in *Input) ask(ctx context.Context, it *Item, asker teardown.Inspector, rec *run.StoreRecord) bool {
	m := it.Migration
	shape, err := asker.Shape(ctx, m.Measurement, m.OldTags)
	if err != nil {
		it.Status, it.Evidence = Unreachable, err.Error()
		return false
	}
	it.Rows, it.Oldest = shape.Rows, shape.Oldest
	when, applied := appliedOn(rec, m.ID)
	if !applied && asker.Name() == "influxdb" {
		// A table a prune's or a rename's rewrite set aside answers without
		// what its spool holds, and would be found, and recorded by a
		// start, not to need a change its spool may still need.
		why, failed := unfinishedRewrite(in.Config, m.Measurement)
		switch {
		case failed != nil:
			it.Status, it.Evidence = Unreachable, failed.Error()
			return false
		case why != "":
			it.Status, it.Evidence = Unreachable, why+"; the table is asked again once -migrate -yes has written it back"
			return false
		}
	}
	switch {
	case m.Kind == Value:
		return in.heldValue(it, rec, shape)
	case len(shape.Old) > 0:
		it.Evidence = fmt.Sprintf("rows of %s carry %s as %s%s", m.Measurement, quoted(shape.Old),
			plural(len(shape.Old), "a tag", "tags"), span(shape))
		if applied {
			it.Evidence += fmt.Sprintf("; the state file records it as applied on %s, and the old shape is back",
				when.UTC().Format(time.DateOnly))
		}
		return true
	case applied:
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
	case !shape.Exists:
		it.Status, it.Evidence = NotNeeded, holdsNo+m.Measurement
	default:
		it.Status, it.Evidence = NotNeeded, fmt.Sprintf("no row of %s carries %s", m.Measurement, orList(m.OldTags))
	}
	return false
}

// instant decides whether a store holds rows a move would move: rows dated on
// a whole second that carry an id. Graphite cannot hold one apart, a store
// that cannot be asked is decided by its record as any other change is, and
// InfluxDB 2, which keeps no copy of a table and cannot move a row, is only
// spoken about.
func (in *Input) instant(ctx context.Context, it *Item, st store, asker teardown.Inspector, server string,
	rec *run.StoreRecord,
) bool {
	m := it.Migration
	switch {
	case st.name == "graphite":
		it.Status, it.Evidence = NotNeeded, "a path holds one value a second, so a row moved inside its second "+
			"lands where it was"
		return false
	case st.reach != asked:
		return recallMove(it, rec)
	case isInfluxDB2(server):
		it.Status, it.Evidence = Noted, "InfluxDB 2 keeps no copy of a table and has no way to move a row"
		it.Action = "nothing is changed: it keeps receiving each run and job at its second, as before, so the " +
			"items of one second stay one row there"
		return false
	}
	asks, ok := asker.(teardown.WholeAsker)
	if !ok {
		it.Status, it.Evidence = Unreachable, "this store cannot be asked which of its rows a move would move"
		return false
	}
	when, applied := appliedOn(rec, m.ID)
	if st.name == "influxdb" && in.Config != nil {
		// Whole reads the move's own spool. A prune's, a rename's or a
		// reshape's rewrite of the same table that set it aside leaves it
		// short, or missing, and the rows its spool still holds come back
		// where they were, on the second where nothing moved them: read as
		// holding no row to move, a start would record the move not needed
		// and send each item at its own instant beside them.
		why, err := otherRewrite(in.Config, m.Measurement)
		switch {
		case err != nil:
			it.Status, it.Evidence, it.unanswered = Unreachable, err.Error(), true
			return false
		case why != "" && applied:
			it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)+"; "+why
			return false
		case why != "":
			it.Evidence, it.provisional = why+"; -migrate -yes writes it back first, and moves the table once it has", true
			return true
		}
	}
	w, err := asks.Whole(ctx, m.spec(in.Config))
	if err != nil {
		it.Status, it.Evidence, it.unanswered = Unreachable, err.Error(), true
		return false
	}
	switch {
	case w.Unfinished != "":
		it.Evidence, it.Unfinished = w.Unfinished, true
		return true
	case !w.Exists:
		it.Status, it.Evidence = NotNeeded, holdsNo+m.Measurement
	case w.Movable:
		it.Evidence = fmt.Sprintf("rows of %s dated on a whole second carry %s%s", m.Measurement,
			orList(m.idFields()), unmovable(w))
		if applied {
			it.Evidence += fmt.Sprintf("; the state file records the move as applied on %s, and rows on the "+
				"second are back, written by a release before %s", when.UTC().Format(time.DateOnly), m.Release)
		}
		return true
	case applied:
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
	default:
		it.Status, it.Evidence = NotNeeded, fmt.Sprintf("no row of %s dated on a whole second carries %s%s",
			m.Measurement, orList(m.idFields()), unmovable(w))
	}
	return false
}

// recallMove decides a move in a store that cannot be asked, the SQL file and
// Telegraf: only the record of the move applied there says the store holds no
// run or job on the second. Unlike a change of tags, the release that first
// wrote the sink says nothing here, and neither does a new state file: what
// the file is replayed into, or what Telegraf feeds, may be a store 2.9.0
// wrote, and the Action starts every run on a new state file and a new file,
// so taking either as moved doubled every run it read again in a store
// nobody had moved.
func recallMove(it *Item, rec *run.StoreRecord) bool {
	m := it.Migration
	if when, applied := appliedOn(rec, m.ID); applied {
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
		return false
	}
	it.Evidence = "this store cannot be asked, and what it is replayed into or feeds may hold " + m.Measurement +
		" on the second whoever first wrote it: only the move recorded as applied says otherwise"
	return true
}

// prune decides whether a store holds rows a Prune entry's rule removes. A
// store that can be asked answers with the rows of every candidate item, and
// the rule, the same for every store, judges them here. The SQL file and
// Telegraf are decided by the record of the prune applied there, as a move
// is, and for the same reason. Graphite and InfluxDB 2 remove no chosen row,
// so there it is only spoken about.
//
// A start asks Elasticsearch only for the runs with a row waiting for
// approval, which never walks the index; whatever else the rule finds there,
// -migrate finds.
func (in *Input) prune(ctx context.Context, it *Item, st store, asker teardown.Inspector, server string,
	rec *run.StoreRecord, retargeted bool,
) bool {
	m := it.Migration
	rule := pruneRules[m.Rule]
	switch {
	case st.prunes == noted:
		// A store this release first wrote holds nothing it never writes,
		// and the record says who did, as for any change of a store that
		// cannot be asked.
		if in.recall(it, st, rec, retargeted) {
			it.Status, it.Evidence = Noted, it.Evidence+"; "+st.pruneNote
			it.Action = "nothing is changed: the rows of " + m.Measurement + " " + rule.what + " stay where they are"
		}
		return false
	case st.reach != asked:
		return recallPrune(it, rec)
	case isInfluxDB2(server):
		it.Status, it.Evidence = Noted, "InfluxDB 2's delete takes a tag predicate but not the existence of another "+
			"row, so it cannot remove only the rows another one replaces"
		it.Action = "nothing is changed: the rows of " + m.Measurement + " " + rule.what + " stay where they are"
		return false
	}
	finder, ok := asker.(teardown.Finder)
	if !ok || rule.decide == nil {
		it.Status, it.Evidence = Unreachable, "this store cannot be asked which of its rows a later row replaces"
		return false
	}
	if st.name == "influxdb" {
		// A rewrite stopped after the table was set aside leaves it missing
		// every row its spool has not written back, so the table answers
		// short and would be found not needed, and recorded so by a start,
		// while only -migrate -yes writes the spool back.
		why, err := unfinishedRewrite(in.Config, m.Measurement)
		switch {
		case err != nil:
			it.Status, it.Evidence = Unreachable, err.Error()
			return false
		case why != "":
			it.Evidence, it.provisional = why+"; -migrate -yes writes it back first", true
			return true
		}
	}
	read, partial := finder.Superseded, false
	if w, waits := asker.(teardown.Waiter); waits && in.TrustRecord {
		read, partial = w.Waiting, true
	}
	rows, err := read(ctx, m.Measurement)
	if err != nil {
		it.Status, it.Evidence = Unreachable, err.Error()
		return false
	}
	found := rule.decide(rows)
	it.Pruned = &found
	// A run kept waiting for approval is replaced once it ends and this
	// release writes its end, so a store that keeps one is asked again at
	// every start, as is one asked the narrower question.
	it.provisional = partial || len(found.Kept) > 0
	when, applied := appliedOn(rec, m.ID)
	switch {
	case len(found.Pruned) > 0:
		it.Evidence = found.said(m.Measurement)
		if applied {
			// -migrate reopens it: what 2.11.0 writes can make a row stored
			// before it one a later row replaces, as a run waiting at the
			// upgrade that is closed afterwards.
			it.Evidence += fmt.Sprintf("; the state file records it as applied on %s, and rows a later row "+
				"replaces are there again", when.UTC().Format(time.DateOnly))
		}
		return true
	case applied:
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)+found.keptSaid()+
			found.unknownSaid()
	default:
		it.Status, it.Evidence = NotNeeded, "no row of "+m.Measurement+" is replaced by a later row of the same "+
			"run"+found.keptSaid()+found.unknownSaid()
		if partial {
			it.Evidence += "; a start asks only about runs with a row waiting for approval, and -migrate also " +
				"looks for a run stored at two ends"
		}
	}
	return false
}

// unfinishedRewrite says why InfluxDB 3's table of the measurement is short of
// rows: a prune's rewrite, a move or a reshape set it aside and has not
// written all of its spool back. Empty when none did, or there is no state
// file to spool beside.
func unfinishedRewrite(cfg *config.Config, measurement string) (string, error) {
	if cfg == nil {
		return "", nil
	}
	for _, spool := range []string{cfg.RewriteFile(measurement), cfg.MoveFile(measurement), cfg.ReshapeFile(measurement)} {
		if why, err := teardown.Unfinished(spool, measurement); err != nil || why != "" {
			return why, err
		}
	}
	return "", nil
}

// otherRewrite says why InfluxDB 3's table of the measurement is short of the
// rows a rewrite other than a move set aside: a prune's, a rename's or a
// reshape's.
func otherRewrite(cfg *config.Config, measurement string) (string, error) {
	for _, spool := range []string{cfg.RewriteFile(measurement), cfg.ReshapeFile(measurement)} {
		if why, err := teardown.Unfinished(spool, measurement); err != nil || why != "" {
			return why, err
		}
	}
	return "", nil
}

// rewritesWaiting is, of the measurements named, those whose InfluxDB 3
// table a rewrite set aside and has not written back, and why for each.
func rewritesWaiting(cfg *config.Config, measurements []string) (waiting, why []string, err error) {
	for _, m := range measurements {
		said, failed := unfinishedRewrite(cfg, m)
		if failed != nil {
			return nil, nil, failed
		}
		if said != "" {
			waiting, why = append(waiting, m), append(why, said)
		}
	}
	return waiting, why, nil
}

// recallPrune decides a prune in a store that cannot be asked, the SQL file
// and Telegraf, as recallMove decides a move: what the file is replayed into,
// or what Telegraf feeds, may be a store an earlier release wrote, whoever
// first wrote the sink, so only the record of the prune applied there says it
// holds no row the rule removes.
func recallPrune(it *Item, rec *run.StoreRecord) bool {
	m := it.Migration
	if when, applied := appliedOn(rec, m.ID); applied {
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
		return false
	}
	it.Evidence = "this store cannot be asked, and what it is replayed into or feeds may hold " +
		"rows of " + m.Measurement + " " + pruneRules[m.Rule].what + ", whoever first wrote it: only the prune recorded " +
		"as applied says otherwise"
	return true
}

// unmovable is the rows a move leaves where they are, as the tail of a
// sentence: none carries an id to take an instant from.
func unmovable(w teardown.Whole) string {
	if w.Unmovable <= 0 {
		return ""
	}
	return fmt.Sprintf("; %d %s on a whole second carry none and stay where they are", w.Unmovable,
		plural(int(w.Unmovable), "row", "rows"))
}

// heldValue decides a Value change in a store that can be asked: its rows
// cannot be told apart, so the record of what first wrote the store is the
// only thing that can say none of them is older than the change.
func (in *Input) heldValue(it *Item, rec *run.StoreRecord, shape teardown.Shape) bool {
	m := it.Migration
	switch {
	case !shape.Exists:
		it.Status, it.Evidence = NotNeeded, holdsNo+m.Measurement
	case rec != nil && m.writtenBy(rec.FirstWrittenBy):
		it.Status, it.Evidence = NotNeeded, "first written by "+rec.FirstWrittenBy
	case rec == nil && in.State.Fresh():
		it.Status, it.Evidence = NotNeeded, "the state file is new, so this release is the first to write here"
	default:
		it.Evidence = fmt.Sprintf("the store holds %s%s", m.Measurement, span(shape))
		return true
	}
	return false
}

// recall lets the record decide, for a store that cannot be asked. It
// reports whether the old shape may be there, and otherwise settles the item.
func (in *Input) recall(it *Item, st store, rec *run.StoreRecord, retargeted bool) bool {
	m := it.Migration
	if when, applied := appliedOn(rec, m.ID); applied {
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
		return false
	}
	switch {
	case m.Release == PreRelease:
		it.Status, it.Evidence = NotNeeded, "no release wrote this shape, and only a store that can be "+
			"asked could show one a build before 1.0.0 left"
	case st.fresh:
		it.Status, it.Evidence = NotNeeded, "nothing has written this file yet"
	case rec != nil && rec.FirstWrittenBy != "" && m.writtenBy(rec.FirstWrittenBy):
		it.Status, it.Evidence = NotNeeded, "first written by "+rec.FirstWrittenBy
	case rec == nil && !retargeted && (in.State.Fresh() || len(in.State.Stores) > 0):
		// A state file that keeps records and has none for this sink was
		// written by a release that keeps them, so the sink is new since.
		it.Status, it.Evidence = NotNeeded, "this release is the first to write here"
	case rec != nil && rec.FirstWrittenBy != "":
		it.Evidence = fmt.Sprintf("first written by %s, before %s", rec.FirstWrittenBy, m.Release)
		return true
	default:
		it.Evidence = fmt.Sprintf("written before the state file kept a record of which release first "+
			"wrote it, so it may hold rows written before %s; this store cannot be asked", m.Release)
		return true
	}
	return false
}

// decide is what would be done about an old shape that is there.
func (in *Input) decide(ctx context.Context, it *Item, st store, asker teardown.Inspector, server string) {
	m := it.Migration
	on, off := in.families(m)
	// A move or a reshape that set the table aside and has not written it
	// back is finished whatever writes the measurement now: the table is
	// short of what its spool holds.
	freezes := !it.Unfinished
	switch {
	case freezes && slices.Contains(st.exclude, m.Measurement):
		it.Status, it.Action = Frozen, "this sink is told not to write "+m.Measurement+
			", so its rows are history and are left as they are"
		return
	case freezes && len(on) == 0:
		it.Status, it.Action = Frozen, fmt.Sprintf("nothing this configuration runs writes %s any more "+
			"(%s off), so its rows are history and are left as they are", m.Measurement, quoted(off))
		return
	case m.Kind == Instant:
		// Every row is moved where it is, whoever's it is and whatever
		// repository it names, so nothing is read again, nothing is lost and
		// nobody else's rows are held back for. And never on its own: the
		// store's rows are the only source of the history GitHub no longer
		// serves, so only -migrate -yes, which is somebody's word, moves them.
		it.Status = Pending
		it.Action = moveAction(st, server, m)
		it.AccountsChecked = true
		it.Unsafe = []string{movedOnlyByYes}
		return
	case m.Kind == Prune:
		// Before Reach, which would make it a note: a prune reads nothing
		// again, so how much GitHub serves is no bound on it. Each row it
		// removes is replaced by a row of the same item in the same store,
		// whoever's, so nobody's rows are held back for either. Never on its
		// own, for the reason a move never is.
		it.Status = Pending
		it.Action, it.Commands = pruneAction(in.Config, st, server, m)
		it.AccountsChecked = true
		it.Unsafe = []string{prunedOnlyByYes}
		return
	case m.Kind == Reshape:
		// Before Reach, which would make it a note, as for a prune: a
		// reshape reads nothing again and rewrites every row where it is,
		// whoever's. Never on its own, for the reason a move never is.
		it.Status = Pending
		it.Action, it.Commands = reshapeAction(in.Config, st, server, m)
		if m.After != "" && !it.Unfinished && !in.moveSettledIn(st, m.After) {
			it.Action += "; it waits for " + m.After + ", which -migrate -yes applies first, and is applied in the " +
				"same run once that move is"
		}
		it.AccountsChecked = true
		it.Unsafe = []string{reshapedOnlyByYes}
		return
	case m.Kind == Value:
		it.Status, it.Action = Noted, "nothing is changed"
		return
	case m.Reach == Current:
		it.Status, it.Action = Noted, "nothing is changed: GitHub serves only today's state, so a drop "+
			"would lose history nothing can read again"
		return
	}
	it.Status = Pending
	it.Action, it.Commands = action(st, server, m)
	if st.name != "telegraf" {
		it.Refill = on
	}
	for _, f := range off {
		it.Lost = append(it.Lost, fmt.Sprintf("the rows %s wrote: this configuration does not run it", f))
	}
	// Bounded by the oldest row the store held, which a store that can be
	// asked says: the set-aside takes every row back to it, and a bound
	// later than it would lose the difference for good. A store that cannot
	// be asked, and one that would not count its rows, cannot say how far
	// back its rows go, and what applying takes there is every row whatever
	// its date, so the refill has no bound. backfill.since is a bound on
	// what a backfill reaches and not on what a store holds: bounded by it,
	// a SQL file or a Graphite kept longer lost every row dated before it,
	// and the plan did not say so.
	if st.reach == asked {
		it.Since = dayOf(it.Oldest)
		in.whose(ctx, it, st, asker)
	}
	it.Unsafe = unsafe(st, server, it)
	it.Safe = len(it.Unsafe) == 0
}

// families splits a migration's families into the ones this configuration
// runs and the ones it has switched off.
func (in *Input) families(m Migration) (on, off []string) {
	for _, f := range m.Families {
		if _, enabled := in.Config.Interval(f); enabled {
			on = append(on, f)
		} else {
			off = append(off, f)
		}
	}
	return on, off
}

// whose reads which accounts and repositories the store holds rows of, and
// records whether that could be compared with this configuration.
//
// Any family of the migration that reads per repository makes the
// repository a row belongs to a question: such a row comes back only while
// its repository is covered. An account-wide family beside it reads again
// the rows the account wrote, wherever they are, so those are left out of
// the question, by the tag that names who wrote a row. Without that,
// gh_discussion_comment, written by discussions and by outbound, was never
// asked about its repositories at all, and a store holding other people's
// comments on a repository no longer covered was set aside as safe.
//
// The tag that names who wrote a row is asked under the name the store holds
// it as: a pinned entry names the tags of its own release, and in a store
// where a later reshape made that tag a field, the field is what holds it.
func (in *Input) whose(ctx context.Context, it *Item, st store, asker teardown.Inspector) {
	m := it.Migration
	user := in.Config.Targets.User
	questions := []teardown.Distinct{{Tag: m.Account}}
	perRepo := slices.ContainsFunc(m.Families, run.PerRepository)
	if perRepo {
		repo := teardown.Distinct{Tag: "full_name"}
		if m.Author != "" {
			rec := in.State.Stores[st.name]
			if rec != nil && rec.Destination != st.destination {
				rec = nil
			}
			repo.ExceptTag, repo.Except = askedAs(rec, m.Measurement, m.Author), user
		}
		questions = append(questions, repo)
	}
	spread, err := asker.Spread(ctx, m.Measurement, questions)
	if err != nil {
		unchecked(it, "whose rows these are could not be read: "+err.Error())
		return
	}
	if perRepo && !in.covered(ctx, it, spread) {
		return
	}
	if why, unread := spread.Unread[m.Account]; unread {
		unchecked(it, "whose rows these are could not be read: "+why)
		return
	}
	mine, known := in.accountsOf(ctx, m.Account)
	if !known {
		unchecked(it, "the repository list could not be read, so the owners its rows carry were not compared "+
			"with the ones this configuration collects")
		return
	}
	it.Others = missingFrom(spread.Values[m.Account], mine)
	it.AccountsChecked = true
}

// covered compares the repositories the store's rows belong to with the ones
// the configuration covers, and says whether it could.
func (in *Input) covered(ctx context.Context, it *Item, spread teardown.Spread) bool {
	m := it.Migration
	if why, unread := spread.Unread["full_name"]; unread {
		unchecked(it, "which repositories its rows belong to could not be read: "+why)
		return false
	}
	repos, known := in.list(ctx)
	if !known {
		unchecked(it, "the repository list could not be read, so the repositories its rows belong to were not "+
			"compared with the ones this configuration covers")
		return false
	}
	gone := missingFrom(spread.Values["full_name"], repos)
	if len(gone) == 0 {
		return true
	}
	lost := fmt.Sprintf("the rows of %d %s this configuration no longer covers", len(gone),
		plural(len(gone), "repository", "repositories"))
	if user := in.Config.Targets.User; m.Author != "" && user != "" {
		lost += ", other than the ones " + user + " wrote, which " +
			quoted(slices.DeleteFunc(slices.Clone(m.Families), run.PerRepository)) + " reads again wherever they are"
	}
	it.Lost = append(it.Lost, lost+": "+sample(named(gone, "full_name")))
	return true
}

// unchecked records why the store could not be compared with the
// configuration, which makes the item need somebody's word.
func unchecked(it *Item, why string) {
	it.Unchecked = why
	it.Unsafe = append(it.Unsafe, why)
}

// accountsOf is every value of an account tag that this configuration's own
// rows carry, and whether that is known.
//
// A configuration with no targets.user, one of organizations or repositories
// alone, writes the empty user on its rows: the per-repository families still
// run and name nobody. The empty value is then its own, and a user any row
// names is somebody else's. With a user, a row with none is somebody else's:
// another configuration's that collects organizations alone.
//
// The organizations are this configuration's under `user` as well: the
// profile family writes each one's packages and versions with `user` naming
// the organization that owns them, and without it a store holding one would
// read as shared with another configuration and never be brought along on
// its own. No other family writes an organization's login there.
func (in *Input) accountsOf(ctx context.Context, tag string) ([]string, bool) {
	t := in.Config.Targets
	out := []string{t.User}
	if tag == "user" {
		return append(out, t.Orgs...), true
	}
	repos, known := in.list(ctx)
	out = append(out, t.Orgs...)
	for _, full := range slices.Concat(t.Repos, repos) {
		owner, _, _ := strings.Cut(full, "/")
		out = append(out, owner)
	}
	return slices.DeleteFunc(out, func(v string) bool { return v == "" }), known
}

// unsafe is every reason the migration needs somebody's word before it is
// applied: the ones whose already found, and the ones the store and the
// comparison give.
func unsafe(st store, server string, it *Item) []string {
	var why []string
	if reason := destroys(st, server); reason != "" {
		why = append(why, reason)
	}
	if len(it.Others) > 0 {
		why = append(why, fmt.Sprintf("it holds rows of %s, which this configuration does not collect; "+
			"set aside, they come back only when the configuration that collects them reads them again",
			quoted(named(it.Others, it.Migration.Account))))
	}
	// Whatever the store: a row the refill does not bring back is a row lost
	// once the set-aside goes, which is exactly what applying on its own
	// must never do.
	if len(it.Lost) > 0 {
		why = append(why, "reading it again does not bring back every row it holds (see not coming back), "+
			"and those are gone once the set-aside is purged")
	}
	return append(it.Unsafe, why...)
}

// destroys is why applying to this store is more than a set-aside, or empty
// when it is one.
func destroys(st store, server string) string {
	switch st.name {
	case "influxdb":
		if isInfluxDB2(server) {
			return "InfluxDB 2 can only delete the rows, and the delete is final"
		}
		return ""
	case "postgres", "elasticsearch":
		return ""
	case "sql":
		return "the DROP reaches whatever the file is replayed into, where nothing is kept aside"
	case "graphite":
		return "only whoever runs the Graphite host can remove its files"
	case "telegraf":
		return "ghchronicle cannot reach the store behind Telegraf"
	}
	return "this store keeps nothing aside"
}

// action is what applying would do to one store, and what somebody else has
// to run where ghchronicle cannot.
func action(st store, server string, m Migration) (what string, commands []string) {
	switch st.name {
	case "influxdb":
		if isInfluxDB2(server) {
			return "delete every row of " + m.Measurement + ": InfluxDB 2 keeps no table aside, so the delete is final", nil
		}
		if teardown.KeepsForGood(server) && st.influx != nil {
			stay := teardown.InfluxStay(server, st.influx, m.Measurement+"-<time>")
			return "set aside for good: InfluxDB renames the table " + m.Measurement + "-<time> and keeps it " +
				"queryable; " + stay.Why + ". " + stay.How + ":", []string{stay.Command}
		}
		return "set aside: InfluxDB renames the table " + m.Measurement + "-<time> and keeps it queryable " +
			"until it purges it itself, 72 hours later by default", nil
	case "postgres":
		return "set aside: the table is renamed " + m.Measurement + "-<time>, and dropped 24 hours later", nil
	case "elasticsearch":
		return "set aside: the index takes no more writes, is cloned to an index named after it and the time, " +
			"and is deleted; the clone is deleted 24 hours later", nil
	case "sql":
		return `write DROP TABLE IF EXISTS "` + m.Measurement + `"; into the file, ahead of the rows read again`, nil
	case "graphite":
		return "on the Graphite host, remove the old paths, " + deeper(len(m.OldTags)) + " than the new ones:",
			graphiteCommands(st, m)
	case "telegraf":
		return "drop " + m.Measurement + " in the store behind Telegraf, then read " + quoted(m.Families) +
			" again through it with -backfill -families " + strings.Join(m.Families, ","), nil
	}
	return "", nil
}

// movedOnlyByYes is why a start never moves a store's rows on its own.
const movedOnlyByYes = "a move is applied only by -migrate -yes: the store's own rows are the only source " +
	"of the runs and jobs GitHub no longer serves, so nothing moves them unasked"

// moveAction is what -migrate -yes does to move one store's rows to their own
// instants, and what somebody else has to do where ghchronicle cannot.
func moveAction(st store, server string, m Migration) string {
	switch st.name {
	case "influxdb":
		return "move: every row of " + m.Measurement + " is first written, at its own instant, to a file " +
			"beside the state file, a day at a time, newest first, each day held to the rows the server counts " +
			"in it; then the table is set aside, which InfluxDB keeps " + influxKeeps(server) + ", and the file " +
			"is written back and each day's rows counted again before it is removed. A stop after the file is " +
			"written resumes from it at the next -migrate -yes"
	case "postgres":
		return "move in place: one transaction inserts each row of " + m.Measurement + " dated on a whole second " +
			"at its own instant and deletes the row it came from; a copy of the table is kept for 24 hours"
	case "elasticsearch":
		return "move: the index is cloned, kept for 24 hours, and each document of " + m.Measurement + " dated " +
			"on a whole second is written at its own instant before the one it came from is deleted"
	case "sql":
		return "write into the file, in one transaction, the statements that move every row of " + m.Measurement +
			" dated on a whole second to its own instant"
	case "telegraf":
		return "nothing is sent: move every row of " + m.Measurement + " dated on a whole second in the store " +
			"behind Telegraf to the instant ghchronicle gives it (its second plus 1 ms and " + m.Moved +
			" modulo 999,000 microseconds), then apply this to record it; from then on Telegraf is sent each " +
			"item at its own instant"
	}
	return ""
}

// prunedOnlyByYes is why a start never prunes a store's rows on its own.
const prunedOnlyByYes = "a prune rewrites the table, and only -migrate -yes applies one: the store's own rows " +
	"are the only copy of the runs GitHub no longer serves, so nothing removes any unasked"

// pruneAction is what -migrate -yes does to remove the rows a prune names
// from one store, and what somebody else has to run where ghchronicle cannot.
// Every reason one -migrate -yes has to remove rows of a measurement in a
// store goes into one pass, so the table is set aside at most once.
func pruneAction(cfg *config.Config, st store, server string, m Migration) (what string, commands []string) {
	rule := pruneRules[m.Rule]
	switch st.name {
	case "influxdb":
		spool := "a file beside the state file"
		if cfg != nil && cfg.RewriteFile(m.Measurement) != "" {
			spool = cfg.RewriteFile(m.Measurement)
		}
		return "remove: every other row of " + m.Measurement + " is first written to " + spool + ", a day at a " +
			"time, each day held to the rows the server counts in it; then the table is set aside, which InfluxDB " +
			"keeps " + influxKeeps(server) + ", the file is written back and the rows removed are asked for again " +
			"before it is removed. A stop after the file is written resumes from it at the next -migrate -yes", nil
	case "postgres":
		return "remove in place: one transaction copies the table, kept for 24 hours, and deletes each row named " +
			"by its time and every column of its key", nil
	case "elasticsearch":
		return "remove: the index is cloned, kept for 24 hours, and each document named is deleted by the _id " +
			"it was read with", nil
	case "sql":
		return "write into the file one DO block that deletes the rows of " + m.Measurement + " " + rule.what +
			" wherever the file is replayed, as the rule reads in SQL", nil
	case "telegraf":
		said := "nothing is sent: in the store behind Telegraf, delete the rows of " + m.Measurement + " " +
			rule.what + ", which in PostgreSQL is the statement below, then apply this to record it:"
		return said, []string{rule.sql(`"` + m.Measurement + `"`)}
	}
	return "", nil
}

// influxKeeps is how long the InfluxDB a plan is about keeps a table set
// aside, in words.
func influxKeeps(server string) string {
	if teardown.KeepsForGood(server) {
		return "until it is removed"
	}
	return "72 hours by default"
}

// idFields is the fields an Instant entry's rows carry their id in.
func (m Migration) idFields() []string {
	if m.MovedFrom == "" {
		return []string{m.Moved}
	}
	return []string{m.Moved, "an id at the end of " + m.MovedFrom}
}

// deeper is how much deeper the old paths are, in words.
func deeper(nodes int) string {
	if nodes == 1 {
		return "one node deeper"
	}
	return strconv.Itoa(nodes) + " nodes deeper"
}

// graphiteCommands removes the whisper files of the old shape and nothing
// else. A path is a node per tag and then the field, so the old shape's files
// sit one level deeper for every tag it had and the new one lacks; measured
// on graphite-statsd 1.1.10-5, -mindepth 11 under discussion_comment took
// the 2.6.0 files and left the 2.6.1 ones. Graphite keeps the old shape of
// every reshape, each tag a reshape made a field put back on the way to it,
// so those tags are nodes of the paths this release writes too.
func graphiteCommands(st store, m Migration) []string {
	tags, known := Tags(m.Measurement)
	if !known {
		return nil
	}
	dir := "<storage>/whisper/" + strings.ReplaceAll(st.prefix, ".", "/") + "/" + strings.TrimPrefix(m.Measurement, "gh_")
	depth := len(tags) + len(OldShapes()[m.Measurement]) + len(m.OldTags) + 1
	return []string{
		fmt.Sprintf("find %s -mindepth %d -name '*.wsp' -delete", dir, depth),
		fmt.Sprintf("find %s -type d -empty -delete", dir),
	}
}

// isInfluxDB2 reads what /ping said.
func isInfluxDB2(server string) bool { return strings.HasPrefix(server, "InfluxDB 2") }

// appliedEvidence begins the evidence of an item the state file records as
// applied, before the day it was.
const appliedEvidence = "applied on "

// appliedOn is when the record says a migration was applied, if it was.
func appliedOn(rec *run.StoreRecord, id string) (time.Time, bool) {
	if rec == nil {
		return time.Time{}, false
	}
	when, ok := rec.Applied[id]
	return when, ok
}

// span is the rows a store holds and since when, as the tail of a sentence.
func span(s teardown.Shape) string {
	switch {
	case s.Uncounted != "":
		return "; its rows were not counted, so how far back they go is not known and the refill has no bound: " +
			s.Uncounted
	case s.Oldest.IsZero():
		return ""
	case s.Rows < 0:
		return ", the oldest dated " + s.Oldest.UTC().Format(time.DateOnly)
	}
	return fmt.Sprintf(": %d rows, the oldest dated %s", s.Rows, s.Oldest.UTC().Format(time.DateOnly))
}

// dayOf is the start of an instant's UTC day, which is what a refill is
// bounded by: the set-aside took every row back to that instant, and a bound
// later than it would lose the difference.
func dayOf(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(24 * time.Hour)
}

// missingFrom is every value of held that want does not name, compared the
// way GitHub compares logins and repository names: without case. The empty
// value, a row that names nobody, is a value like any other: it is only
// want's when want names it.
func missingFrom(held, want []string) []string {
	var out []string
	for _, v := range held {
		if !slices.ContainsFunc(want, func(w string) bool { return strings.EqualFold(v, w) }) {
			out = append(out, v)
		}
	}
	return out
}

// named is a list of a tag's values as a sentence names them: the empty
// value is the rows that carry none.
func named(values []string, tag string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = v
		if v == "" {
			out[i] = "(no " + tag + ")"
		}
	}
	return out
}

// sample is the first few of a long list, and how many more there are.
func sample(names []string) string {
	const shown = 5
	if len(names) <= shown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), len(names)-shown)
}

// plural is one of two words by a count.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// orList names a list as alternatives.
func orList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// firstOf is the first of two strings that is not empty.
func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
