package teardown

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a Finder reads, and only reads. Each store is asked the narrowest
// question it answers whole, and what decides which rows go is worked out in
// Go over what it answered, the same for every store.

// The stores that can be asked which rows a prune removes, and remove them.
var (
	_ Finder = (*influx)(nil)
	_ Finder = (*postgres)(nil)
	_ Finder = (*elastic)(nil)
	_ Pruner = (*influx)(nil)
	_ Pruner = (*postgres)(nil)
	_ Pruner = (*elastic)(nil)
)

// supersededRuns is the one measurement with a candidate read: runs with a
// row waiting for approval, or an attempt stored at more than one second.
const supersededRuns = "gh_workflow_run"

// waitingForApproval is the conclusion GitHub gives a run waiting for a
// person to approve it.
const waitingForApproval = "action_required"

// renameSources is where a repository's id is stored beside its full name:
// the totals of every repository collected, and the account-wide
// measurements that name other people's repositories, which carry the field
// repo_id from 2.11.0 on.
var renameSources = []string{
	"gh_repo_total", "gh_star_given", "gh_external_contribution", "gh_upstream_repo",
	"gh_discussion_comment", "gh_notification",
}

// followTheName is the tags a rename changes with the full name.
var followTheName = []string{"full_name", "owner", "repo"}

// unsupported refuses a measurement no candidate read is written for.
func unsupported(measurement string) error {
	if measurement == supersededRuns {
		return nil
	}
	return fmt.Errorf("no row of %s is ever superseded by another: only %s has a candidate read", measurement,
		supersededRuns)
}

// Naming is what a rename changes in a row: the tag the old and the new name
// are asked by, and how a row under the old name reads under the new one.
type Naming struct {
	// Tag is full_name for a repository, and for an account the tag its
	// rows are written under, user or org.
	Tag      string
	From, To string
	// Account says the name is an account's login: Tag holding From reads as
	// To, and so do owner and the owner part of full_name, since every
	// repository of the account is renamed with it. A repository's rename
	// reads full_name, owner and repo as following the name.
	Account bool
}

// RepoNaming is a repository's rename from one full name to another.
func RepoNaming(from, to string) Naming { return Naming{Tag: "full_name", From: from, To: to} }

// AccountNaming is an account's rename, its rows written under tag.
func AccountNaming(tag, from, to string) Naming {
	return Naming{Tag: tag, From: from, To: to, Account: true}
}

// Key is a row as Doubled compares it: its instant and every tag named, a tag
// it lacks as the empty string, read under the new name. For a repository the
// tags that follow the name are left out; for an account each tag the login
// is in reads as the new login.
func (n Naming) Key(r Row, tags []string) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(r.Time.UnixNano(), 10))
	for _, t := range tags {
		if !n.Account && slices.Contains(followTheName, t) {
			continue
		}
		v, _ := r.Columns[t].(string)
		if n.Account {
			v = n.read(t, v)
		}
		b.WriteString("\x00")
		b.WriteString(v)
	}
	return b.String()
}

// read is one tag's value of a row under an account's new login.
func (n Naming) read(tag, v string) string {
	switch {
	case (tag == n.Tag || tag == "owner") && v == n.From:
		return n.To
	case tag == "full_name" && strings.HasPrefix(v, n.From+"/"):
		return n.To + strings.TrimPrefix(v, n.From)
	}
	return v
}

// doubled is, of the rows under from and under to, those whose identity the
// other name holds too.
func doubled(fromAll, toAll []Row, tags []string, n Naming) (fromRows, toRows []Row) {
	toKeys := map[string]bool{}
	for _, r := range toAll {
		toKeys[n.Key(r, tags)] = true
	}
	fromKeys := map[string]bool{}
	for _, r := range fromAll {
		if k := n.Key(r, tags); toKeys[k] {
			fromKeys[k] = true
			fromRows = append(fromRows, r)
		}
	}
	for _, r := range toAll {
		if fromKeys[n.Key(r, tags)] {
			toRows = append(toRows, r)
		}
	}
	return fromRows, toRows
}

