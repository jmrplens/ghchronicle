package teardown

import (
	"context"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// at is an instant two rows of one new identity share.
var reshapeAt = time.Date(2026, 11, 9, 0, 6, 59, 0, time.UTC)

// reshapeRow is a stored row of the old shape.
func reshapeRow(at time.Time, cols map[string]any) Row {
	return Row{Time: at, Columns: cols}
}

// authorSpec is the commit author's reshape: two old tags carried as
// strings, rows picked one per commit.
func authorSpec() ReshapeSpec {
	return ReshapeSpec{
		Measurement: "gh_commit", OldTags: []string{"author", "branch"},
		Carry: map[string]string{"author": "commit_author", "branch": "default_branch"},
		Tags:  []string{"full_name", "sha"},
	}
}

func TestAnOldRowIsTurnedIntoTheNewShape(t *testing.T) {
	t.Parallel()
	got, err := reshapeFold(authorSpec(), []Row{reshapeRow(reshapeAt, map[string]any{
		"full_name": "o/r", "sha": "3fa2", "author": "zgy", "branch": "main", "additions": int64(3),
	})}, []string{"full_name", "sha"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"full_name": "o/r", "sha": "3fa2", "commit_author": "zgy", "default_branch": "main", "additions": int64(3),
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0].Columns, want) {
		t.Errorf("an old row became %v, want %v", got, want)
	}
}

func TestAFieldAlreadyThereWinsOverItsTag(t *testing.T) {
	t.Parallel()
	got, err := reshapeFold(authorSpec(), []Row{reshapeRow(reshapeAt, map[string]any{
		"full_name": "o/r", "sha": "3fa2", "author": "zgy", "branch": "main", "commit_author": "bfs2021",
	})}, []string{"full_name", "sha"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Columns["commit_author"] != "bfs2021" || got[0].Columns["default_branch"] != "main" {
		t.Errorf("a row holding its field became %v, want the field it held and the other carried", got[0].Columns)
	}
}

func TestTwoOldRowsFoldToTheOneWhoseTagsSortLast(t *testing.T) {
	t.Parallel()
	got, err := reshapeFold(authorSpec(), []Row{
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "3fa2", "author": "zgy", "branch": "main", "n": int64(1)}),
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "3fa2", "author": "bfs2021", "branch": "main", "pull_request": int64(1735)}),
	}, []string{"full_name", "sha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Columns["commit_author"] != "zgy" || got[0].Columns["pull_request"] != nil {
		t.Errorf("two rows of one commit became %v, want zgy's row alone", got)
	}
}

func TestARowInTheNewShapeWins(t *testing.T) {
	t.Parallel()
	got, err := reshapeFold(authorSpec(), []Row{
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "3fa2", "author": "zgy", "branch": "main"}),
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "3fa2", "commit_author": "bfs2021", "default_branch": "main"}),
	}, []string{"full_name", "sha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Columns["commit_author"] != "bfs2021" {
		t.Errorf("an old row beside one in the new shape became %v, want the new one", got)
	}
}

func TestABooleanCarryRefusesAWordItCannotHold(t *testing.T) {
	t.Parallel()
	spec := ReshapeSpec{
		Measurement: "gh_contribution_day_repo", OldTags: []string{"private"},
		Carry: map[string]string{"private": "repo_private"}, CarryBool: []string{"repo_private"},
	}
	got, err := reshapeFold(spec, []Row{
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/a", "private": "true"}),
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/b", "private": "false"}),
	}, []string{"full_name"})
	if err != nil || got[0].Columns["repo_private"] != true || got[1].Columns["repo_private"] != false {
		t.Errorf("true and false became %v (%v), want the booleans", got, err)
	}
	_, err = reshapeFold(spec, []Row{reshapeRow(reshapeAt, map[string]any{"full_name": "o/a", "private": "yes"})},
		[]string{"full_name"})
	if err == nil || !strings.Contains(err.Error(), `"yes"`) {
		t.Errorf("a boolean carried from yes gave %v, want a refusal naming it", err)
	}
	if block, blockErr := ReshapeBlock(spec); blockErr != nil || !strings.Contains(block, "RAISE EXCEPTION") {
		t.Errorf("the SQL file's block of a boolean carry checks nothing (%v):\n%s", blockErr, block)
	}
}

