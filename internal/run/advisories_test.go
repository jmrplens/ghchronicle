package run

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
)

// TestReportedWithNoReadOnRecordReadsAMonth: a state file nobody keeps, the
// Action's or a card's, has no mark, and reading the whole inbox and the
// whole global advisory database on every such run cost 98 and 379 pages and
// six and a half minutes. A sweep with no mark reads the last thirty days of
// both, and moves the marks to just before it started.
func TestReportedWithNoReadOnRecordReadsAMonth(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var since string
	global := 0
	r := sweepRunner(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch req.URL.Path {
		case "/notifications":
			since = req.URL.Query().Get("since")
			_, _ = w.Write([]byte("[]"))
		case "/advisories":
			global++
			// A full page of advisories updated years ago, and a next page
			// the walk must not need.
			rows := make([]string, 100)
			for i := range rows {
				rows[i] = fmt.Sprintf(`{"ghsa_id":"GHSA-old0-0000-%04d","updated_at":"2020-01-01T00:00:00Z","credits":[]}`, i)
			}
			w.Header().Set("Link", `<https://api.github.com/advisories?after=bmV4dA>; rel="next"`)
			_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
		case "/graphql":
			_, _ = w.Write([]byte(`{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[]},` +
				`"viewer":{"repositoriesContributedTo":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := r.reported(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-reportedWindow).Format(time.RFC3339); since != want {
		t.Errorf("inbox read since %q, want the last thirty days, %q", since, want)
	}
	if global != 1 {
		t.Errorf("%d pages of the global database read, want the one that reaches thirty days back", global)
	}
	if mem := r.State.Reported; !mem.Notified.IsZero() || !mem.Scanned.IsZero() {
		t.Errorf("marks %v and %v before the rows were delivered", mem.Notified, mem.Scanned)
	}
	r.settleMarks(true)
	mem := r.State.Reported
	if want := now.Add(-reportedMargin); !mem.Notified.Equal(want) || !mem.Scanned.Equal(want) {
		t.Errorf("marks %v and %v, want both at %v", mem.Notified, mem.Scanned, want)
	}
}

// TestASettledFixIsForgottenOnlyOnceItsRowWasDelivered: a fix settled
// upstream is written once, from what the state file holds, the fork being
// gone. Forgotten before every sink took its row, a refused write would leave
// the fix open in that store for good, so the day after which the other marks
// move whatever a sink says does not forget it; kept, the next pass writes the
// same row.
func TestASettledFixIsForgottenOnlyOnceItsRowWasDelivered(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	compared := 0
	r := sweepRunner(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch req.URL.Path {
		case "/repos/other/repo/security-advisories":
			_, _ = w.Write([]byte(`[{"ghsa_id":"GHSA-fixx-aaaa-0001",` +
				`"html_url":"https://github.com/other/repo/security/advisories/GHSA-fixx-aaaa-0001",` +
				`"state":"published","author":{"login":"o"},` +
				`"created_at":"2026-09-01T00:00:00Z","updated_at":"2026-09-07T10:00:00Z",` +
				`"published_at":"2026-09-07T10:00:00Z","private_fork":null}]`))
		case "/repos/other/repo/compare/main...aaa333":
			compared++
			_, _ = w.Write([]byte(`{"status":"behind"}`))
		case "/graphql":
			_, _ = w.Write([]byte(`{"data":{"search":{"pageInfo":{"hasNextPage":false},"nodes":[]},` +
				`"viewer":{"repositoriesContributedTo":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	fix := collect.PendingFix{
		Repository: "other/repo", GHSA: "GHSA-fixx-aaaa-0001", Number: 3, Head: "aaa333", Base: "main",
		Opened: time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC), Seen: time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC),
	}
	r.State.Reported.Remember([]string{"other/repo"}, time.Now())
	r.State.Reported.SettleFixes([]collect.PendingFix{fix}, nil)
	now := time.Now().UTC()

	for pass, delivered := range []bool{false, true} {
		points, err := r.reported(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		rows := 0
		for _, p := range points {
			if p.Measurement == "gh_advisory_fix" {
				rows++
			}
		}
		if rows != 1 {
			t.Fatalf("pass %d wrote %d fix rows, want the settled one", pass, rows)
		}
		// taken gives a sink that keeps refusing its marks after a day, and
		// the fix is not among them: only emit's own answer forgets it.
		r.settleMarks(true)
		r.settleFixes(delivered)
		kept := len(r.State.Reported.PendingFixes())
		if want := map[bool]int{false: 1, true: 0}[delivered]; kept != want {
			t.Errorf("pass %d, delivered %v: %d fixes kept, want %d", pass, delivered, kept, want)
		}
	}
	if compared != 2 {
		t.Errorf("upstream asked %d times, want once for the refused pass and once for the delivered one", compared)
	}
}
