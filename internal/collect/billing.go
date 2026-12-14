package collect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Billing collects what the account actually spent, day by day.
//
// The three old per-product endpoints are gone (410) and the `/user/` form of
// the usage report answers 404; only `/users/{login}/settings/billing/usage`
// works for a personal account. It reports one row per day, product, SKU and
// repository, which is the only place that says which repository burned the
// minutes.
//
// The net amount is not always zero: on this account it carries the monthly
// Copilot credit, so gross, discount and net are all kept rather than assuming
// one can be derived from the others.
//
// The days it charged AI credits on are read again from the AI credit report,
// and the days it charged premium requests on from the premium request report,
// each of which says which model spent them: see itemized.
//
// An organization's budgets are read beside its bill: see budgets.
type Billing struct {
	Login string
	// Orgs are the organizations whose own report is read beside the
	// account's, into gh_org_billing_usage. A repository an organization owns
	// is billed to that organization and never appears in the account's
	// report: on 2026-11-21 kleidos-dev had burned 1,866 Actions minutes that
	// month, and the account's report named none of its repositories. It is a
	// measurement of its own because it is another bill, paid by somebody
	// else, and the account's cost panels add up gh_billing_usage. The
	// organization form answers its owners alone; to anyone else it is a 404,
	// read as a month with nothing in it.
	Orgs []string
	// Months is how far back to walk, counting the current one.
	Months int
	// Walk widens it: a bounded Since walks back to that month, an unbounded
	// one keeps going until three consecutive months come back empty, which
	// is how GitHub says it has nothing older, or until GitHub refuses a month
	// as older than it keeps (see billingMonths).
	Walk Walk
	// Refusals remembers an organization whose budgets the token may not
	// read, and is nil in a backfill, which asks everything. Only the budgets
	// go through it: the budget list of an organization the account is only
	// a member of answers 404 with no ETag, so it would be charged every hour.
	Refusals *Refusals
}

// billingReport is one usage report: whose bill it is, whether that is an
// organization's, the path that answers it, the paths of its AI credit and
// premium request reports, and the page it is read on.
type billingReport struct {
	who, path, aiPath, premiumPath, page string
	org                                  bool
}

// point is one row of the report: gh_billing_usage tagged with the account
// as `user`, or gh_org_billing_usage tagged with the organization as `org`.
func (r billingReport) point(tags map[string]string, fields map[string]any, day time.Time) sink.Point {
	if r.org {
		return sink.Point{Measurement: "gh_org_billing_usage", Tags: merge(tags, map[string]string{"org": r.who}), Fields: fields, Time: day}
	}
	return sink.Point{Measurement: "gh_billing_usage", Tags: merge(tags, map[string]string{"user": r.who}), Fields: fields, Time: day}
}

// aiPoint is one line of the AI credit report: gh_ai_credit_usage tagged with
// the account as `user`, or gh_org_ai_credit_usage tagged with the
// organization as `org`, for the same reason the bill is split that way.
func (r billingReport) aiPoint(tags map[string]string, fields map[string]any, day time.Time) sink.Point {
	if r.org {
		return sink.Point{Measurement: "gh_org_ai_credit_usage", Tags: merge(tags, map[string]string{"org": r.who}), Fields: fields, Time: day}
	}
	return sink.Point{Measurement: "gh_ai_credit_usage", Tags: merge(tags, map[string]string{"user": r.who}), Fields: fields, Time: day}
}

// premiumPoint is one line of the premium request report:
// gh_premium_request_usage tagged with the account as `user`, or
// gh_org_premium_request_usage tagged with the organization as `org`.
func (r billingReport) premiumPoint(tags map[string]string, fields map[string]any, day time.Time) sink.Point {
	if r.org {
		return sink.Point{Measurement: "gh_org_premium_request_usage", Tags: merge(tags, map[string]string{"org": r.who}), Fields: fields, Time: day}
	}
	return sink.Point{Measurement: "gh_premium_request_usage", Tags: merge(tags, map[string]string{"user": r.who}), Fields: fields, Time: day}
}

