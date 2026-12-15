package teardown

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestAPostgreSQLReshapeIsOneTransactionAfterACopy runs the PostgreSQL
// Reshaper against the database GHC_TEST_POSTGRES names, in a schema of its
// own: the table and its copy are the only names it makes or changes, the
// copy holds every row as it was, the table holds one row per new identity
// in the new shape and keyed by it, and a second reshape finds nothing. A
// boolean carry handed a word it cannot hold is refused before anything is
// changed.
func TestAPostgreSQLReshapeIsOneTransactionAfterACopy(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("GHC_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("GHC_TEST_POSTGRES names no PostgreSQL")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	schema := fmt.Sprintf("ghc_reshaper_%d", time.Now().UnixNano())
	exec := func(q string) {
		t.Helper()
		if _, execErr := conn.Exec(ctx, q); execErr != nil {
			t.Fatalf("%s: %v", q, execErr)
		}
	}
	exec("CREATE SCHEMA " + schema)
	t.Cleanup(func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE") })
	exec("CREATE TABLE " + schema + `.gh_commit ("time" TIMESTAMPTZ NOT NULL, full_name TEXT NOT NULL DEFAULT '', ` +
		`sha TEXT NOT NULL DEFAULT '', author TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', ` +
		`additions BIGINT, PRIMARY KEY ("time", full_name, sha, author, branch))`)
	exec("CREATE TABLE " + schema + `.gh_repo ("time" TIMESTAMPTZ NOT NULL, full_name TEXT NOT NULL DEFAULT '', ` +
		`stars BIGINT, PRIMARY KEY ("time", full_name))`)
	exec("INSERT INTO " + schema + `.gh_commit VALUES ('2026-11-09T00:06:59Z', 'o/r', '3fa2', 'bfs2021', 'main', 1), ` +
		`('2026-11-09T00:06:59Z', 'o/r', '3fa2', 'zgy', 'main', 2), ('2026-11-09T01:06:59Z', 'o/r', '9c1d', 'Jose', 'master', 3)`)
	exec("INSERT INTO " + schema + `.gh_repo VALUES ('2026-11-09T00:06:59Z', 'o/r', 3)`)

	store := &postgres{sink: &config.PostgresSink{DSN: withSearchPath(dsn, schema)}}
	bad := ReshapeSpec{
		Measurement: "gh_commit", OldTags: []string{"branch"}, Carry: map[string]string{"branch": "on_main"},
		CarryBool: []string{"on_main"},
	}
	if _, err = store.Reshape(ctx, bad, clearedAt); !errors.Is(err, ErrUntouched) {
		t.Fatalf("a boolean carried from main gave %v, want the reshape refused untouched", err)
	}
	aside, err := store.Reshape(ctx, authorSpec(), clearedAt)
	if err != nil || aside.Name != "gh_commit-"+clearedAt.UTC().Format(stampLayout) {
		t.Fatalf("Reshape = %+v, %v", aside, err)
	}
	var tables []string
	if err = conn.QueryRow(ctx, "SELECT array_agg(table_name::text ORDER BY table_name) FROM information_schema.tables "+
		"WHERE table_schema = $1", schema).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if strings.Join(tables, " ") != "gh_commit "+aside.Name+" gh_repo" {
		t.Errorf("the schema holds %v after the reshape", tables)
	}
	var kept, copied, stars int
	var authors, key string
	if err = conn.QueryRow(ctx, "SELECT (SELECT count(*) FROM "+schema+".gh_commit), (SELECT count(*) FROM "+schema+
		`."`+aside.Name+`"), (SELECT stars FROM `+schema+".gh_repo), (SELECT string_agg(commit_author || '/' || "+
		"default_branch, ',' ORDER BY sha) FROM "+schema+".gh_commit), (SELECT string_agg(a.attname, ',' ORDER BY "+
		"array_position(i.indkey::int2[], a.attnum)) FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid "+
		"AND a.attnum = ANY(i.indkey) WHERE i.indisprimary AND i.indrelid = to_regclass($1))", schema+".gh_commit").
		Scan(&kept, &copied, &stars, &authors, &key); err != nil {
		t.Fatal(err)
	}
	if kept != 2 || copied != 3 || stars != 3 || authors != "zgy/main,Jose/master" || key != "time,full_name,sha" {
		t.Errorf("after the reshape: %d rows, the copy %d, gh_repo %d stars, authors %s, key %s", kept, copied, stars,
			authors, key)
	}
	if again, againErr := store.Reshape(ctx, authorSpec(), clearedAt.Add(time.Hour)); againErr != nil || again.Name != "" {
		t.Errorf("a second reshape = %+v, %v", again, againErr)
	}
}

// withSearchPath is a DSN whose connections land in the schema named.
func withSearchPath(dsn, schema string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "search_path=" + schema
}

// TestAnElasticsearchReshapeCreatesBeforeItDeletes: the index is cloned, each
// commit stored twice is written once in the new shape before the documents
// it came from are deleted, a document already in the new shape is kept and
// wins, a fold that counts writes its sum over the document already there,
// and no document holds an old tag after.
func TestAnElasticsearchReshapeCreatesBeforeItDeletes(t *testing.T) {
	t.Parallel()
	c := newESCluster()
	cfg := c.serve(t)
	at := time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC)
	commit := func(sha, author string, fields map[string]any) sink.Point {
		tags := map[string]string{"full_name": "o/r", "sha": sha}
		if author != "" {
			tags["author"], tags["branch"] = author, "main"
		}
		return sink.Point{Measurement: "gh_commit", Time: at, Tags: tags, Fields: fields}
	}
	c.put(t, "ghchronicle-gh_commit",
		commit("3fa2", "bfs2021", map[string]any{"additions": 1}),
		commit("3fa2", "zgy", map[string]any{"additions": 2}),
		commit("9c1d", "", map[string]any{"additions": 3, "commit_author": "new", "default_branch": "main"}),
		commit("9c1d", "old", map[string]any{"additions": 4}),
	)
	store := &elastic{sink: cfg}
	aside, err := store.Reshape(t.Context(), authorSpec(), clearedAt)
	if err != nil || !strings.HasPrefix(aside.Name, "ghchronicle-gh_commit-") {
		t.Fatalf("Reshape = %+v, %v", aside, err)
	}
	docs := c.docs("ghchronicle-gh_commit")
	if len(docs) != 2 || len(c.docs(aside.Name)) != 4 {
		t.Fatalf("after the reshape the index holds %d documents and the clone %d", len(docs), len(c.docs(aside.Name)))
	}
	checkReshapedCommits(t, docs)
	firstDelete, lastCreate := -1, -1
	for n, line := range c.bulkLines() {
		switch line[0] {
		case "create", "index":
			lastCreate = n
		case "delete":
			if firstDelete < 0 {
				firstDelete = n
			}
		}
	}
	if firstDelete < lastCreate {
		t.Errorf("a document was deleted before every write of its page: %v", c.bulkLines())
	}
	before := len(c.bulkLines())
	if again, againErr := store.Reshape(t.Context(), authorSpec(), clearedAt.Add(time.Hour)); againErr != nil ||
		again.Name != "" {
		t.Errorf("a second reshape = %+v, %v", again, againErr)
	}
	if len(c.bulkLines()) != before {
		t.Error("a second reshape wrote")
	}
}

// checkReshapedCommits holds the documents an Elasticsearch reshape left to
// the new shape: no old tag, the commit stored twice zgy's, and the document
// already in the new shape kept.
func checkReshapedCommits(t *testing.T, docs map[string]map[string]any) {
	t.Helper()
	for _, d := range docs {
		if d["author"] != nil || d["branch"] != nil {
			t.Errorf("a document holds an old tag: %v", d)
		}
		switch d["sha"] {
		case "3fa2":
			if d["commit_author"] != "zgy" {
				t.Errorf("the commit stored twice became %v", d)
			}
		case "9c1d":
			if d["commit_author"] != "new" {
				t.Errorf("a document in the new shape lost to an old one: %v", d)
			}
		}
	}
}

// TestAnElasticsearchReshapeOfAFoldSumsIntoTheDocumentThere: a 409 is a
// document taken since, and a fold that counts writes its sum over a document
// already in the new shape.
func TestAnElasticsearchReshapeOfAFoldSumsIntoTheDocumentThere(t *testing.T) {
	t.Parallel()
	c := newESCluster()
	cfg := c.serve(t)
	at := time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC)
	star := func(login string, n int) sink.Point {
		tags := map[string]string{"full_name": "o/r"}
		if login != "" {
			tags["stargazer"] = login
		}
		return sink.Point{Measurement: "gh_star", Time: at, Tags: tags, Fields: map[string]any{"starred": n}}
	}
	c.put(t, "ghchronicle-gh_star", star("", 1), star("zgy", 1), star("AntFi03", 2))
	spec := ReshapeSpec{
		Measurement: "gh_star", OldTags: []string{"stargazer"}, Carry: map[string]string{"stargazer": "stargazer_login"},
		Fold: ReshapeFold{Count: "starred"}, Tags: []string{"full_name"},
	}
	if _, err := (&elastic{sink: cfg}).Reshape(t.Context(), spec, clearedAt); err != nil {
		t.Fatal(err)
	}
	docs := c.docs("ghchronicle-gh_star")
	if len(docs) != 1 {
		t.Fatalf("the index holds %v", docs)
	}
	for _, d := range docs {
		if fmt.Sprint(d["starred"]) != "4" {
			t.Errorf("the folded second counts %v, want 4", d["starred"])
		}
	}
}