func TestTheOrderOfAnOldTagRanksBeforeItSortsAsAString(t *testing.T) {
	t.Parallel()
	spec := ReshapeSpec{
		Measurement: "gh_milestone", OldTags: []string{"state"}, Carry: map[string]string{"state": "milestone_state"},
		Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
	}
	for _, c := range []struct{ a, b, want string }{
		{"OPEN", "CLOSED", "CLOSED"},
		{"MERGED", "OPEN", "OPEN"},
		{"A", "B", "B"},
	} {
		got, err := reshapeFold(spec, []Row{
			reshapeRow(reshapeAt, map[string]any{"milestone": "3.5.0", "state": c.a}),
			reshapeRow(reshapeAt, map[string]any{"milestone": "3.5.0", "state": c.b}),
		}, []string{"milestone"})
		if err != nil || len(got) != 1 || got[0].Columns["milestone_state"] != c.want {
			t.Errorf("%s beside %s kept %v (%v), want %s", c.a, c.b, got, err, c.want)
		}
	}
}

// The 3.5.0 milestone's day of 2026-11-14 as production held it: read open
// by the day's first pass and closed by a later one at 14:48:01, both kept at
// the day's 00:00. The closed row equals the next day's field by field.
var (
	milestoneOpen = map[string]any{
		"state": "OPEN", "progress": 62.264150943396224, "issues": int64(125), "pull_requests": int64(87),
	}
	milestoneClosed = map[string]any{
		"state": "CLOSED", "progress": 100.0, "issues": int64(49), "pull_requests": int64(87),
		"seconds_to_close": int64(1373999),
	}
)

// milestoneDay is one of those two rows, with the tags 2.11.0 wrote.
func milestoneDay(fields map[string]any) Row {
	cols := map[string]any{
		"owner": "jmrplens", "repo": "gitlab-mcp-server", "full_name": "jmrplens/gitlab-mcp-server",
		"milestone": "3.5.0",
	}
	maps.Copy(cols, fields)
	return reshapeRow(time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC), cols)
}

// TestADoubledMilestoneDayKeepsItsClosedReading: the registry's order ranks
// CLOSED over OPEN, which as strings sort the other way, so the day keeps
// the closed row, its progress, its issues and the close time only it
// carries, whichever of the two the store hands over first.
func TestADoubledMilestoneDayKeepsItsClosedReading(t *testing.T) {
	t.Parallel()
	spec := ReshapeSpec{
		Measurement: "gh_milestone", OldTags: []string{"state"}, Carry: map[string]string{"state": "milestone_state"},
		Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
		Tags:  []string{"full_name", "milestone", "owner", "repo"},
	}
	want := map[string]any{
		"owner": "jmrplens", "repo": "gitlab-mcp-server", "full_name": "jmrplens/gitlab-mcp-server",
		"milestone": "3.5.0", "milestone_state": "CLOSED", "progress": 100.0, "issues": int64(49),
		"pull_requests": int64(87), "seconds_to_close": int64(1373999),
	}
	for _, rows := range [][]Row{
		{milestoneDay(milestoneOpen), milestoneDay(milestoneClosed)},
		{milestoneDay(milestoneClosed), milestoneDay(milestoneOpen)},
	} {
		got, err := reshapeFold(spec, rows, spec.Tags)
		if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Columns, want) {
			t.Errorf("the doubled day became %v (%v), want %v", got, err, want)
		}
	}
	spec.Order = nil
	if got, _ := reshapeFold(spec, []Row{milestoneDay(milestoneOpen), milestoneDay(milestoneClosed)},
		spec.Tags); got[0].Columns["milestone_state"] != "OPEN" {
		t.Errorf("without the order the day kept %v, and the order would be needed for nothing", got[0].Columns)
	}
}

func TestAFoldOfStoredRowsSumsCountsAndJoinsValues(t *testing.T) {
	t.Parallel()
	spec := ReshapeSpec{
		Measurement: "gh_star", OldTags: []string{"stargazer"}, Carry: map[string]string{"stargazer": "stargazer_login"},
		Fold: ReshapeFold{
			Count: "starred", Summed: []string{"size"}, Largest: []string{"rules"},
			AnyTrue: []string{"live"}, Joined: []string{"stargazer_logins"},
		},
	}
	got, err := reshapeFold(spec, []Row{
		reshapeRow(reshapeAt, map[string]any{
			"full_name": "o/r", "stargazer": "zgy", "starred": int64(2), "size": int64(3),
			"rules": int64(1), "live": false, "stargazer_logins": "zgy",
		}),
		reshapeRow(reshapeAt, map[string]any{
			"full_name": "o/r", "stargazer": "AntFi03", "size": int64(4),
			"rules": int64(7), "live": true, "stargazer_logins": "(none)",
		}),
	}, []string{"full_name"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"full_name": "o/r", "stargazer_login": "zgy", "starred": int64(3), "size": int64(7),
		"rules": int64(7), "live": true, "stargazer_logins": "zgy",
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0].Columns, want) {
		t.Errorf("a folded second became %v, want %v", got, want)
	}
}

