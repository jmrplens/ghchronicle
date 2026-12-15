package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// Mover is an Applier that can move a store's rows to the instants of their
// own an Instant entry gives them. Only a Mover applies an Instant entry: any
// other way of bringing a store along clears the measurement and reads it
// again, which for runs and jobs would lose every one GitHub no longer serves.
type Mover interface {
	// Move moves the item's measurement in the store, or says why not.
	Move(ctx context.Context, it Item) (Outcome, error)
}

// Reshaper is an Applier that can rewrite a store's rows in the shape a
// Reshape entry gives them. Only a Reshaper applies a Reshape entry: any
// other way of bringing a store along clears the measurement and reads it
// again, which loses what GitHub no longer serves.
type Reshaper interface {
	// Reshape rewrites the item's measurement in the store, or says why not.
	Reshape(ctx context.Context, it Item) (Outcome, error)
}

// Reshape is the instructions again: Telegraf's store is rewritten by
// whoever runs it, and applying the entry is their word that it was.
func (Instructions) Reshape(_ context.Context, it Item) (Outcome, error) {
	return Outcome{Did: it.Action, Commands: it.Commands}, nil
}

// Move is the instructions again: Telegraf's store is moved by whoever runs
// it, and applying the entry is their word that it was.
func (Instructions) Move(_ context.Context, it Item) (Outcome, error) {
	return Outcome{Did: it.Action, Commands: it.Commands}, nil
}

// Instants says, by the sink's name and then by measurement, which stores
// receive the items of an Instant entry at their own instants, sink.Within,
// rather than at their second. A store gets them only once it holds no row a
// move would move: when the plan found it holds none, which is also what a
// new store answers, or when the state file records the move as applied
// there or found not needed by a start, which holds when the store does not
// answer at this start. A SQL file and Telegraf, which cannot be asked, are
// moved only by the record of the move applied (see recallMove). A store that
// holds rows on the second, and InfluxDB 2, keep receiving the second, as up
// to 2.9.0, so no item read again is ever a second row beside the one a store
// holds.
//
// A store that did not answer and has no record is false here, and is not
// decided: Undecided names it, and its items are held back until it answers
// (sink.Settled.Hold). Either answer would be a guess, and a wrong one doubles
// every run read again, which on the Action's new state file is a month of
// them: the second beside a store already moved, or the instant beside one
// that still holds the second.
//
// A store the plan leaves untouched is not here: its sink decides alone.
func Instants(p Plan, state *run.State) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, st := range p.Stores {
		if st.Quiet != "" {
			continue
		}
		out[st.Name], _ = instantsOf(st, recordOf(st, state))
	}
	return out
}

// Undecided is, by the sink's name, the measurements of an Instant or a
// Reshape entry a store neither answered about at this start nor has a
// record of: what Instants cannot say it was moved or not, and Shapes which
// shape it holds.
func Undecided(p Plan, state *run.State) map[string][]string {
	out := map[string][]string{}
	for _, st := range p.Stores {
		if st.Quiet != "" {
			continue
		}
		rec := recordOf(st, state)
		_, open := instantsOf(st, rec)
		_, unshaped := shapesOf(st, rec)
		for _, m := range unshaped {
			if !slices.Contains(open, m) {
				open = append(open, m)
			}
		}
		if len(open) > 0 {
			out[st.Name] = open
		}
	}
	return out
}

// Unanswered is, by the sink's name, why each store Undecided names gave no
// answer.
func Unanswered(p Plan, state *run.State) map[string]error {
	out := map[string]error{}
	for name := range Undecided(p, state) {
		for _, st := range p.Stores {
			if st.Name == name {
				out[name] = unanswered(st)
			}
		}
	}
	return out
}

