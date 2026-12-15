package collect

import (
	"fmt"
	"maps"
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

// pastKeeping answers the usage report as GitHub does from 2027-01-01 for a
// month further back than its 24: a 400.
func pastKeeping(w http.ResponseWriter) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"message":"Time period cannot be more than 2 years in the past."}`))
}

// TestAMonthPastTheTwoYearsEndsTheWalk: from 2027-01-01 the usage report
// serves 24 months and refuses an older one with a 400, which a backfill's walk
// reaches. That is the end of the history, read with the rows before it and no
// error, and not an empty month either: three empty months are not needed to
// end it.
func TestAMonthPastTheTwoYearsEndsTheWalk(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	newest := now.Year()*12 + int(now.Month()) - 1
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
		year, _ := strconv.Atoi(r.URL.Query().Get("year"))
		month, _ := strconv.Atoi(r.URL.Query().Get("month"))
		if newest-(year*12+month-1) >= billingMonths {
			pastKeeping(w)
			return
		}
		_, _ = fmt.Fprintf(w, `{"usageItems":[{"date":"%d-%02d-01","product":"Actions","sku":"Actions Linux",`+
			`"unitType":"Minutes","quantity":1,"repositoryName":"hello-world"}]}`, year, month)
	})
	points, err := Billing{Login: "octocat", Walk: Unbounded}.Collect(ctx(t), f.Client, now)
	if err != nil {
		t.Fatalf("GitHub's end of the history is not a failure: %v", err)
	}
	if len(points) != billingMonths {
		t.Errorf("wrote %d rows, want one for each of the %d months GitHub keeps", len(points), billingMonths)
	}
	if n := len(f.calls("/users/octocat/settings/billing/usage")); n != billingMonths+1 {
		t.Errorf("asked for %d months, want the %d kept and the one refused", n, billingMonths)
	}
}

// TestABadRequestInsideTheTwoYearsIsAFailure: a 400 for the month in progress,
// or for any month GitHub still keeps, says nothing about the history's end,
// so it fails the report with the months read before it.
func TestABadRequestInsideTheTwoYearsIsAFailure(t *testing.T) {
	t.Parallel()
	for _, back := range []int{0, 1, billingMonths - 1} {
		t.Run(strconv.Itoa(back), func(t *testing.T) {
			t.Parallel()
			newest := testNow.Year()*12 + int(testNow.Month()) - 1
			f := newFixtureServer(t)
			f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
				year, _ := strconv.Atoi(r.URL.Query().Get("year"))
				month, _ := strconv.Atoi(r.URL.Query().Get("month"))
				if newest-(year*12+month-1) == back {
					pastKeeping(w)
					return
				}
				_, _ = fmt.Fprintf(w, `{"usageItems":[{"date":"%d-%02d-01","product":"Actions","sku":"Actions Linux",`+
					`"unitType":"Minutes","quantity":1,"repositoryName":"hello-world"}]}`, year, month)
			})
			points, err := Billing{Login: "octocat", Walk: Unbounded}.Collect(ctx(t), f.Client, testNow)
			if err == nil {
				t.Fatalf("a 400 for a month %d back was read as the end of the history", back)
			}
			if len(points) != back {
				t.Errorf("kept %d rows, want the %d of the months read before it", len(points), back)
			}
		})
	}
}

// TestAnOrganizationsBudgetsAreADailySnapshot: each budget of an organization
// is a row stamped at the start of the day, keyed by its id with the product,
// the scope and the entity beside it, every page of the list read.
func TestAnOrganizationsBudgetsAreADailySnapshot(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
	f.handle("/organizations/acme/settings/billing/budgets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			f.write(w, "org_budgets_page2.json")
			return
		}
		f.write(w, "org_budgets.json")
	})
	points, err := Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	budgets := only(t, points, "gh_org_budget")
	if len(budgets) != 3 {
		t.Fatalf("got %d budgets, want the 3 of both pages", len(budgets))
	}
	if n := len(f.calls("/organizations/acme/settings/billing/budgets")); n != 2 {
		t.Errorf("asked for %d pages, want the 2 has_next_page names", n)
	}
	day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	checkBudgets(t, points, day)

	// Two passes on one day rewrite the same rows.
	again, err := Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1}.Collect(ctx(t), f.Client, testNow.Add(8*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, again, "gh_org_budget") {
		if !p.Time.Equal(day) {
			t.Errorf("a later pass of the same day stamped %s", p.Time)
		}
	}
}

// TestTheAccountsBudgetsAreNeverAsked: the account's form of the budget list
// answers 404 (2026-12-14), so it is not asked, with or without organizations.
func TestTheAccountsBudgetsAreNeverAsked(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	if _, err := (Billing{Login: "octocat", Months: 1}).Collect(ctx(t), f.Client, testNow); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if strings.Contains(r.Path, "budgets") {
			t.Errorf("asked %s", r.Path)
		}
	}
}

// TestARefusedBudgetListWritesNothing: an organization whose budgets the token
// may not read answers 404 or 403, which is nothing to write rather than a
// failure, and with the family's refusals it is not asked again that day.
func TestARefusedBudgetListWritesNothing(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
			f.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
			f.status("/organizations/acme/settings/billing/budgets", code, "Not Found")
			b := Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1, Refusals: &Refusals{}}
			for range 2 {
				points, err := b.Collect(ctx(t), f.Client, testNow)
				if err != nil {
					t.Fatalf("a budget list that is not ours to read is not an error: %v", err)
				}
				if n := measurementCounts(points)["gh_org_budget"]; n != 0 {
					t.Errorf("wrote %d budgets of a refused list", n)
				}
				if n := len(only(t, points, "gh_org_billing_usage")); n != 2 {
					t.Errorf("got %d rows of the organization's bill, want its 2 all the same", n)
				}
			}
			if n := len(f.calls("/organizations/acme/settings/billing/budgets")); n != 1 {
				t.Errorf("asked the refused list %d times in two passes, want once", n)
			}
		})
	}
}

// TestAnOrganizationWithNoBudgetLeftWritesARowOfNone: the panel reads each
// organization's newest day as its budgets now, so the day the last budget is
// deleted owes a row, or the day before stays newest and its budgets are drawn
// as current for good. The row says none, carries no amount for a store that
// reads each budget's own newest amount, and is written only for a list read
// to its end: a refusal says nothing about what the organization holds.
func TestAnOrganizationWithNoBudgetLeftWritesARowOfNone(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
	f.file("/organizations/zeta/settings/billing/usage", "billing_usage_org.json")
	f.handle("/organizations/acme/settings/billing/budgets", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"budgets":[],"has_next_page":false,"total_count":0}`))
	})
	f.status("/organizations/zeta/settings/billing/budgets", http.StatusNotFound, "Not Found")
	points, err := Billing{Login: "octocat", Orgs: []string{"acme", "zeta"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	rows := only(t, points, "gh_org_budget")
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want the one of the organization whose list was empty: %v", len(rows), rows)
	}
	none := rows[0]
	want := map[string]string{"org": "acme", "budget": "(none)", "product": "(none)", "scope": "(none)", "entity": "(none)"}
	if !maps.Equal(none.Tags, want) {
		t.Errorf("tags = %v, want %v", none.Tags, want)
	}
	if day := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC); !none.Time.Equal(day) {
		t.Errorf("stamped %s, want the day's snapshot instant %s", none.Time, day)
	}
	if none.Fields["budgets"] != 0 {
		t.Errorf("budgets = %v, want 0", none.Fields["budgets"])
	}
	for _, field := range []string{"amount", "prevent_further_usage", "alerting", "alert_recipients"} {
		if v, ok := none.Fields[field]; ok {
			t.Errorf("the row of none carries %s = %v, which a store reading each budget's newest value would draw", field, v)
		}
	}

	// A list with budgets writes no row of none beside them.
	g := newFixtureServer(t)
	g.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	g.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
	g.handle("/organizations/acme/settings/billing/budgets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			g.write(w, "org_budgets_page2.json")
			return
		}
		g.write(w, "org_budgets.json")
	})
	points, err = Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1}.Collect(ctx(t), g.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range only(t, points, "gh_org_budget") {
		if p.Tags["budget"] == "(none)" {
			t.Errorf("a row of none beside the budgets: %v", p)
		}
	}
}

