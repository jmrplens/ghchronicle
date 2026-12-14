package collect

import (
	"net/http"
	"slices"
	"testing"
	"time"
)

// premiumServer serves the bill of billing_usage_premium.json in September and
// an empty one in every other month, the premium request report of the one day
// that bill charged premium requests on, and the AI credit report of the one
// day it charged AI credits on.
func premiumServer(t *testing.T) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("month") == "9" {
			f.write(w, "billing_usage_premium.json")
			return
		}
		_, _ = w.Write([]byte(`{"usageItems":[]}`))
	})
	f.handle("/users/octocat/settings/billing/premium_request/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("day") == "1" {
			f.write(w, "premium_request_usage.json")
			return
		}
		_, _ = w.Write([]byte(`{"usageItems":[]}`))
	})
	f.file("/users/octocat/settings/billing/ai_credit/usage", "ai_credit_usage_day3.json")
	return f
}

// askedDays is the year-month-day of every request made to one report.
func askedDays(f *fixtureServer, path string) []string {
	var asked []string
	for _, c := range f.calls(path) {
		asked = append(asked, c.Query["year"]+"-"+c.Query["month"]+"-"+c.Query["day"])
	}
	return asked
}

// TestPremiumRequestsAreReadForTheDaysTheBillCharged: the premium request
// report is asked about each day the bill charged premium requests on, once
// however many lines of the day name them, and about no day of AI credits;
// the AI credit report is asked about no day of premium requests. Each line
// becomes a row of that day, by model, in a measurement of its own.
func TestPremiumRequestsAreReadForTheDaysTheBillCharged(t *testing.T) {
	t.Parallel()
	f := premiumServer(t)
	points, err := Billing{Login: "octocat", Months: 2}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	if got, want := askedDays(f, "/users/octocat/settings/billing/premium_request/usage"), []string{"2026-9-1"}; !slices.Equal(got, want) {
		t.Errorf("asked the premium request report about %v, want %v", got, want)
	}
	if got, want := askedDays(f, "/users/octocat/settings/billing/ai_credit/usage"), []string{"2026-9-3"}; !slices.Equal(got, want) {
		t.Errorf("asked the AI credit report about %v, want %v", got, want)
	}

	premium := only(t, points, "gh_premium_request_usage")
	if len(premium) != 3 {
		t.Fatalf("got %d premium request rows, want the 3 lines of the day", len(premium))
	}
	review := find(t, points, "gh_premium_request_usage", map[string]string{"model": "Code Review model"})
	if want := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC); !review.Time.Equal(want) {
		t.Errorf("stamped %s, want the start of the day asked about, %s", review.Time, want)
	}
	if review.Tags["user"] != "octocat" || review.Tags["product"] != "Copilot" ||
		review.Tags["sku"] != "Copilot Premium Request" || review.Tags["unit"] != "requests" {
		t.Errorf("tags = %v", review.Tags)
	}
	if review.Fields["quantity"] != 8.0 || review.Fields["gross"] != 0.32 || review.Fields["discount"] != 0.32 ||
		review.Fields["net"] != 0.0 || review.Fields["price_per_unit"] != 0.04 {
		t.Errorf("fields = %v", review.Fields)
	}
	if review.Fields["url"] != "https://github.com/settings/billing/summary" {
		t.Errorf("url = %v, want the bill", review.Fields["url"])
	}
	// The report counts no tokens, so the row says nothing about them.
	for _, name := range aiCreditTokens {
		if _, has := review.Fields[name]; has {
			t.Errorf("a premium request line wrote %s: %v", name, review.Fields)
		}
	}
	find(t, points, "gh_premium_request_usage", map[string]string{"sku": "Coding Agent Premium Request"})

	// Neither report takes anything from the other or from the bill.
	if n := len(only(t, points, "gh_ai_credit_usage")); n != 2 {
		t.Errorf("got %d AI credit rows, want the 2 of day 3", n)
	}
	if n := len(only(t, points, "gh_billing_usage")); n != 4 {
		t.Errorf("got %d rows of the bill, want its 4 lines", n)
	}
}

