package teardown

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A prune removes rows a release no longer writes, each only where the store
// holds the row that replaces it: a run's row superseded by a later row of
// the same run, or a renamed repository's row under its old name beside the
// same row under its new one. What decides which rows go is worked out
// elsewhere, from the store's own answers; a Pruner is handed the rows by
// their whole identity, and removes those and nothing else.

// Identity is one stored row by everything that keys it: its instant and the
// value of each tag of the key it carries. A tag the row lacks is absent from
// Tags, which is not the same row as one holding the empty string: a tag a
// release dropped stays in a PostgreSQL key holding the empty string, and a tag first seen
// within one process is a plain column there that can be NULL.
type Identity struct {
	Time time.Time
	Tags map[string]string
	// ID is the _id Elasticsearch read the document with, empty from every
	// other store.
	ID string
}

// IdentityOf is the identity of a row read back from a store, by the tags
// named: the key the measurement has in that store.
func IdentityOf(r Row, tags []string) Identity {
	out := Identity{Time: r.Time, Tags: map[string]string{}, ID: r.ID}
	for _, tag := range tags {
		if v, ok := r.Columns[tag].(string); ok {
			out.Tags[tag] = v
		}
	}
	return out
}

// PruneSpec is what a store is asked to remove from one measurement.
type PruneSpec struct {
	Measurement string
	// Tags is the tags this release writes on the measurement: the key, and
	// what a store that does not keep tags apart from fields is written back
	// with.
	Tags []string
	// Drop is every row to remove, each by its whole identity. Every reason
	// one -migrate -yes has to remove rows of the measurement is in this one
	// list, so the table is set aside at most once.
	Drop []Identity
	// Spool is where InfluxDB 3 writes every row it keeps before it touches
	// the table: config.RewriteFile of the measurement.
	Spool string
	// Steps is the registry IDs and the rename keys this drop applies,
	// recorded with the spool so that a rewrite resumed later records
	// applied exactly what it removed, whatever is pending by then.
	Steps []string
}

// Pruner is a store that can remove chosen rows of a measurement, keeping a
// copy of what it held first. Every name it touches is the measurement named
// or the copy it makes.
type Pruner interface {
	// Name is the sink's name in the config.
	Name() string
	// Prune removes every row spec.Drop names and returns the copy it kept,
	// an Aside with no Name when there was nothing to remove. A failure
	// wrapping ErrUntouched left the store as it was.
	Prune(ctx context.Context, spec PruneSpec, at time.Time) (Aside, error)
}

// Finder is a store that can be asked which of its rows a prune would
// remove. It only reads.
type Finder interface {
	// Name is the sink's name in the config.
	Name() string
	// Superseded is every row of each item the measurement's candidate read
	// names: of gh_workflow_run, every run with a row waiting for approval or
	// an attempt stored at more than one second. Which of them a later row
	// replaces is the registry entry's rule, decided in Go over these.
	Superseded(ctx context.Context, measurement string) ([]Row, error)
	// Doubled is the rows under the full name from whose identity, with to in
	// place of from and owner and repo following it, is also a row of the
	// store, as fromRows, and those rows under to, as toRows. The identity is
	// the time and every tag named, a tag a row lacks comparing as the empty
	// string. held is how many rows the measurement holds under from in all,
	// which is what says how much of the old name's history stays.
	Doubled(ctx context.Context, measurement string, tags []string, from, to string) (fromRows, toRows []Row,
		held int, err error)
	// Renamed is every repository id the store holds under more than one
	// full name, in gh_repo_total and in the repo_id field of the
	// account-wide measurements that name other people's repositories, from
	// rows dated since then. A zero since reads every row.
	Renamed(ctx context.Context, since time.Time) ([]RenamedID, error)
}

// RenamedID is one repository id a store holds under more than one name.
type RenamedID struct {
	RepoID int64
	// Names is each full name the id is stored under, ordered by the newest
	// row of each, so the last is the name the id has now.
	Names []StoredName
	// In is the measurements that hold the id under more than one name.
	In []string
}

// StoredName is one full name a repository id is stored under, and the
// oldest and the newest row that carries it.
type StoredName struct {
	FullName    string
	First, Last time.Time
}

// Pruners is one Pruner per configured sink whose store a prune can be
// applied to from here. InfluxDB is one whatever its release, and InfluxDB 2
// refuses every prune, left as it was: it keeps no copy, and its delete takes
// a tag predicate but not the existence of another row.
func Pruners(clearers []Clearer) map[string]Pruner {
	out := map[string]Pruner{}
	for _, c := range clearers {
		if p, ok := c.(Pruner); ok {
			out[c.Name()] = p
		}
	}
	return out
}

// Finders is one Finder per configured sink whose store can be asked which
// rows a prune would remove.
func Finders(clearers []Clearer) map[string]Finder {
	out := map[string]Finder{}
	for _, c := range clearers {
		if f, ok := c.(Finder); ok {
			out[c.Name()] = f
		}
	}
	return out
}

