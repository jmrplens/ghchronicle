package collect

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// aiCreditServer serves the bill of billing_usage_ai.json in September and an
// empty one in every other month, and the AI credit report of each of the two
// days that bill charged AI credits on.
func aiCreditServer(t *testing.T) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("month") == "9" {
			f.write(w, "billing_usage_ai.json")
			return
		}
		_, _ = w.Write([]byte(`{"usageItems":[]}`))
	})
	f.handle("/users/octocat/settings/billing/ai_credit/usage", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("day") {
		case "1":
			f.write(w, "ai_credit_usage.json")
		case "3":
			f.write(w, "ai_credit_usage_day3.json")
		default:
			_, _ = w.Write([]byte(`{"usageItems":[]}`))
		}
	})
	return f
}

// TestAICreditsAreReadForTheDaysTheBillCharged: the AI credit report is asked
// about each day the bill charged AI credits on, once, and about no other,
// and each line becomes a row of that day, by model.
func TestAICreditsAreReadForTheDaysTheBillCharged(t *testing.T) {
	t.Parallel()
	f := aiCreditServer(t)
	points, err := Billing{Login: "octocat", Months: 2}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)

	// Day 1 carries two AI credit lines, day 2 a line of minutes and nothing
	// else, day 3 one AI credit line, and August none: two requests, not one
	// per line, and none for the day the bill charged only minutes on.
	var asked []string
	for _, c := range f.calls("/users/octocat/settings/billing/ai_credit/usage") {
		asked = append(asked, c.Query["year"]+"-"+c.Query["month"]+"-"+c.Query["day"])
	}
	if want := []string{"2026-9-1", "2026-9-3"}; !slices.Equal(asked, want) {
		t.Errorf("asked the AI credit report about %v, want %v", asked, want)
	}

	ai := only(t, points, "gh_ai_credit_usage")
	if len(ai) != 4 {
		t.Fatalf("got %d AI credit rows, want the 2 lines of each of the 2 days", len(ai))
	}
	checkCodeReviewCredits(t, points)

	// Zero on every count is a count GitHub did not keep, not none.
	opus := find(t, points, "gh_ai_credit_usage", map[string]string{"model": "Claude Opus 5"})
	for _, name := range aiCreditTokens {
		if _, has := opus.Fields[name]; has {
			t.Errorf("a line with every token count zero wrote %s: %v", name, opus.Fields)
		}
	}

	// Net is not always zero, and a model chosen by Auto is its own series.
	paid := find(t, points, "gh_ai_credit_usage", map[string]string{"model": "Claude Opus 4.8"})
	if paid.Fields["net"] != 190.57943125 || paid.Fields["net_quantity"] != 19057.943125 {
		t.Errorf("fields = %v, want what was billed", paid.Fields)
	}
	find(t, points, "gh_ai_credit_usage", map[string]string{"model": "Auto: Claude Sonnet 4.6"})

	// The bill is read as it always was: the AI credit report adds rows of
	// its own and takes nothing out of gh_billing_usage.
	if n := len(only(t, points, "gh_billing_usage")); n != 4 {
		t.Errorf("got %d rows of the bill, want its 4 lines", n)
	}
	for _, p := range only(t, points, "gh_billing_usage") {
		if _, has := p.Tags["model"]; has {
			t.Errorf("the bill names no model: %v", p.Tags)
		}
	}
}

// checkCodeReviewCredits reads the line of day 1 that counted tokens.
func checkCodeReviewCredits(t *testing.T, points []sink.Point) {
	t.Helper()
	review := find(t, points, "gh_ai_credit_usage", map[string]string{"model": "Code Review model"})
	if want := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC); !review.Time.Equal(want) {
		t.Errorf("stamped %s, want the start of the day asked about, %s", review.Time, want)
	}
	if review.Tags["user"] != "octocat" || review.Tags["product"] != "Copilot" ||
		review.Tags["sku"] != "Copilot AI Credits" || review.Tags["unit"] != "ai-credits" {
		t.Errorf("tags = %v", review.Tags)
	}
	for _, tag := range []string{"owner", "repo", "full_name"} {
		if _, has := review.Tags[tag]; has {
			t.Errorf("the AI credit report names no repository, and the row says %v", review.Tags)
		}
	}
	if review.Fields["quantity"] != 796.534955 || review.Fields["gross"] != 7.96534955 ||
		review.Fields["discount"] != 7.96534955 || review.Fields["net"] != 0.0 ||
		review.Fields["price_per_unit"] != 0.01 {
		t.Errorf("fields = %v", review.Fields)
	}
	if review.Fields["token_input"] != int64(174680) || review.Fields["token_cache_read"] != int64(17355109) ||
		review.Fields["token_image_input"] != int64(0) {
		t.Errorf("a line that counted tokens writes all six, got %v", review.Fields)
	}
	if review.Fields["url"] != "https://github.com/settings/billing/summary" {
		t.Errorf("url = %v, want the bill", review.Fields["url"])
	}
}