func (b Billing) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	reports := []billingReport{{
		who:         b.Login,
		path:        "/users/" + b.Login + "/settings/billing/usage",
		aiPath:      "/users/" + b.Login + "/settings/billing/ai_credit/usage",
		premiumPath: "/users/" + b.Login + "/settings/billing/premium_request/usage",
		page:        "https://github.com/settings/billing/summary",
	}}
	for _, org := range b.Orgs {
		reports = append(reports, billingReport{
			who: org, org: true,
			path:        "/organizations/" + org + "/settings/billing/usage",
			aiPath:      "/organizations/" + org + "/settings/billing/ai_credit/usage",
			premiumPath: "/organizations/" + org + "/settings/billing/premium_request/usage",
			page:        githubPage("organizations", org, "settings", "billing", "summary"),
		})
	}
	var points []sink.Point
	var failed error
	for _, r := range reports {
		more, err := b.report(ctx, c, r, now)
		points = append(points, more...)
		// The budgets are asked whatever the bill answered, unless what it
		// answered is about every request that follows.
		if r.org && (err == nil || runAlone(err)) {
			budgets, spent := b.budgets(ctx, c, r.who, now)
			points, err = append(points, budgets...), errors.Join(err, spent)
		}
		if err == nil {
			continue
		}
		failed = errors.Join(failed, err)
		// A server error two requests met is about that report, and the
		// next organization's bill is still GitHub's to give. A spent
		// budget, a bad token or a canceled sweep is about every request
		// that follows.
		if !runAlone(err) {
			return points, failed
		}
	}
	return points, failed
}

// report walks one report back month by month.
func (b Billing) report(ctx context.Context, c *ghapi.Client, r billingReport, now time.Time) ([]sink.Point, error) {
	months := b.Months
	if months <= 0 {
		months = 1
	}
	if b.Walk.Pages != 0 {
		months = b.Walk.limit(months)
	}
	var points []sink.Point
	// The days the bill charged AI credits on, which are the only days the
	// AI credit report is asked about, each once however many of the months
	// read list it, and the same of premium requests and their report.
	var aiDays, premiumDays []time.Time
	var failed error
	empty := 0
	// Counted back from the first of the month: Go reads November 31 as
	// December 1, so counted back from the 31st the walk asked for five months
	// of the year twice and for the five before them never, and from the 29th
	// or the 30th it skipped February. A backfill wrote nothing of the skipped
	// months and recorded itself complete. A sweep reads two months, and the
	// days it skipped the earlier one on are the last of their month, so no
	// later sweep read it either. In UTC, whatever zone now is in: it is a date
	// to count from, and a zone whose clocks go forward at midnight on a first
	// has no such instant, which Go gives as the day before.
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := range months {
		t := first.AddDate(0, -i, 0)
		if b.Walk.past(time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC)) {
			break
		}
		if empty >= 3 {
			break
		}
		path := fmt.Sprintf("%s?year=%d&month=%d", r.path, t.Year(), int(t.Month()))
		var res struct {
			UsageItems []billingLine `json:"usageItems"`
		}
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			if isSkippable(err) {
				empty++
				continue
			}
			// GitHub's own end of the history, which a backfill reaches: an
			// answer about how far back it keeps, not about this month.
			if i >= billingMonths && isBadRequest(err) {
				break
			}
			// The months already read stay read, and so do the AI credit
			// days they named.
			failed = err
			break
		}
		if len(res.UsageItems) == 0 {
			empty++
		} else {
			empty = 0
		}
		more, ai, premium := r.charges(res.UsageItems)
		points = append(points, more...)
		for _, day := range ai {
			aiDays = addDay(aiDays, day)
		}
		for _, day := range premium {
			premiumDays = addDay(premiumDays, day)
		}
	}
	return r.withItemized(ctx, c, points, aiDays, premiumDays, failed, now)
}

// billingLine is one line of the usage report.
type billingLine struct {
	Date           string  `json:"date"`
	Product        string  `json:"product"`
	SKU            string  `json:"sku"`
	Quantity       float64 `json:"quantity"`
	UnitType       string  `json:"unitType"`
	PricePerUnit   float64 `json:"pricePerUnit"`
	GrossAmount    float64 `json:"grossAmount"`
	DiscountAmount float64 `json:"discountAmount"`
	NetAmount      float64 `json:"netAmount"`
	RepositoryName string  `json:"repositoryName"`
	// Sent by the organization form of the report alone, where it names the
	// organization asked about: see billingRepoTags.
	OrgName string `json:"organizationName"`
}

