package collect

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// sponsorsActivityArgs is what the activity log is asked with beside its
// page. period defaults to MONTH and is named; includeAsSponsor brings the
// sponsorships the account made beside those it received, and includePrivate
// the ones whose sponsor hid. Asked about an account that is not the token's,
// the log answered a totalCount of 0 and no error (sindresorhus, 2026-12-14),
// so it is safe inside the account query whoever targets.user names.
const sponsorsActivityArgs = "period: ALL, includeAsSponsor: true, includePrivate: true, " +
	"orderBy: {field: TIMESTAMP, direction: DESC}, "

// sponsorsActivitySelection is one page of the log. The party's databaseId
// rides beside its login, so a row keeps saying whom it was about after the
// login changes.
const sponsorsActivitySelection = `totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
        id action timestamp
        sponsor { ... on User { login databaseId } ... on Organization { login databaseId } }
        sponsorable { ... on User { login databaseId } ... on Organization { login databaseId } }
        sponsorsTier { name monthlyPriceInCents isOneTime }
        previousSponsorsTier { name monthlyPriceInCents isOneTime }
        paymentSource currentPrivacyLevel viaBulkSponsorship
      }`

// sponsorsActivityPagesQuery is the log past its first page, which only a
// backfill reads: a sweep reads the hundred newest in the account query, and
// a hundred sponsorships started, canceled or changed in an hour is not an
// account this was written for.
var sponsorsActivityPagesQuery = partedQuery{
	name:   "sponsorsActivityPages",
	decls:  map[string]string{"login": gqlString, "after": "String", "first": "Int!"},
	open:   "  user(login: $login) {",
	close:  "  }",
	shared: []string{"login", "after", "first"},
	parts: []queryPart{{selection: "    sponsorsActivities(" + sponsorsActivityArgs +
		"first: $first, after: $after) {\n      " + sponsorsActivitySelection + "\n    }"}},
}

// sponsorsActivities is one page of the log, newest first.
type sponsorsActivities struct {
	TotalCount int                `json:"totalCount"`
	PageInfo   pageInfo           `json:"pageInfo"`
	Nodes      []sponsorsActivity `json:"nodes"`
}

// activityParty is one side of an activity, null when GitHub hides it.
type activityParty struct {
	Login      string `json:"login"`
	DatabaseID int    `json:"databaseId"`
}

// activityTier is the tier an activity was at, or moved from.
type activityTier struct {
	Name                string `json:"name"`
	MonthlyPriceInCents int    `json:"monthlyPriceInCents"`
	IsOneTime           bool   `json:"isOneTime"`
}

// sponsorsActivity is one thing that happened to a sponsorship: started,
// canceled, moved to another tier, refunded, a change scheduled, or a match
// switched off. It never changes after it happened, but what it says about
// the other party can: whether it is shown, and under which login.
type sponsorsActivity struct {
	ID            string         `json:"id"`
	Action        string         `json:"action"`
	Timestamp     time.Time      `json:"timestamp"`
	Sponsor       *activityParty `json:"sponsor"`
	Sponsorable   *activityParty `json:"sponsorable"`
	Tier          *activityTier  `json:"sponsorsTier"`
	PreviousTier  *activityTier  `json:"previousSponsorsTier"`
	PaymentSource string         `json:"paymentSource"`
	Privacy       string         `json:"currentPrivacyLevel"`
	ViaBulk       bool           `json:"viaBulkSponsorship"`
}

// moreSponsorsActivities is the log as far as w reaches, from the first page
// the account query read: that page alone on a sweep, and on to the end, or
// past w.Since, on a backfill. A failure answers what was read with it. The
// bool says the walk stopped with activities still to read, by its page cap,
// at w.Since or by a failure, so the caller leaves the oldest second out of
// the fold: see withoutEdge.
func moreSponsorsActivities(ctx context.Context, c *ghapi.Client, login string, w Walk, log sponsorsActivities) ([]sponsorsActivity, bool, error) {
	acts := slices.Clone(log.Nodes)
	most := w.limit(1)
	first := 100
	for page := 1; log.PageInfo.HasNextPage && page < most; page++ {
		if len(acts) > 0 && w.past(acts[len(acts)-1].Timestamp) {
			break
		}
		var res struct {
			User struct {
				Log sponsorsActivities `json:"sponsorsActivities"`
			} `json:"user"`
		}
		vars := map[string]any{"login": login, "after": log.PageInfo.EndCursor, "first": first}
		if err := sponsorsActivityPagesQuery.ask(ctx, c, vars, &res); err != nil {
			if smaller := smallerPage(err, first); smaller > 0 {
				first = smaller
				page--
				continue
			}
			return acts, true, err
		}
		if res.User.Log.PageInfo.HasNextPage && res.User.Log.PageInfo.EndCursor == log.PageInfo.EndCursor {
			return acts, true, fmt.Errorf("sponsors activity: the page after %q named the same cursor", log.PageInfo.EndCursor)
		}
		log = res.User.Log
		acts = append(acts, log.Nodes...)
	}
	return acts, log.PageInfo.HasNextPage, nil
}

// sponsorsActivityPoints is every activity of the log, each at its own
// instant.
//
// gh_sponsorship says whether a sponsorship is active and since when; this
// says when it started, stopped and changed, which nothing else dates.
//
// The other party is the field party and never a tag: GitHub hides it, as the
// word private, when the sponsor chooses to, and an account can be renamed,
// and either as a tag would open a second row at the activity's past instant
// and leave the old one for ever. So two activities of one action in one
// second, a bulk sponsorship, share an identity, and Member, the activity's
// node id, is what Settle folds them by into one row that counts them.
func sponsorsActivityPoints(login string, acts []sponsorsActivity, base map[string]string) []sink.Point {
	var points []sink.Point
	for _, a := range acts {
		if a.Timestamp.IsZero() || a.Action == "" || a.ID == "" {
			continue
		}
		direction, party := "sponsor", a.Sponsorable
		if a.Sponsorable != nil && strings.EqualFold(a.Sponsorable.Login, login) {
			direction, party = "maintainer", a.Sponsor
		}
		// A hidden party is the word private, as on gh_sponsorship, with no
		// link and no id rather than one guessed at.
		name, id := "private", 0
		if party != nil && party.Login != "" {
			name, id = party.Login, party.DatabaseID
		}
		fields := map[string]any{"activities": 1, "via_bulk": a.ViaBulk, "party": name}
		if name != "private" {
			setNonEmpty(fields, "url", githubPage(name))
		}
		if id != 0 {
			fields["party_id"] = id
		}
		setNonEmpty(fields, "privacy", a.Privacy)
		setNonEmpty(fields, "payment_source", a.PaymentSource)
		if t := a.Tier; t != nil {
			setNonEmpty(fields, "tier", t.Name)
			fields["amount_cents"] = t.MonthlyPriceInCents
			fields["one_time"] = t.IsOneTime
		}
		if t := a.PreviousTier; t != nil {
			setNonEmpty(fields, "previous_tier", t.Name)
			fields["previous_amount_cents"] = t.MonthlyPriceInCents
		}
		points = append(points, sink.Point{
			Measurement: "gh_sponsors_activity",
			Tags: merge(base, map[string]string{
				"direction": direction, "action": strings.ToLower(a.Action),
			}),
			Fields: fields,
			Time:   a.Timestamp,
			Member: a.ID,
		})
	}
	return points
}
