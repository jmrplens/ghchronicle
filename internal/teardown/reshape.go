package teardown

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// A reshape turns tags into fields. Each stored row is rewritten where it is,
// each old tag written as the field the registry entry names, and two rows
// the new identity makes one are folded into one by one rule, written once in
// Go (reshapeFold, which InfluxDB 3 and Elasticsearch apply) and once in SQL
// (reshapeStatements, which PostgreSQL, the SQL file and the store behind
// Telegraf run), held to agree part by part. Nothing is read from GitHub: the
// store's rows are the only copy of what it no longer serves.

// ReshapeFold is how the rows of one new identity are folded when the
// measurement's rows each stand for several items: the count is the sum of
// the rows' counts, a row without one counting one, Summed are added up,
// Largest keep the largest, AnyTrue are true when any row's is and Joined are
// every distinct value, as sink.JoinValues joins them. Concat are every row's
// value in the order of the rows' ConcatBy field, then of the value, each
// compared bytewise, the empty ones left out and the rest joined with commas,
// duplicates kept: a list the collector keeps in GitHub's order, which a
// stored row cannot replay. Every other field is the picked row's. The zero
// value picks one row and folds nothing.
type ReshapeFold struct {
	Count                            string
	Summed, Largest, AnyTrue, Joined []string
	Concat                           []string
	ConcatBy                         string
}

// any says whether the fold folds anything beyond picking one row.
func (f ReshapeFold) any() bool {
	return f.Count != "" || len(f.Summed)+len(f.Largest)+len(f.AnyTrue)+len(f.Joined)+len(f.Concat) > 0
}

// ReshapeSpec is what a store is asked to rewrite of one measurement.
type ReshapeSpec struct {
	Measurement string
	// OldTags are the tags the rows lose, in the order the fold compares
	// them in.
	OldTags []string
	// Carry is the field each old tag becomes.
	Carry map[string]string
	// CarryBool is the carry fields the collector writes as booleans: the
	// tag's true and false become the boolean, and any other value refuses
	// the reshape before anything changes.
	CarryBool []string
	// Order is, for an old tag whose values do not sort in the order the
	// fold must keep them, its values from the one that loses to the one
	// that wins. A value not listed loses to every listed one.
	Order map[string][]string
	// Fold is how the rows of one new identity are folded; the zero value
	// picks one.
	Fold ReshapeFold
	// Tags is the tags this release writes on the measurement: the new
	// identity, what a store that keeps tags apart from fields by nothing
	// but their names is keyed by.
	Tags []string
	// Spool is where InfluxDB 3 writes every row before it touches the
	// table: config.ReshapeFile of the measurement.
	Spool string
	// Steps is the registry IDs the reshape applies, kept with the spool so
	// that a reshape resumed later records exactly those.
	Steps []string
}

// Reshaper is a store that can rewrite every row of a measurement into the
// shape a reshape gives it, keeping a copy of what it held first. Every name
// it touches is the measurement named or the copy it makes.
type Reshaper interface {
	// Name is the sink's name in the config.
	Name() string
	// Reshape rewrites every row and returns the copy it kept, an Aside with
	// no Name when no row held an old tag. A failure wrapping ErrUntouched
	// left the store as it was.
	Reshape(ctx context.Context, spec ReshapeSpec, at time.Time) (Aside, error)
}

// Reshapers is one Reshaper per configured sink whose store a reshape can be
// applied to from here. InfluxDB is one whatever its release, and InfluxDB 2
// refuses every reshape, left as it was.
func Reshapers(clearers []Clearer) map[string]Reshaper {
	out := map[string]Reshaper{}
	for _, c := range clearers {
		if r, ok := c.(Reshaper); ok {
			out[c.Name()] = r
		}
	}
	return out
}

// isBool says whether the carry field is written as a boolean.
func (spec ReshapeSpec) isBool(field string) bool { return slices.Contains(spec.CarryBool, field) }

// rank is a value's place in the order an old tag's values are kept in:
// its position plus one, and 0 for a value not listed or a tag with no order.
func (spec ReshapeSpec) rank(tag, value string) int {
	return slices.Index(spec.Order[tag], value) + 1
}

// stringColumn is a column as the string a tag holds, empty when it is not
// one.
func stringColumn(r Row, col string) string {
	s, _ := r.Columns[col].(string)
	return s
}

