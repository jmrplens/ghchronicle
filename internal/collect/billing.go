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
// which says which model spent them: see aiCredits.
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
	// is how GitHub says it has nothing older.
	Walk Walk
}

// billingReport is one usage report: whose bill it is, whether that is an
// organization's, the path that answers it, the path of its AI credit report,
// and the page it is read on.
type billingReport struct {
	who, path, aiPath, page string
	org                     bool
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

func (b Billing) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	reports := []billingReport{{
		who:    b.Login,
		path:   "/users/" + b.Login + "/settings/billing/usage",
		aiPath: "/users/" + b.Login + "/settings/billing/ai_credit/usage",
		page:   "https://github.com/settings/billing/summary",
	}}
	for _, org := range b.Orgs {
		reports = append(reports, billingReport{
			who: org, org: true,
			path:   "/organizations/" + org + "/settings/billing/usage",
			aiPath: "/organizations/" + org + "/settings/billing/ai_credit/usage",
			page:   "https://github.com/organizations/" + org + "/settings/billing/summary",
		})
	}
	var points []sink.Point
	var failed error
	for _, r := range reports {
		more, err := b.report(ctx, c, r, now)
		points = append(points, more...)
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
	// read list it.
	var aiDays []time.Time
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
			UsageItems []struct {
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
				// Sent by the organization form of the report alone, where
				// it names the organization asked about: see billingRepoTags.
				OrgName string `json:"organizationName"`
			} `json:"usageItems"`
		}
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			if isSkippable(err) {
				empty++
				continue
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
		// Where in points each row of the month is. GitHub lists a repository
		// deleted and created again under its name as two, with one name: on
		// 2026-12-02 kleidos-dev/meter had two lines on four days of one SKU,
		// and the store kept whichever was written last of the two.
		rows := make(map[string]int, len(res.UsageItems))
		// k, not i: i is the month this page belongs to, and it is still
		// live here.
		for k := range res.UsageItems {
			u := &res.UsageItems[k]
			day, ok := billingDay(u.Date)
			if !ok {
				continue
			}
			if strings.EqualFold(u.UnitType, aiCreditUnit) && !slices.ContainsFunc(aiDays, day.Equal) {
				aiDays = append(aiDays, day)
			}
			p := r.point(
				merge(billingRepoTags(r.who, u.OrgName, u.RepositoryName), map[string]string{
					"product": u.Product, "sku": u.SKU, "unit": u.UnitType,
				}),
				map[string]any{
					"quantity": u.Quantity, "price_per_unit": u.PricePerUnit,
					"gross": u.GrossAmount, "discount": u.DiscountAmount, "net": u.NetAmount,
					// The bill itself, which is the only page any of this can
					// be checked against.
					"url": r.page,
				},
				day,
			)
			points = addCharge(points, rows, p)
		}
	}
	return r.withAICredits(ctx, c, points, aiDays, failed, now)
}

// withAICredits adds the AI credit rows of the days the bill named to its
// rows, unless the walk of the bill ended on a failure that is about every
// request that follows.
func (r billingReport) withAICredits(ctx context.Context, c *ghapi.Client, points []sink.Point,
	days []time.Time, failed error, now time.Time,
) ([]sink.Point, error) {
	if failed != nil && !runAlone(failed) {
		return points, failed
	}
	more, err := r.aiCredits(ctx, c, days, now)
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

// aiCreditYears is how far back the AI credit report answers: a period that
// begins earlier is refused with a 400, "Time period cannot be more than 2
// years in the past", which would fail the family where the bill's own walk
// reads an old month as one with nothing in it. Measured on 2026-12-08 at
// about 12:00 UTC: day 8 of December 2024 answered, day 7 and the whole of
// that December did not.
const aiCreditYears = 2

// aiCredits reads the AI credit report for each day the bill charged AI
// credits on, one request a day, into rows of that day.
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
func (r billingReport) aiCredits(ctx context.Context, c *ghapi.Client, days []time.Time, now time.Time) ([]sink.Point, error) {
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
		path := fmt.Sprintf("%s?year=%d&month=%d&day=%d", r.aiPath, day.Year(), int(day.Month()), day.Day())
		var res struct {
			UsageItems []aiCreditLine `json:"usageItems"`
		}
		if _, _, err := c.GetJSON(ctx, path, &res, ""); err != nil {
			// An organization whose AI credit report is not the token's to
			// read, or a GitHub Enterprise Server that has none.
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
			p := r.aiPoint(map[string]string{
				"product": orNone(u.Product), "sku": orNone(u.SKU),
				// GitHub's own name, which can say how the model was chosen:
				// "Auto: GPT-5.4" and "GPT-5.4" are two series.
				"model": orNone(u.Model), "unit": orNone(u.UnitType),
			}, u.fields(r.page), day)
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
