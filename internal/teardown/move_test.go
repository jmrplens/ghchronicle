package teardown

import (
	"strings"
	"testing"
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
	for _, line := range strings.Split(block, "\n") {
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