// charges is one month of the bill as its rows, and the days it charged AI
// credits and premium requests on.
func (r billingReport) charges(lines []billingLine) (points []sink.Point, aiDays, premiumDays []time.Time) {
	// Where in points each row of the month is. GitHub lists a repository
	// deleted and created again under its name as two, with one name: on
	// 2026-12-02 kleidos-dev/meter had two lines on four days of one SKU,
	// and the store kept whichever was written last of the two.
	rows := make(map[string]int, len(lines))
	for k := range lines {
		u := &lines[k]
		day, ok := billingDay(u.Date)
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(u.UnitType, aiCreditUnit):
			aiDays = addDay(aiDays, day)
		case strings.EqualFold(u.UnitType, premiumUnit):
			premiumDays = addDay(premiumDays, day)
		}
		p := r.point(
			merge(billingRepoTags(r.who, u.OrgName, u.RepositoryName), map[string]string{
				"product": u.Product, "sku": u.SKU, "unit": u.UnitType,
			}),
			map[string]any{
				"quantity": u.Quantity, "price_per_unit": u.PricePerUnit,
				"gross": u.GrossAmount, "discount": u.DiscountAmount, "net": u.NetAmount,
				// The bill itself, which is the only page any of this can be
				// checked against.
				"url": r.page,
			},
			day,
		)
		points = addCharge(points, rows, p)
	}
	return points, aiDays, premiumDays
}

// addDay adds a day to a list of days, once.
func addDay(days []time.Time, day time.Time) []time.Time {
	if slices.ContainsFunc(days, day.Equal) {
		return days
	}
	return append(days, day)
}

// withItemized adds the AI credit and premium request rows of the days the
// bill named to its rows, unless the walk of the bill, or of the first report,
// ended on a failure that is about every request that follows.
func (r billingReport) withItemized(ctx context.Context, c *ghapi.Client, points []sink.Point,
	aiDays, premiumDays []time.Time, failed error, now time.Time,
) ([]sink.Point, error) {
	if failed != nil && !runAlone(failed) {
		return points, failed
	}
	more, err := itemized(ctx, c, aiDays, r.aiPath, r.page, r.aiPoint, now)
	points, failed = append(points, more...), errors.Join(failed, err)
	if err != nil && !runAlone(err) {
		return points, failed
	}
	more, err = itemized(ctx, c, premiumDays, r.premiumPath, r.page, r.premiumPoint, now)
	return append(points, more...), errors.Join(failed, err)
}

// billingDay is the day a line of the bill is stamped at.
//
// GitHub dates these rows itself. Stamping them at their own day is what
// makes a re-read of last month rewrite the same rows instead of piling a
// second copy on today. The field is documented as a date and delivered as a
// full RFC 3339 timestamp, so both are accepted rather than trusting either.
func billingDay(date string) (time.Time, bool) {
	day, err := time.Parse(time.RFC3339, date)
	if err != nil {
		day, err = time.Parse("2006-01-02", date)
		if err != nil {
			return time.Time{}, false
		}
	}
	// The timestamp GitHub sends is the first billed minute of the day, not
	// midnight: measured on this account, 502 of 990 rows arrived at times
	// like 00:58:36. A row is one repository, one SKU, one day, so it is
	// stamped at the day, and a re-read rewrites it whatever minute GitHub
	// reports next time.
	return day.UTC().Truncate(24 * time.Hour), true
}

// aiCreditUnit is the unitType the usage report gives a charge of AI credits,
// whatever product spent them: "Copilot AI Credits" and "Code Security AI
// Credits" both arrive as it.
const aiCreditUnit = "AICredits"

// premiumUnit is the unitType the usage report gives a charge of premium
// requests, whatever SKU: "Copilot Premium Request" and "Coding Agent Premium
// Request" both arrive as it (2026-12-14). The premium request report itself
// says "requests", which is why the match ignores case.
const premiumUnit = "Requests"

// aiCreditYears is how far back the AI credit report answers: a period that
// begins earlier is refused with a 400, "Time period cannot be more than 2
// years in the past", which would fail the family where the bill's own walk
// reads an old month as one with nothing in it. Measured on 2026-12-08 at
// about 12:00 UTC: day 8 of December 2024 answered, day 7 and the whole of
// that December did not. The premium request report answers the same 400 by
// the same rule: on 2026-12-14 at 14:21 UTC day 14 of December 2024 answered
// and day 13 did not.
const aiCreditYears = 2

// billingMonths is how many months the usage report serves, counting the one
// in progress: GitHub announced on 2026-12-02 that from 2027-01-01 it answers
// the past 24 months, "matching the AI credit and premium request usage
// reports", whose answer past them is a 400. So a 400 for a month 24 or more
// back is where the history ends, which a backfill reaches, and not a failure:
// read as one, every backfill after 2027-01-01 would fail the family. On
// 2026-12-14 the report still answered every month asked, 2023-11 an empty
// list, so the walk is not cut at 24 in advance, and a backfill before
// 2027-01-01 still reads whatever older months GitHub serves. A 400 for a month
// inside the 24 is a failure, as any other.
const billingMonths = 24