// TestAnOrganizationsPremiumRequestsAreItsOwn: an organization's premium
// request report is read for the days its own bill charged them, into a
// measurement of its own, and one the token may not read is nothing rather
// than a failure.
func TestAnOrganizationsPremiumRequestsAreItsOwn(t *testing.T) {
	t.Parallel()
	f := premiumServer(t)
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_premium.json")
	f.file("/organizations/acme/settings/billing/premium_request/usage", "premium_request_usage.json")
	f.file("/organizations/acme/settings/billing/ai_credit/usage", "ai_credit_usage_day3.json")
	f.file("/organizations/strangers/settings/billing/usage", "billing_usage_premium.json")
	f.status("/organizations/strangers/settings/billing/premium_request/usage", http.StatusNotFound, "Not Found")
	points, err := Billing{Login: "octocat", Orgs: []string{"acme", "strangers"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("a premium request report that is not ours to read is not an error: %v", err)
	}
	checkPoints(t, points)
	theirs := only(t, points, "gh_org_premium_request_usage")
	if len(theirs) != 3 {
		t.Fatalf("got %d rows of the organizations' premium requests, want acme's 3", len(theirs))
	}
	for _, p := range theirs {
		if p.Tags["org"] != "acme" {
			t.Errorf("tags = %v, want acme's", p.Tags)
		}
		if _, has := p.Tags["user"]; has {
			t.Errorf("an organization's row names no user: %v", p.Tags)
		}
		if p.Fields["url"] != "https://github.com/organizations/acme/settings/billing/summary" {
			t.Errorf("url = %v, want the organization's bill", p.Fields["url"])
		}
	}
	for _, p := range only(t, points, "gh_premium_request_usage") {
		if _, has := p.Tags["org"]; has {
			t.Errorf("the account's premium requests carry an organization: %v", p.Tags)
		}
	}
}

// TestThePremiumReportsOldestDayRefusedIsGone: the premium request report
// refuses a day more than two years back with the AI credit report's 400, so
// the oldest day refused is a day gone, and a 400 for any later day is a
// failure.
func TestThePremiumReportsOldestDayRefusedIsGone(t *testing.T) {
	t.Parallel()
	r := billingReport{who: "octocat", premiumPath: "/users/octocat/settings/billing/premium_request/usage"}
	g := newFixtureServer(t)
	g.status(r.premiumPath, http.StatusBadRequest, "Time period cannot be more than 2 years in the past.")
	oldest := []time.Time{time.Date(2024, 9, 8, 0, 0, 0, 0, time.UTC)}
	if _, err := itemized(ctx(t), g.Client, oldest, r.premiumPath, r.page, r.premiumPoint, testNow); err != nil {
		t.Errorf("the oldest day refused is a day gone, not a failure: %v", err)
	}
	later := []time.Time{time.Date(2025, 11, 13, 0, 0, 0, 0, time.UTC)}
	if _, err := itemized(ctx(t), g.Client, later, r.premiumPath, r.page, r.premiumPoint, testNow); err == nil {
		t.Error("a 400 for a day inside the two years was read as nothing")
	}
	// And a day before the two years is not asked at all.
	before := []time.Time{time.Date(2024, 9, 7, 0, 0, 0, 0, time.UTC)}
	asked := len(g.calls(r.premiumPath))
	if _, err := itemized(ctx(t), g.Client, before, r.premiumPath, r.page, r.premiumPoint, testNow); err != nil {
		t.Fatal(err)
	}
	if n := len(g.calls(r.premiumPath)) - asked; n != 0 {
		t.Errorf("asked about a day past the two years %d times", n)
	}
}

// TestAPremiumReportFailingKeepsTheBill: a premium request day GitHub could
// not answer twice is a failure that goes up with the bill's rows and the AI
// credit rows, which were read before it.
func TestAPremiumReportFailingKeepsTheBill(t *testing.T) {
	t.Parallel()
	f := premiumServer(t)
	f.status("/users/octocat/settings/billing/premium_request/usage", http.StatusBadGateway, "Server Error")
	points, err := Billing{Login: "octocat", Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err == nil {
		t.Fatal("a day answered 502 twice is a failure, and none was returned")
	}
	if n := len(only(t, points, "gh_billing_usage")); n != 4 {
		t.Errorf("got %d rows of the bill, want its 4", n)
	}
	if n := len(only(t, points, "gh_ai_credit_usage")); n != 2 {
		t.Errorf("got %d AI credit rows, want the 2 of day 3", n)
	}
}