// ResumedError is a prune that found a rewrite an earlier run left unfinished
// and finished that instead. The drop handed this time is not applied, since
// it may have been read from a table still missing the rows the spool held.
// The next -migrate -yes reads the table again whole.
type ResumedError struct {
	Measurement string
	// Steps is what the rewrite finished applied: it had recorded them, and
	// none of the rows it named is in the table once it was written back.
	Steps []string
	// Unapplied is what it had recorded and did not apply: the table still
	// holds Left of the rows it named, since the run cut short never set it
	// aside, or its state named no rows to ask for.
	Unapplied []string
	Left      int
}

func (e *ResumedError) Error() string {
	if len(e.Unapplied) > 0 {
		return fmt.Sprintf("a rewrite of %s an earlier run left unfinished was written back into a table it had "+
			"not set aside, which still holds %d of the rows it was to remove: %s was not applied, so run "+
			"-migrate -yes again", e.Measurement, e.Left, stepsSaid(e.Unapplied))
	}
	return fmt.Sprintf("a rewrite of %s an earlier run left unfinished was written back, which applied %s; "+
		"what is pending now was read while the table was missing rows, so run -migrate -yes again",
		e.Measurement, stepsSaid(e.Steps))
}

// stepsSaid is a rewrite's steps as a clause.
func stepsSaid(steps []string) string {
	if len(steps) == 0 {
		return "no step"
	}
	return strings.Join(steps, ", ")
}

// dropSet is the rows a PruneSpec names, matched against rows read back from
// the store.
//
// A row is named by an identity when it is dated at the identity's instant
// and, for every tag the measurement is written with and every tag the
// identity names, holds the value the identity holds, or lacks the tag as the
// identity does. A tag outside both, one a release dropped that a table still
// has, is not looked at, so an identity could name two rows there: every
// store then refuses the prune before it changes anything, rather than remove
// a row it was not asked to.
type dropSet struct {
	// tags is every tag a row is held to, sorted.
	tags []string
	// named is each identity's key and its place in hits, the rows it
	// named since the tally was last cleared.
	named map[string]int
	hits  []int
	// byDay is every UTC day an identity is dated in.
	byDay map[time.Time]bool
}

// newDropSet is the identities of spec, an identity named twice once.
func newDropSet(spec PruneSpec) *dropSet {
	d := &dropSet{named: map[string]int{}, byDay: map[time.Time]bool{}}
	held := map[string]bool{}
	for _, t := range spec.Tags {
		held[t] = true
	}
	for _, id := range spec.Drop {
		for t := range id.Tags {
			held[t] = true
		}
	}
	d.tags = slices.Sorted(maps.Keys(held))
	for _, id := range spec.Drop {
		key := d.key(id.Time, func(t string) (string, bool) { v, ok := id.Tags[t]; return v, ok })
		if _, seen := d.named[key]; !seen {
			d.named[key] = len(d.hits)
			d.hits = append(d.hits, 0)
		}
		d.byDay[id.Time.UTC().Truncate(24*time.Hour)] = true
	}
	return d
}

// key is an identity as one string: the instant to the nanosecond, then each
// tag held to, present with its value or absent.
func (d *dropSet) key(at time.Time, tag func(string) (string, bool)) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(at.UnixNano(), 10))
	for _, t := range d.tags {
		v, ok := tag(t)
		if !ok {
			b.WriteString("\x00-")
			continue
		}
		b.WriteString("\x00=")
		b.WriteString(v)
	}
	return b.String()
}

// names says whether the row is one the prune removes, and counts it.
func (d *dropSet) names(r Row) bool {
	n, ok := d.named[d.key(r.Time, func(t string) (string, bool) { v, ok := r.Columns[t].(string); return v, ok })]
	if ok {
		d.hits[n]++
	}
	return ok
}

// empty says the prune names no row.
func (d *dropSet) empty() bool { return len(d.named) == 0 }

// recount clears the tally of the rows each identity named.
func (d *dropSet) recount() { clear(d.hits) }

// found is how many identities named a row since the tally was cleared, and
// an error when one named more than one.
func (d *dropSet) found(measurement string) (int, error) {
	n := 0
	for _, h := range d.hits {
		switch {
		case h > 1:
			return 0, fmt.Errorf("a row of %s to remove is not told apart from another by the tags it was named "+
				"with: the table holds a tag this release does not write, and the prune named one of the two", measurement)
		case h == 1:
			n++
		}
	}
	return n, nil
}

// days is every UTC day an identity is dated in, oldest first.
func (d *dropSet) days() []time.Time {
	return slices.SortedFunc(maps.Keys(d.byDay), func(a, b time.Time) int { return a.Compare(b) })
}