// TestAJoinedCarryFieldJoinsEveryMembersTag: a row written before the reshape
// holds its login only in the old tag, so the fold joins the logins only once
// every member has its carry, as the SQL gives every row its carry before it
// folds.
func TestAJoinedCarryFieldJoinsEveryMembersTag(t *testing.T) {
	t.Parallel()
	spec := joinedCarrySpec()
	got, err := reshapeFold(spec, agreementRows(spec), spec.Tags)
	if err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{
		{"full_name": "o/r", "stargazer": "AntFi03,antonfm-itx", "starred": int64(2), "n": int64(2)},
		{"full_name": "o/r", "stargazer": "bob,zed", "starred": int64(3), "n": int64(4)},
	}
	if len(got) != len(want) {
		t.Fatalf("the seconds became %v, want %v", got, want)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i].Columns, want[i]) {
			t.Errorf("second %d became %v, want %v", i, got[i].Columns, want[i])
		}
	}
}

// TestTheReshapeBlockNamesTheMeasurementAlone: every statement of the block
// is held to the measurement, and a spec whose name would let it reach
// another table is refused.
func TestTheReshapeBlockNamesTheMeasurementAlone(t *testing.T) {
	t.Parallel()
	spec := agreementSpecs()[2]
	block, err := ReshapeBlock(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`DELETE FROM "gh_star" d WHERE EXISTS`, `ALTER TABLE "gh_star" ADD PRIMARY KEY ("time", "full_name")`,
		`COLLATE "C"`, `DROP COLUMN IF EXISTS "stargazer"`, "IF to_regclass", "string_to_array",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the block lacks %s:\n%s", want, block)
		}
	}
	for _, name := range []string{`gh_star" ; DROP TABLE "x`, "gh_star; DROP"} {
		bad := spec
		bad.Measurement = name
		if _, refused := ReshapeBlock(bad); refused == nil {
			t.Errorf("a reshape of %q was written", name)
		}
	}
	if onlyTable(`UPDATE "gh_star" w SET "n" = (SELECT 1 FROM "gh_other" m)`, `"gh_star"`) == nil {
		t.Error("the guard let a statement name another table")
	}
	ordered := agreementSpecs()[1]
	if withOrder, _ := ReshapeBlock(ordered); !strings.Contains(withOrder, "WHEN 'CLOSED' THEN 2") {
		t.Errorf("an order is not in the block:\n%s", withOrder)
	}
	if plain, _ := ReshapeBlock(authorSpec()); strings.Contains(plain, "CASE COALESCE") {
		t.Errorf("a reshape with no order ranks its tags:\n%s", plain)
	}
}

// agreementSpecs is one spec of each mode the fold has: pick, an order, the
// measurement's fold and a boolean carry.
func agreementSpecs() []ReshapeSpec {
	return []ReshapeSpec{
		authorSpec(),
		{
			Measurement: "gh_milestone", OldTags: []string{"state"},
			Carry: map[string]string{"state": "milestone_state"}, Order: map[string][]string{"state": {"OPEN", "CLOSED"}},
			Tags: []string{"full_name", "milestone"},
		},
		{
			Measurement: "gh_star", OldTags: []string{"stargazer"},
			Carry: map[string]string{"stargazer": "stargazer_login"},
			Fold: ReshapeFold{
				Count: "starred", Summed: []string{"size"}, Largest: []string{"rules"},
				AnyTrue: []string{"live"}, Joined: []string{"stargazer_logins"},
			},
			Tags: []string{"full_name"},
		},
		{
			Measurement: "gh_contribution_day_repo", OldTags: []string{"private"},
			Carry: map[string]string{"private": "repo_private"}, CarryBool: []string{"repo_private"},
			Tags: []string{"full_name"},
		},
		joinedCarrySpec(),
		concatSpec(),
		absentFoldSpec(),
	}
}