// itemized reads a report that itemizes the bill by model for each day the bill
// charged its unit on, one request a day, into rows of that day: the AI credit
// report for the days of AI credits, and the premium request report for the
// days of premium requests. report is the report's path, page the bill its
// lines are itemized on, and point makes a line's row.
//
// The bill says how much and the AI credit report says which model: the
// usage report has no model and no tokens, and the AI credit report has no
// date. Asked for a month, it answers the month as one line per model; asked
// for a day, the day's, and on every day measured those add up to the bill's
// AI credit line for that day (2026-06-05: 19,057.94 credits of Claude Opus 4.8
// and 48.65 of Claude Sonnet 4.6, the bill's 19,106.59). A month is no row,
// because it hides when the money went: June 2026's 108,441 credits fell
// mostly on the 3rd to the 7th. And asked of every day, most answer an empty
// list: June 2026 charged AI credits on 13 days, September and October on
// one each. So the bill names the days. A sweep reads two months of the bill,
// so the day in progress is asked again on every pass and rewritten, and a
// day that has stopped moving answers 304.
//
// It is the same money as the bill's AI credit lines, split by model instead
// of by repository, which is why it is a measurement apart: a panel adding up
// both would count it twice.
//
// Premium requests are the same story in another unit, which is why they are
// a measurement of their own and not rows of the AI credit one: a request was
// billed at 0.04 USD and a credit at 0.01, so a sum by model over both would
// add requests to credits. GitHub billed premium requests until it moved to AI
// credits on 2026-06-01, and the bill names no day of them since, so a sweep
// asks the premium report about nothing and the history comes from a billing
// backfill. The report answers the same lines as the AI credit report asked
// about the same day: on 2025-11-13 three, by model, at "requests", and on
// 2025-12-21 the Code Review model's 8 and the Coding Agent model's 1, the
// bill's Copilot and Coding Agent premium request lines of the day. Its lines
// carry no token counts, which aiCreditLine.fields leaves out when they are
// absent, so one line type decodes both.
func itemized(ctx context.Context, c *ghapi.Client, days []time.Time, report, page string,
	point func(map[string]string, map[string]any, time.Time) sink.Point, now time.Time,
) ([]sink.Point, error) {
	// The oldest day GitHub serves, which it does serve: the same date two
	// years back. Which clock GitHub counts that date by was measured at
	// midday UTC only, so near midnight its date may already be tomorrow's
	// and the oldest day refused; that one day's 400 is read as the day
	// having gone, which by then it has, and any other 400 is a failure.
	oldest := now.UTC().Truncate(24*time.Hour).AddDate(-aiCreditYears, 0, 0)
	var points []sink.Point
	var failed error
	rows := make(map[string]int, len(days))
	for _, day := range days {
		if day.Before(oldest) {
			continue
		}
		path := fmt.Sprintf("%s?year=%d&month=%d&day=%d", report, day.Year(), int(day.Month()), day.Day())
		var res struct {
			UsageItems []aiCreditLine `json:"usageItems"`
		}
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			// An organization whose report is not the token's to read, or a
			// GitHub Enterprise Server that has none.
			if isSkippable(err) || (day.Equal(oldest) && isBadRequest(err)) {
				continue
			}
			failed = errors.Join(failed, err)
			// One day GitHub could not answer twice is that day's: the
			// days after it are still asked, and the failure goes up with
			// the rows they gave.
			if !runAlone(err) {
				return points, failed
			}
			continue
		}
		for k := range res.UsageItems {
			u := &res.UsageItems[k]
			p := point(map[string]string{
				"product": orNone(u.Product), "sku": orNone(u.SKU),
				// GitHub's own name, which can say how the model was chosen:
				// "Auto: GPT-5.4" and "GPT-5.4" are two series.
				"model": orNone(u.Model), "unit": orNone(u.UnitType),
			}, u.fields(page), day)
			points = sumInto(points, rows, p, aiCreditAmounts)
		}
	}
	return points, failed
}

// isBadRequest reports whether GitHub answered 400.
func isBadRequest(err error) bool {
	status, ok := errors.AsType[*ghapi.StatusError](err)
	return ok && status.Code == http.StatusBadRequest
}

