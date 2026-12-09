package migrate

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// clearable is every measurement a migration can clear, which is every one
// whose history GitHub serves whole.
func clearable() []string {
	var out []string
	for _, m := range Registry {
		if !m.noteOnly() && !slices.Contains(out, m.Measurement) {
			out = append(out, m.Measurement)
		}
	}
	return out
}

// copied is every measurement a copy can be of, sorted: each a migration
// clears or moves, and each a rewrite sets aside before it writes back what
// it keeps, which is every one with a full_name tag, since removing a
// rename's doubles is such a rewrite. A store asked for its copies is asked
// about all of them, or a copy of gh_commit that a rename set aside and a
// new state file does not name would be neither purged nor listed as kept.
func copied() []string {
	out := clearable()
	for _, m := range rewritten() {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// Purging is what purging the copies a migration set aside takes.
type Purging struct {
	Config *config.Config
	State  *run.State
	// Save writes State, after anything was purged.
	Save func() error
	// Purgers are the stores whose copies ghchronicle purges itself. Nil is
	// the configuration's own.
	Purgers []teardown.Purger
	// Ask says to ask those stores for copies the state file does not name
	// as well. A new state file names none, and every run of the Action
	// starts on one, so without asking a copy set aside there would stay.
	Ask bool
	Now time.Time
	Log *slog.Logger
}

// Owed says whether Run has anything to do: a store to ask, or a copy the
// record names that has been kept its day. A run that owes nothing need not
// take the state file's lock for it.
func (p Purging) Owed() bool {
	if p.Ask && (p.Purgers != nil || len(teardown.Purgers(p.Config)) > 0) {
		return true
	}
	if p.unlisted() {
		return true
	}
	for _, rec := range p.State.Stores {
		for _, a := range rec.SetAside {
			if !p.Now.Before(PurgedFrom(a)) {
				return true
			}
		}
	}
	return false
}

// unlisted says a store ghchronicle purges itself did not answer the last
// time it was asked which copies it holds, so it is to be asked again.
func (p Purging) unlisted() bool {
	purgers := p.Purgers
	if purgers == nil {
		purgers = teardown.Purgers(p.Config)
	}
	for _, s := range purgers {
		if rec := p.State.Stores[s.Name()]; rec != nil && rec.Unlisted {
			return true
		}
	}
	return false
}

// Run purges every copy that has been kept its day, and says when the next
// one falls due, zero when none is waiting. A store is only asked anything
// when a copy it holds has fallen due, when Ask says to look, or when it did
// not answer the last time it was asked, so a start or a sweep with nothing
// set aside costs the stores nothing.
//
// Only a copy made the way Clear makes one is ever purged: its name is a
// measurement a migration or a rewrite sets aside (copied), a dash and the
// instant it was made, and the instant has to be a day old. A copy InfluxDB 3 keeps is the
// server's to purge, and its record is dropped once it is due.
func (p Purging) Run(ctx context.Context) time.Time {
	purgers := p.Purgers
	if purgers == nil {
		purgers = teardown.Purgers(p.Config)
	}
	byName := map[string]teardown.Purger{}
	for _, s := range purgers {
		byName[s.Name()] = s
	}
	var next time.Time
	changed := false
	for _, st := range storesOf(p.Config) {
		rec := p.State.Stores[st.name]
		if rec != nil && rec.Destination != st.destination {
			// A record of another store: its copies are not in this one.
			rec = nil
		}
		if p.store(ctx, st.name, rec, byName[st.name], &next) {
			changed = true
		}
	}
	if changed && p.Save != nil {
		if err := p.Save(); err != nil {
			p.Log.Warn("state not saved", "err", err)
		}
	}
	return next
}

// store purges every copy one store holds that has been kept its day, moves
// next to the earliest that has not, and reports whether the record changed.
func (p Purging) store(ctx context.Context, name string, rec *run.StoreRecord, s teardown.Purger,
	next *time.Time,
) bool {
	asides, changed := p.candidates(ctx, rec, s)
	for _, a := range asides {
		due := PurgedFrom(a)
		if recordFound(rec, a) {
			changed = true
			p.Log.Info("set-aside copy found in the store, which the state file did not name, and recorded",
				"sink", name, "aside", a.Name, "due", due.UTC().Format(time.RFC3339))
		}
		if p.Now.Before(due) {
			if next.IsZero() || due.Before(*next) {
				*next = due
			}
			continue
		}
		if p.purge(ctx, name, rec, s, a) {
			changed = true
		}
	}
	return changed
}

// candidates is every copy one store holds: the ones the record names, and,
// when Ask says so or the store did not answer the last time it was asked,
// the ones the store itself lists, marked Found where the record does not
// name them. It reports whether the record changed: a store that did not
// answer is recorded as such, and asked again by every purge until it does.
func (p Purging) candidates(ctx context.Context, rec *run.StoreRecord, s teardown.Purger) ([]run.Aside, bool) {
	var out []run.Aside
	if rec != nil {
		out = slices.Clone(rec.SetAside)
	}
	if s == nil || !p.Ask && (rec == nil || !rec.Unlisted) {
		return out, false
	}
	listed, err := s.Asides(ctx, copied())
	changed := rec != nil && rec.Unlisted != (err != nil)
	if rec != nil {
		rec.Unlisted = err != nil
	}
	if err != nil {
		p.Log.Warn("set-aside copies not listed: the store did not answer", "sink", s.Name(), "err", err,
			"next", "asked again after the next sweep or start")
		return out, changed
	}
	for _, a := range listed {
		if !slices.ContainsFunc(out, func(r run.Aside) bool { return r.Name == a.Name }) {
			out = append(out, run.Aside{Name: a.Name, Measurement: a.Measurement, At: a.At, Found: true})
		}
	}
	return out, changed
}

// recordFound records a copy the store listed that the record does not name,
// and says whether it did. Unrecorded, the purges between sweeps, which ask
// the store nothing, would never purge a copy found before its day was over:
// one a service started on a new state file found, or -migrate -yes within a
// day of the rewrite that made it.
func recordFound(rec *run.StoreRecord, a run.Aside) bool {
	if !a.Found || rec == nil || slices.ContainsFunc(rec.SetAside, func(r run.Aside) bool { return r.Name == a.Name }) {
		return false
	}
	rec.KeepAside(a)
	return true
}

// purge removes one copy that has fallen due, and reports whether the record
// changed.
func (p Purging) purge(ctx context.Context, store string, rec *run.StoreRecord, s teardown.Purger, a run.Aside) bool {
	switch {
	case backs(rec, a):
		// The rows a refill has yet to carry over are only here.
		p.Log.Info("set-aside copy kept: the refill it backs is still owed", "sink", store, "aside", a.Name)
		return false
	case a.ForGood:
		p.Log.Debug("set-aside copy forgotten: the store keeps it for good, and -migrate asks the store for it",
			"sink", store, "aside", a.Name)
	case a.ByServer:
		p.Log.Debug("set-aside copy forgotten: the store purges it itself", "sink", store, "aside", a.Name)
	case s == nil:
		// The record names a copy in a store this build cannot reach any
		// more; -uninstall data, or the store's own tools, remove it.
		return false
	default:
		if err := s.Purge(ctx, a.Name); err != nil {
			p.Log.Warn("set-aside copy not purged", "sink", store, "aside", a.Name, "err", err,
				"next", "tried again after the next sweep or start")
			return false
		}
		p.Log.Info("set-aside copy purged", "sink", store, "aside", a.Name, "set_aside", a.At.Format(time.RFC3339))
	}
	if rec == nil {
		return false
	}
	rec.DropAside(a.Name)
	return true
}

// backs says a copy is of what a store is still owed a refill of. A copy
// found in the store names no change, so it is held to its measurement, as a
// record older than the change's ID is: nothing says it is not the copy the
// refill's change made.
func backs(rec *run.StoreRecord, a run.Aside) bool {
	if rec == nil || rec.Refill == nil {
		return false
	}
	if a.Migration != "" {
		return slices.Contains(rec.Refill.Migrations, a.Migration)
	}
	return slices.Contains(rec.Refill.Measurements, a.Measurement)
}
