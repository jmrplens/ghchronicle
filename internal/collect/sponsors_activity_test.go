package collect

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestEverySponsorsActivityIsDatedWhenItHappened: each activity of the log is
// a row at its own instant, the direction said by which side is the account,
// the other party a field, the literal private with no link when GitHub hides
// it, and the tier it moved from on a tier change.
func TestEverySponsorsActivityIsDatedWhenItHappened(t *testing.T) {
	t.Parallel()
	f := accountServer(t)
	points, err := Account{Login: "octocat"}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	rows := only(t, points, "gh_sponsors_activity")
	if len(rows) != 4 {
		t.Fatalf("got %d activities, want the fixture's 4", len(rows))
	}
	checkEveryRowTagged(t, rows, "user", "direction", "action")
	checkTierChange(t, points)
	checkHiddenSponsor(t, points)
	for _, p := range rows {
		if _, isTag := p.Tags["party"]; isTag {
			t.Errorf("party is a tag: %v", p.Tags)
		}
		if p.Fields["party"] == "mwp4444" && p.Tags["direction"] != "maintainer" {
			t.Errorf("a sponsorship received = %v", p.Tags)
		}
		if hasField(p, "previous_tier") && p.Tags["action"] != "tier_change" {
			t.Errorf("a previous tier on %v", p.Tags)
		}
	}
}

// checkTierChange reads the tier change the account made: its own instant,
// the other party with its id and link, and the tier it moved from.
func checkTierChange(t *testing.T, points []sink.Point) {
	t.Helper()
	change := find(t, points, "gh_sponsors_activity", map[string]string{"action": "tier_change"})
	if change.Tags["direction"] != "sponsor" || change.Fields["party"] != "unifiedjs" ||
		change.Fields["party_id"] != int64(21332676) || change.Fields["url"] != "https://github.com/unifiedjs" ||
		change.Member != "SA_kwDOtierchange" {
		t.Errorf("tier change = %v %v member %q", change.Tags, change.Fields, change.Member)
	}
	if change.Fields["previous_tier"] != "$5 a month" || change.Fields["previous_amount_cents"] != 500 ||
		change.Fields["amount_cents"] != 1000 {
		t.Errorf("tier change amounts = %v", change.Fields)
	}
	if want := time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC); !change.Time.Equal(want) {
		t.Errorf("tier change dated %s, want %s", change.Time, want)
	}
}

// checkHiddenSponsor reads the activity whose sponsor hid: the word private,
// no link and no id.
func checkHiddenSponsor(t *testing.T, points []sink.Point) {
	t.Helper()
	// Spelled in two halves, as GitHub spells it, past the linter's dictionary.
	hidden := find(t, points, "gh_sponsors_activity", map[string]string{"action": "cancel" + "led_sponsorship"})
	if hidden.Tags["direction"] != "maintainer" || hidden.Fields["party"] != "private" ||
		hasField(hidden, "url") || hasField(hidden, "party_id") || hidden.Fields["privacy"] != "PRIVATE" {
		t.Errorf("a hidden sponsor = %v %v", hidden.Tags, hidden.Fields)
	}
}

// TestTwoActivitiesOfOneSecondAreOneRowThatCountsThem: a bulk sponsorship
// starts several in one second, which share an identity once the party is a
// field; Settle folds them by their node ids into one row that counts them
// and adds their amounts up.
func TestTwoActivitiesOfOneSecondAreOneRowThatCountsThem(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	tier := &activityTier{Name: "$5 a month", MonthlyPriceInCents: 500}
	points := sponsorsActivityPoints("octocat", []sponsorsActivity{
		{
			ID: "SA_a", Action: "NEW_SPONSORSHIP", Timestamp: at, Sponsor: &activityParty{Login: "octocat"},
			Sponsorable: &activityParty{Login: "one", DatabaseID: 1}, Tier: tier, ViaBulk: true,
		},
		{
			ID: "SA_b", Action: "NEW_SPONSORSHIP", Timestamp: at, Sponsor: &activityParty{Login: "octocat"},
			Sponsorable: &activityParty{Login: "two", DatabaseID: 2}, Tier: tier, ViaBulk: true,
		},
	}, map[string]string{"user": "octocat"})
	if len(points) != 2 || sink.Identity(points[0]) != sink.Identity(points[1]) {
		t.Fatalf("points %v: want two members of one identity", points)
	}
	folded := sink.Fold(points)
	if len(folded) != 1 {
		t.Fatalf("folded into %d rows, want 1", len(folded))
	}
	if fieldInt(t, folded[0], "activities") != 2 || fieldInt(t, folded[0], "amount_cents") != 1000 {
		t.Errorf("folded row = %v, want 2 activities and the amounts added up", folded[0].Fields)
	}
	if sink.FoldCount("gh_sponsors_activity") != "activities" {
		t.Errorf("the fold counts %q", sink.FoldCount("gh_sponsors_activity"))
	}
}

// TestARenamedPartyRewritesItsActivityRow: a login that changes, or a sponsor
// that hides, rewrites the field on the activity's own row instead of opening
// a second one at its past instant.
func TestARenamedPartyRewritesItsActivityRow(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	read := func(party *activityParty, privacy string) sink.Point {
		return sponsorsActivityPoints("octocat", []sponsorsActivity{{
			ID: "SA_a", Action: "NEW_SPONSORSHIP", Timestamp: at, Sponsor: party,
			Sponsorable: &activityParty{Login: "octocat"}, Privacy: privacy,
		}}, map[string]string{"user": "octocat"})[0]
	}
	before := read(&activityParty{Login: "old-name", DatabaseID: 7}, "PUBLIC")
	for _, after := range []sink.Point{read(&activityParty{Login: "new-name", DatabaseID: 7}, "PUBLIC"), read(nil, "PRIVATE")} {
		if sink.Identity(before) != sink.Identity(after) {
			t.Errorf("%v and %v are two rows", before.Fields["party"], after.Fields["party"])
		}
	}
}

