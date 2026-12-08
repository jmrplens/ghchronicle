package migrate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// A refill reads again what GitHub still serves. What it no longer serves is
// only in the copy, and goes with the copy when it is purged: for the
// comments of 2.6.1 that is a repository deleted or no longer covered, which
// the reconciliation names; for the alerts of 2.9.0 it is also every alert
// whose advisory was withdrawn, which no list returns in any state. A change
// whose old tags can be said as fields (Migration.Carry) writes those rows
// back from the copy in the new shape, into the store the copy is in and no
// other, before the refill is recorded as paid.

// Carrier writes the rows carried over into one store, by the sink's name.
type Carrier func(ctx context.Context, store string, points []sink.Point) error

// errCannotCarry is a build or a store that has no way to carry rows over:
// said, and not owed again, since no later run would have one either.
var errCannotCarry = errors.New("this build cannot read the copy's rows back into this store")

// carry writes back the rows of the items gone from the table, and says how
// many it wrote.
func (a Applying) carry(ctx context.Context, store, aside string, m Migration, gone []string) (int, error) {
	reader := a.Rows[store]
	if reader == nil || a.Carry == nil {
		return 0, errCannotCarry
	}
	rows, err := reader.Rows(ctx, aside, m.Item, gone)
	if err != nil {
		return 0, fmt.Errorf("reading the copy's rows: %w", err)
	}
	points, err := carried(m, rows)
	if err != nil {
		return 0, err
	}
	if len(points) == 0 {
		return 0, nil
	}
	if err = a.Carry(ctx, store, points); err != nil {
		return 0, fmt.Errorf("writing them: %w", err)
	}
	return len(points), nil
}

// carried is the rows of a copy as points in the new shape: the tags this
// release writes, each old tag Carry names as its field, every other column
// a field as it was. A tag of an older shape still, which no entry carries,
// is left out, as a sweep would leave it out.
//
// Two rows of the old shape at one instant are one row of the new, which is
// the double the change removes. A row already in the new shape beside them
// was written by this release or a later one, after any row of the old, and
// is kept: it is what was last read, and an item gone from GitHub is never
// read again to set it right. Between rows of one shape which the store last
// took is not recorded, so the one kept is the one whose fields sort last,
// the same one in every store and every run.
func carried(m Migration, rows []teardown.Row) ([]sink.Point, error) {
	tags, written := Tags(m.Measurement)
	if !written {
		return nil, fmt.Errorf("%s has no shape this release writes", m.Measurement)
	}
	older := map[string]bool{}
	for _, e := range Registry {
		if e.Measurement == m.Measurement {
			for _, t := range e.OldTags {
				older[t] = true
			}
		}
	}
	type candidate struct {
		point sink.Point
		old   bool
	}
	byIdentity := map[string]candidate{}
	for _, r := range rows {
		p, err := carriedPoint(m, tags, older, r)
		if err != nil {
			return nil, err
		}
		c := candidate{point: p, old: inOldShape(m, r)}
		id := rowIdentity(p, tags)
		kept, seen := byIdentity[id]
		switch {
		case !seen, kept.old && !c.old:
			byIdentity[id] = c
		case kept.old == c.old && fieldsKey(p) > fieldsKey(kept.point):
			byIdentity[id] = c
		}
	}
	out := make([]sink.Point, 0, len(byIdentity))
	for _, c := range byIdentity {
		out = append(out, c.point)
	}
	slices.SortFunc(out, func(a, b sink.Point) int { return strings.Compare(rowIdentity(a, tags), rowIdentity(b, tags)) })
	return out, nil
}

// inOldShape says whether a row of a copy was written before the change: it
// holds one of the change's old tags with a value. PostgreSQL keeps a dropped
// tag in the key as the empty string, and the others hold no column at all.
func inOldShape(m Migration, r teardown.Row) bool {
	for _, t := range m.OldTags {
		if s, isString := r.Columns[t].(string); isString && s != "" {
			return true
		}
	}
	return false
}

// carriedPoint is one row of a copy in the new shape.
func carriedPoint(m Migration, tags []string, older map[string]bool, r teardown.Row) (sink.Point, error) {
	p := sink.Point{Measurement: m.Measurement, Time: r.Time, Tags: map[string]string{}, Fields: map[string]any{}}
	for name, v := range r.Columns {
		field, moved := m.Carry[name]
		switch {
		case slices.Contains(tags, name), moved:
			s, isString := v.(string)
			switch {
			case !isString:
				return sink.Point{}, fmt.Errorf("the tag %s holds a %T", name, v)
			case s == "":
			case moved:
				// A table a later release also wrote holds the field as
				// a column of its own, which is what that release read,
				// and it wins over the old tag whatever order the
				// columns come in.
				if _, written := r.Columns[field]; !written {
					p.Fields[field] = s
				}
			default:
				p.Tags[name] = s
			}
		case older[name]:
		default:
			p.Fields[name] = v
		}
	}
	return p, nil
}

// rowIdentity is a point's measurement, tags and time as one string.
func rowIdentity(p sink.Point, tags []string) string {
	var b strings.Builder
	b.WriteString(p.Time.UTC().Format("2006-01-02T15:04:05.000000000"))
	for _, t := range tags {
		b.WriteString("\x00" + p.Tags[t])
	}
	return b.String()
}

// fieldsKey is a point's fields as one string, in the order of their names.
func fieldsKey(p sink.Point) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(p.Fields)) {
		fmt.Fprintf(&b, "%s=%v\x00", k, p.Fields[k])
	}
	return b.String()
}
