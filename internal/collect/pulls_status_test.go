package collect

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// undefinedStatus is what GitHub answers a query that asks Issue for a field
// its schema lacks, measured on 2026-12-14: no data, and the field named in
// the extensions. A server without issue statuses answers so.
const undefinedStatus = `{"errors":[{"extensions":{"code":"undefinedField","typeName":"Issue","fieldName":"status"},"message":"Field 'status' doesn't exist on type 'Issue'"}]}`

// TestAnIssueCarriesItsStatus: the name and the category's key as fields on
// every row, and the fallback for an issue that has none, so a panel naming
// the column is never refused.
func TestAnIssueCarriesItsStatus(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
		if !strings.Contains(query, "status { name category { key } }") {
			t.Errorf("the query does not ask an issue's status:\n%s", query)
		}
		f.write(w, "graphql_pulls.json")
	})
	points, err := Pulls{}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	closed := find(t, points, "gh_issue", map[string]string{"number": "7"})
	if closed.Fields["status"] != "Done" || closed.Fields["status_category"] != "completed" {
		t.Errorf("status = %q, %q, want Done and completed", closed.Fields["status"], closed.Fields["status_category"])
	}
	open := find(t, points, "gh_issue", map[string]string{"number": "8"})
	if open.Fields["status"] != noneTag || open.Fields["status_category"] != noneTag {
		t.Errorf("status of an issue without one = %q, %q, want %s for both", open.Fields["status"], open.Fields["status_category"], noneTag)
	}
	// A status moves, and a tag that moves opens a second row at the same
	// instant.
	for _, p := range points {
		if p.Measurement != "gh_issue" {
			continue
		}
		for _, tag := range []string{"status", "status_category"} {
			if _, isTag := p.Tags[tag]; isTag {
				t.Errorf("%s must be a field, never a tag", tag)
			}
		}
	}
}

// TestAServerWithoutIssueStatusesIsAskedAgainWithoutThem: the refusal costs one
// query, the same page is read at once without the field, the caller is told
// once, and a later read told so asks without it from the start.
func TestAServerWithoutIssueStatusesIsAskedAgainWithoutThem(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		f := newFixtureServer(t)
		var queries []string
		var cursors []any
		f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
			queries = append(queries, query)
			cursors = append(cursors, vars["issueAfter"])
			if strings.Contains(query, "status {") {
				_, _ = w.Write([]byte(undefinedStatus))
				return
			}
			f.write(w, "graphql_pulls.json")
		})
		told := 0
		p := Pulls{Open: open, StatusRefused: func() { told++ }}
		points, err := p.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatalf("open %v: %v", open, err)
		}
		if len(queries) != 2 || told != 1 {
			t.Fatalf("open %v: %d queries and told %d times, want the refused one and its retry, told once", open, len(queries), told)
		}
		if cursors[0] != cursors[1] {
			t.Errorf("open %v: the retry moved the cursor from %v to %v", open, cursors[0], cursors[1])
		}
		if got := strings.Contains(queries[1], "states: OPEN"); got != open {
			t.Errorf("open %v: the retry asked another set of items", open)
		}
		checkUnavailable(t, points)

		// The next read of the process is handed NoStatus and pays nothing.
		queries = nil
		points, err = Pulls{Open: open, NoStatus: true, StatusRefused: func() { told++ }}.Collect(ctx(t), f.Client, testRepo, testNow)
		if err != nil {
			t.Fatal(err)
		}
		if len(queries) != 1 || told != 1 {
			t.Errorf("open %v: a read told NoStatus made %d queries and told %d times, want one query", open, len(queries), told)
		}
		checkUnavailable(t, points)
	}
}

func checkUnavailable(t *testing.T, points []sink.Point) {
	t.Helper()
	issues := 0
	for _, p := range points {
		if p.Measurement != "gh_issue" {
			continue
		}
		issues++
		if p.Fields["status"] != statusUnavailable || p.Fields["status_category"] != statusUnavailable {
			t.Errorf("issue %s: status = %q, %q, want %s", p.Tags["number"], p.Fields["status"], p.Fields["status_category"], statusUnavailable)
		}
	}
	if issues == 0 {
		t.Error("no gh_issue row was written")
	}
}

// TestTheQueryWithoutStatusIsTheQueryLessTheStatus: derived, so the two cannot
// drift apart in anything but the field.
func TestTheQueryWithoutStatusIsTheQueryLessTheStatus(t *testing.T) {
	t.Parallel()
	for name, q := range map[string]string{"every item": noStatusPullsQuery, "open items": noStatusOpenPullsQuery} {
		if strings.Contains(q, "status") {
			t.Errorf("%s: the query without status still asks it", name)
		}
	}
	if len(pullsQuery)-len(noStatusPullsQuery) != len("        status { name category { key } }\n") {
		t.Error("the query without status differs by more than the status")
	}
	if strings.Replace(noStatusOpenPullsQuery, "states: OPEN, ", "", 2) != noStatusPullsQuery {
		t.Error("the open read without status asks for something other than the read of what moved")
	}
}

// TestAnotherUndefinedFieldIsAFailure: only the status is dropped; any other
// field the schema lacks is a defect of the query, not of the server.
func TestAnotherUndefinedFieldIsAFailure(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	calls := 0
	f.graphQL(func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]any) {
		calls++
		_, _ = w.Write([]byte(strings.ReplaceAll(undefinedStatus, "status", "stackEntry")))
	})
	told := false
	_, err := Pulls{StatusRefused: func() { told = true }}.Collect(ctx(t), f.Client, testRepo, testNow)
	if err == nil || told || calls != 1 {
		t.Errorf("err = %v, told %v, %d calls: want a failure, no refusal, one call", err, told, calls)
	}
}