// newShape says a row is in the new shape already: every old tag is absent
// or empty, as a 2.12.0 binary writes a row into a table nobody has reshaped
// yet, and as PostgreSQL keeps a key column a point no longer carries.
func (spec ReshapeSpec) newShape(r Row) bool {
	for _, t := range spec.OldTags {
		if stringColumn(r, t) != "" {
			return false
		}
	}
	return true
}

// compare orders two rows of one new identity in the order the fold keeps
// them, the one that compares last winning: a row in the new shape, and
// otherwise the row whose old tags, compared in the order named, each by its
// rank and then bytewise as a string, sort last.
func (spec ReshapeSpec) compare(a, b Row) int {
	if na, nb := spec.newShape(a), spec.newShape(b); na != nb {
		if na {
			return 1
		}
		return -1
	}
	for _, t := range spec.OldTags {
		va, vb := stringColumn(a, t), stringColumn(b, t)
		if c := cmp.Compare(spec.rank(t, va), spec.rank(t, vb)); c != 0 {
			return c
		}
		if c := strings.Compare(va, vb); c != 0 {
			return c
		}
	}
	return 0
}

// checkBools refuses a row whose old tag a boolean field is carried from
// holds anything but true, false or nothing.
func (spec ReshapeSpec) checkBools(r Row) error {
	for _, t := range spec.OldTags {
		if !spec.isBool(spec.Carry[t]) {
			continue
		}
		switch v := stringColumn(r, t); v {
		case "", "true", "false":
		default:
			return fmt.Errorf("a row of %s at %s holds %s %q, which the boolean %s cannot carry", spec.Measurement,
				r.Time.Format(time.RFC3339Nano), t, v, spec.Carry[t])
		}
	}
	return nil
}

// reshapeKey is a row's new identity: its instant and the value of each tag
// named, which is every tag of the row but the old ones.
func reshapeKey(r Row, tags []string) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(r.Time.UnixNano(), 10))
	for _, t := range tags {
		b.WriteString("\x00")
		b.WriteString(stringColumn(r, t))
	}
	return b.String()
}

