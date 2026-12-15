package migrate

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// reshapedOnlyByYes is why a start never reshapes a store's rows on its own.
const reshapedOnlyByYes = "a reshape rewrites the table, and only -migrate -yes applies one: the store's own rows " +
	"are the only copy of what GitHub no longer serves, so nothing rewrites them unasked"

// keepsOldShape is why a store keeps the old shape of every reshape, empty
// for one that takes the new: Graphite, whose paths are a node per tag and
// whose history every panel reads at the old depth, and InfluxDB 2, which
// keeps no copy of a table and cannot rename one.
func keepsOldShape(st store, server string) string {
	switch {
	case st.name == "graphite":
		return "Graphite keeps the old shape of every reshape: a path is a node per tag, so the new shape would " +
			"be a path one node shallower for each old tag, and every panel would lose the history at the old depth"
	case isInfluxDB2(server):
		return "InfluxDB 2 keeps no copy of a table and has no way to rewrite a row, so it keeps the old shape"
	}
	return ""
}

// reshape decides whether a store holds rows a Reshape entry rewrites: rows
// that carry an old tag with a value. A store that can be asked answers; the
// SQL file and Telegraf follow the record of the reshape applied there alone
// (recallReshape); Graphite and InfluxDB 2 keep the old shape for good, and
// are only spoken about.
func (in *Input) reshape(ctx context.Context, it *Item, st store, asker teardown.Inspector, server string,
	rec *run.StoreRecord,
) bool {
	m := it.Migration
	if why := keepsOldShape(st, server); why != "" {
		it.Status, it.Evidence = Noted, why
		it.Action = "nothing is changed: it keeps receiving " + quoted(m.OldTags) + " back from " +
			quoted(carriesOf(m)) + " as tags, so what the reshape fixes stays there"
		return false
	}
	if st.reach != asked {
		return recallReshape(it, rec)
	}
	when, applied := appliedOn(rec, m.ID)
	if st.name == "influxdb" && in.Config != nil {
		why, err := teardown.Unfinished(in.Config.ReshapeFile(m.Measurement), m.Measurement)
		switch {
		case err != nil:
			it.Status, it.Evidence, it.unanswered = Unreachable, err.Error(), true
			return false
		case why != "":
			// The table holds only rows written back in the new shape, and
			// the spool the rest of them.
			it.Evidence, it.Unfinished = why+"; -migrate -yes writes it back first", true
			return true
		}
		if why, err = unfinishedRewrite(in.Config, m.Measurement); err != nil {
			it.Status, it.Evidence, it.unanswered = Unreachable, err.Error(), true
			return false
		} else if why != "" {
			it.Evidence, it.provisional = why+"; -migrate -yes writes it back first, and reshapes the table once "+
				"it has", true
			return true
		}
	}
	shape, err := asker.Shape(ctx, m.Measurement, m.OldTags)
	if err != nil {
		it.Status, it.Evidence, it.unanswered = Unreachable, err.Error(), true
		return false
	}
	it.Rows, it.Oldest = shape.Rows, shape.Oldest
	switch {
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

// recallReshape decides a reshape in a store that cannot be asked, the SQL
// file and Telegraf, as recallMove decides a move: what the file is replayed
// into, or what Telegraf feeds, may be a store an earlier release wrote,
// whoever first wrote the sink, and the Action starts every run on a new state
// file. Rows without the old tags sent into a table keyed by them are a second
// row of every item read again, or an insert the old key refuses, so only the
// record of the reshape applied there says the new shape may go.
func recallReshape(it *Item, rec *run.StoreRecord) bool {
	m := it.Migration
	if when, applied := appliedOn(rec, m.ID); applied {
		it.Status, it.Evidence = Applied, appliedEvidence+when.UTC().Format(time.DateOnly)
		return false
	}
	it.Evidence = "this store cannot be asked, and what it is replayed into or feeds may hold rows of " +
		m.Measurement + " that carry " + orList(m.OldTags) + ", whoever first wrote it: only the reshape recorded " +
		"as applied says otherwise"
	return true
}

// markAfterSettled says, of each Reshape entry of a store's items that waits
// for a move, whether the plan found that move applied or not needed there,
// or the reshape's own spool waits to be written back. A spool is cut only
// once the move was settled, by a run whose plan found it not needed, which
// -migrate -yes does not record; asked again, the move waits for that spool,
// and the reshape waiting for the move left the table short of its rows for
// good.
func markAfterSettled(items []Item) {
	for i, it := range items {
		if m := it.Migration; m.Kind == Reshape && m.After != "" {
			items[i].afterSettled = it.Unfinished || settledFor(items, m.After)
		}
	}
}

// moveSettledIn says the move a reshape waits for is applied in the store, or
// was found not needed there, by the record or by this plan.
func (in *Input) moveSettledIn(st store, id string) bool {
	rec := in.State.Stores[st.name]
	if rec != nil && rec.Destination != st.destination {
		rec = nil
	}
	return settledOn(rec, id)
}

// carriesOf is the fields a Reshape entry's old tags become, in the order of
// its old tags.
func carriesOf(m Migration) []string {
	out := make([]string, 0, len(m.OldTags))
	for _, t := range m.OldTags {
		out = append(out, m.Carry[t])
	}
	return out
}

// carriedAs is each old tag and the field it becomes, as a sentence says it.
func carriedAs(m Migration) string {
	parts := make([]string, 0, len(m.OldTags))
	for _, t := range m.OldTags {
		parts = append(parts, t+" as "+m.Carry[t])
	}
	return quoted(parts)
}

// reshapeAction is what -migrate -yes does to rewrite one store's rows in the
// new shape, and what somebody else has to run where ghchronicle cannot.
func reshapeAction(cfg *config.Config, st store, server string, m Migration) (what string, commands []string) {
	folded := "two rows of one new identity are one, the one whose old tags sort last"
	if len(m.Order) > 0 {
		folded = "two rows of one new identity are one, the one whose old tags rank last as the entry orders them"
	}
	if m.folds() {
		folded = "the rows of one new identity are one, which counts them all"
	}
	switch st.name {
	case "influxdb":
		spool := "a file beside the state file"
		if cfg != nil && cfg.ReshapeFile(m.Measurement) != "" {
			spool = cfg.ReshapeFile(m.Measurement)
		}
		return "reshape: every row of " + m.Measurement + " is first written, with " + carriedAs(m) + ", to " +
			spool + ", a day at a time, each day held to the rows the server counts in it; " + folded + "; then " +
			"the table is set aside, which InfluxDB keeps " + influxKeeps(server) + ", and the file is written back " +
			"and each day's rows counted again before it is removed. A stop after the file is written resumes from " +
			"it at the next -migrate -yes. Nothing is read from GitHub", nil
	case "postgres":
		return "reshape in place: one transaction copies the table, kept for 24 hours, writes " + carriedAs(m) +
			", keeps one row of each new identity (" + folded + ") and keys the table by it", nil
	case "elasticsearch":
		return "reshape: the index is cloned, kept for 24 hours, and the documents of each new identity are " +
			"written once with " + carriedAs(m) + " (" + folded + ") before the ones they came from are deleted", nil
	case "sql":
		return "write into the file one DO block that rewrites " + m.Measurement + " with " + carriedAs(m) +
			" wherever the file is replayed (" + folded + ")", nil
	case "telegraf":
		block, err := teardown.TelegrafReshapeBlock(m.reshapeSpec(nil))
		if err != nil {
			return "nothing is sent, and no statement could be written: " + err.Error(), nil
		}
		return "nothing is sent: in the store behind Telegraf, rewrite " + m.Measurement + " with " + carriedAs(m) +
			" (" + folded + "), which in a PostgreSQL written by Telegraf's outputs.postgresql is the block below: " +
			"it keeps the last row Telegraf appended of each old identity, adds no key, and refuses a table whose " +
			"tags are kept apart (tags_as_foreign_keys). Then apply this to record it:", []string{block}
	}
	return "", nil
}

// OldShapes is, by measurement, every tag a Reshape entry made a field and
// the field it became: what a store that holds the old shape of every
// measurement is handed back, which is every store that keeps rows until the
// plan says otherwise.
func OldShapes() map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, m := range Registry {
		if m.Kind != Reshape {
			continue
		}
		if out[m.Measurement] == nil {
			out[m.Measurement] = map[string]string{}
		}
		maps.Copy(out[m.Measurement], m.Carry)
	}
	return out
}

// InShape is the points as a store holds them that keeps in the old shape
// only the tags old names: of every other tag a Reshape entry made a field,
// the point's tag is moved into its field, unless the point holds the field
// already, a boolean where the entry says the collector writes one. What a
// collector of this release writes carries none of them as tags; what is
// carried back from a copy a clear set aside does, as the store held it when
// it was set aside, and written through the sink of a store reshaped since it
// would be a row in the old shape beside the new.
func InShape(points []sink.Point, old map[string]map[string]string) []sink.Point {
	out := make([]sink.Point, len(points))
	for i, p := range points {
		for _, m := range Registry {
			if m.Kind == Reshape && m.Measurement == p.Measurement {
				p = m.intoFields(p, old[p.Measurement])
			}
		}
		out[i] = p
	}
	return out
}

// intoFields is the point with each of the entry's old tags it carries, but
// those kept named, moved into its field, as InShape says.
func (m Migration) intoFields(p sink.Point, kept map[string]string) sink.Point {
	for _, tag := range m.OldTags {
		v, has := p.Tags[tag]
		if !has || kept[tag] != "" {
			continue
		}
		p.Tags = maps.Clone(p.Tags)
		delete(p.Tags, tag)
		field := m.Carry[tag]
		if held, holds := p.Fields[field]; v == "" || holds && held != "" {
			continue
		}
		p.Fields = maps.Clone(p.Fields)
		if p.Fields == nil {
			p.Fields = map[string]any{}
		}
		if slices.Contains(m.CarryBool, field) {
			p.Fields[field] = v == "true"
		} else {
			p.Fields[field] = v
		}
	}
	return p
}

// Shapes says, by the sink's name and then by measurement, which tags of an
// old shape each store still holds and the field each became: what
// sink.Settled.Shape hands it back. A store gets an entry's new shape only
// once it holds no row of the old: when the plan found it holds none, which
// is also what a new store answers, or when the state file records the
// reshape applied there or found not needed by a start. A store that holds
// the old shape keeps receiving it, so a 2.12.0 binary that runs before
// -migrate -yes doubles nothing; Graphite and InfluxDB 2 keep it for good; and
// an entry that waits for a move (After) keeps it wherever that move is not
// settled, whatever the store holds.
//
// A store that did not answer and has no record is held back from the
// measurement: Undecided names it, as it does for a move.
//
// A store the plan leaves untouched is not here: its sink decides alone.
func Shapes(p Plan, state *run.State) map[string]map[string]map[string]string {
	out := map[string]map[string]map[string]string{}
	for _, st := range p.Stores {
		if st.Quiet != "" {
			continue
		}
		out[st.Name], _ = shapesOf(st, recordOf(st, state))
	}
	return out
}

// shapesOf is one store's part of Shapes, and the measurements of a Reshape
// entry it could not decide.
func shapesOf(st StorePlan, rec *run.StoreRecord) (old map[string]map[string]string, open []string) {
	old = map[string]map[string]string{}
	for _, m := range Registry {
		if m.Kind != Reshape {
			continue
		}
		reshaped, undecided := reshapedIn(st, rec, m)
		if undecided && !slices.Contains(open, m.Measurement) {
			open = append(open, m.Measurement)
		}
		if reshaped {
			continue
		}
		if old[m.Measurement] == nil {
			old[m.Measurement] = map[string]string{}
		}
		maps.Copy(old[m.Measurement], m.Carry)
	}
	return old, open
}

// reshapedIn says whether a store holds a Reshape entry's measurement in the
// new shape, and whether nothing could say.
func reshapedIn(st StorePlan, rec *run.StoreRecord, m Migration) (reshaped, undecided bool) {
	if st.Name == "graphite" || isInfluxDB2(st.Server) {
		return false, false
	}
	if m.After != "" && !settledOn(rec, m.After) && !settledFor(st.Items, m.After) && !unfinishedIn(st.Items, m.ID) {
		return false, false
	}
	if settledOn(rec, m.ID) {
		return true, false
	}
	if st.Err != nil || unansweredAbout(st.Items, m.ID) {
		return false, true
	}
	return settledFor(st.Items, m.ID), false
}

// unfinishedIn says the plan found the entry's own spool waiting to be
// written back: the table holds the new shape of what it has back.
func unfinishedIn(items []Item, id string) bool {
	for _, it := range items {
		if it.Migration.ID == id {
			return it.Unfinished
		}
	}
	return false
}

// askedAs is the name a store holds a tag of a measurement's rows under: the
// field a reshape made of it, where the record says that reshape was applied
// there or found not needed, and the tag otherwise. A pinned entry names the
// tags of its own release, which a later reshape may have made fields.
func askedAs(rec *run.StoreRecord, measurement, tag string) string {
	for _, m := range Registry {
		if m.Kind == Reshape && m.Measurement == measurement && m.Carry[tag] != "" && settledOn(rec, m.ID) {
			return m.Carry[tag]
		}
	}
	return tag
}
