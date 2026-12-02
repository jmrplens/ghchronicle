package collect

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

func TestBillingParsesRFC3339Dates(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("month") == "8" {
			// The documented shape is a bare date; both must parse.
			b := string(fixture(t, "billing_usage.json"))
			b = strings.ReplaceAll(b, "2026-09-01T00:58:36Z", "2026-08-03")
			b = strings.ReplaceAll(b, "2026-09-02T00:00:00Z", "2026-08-04")
			_, _ = w.Write([]byte(b))
			return
		}
		f.write(w, "billing_usage.json")
	})

	points, err := Billing{Login: "octocat", Months: 2}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	calls := f.calls("/users/octocat/settings/billing/usage")
	if len(calls) != 2 {
		t.Fatalf("made %d calls, want one per month", len(calls))
	}
	if calls[0].Query["year"] != "2026" || calls[0].Query["month"] != "9" || calls[1].Query["month"] != "8" {
		t.Errorf("months asked for: %v %v", calls[0].Query, calls[1].Query)
	}
	if len(points) != 4 {
		t.Fatalf("got %d points, want 2 rows for each of 2 months", len(points))
	}
	checkActionsCharge(t, points)
	copilot := find(t, points, "gh_billing_usage", map[string]string{"product": "Copilot"})
	if copilot.Fields["net"] != 10.0 {
		t.Errorf("net is not always zero, got %v", copilot.Fields["net"])
	}
	// A seat is charged to no repository, so all three of the tags that name
	// one say so rather than being left out: an empty tag value is dropped on
	// the way into InfluxDB and those rows would land in a series of their own.
	// Naming the account as the owner would be an invention, since the charge
	// is not about a repository at all.
	for _, tag := range []string{"owner", "repo", "full_name"} {
		if copilot.Tags[tag] != noneTag {
			t.Errorf("a charge that belongs to no repository names none of the three, got %v", copilot.Tags)
		}
	}
	// `org` was the same dimension as `owner`, recorded where it could never
	// arrive, so it is gone and `owner` carries it in every case.
	if _, isTag := copilot.Tags["org"]; isTag {
		t.Errorf("org is folded into owner, got %v", copilot.Tags)
	}
	checkBareDates(t, points)
}

// checkActionsCharge reads the September Actions row, whose date is
// documented as a date and delivered as a full RFC 3339 timestamp carrying
// the first billed minute of the day; the row lands on the day itself, so a
// re-read converges whatever minute GitHub reports next time.
func checkActionsCharge(t *testing.T, points []sink.Point) {
	t.Helper()
	actions := find(t, points, "gh_billing_usage", map[string]string{"product": "Actions", "repo": "hello-world"})
	if want := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC); !actions.Time.Equal(want) {
		t.Errorf("RFC 3339 date stamped %s, want the start of the day %s", actions.Time, want)
	}
	// The casing is the assertion, not an accident of the fixture. GitHub
	// answers unitType with a capital ("Minutes", "GigabyteHours",
	// "AICredits"), the collector passes it through, and the cost panels
	// filter on `unit = 'Minutes'`. The fixture used to say "minutes", which
	// made those panels answer nothing in the containerised suite and read as
	// a defect in the panels for as long as it stood.
	// This endpoint names no organization, so the owner of the repository that
	// burned the minutes is the account the report was asked for. The fixture
	// carries no organizationName for the same reason: the live endpoint sends
	// none, and test data that claims otherwise is a claim about GitHub.
	if actions.Tags["sku"] != "Actions Linux" || actions.Tags["unit"] != "Minutes" ||
		actions.Tags["owner"] != "octocat" || actions.Tags["full_name"] != "octocat/hello-world" ||
		actions.Tags["user"] != "octocat" {
		t.Errorf("billing tags = %v", actions.Tags)
	}
	if actions.Fields["quantity"] != 214.0 || actions.Fields["gross"] != 1.712 || actions.Fields["discount"] != 1.712 || actions.Fields["net"] != 0.0 {
		t.Errorf("billing fields = %v", actions.Fields)
	}
}

// checkBareDates reads the August rows, which the fixture serves in the
// documented bare date form, and wants each at midnight of its own day.
func checkBareDates(t *testing.T, points []sink.Point) {
	t.Helper()
	var bareDates int
	for _, p := range only(t, points, "gh_billing_usage") {
		if p.Time.Month() == time.August {
			bareDates++
			if p.Time.Hour() != 0 {
				t.Errorf("bare date stamped %s", p.Time)
			}
		}
	}
	if bareDates != 2 {
		t.Errorf("got %d rows parsed from bare dates, want 2", bareDates)
	}
}