// absentFoldSpec is a fold of fields no stored row carries, as a gh_fork
// table 2.11.0 wrote holds no listed and may hold no forks: Go folds them into
// nothing, and the SQL into NULL in a column it declares, which is the same.
func absentFoldSpec() ReshapeSpec {
	return ReshapeSpec{
		Measurement: "gh_fork_absent", OldTags: []string{"by"},
		Carry: map[string]string{"by": "forked_by"},
		Fold: ReshapeFold{
			Count: "forked", Summed: []string{"forks"}, Largest: []string{"stars", "rank"},
			AnyTrue: []string{"listed"}, Joined: []string{"forked_by"},
		},
		Tags: []string{"full_name"},
	}
}

// concatSpec is gh_repo_activity's fold, as Settle folds it: events added
// up, every actor joined, and every branch concatenated in the order of the
// actors, then of the branches, each bytewise, duplicates kept.
func concatSpec() ReshapeSpec {
	return ReshapeSpec{
		Measurement: "gh_repo_activity", OldTags: []string{"actor"},
		Carry: map[string]string{"actor": "actor_login"},
		Fold: ReshapeFold{
			Summed: []string{"events"}, Joined: []string{"actor_login"},
			Concat: []string{"ref_name"}, ConcatBy: "actor_login",
		},
		Tags: []string{"full_name", "activity"},
	}
}

// joinedCarrySpec is a reshape whose joined field is the carry field itself,
// as item 20's logins are: the stargazer tag becomes the field stargazer,
// which the fold joins over every row of the second.
func joinedCarrySpec() ReshapeSpec {
	return ReshapeSpec{
		Measurement: "gh_star_login", OldTags: []string{"user"},
		Carry: map[string]string{"user": "stargazer"},
		Fold:  ReshapeFold{Count: "starred", Joined: []string{"stargazer"}},
		Tags:  []string{"full_name"},
	}
}

// agreementRows is the stored rows each spec is run over, in both engines.
func agreementRows(spec ReshapeSpec) []Row {
	second := reshapeAt.Add(time.Second)
	switch spec.Measurement {
	case "gh_commit":
		return []Row{
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "a", "author": "zgy", "branch": "main", "n": int64(1)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "sha": "a", "author": "bfs2021", "branch": "main", "n": int64(2)}),
			// Bytewise Zed sorts before abc; by PostgreSQL's default
			// collation it sorts after.
			reshapeRow(second, map[string]any{"full_name": "o/r", "sha": "b", "author": "Zed", "branch": "main", "n": int64(3)}),
			reshapeRow(second, map[string]any{"full_name": "o/r", "sha": "b", "author": "abc", "branch": "main", "n": int64(4)}),
			reshapeRow(second, map[string]any{
				"full_name": "o/r", "sha": "c", "author": "x", "branch": "master",
				"commit_author": "y", "n": int64(5),
			}),
			reshapeRow(second, map[string]any{
				"full_name": "o/r", "sha": "d", "author": "", "branch": "",
				"commit_author": "new", "default_branch": "main", "n": int64(6),
			}),
			reshapeRow(second, map[string]any{"full_name": "o/r", "sha": "d", "author": "old", "branch": "main", "n": int64(7)}),
		}
	case "gh_milestone":
		return []Row{
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "1", "state": "OPEN", "n": int64(1)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "1", "state": "CLOSED", "n": int64(2)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "2", "state": "MERGED", "n": int64(3)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "2", "state": "OPEN", "n": int64(4)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "3", "state": "A", "n": int64(5)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "milestone": "3", "state": "B", "n": int64(6)}),
			milestoneDay(milestoneOpen), milestoneDay(milestoneClosed),
		}
	case "gh_star":
		return []Row{
			reshapeRow(reshapeAt, map[string]any{
				"full_name": "o/r", "stargazer": "zgy", "starred": int64(2),
				"size": int64(3), "rules": int64(1), "live": false, "stargazer_logins": "zgy",
			}),
			reshapeRow(reshapeAt, map[string]any{
				"full_name": "o/r", "stargazer": "AntFi03", "size": int64(4),
				"rules": int64(7), "live": true, "stargazer_logins": "(none)",
			}),
			reshapeRow(reshapeAt, map[string]any{
				"full_name": "o/r", "stargazer": "antonfm-itx", "starred": int64(1),
				"stargazer_logins": "b,antonfm-itx",
			}),
			reshapeRow(second, map[string]any{
				"full_name": "o/r", "stargazer": "solo", "starred": int64(1),
				"stargazer_logins": "(none)",
			}),
		}
	case "gh_repo_activity":
		return []Row{
			// Bytewise Zed sorts before abc, so its branches come first.
			reshapeRow(reshapeAt, map[string]any{
				"full_name": "o/r", "activity": "force_push", "actor": "abc", "events": int64(2), "ref_name": "b,a",
			}),
			reshapeRow(reshapeAt, map[string]any{
				"full_name": "o/r", "activity": "force_push", "actor": "Zed", "events": int64(1), "ref_name": "a",
			}),
			reshapeRow(second, map[string]any{
				"full_name": "o/r", "activity": "push", "actor": "abc", "events": int64(1), "ref_name": "main",
			}),
		}
	case "gh_fork_absent":
		return []Row{
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "by": "santo-git-glitch", "stars": int64(1)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "by": "arifulislamsanto", "stars": int64(3)}),
			reshapeRow(second, map[string]any{"full_name": "o/r", "by": "solo", "stars": int64(2)}),
		}
	case "gh_star_login":
		return []Row{
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "user": "AntFi03", "n": int64(1)}),
			reshapeRow(reshapeAt, map[string]any{"full_name": "o/r", "user": "antonfm-itx", "n": int64(2)}),
			// A row a 2.12.0 binary wrote into the table before it was
			// reshaped, beside a stored one of the same second.
			reshapeRow(second, map[string]any{"full_name": "o/r", "user": "bob", "n": int64(3)}),
			reshapeRow(second, map[string]any{
				"full_name": "o/r", "user": "", "stargazer": "zed", "starred": int64(2), "n": int64(4),
			}),
		}
	}
	return []Row{
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/a", "private": "true", "n": int64(1)}),
		reshapeRow(reshapeAt, map[string]any{"full_name": "o/b", "private": "false", "n": int64(2)}),
		reshapeRow(second, map[string]any{"full_name": "o/a", "private": "false", "n": int64(3)}),
		reshapeRow(second, map[string]any{"full_name": "o/a", "private": "true", "n": int64(4)}),
	}
}

