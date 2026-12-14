package teardown

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestTheSQLFileMovesInOneStatementThatNamesOneTable: the move written into
// the file is one DO block, one transaction where it is replayed, that does
// nothing without the table, names no table but the measurement and its own
// temporary one, and deletes only rows on a whole second that carry an id.
func TestTheSQLFileMovesInOneStatementThatNamesOneTable(t *testing.T) {
	t.Parallel()
	block := MoveBlock(MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url"})
	t.Log(block)
	for _, want := range []string{
		"DO $ghchronicle_move$\nBEGIN\nIF to_regclass('\"gh_workflow_job\"') IS NULL THEN RETURN; END IF;\n",
		`ALTER TABLE "gh_workflow_job" ADD COLUMN IF NOT EXISTS "job_id" BIGINT;`,
		`DELETE FROM "gh_workflow_job" WHERE date_trunc('second', "time") = "time" AND (("job_id" IS NOT NULL) OR ` +
			`("job_id" IS NULL AND "url" ~ '/job/[0-9]+$'));`,
		`INSERT INTO "gh_workflow_job" SELECT * FROM ghchronicle_moving ON CONFLICT DO NOTHING;`,
		"END\n$ghchronicle_move$;",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the move lacks %s:\n%s", want, block)
		}
	}
	for line := range strings.SplitSeq(block, "\n") {
		for _, verb := range []string{"DELETE FROM ", "INSERT INTO ", "UPDATE ", "ALTER TABLE ", "DROP TABLE "} {
			if !strings.HasPrefix(line, verb) {
				continue
			}
			target := strings.TrimSuffix(strings.Fields(strings.TrimPrefix(line, verb))[0], ";")
			if target != `"gh_workflow_job"` && target != movingTable {
				t.Errorf("the move reaches %s: %s", target, line)
			}
		}
	}
	runs := MoveBlock(MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"})
	if strings.Contains(runs, "url") || strings.Contains(runs, "job") {
		t.Errorf("the move of runs reads anything but run_id:\n%s", runs)
	}
}

// TestAJobsIDIsReadAsSQLReadsIt: the id a move of InfluxDB 3 or Elasticsearch
// reads from a job's url is the one PostgreSQL's statements read with
// idInURL, the digits after the last "/job/", so a repository or an owner
// named job is movable in every store or in none.
func TestAJobsIDIsReadAsSQLReadsIt(t *testing.T) {
	t.Parallel()
	spec := MoveSpec{Measurement: "gh_workflow_job", Moved: "job_id", MovedFrom: "url"}
	sqlReads := regexp.MustCompile(idInURL(spec.Measurement))
	for _, c := range []struct {
		url string
		id  int64
	}{
		{"https://github.com/o/r/actions/runs/1/job/55001234567", 55001234567},
		{"https://github.com/o/job/actions/runs/1/job/55001234567", 55001234567},
		{"https://github.com/job/r/actions/runs/1/job/55001234567", 55001234567},
		{"https://github.com/job/job/actions/runs/1/job/7", 7},
		{"https://github.com/o/r/actions/runs/1/job/55001234567/logs", 0},
		{"https://github.com/o/r/actions/runs/1/job/", 0},
		{"https://github.com/o/r/actions/runs/1/job/12a", 0},
		{"https://github.com/o/job/actions/runs/1", 0},
		{"", 0},
	} {
		id, ok := IDOf(spec, map[string]any{"url": c.url})
		if id != c.id && ok || ok != (c.id > 0) {
			t.Errorf("IDOf(%q) = %d, %v, want %d", c.url, id, ok, c.id)
		}
		if sqlReads.MatchString(c.url) != ok {
			t.Errorf("%q is movable to SQL: %v, and to IDOf: %v", c.url, sqlReads.MatchString(c.url), ok)
		}
	}
}

// TestAReviewsIDIsReadByItsOwnMarker: a review's url carries its id after
// "#pullrequestreview-", read alike in Go and in SQL, and a measurement whose
// urls carry no id reads none, whatever its url ends in.
func TestAReviewsIDIsReadByItsOwnMarker(t *testing.T) {
	t.Parallel()
	spec := MoveSpec{Measurement: "gh_pull_request_review", Moved: "review_id", MovedFrom: "url"}
	sqlReads := regexp.MustCompile(idInURL(spec.Measurement))
	for _, c := range []struct {
		url string
		id  int64
	}{
		{"https://github.com/jmrplens/jmrp.io/pull/745#pullrequestreview-3412345678", 3412345678},
		{"https://github.com/o/r/pull/1#pullrequestreview-", 0},
		{"https://github.com/o/r/pull/1#pullrequestreview-12#x", 0},
		{"https://github.com/o/r/actions/runs/1/job/7", 0},
	} {
		id, ok := IDOf(spec, map[string]any{"url": c.url})
		if id != c.id && ok || ok != (c.id > 0) {
			t.Errorf("IDOf(%q) = %d, %v, want %d", c.url, id, ok, c.id)
		}
		if sqlReads.MatchString(c.url) != ok {
			t.Errorf("%q is movable to SQL: %v, and to IDOf: %v", c.url, sqlReads.MatchString(c.url), ok)
		}
	}
	if id, ok := IDOf(MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id", MovedFrom: "url"},
		map[string]any{"url": "https://github.com/o/r/actions/runs/1/job/7"}); ok {
		t.Errorf("a run's url gave the id %d", id)
	}
	if got := MoveBlock(spec); !strings.Contains(got, `from '#pullrequestreview-([0-9]+)$'`) {
		t.Errorf("the SQL file's move of reviews reads the id as:\n%s", got)
	}
}

// TestPostgreSQLMovesARowWhereWithinDoes: the instant PostgreSQL's statements
// give a row, read off the statement and computed as PostgreSQL computes it,
// is sink.Within's, so a row moved there and a run sent there since are one
// row.
func TestPostgreSQLMovesARowWhereWithinDoes(t *testing.T) {
	t.Parallel()
	spec := MoveSpec{Measurement: "gh_workflow_run", Moved: "run_id"}
	shape := regexp.MustCompile(`SET "time" = "time" \+ \((\d+) \+ "run_id" % (\d+)\) \* interval '1 microsecond' WHERE "run_id" > 0$`)
	var floor, span int64
	for _, s := range moveStatements(`"gh_workflow_run"`, spec, map[string]bool{"run_id": true}) {
		if m := shape.FindStringSubmatch(s); m != nil {
			floor, _ = strconv.ParseInt(m[1], 10, 64)
			span, _ = strconv.ParseInt(m[2], 10, 64)
		}
	}
	if span == 0 {
		t.Fatalf("no statement gives a row its instant: %v",
			moveStatements(`"gh_workflow_run"`, spec, map[string]bool{"run_id": true}))
	}
	second := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	for _, id := range []int64{1, 998999, 999000, 999001, 19400000001, 19400000777, 55001234567, 1<<62 + 12345} {
		// PostgreSQL's % on bigint truncates toward zero, as Go's does, and
		// every id here is positive.
		postgres := second.Add(time.Duration(floor+id%span) * time.Microsecond)
		if want := sink.Within(second, id); !postgres.Equal(want) {
			t.Errorf("PostgreSQL moves id %d to %s, and sink.Within gives %s", id,
				postgres.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
		}
	}
}