func TestBillingUnavailableMonthIsSkipped(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("month") == "9" {
			f.write(w, "billing_usage.json")
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	})
	points, err := Billing{Login: "octocat", Months: 3}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("a month GitHub no longer has is not an error: %v", err)
	}
	if len(points) != 2 {
		t.Errorf("got %d points, want the 2 of the month that answered", len(points))
	}
	if n := len(f.calls("/users/octocat/settings/billing/usage")); n != 3 {
		t.Errorf("made %d calls, want 3", n)
	}
}

// TestABillingChargeIsOwnedByTheOrganizationWhenThereIsOne covers the branch
// the fixture cannot reach any more.
//
// The user form of the usage report never names an organization, so the
// collector's own fixture must not either. The organization form does, as a
// required property naming the organization whose report was asked for, which
// is the owner of every repository in it, and that is the branch tested here
// directly rather than through a response GitHub does not send.
func TestABillingChargeIsOwnedByTheOrganizationWhenThereIsOne(t *testing.T) {
	t.Parallel()
	got := billingRepoTags("octocat", "acme", "telemetry")
	if got["owner"] != "acme" || got["repo"] != "telemetry" || got["full_name"] != "acme/telemetry" {
		t.Errorf("tags = %v, want the organization as the owner", got)
	}
	got = billingRepoTags("octocat", "", "telemetry")
	if got["owner"] != "octocat" || got["full_name"] != "octocat/telemetry" {
		t.Errorf("tags = %v, want the billed account as the owner", got)
	}
	got = billingRepoTags("octocat", "", "")
	for _, tag := range []string{"owner", "repo", "full_name"} {
		if got[tag] != noneTag {
			t.Errorf("a charge about no repository names none of the three, got %v", got)
			break
		}
	}
}

// TestAnOrganizationsBillIsReadBesideTheAccounts: a repository an
// organization owns is billed to the organization, so its minutes are read
// from the organization's own report, into a measurement of their own that
// the account's cost panels do not add up, owned by the organization and
// linked to its bill; an organization whose report the token may not read is
// nothing to write rather than a failure.
func TestAnOrganizationsBillIsReadBesideTheAccounts(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
	f.handle("/organizations/strangers/settings/billing/usage", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	})
	points, err := Billing{Login: "octocat", Orgs: []string{"acme", "strangers"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("an organization whose bill is not ours to read is not an error: %v", err)
	}
	checkPoints(t, points)
	if mine, theirs := len(only(t, points, "gh_billing_usage")), len(only(t, points, "gh_org_billing_usage")); mine != 2 || theirs != 2 {
		t.Fatalf("got %d rows of the account's bill and %d of the organization's, want 2 and 2", mine, theirs)
	}
	for _, p := range only(t, points, "gh_billing_usage") {
		if p.Tags["owner"] == "acme" {
			t.Errorf("the organization's charge %v is on the account's bill", p.Tags)
		}
	}
	minutes := find(t, points, "gh_org_billing_usage", map[string]string{"full_name": "acme/agents"})
	if minutes.Tags["owner"] != "acme" || minutes.Tags["org"] != "acme" {
		t.Errorf("tags = %v, want the organization as the owner and as whose bill it is", minutes.Tags)
	}
	if _, has := minutes.Tags["user"]; has {
		t.Errorf("an organization's row names no user: %v", minutes.Tags)
	}
	if want := "https://github.com/organizations/acme/settings/billing/summary"; minutes.Fields["url"] != want {
		t.Errorf("url = %v, want the organization's bill %s", minutes.Fields["url"], want)
	}
	if n := len(f.calls("/organizations/strangers/settings/billing/usage")); n != 1 {
		t.Errorf("asked the refused report %d times, want once for the one month", n)
	}
}