// aiCreditLine is one line of the AI credit report.
type aiCreditLine struct {
	Product          string  `json:"product"`
	SKU              string  `json:"sku"`
	Model            string  `json:"model"`
	UnitType         string  `json:"unitType"`
	PricePerUnit     float64 `json:"pricePerUnit"`
	GrossQuantity    float64 `json:"grossQuantity"`
	GrossAmount      float64 `json:"grossAmount"`
	DiscountQuantity float64 `json:"discountQuantity"`
	DiscountAmount   float64 `json:"discountAmount"`
	NetQuantity      float64 `json:"netQuantity"`
	NetAmount        float64 `json:"netAmount"`
	TokenInput       int64   `json:"tokenInput"`
	TokenOutput      int64   `json:"tokenOutput"`
	TokenImageInput  int64   `json:"tokenImageInput"`
	TokenImageOutput int64   `json:"tokenImageOutput"`
	TokenCacheRead   int64   `json:"tokenCacheRead"`
	TokenCacheWrite  int64   `json:"tokenCacheWrite"`
}

// aiCreditTokens are the six token counts of an AI credit row.
var aiCreditTokens = []string{
	"token_input", "token_output", "token_image_input", "token_image_output",
	"token_cache_read", "token_cache_write",
}

// aiCreditAmounts are the fields two lines of one row add up in.
var aiCreditAmounts = append([]string{
	"quantity", "discount_quantity", "net_quantity", "gross", "discount", "net",
}, aiCreditTokens...)

// fields is the line as the fields of its row, page being the bill it is
// itemized on.
//
// The token counts were zero on every line read from June to November 2026
// and on none of December's, the same model and product included: a zero
// there is a count GitHub was not keeping yet, not a model that read no
// token. So the six are written together when one of them is not zero, and
// left out otherwise rather than recorded as none.
func (u aiCreditLine) fields(page string) map[string]any {
	fields := map[string]any{
		"quantity": u.GrossQuantity, "discount_quantity": u.DiscountQuantity, "net_quantity": u.NetQuantity,
		"price_per_unit": u.PricePerUnit, "gross": u.GrossAmount, "discount": u.DiscountAmount, "net": u.NetAmount,
		"url": page,
	}
	tokens := []int64{u.TokenInput, u.TokenOutput, u.TokenImageInput, u.TokenImageOutput, u.TokenCacheRead, u.TokenCacheWrite}
	if slices.ContainsFunc(tokens, func(n int64) bool { return n != 0 }) {
		for i, name := range aiCreditTokens {
			fields[name] = tokens[i]
		}
	}
	return fields
}

// addCharge appends a charge, or adds its amounts to the row it shares with one
// already there. rows is where in points each row of the month is.
func addCharge(points []sink.Point, rows map[string]int, p sink.Point) []sink.Point {
	return sumInto(points, rows, p, []string{"quantity", "gross", "discount", "net"})
}

// sumInto appends p, or adds each of the named fields it carries to the row it
// shares with one already there, taking the field as it comes where that row
// has none. rows is where in points each row is.
func sumInto(points []sink.Point, rows map[string]int, p sink.Point, amounts []string) []sink.Point {
	id := sink.Identity(p)
	at, again := rows[id]
	if !again {
		rows[id] = len(points)
		return append(points, p)
	}
	for _, name := range amounts {
		more, has := p.Fields[name]
		if !has {
			continue
		}
		switch so := points[at].Fields[name].(type) {
		case float64:
			if m, ok := more.(float64); ok {
				points[at].Fields[name] = so + m
			}
		case int64:
			if m, ok := more.(int64); ok {
				points[at].Fields[name] = so + m
			}
		case nil:
			points[at].Fields[name] = more
		}
	}
	return points
}

// billingRepoTags names the repository a charge belongs to, in the one shape
// every other measurement names one in.
//
// `organizationName` is sent by the organization form of the report alone,
// where it is required and names the organization asked about, the owner of
// every repository in it; the account's form never sends it, absent rather
// than empty, and bills the login. So the organization, where there is one,
// is the owner, and otherwise the account is.
//
// A charge that belongs to no repository names none of the three. Those rows
// are the monthly Copilot credit, three of the 937 measured, and they are not
// about a repository, so saying the account owns one would be an invention
// rather than a fallback.
func billingRepoTags(login, org, repo string) map[string]string {
	if repo == "" {
		return repoTags("", "")
	}
	if org != "" {
		return repoTags(org, repo)
	}
	return repoTags(login, repo)
}