// TestAFailedBudgetPageKeepsThePagesBefore: a page of the list GitHub could not
// answer twice is a failure that goes up with the budgets already read, and
// does not stop the next organization's bill.
func TestAFailedBudgetPageKeepsThePagesBefore(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_org.json")
	f.file("/organizations/zeta/settings/billing/usage", "billing_usage_org.json")
	f.handle("/organizations/acme/settings/billing/budgets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"Server Error"}`))
			return
		}
		f.write(w, "org_budgets.json")
	})
	points, err := Billing{Login: "octocat", Orgs: []string{"acme", "zeta"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err == nil {
		t.Fatal("a page answered 502 twice is a failure, and none was returned")
	}
	if n := len(only(t, points, "gh_org_budget")); n != 2 {
		t.Errorf("got %d budgets, want the 2 of the first page", n)
	}
	if n := len(f.calls("/organizations/zeta/settings/billing/usage")); n != 1 {
		t.Errorf("asked the next organization's bill %d times, want once", n)
	}
}

// TestABillThatFailsStillHasItsBudgetsRead: an organization's bill GitHub could
// not answer twice is a failure about that bill, so the budgets beside it are
// still asked, and go up with it.
func TestABillThatFailsStillHasItsBudgetsRead(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.file("/users/octocat/settings/billing/usage", "billing_usage.json")
	f.status("/organizations/acme/settings/billing/usage", http.StatusBadGateway, "Server Error")
	f.handle("/organizations/acme/settings/billing/budgets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			f.write(w, "org_budgets_page2.json")
			return
		}
		f.write(w, "org_budgets.json")
	})
	points, err := Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err == nil {
		t.Fatal("a bill answered 502 twice is a failure, and none was returned")
	}
	if n := measurementCounts(points)["gh_org_budget"]; n != 3 {
		t.Errorf("got %d budgets, want the 3 of the list beside the failed bill", n)
	}
}

