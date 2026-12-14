package migrate

import (
	"context"
	"fmt"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// everyRowOf opens what a clear says it did to the whole of one measurement.
const everyRowOf = "every row of "

// Clearing is the Applier of a store that clears a measurement itself:
// InfluxDB 3 soft deletes the table, PostgreSQL renames it, Elasticsearch
// clones the index and deletes it, each keeping the old rows for a day under
// a name of their own, and InfluxDB 2 deletes them.
type Clearing struct {
	Store teardown.Clearer
	// Config is where a move of InfluxDB 3 writes its spool, beside the
	// state file.
	Config *config.Config
	// Forget, when set, is told the measurement once the store no longer
	// holds it, for the sink of this process to forget the table it
	// declared: PostgreSQL's would otherwise write to the copy's old name
	// and be refused once before it declared the table again.
	Forget func(measurement string)
	Now    func() time.Time
}

// Apply clears the item's measurement.
func (c Clearing) Apply(ctx context.Context, it Item) (Outcome, error) {
	m := it.Migration.Measurement
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	aside, held, err := c.Store.Clear(ctx, m, now())
	if err != nil {
		// A copy the clear made before it failed is still a copy, and only
		// the record purges it.
		return Outcome{Aside: aside.Name, Kept: kept(it, aside)}, err
	}
	if c.Forget != nil {
		c.Forget(m)
	}
	out := Outcome{Aside: aside.Name}
	switch {
	case !held:
		out.Did = "the store held no " + m + " any more, so nothing was set aside"
	case aside.ByServer && aside.Name == "":
		out.Did = "InfluxDB deleted the table " + m + ", and listed no copy of it afterwards"
	case aside.ForGood:
		out.Did = "InfluxDB set the table " + m + " aside as " + aside.Name + ", for good: " + aside.Stays
	case aside.ByServer:
		out.Did = "InfluxDB set the table " + m + " aside, and purges it itself from " +
			PurgedFrom(run.Aside{At: aside.At, ByServer: true, Until: aside.Until}).UTC().Format(timeLayout)
	case aside.Name == "":
		out.Did = everyRowOf + m + " was deleted: InfluxDB 2 keeps no copy"
	default:
		out.Did = "set " + m + " aside, and ghchronicle purges the copy once 24 hours have passed"
	}
	out.Kept = kept(it, aside)
	return out, nil
}

// Move moves the item's rows to their own instants, in a store that can:
// any other is left as it was.
func (c Clearing) Move(ctx context.Context, it Item) (Outcome, error) {
	m := it.Migration
	mover, ok := c.Store.(teardown.Mover)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s cannot move a row", teardown.ErrUntouched, c.Store.Name())
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	aside, err := mover.Move(ctx, m.spec(c.Config), now())
	out := Outcome{Aside: aside.Name, Kept: kept(it, aside)}
	if err != nil {
		return out, err
	}
	if c.Forget != nil {
		c.Forget(m.Measurement)
	}
	switch {
	case aside.Name == "":
		out.Did = "the store held nothing of " + m.Measurement + " left to move"
	case aside.ByServer:
		out.Did = everyRowOf + m.Measurement + " was written back at its own instant; InfluxDB keeps the " +
			"table as it was as " + aside.Name + " until " +
			PurgedFrom(run.Aside{At: aside.At, ByServer: true, Until: aside.Until}).UTC().Format(timeLayout)
	default:
		out.Did = everyRowOf + m.Measurement + " on a whole second was moved to its own instant; the " +
			"rows as they were are kept as " + aside.Name + ", which ghchronicle purges once 24 hours have passed"
	}
	return out, nil
}

// Reshape rewrites the item's rows in the new shape, in a store that can: any
// other is left as it was.
func (c Clearing) Reshape(ctx context.Context, it Item) (Outcome, error) {
	m := it.Migration
	reshaper, ok := c.Store.(teardown.Reshaper)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s cannot rewrite a row", teardown.ErrUntouched, c.Store.Name())
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	aside, err := reshaper.Reshape(ctx, m.reshapeSpec(c.Config), now())
	out := Outcome{Aside: aside.Name, Kept: kept(it, aside)}
	if err != nil {
		return out, err
	}
	if c.Forget != nil {
		c.Forget(m.Measurement)
	}
	switch {
	case aside.Name == "":
		out.Did = "the store held no row of " + m.Measurement + " in the old shape any more"
	case aside.ByServer:
		out.Did = everyRowOf + m.Measurement + " was written back in the new shape, with " + carriedAs(m) +
			"; InfluxDB keeps the table as it was as " + aside.Name + " until " +
			PurgedFrom(run.Aside{At: aside.At, ByServer: true, Until: aside.Until}).UTC().Format(timeLayout)
	default:
		out.Did = everyRowOf + m.Measurement + " was rewritten in the new shape, with " + carriedAs(m) +
			"; the rows as they were are kept as " + aside.Name + ", which ghchronicle purges once 24 hours have passed"
	}
	return out, nil
}

// kept is the record of the copy a clear made, nil when it made none.
func kept(it Item, aside teardown.Aside) *run.Aside {
	if aside.Name == "" {
		return nil
	}
	return &run.Aside{
		Name: aside.Name, Measurement: it.Migration.Measurement, Migration: it.Migration.ID, At: aside.At,
		ByServer: aside.ByServer, Until: aside.Until, ForGood: aside.ForGood,
	}
}

// PurgedFrom is when a copy falls due: when the store said it purges it,
// or, where it did not say, a day after it was made for a copy ghchronicle
// purges and InfluxDB 3's own default for one the server does. A copy the
// server keeps for good falls due for the record alone, at that default.
func PurgedFrom(a run.Aside) time.Time {
	switch {
	case !a.Until.IsZero():
		return a.Until
	case a.ByServer:
		return a.At.Add(teardown.ServerKeeps)
	}
	return a.At.Add(teardown.Grace)
}

// Dropper is a sink that can write the drop of a table into what it writes.
type Dropper interface {
	// Drop writes DROP TABLE IF EXISTS for the measurement, and forgets
	// the table, so that its next rows declare it again after the drop.
	Drop(measurement string) error
	// Statement writes one statement into the stream as it is.
	Statement(stmt string) error
}

// Dropping is the Applier of the SQL file: the drop goes into the stream,
// ahead of the rows read again, so that replayed in order the target loses
// the table in the old shape and gains it in the new one. The file is only
// written by the process that holds the state file, which is why nothing but
// -migrate -yes, and a start that holds it, applies this.
type Dropping struct {
	Sink Dropper
	// Path is the file, for the sentence that says where the drop went.
	Path string
}

// Move writes the move of every row on a whole second to its own instant,
// one DO block that is one transaction wherever the file is replayed, and
// does nothing where the table is not there.
func (d Dropping) Move(_ context.Context, it Item) (Outcome, error) {
	m := it.Migration
	if err := d.Sink.Statement(teardown.MoveBlock(m.spec(nil))); err != nil {
		return Outcome{}, err
	}
	return Outcome{Did: fmt.Sprintf("wrote the move of every row of %s on a whole second to its own instant into %s",
		m.Measurement, d.Path)}, nil
}

// Reshape writes the reshape of the measurement, one DO block that is one
// transaction wherever the file is replayed, and does nothing where the table
// is not there or holds no old tag's column.
func (d Dropping) Reshape(_ context.Context, it Item) (Outcome, error) {
	m := it.Migration
	block, err := teardown.ReshapeBlock(m.reshapeSpec(nil))
	if err != nil {
		return Outcome{}, fmt.Errorf("%w: %w", teardown.ErrUntouched, err)
	}
	if written := d.Sink.Statement(block); written != nil {
		return Outcome{}, written
	}
	// The table's key changed where the file is replayed: its next row
	// declares it again, as the sink declares a new table.
	if f, ok := d.Sink.(interface{ Forget(measurement string) }); ok {
		f.Forget(m.Measurement)
	}
	return Outcome{Did: fmt.Sprintf("wrote into %s one DO block that rewrites %s with %s wherever the file is replayed",
		d.Path, m.Measurement, carriedAs(m))}, nil
}

// Apply writes the drop.
func (d Dropping) Apply(_ context.Context, it Item) (Outcome, error) {
	m := it.Migration.Measurement
	if err := d.Sink.Drop(m); err != nil {
		return Outcome{}, err
	}
	return Outcome{Did: fmt.Sprintf(`wrote DROP TABLE IF EXISTS %q; into %s, ahead of the rows read again`, m, d.Path)}, nil
}
