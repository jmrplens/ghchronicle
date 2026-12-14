package teardown

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Reshape rewrites every row of InfluxDB 3's table in its new shape, through
// a spool of its own, config.ReshapeFile, as the rewrite engine describes:
// each day's rows are read and held to the server's count of them, kept once
// per identity they have now, folded per new identity and written to the
// spool; the table is set aside; the spool is written back newest first and
// each day held to the lines spooled; and the table is asked again, which
// must hold no column of an old tag. InfluxDB 2 cannot be reshaped.
//
// A reshape an earlier run left unfinished is written back first, and the
// table then reshaped again if it still holds an old tag: never as a move or
// a prune, whose spools are other files.
func (i *influx) Reshape(ctx context.Context, spec ReshapeSpec, at time.Time) (Aside, error) {
	if err := i.rewritable(ctx, spec.Measurement, spec.Spool, "reshape"); err != nil {
		return Aside{}, untouched(err)
	}
	st, err := readSpoolState(spec.Spool, spec.Measurement)
	switch {
	case errors.Is(err, errNoSpool):
	case err != nil:
		return Aside{}, untouched(err)
	case !st.ofKind(kindReshape):
		return Aside{}, untouched(st.otherKind(spec.Spool, kindReshape))
	case !st.ClearSent.IsZero():
		return i.resumeReshape(ctx, spec, st, at)
	}
	return i.reshapeLive(ctx, spec, at)
}

// ReshapeSteps is the steps a reshape an earlier run left unfinished in the
// spool named recorded, none when no such reshape waits: what writing that
// spool back applies, whatever is pending by then.
func ReshapeSteps(spool, measurement string) ([]string, error) {
	if spool == "" {
		return nil, nil
	}
	st, err := readSpoolState(spool, measurement)
	switch {
	case errors.Is(err, errNoSpool):
		return nil, nil
	case err != nil:
		return nil, err
	case st.ClearSent.IsZero() || !st.ofKind(kindReshape):
		return nil, nil
	}
	return st.Steps, nil
}

// resumeReshape writes back a reshape's spool an earlier run left after it
// saved ClearSent, and reshapes the table again if it holds an old tag still.
func (i *influx) resumeReshape(ctx context.Context, spec ReshapeSpec, st *spoolState, at time.Time) (Aside, error) {
	aside, err := i.finish(ctx, spec.Measurement, spec.Spool, st)
	if err != nil {
		return aside, err
	}
	again, err := i.reshapeLive(ctx, spec, at)
	if err != nil || again.Name != "" {
		return again, err
	}
	return aside, nil
}

// reshapeLive reshapes the table as it is: spooled, set aside, written back,
// asked again.
func (i *influx) reshapeLive(ctx context.Context, spec ReshapeSpec, at time.Time) (Aside, error) {
	held, err := i.holdsOld(ctx, spec)
	if err != nil {
		return Aside{}, untouched(err)
	}
	if !held {
		removeSpool(spec.Spool)
		return Aside{}, nil
	}
	aside, err := i.rewriteLive(ctx, rewrite{
		kind: kindReshape, measurement: spec.Measurement, spool: spec.Spool, steps: spec.Steps,
		lines: func(types map[string]string, rows []Row) ([]string, error) {
			return reshapeLines(spec, types, rows)
		},
	}, at)
	if err != nil {
		return aside, err
	}
	// A failure here is said, and changes nothing: every row is back.
	if held, err = i.holdsOld(ctx, spec); err != nil {
		return aside, fmt.Errorf("asking %s again for the old tags once it was written back: %w", spec.Measurement, err)
	}
	if held {
		return aside, fmt.Errorf("%s still has a column of %s once it was written back", spec.Measurement,
			strings.Join(spec.OldTags, " or "))
	}
	return aside, nil
}

// holdsOld says whether the live table has a column of an old tag. The
// catalog lists a column only once a row has written it, and a table written
// back from a reshape's spool is made by those lines alone.
func (i *influx) holdsOld(ctx context.Context, spec ReshapeSpec) (bool, error) {
	cols, err := i.catalog(ctx, spec.Measurement)
	if err != nil {
		return false, err
	}
	for _, t := range spec.OldTags {
		if _, has := cols[t]; has {
			return true, nil
		}
	}
	return false, nil
}

// reshapeLines is a day's rows as the lines the spool keeps: each row kept
// once per identity it has now, the rule of every rewrite since the line
// was first cut at its first space, then folded per new identity, the
// instant and every tag but the old ones, and written in the new shape.
func reshapeLines(spec ReshapeSpec, types map[string]string, rows []Row) ([]string, error) {
	seen := map[uint64]bool{}
	kept := make([]Row, 0, len(rows))
	for _, r := range rows {
		if key := seriesHash(influxPoint(spec.Measurement, types, r)); !seen[key] {
			seen[key] = true
			kept = append(kept, r)
		}
	}
	var tags []string
	for col, typ := range types {
		if strings.HasPrefix(typ, "Dictionary(") && !slices.Contains(spec.OldTags, col) {
			tags = append(tags, col)
		}
	}
	slices.Sort(tags)
	folded, err := reshapeFold(spec, kept, tags)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(folded))
	for _, r := range folded {
		line := sink.LineProtocol(influxPoint(spec.Measurement, types, r))
		if line == "" {
			return nil, fmt.Errorf("a row of %s at %s has no field line protocol can carry", spec.Measurement,
				r.Time.Format(time.RFC3339Nano))
		}
		out = append(out, line)
	}
	return out, nil
}