// orgBudget is one budget of an organization's billing, as the budget list
// gives it.
type orgBudget struct {
	ID string `json:"id"`
	// ProductPricing or SkuPricing, which says whether ProductSKU names a
	// product or one SKU of one.
	Type       string  `json:"budget_type"`
	ProductSKU string  `json:"budget_product_sku"`
	Scope      string  `json:"budget_scope"`
	Entity     string  `json:"budget_entity_name"`
	Amount     float64 `json:"budget_amount"`
	Prevent    bool    `json:"prevent_further_usage"`
	Alerting   struct {
		WillAlert  bool     `json:"will_alert"`
		Recipients []string `json:"alert_recipients"`
	} `json:"budget_alerting"`
}

// budgetPages bounds the budget list's walk, which GitHub ends with
// has_next_page false: an organization held four budgets on one page on
// 2026-12-14, and a list that kept saying there is more would otherwise be
// asked for ever.
const budgetPages = 50

// budgets reads an organization's billing budgets into a daily snapshot,
// gh_org_budget, one row per budget.
//
// GitHub keeps no history of a budget: the list answers what each one is now,
// and editing one changes it in place. So the row is stamped at 00:00 UTC and
// rewritten through the day, which makes the stored rows the only record of
// when a budget was raised, lowered or told to stop the spending. It is read
// by the billing family and not the organizations one because it is part of
// the bill: the same permission, the same owners-only answer, and drawn beside
// gh_org_billing_usage. An organization the token may not read the budgets of
// answers 404, as does the account's own form of the list, which does not exist
// for a personal account and so is never asked (2026-12-14).
//
// Keyed by GitHub's id, with the product, the scope and the entity as tags
// too: the REST description lets an edit change only the amount, the stop,
// the alerting and the expiry, so the three are fixed when the budget is made,
// cost no series of their own, and let a panel group by product without
// reading a UUID. The entity is a name, so a repository renamed under a budget
// of repository scope opens a second row for the one day.
//
// A list read to its end that holds no budget writes one row of its own, every
// tag (none) and the field budgets at 0, so the day has a row: the panel reads
// each organization's newest day as what it has now, and with nothing written
// once the last budget was deleted, that newest day stayed the last one that
// had budgets, drawn as current for good. The row carries no amount, so a store
// that reads each budget's own newest amount never draws it.
func (b Billing) budgets(ctx context.Context, c *ghapi.Client, org string, now time.Time) ([]sink.Point, error) {
	day := now.UTC().Truncate(24 * time.Hour)
	base := "/organizations/" + org + "/settings/billing/budgets"
	var points []sink.Point
	seen := map[string]bool{}
	for page := 1; page <= budgetPages; page++ {
		path := base
		if page > 1 {
			path = fmt.Sprintf("%s?page=%d", base, page)
		}
		var res struct {
			Budgets     []orgBudget `json:"budgets"`
			HasNextPage bool        `json:"has_next_page"`
		}
		if _, _, err := b.Refusals.GetJSON(ctx, c, path, &res, ""); err != nil {
			if isSkippable(err) {
				return points, nil
			}
			// The budgets of the pages before are each one's own row, true
			// whatever the later pages hold, and the failure goes up with
			// them.
			return points, err
		}
		for _, bu := range res.Budgets {
			if bu.ID == "" || seen[bu.ID] {
				continue
			}
			seen[bu.ID] = true
			fields := map[string]any{
				"amount":                bu.Amount,
				"prevent_further_usage": boolInt(bu.Prevent),
				"alerting":              boolInt(bu.Alerting.WillAlert),
				"alert_recipients":      len(bu.Alerting.Recipients),
			}
			setNonEmpty(fields, "budget_type", bu.Type)
			points = append(points, sink.Point{
				Measurement: "gh_org_budget",
				Tags: map[string]string{
					"org": org, "budget": bu.ID, "product": orNone(bu.ProductSKU),
					"scope": orNone(bu.Scope), "entity": orNone(bu.Entity),
				},
				Fields: withURL(fields, githubPage("organizations", org, "settings", "billing", "budgets")),
				Time:   day,
			})
		}
		if !res.HasNextPage || len(res.Budgets) == 0 {
			break
		}
	}
	if len(seen) == 0 {
		points = append(points, sink.Point{
			Measurement: "gh_org_budget",
			Tags: map[string]string{
				"org": org, "budget": noneTag, "product": noneTag, "scope": noneTag, "entity": noneTag,
			},
			Fields: withURL(map[string]any{"budgets": 0},
				githubPage("organizations", org, "settings", "billing", "budgets")),
			Time: day,
		})
	}
	return points, nil
}