// renamedIDs gathers, across measurements, every name each repository id is
// stored under and when.
type renamedIDs struct {
	names map[int64]map[string]*StoredName
	in    map[int64]map[string]map[string]bool
}

func newRenamedIDs() *renamedIDs {
	return &renamedIDs{names: map[int64]map[string]*StoredName{}, in: map[int64]map[string]map[string]bool{}}
}

// add is one id stored under one name in one measurement, from first to last.
func (r *renamedIDs) add(measurement string, id int64, name string, first, last time.Time) {
	if id <= 0 || name == "" {
		return
	}
	if r.names[id] == nil {
		r.names[id] = map[string]*StoredName{}
		r.in[id] = map[string]map[string]bool{}
	}
	if s := r.names[id][name]; s == nil {
		r.names[id][name] = &StoredName{FullName: name, First: first, Last: last}
	} else {
		if first.Before(s.First) {
			s.First = first
		}
		if last.After(s.Last) {
			s.Last = last
		}
	}
	if r.in[id][measurement] == nil {
		r.in[id][measurement] = map[string]bool{}
	}
	r.in[id][measurement][name] = true
}

// result is every id stored under more than one name, by id, each name
// ordered by its newest row.
func (r *renamedIDs) result() []RenamedID {
	var out []RenamedID
	for _, id := range slices.Sorted(maps.Keys(r.names)) {
		if len(r.names[id]) < 2 {
			continue
		}
		found := RenamedID{RepoID: id}
		for _, s := range r.names[id] {
			found.Names = append(found.Names, *s)
		}
		slices.SortFunc(found.Names, func(a, b StoredName) int {
			if c := a.Last.Compare(b.Last); c != 0 {
				return c
			}
			return strings.Compare(a.FullName, b.FullName)
		})
		for _, m := range slices.Sorted(maps.Keys(r.in[id])) {
			if len(r.in[id][m]) > 1 {
				found.In = append(found.In, m)
			}
		}
		out = append(out, found)
	}
	return out
}

// numberOf is a JSON number, or a number a store answered as a string, as an
// int64.
func numberOf(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := n.Float64()
		return int64(f), err == nil
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

// ── PostgreSQL ──────────────────────────────────────────────────────────────

// Superseded reads every row of the runs the candidate read names, in one
// query PostgreSQL answers from the table whatever its size.
func (p *postgres) Superseded(ctx context.Context, measurement string) ([]Row, error) {
	if err := unsupported(measurement); err != nil {
		return nil, err
	}
	conn, schema, err := p.open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(ctx) }()
	cols, err := p.columns(ctx, conn, measurement)
	if err != nil || !cols["run_id"] || !cols["attempt"] {
		return nil, err
	}
	table := quoteIdent(schema) + "." + quoteIdent(measurement)
	candidates := "SELECT run_id FROM " + table + ` WHERE run_id IS NOT NULL GROUP BY run_id, attempt ` +
		`HAVING count(DISTINCT date_trunc('second', "time")) > 1`
	if cols["conclusion"] {
		candidates = "SELECT run_id FROM " + table + " WHERE conclusion = " + sqlString(waitingForApproval) +
			" UNION " + candidates
	}
	rows, err := conn.Query(ctx, "SELECT * FROM "+table+" WHERE run_id IN ("+candidates+")")
	if err != nil {
		return nil, err
	}
	return postgresRows(rows)
}

