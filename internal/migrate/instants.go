package migrate

import (
	"context"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
)

// Mover is an Applier that can move a store's rows to the instants of their
// own an Instant entry gives them. Only a Mover applies an Instant entry: any
// other way of bringing a store along clears the measurement and reads it
// again, which for runs and jobs would lose every one GitHub no longer serves.
type Mover interface {
	// Move moves the item's measurement in the store, or says why not.
	Move(ctx context.Context, it Item) (Outcome, error)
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
// moved only by the record of the move applied (see recallMove). Anything
// else, a store that holds rows on the second, one that did not answer and
// has no record, InfluxDB 2, keeps receiving the second, as up to 2.9.0, so
// no item read again is ever a second row beside the one a store holds.
//
// A store the plan leaves untouched is not here: its sink decides alone.
func Instants(p Plan, state *run.State) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, st := range p.Stores {
		if st.Quiet != "" {
			continue
		}
		var rec *run.StoreRecord
		if r := state.Stores[st.Name]; r != nil && r.Destination == st.Destination {
			rec = r
		}
		moved := map[string]bool{}
		for _, m := range Registry {
			if m.Kind != Instant {
				continue
			}
			moved[m.Measurement] = settledOn(rec, m.ID) || st.Err == nil && settledFor(st.Items, m.ID)
		}
		out[st.Name] = moved
	}
	return out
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
// change, that the change was applied there, or that a move set the table
// aside and is writing it back, which leaves only rows at their own instants.
func settledFor(items []Item, id string) bool {
	for _, it := range items {
		if it.Migration.ID == id {
			return it.Status == NotNeeded || it.Status == Applied || it.Unfinished
		}
	}
	return false
}