// TestTheReshapeFoldAgreesInGoAndSQL runs each mode of the fold through
// reshapeFold and through the statements PostgreSQL, the SQL file and the
// store behind Telegraf are handed, over the same rows, and compares what each
// keeps. It needs a PostgreSQL whose default collation is not "C", named in
// GHC_TEST_POSTGRES; the containerised suite runs it against its own.
func TestTheReshapeFoldAgreesInGoAndSQL(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("GHC_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("GHC_TEST_POSTGRES names no PostgreSQL")
	}
	for _, problem := range reshapeAgreement(context.Background(), dsn) {
		t.Error(problem)
	}
}

// reshapeAgreement is every difference between what reshapeFold and the SQL
// keep of the agreement rows, in a PostgreSQL the DSN names, in a schema of
// its own that it drops again.
func reshapeAgreement(ctx context.Context, dsn string) []string {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return []string{err.Error()}
	}
	defer func() { _ = conn.Close(ctx) }()
	schema := fmt.Sprintf("ghc_reshape_%d", time.Now().UnixNano())
	if _, err = conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		return []string{err.Error()}
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE") }()
	var out []string
	for _, spec := range agreementSpecs() {
		rows := agreementRows(spec)
		key := spec.Tags
		want, foldErr := reshapeFold(spec, rows, key)
		if foldErr != nil {
			out = append(out, spec.Measurement+": "+foldErr.Error())
			continue
		}
		got, sqlErr := reshapeInPostgres(ctx, conn, schema, spec, rows, key)
		if sqlErr != nil {
			out = append(out, spec.Measurement+": "+sqlErr.Error())
			continue
		}
		if !reflect.DeepEqual(byKey(want, key), byKey(got, key)) {
			out = append(out, fmt.Sprintf("%s: Go keeps %v\nand SQL keeps %v", spec.Measurement, byKey(want, key),
				byKey(got, key)))
		}
	}
	return out
}

// byKey is the rows by their new identity, each its columns as strings.
func byKey(rows []Row, key []string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, r := range rows {
		cols := map[string]string{}
		for k, v := range r.Columns {
			if v != nil {
				cols[k] = fmt.Sprint(v)
			}
		}
		out[reshapeKey(r, key)] = cols
	}
	return out
}