// TestAnAICreditReportOlderThanTwoYearsIsNotAsked: GitHub refuses a period
// that begins more than two years back with a 400, and a backfill's walk of
// the bill reaches further than that.
func TestAnAICreditReportOlderThanTwoYearsIsNotAsked(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.handle("/users/octocat/settings/billing/ai_credit/usage", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"Time period cannot be more than 2 years in the past."}`))
	})
	f.file("/users/octocat/settings/billing/usage", "billing_usage_ai.json")
	// Two years and a week after the fixture's September 2026, whose bill the
	// fixture server answers for any month asked.
	now := time.Date(2028, 9, 8, 15, 4, 5, 0, time.UTC)
	points, err := Billing{Login: "octocat", Months: 1}.Collect(ctx(t), f.Client, now)
	if err != nil {
		t.Fatalf("a day GitHub no longer serves is not a failure: %v", err)
	}
	if n := len(only(t, points, "gh_billing_usage")); n != 4 {
		t.Errorf("got %d rows of the bill, want its 4 lines all the same", n)
	}
	if calls := f.calls("/users/octocat/settings/billing/ai_credit/usage"); len(calls) != 0 {
		t.Errorf("asked the AI credit report about %d days past its two years", len(calls))
	}

	// The same date two years back is still asked, since GitHub serves it,
	// and the day before it is not. testNow is 2026-09-08.
	r := billingReport{who: "octocat", aiPath: "/users/octocat/settings/billing/ai_credit/usage"}
	g := newFixtureServer(t)
	g.file(r.aiPath, "ai_credit_usage.json")
	days := []time.Time{
		time.Date(2024, 9, 7, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 9, 8, 0, 0, 0, 0, time.UTC),
	}
	got, failed := itemized(ctx(t), g.Client, days, r.aiPath, r.page, r.aiPoint, testNow)
	if failed != nil {
		t.Fatal(failed)
	}
	calls := g.calls(r.aiPath)
	if len(calls) != 1 || calls[0].Query["day"] != "8" {
		t.Errorf("asked %v, want only the 8th of September 2024", calls)
	}
	if len(got) != 2 {
		t.Errorf("got %d rows of the oldest day, want its 2 lines", len(got))
	}
}

// TestTheOldestDayRefusedIsGoneAndNoOtherIs: GitHub's date may already be
// tomorrow's near midnight UTC, so a 400 for the oldest day is that day gone;
// a 400 for any day after it is a failure.
func TestTheOldestDayRefusedIsGoneAndNoOtherIs(t *testing.T) {
	t.Parallel()
	r := billingReport{who: "octocat", aiPath: "/users/octocat/settings/billing/ai_credit/usage"}
	g := newFixtureServer(t)
	g.status(r.aiPath, http.StatusBadRequest, "Time period cannot be more than 2 years in the past.")
	oldest := []time.Time{time.Date(2024, 9, 8, 0, 0, 0, 0, time.UTC)}
	if _, err := itemized(ctx(t), g.Client, oldest, r.aiPath, r.page, r.aiPoint, testNow); err != nil {
		t.Errorf("the oldest day refused is a day gone, not a failure: %v", err)
	}
	later := []time.Time{time.Date(2024, 9, 9, 0, 0, 0, 0, time.UTC)}
	if _, err := itemized(ctx(t), g.Client, later, r.aiPath, r.page, r.aiPoint, testNow); err == nil {
		t.Error("a 400 for a day inside the window was read as nothing")
	}
}

// TestOneAICreditDayFailingKeepsTheRest: a day GitHub could not answer twice
// costs that day. The other day of the bill and every organization's bill and
// AI credits are still read, and the failure goes up with them.
func TestOneAICreditDayFailingKeepsTheRest(t *testing.T) {
	t.Parallel()
	f := aiCreditServer(t)
	f.handle("/users/octocat/settings/billing/ai_credit/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("day") == "1" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"Server Error"}`))
			return
		}
		f.write(w, "ai_credit_usage_day3.json")
	})
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_ai.json")
	f.file("/organizations/acme/settings/billing/ai_credit/usage", "ai_credit_usage.json")
	points, err := Billing{Login: "octocat", Orgs: []string{"acme"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err == nil {
		t.Fatal("a day answered 502 twice is a failure, and none was returned")
	}
	var day1 []string
	for _, c := range f.calls("/users/octocat/settings/billing/ai_credit/usage") {
		if c.Query["day"] == "1" {
			day1 = append(day1, c.Query["day"])
		}
	}
	if len(day1) != 2 {
		t.Errorf("asked the failing day %d times, want the client's two", len(day1))
	}
	for _, p := range only(t, points, "gh_ai_credit_usage") {
		if p.Time.Day() != 3 {
			t.Errorf("a row of the day that failed: %v %v", p.Time, p.Tags)
		}
	}
	if n := len(only(t, points, "gh_ai_credit_usage")); n != 2 {
		t.Errorf("got %d rows of the account's AI credits, want the 2 of day 3", n)
	}
	if n := len(only(t, points, "gh_org_billing_usage")); n != 4 {
		t.Errorf("got %d rows of the organization's bill, want its 4", n)
	}
	if n := len(only(t, points, "gh_org_ai_credit_usage")); n != 4 {
		t.Errorf("got %d rows of the organization's AI credits, want the 2 of each of 2 days", n)
	}
}

// TestAnOrganizationsAICreditsAreItsOwn: an organization's AI credit report is
// read for the days its own bill charged them, into a measurement of its own,
// and one the token may not read is nothing rather than a failure.
func TestAnOrganizationsAICreditsAreItsOwn(t *testing.T) {
	t.Parallel()
	f := aiCreditServer(t)
	f.file("/organizations/acme/settings/billing/usage", "billing_usage_ai.json")
	f.file("/organizations/acme/settings/billing/ai_credit/usage", "ai_credit_usage.json")
	f.file("/organizations/strangers/settings/billing/usage", "billing_usage_ai.json")
	f.status("/organizations/strangers/settings/billing/ai_credit/usage", http.StatusNotFound, "Not Found")
	points, err := Billing{Login: "octocat", Orgs: []string{"acme", "strangers"}, Months: 1}.Collect(ctx(t), f.Client, testNow)
	if err != nil {
		t.Fatalf("an AI credit report that is not ours to read is not an error: %v", err)
	}
	checkPoints(t, points)
	theirs := only(t, points, "gh_org_ai_credit_usage")
	// Two days, two lines each, all of acme's: strangers answered nothing.
	if len(theirs) != 4 {
		t.Fatalf("got %d rows of the organizations' AI credits, want 4", len(theirs))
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
	for _, p := range only(t, points, "gh_ai_credit_usage") {
		if _, has := p.Tags["org"]; has {
			t.Errorf("the account's AI credits carry an organization: %v", p.Tags)
		}
	}
}

// TestTwoAICreditLinesOfOneRowAreAddedUp: two lines with one product, SKU,
// model and unit on one day are one row, and a token count only one of them
// carries is that one's.
func TestTwoAICreditLinesOfOneRowAreAddedUp(t *testing.T) {
	t.Parallel()
	tags := map[string]string{"user": "octocat", "product": "Copilot", "sku": "Copilot AI Credits", "model": "GPT-5.4", "unit": "ai-credits"}
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	first := sink.Point{
		Measurement: "gh_ai_credit_usage", Tags: tags, Time: day,
		Fields: aiCreditLine{GrossQuantity: 10, DiscountQuantity: 10, PricePerUnit: 0.01, GrossAmount: 0.1, DiscountAmount: 0.1}.
			fields("https://github.com/settings/billing/summary"),
	}
	second := sink.Point{
		Measurement: "gh_ai_credit_usage", Tags: tags, Time: day,
		Fields: aiCreditLine{GrossQuantity: 5, NetQuantity: 5, PricePerUnit: 0.01, GrossAmount: 0.05, NetAmount: 0.05, TokenInput: 100, TokenOutput: 20}.
			fields("https://github.com/settings/billing/summary"),
	}
	rows := map[string]int{}
	points := sumInto(nil, rows, first, aiCreditAmounts)
	points = sumInto(points, rows, second, aiCreditAmounts)
	if len(points) != 1 {
		t.Fatalf("got %d rows, want one", len(points))
	}
	got := points[0].Fields
	if got["quantity"] != 15.0 || got["net_quantity"] != 5.0 || got["discount_quantity"] != 10.0 {
		t.Errorf("fields = %v, want the quantities added up", got)
	}
	if got["token_input"] != int64(100) || got["token_output"] != int64(20) {
		t.Errorf("fields = %v, want the tokens of the one line that counted them", got)
	}
	if got["price_per_unit"] != 0.01 {
		t.Errorf("a price is not added up: %v", got["price_per_unit"])
	}
}