// Doubled joins the table to itself on the instant and every tag named but
// the ones that follow the name, read as the empty string where NULL, and
// counts the rows under from.
func (p *postgres) Doubled(ctx context.Context, measurement string, tags []string, n Naming) (fromRows, toRows []Row,
	held int, err error,
) {
	from, to := n.From, n.To
	if clearErr := clearable(measurement); clearErr != nil {
		return nil, nil, 0, clearErr
	}
	conn, schema, err := p.open(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { _ = conn.Close(ctx) }()
	cols, err := p.columns(ctx, conn, measurement)
	if err != nil || !cols[n.Tag] {
		return nil, nil, 0, err
	}
	table := quoteIdent(schema) + "." + quoteIdent(measurement)
	name := quoteIdent(n.Tag)
	if countErr := conn.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE "+name+" = $1", from).Scan(&held); countErr != nil {
		return nil, nil, 0, countErr
	}
	if n.Account {
		fromRows, toRows, err = accountDoubled(ctx, conn, table, tags, n)
		return fromRows, toRows, held, err
	}
	same := []string{`b."time" = a."time"`}
	for _, t := range tags {
		if cols[t] && !slices.Contains(followTheName, t) {
			same = append(same, "coalesce(b."+quoteIdent(t)+", '') = coalesce(a."+quoteIdent(t)+", '')")
		}
	}
	q := "SELECT a.* FROM " + table + " a WHERE a.full_name = $1 AND EXISTS (SELECT 1 FROM " + table +
		" b WHERE b.full_name = $2 AND " + strings.Join(same, " AND ") + `) ORDER BY a."time"`
	for _, pair := range [][2]string{{from, to}, {to, from}} {
		rows, queryErr := conn.Query(ctx, q, pair[0], pair[1])
		if queryErr != nil {
			return nil, nil, 0, queryErr
		}
		read, readErr := postgresRows(rows)
		if readErr != nil {
			return nil, nil, 0, readErr
		}
		if pair[0] == from {
			fromRows = read
		} else {
			toRows = read
		}
	}
	return fromRows, toRows, held, nil
}

// accountDoubled is Doubled for an account's rename: every tag of an
// account's row may hold the login, the owner and the full name's owner among
// them, so the two logins' rows of the instants both hold are read and
// compared in Go, as InfluxDB's are.
func accountDoubled(ctx context.Context, conn *pgx.Conn, table string, tags []string, n Naming) (fromRows,
	toRows []Row, err error,
) {
	name := quoteIdent(n.Tag)
	var fromAll, toAll []Row
	q := "SELECT a.* FROM " + table + " a WHERE a." + name + " = $1 AND EXISTS (SELECT 1 FROM " + table +
		" b WHERE b." + name + ` = $2 AND b."time" = a."time") ORDER BY a."time"`
	for _, pair := range [][2]string{{n.From, n.To}, {n.To, n.From}} {
		rows, queryErr := conn.Query(ctx, q, pair[0], pair[1])
		if queryErr != nil {
			return nil, nil, queryErr
		}
		read, readErr := postgresRows(rows)
		if readErr != nil {
			return nil, nil, readErr
		}
		if pair[0] == n.From {
			fromAll = read
		} else {
			toAll = read
		}
	}
	fromRows, toRows = doubled(fromAll, toAll, tags, n)
	return fromRows, toRows, nil
}

// Renamed asks each table that holds a repository's id beside its name for
// every pair of the two and their first and last rows.
func (p *postgres) Renamed(ctx context.Context, since time.Time) ([]RenamedID, error) {
	conn, schema, err := p.open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(ctx) }()
	found := newRenamedIDs()
	for _, m := range renameSources {
		cols, colErr := p.columns(ctx, conn, m)
		if colErr != nil {
			return nil, colErr
		}
		if !cols["repo_id"] || !cols["full_name"] {
			continue
		}
		rows, queryErr := conn.Query(ctx, `SELECT repo_id::bigint, full_name, min("time"), max("time") FROM `+
			quoteIdent(schema)+"."+quoteIdent(m)+` WHERE repo_id IS NOT NULL AND "time" >= $1 GROUP BY 1, 2`, since.UTC())
		if queryErr != nil {
			return nil, queryErr
		}
		var id int64
		var name string
		var first, last time.Time
		if _, queryErr = pgx.ForEachRow(rows, []any{&id, &name, &first, &last}, func() error {
			found.add(m, id, name, first.UTC(), last.UTC())
			return nil
		}); queryErr != nil {
			return nil, queryErr
		}
	}
	return found.result(), nil
}