// reshapeInPostgres writes the rows into a table keyed by the old shape, as
// the sink makes one, runs the reshape's statements, and reads what is left.
func reshapeInPostgres(ctx context.Context, conn *pgx.Conn, schema string, spec ReshapeSpec, rows []Row,
	key []string,
) ([]Row, error) {
	table := quoteIdent(schema) + "." + quoteIdent(spec.Measurement)
	if err := createOldTable(ctx, conn, table, rows, slices.Concat(key, spec.OldTags)); err != nil {
		return nil, err
	}
	for _, r := range rows {
		if err := insertRow(ctx, conn, table, r); err != nil {
			return nil, err
		}
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = pgReshape(ctx, tx, table, reshapeStatements(table, spec, key)); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return readRows(ctx, conn, table, key)
}

// createOldTable makes a table as the sink makes one: the tags its key, each
// other column typed as the rows hold it.
func createOldTable(ctx context.Context, conn *pgx.Conn, table string, rows []Row, tags []string) error {
	types := map[string]string{}
	for _, r := range rows {
		for k, v := range r.Columns {
			switch v.(type) {
			case int64:
				types[k] = "BIGINT"
			case float64:
				types[k] = "DOUBLE PRECISION"
			case bool:
				types[k] = "BOOLEAN"
			default:
				types[k] = "TEXT"
			}
		}
	}
	cols := []string{`"time" TIMESTAMPTZ NOT NULL`}
	pk := []string{`"time"`}
	for _, tag := range tags {
		cols = append(cols, quoteIdent(tag)+" TEXT NOT NULL DEFAULT ''")
		pk = append(pk, quoteIdent(tag))
	}
	for _, col := range slices.Sorted(maps.Keys(types)) {
		if !slices.Contains(tags, col) {
			cols = append(cols, quoteIdent(col)+" "+types[col])
		}
	}
	_, err := conn.Exec(ctx, "CREATE TABLE "+table+" ("+strings.Join(cols, ", ")+", PRIMARY KEY ("+
		strings.Join(pk, ", ")+"))")
	return err
}

// insertRow writes one row.
func insertRow(ctx context.Context, conn *pgx.Conn, table string, r Row) error {
	cols := []string{`"time"`}
	args := []any{r.Time}
	marks := []string{"$1"}
	for _, k := range slices.Sorted(maps.Keys(r.Columns)) {
		cols = append(cols, quoteIdent(k))
		args = append(args, r.Columns[k])
		marks = append(marks, fmt.Sprintf("$%d", len(args)))
	}
	_, err := conn.Exec(ctx, "INSERT INTO "+table+" ("+strings.Join(cols, ", ")+") VALUES ("+
		strings.Join(marks, ", ")+")", args...)
	return err
}

// readRows is every row of the table, a NULL and an empty string outside the
// key left out, as reshapeFold leaves out a column a row lacks.
func readRows(ctx context.Context, conn *pgx.Conn, table string, key []string) ([]Row, error) {
	res, err := conn.Query(ctx, "SELECT * FROM "+table)
	if err != nil {
		return nil, err
	}
	var out []Row
	for res.Next() {
		values, valErr := res.Values()
		if valErr != nil {
			return nil, valErr
		}
		r := Row{Columns: map[string]any{}}
		for i, f := range res.FieldDescriptions() {
			if f.Name == "time" {
				at, _ := values[i].(time.Time)
				r.Time = at.UTC()
				continue
			}
			if s, isString := values[i].(string); values[i] == nil || isString && s == "" && !slices.Contains(key, f.Name) {
				continue
			}
			r.Columns[f.Name] = values[i]
		}
		out = append(out, r)
	}
	return out, res.Err()
}

// TestAConcatenatedFieldKeepsEveryValueInTheOrderOfItsRows: the branches of
// the activities of one second are every branch of every row, in the order of
// the rows' actors and then bytewise, duplicates kept, and the empty left out;
// a field the fold concatenates is no joined one.
func TestAConcatenatedFieldKeepsEveryValueInTheOrderOfItsRows(t *testing.T) {
	t.Parallel()
	spec := concatSpec()
	got, err := reshapeFold(spec, agreementRows(spec), spec.Tags)
	if err != nil || len(got) != 2 {
		t.Fatalf("the fold kept %v, %v", got, err)
	}
	force := got[0].Columns
	if force["ref_name"] != "a,b,a" || force["actor_login"] != "Zed,abc" || force["events"] != int64(3) {
		t.Errorf("the folded second = %v, want ref_name a,b,a, both actors and 3 events", force)
	}
	if got[1].Columns["ref_name"] != "main" || got[1].Columns["actor_login"] != "abc" {
		t.Errorf("a second of one row = %v", got[1].Columns)
	}
}