// TestTheSponsorsLogIsPagedOnlyByABackfill: a sweep reads the newest hundred
// the account query carries, and leaves out the oldest second of them since
// the log goes on; a backfill follows the cursor to the end and writes all.
func TestTheSponsorsLogIsPagedOnlyByABackfill(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		walk          Walk
		pages, writes int
	}{
		"a sweep":    {Walk{}, 0, 3},
		"a backfill": {Unbounded, 1, 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			asked := 0
			f.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
				switch {
				case strings.Contains(query, "query sponsorsActivityPages("):
					asked++
					if vars["after"] != "Y3Vyc29yOnYyOjQ=" {
						t.Errorf("page asked after %v", vars["after"])
					}
					_, _ = w.Write([]byte(`{"data":{"user":{"sponsorsActivities":{"totalCount":5,` +
						`"pageInfo":{"hasNextPage":false,"endCursor":"end"},"nodes":[{"id":"SA_old","action":"REFUND",` +
						`"timestamp":"2020-05-01T00:00:00Z","sponsor":{"login":"octocat"},"sponsorable":{"login":"x"}}]}}}}`))
				case isShadesQuery(query):
					f.write(w, "graphql_contribution_shades.json")
				default:
					var page map[string]any
					mustUnmarshal(t, fixture(t, "graphql_account.json"), &page)
					user := page["data"].(map[string]any)["user"].(map[string]any)
					user["sponsorsActivities"].(map[string]any)["pageInfo"] = map[string]any{
						"hasNextPage": true, "endCursor": "Y3Vyc29yOnYyOjQ=",
					}
					_ = json.NewEncoder(w).Encode(page)
				}
			})
			points, err := Account{Login: "octocat", Walk: tc.walk}.Collect(ctx(t), f.Client, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if asked != tc.pages || len(only(t, points, "gh_sponsors_activity")) != tc.writes {
				t.Errorf("asked %d pages and wrote %d activities", asked, len(only(t, points, "gh_sponsors_activity")))
			}
		})
	}
}

// TestASweepLeavesOutTheSecondItsPageEndsIn: two activities of one second,
// the newest page ending between them. A backfill folds the two into a row of
// 2; a sweep, which reads that page alone, must not write the same identity
// with a count of 1 over it, so it leaves the oldest second out, and the
// second it does write keeps its whole row.
func TestASweepLeavesOutTheSecondItsPageEndsIn(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	node := func(id string, ts time.Time) string {
		return `{"id":"` + id + `","action":"NEW_SPONSORSHIP","timestamp":"` + ts.Format(time.RFC3339) +
			`","sponsor":{"login":"octocat"},"sponsorable":{"login":"` + id + `","databaseId":9},` +
			`"sponsorsTier":{"name":"$5 a month","monthlyPriceInCents":500}}`
	}
	collect := func(t *testing.T, w Walk) []sink.Point {
		t.Helper()
		f := newFixtureServer(t)
		f.graphQL(func(rw http.ResponseWriter, _ *http.Request, query string, _ map[string]any) {
			switch {
			case strings.Contains(query, "query sponsorsActivityPages("):
				_, _ = rw.Write([]byte(`{"data":{"user":{"sponsorsActivities":{"totalCount":3,` +
					`"pageInfo":{"hasNextPage":false,"endCursor":"end"},"nodes":[` + node("SA_c", at) + `]}}}}`))
			case isShadesQuery(query):
				f.write(rw, "graphql_contribution_shades.json")
			default:
				var page map[string]any
				mustUnmarshal(t, fixture(t, "graphql_account.json"), &page)
				user := page["data"].(map[string]any)["user"].(map[string]any)
				var log map[string]any
				mustUnmarshal(t, []byte(`{"totalCount":3,"pageInfo":{"hasNextPage":true,"endCursor":"one"},"nodes":[`+
					node("SA_a", at.Add(time.Hour))+`,`+node("SA_b", at)+`]}`), &log)
				user["sponsorsActivities"] = log
				_ = json.NewEncoder(rw).Encode(page)
			}
		})
		points, err := Account{Login: "octocat", Walk: w}.Collect(ctx(t), f.Client, testNow)
		if err != nil {
			t.Fatal(err)
		}
		return sink.Fold(only(t, points, "gh_sponsors_activity"))
	}
	rowAt := func(rows []sink.Point, when time.Time) *sink.Point {
		for i := range rows {
			if rows[i].Time.Equal(when) {
				return &rows[i]
			}
		}
		return nil
	}

	whole := collect(t, Unbounded)
	if row := rowAt(whole, at); row == nil || fieldInt(t, *row, "activities") != 2 ||
		fieldInt(t, *row, "amount_cents") != 1000 {
		t.Fatalf("the backfill's row of the shared second = %v, want 2 activities and 1000 cents", row)
	}
	sweep := collect(t, Walk{})
	if row := rowAt(sweep, at); row != nil {
		t.Errorf("the sweep writes the second its page ends in, %v, over the backfill's row of 2", row.Fields)
	}
	if row := rowAt(sweep, at.Add(time.Hour)); row == nil || fieldInt(t, *row, "activities") != 1 {
		t.Errorf("the sweep's newer second = %v, want its one activity", row)
	}
}