// reshapeFold is the rows a store keeps of rows read from it, in the new
// shape: grouped by the new identity, the instant and the tags named, each
// group folded into one row as the fold of the spec says, the old tags gone
// and each carried into its field, unless the row holds the field already.
// Rows come back in the order each group first appeared. A value a boolean
// field cannot carry refuses the whole reshape.
func reshapeFold(spec ReshapeSpec, rows []Row, tags []string) ([]Row, error) {
	var order []string
	groups := map[string][]Row{}
	for _, r := range rows {
		if err := spec.checkBools(r); err != nil {
			return nil, err
		}
		k := reshapeKey(r, tags)
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	out := make([]Row, 0, len(order))
	for _, k := range order {
		out = append(out, spec.foldGroup(groups[k]))
	}
	return out, nil
}

// FoldRows is the rows a reshape keeps of the rows given, in the new shape,
// as every store applies it: what a test holds the fold of Settle to, so
// that a row a sweep writes since and the row the reshape made of the stored
// ones agree.
func FoldRows(spec ReshapeSpec, rows []Row) ([]Row, error) { return reshapeFold(spec, rows, spec.Tags) }

// foldGroup is the one row the rows of one new identity become. Every member
// gets its carries before the fold reads it, as the SQL's UPDATE gives every
// row its carries before the fold: a field the fold joins or adds up may be a
// carry field, and a row written before the reshape holds that value only in
// its old tag.
func (spec ReshapeSpec) foldGroup(members []Row) Row {
	members = slices.Clone(members)
	for i, r := range members {
		members[i] = spec.withCarries(r)
	}
	picked := members[0]
	for _, r := range members[1:] {
		if spec.compare(r, picked) > 0 {
			picked = r
		}
	}
	row := Row{Time: picked.Time, ID: picked.ID, Columns: maps.Clone(picked.Columns)}
	for _, t := range spec.OldTags {
		delete(row.Columns, t)
	}
	if spec.Fold.any() {
		spec.Fold.apply(row.Columns, members)
	}
	return row
}

// withCarries is the row with each old tag carried into its field, unless
// the row holds the field already, and the old tags still in place for the
// fold to compare rows by.
func (spec ReshapeSpec) withCarries(r Row) Row {
	out := Row{Time: r.Time, ID: r.ID, Columns: maps.Clone(r.Columns)}
	if out.Columns == nil {
		out.Columns = map[string]any{}
	}
	for _, t := range spec.OldTags {
		field := spec.Carry[t]
		tag := stringColumn(r, t)
		if carried(out.Columns[field]) || tag == "" {
			continue
		}
		if spec.isBool(field) {
			out.Columns[field] = tag == "true"
			continue
		}
		out.Columns[field] = tag
	}
	return out
}

// carried says a row holds a carry field already: a string that is not
// empty, or any other value.
func carried(v any) bool {
	switch s := v.(type) {
	case nil:
		return false
	case string:
		return s != ""
	}
	return true
}

// apply writes the fold of the members into the picked row's columns.
func (f ReshapeFold) apply(cols map[string]any, members []Row) {
	if f.Count != "" {
		cols[f.Count] = countOf(members, f.Count)
	}
	for _, field := range f.Summed {
		if total, found := sumColumn(members, field); found {
			cols[field] = total
		}
	}
	for _, field := range f.Largest {
		if most, found := largestColumn(members, field); found {
			cols[field] = most
		}
	}
	for _, field := range f.AnyTrue {
		if set, found := anyTrueOf(members, field); found {
			cols[field] = set
		}
	}
	for _, field := range f.Joined {
		var values []string
		for _, r := range members {
			values = append(values, stringColumn(r, field))
		}
		if joined := sink.JoinValues(values); joined != "" {
			cols[field] = joined
		}
	}
	for _, field := range f.Concat {
		if all := f.concat(members, field); all != "" {
			cols[field] = all
		}
	}
}

// concat is one field of every row, in the order of the rows' ConcatBy and
// then of the value, the empty ones left out, joined with commas.
func (f ReshapeFold) concat(rows []Row, field string) string {
	type entry struct{ by, value string }
	var all []entry
	for _, r := range rows {
		if v := stringColumn(r, field); v != "" {
			all = append(all, entry{stringColumn(r, f.ConcatBy), v})
		}
	}
	slices.SortStableFunc(all, func(a, b entry) int {
		if c := strings.Compare(a.by, b.by); c != 0 {
			return c
		}
		return strings.Compare(a.value, b.value)
	})
	values := make([]string, len(all))
	for i, e := range all {
		values[i] = e.value
	}
	return strings.Join(values, ",")
}

// countOf is how many items the rows stand for: the sum of their counts, a
// row that counts nothing counting one.
func countOf(rows []Row, field string) int64 {
	var n int64
	for _, r := range rows {
		c, ok := sink.Int64Field(r.Columns[field])
		if !ok {
			c = 1
		}
		n += c
	}
	return n
}

// anyTrueOf is whether any row holds the boolean true, and whether any holds
// a boolean at all.
func anyTrueOf(rows []Row, field string) (set, found bool) {
	for _, r := range rows {
		if b, ok := r.Columns[field].(bool); ok {
			set, found = set || b, true
		}
	}
	return set, found
}

// sumColumn adds one column up over the rows, as an integer when every row
// holds an integer.
func sumColumn(rows []Row, field string) (any, bool) {
	var whole int64
	var float float64
	integers, found := true, false
	for _, r := range rows {
		switch v := r.Columns[field].(type) {
		case int64:
			whole, float, found = whole+v, float+float64(v), true
		case int:
			whole, float, found = whole+int64(v), float+float64(v), true
		case float64:
			float, integers, found = float+v, false, true
		}
	}
	if integers {
		return whole, found
	}
	return float, found
}

// largestColumn is the largest of one numeric column over the rows, of the
// type the rows hold it as.
func largestColumn(rows []Row, field string) (any, bool) {
	var most any
	var best float64
	for _, r := range rows {
		var f float64
		switch v := r.Columns[field].(type) {
		case int64:
			f = float64(v)
		case int:
			f = float64(v)
		case float64:
			f = v
		default:
			continue
		}
		if most == nil || f > best {
			most, best = r.Columns[field], f
		}
	}
	return most, most != nil
}

// ── SQL ─────────────────────────────────────────────────────────────────────

// reshapeSQL is the reshape of one table in PostgreSQL, the statements one
// transaction runs, which reshapeFold's rule says in Go. key is the tags of
// the new identity beside "time", the columns the new primary key is made of.
type reshapeSQL struct {
	// declare adds every column the statements name that the table may
	// lack: each old tag and each key tag as the sink declares a tag, each
	// carry field, and the fold's count and joined fields.
	declare []string
	// check is a query that answers a row when a boolean carry field would
	// be handed a value it cannot hold; empty when none is carried.
	check string
	// rewrite is what each row becomes: the carries, the fold written into
	// the row each new identity keeps, and every other row of it deleted.
	rewrite []string
	// drop removes the old tags' columns; the primary key goes with them.
	drop string
	// key makes the new primary key, which a second row of one new
	// identity left behind would refuse.
	key string
}

// sqlKeyEqual is the condition that two rows, aliased a and b, are of one
// new identity.
func sqlKeyEqual(a, b string, key []string) string {
	parts := []string{a + `."time" = ` + b + `."time"`}
	for _, k := range key {
		parts = append(parts, a+"."+quoteIdent(k)+" IS NOT DISTINCT FROM "+b+"."+quoteIdent(k))
	}
	return strings.Join(parts, " AND ")
}

// sqlCoalesce opens a COALESCE, and sqlSetCoalesce the assignment of one in
// an UPDATE's SET, which keeps the value a row already has where the other
// side is NULL.
const (
	sqlCoalesce    = "COALESCE("
	sqlSetCoalesce = " = " + sqlCoalesce
)

// sqlOrderOf is the row of values a row aliased x is compared by, as
// compare compares two rows: whether it is in the new shape, then each old
// tag's rank, where the tag has an order, and its value bytewise.
func (spec ReshapeSpec) sqlOrderOf(x string) string {
	var empty []string
	for _, t := range spec.OldTags {
		empty = append(empty, sqlCoalesce+x+"."+quoteIdent(t)+", '') = ''")
	}
	parts := []string{"(" + strings.Join(empty, " AND ") + ")"}
	for _, t := range spec.OldTags {
		col := sqlCoalesce + x + "." + quoteIdent(t) + ", '')"
		if values := spec.Order[t]; len(values) > 0 {
			var rank strings.Builder
			rank.WriteString("CASE " + col)
			for i, v := range values {
				rank.WriteString(" WHEN " + sqlString(v) + " THEN " + strconv.Itoa(i+1))
			}
			parts = append(parts, rank.String()+" ELSE 0 END")
		}
		parts = append(parts, col+` COLLATE "C"`)
	}
	return "ROW(" + strings.Join(parts, ", ") + ")"
}

// sqlBeats is the condition that the row aliased w is kept over the row
// aliased d of the same new identity.
func (spec ReshapeSpec) sqlBeats(w, d string) string {
	return spec.sqlOrderOf(w) + " > " + spec.sqlOrderOf(d)
}

// reshapeStatements is the reshape of table, quoted as given, keyed after it
// by "time" and key.
func reshapeStatements(table string, spec ReshapeSpec, key []string) reshapeSQL {
	var out reshapeSQL
	add := func(col, typ string) {
		out.declare = append(out.declare, addColumn(table)+quoteIdent(col)+" "+typ)
	}
	for _, t := range slices.Concat(spec.OldTags, key) {
		add(t, "TEXT NOT NULL DEFAULT ''")
	}
	for _, t := range spec.OldTags {
		if spec.isBool(spec.Carry[t]) {
			add(spec.Carry[t], "BOOLEAN")
		} else {
			add(spec.Carry[t], "TEXT")
		}
	}
	if spec.Fold.Count != "" {
		add(spec.Fold.Count, "BIGINT")
	}
	// Every field the fold reads is declared, since a table holds a column
	// only for a field some row of it once carried, and the fold names each
	// whatever the table holds: a gh_fork table no row of which had forks
	// refused the whole reshape with "column m.forks does not exist", where
	// Go folds an absent field into nothing. Declared and empty, the column
	// folds into NULL, which is no value, as in Go. Every field a fold adds
	// up or keeps the largest of is an integer, as sink.foldRules writes it.
	for _, n := range slices.Concat(spec.Fold.Summed, spec.Fold.Largest) {
		add(n, "BIGINT")
	}
	for _, b := range spec.Fold.AnyTrue {
		add(b, "BOOLEAN")
	}
	for _, j := range slices.Concat(spec.Fold.Joined, spec.Fold.Concat) {
		add(j, "TEXT")
	}
	var bad []string
	var sets []string
	for _, t := range spec.OldTags {
		field, tag := quoteIdent(spec.Carry[t]), quoteIdent(t)
		if spec.isBool(spec.Carry[t]) {
			bad = append(bad, sqlCoalesce+tag+", '') NOT IN ('', 'true', 'false')")
			sets = append(sets, field+sqlSetCoalesce+field+", CASE "+tag+" WHEN 'true' THEN TRUE WHEN 'false' THEN FALSE END)")
			continue
		}
		sets = append(sets, field+" = COALESCE(NULLIF("+field+", ''), NULLIF("+tag+", ''))")
	}
	if len(bad) > 0 {
		out.check = "SELECT 1 FROM " + table + " WHERE " + strings.Join(bad, " OR ") + " LIMIT 1"
	}
	out.rewrite = append(out.rewrite, "UPDATE "+table+" SET "+strings.Join(sets, ", "))
	if spec.Fold.any() {
		out.rewrite = append(out.rewrite, spec.foldStatement(table, key))
	}
	out.rewrite = append(out.rewrite, deleteBeaten(table, sqlKeyEqual("b", "d", key)+" AND "+spec.sqlBeats("b", "d")))
	var drops []string
	for _, t := range spec.OldTags {
		drops = append(drops, "DROP COLUMN IF EXISTS "+quoteIdent(t))
	}
	out.drop = "ALTER TABLE " + table + " " + strings.Join(drops, ", ")
	cols := []string{quoteIdent("time")}
	for _, k := range key {
		cols = append(cols, quoteIdent(k))
	}
	out.key = "ALTER TABLE " + table + " ADD PRIMARY KEY (" + strings.Join(cols, ", ") + ")"
	return out
}

// deleteBeaten deletes from table every row d that another row b of the same
// table beats by the condition given, which names the two by those aliases.
func deleteBeaten(table, beats string) string {
	return "DELETE FROM " + table + " d WHERE EXISTS (SELECT 1 FROM " + table + " b WHERE " + beats + ")"
}

// foldStatement writes into the row each new identity keeps the fold of
// every row of that identity, as ReshapeFold.apply does in Go.
func (spec ReshapeSpec) foldStatement(table string, key []string) string {
	over := func(expr string) string {
		return "(SELECT " + expr + " FROM " + table + " m WHERE " + sqlKeyEqual("m", "w", key) + ")"
	}
	var sets []string
	f := spec.Fold
	if f.Count != "" {
		c := quoteIdent(f.Count)
		sets = append(sets, c+" = "+over("SUM(COALESCE(m."+c+", 1))"))
	}
	for _, s := range f.Summed {
		sets = append(sets, quoteIdent(s)+" = "+over("SUM(m."+quoteIdent(s)+")"))
	}
	for _, l := range f.Largest {
		sets = append(sets, quoteIdent(l)+" = "+over("MAX(m."+quoteIdent(l)+")"))
	}
	for _, b := range f.AnyTrue {
		sets = append(sets, quoteIdent(b)+sqlSetCoalesce+over("bool_or(m."+quoteIdent(b)+")")+", w."+quoteIdent(b)+")")
	}
	for _, j := range f.Joined {
		values := "array_remove(ARRAY(SELECT DISTINCT unnest(string_to_array(m." + quoteIdent(j) + ", ',')) " +
			`COLLATE "C" AS v FROM ` + table + " m WHERE " + sqlKeyEqual("m", "w", key) + " ORDER BY 1), '')"
		named := "array_remove(" + values + ", '(none)')"
		joined := "array_to_string(CASE WHEN cardinality(" + named + ") > 0 THEN " + named + " ELSE " + values +
			" END, ',')"
		sets = append(sets, quoteIdent(j)+" = COALESCE(NULLIF("+joined+", ''), w."+quoteIdent(j)+")")
	}
	for _, c := range f.Concat {
		by := `COALESCE(m.` + quoteIdent(f.ConcatBy) + `, '') COLLATE "C"`
		all := over("string_agg(NULLIF(m." + quoteIdent(c) + ", ''), ',' ORDER BY " + by + ", m." + quoteIdent(c) + ` COLLATE "C")`)
		sets = append(sets, quoteIdent(c)+sqlSetCoalesce+all+", w."+quoteIdent(c)+")")
	}
	return "UPDATE " + table + " w SET " + strings.Join(sets, ", ") + " WHERE NOT EXISTS (SELECT 1 FROM " + table +
		" b WHERE " + sqlKeyEqual("b", "w", key) + " AND " + spec.sqlBeats("b", "w") + ")"
}

// ReshapeBlock is a reshape of one measurement as one PostgreSQL statement,
// for the SQL file: a DO block is one transaction, and it does nothing where
// the table is not there or holds no old tag's column. Every statement inside
// names the measurement alone, which onlyTable holds it to before the block
// is written: these are this release's own statements, and the check is
// against its own mistakes. The new key is the time and the tags this
// release writes, since nothing here can ask the table what its key is.
func ReshapeBlock(spec ReshapeSpec) (string, error) { return reshapeBlock(spec, false) }

// TelegrafReshapeBlock is the reshape of one measurement for a PostgreSQL
// behind Telegraf, whose outputs.postgresql makes a table with no key and
// nullable tag columns, and appends every write: a daily row rewritten four
// times a day is four rows. ReshapeBlock's last step, a primary key on the
// new identity, failed there on two appended rows of one identity, and where
// it succeeded refused Telegraf's next write of any identity already stored,
// which drops its whole batch. So this block adds no key and drops none: it
// first keeps one row of each old identity, the last appended (the largest
// ctid, since Telegraf only appends), so that the fold counts an item once
// and not once a write; then carries, folds and keeps the winner of each new
// identity as the SQL file's block does; then keeps one of whatever ties
// remain, and drops the old tags' columns. A table whose tags Telegraf keeps
// in a table of their own (tags_as_foreign_keys) holds a tag_id column and
// no tag's, and is refused rather than passed over as reshaped.
func TelegrafReshapeBlock(spec ReshapeSpec) (string, error) { return reshapeBlock(spec, true) }

func reshapeBlock(spec ReshapeSpec, telegraf bool) (string, error) {
	if err := clearable(spec.Measurement); err != nil {
		return "", err
	}
	if len(spec.OldTags) == 0 {
		return "", fmt.Errorf("a reshape of %s names no old tag", spec.Measurement)
	}
	table := quoteIdent(spec.Measurement)
	key := slices.DeleteFunc(slices.Clone(spec.Tags), func(t string) bool {
		return slices.Contains(spec.OldTags, t)
	})
	sql := reshapeStatements(table, spec, key)
	var before, after []string
	if telegraf {
		before = []string{deleteBeaten(table, sqlKeyEqual("b", "d", slices.Concat(key, spec.OldTags))+" AND b.ctid > d.ctid")}
		after = []string{deleteBeaten(table, sqlKeyEqual("b", "d", key)+" AND b.ctid > d.ctid")}
		sql.key = ""
	}
	statements := slices.Concat(sql.declare, []string{sql.check}, before, sql.rewrite, after,
		[]string{sql.drop, sql.key})
	for _, s := range statements {
		if s == "" {
			continue
		}
		if err := onlyTable(s, table); err != nil {
			return "", fmt.Errorf("a reshape of %s names only %s, and %w: %.80q", spec.Measurement, table, err, s)
		}
	}
	olds := make([]string, len(spec.OldTags))
	for i, t := range spec.OldTags {
		olds[i] = sqlString(t)
	}
	column := func(names string) string {
		return "SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() " +
			"AND table_name = " + sqlString(spec.Measurement) + " AND column_name IN (" + names + ")"
	}
	var b strings.Builder
	b.WriteString("DO $ghchronicle_reshape$\nBEGIN\n")
	b.WriteString("IF to_regclass(" + sqlString(table) + ") IS NULL THEN RETURN; END IF;\n")
	if telegraf {
		b.WriteString("IF EXISTS (" + column("'tag_id'") + ") THEN RAISE EXCEPTION " +
			sqlString("a reshape of "+spec.Measurement+" found its tags in a table of their own "+
				"(tags_as_foreign_keys), which this block does not rewrite") + "; END IF;\n")
	}
	b.WriteString("IF NOT EXISTS (" + column(strings.Join(olds, ", ")) + ") THEN RETURN; END IF;\n")
	for _, s := range sql.declare {
		b.WriteString(s + ";\n")
	}
	if sql.check != "" {
		b.WriteString("IF EXISTS (" + sql.check + ") THEN RAISE EXCEPTION " +
			sqlString("a reshape of "+spec.Measurement+" found a value a boolean field cannot carry") + "; END IF;\n")
	}
	for _, s := range slices.Concat(before, sql.rewrite, after) {
		b.WriteString(s + ";\n")
	}
	if !telegraf {
		// The primary key goes by its own name, which only the catalog
		// knows: an old tag outside the key would otherwise leave it, and
		// the new key beside it is refused.
		b.WriteString("IF EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass(" + sqlString(table) +
			") AND contype = 'p') THEN EXECUTE (SELECT 'ALTER TABLE ' || " + sqlString(table) +
			" || ' DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint WHERE conrelid = to_regclass(" +
			sqlString(table) + ") AND contype = 'p'); END IF;\n")
	}
	b.WriteString(sql.drop + ";\n")
	if sql.key != "" {
		b.WriteString(sql.key + ";\n")
	}
	b.WriteString("END\n$ghchronicle_reshape$;")
	return b.String(), nil
}