// checkBudgets reads the three budgets of org_budgets.json and its second page.
func checkBudgets(t *testing.T, points []sink.Point, day time.Time) {
	t.Helper()
	actions := find(t, points, "gh_org_budget", map[string]string{"budget": "99b6420f-75c1-4b62-9d0d-a7120bc0d54e"})
	if !actions.Time.Equal(day) {
		t.Errorf("stamped %s, want the start of the day, %s", actions.Time, day)
	}
	if actions.Tags["org"] != "acme" || actions.Tags["product"] != "actions" ||
		actions.Tags["scope"] != "organization" || actions.Tags["entity"] != "acme" {
		t.Errorf("tags = %v", actions.Tags)
	}
	if actions.Fields["amount"] != 10.0 || actions.Fields["prevent_further_usage"] != 1 ||
		actions.Fields["alerting"] != 1 || actions.Fields["alert_recipients"] != 1 ||
		actions.Fields["budget_type"] != "ProductPricing" {
		t.Errorf("fields = %v", actions.Fields)
	}
	if want := "https://github.com/organizations/acme/settings/billing/budgets"; actions.Fields["url"] != want {
		t.Errorf("url = %v, want %s", actions.Fields["url"], want)
	}
	repo := find(t, points, "gh_org_budget", map[string]string{"budget": "3314c873-ae96-46d5-a5d3-2cd15d2b4efb"})
	if repo.Tags["scope"] != "repository" || repo.Tags["entity"] != "acme/agents" ||
		repo.Fields["prevent_further_usage"] != 0 || repo.Fields["alert_recipients"] != 2 ||
		repo.Fields["budget_type"] != "SkuPricing" {
		t.Errorf("the budget of one repository's SKU: tags %v, fields %v", repo.Tags, repo.Fields)
	}
	silent := find(t, points, "gh_org_budget", map[string]string{"product": "packages"})
	if silent.Fields["alerting"] != 0 || silent.Fields["alert_recipients"] != 0 || silent.Fields["amount"] != 0.0 {
		t.Errorf("a budget of nothing that alerts nobody: %v", silent.Fields)
	}
}