// AskInstants asks one store again what the plan asks it about each Instant
// and Reshape entry, and nothing else, and answers as Instants and Shapes do
// for that store: for a store held back because it did not answer at the
// start. The answer is an error while it still does not answer, or does not
// say.
//
// in.State is the record it reads; a store is held only when no record
// settles its moves and reshapes, so an empty one answers the same.
func (in *Input) AskInstants(ctx context.Context, name string) (moved map[string]bool,
	old map[string]map[string]string, err error,
) {
	inspectors := in.Inspectors
	if inspectors == nil {
		inspectors = teardown.Inspectors(in.Config)
	}
	var asker teardown.Inspector
	for _, i := range inspectors {
		if i.Name() == name {
			asker = i
		}
	}
	for _, st := range storesOf(in.Config) {
		if st.name != name {
			continue
		}
		if st.reach == untouched {
			return nil, nil, fmt.Errorf("%s keeps nothing a move concerns: %s", name, st.quiet)
		}
		sp := StorePlan{Name: st.name, Destination: st.destination}
		switch server, describeErr := describe(ctx, st, asker); {
		case describeErr != nil:
			sp.Err = describeErr
		default:
			sp.Server = server
			for _, m := range Registry {
				if m.Kind == Instant || m.Kind == Reshape {
					sp.Items = append(sp.Items, in.item(ctx, st, asker, server, m))
				}
			}
		}
		rec := recordOf(sp, in.State)
		var open []string
		moved, open = instantsOf(sp, rec)
		if len(open) > 0 {
			return nil, nil, fmt.Errorf("%s did not say whether it holds %s on the second: %w", name,
				strings.Join(open, " and "), unanswered(sp))
		}
		old, open = shapesOf(sp, rec)
		if len(open) > 0 {
			return nil, nil, fmt.Errorf("%s did not say which shape it holds %s in: %w", name,
				strings.Join(open, " and "), unanswered(sp))
		}
		return moved, old, nil
	}
	return nil, nil, fmt.Errorf("no store %s is configured", name)
}

// describe is the server a store that can be asked says it is, as plan asks.
func describe(ctx context.Context, st store, asker teardown.Inspector) (string, error) {
	switch {
	case st.reach != asked:
		return "", nil
	case asker == nil:
		return "", fmt.Errorf("no way to ask %s was built", st.name)
	}
	return asker.Describe(ctx)
}

// unanswered is why a store did not answer: its own error, or the evidence of
// the first Instant or Reshape entry it did not answer about.
func unanswered(sp StorePlan) error {
	if sp.Err != nil {
		return sp.Err
	}
	for _, it := range sp.Items {
		if it.unanswered {
			return errors.New(it.Evidence)
		}
	}
	return errors.New("no answer")
}

// recordOf is the state file's record of the store the plan names, nil when
// it has none or keeps it for another destination.
func recordOf(st StorePlan, state *run.State) *run.StoreRecord {
	if state == nil {
		return nil
	}
	if r := state.Stores[st.Name]; r != nil && r.Destination == st.Destination {
		return r
	}
	return nil
}

// instantsOf is one store's part of Instants, and the measurements it could
// not decide: those no record settles in a store that did not answer, about
// them or at all.
func instantsOf(st StorePlan, rec *run.StoreRecord) (moved map[string]bool, open []string) {
	moved = map[string]bool{}
	for _, m := range Registry {
		if m.Kind != Instant {
			continue
		}
		if settledOn(rec, m.ID) {
			moved[m.Measurement] = true
			continue
		}
		if st.Err != nil || unansweredAbout(st.Items, m.ID) {
			open = append(open, m.Measurement)
			continue
		}
		moved[m.Measurement] = settledFor(st.Items, m.ID)
	}
	return moved, open
}

// unansweredAbout says the store was asked about an entry and gave no answer.
func unansweredAbout(items []Item, id string) bool {
	for _, it := range items {
		if it.Migration.ID == id {
			return it.unanswered
		}
	}
	return false
}

// settledOn says the record settles a move in the store: applied there, or
// found not needed by a start, which is a store that held no run or job on
// the second and has been sent each at its own instant since. Without the
// second, a store found not needed and then not answering one start, which
// asks it while any other change is open, was sent the second for the life
// of that process, beside every row it already held at its own instant.
func settledOn(rec *run.StoreRecord, id string) bool {
	if _, applied := appliedOn(rec, id); applied {
		return true
	}
	if rec == nil {
		return false
	}
	_, found := rec.NotNeeded[id]
	return found
}

// settledFor says the plan found the store holds nothing an entry would
// change, that the change was applied there, or that a move or a reshape set
// the table aside and is writing it back, which leaves only rows at their own
// instants, or in the new shape.
func settledFor(items []Item, id string) bool {
	for _, it := range items {
		if it.Migration.ID == id {
			return it.Status == NotNeeded || it.Status == Applied || it.Unfinished
		}
	}
	return false
}