// TestTwoChargesOfOneRowAreAddedUp: a repository deleted and created again
// under its name is two lines of the report with one name, and one row.
func TestTwoChargesOfOneRowAreAddedUp(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, _ *http.Request) {
		const line = `{"date":"2026-09-%s","product":"actions","sku":"Actions storage","unitType":"GigabyteHours",` +
			`"pricePerUnit":0.5,"repositoryName":"meter","quantity":%s,"grossAmount":%s,"discountAmount":0.25,"netAmount":0}`
		_, _ = fmt.Fprintf(w, `{"usageItems":[`+line+`,`+line+`,`+line+`]}`, "01", "2", "1", "01", "4", "2", "02", "8", "4")
	})
	points, err := Billing{Login: "octocat", Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 {
		t.Fatalf("%d rows, want one a day", len(points))
	}
	for name, want := range map[string]float64{"quantity": 6, "gross": 3, "discount": 0.5, "net": 0, "price_per_unit": 0.5} {
		if got := points[0].Fields[name]; got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if got := points[1].Fields["quantity"]; got != 8.0 {
		t.Errorf("the next day's quantity = %v, want its own 8", got)
	}
}

// TestBillingReadsEveryMonthOnceWhateverTheDay: a month is counted back from
// the first of its own, not from the day of the walk. Go reads November 31 as
// December 1, so counted back from 31 December the walk asked for December
// twice, October twice, and never for November, September, June, April or
// February: a backfill wrote nothing of those and reported success. The month
// asked for twice is also a batch that carries its rows twice, and an empty one
// counts twice towards the three that end the walk.
func TestBillingReadsEveryMonthOnceWhateverTheDay(t *testing.T) {
	t.Parallel()
	// Two years, so that a walk from any of these days goes back past two
	// Februaries, and the three empty months that say there is nothing older.
	const withRows, empty = 24, 3
	for _, now := range []time.Time{
		time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC),
		time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC),
		time.Date(2027, 3, 29, 12, 0, 0, 0, time.UTC),
		time.Date(2027, 3, 30, 12, 0, 0, 0, time.UTC),
		time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	} {
		t.Run(now.Format("2006-01-02"), func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			index := func(q map[string]string) int {
				year, _ := strconv.Atoi(q["year"])
				month, _ := strconv.Atoi(q["month"])
				return year*12 + month - 1
			}
			newest := now.Year()*12 + int(now.Month()) - 1
			f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				asked := map[string]string{"year": q.Get("year"), "month": q.Get("month")}
				if newest-index(asked) >= withRows {
					_, _ = w.Write([]byte(`{"usageItems":[]}`))
					return
				}
				_, _ = fmt.Fprintf(w, `{"usageItems":[{"date":"%s-%02s-01","product":"Actions","sku":"Actions Linux",`+
					`"unitType":"Minutes","quantity":1,"repositoryName":"hello-world"}]}`, asked["year"], asked["month"])
			})
			points, err := Billing{Login: "octocat", Months: 2, Walk: Unbounded}.Collect(ctx(t), f.Client, now)
			if err != nil {
				t.Fatal(err)
			}
			checkPoints(t, points)
			calls := f.calls("/users/octocat/settings/billing/usage")
			if len(calls) != withRows+empty {
				t.Errorf("asked for %d months, want the %d with rows and %d empty ones", len(calls), withRows, empty)
			}
			for i, c := range calls {
				if back := newest - index(c.Query); back != i {
					t.Errorf("request %d asked for %s-%s, %d months back", i, c.Query["year"], c.Query["month"], back)
				}
			}
			if len(points) != withRows {
				t.Errorf("wrote %d rows, want one for each of %d months", len(points), withRows)
			}
		})
	}
}

// TestBillingReadsEveryMonthWhereMidnightIsSkipped: the first of a month is a
// date, not an instant of the reader's own time zone. Clocks in Paraguay went
// forward at midnight on 2023-10-01, so that midnight does not exist there and
// Go gives 23:00 of 30 September for it: the walk asked for September twice and
// never for October.
func TestBillingReadsEveryMonthWhereMidnightIsSkipped(t *testing.T) {
	t.Parallel()
	zone, err := time.LoadLocation("America/Asuncion")
	if err != nil {
		t.Skipf("no time zone data: %v", err)
	}
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"usageItems":[{"date":"2023-10-01","product":"Actions","sku":"Actions Linux","unitType":"Minutes","quantity":1}]}`))
	})
	now := time.Date(2024, 1, 15, 12, 0, 0, 0, zone)
	if _, err = (Billing{Login: "octocat", Months: 6}).Collect(ctx(t), f.Client, now); err != nil {
		t.Fatal(err)
	}
	var asked []string
	for _, c := range f.calls("/users/octocat/settings/billing/usage") {
		asked = append(asked, c.Query["year"]+"-"+c.Query["month"])
	}
	want := []string{"2024-1", "2023-12", "2023-11", "2023-10", "2023-9", "2023-8"}
	if !slices.Equal(asked, want) {
		t.Errorf("asked for %v, want %v", asked, want)
	}
}