// TestTheReshapeBlockRunsWhereTheFileIsReplayed runs the SQL file's block in
// the database GHC_TEST_POSTGRES names: it reshapes the table, does nothing
// a second time or where the table is not there, and leaves another table
// alone.
func TestTheReshapeBlockRunsWhereTheFileIsReplayed(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("GHC_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("GHC_TEST_POSTGRES names no PostgreSQL")
	}
	ctx := t.Context()
	schema := fmt.Sprintf("ghc_reshape_block_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE") })
	conn, err := pgx.Connect(ctx, withSearchPath(dsn, schema))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	block, err := ReshapeBlock(authorSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(ctx, block); err != nil {
		t.Fatalf("the block where the table is not there: %v", err)
	}
	for _, q := range []string{
		`CREATE TABLE gh_commit ("time" TIMESTAMPTZ NOT NULL, full_name TEXT NOT NULL DEFAULT '', sha TEXT NOT NULL ` +
			`DEFAULT '', author TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', additions BIGINT, ` +
			`PRIMARY KEY ("time", full_name, sha, author, branch))`,
		`CREATE TABLE gh_repo ("time" TIMESTAMPTZ NOT NULL, author TEXT NOT NULL DEFAULT '', PRIMARY KEY ("time", author))`,
		`INSERT INTO gh_commit VALUES ('2026-11-09T00:06:59Z', 'o/r', '3fa2', 'bfs2021', 'main', 1), ` +
			`('2026-11-09T00:06:59Z', 'o/r', '3fa2', 'zgy', 'main', 2)`,
		`INSERT INTO gh_repo VALUES ('2026-11-09T00:06:59Z', 'kept')`,
		block, block,
	} {
		if _, err = conn.Exec(ctx, q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	var n int
	var author, repo string
	if err = conn.QueryRow(ctx, "SELECT (SELECT count(*) FROM gh_commit), (SELECT commit_author FROM gh_commit), "+
		"(SELECT author FROM gh_repo)").Scan(&n, &author, &repo); err != nil {
		t.Fatal(err)
	}
	if n != 1 || author != "zgy" || repo != "kept" {
		t.Errorf("after the block: %d rows, author %s, gh_repo's %s", n, author, repo)
	}
}

// TestTheMilestoneBlockKeepsTheClosedDay replays the SQL file's block of the
// milestones' reshape where 2.11.0's rows were loaded: a day held open and
// closed at one 00:00, and the next day closed. The block keeps one row a
// day, both closed, the doubled day's at the closed reading, and the key
// without state. Twice, as a file replayed from its start runs it again.
func TestTheMilestoneBlockKeepsTheClosedDay(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("GHC_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("GHC_TEST_POSTGRES names no PostgreSQL")
	}
	ctx := t.Context()
	schema := fmt.Sprintf("ghc_reshape_milestone_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE") })
	conn, err := pgx.Connect(ctx, withSearchPath(dsn, schema))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	block, err := ReshapeBlock(ReshapeSpec{
		Measurement: "gh_milestone", OldTags: []string{"state"}, Carry: map[string]string{"state": "milestone_state"},
		Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
		Tags:  []string{"full_name", "milestone", "owner", "repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE gh_milestone ("time" TIMESTAMPTZ NOT NULL, full_name TEXT NOT NULL DEFAULT '', ` +
			`milestone TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL DEFAULT '', ` +
			`state TEXT NOT NULL DEFAULT '', progress DOUBLE PRECISION, issues BIGINT, seconds_to_close BIGINT, ` +
			`PRIMARY KEY ("time", full_name, milestone, owner, repo, state))`,
		`INSERT INTO gh_milestone VALUES ` +
			`('2026-11-14T00:00:00Z', 'o/r', '3.5.0', 'o', 'r', 'OPEN', 62.264150943396224, 125, NULL), ` +
			`('2026-11-14T00:00:00Z', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49, 1373999), ` +
			`('2026-11-15T00:00:00Z', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49, 1373999)`,
		block, block,
	} {
		if _, err = conn.Exec(ctx, q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	var got []string
	rows, err := conn.Query(ctx, `SELECT to_char("time" AT TIME ZONE 'UTC', 'MM-DD') || ' ' || milestone_state || ' ' || `+
		`progress || ' ' || issues || ' ' || seconds_to_close FROM gh_milestone ORDER BY "time"`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := "[11-14 CLOSED 100 49 1373999 11-15 CLOSED 100 49 1373999]"; fmt.Sprint(got) != want {
		t.Errorf("after the block the table holds %v, want %s", got, want)
	}
	var key string
	if err = conn.QueryRow(ctx, `SELECT string_agg(a.attname, ',' ORDER BY array_position(c.conkey, a.attnum)) `+
		`FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey) `+
		`WHERE c.conrelid = 'gh_milestone'::regclass AND c.contype = 'p'`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if key != "time,full_name,milestone,owner,repo" {
		t.Errorf("the table is keyed by %s", key)
	}
}

// TestTheTelegrafBlockFitsTheTableTelegrafMakes replays the block handed for
// the store behind Telegraf where Telegraf's outputs.postgresql made the
// tables: no key, nullable tag columns, every write appended, so a daily row
// rewritten through the day is several rows of one identity. The block keeps
// one row a day at the closed reading, counts a star appended twice once,
// leaves no key that would refuse Telegraf's next write of a stored identity,
// and runs twice as a replayed file would.
func TestTheTelegrafBlockFitsTheTableTelegrafMakes(t *testing.T) {
	t.Parallel()
	conn := telegrafSchema(t, "ghc_reshape_telegraf")
	milestones, err := TelegrafReshapeBlock(ReshapeSpec{
		Measurement: "gh_milestone", OldTags: []string{"state"}, Carry: map[string]string{"state": "milestone_state"},
		Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
		Tags:  []string{"full_name", "milestone", "owner", "repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	stars, err := TelegrafReshapeBlock(agreementSpecs()[2])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(milestones, "PRIMARY KEY") || strings.Contains(milestones, "DROP CONSTRAINT") {
		t.Errorf("the Telegraf block changes a key:\n%s", milestones)
	}
	for _, q := range []string{
		milestones,
		`CREATE TABLE gh_milestone ("time" timestamp without time zone, full_name text, milestone text, owner text, ` +
			`repo text, state text, progress double precision, issues bigint, seconds_to_close bigint)`,
		`INSERT INTO gh_milestone VALUES ` +
			`('2026-11-14 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'OPEN', 60, 124, NULL), ` +
			`('2026-11-14 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'OPEN', 62.5, 125, NULL), ` +
			`('2026-11-14 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49, 1373999), ` +
			`('2026-11-15 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49, 1373999), ` +
			`('2026-11-15 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49, 1373999)`,
		`CREATE TABLE gh_star ("time" timestamp without time zone, full_name text, stargazer text, size bigint)`,
		`INSERT INTO gh_star VALUES ('2026-11-14 08:00:00', 'o/r', 'ana', 1), ('2026-11-14 08:00:00', 'o/r', 'ana', 1), ` +
			`('2026-11-14 08:00:00', 'o/r', 'ben', 2)`,
		`CREATE TABLE gh_kept ("time" timestamp without time zone, state text)`,
		`INSERT INTO gh_kept VALUES ('2026-11-14 00:00:00', 'OPEN'), ('2026-11-14 00:00:00', 'OPEN')`,
		milestones, milestones, stars, stars,
		// Telegraf's next write of an identity already stored is appended.
		`INSERT INTO gh_milestone ("time", full_name, milestone, owner, repo, milestone_state, progress, issues) ` +
			`VALUES ('2026-11-15 00:00:00', 'o/r', '3.5.0', 'o', 'r', 'CLOSED', 100, 49)`,
	} {
		if _, err = conn.Exec(t.Context(), q); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
	}
	got := textRows(t, conn, `SELECT to_char("time", 'MM-DD') || ' ' || milestone_state || ' ' || progress || `+
		`' ' || issues FROM gh_milestone ORDER BY "time", ctid`)
	if want := "[11-14 CLOSED 100 49 11-15 CLOSED 100 49 11-15 CLOSED 100 49]"; fmt.Sprint(got) != want {
		t.Errorf("after the block and one more write the table holds %v, want %s", got, want)
	}
	got = textRows(t, conn, `SELECT concat_ws(' ', (SELECT starred FROM gh_star), (SELECT size FROM gh_star), `+
		`(SELECT count(*) FROM gh_kept), `+
		`(SELECT count(*) FROM pg_constraint WHERE conrelid IN ('gh_milestone'::regclass, 'gh_star'::regclass)), `+
		`(SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND column_name IN `+
		`('state', 'stargazer') AND table_name <> 'gh_kept'))`)
	// Two stars of size 3, gh_kept's two rows untouched, no constraint and
	// no old column.
	if fmt.Sprint(got) != "[2 3 2 0 0]" {
		t.Errorf("stars, size, gh_kept's rows, constraints and old columns are %v, want [2 3 2 0 0]", got)
	}
}

// TestTheTelegrafBlockRefusesTagsKeptApart: a table whose tags Telegraf keeps
// in a table of their own (tags_as_foreign_keys) holds tag_id and no tag's
// column, which the block would pass over as reshaped; it refuses it instead.
func TestTheTelegrafBlockRefusesTagsKeptApart(t *testing.T) {
	t.Parallel()
	conn := telegrafSchema(t, "ghc_reshape_telegraf_fk")
	if _, err := conn.Exec(t.Context(),
		`CREATE TABLE gh_issue ("time" timestamp without time zone, tag_id bigint, comments bigint)`); err != nil {
		t.Fatal(err)
	}
	foreign, err := TelegrafReshapeBlock(ReshapeSpec{
		Measurement: "gh_issue", OldTags: []string{"state"}, Carry: map[string]string{"state": "issue_state"},
		Tags: []string{"full_name"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(t.Context(), foreign); err == nil || !strings.Contains(err.Error(), "tags_as_foreign_keys") {
		t.Errorf("a table with its tags kept apart gave %v, want it refused", err)
	}
}

// telegrafSchema is a connection to a schema of its own, named from prefix,
// in the database GHC_TEST_POSTGRES names, dropped when the test ends; the
// test is skipped without one.
func telegrafSchema(t *testing.T, prefix string) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("GHC_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("GHC_TEST_POSTGRES names no PostgreSQL")
	}
	ctx := t.Context()
	schema := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.WithoutCancel(ctx)) })
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE") })
	conn, err := pgx.Connect(ctx, withSearchPath(dsn, schema))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	return conn
}

// textRows is every row q answers, each one text column.
func textRows(t *testing.T, conn *pgx.Conn, q string) []string {
	t.Helper()
	rows, err := conn.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
