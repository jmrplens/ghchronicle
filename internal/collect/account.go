package collect

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Account collects everything about the person rather than a repository.
//
// It is two GraphQL queries, a point each, beside the REST requests for the
// profile, whose follow count GraphQL gets wrong and whose private numbers it
// does not serve (see profile), and for the packages, which GraphQL does not
// see (see packageCount); and one more point for each further hundred commit
// days a repository has in the trailing year (see moreCommitDays). The first is the
// contribution calendar, every contribution total, the per-repository
// breakdown, the pinned items, the profile flags and the whole sponsors block:
// measured against the live API, one point out of 5000, where the same data
// over REST would be dozens of calls and would not include the calendar at
// all, which exists nowhere else. The second is the shade of every calendar
// year the calendar spans (see shadesQuery).
type Account struct {
	Login string
	// Walk is how far the sponsors activity log is read: its newest hundred,
	// which the account query carries, unless a backfill walks it all.
	Walk Walk
	// Warn is told what is missing with nothing failing: a window whose
	// commit breakdown met GitHub's hundred repositories.
	Warn func(msg string, args ...any)
}

// accountQuery is one query for everything the account family reads, in parts
// that answer on their own: asked whole, as on every pass so far, and in parts
// when GitHub gives up on the whole (see partedQuery). The contributions are
// four parts, each its own contributionsCollection, which GraphQL merges into
// one field when they are asked together.
var accountQuery = partedQuery{
	// Named so a fake can tell it from the history query, which also asks a
	// contributionsCollection of a range.
	name:  "account",
	decls: map[string]string{"login": gqlString, "from": gqlDateTime, "to": gqlDateTime},
	open:  "  user(login: $login) {", close: "  }", shared: []string{"login"},
	parts: []queryPart{
		{selection: `    login createdAt
    followers { totalCount }
    following { totalCount }
    starredRepositories { totalCount }
    watching { totalCount }
    gists { totalCount }
    repositories(privacy: PUBLIC) { totalCount }
    projectsV2 { totalCount }
    packages { totalCount }
    sponsoring { totalCount }
    sponsors { totalCount }
    pronouns
    isHireable isDeveloperProgramMember isCampusExpert
    isGitHubStar isBountyHunter isEmployee
    status { message createdAt indicatesLimitedAvailability }
    pinnedItems(first: 6) {
      nodes {
        __typename
        ... on Repository { nameWithOwner stargazerCount pushedAt }
        ... on Gist { name }
      }
    }`},
		{selection: `    hasSponsorsListing
    monthlyEstimatedSponsorsIncomeInCents
    estimatedNextSponsorsPayoutInCents
    totalSponsorshipAmountAsSponsorInCents
    lifetimeReceivedSponsorshipValues(first: 100) {
      totalCount
      nodes { amountInCents }
    }
    sponsorsListing {
      name isPublic createdAt nextPayoutDate
      activeGoal { kind title targetValue percentComplete }
      tiers(first: 50) {
        totalCount
        nodes { name monthlyPriceInCents isOneTime createdAt adminInfo { isRetired } }
      }
    }
    sponsorshipsAsSponsor(first: 100, activeOnly: false) {
      nodes {
        id createdAt isActive isOneTimePayment privacyLevel
        sponsorable { ... on User { login databaseId } ... on Organization { login databaseId } }
        tier { name monthlyPriceInCents }
      }
    }
    sponsorshipsAsMaintainer(first: 100, includePrivate: true, activeOnly: false) {
      nodes {
        id createdAt isActive isOneTimePayment privacyLevel
        sponsorEntity { ... on User { login databaseId } ... on Organization { login databaseId } }
        tier { name monthlyPriceInCents }
      }
    }
    sponsorsActivities(` + sponsorsActivityArgs + `first: 100) {
      ` + sponsorsActivitySelection + `
    }`},
		{selection: `    lists(first: 100) {
      totalCount
      nodes { name slug isPrivate createdAt lastAddedAt items { totalCount } }
    }`},
		{selection: `    contributionsCollection {
      totalCommitContributions
      totalIssueContributions
      totalPullRequestContributions
      totalPullRequestReviewContributions
      totalRepositoryContributions
      restrictedContributionsCount
      contributionCalendar {
        totalContributions
        weeks { contributionDays { date contributionCount } }
      }
      totalRepositoriesWithContributedCommits
      totalRepositoriesWithContributedIssues
      totalRepositoriesWithContributedPullRequests
      totalRepositoriesWithContributedPullRequestReviews
    }`},
		// The commit days are asked of an explicit window, the trailing year
		// to the second in UTC, and not of the default collection the other
		// parts read, which ends on the viewer's local date: a repository's
		// days come a hundred at a time, and the cursor of the next hundred
		// is an offset into this window's list (see moreCommitDays), so the
		// page after it has to ask the very same bounds. The alias keeps it
		// apart from the default collection, which GraphQL refuses to merge
		// with arguments that differ, and the commit totals of
		// gh_contribution_repo are read from it so that they and the days
		// they are compared with count one window.
		{selection: `    commitDays: contributionsCollection(from: $from, to: $to) {
      commitContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner isPrivate }
        contributions(first: 100) {
          totalCount
          pageInfo { hasNextPage endCursor }
          nodes { occurredAt commitCount }
        }
      }
    }`, vars: []string{"from", "to"}},
		{selection: `    contributionsCollection {
      issueContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner }
        contributions { totalCount }
      }
      pullRequestContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner }
        contributions { totalCount }
      }
      pullRequestReviewContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner }
        contributions { totalCount }
      }
    }`},
		// The repositories created, of the same window as the commit days and
		// for the same reason: past a hundred, the next page's cursor is an
		// offset into it (see moreCreated).
		{selection: `    created: contributionsCollection(from: $from, to: $to) {
      repositoryContributions(first: 100) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { occurredAt repository { nameWithOwner isFork isPrivate } }
      }
    }`, vars: []string{"from", "to"}},
	},
}

// calendarSquare is one square of the contribution calendar, as the account
// query, the shades query and the history query read it.
type calendarSquare struct {
	Date  string `json:"date"`
	Count int    `json:"contributionCount"`
	// Level is GraphQL's contributionLevel: a step of the day's count whose
	// thresholds GitHub sets over the range the query asked for and does not
	// publish, so one day asked in two ranges can come back in two shades
	// with one count. That is why every family that writes it asks whole UTC
	// calendar years for it (calendarYear). Nor is it the profile page's
	// shade: on 2026-12-08 it differed from the page on 6 of the trailing
	// year's 367 days.
	Level string `json:"contributionLevel"`
}

// calendarYear is the range a year's calendar is asked for, by History and by
// the account's shades alike, the year in progress included. GitHub sets the
// thresholds of contributionLevel over the range asked, so two families that
// asked two ranges wrote two shades of one day and the last to run won (14 of
// 367 days on 2026-12-08, 161 on 2026-02-01). Whole days at both ends, since
// bounds at other times answered inconsistently; a future day comes back as 0
// and NONE, and the year asked whole answered the same totals and the same
// shades as the year to now (2026-12-08, 342 days).
func calendarYear(year int) (from, to time.Time) {
	return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(year, 12, 31, 23, 59, 59, 0, time.UTC)
}

// shadesQuery is the shade of every day of each of years, one whole UTC
// calendar year a part, asked beside the account query rather than inside it:
// that query already met the gateway's ten seconds 5 to 6 times in 516 asks
// (2026-11-17 to 2026-12-08), and this one answered in 0.63 to 3.17 s in ten
// asks on 2026-12-08, for one point, 44 KB for two years and 63 KB for
// three. It is named so a fake can tell it from the history query, which asks
// the same field with the same argument names. The aliases are by position,
// y0 the oldest year asked.
func shadesQuery(years []int) (q partedQuery, vars map[string]any) {
	q = partedQuery{
		name:  "contributionShades",
		decls: map[string]string{"login": gqlString},
		open:  "  user(login: $login) {", close: "  }", shared: []string{"login"},
	}
	vars = map[string]any{}
	for i, year := range years {
		from, to := "from"+strconv.Itoa(i), "to"+strconv.Itoa(i)
		q.decls[from], q.decls[to] = gqlDateTime, gqlDateTime
		start, end := calendarYear(year)
		vars[from], vars[to] = start.Format(time.RFC3339), end.Format(time.RFC3339)
		q.parts = append(q.parts, queryPart{
			selection: fmt.Sprintf(`    y%d: contributionsCollection(from: $%s, to: $%s) {
      contributionCalendar { weeks { contributionDays { date contributionLevel } } }
    }`, i, from, to),
			vars: []string{from, to},
		})
	}
	return q, vars
}

// calendarYears is every year the calendar's days fall in, oldest first: two
// on most days, and three in the first week of January, when the trailing
// window starts on a Sunday two years back, or on the 31st of December east of
// UTC, when it already ends on the next year's first day. Read from the dates
// and not from a clock, so the years asked are the years written.
func calendarYears(u *accountUser) []int {
	var years []int
	for _, w := range u.Contributions.Calendar.Weeks {
		for _, d := range w.Days {
			if _, err := time.Parse(dayLayout, d.Date); err != nil {
				continue
			}
			year, _ := strconv.Atoi(d.Date[:4])
			years = append(years, year)
		}
	}
	slices.Sort(years)
	return slices.Compact(years)
}

// shadesOf asks the shade of every year the account's calendar spans, by date.
// A date is taken from the answer of its own year; one that only another
// year's answer lists, which GitHub has not been seen to do, is taken from
// that one rather than left unshaded. A failure returns what did answer: the
// parts are asked on their own when GitHub gives up on the whole, and every
// answer decodes into the one map.
func shadesOf(ctx context.Context, c *ghapi.Client, login string, years []int) (map[string]string, error) {
	if len(years) == 0 {
		// A calendar with no day has nothing to shade, and a query of no
		// part is not one GraphQL accepts.
		return map[string]string{}, nil
	}
	q, vars := shadesQuery(years)
	vars["login"] = login
	var res struct {
		User map[string]struct {
			Calendar struct {
				Weeks []struct {
					Days []calendarSquare `json:"contributionDays"`
				} `json:"weeks"`
			} `json:"contributionCalendar"`
		} `json:"user"`
	}
	err := q.ask(ctx, c, vars, &res)
	shade, own := map[string]string{}, map[string]bool{}
	for i, year := range years {
		prefix := strconv.Itoa(year) + "-"
		for _, w := range res.User["y"+strconv.Itoa(i)].Calendar.Weeks {
			for _, d := range w.Days {
				mine := strings.HasPrefix(d.Date, prefix)
				if d.Level == "" || own[d.Date] || (!mine && shade[d.Date] != "") {
					continue
				}
				shade[d.Date], own[d.Date] = d.Level, mine
			}
		}
	}
	return shade, err
}

// fields is the row: the count, and the shade as GitHub's 0 to 4.
func (d calendarSquare) fields() map[string]any {
	return map[string]any{"contributions": d.Count, "level": contributionLevel(d.Level)}
}

// contributionLevel is GraphQL's contributionLevel as a number: 0 for NONE
// and 1 to 4 for its four steps, which are not the profile page's shades (see
// calendarSquare.Level). A value this table does not know reads as 0 rather
// than as a wrong step.
func contributionLevel(level string) int {
	switch level {
	case "FIRST_QUARTILE":
		return 1
	case "SECOND_QUARTILE":
		return 2
	case "THIRD_QUARTILE":
		return 3
	case "FOURTH_QUARTILE":
		return 4
	}
	return 0
}

// contributionRepos is the shape of three of the four
// ...ContributionsByRepository fields: a repository and a count. They come
// back from the one query that was already being paid for.
type contributionRepos []struct {
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Contributions count `json:"contributions"`
}

// commitContributionRepos is the fourth, asked for the daily rows inside it.
//
// The sub-connection is one node per repository per day, and it is what turns
// the account-wide green calendar into "which repository was that green
// square". Asking for it changed nothing about the cost: measured against the
// live API on 2026-09-10, cost 1, 39 repositories, 534 daily rows.
//
// It comes a hundred days at a time, the largest page GraphQL serves, and a
// busy repository has more: on 2026-12-14 five repositories of this account
// had more than a hundred commit days in the trailing year, and every year
// from 2022 to 2025 had one or two, so moreCommitDays reads the rest.
//
// The repository's own owner comes back as the prefix of nameWithOwner in
// every one of those 39, so ownership is cut out of the name rather than
// asked for a second time.
type commitContributionRepos []commitContributionRepo

// commitContributionRepo is one repository's commit days in a window, as many
// of them as the pages read so far.
type commitContributionRepo struct {
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
		IsPrivate     bool   `json:"isPrivate"`
	} `json:"repository"`
	Contributions struct {
		TotalCount int         `json:"totalCount"`
		PageInfo   pageInfo    `json:"pageInfo"`
		Nodes      []commitDay `json:"nodes"`
	} `json:"contributions"`
}

// commitDay is one repository's commits of one day.
type commitDay struct {
	// A string, not a time.Time, on purpose. See commitDayPoints.
	OccurredAt  string `json:"occurredAt"`
	CommitCount int    `json:"commitCount"`
}

// repoTotal is one repository and one number, which is all
// gh_contribution_repo needs from two differently shaped connections.
type repoTotal struct {
	name  string
	total int
	// days is how many distinct days the breakdown returned, and only the
	// commit connection is asked for it.
	days int
	// dated is how many of those commits reached a dated row.
	//
	// contributions.totalCount counts commits and the nodes count days:
	// measured on all 39 repositories of this account, the node counts sum
	// exactly to totalCount, and on 2026-12-14 the pages of every year from
	// 2022 to 2026 added up to it too. So total minus dated is what a page
	// that failed, or the hundred repositories GitHub lists of a window at
	// most, left undated, and 0 otherwise.
	dated int
}

func (rs contributionRepos) totals() []repoTotal {
	out := make([]repoTotal, 0, len(rs))
	for _, r := range rs {
		out = append(out, repoTotal{name: r.Repository.NameWithOwner, total: r.Contributions.TotalCount})
	}
	return out
}

func (rs commitContributionRepos) totals() []repoTotal {
	out := make([]repoTotal, 0, len(rs))
	for _, r := range rs {
		dated := 0
		for _, n := range r.Contributions.Nodes {
			dated += n.CommitCount
		}
		out = append(out, repoTotal{
			name:  r.Repository.NameWithOwner,
			total: r.Contributions.TotalCount,
			days:  len(r.Contributions.Nodes),
			dated: dated,
		})
	}
	return out
}

// sponsorParty is the account on the other side of a sponsorship. It is an
// interface in the schema, so the login arrives through an inline fragment and
// is null when the sponsor chose to stay private.
type sponsorParty struct {
	Login      string `json:"login"`
	DatabaseID int64  `json:"databaseId"`
}

// sponsorship is one movement of money, in either direction. The two
// connections differ only in the name of the field naming the other party.
type sponsorship struct {
	// ID is the sponsorship's node id, which tells two sponsorships of one
	// second apart once the party is no part of the row's identity.
	ID               string    `json:"id"`
	CreatedAt        time.Time `json:"createdAt"`
	IsActive         bool      `json:"isActive"`
	IsOneTimePayment bool      `json:"isOneTimePayment"`
	PrivacyLevel     string    `json:"privacyLevel"`
	Tier             *struct {
		Name                string `json:"name"`
		MonthlyPriceInCents int    `json:"monthlyPriceInCents"`
	} `json:"tier"`
	Sponsorable   *sponsorParty `json:"sponsorable"`
	SponsorEntity *sponsorParty `json:"sponsorEntity"`
}

// other names the account that is not ours, whichever direction this is,
// and its id.
func (s sponsorship) other() (login string, id int64) {
	for _, party := range []*sponsorParty{s.Sponsorable, s.SponsorEntity} {
		if party != nil && party.Login != "" {
			return party.Login, party.DatabaseID
		}
	}
	// A PRIVATE sponsorship hides the party entirely, and the field is
	// written on every row, as the tag was.
	return privateParty, 0
}

type sponsorships struct {
	Nodes []sponsorship `json:"nodes"`
}

// starList is one of the lists the account files its stars into.
//
// The slug is the identity: it is what the list's page is addressed by, and
// the display name is free text. Whether GitHub keeps the slug when a list is
// renamed is not verified (a rename is a mutation, and every list measured
// still carries the slug of its name), so a renamed list may become a new
// series. A list has two dates and neither is the date of the row: createdAt
// is when it was made and lastAddedAt when a star last went into it, and both
// travel as ages so the row can be a daily snapshot beside the tiers and the
// pins.
type starList struct {
	Name        string    `json:"name"`
	Slug        string    `json:"slug"`
	IsPrivate   bool      `json:"isPrivate"`
	CreatedAt   time.Time `json:"createdAt"`
	LastAddedAt time.Time `json:"lastAddedAt"`
	Items       count     `json:"items"`
}

// accountUser is the profile as the account's calendar query returns it.
//
// It is a named type rather than an anonymous one so that each builder below
// can take the whole answer and render the part of it that is its own.
type accountUser struct {
	Login               string    `json:"login"`
	CreatedAt           time.Time `json:"createdAt"`
	Followers           count     `json:"followers"`
	Following           count     `json:"following"`
	StarredRepositories count     `json:"starredRepositories"`
	Watching            count     `json:"watching"`
	Gists               count     `json:"gists"`
	Repositories        count     `json:"repositories"`
	ProjectsV2          count     `json:"projectsV2"`
	Packages            count     `json:"packages"`
	Sponsoring          count     `json:"sponsoring"`
	Sponsors            count     `json:"sponsors"`

	// Pronouns is the profile's pronouns line, "he/him", or null when the
	// profile shows none (octocat, checked on 2026-09-12).
	Pronouns                 string `json:"pronouns"`
	IsHireable               bool   `json:"isHireable"`
	IsDeveloperProgramMember bool   `json:"isDeveloperProgramMember"`
	IsCampusExpert           bool   `json:"isCampusExpert"`
	IsGitHubStar             bool   `json:"isGitHubStar"`
	IsBountyHunter           bool   `json:"isBountyHunter"`
	IsEmployee               bool   `json:"isEmployee"`
	Status                   *struct {
		Message   string    `json:"message"`
		CreatedAt time.Time `json:"createdAt"`
		Limited   bool      `json:"indicatesLimitedAvailability"`
	} `json:"status"`
	PinnedItems struct {
		Nodes []struct {
			TypeName      string    `json:"__typename"`
			NameWithOwner string    `json:"nameWithOwner"`
			Name          string    `json:"name"`
			Stars         int       `json:"stargazerCount"`
			PushedAt      time.Time `json:"pushedAt"`
		} `json:"nodes"`
	} `json:"pinnedItems"`

	HasSponsorsListing bool `json:"hasSponsorsListing"`
	MonthlyIncome      int  `json:"monthlyEstimatedSponsorsIncomeInCents"`
	NextPayout         int  `json:"estimatedNextSponsorsPayoutInCents"`
	SponsorSpend       int  `json:"totalSponsorshipAmountAsSponsorInCents"`
	LifetimeReceived   struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			AmountInCents int `json:"amountInCents"`
		} `json:"nodes"`
	} `json:"lifetimeReceivedSponsorshipValues"`
	SponsorsListing          *sponsorsListing `json:"sponsorsListing"`
	SponsorshipsAsSponsor    sponsorships     `json:"sponsorshipsAsSponsor"`
	SponsorshipsAsMaintainer sponsorships     `json:"sponsorshipsAsMaintainer"`
	Lists                    struct {
		TotalCount int        `json:"totalCount"`
		Nodes      []starList `json:"nodes"`
	} `json:"lists"`
	Contributions contributionsCollection `json:"contributionsCollection"`
	// CommitDays and Created are the trailing year asked by its bounds (see
	// accountQuery), each under its own alias.
	CommitDays struct {
		ByRepository commitContributionRepos `json:"commitContributionsByRepository"`
	} `json:"commitDays"`
	Created struct {
		RepositoryContributions createdRepos `json:"repositoryContributions"`
	} `json:"created"`
	SponsorsActivities sponsorsActivities `json:"sponsorsActivities"`
}

// sponsorsListing is the sponsors page an account publishes. It is null until
// somebody opens one, which is not the same fact as a listing nobody sponsors.
type sponsorsListing struct {
	Name           string    `json:"name"`
	IsPublic       bool      `json:"isPublic"`
	CreatedAt      time.Time `json:"createdAt"`
	NextPayoutDate string    `json:"nextPayoutDate"`
	ActiveGoal     *struct {
		Kind            string `json:"kind"`
		Title           string `json:"title"`
		TargetValue     int    `json:"targetValue"`
		PercentComplete int    `json:"percentComplete"`
	} `json:"activeGoal"`
	Tiers struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			Name      string    `json:"name"`
			Price     int       `json:"monthlyPriceInCents"`
			IsOneTime bool      `json:"isOneTime"`
			CreatedAt time.Time `json:"createdAt"`
			AdminInfo *struct {
				IsRetired bool `json:"isRetired"`
			} `json:"adminInfo"`
		} `json:"nodes"`
	} `json:"tiers"`
}

// contributionsCollection is the last twelve months as GraphQL totals them:
// what was done, how many repositories it was done in, and the calendar behind
// both.
type contributionsCollection struct {
	Commits      int `json:"totalCommitContributions"`
	Issues       int `json:"totalIssueContributions"`
	PullRequests int `json:"totalPullRequestContributions"`
	Reviews      int `json:"totalPullRequestReviewContributions"`
	Repositories int `json:"totalRepositoryContributions"`
	Restricted   int `json:"restrictedContributionsCount"`
	Calendar     struct {
		Total int `json:"totalContributions"`
		Weeks []struct {
			Days []calendarSquare `json:"contributionDays"`
		} `json:"weeks"`
	} `json:"contributionCalendar"`
	ReposWithCommits int `json:"totalRepositoriesWithContributedCommits"`
	ReposWithIssues  int `json:"totalRepositoriesWithContributedIssues"`
	ReposWithPulls   int `json:"totalRepositoriesWithContributedPullRequests"`
	ReposWithReviews int `json:"totalRepositoriesWithContributedPullRequestReviews"`

	IssuesByRepository  contributionRepos `json:"issueContributionsByRepository"`
	PullsByRepository   contributionRepos `json:"pullRequestContributionsByRepository"`
	ReviewsByRepository contributionRepos `json:"pullRequestReviewContributionsByRepository"`
}

// createdRepos is the repositories an account created in a window, as the
// account query and the history query both ask for them.
type createdRepos struct {
	TotalCount int           `json:"totalCount"`
	PageInfo   pageInfo      `json:"pageInfo"`
	Nodes      []createdNode `json:"nodes"`
}

// createdNode is one repository created, when it was.
type createdNode struct {
	OccurredAt time.Time `json:"occurredAt"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
		IsFork        bool   `json:"isFork"`
		IsPrivate     bool   `json:"isPrivate"`
	} `json:"repository"`
}

func (a Account) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	from, to := trailingYear(now)
	var res struct {
		User accountUser `json:"user"`
	}
	vars := map[string]any{"login": a.Login, "from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)}
	if err := accountQuery.ask(ctx, c, vars, &res); err != nil {
		return nil, err
	}
	u := &res.User
	base := map[string]string{"user": u.Login}
	shade, shadeErr := shadesOf(ctx, c, a.Login, calendarYears(u))
	days, unshaded := contributionDayPoints(u, shade, base)
	commits, beyond, commitsErr := commitDaysOf(ctx, c, a.Login, commitWindow{from, to, "trailing year"},
		u.CommitDays.ByRepository, a.Warn)
	created, createdErr := moreCreated(ctx, c, a.Login, from, to, u.Created.RepositoryContributions)
	activities, activitiesCut, activitiesErr := moreSponsorsActivities(ctx, c, a.Login, a.Walk, u.SponsorsActivities)

	points := []sink.Point{
		accountPoint(u, a.profile(ctx, c, u), packageCount(ctx, c, u), base, now),
		contributionsTotalPoint(u, base, now),
	}
	points = append(points, days...)
	points = append(points, contributionRepoPoints(u, commits, base, now)...)
	points = append(points, commitDayPoints(slices.Concat(commits, beyond), u.Login)...)
	points = append(points, repoCreatedPoints(created, base)...)
	points = append(points, pinnedItemPoints(u, base, now)...)
	points = append(points, profileFlagPoints(u, base, now)...)
	points = append(points, sponsorshipPoints(u, base)...)
	// Two activities of one second are one row that counts them, so a log
	// that stops with more to read leaves its oldest second out: the rest of
	// it may be on the page not read, and a fold of part of it would
	// overwrite the whole row a backfill wrote with a smaller count.
	acts := sponsorsActivityPoints(u.Login, activities, base)
	if activitiesCut {
		acts = withoutEdge(acts, "gh_sponsors_activity")
	}
	points = append(points, acts...)
	points = append(points, sponsorsListingPoints(u, base, now)...)
	points = append(points, starListPoints(u, base, now)...)
	// Every point goes out with the failure, the days without a shade with
	// their count: the runner writes what a failed family returned and the
	// next pass, an hour later, asks again. Until then InfluxDB and the SQL
	// stores keep the level they had, and Elasticsearch, which replaces the
	// whole document, has none. The same holds for a page of commit days, of
	// creations or of the sponsors log that failed: every row is dated, so
	// the next pass writes what this one left out.
	var unshadedErr error
	if len(unshaded) > 0 {
		unshadedErr = fmt.Errorf("contribution calendar: no shade answered for %d days, %s to %s",
			len(unshaded), unshaded[0], unshaded[len(unshaded)-1])
	}
	return points, errors.Join(shadeErr, unshadedErr, commitsErr, createdErr, activitiesErr)
}

// starListPoints is the lists the account files its stars into, one row per
// list with how many stars it holds.
//
// gh_star_given records every star the account gave and gh_account.starred
// counts them; neither says how the account organizes them, which is what a
// list is. It rides in the query that was already being paid for: measured on
// 2026-09-11, eleven lists with their item counts added nothing to a cost of
// one.
//
// A daily snapshot, like the tiers beside it, and for the same reason: a list
// carries a creation date and the date a star last went into it, and dating
// the row at either would put a list made in 2024 outside every dashboard
// range, where it would read as no lists at all. Both dates survive as ages.
func starListPoints(u *accountUser, base map[string]string, now time.Time) []sink.Point {
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point
	for _, l := range u.Lists.Nodes {
		if l.Slug == "" {
			continue
		}
		fields := withURL(map[string]any{
			"lists": 1, "items": l.Items.TotalCount, "private": l.IsPrivate,
			"name": l.Name,
		}, githubPage("stars", u.Login, "lists", l.Slug))
		if !l.CreatedAt.IsZero() {
			fields["age_days"] = int(now.Sub(l.CreatedAt).Hours() / 24)
		}
		if !l.LastAddedAt.IsZero() {
			fields["days_since_add"] = int(now.Sub(l.LastAddedAt).Hours() / 24)
		}
		points = append(points, sink.Point{
			Measurement: "gh_star_list",
			Tags:        merge(base, map[string]string{"list": l.Slug}),
			Fields:      fields,
			Time:        day,
		})
	}
	return points
}

// profileREST is the profile as REST serves it: the follow count, and the
// numbers GitHub gives only the account itself.
//
// GraphQL's User.following is a connection of User, so it counts people and
// silently drops the organizations the account follows. Measured in the same
// minute with the same token: GraphQL says 4, GET /users/{login} says 9, and
// GET /user/following lists those 9 as 4 users and 5 organizations. The
// profile's own number is the REST one.
//
// The private numbers are pointers, so a field the token's scopes do not
// serve is left out of the row rather than written as 0.
type profileREST struct {
	Login             string `json:"login"`
	Following         int    `json:"following"`
	PrivateRepos      *int   `json:"total_private_repos"`
	OwnedPrivateRepos *int   `json:"owned_private_repos"`
	PrivateGists      *int   `json:"private_gists"`
	DiskUsage         *int   `json:"disk_usage"`
	Collaborators     *int   `json:"collaborators"`
	TwoFactor         *bool  `json:"two_factor_authentication"`
	Plan              *struct {
		Name string `json:"name"`
	} `json:"plan"`
}

// profile is the account's REST profile, one request a pass.
//
// GET /user is asked first: it is the token's own account, and when that is
// the configured login it carries everything GET /users/{login} does and the
// private numbers beside it (2026-12-14: 19 private repositories, one private
// gist, 3,741,012 KB of disk). A token of another account, or one GET /user
// refuses, is asked GET /users/{login} as before, which carries no private
// field, so a second request is spent only when targets.user is not the
// token's account.
//
// Any failure of both keeps the connection's count rather than returning an
// error. The GraphQL answer is already in hand, and the runner drops every
// point of a family whose collector fails: a flaky profile request would
// otherwise cost the sweep the contribution calendar, which is the one thing
// here that exists nowhere else. When the fallback happens, following equals
// following_users, which is the tell that the profile was not reached.
func (a Account) profile(ctx context.Context, c *ghapi.Client, u *accountUser) profileREST {
	var own profileREST
	if _, _, err := c.GetJSON(ctx, "/user", &own, ""); err == nil && strings.EqualFold(own.Login, a.Login) {
		return own
	}
	var public struct {
		Following int `json:"following"`
	}
	if _, _, err := c.GetJSON(ctx, "/users/"+url.PathEscape(a.Login), &public, ""); err != nil {
		return profileREST{Following: u.Following.TotalCount}
	}
	return profileREST{Following: public.Following}
}

// privateFields is the numbers only the account's own token is served, each
// left out when GitHub did not serve it. Never a personal string: no email,
// no name, nothing a dashboard shared with others should not show.
func privateFields(p profileREST, fields map[string]any) {
	// One statement a field, each under its own condition, so the dashboard
	// test that lists the columns written under a condition can see them.
	if p.PrivateRepos != nil {
		fields["private_repos"] = *p.PrivateRepos
	}
	if p.OwnedPrivateRepos != nil {
		fields["owned_private_repos"] = *p.OwnedPrivateRepos
	}
	if p.PrivateGists != nil {
		fields["private_gists"] = *p.PrivateGists
	}
	if p.DiskUsage != nil {
		fields["disk_usage_kb"] = *p.DiskUsage
	}
	if p.Collaborators != nil {
		fields["collaborators"] = *p.Collaborators
	}
	// 1 or 0 rather than a boolean: the Private side panel reads it as the
	// newest document's value in Elasticsearch, whose top_metrics hands a
	// boolean back as text that Grafana's plugin cannot convert, which
	// fails the whole panel (see newestDoc in internal/dashboards).
	if p.TwoFactor != nil {
		fields["two_factor"] = 0
		if *p.TwoFactor {
			fields["two_factor"] = 1
		}
	}
	if p.Plan != nil {
		setNonEmpty(fields, "plan", p.Plan.Name)
	}
}

// packageCount is how many packages the account has, counted the way the
// profile family lists them, because GraphQL's User.packages does not see the
// container registry: measured on this account, the connection answers 0
// while REST lists four containers, and the 0 was published as
// gh_account.packages beside four gh_package rows. Six requests an hour, and
// GitHub answers an unchanged list with a free 304.
//
// A failure keeps GraphQL's count, for the reason profile gives: the
// calendar is already in hand and a flaky listing must not cost the sweep
// the one thing that exists nowhere else. The larger of the two wins, so a
// registry that GraphQL can count is never under-counted by a listing that
// stopped halfway.
func packageCount(ctx context.Context, c *ghapi.Client, u *accountUser) int {
	total := 0
	for _, kind := range packageKinds {
		for page := 1; page <= 10; page++ {
			var pkgs []struct {
				Name string `json:"name"`
			}
			path := "/user/packages?package_type=" + kind + "&per_page=100&page=" + strconv.Itoa(page)
			if _, _, err := c.GetJSON(ctx, path, &pkgs, ""); err != nil {
				if isSkippable(err) || isPaginationLimit(err) {
					break
				}
				return max(total, u.Packages.TotalCount)
			}
			total += len(pkgs)
			if len(pkgs) < 100 {
				break
			}
		}
	}
	return max(total, u.Packages.TotalCount)
}

// accountPoint is the headline row: what the profile page shows about itself,
// and the private numbers when the token is the account's own.
//
// The pronouns ride on it as a field, absent when the profile shows none. A
// field and never a tag: it is free text the owner can edit, and as a tag
// every edit would fork the account's one series.
func accountPoint(u *accountUser, profile profileREST, packages int, base map[string]string, now time.Time) sink.Point {
	fields := withURL(map[string]any{
		"followers": u.Followers.TotalCount, "following": profile.Following,
		"starred": u.StarredRepositories.TotalCount, "watching": u.Watching.TotalCount,
		"following_users": u.Following.TotalCount,
		"gists":           u.Gists.TotalCount, "public_repos": u.Repositories.TotalCount,
		"projects": u.ProjectsV2.TotalCount, "packages": packages,
		"sponsoring": u.Sponsoring.TotalCount, "sponsors": u.Sponsors.TotalCount,
		"account_age_days": int(now.Sub(u.CreatedAt).Hours() / 24),
	}, githubPage(u.Login))
	setNonEmpty(fields, "pronouns", strings.TrimSpace(u.Pronouns))
	privateFields(profile, fields)
	return sink.Point{
		Measurement: "gh_account",
		Tags:        base,
		Fields:      fields,
		Time:        now,
	}
}

// contributionsTotalPoint is the year's work in one row.
func contributionsTotalPoint(u *accountUser, base map[string]string, now time.Time) sink.Point {
	return sink.Point{
		Measurement: "gh_contributions_total",
		Tags:        base,
		Fields: withURL(map[string]any{
			"commits": u.Contributions.Commits, "issues": u.Contributions.Issues,
			"pull_requests": u.Contributions.PullRequests, "reviews": u.Contributions.Reviews,
			"repositories": u.Contributions.Repositories, "restricted": u.Contributions.Restricted,
			"calendar_total": u.Contributions.Calendar.Total,
			// The breadth of the work, not its volume: fifty repositories with
			// a pull request against thirty eight with a commit is a different
			// story from either number alone.
			"repos_with_commits": u.Contributions.ReposWithCommits,
			"repos_with_issues":  u.Contributions.ReposWithIssues,
			"repos_with_pulls":   u.Contributions.ReposWithPulls,
			"repos_with_reviews": u.Contributions.ReposWithReviews,
		}, githubPage(u.Login)),
		Time: now,
	}
}

// dayLayout is how GitHub writes a contribution day: a date with no time of
// day at all, which is also its whole length in calendarDay.
const dayLayout = "2006-01-02"

// contributionDayPoints is the calendar, one point per day at that day's date.
//
// This is the only place the green-squares history exists, and it is why the
// collector is worth running: rewriting the last year on every sweep is
// idempotent and repairs any gap.
//
// The count is the trailing year's and the level is shade's, the day's own
// calendar year's, which is what History writes for the same day: with the
// trailing year's level beside it, a day the two ranges shaded differently
// changed level at every pass of either. A day shade does not hold is written
// with its count alone and its date returned in unshaded, since a count is
// never worth withholding for want of a shade.
func contributionDayPoints(u *accountUser, shade, base map[string]string) (points []sink.Point, unshaded []string) {
	for _, w := range u.Contributions.Calendar.Weeks {
		for _, d := range w.Days {
			day, err := time.Parse(dayLayout, d.Date)
			if err != nil {
				continue
			}
			fields := map[string]any{"contributions": d.Count}
			if level, ok := shade[d.Date]; ok {
				fields = calendarSquare{Date: d.Date, Count: d.Count, Level: level}.fields()
			} else {
				unshaded = append(unshaded, d.Date)
			}
			points = append(points, sink.Point{
				Measurement: "gh_contribution_day",
				Tags:        base,
				Fields:      withURL(fields, githubPage(u.Login)),
				Time:        day,
			})
		}
	}
	return points, unshaded
}

// contributionRepoPoints is work in other people's repositories: the part a
// sweep over one's own repos can never see.
//
// Four kinds, one row per repository per kind, so a repository where the only
// contribution was an issue is no longer invisible. They arrive in the query
// that was already being paid for.
//
// The commit totals are the trailing year's to the second, the window the
// commit days are read from (see accountQuery), so commits_dated is compared
// with a total of the same days; the other three kinds are the default
// collection's, which ends on the viewer's local date.
func contributionRepoPoints(u *accountUser, commits commitContributionRepos, base map[string]string, now time.Time) []sink.Point {
	var points []sink.Point
	for kind, byRepo := range map[string][]repoTotal{
		"commits": commits.totals(),
		"issues":  u.Contributions.IssuesByRepository.totals(),
		"pulls":   u.Contributions.PullsByRepository.totals(),
		"reviews": u.Contributions.ReviewsByRepository.totals(),
	} {
		for _, r := range byRepo {
			fields := withURL(map[string]any{"contributions": r.total},
				githubPage(r.name))
			if kind == "commits" {
				// The field this measurement has always carried. Kept so a
				// dashboard and a year of history do not have to be rewritten.
				fields["commits"] = r.total
				fields["days"] = r.days
				fields["commits_dated"] = r.dated
			}
			points = append(points, sink.Point{
				Measurement: "gh_contribution_repo",
				Tags: merge(base, fullNameTags(r.name),
					map[string]string{"kind": kind}),
				Fields: fields,
				Time:   now,
			})
		}
	}
	return points
}

// commitDayPoints is the green calendar split per repository per day.
//
// gh_contribution_day says how much green there was on a day; this says which
// repository it came from, and it is the only surface that sees the private
// and third-party repositories a per-repository sweep never touches. Measured
// on this account: 8 of the 39 are private and 6 belong to somebody else, and
// the daily counts sum exactly to totalCommitContributions.
//
// The date is taken from the string rather than from a parsed time on purpose.
// occurredAt is a local midnight rendered in UTC, not UTC midnight: measured
// today, all 534 rows land on T07:00:00Z (479) or T08:00:00Z (55), which is
// midnight in a zone seven and eight hours behind UTC. While GitHub renders
// that as Z the two readings agree, because the day part of a Z timestamp is
// its UTC day. They part company the moment GitHub renders the offset instead:
// 2026-09-08T00:00:00+09:00 is the 8th, and truncating the instant it parses
// to gives the 7th. Reading the day part is right in both renderings, so it is
// what this does.
func commitDayPoints(repos commitContributionRepos, login string) []sink.Point {
	var points []sink.Point
	for _, r := range repos {
		name := r.Repository.NameWithOwner
		if name == "" {
			continue
		}
		// One map for every day of a repository: the tag set is the identity
		// of the series and does not vary within it.
		tags := merge(fullNameTags(name), map[string]string{
			"user": login,
			"own":  boolTag(isOwn(name, login)),
		})
		for _, d := range r.Contributions.Nodes {
			day, err := calendarDay(d.OccurredAt)
			if err != nil {
				continue
			}
			// Whether the repository is private is a field: a repository
			// made public after the day wrote every day it held again
			// under the other tag value, both kept at one instant, until
			// 2.12.0 (2.12.0/gh_contribution_day_repo/private).
			points = append(points, sink.Point{
				Measurement: "gh_contribution_day_repo",
				Tags:        tags,
				Fields: withURL(map[string]any{
					"commits": d.CommitCount, "repo_private": r.Repository.IsPrivate,
				}, githubPage(name)),
				Time: day,
			})
		}
	}
	return points
}

// calendarDay reads the date out of a GraphQL timestamp without parsing the
// time of day, which for occurredAt is not the day boundary it looks like.
func calendarDay(ts string) (time.Time, error) {
	if len(ts) > len(dayLayout) {
		ts = ts[:len(dayLayout)]
	}
	return time.Parse(dayLayout, ts)
}

// repoCreatedPoints is repositories created, dated when they were created.
//
// Forks and private repositories included, which is the point: those are
// exactly the ones a sweep with include_forks off never discovers. The
// account writes the trailing year's and History every year's, from the same
// connection of their own windows, so one creation is one row whichever wrote
// it.
func repoCreatedPoints(created createdRepos, base map[string]string) []sink.Point {
	var points []sink.Point
	for _, r := range created.Nodes {
		if r.Repository.NameWithOwner == "" || r.OccurredAt.IsZero() {
			continue
		}
		points = append(points, sink.Point{
			Measurement: "gh_repo_created",
			Tags: merge(base, fullNameTags(r.Repository.NameWithOwner),
				map[string]string{"fork": strconv.FormatBool(r.Repository.IsFork)}),
			Fields: withURL(map[string]any{
				"created": 1, "private": r.Repository.IsPrivate,
			}, githubPage(r.Repository.NameWithOwner)),
			Time: r.OccurredAt,
		})
	}
	return points
}

// pinnedItemPoints is the six things the profile puts first.
//
// A pin has no date of its own, so this is current state stamped now, like the
// account row it sits beside. The order is the identity of the arrangement,
// but a repository that moves from slot two to slot three is the same pin, so
// the position travels as a field and the repository is the series.
func pinnedItemPoints(u *accountUser, base map[string]string, now time.Time) []sink.Point {
	var points []sink.Point
	for i, item := range u.PinnedItems.Nodes {
		name, kind := item.NameWithOwner, "repository"
		link := githubPage(name)
		// A gist is named by its hash alone and lives on another host, so the
		// owner has to come from the profile being read. It is the only owner
		// a pinned gist can have, since GitHub pins only one's own, and taking
		// it from there is what lets a pin carry the same three tags as every
		// other row instead of a shape of its own.
		//
		// The full_name that composes is an identity, not an address: a gist
		// is at gist.github.com and never at github.com/<login>/<hash>. That
		// is the `url` field's job, and it is built below from the host the
		// gist actually lives on. Before this, the absence of a slash in
		// `repo` was how a reader told the two apart; the `kind` field is how
		// now, and it says so on every row rather than by the shape of
		// another tag.
		where := fullNameTags(name)
		if item.TypeName == "Gist" {
			name, kind = item.Name, "gist"
			link = pageURL("https://gist.github.com", u.Login, name)
			where = repoTags(u.Login, name)
		}
		if name == "" {
			continue
		}
		fields := withURL(map[string]any{
			"pinned": 1, "position": i + 1, "kind": kind,
		}, link)
		if kind == "repository" {
			fields["stars"] = item.Stars
			if !item.PushedAt.IsZero() {
				fields["days_since_push"] = int(now.Sub(item.PushedAt).Hours() / 24)
			}
		}
		points = append(points, sink.Point{
			Measurement: "gh_pinned_item",
			Tags:        merge(base, where),
			Fields:      fields,
			Time:        now,
		})
	}
	return points
}

// profileFlagPoints is the badges the profile advertises.
//
// Seven booleans that change once in years, but the day one of them changes
// is worth being able to point at. The seventh, sponsors_listing, is whether
// the account has a Sponsors profile at all: gh_sponsors_listing.has_listing
// carries the same answer beside the money, and it is a flag here as well so
// that the closed list of what the profile advertises is in one place. The
// availability status is the eighth flag rather than a measurement of its
// own: one row, the same shape, with the message it displays.
func profileFlagPoints(u *accountUser, base map[string]string, now time.Time) []sink.Point {
	var points []sink.Point
	for flag, on := range map[string]bool{
		"hireable":          u.IsHireable,
		"developer_program": u.IsDeveloperProgramMember,
		"campus_expert":     u.IsCampusExpert,
		"github_star":       u.IsGitHubStar,
		"bounty_hunter":     u.IsBountyHunter,
		"employee":          u.IsEmployee,
		"sponsors_listing":  u.HasSponsorsListing,
	} {
		points = append(points, sink.Point{
			Measurement: "gh_profile_flag",
			Tags:        merge(base, map[string]string{"flag": flag}),
			Fields:      withURL(map[string]any{"enabled": on}, githubPage(u.Login)),
			Time:        now,
		})
	}
	st := u.Status
	if st == nil {
		return points
	}
	fields := withURL(map[string]any{
		"enabled": st.Limited, "message": st.Message,
	}, githubPage(u.Login))
	if !st.CreatedAt.IsZero() {
		fields["age_days"] = int(now.Sub(st.CreatedAt).Hours() / 24)
	}
	return append(points, sink.Point{
		Measurement: "gh_profile_flag",
		Tags:        merge(base, map[string]string{"flag": "limited_availability"}),
		Fields:      fields,
		Time:        now,
	})
}

// sponsorshipPoints is every sponsorship, stamped when it was made.
//
// This is the only dated record of the money: gh_account.sponsoring and
// gh_account.sponsors hold counts as of now and say neither when nor to whom.
// activeOnly is off on purpose, and that is what recovers a lapsed one:
// measured on this account, the maintainer side is empty by default and
// returns the 2021-08-31 sponsorship once the filter is off.
func sponsorshipPoints(u *accountUser, base map[string]string) []sink.Point {
	var points []sink.Point
	for direction, conn := range map[string]sponsorships{
		"sponsor":    u.SponsorshipsAsSponsor,
		"maintainer": u.SponsorshipsAsMaintainer,
	} {
		for _, sp := range conn.Nodes {
			if sp.CreatedAt.IsZero() {
				continue
			}
			other, otherID := sp.other()
			// The other party is the field party and no tag: a rename and
			// a change of privacy each wrote the sponsorship again beside
			// itself as a tag. Two sponsorships of one second, which a bulk
			// sponsorship makes, are then one row that counts them, adds up
			// their amounts and names every party (sink.Settle), told apart
			// by the sponsorship's id.
			fields := map[string]any{
				"sponsorship": 1, "active": sp.IsActive,
				"one_time": sp.IsOneTimePayment, "privacy": sp.PrivacyLevel,
				"party": other,
			}
			withID(fields, "party_id", otherID)
			if other != privateParty {
				setNonEmpty(fields, "url", githubPage(other))
			}
			if sp.Tier != nil {
				fields["tier"] = sp.Tier.Name
				fields["amount_cents"] = sp.Tier.MonthlyPriceInCents
			}
			points = append(points, sink.Point{
				Measurement: "gh_sponsorship",
				Tags:        merge(base, map[string]string{"direction": direction}),
				Fields:      fields,
				Time:        sp.CreatedAt,
				Member:      sp.ID,
			})
		}
	}
	return points
}

// sponsorsListingPoints is the listing and the tiers it offers.
//
// lifetime_received_cents exists nowhere else: sponsors is 0 and the monthly
// estimate is 0 the moment the last sponsorship lapses, and the money that did
// arrive stops being visible in any other field.
func sponsorsListingPoints(u *accountUser, base map[string]string, now time.Time) []sink.Point {
	var lifetime int
	for _, v := range u.LifetimeReceived.Nodes {
		lifetime += v.AmountInCents
	}
	listing := map[string]any{
		"has_listing":             u.HasSponsorsListing,
		"monthly_income_cents":    u.MonthlyIncome,
		"next_payout_cents":       u.NextPayout,
		"sponsor_spend_cents":     u.SponsorSpend,
		"lifetime_received_cents": lifetime,
		"sponsorships_received":   u.LifetimeReceived.TotalCount,
	}
	setNonEmpty(listing, "url", githubPage("sponsors", u.Login))
	l := u.SponsorsListing
	if l != nil {
		listing["listing_name"] = l.Name
		listing["listing_public"] = l.IsPublic
		listing["tiers"] = l.Tiers.TotalCount
		if l.NextPayoutDate != "" {
			listing["next_payout_date"] = l.NextPayoutDate
		}
		if !l.CreatedAt.IsZero() {
			listing["listing_age_days"] = int(now.Sub(l.CreatedAt).Hours() / 24)
		}
		if g := l.ActiveGoal; g != nil {
			listing["goal_kind"] = g.Kind
			listing["goal_title"] = g.Title
			listing["goal_target"] = g.TargetValue
			listing["goal_percent"] = g.PercentComplete
		}
	}
	points := []sink.Point{{
		Measurement: "gh_sponsors_listing", Tags: base, Fields: listing, Time: now,
	}}
	if l == nil {
		return points
	}
	// A tier does have a creation date, but it is standing inventory the way
	// an SSH key is, and these eight have not changed since 2021: stamped when
	// they were made they would fall outside every dashboard range and read as
	// "no tiers". Anchored to the start of the day instead, so two sweeps
	// converge on one row per tier, with the age as a field for anyone who
	// wants the creation date back.
	day := now.UTC().Truncate(24 * time.Hour)
	for _, tier := range l.Tiers.Nodes {
		if tier.Name == "" {
			continue
		}
		fields := withURL(map[string]any{
			"tiers": 1, "price_cents": tier.Price, "one_time": tier.IsOneTime,
		}, githubPage("sponsors", u.Login))
		if !tier.CreatedAt.IsZero() {
			fields["age_days"] = int(now.Sub(tier.CreatedAt).Hours() / 24)
		}
		if tier.AdminInfo != nil {
			fields["retired"] = tier.AdminInfo.IsRetired
		}
		points = append(points, sink.Point{
			Measurement: "gh_sponsors_tier",
			Tags:        merge(base, map[string]string{"tier": tier.Name}),
			Fields:      fields,
			Time:        day,
		})
	}
	return points
}

type count struct {
	TotalCount int `json:"totalCount"`
}

// History backfills the contribution calendar of past years.
//
// `contributionsCollection` defaults to the last twelve months, but it accepts
// an explicit range, and one year costs one point of a five thousand point
// budget. An account created in 2017 is nine queries away from having its
// entire green-squares history stored, which no other endpoint offers at any
// price. The same query carries the per-repository daily breakdown of that
// year at no extra cost, so the backfill fills gh_contribution_day_repo as
// well as gh_contribution_day.
//
// It is meant to run once for the past years. Each day is stamped at its own
// date, so a repeat rewrites the same rows rather than adding to them, but
// there is no reason to pay for those twice. The current year is different:
// it is asked for on every run, whole, and its days are written up to today,
// so a "by year" panel has a bar for this year rather than ending at last
// December. Its row is a snapshot of a year in progress, stamped at the start
// of the UTC day and marked partial; the newest row of the series is the
// value, and the first run of the next UTC year replaces it with the final one
// dated the thirty-first of December.
type History struct {
	Login string
	// From is the first year to fetch. Zero means the account's creation year.
	From int
	// Warn is told what is missing with nothing failing: a year whose
	// commit breakdown met GitHub's hundred repositories.
	Warn func(msg string, args ...any)
}

// historyQuery is a year of contributions, in three parts that answer on
// their own: the totals and the calendar, the commits by repository, which is
// the heavy one, and the repositories created. Asked whole, and in parts when GitHub gives up on the whole
// (see partedQuery).
var historyQuery = partedQuery{
	decls: map[string]string{"login": gqlString, "from": gqlDateTime, "to": gqlDateTime},
	// login rides in every part's answer, so gh_repo_created is tagged with
	// the login GitHub answers, as the account family tags it, and not with
	// targets.user, whose case GitHub does not hold anyone to.
	open:  "  user(login: $login) {\n    login\n    contributionsCollection(from: $from, to: $to) {",
	close: "    }\n  }", shared: []string{"login", "from", "to"},
	parts: []queryPart{
		{selection: `      totalCommitContributions
      totalIssueContributions
      totalPullRequestContributions
      totalPullRequestReviewContributions
      totalRepositoryContributions
      restrictedContributionsCount
      totalRepositoriesWithContributedCommits
      totalRepositoriesWithContributedIssues
      totalRepositoriesWithContributedPullRequests
      totalRepositoriesWithContributedPullRequestReviews
      contributionCalendar {
        totalContributions
        weeks { contributionDays { date contributionCount contributionLevel } }
      }`},
		{selection: `      commitContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner isPrivate }
        contributions(first: 100) {
          totalCount
          pageInfo { hasNextPage endCursor }
          nodes { occurredAt commitCount }
        }
      }`},
		// The repositories created that year: one more part of the same
		// point (each year asked on 2026-12-14 with it cost 1), and the only
		// way back past the account's trailing year, which held 64 of this
		// account's 85.
		{selection: `      repositoryContributions(first: 100) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { occurredAt repository { nameWithOwner isFork isPrivate } }
      }`},
	},
}

// yearContributions is one past year of a contributionsCollection, the shape
// historyQuery asks for: the totals, the calendar, and the per-repository
// commit breakdown that rides along with them.
type yearContributions struct {
	TotalCommit     int `json:"totalCommitContributions"`
	TotalIssue      int `json:"totalIssueContributions"`
	TotalPR         int `json:"totalPullRequestContributions"`
	TotalReview     int `json:"totalPullRequestReviewContributions"`
	TotalRepository int `json:"totalRepositoryContributions"`
	Restricted      int `json:"restrictedContributionsCount"`
	ReposCommits    int `json:"totalRepositoriesWithContributedCommits"`
	ReposIssues     int `json:"totalRepositoriesWithContributedIssues"`
	ReposPulls      int `json:"totalRepositoriesWithContributedPullRequests"`
	ReposReviews    int `json:"totalRepositoriesWithContributedPullRequestReviews"`
	Calendar        struct {
		TotalContributions int `json:"totalContributions"`
		Weeks              []struct {
			Days []calendarSquare `json:"contributionDays"`
		} `json:"weeks"`
	} `json:"contributionCalendar"`
	// The per-repository daily breakdown of a past year, in the same query,
	// for the same one point: measured against the live API, 2023 came back
	// cost 1 with its 32 daily rows summing exactly to
	// totalCommitContributions. A busy repository's days past the first
	// hundred are read by moreCommitDays.
	ByRepository commitContributionRepos `json:"commitContributionsByRepository"`
	Created      createdRepos            `json:"repositoryContributions"`
}

func (h History) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	first := h.From
	if first == 0 {
		// One probe to find out when the account was created, so this does not
		// spend a query per year on years that predate it.
		var who struct {
			User struct {
				CreatedAt time.Time `json:"createdAt"`
			} `json:"user"`
		}
		q := `query($login: String!) { user(login: $login) { createdAt } }`
		if err := c.GraphQL(ctx, q, map[string]any{"login": h.Login}, &who); err != nil {
			return nil, err
		}
		first = who.User.CreatedAt.Year()
	}

	// The year is UTC's, as the bounds are. Taken from the local clock, it was
	// the new year east of UTC in the first hours of the 1st of January, asked
	// with its end before its start and written as a year of 0; and west of
	// UTC on the evening of the 31st it was the old year ending in the new
	// one, whose total, the 1st of January included, was dated after the
	// final row and read as the year's value for good.
	today := now.UTC().Format(dayLayout)
	thisYear := now.UTC().Year()
	var points []sink.Point
	var pageErrs []error
	for year := first; year <= thisYear; year++ {
		// Every year is asked whole, the one in progress too, because the
		// level of a day is a step whose thresholds GitHub sets over the range
		// asked, and the account asks whole years for it (see calendarYear).
		// The days after today come back as 0 and are not written; the
		// totals were the same as asked to the minute (2026-12-08).
		from, to := calendarYear(year)
		partial := year == thisYear
		stamp := to
		if partial {
			stamp = now.UTC().Truncate(24 * time.Hour)
		}
		var res struct {
			User struct {
				Login                   string            `json:"login"`
				ContributionsCollection yearContributions `json:"contributionsCollection"`
			} `json:"user"`
		}
		vars := map[string]any{
			"login": h.Login,
			"from":  from.Format(time.RFC3339), "to": to.Format(time.RFC3339),
		}
		if err := historyQuery.ask(ctx, c, vars, &res); err != nil {
			return points, err
		}
		cc := res.User.ContributionsCollection
		// The pages past each first hundred, of commit days and of
		// creations, of the year's own bounds, which the cursor is an offset
		// into. A page that fails ends the walk with the year's rows read so
		// far and goes on to the next year, since each year's pages are its
		// own; the failure is handed up with every year's rows.
		commits, beyond, commitsErr := commitDaysOf(ctx, c, h.Login, commitWindow{from, to, strconv.Itoa(year)},
			cc.ByRepository, h.Warn)
		created, createdErr := moreCreated(ctx, c, h.Login, from, to, cc.Created)
		points = append(points, commitDayPoints(slices.Concat(commits, beyond), h.Login)...)
		// As with the calendar's days, a creation is written from its own
		// year's answer only, so none is written twice by two years.
		created.Nodes = slices.DeleteFunc(created.Nodes, func(n createdNode) bool {
			return n.OccurredAt.Before(from) || n.OccurredAt.After(to)
		})
		// The login GitHub answered, since the account family writes the
		// same rows under it: a targets.user of another case made every
		// creation of the trailing year two rows. The calendar's rows below
		// keep targets.user, as they did before this measurement was added
		// here; moving them would put every year already stored under a
		// second value.
		who := res.User.Login
		if who == "" {
			who = h.Login
		}
		points = append(points, repoCreatedPoints(created, map[string]string{"user": who})...)
		// GitHub lists only the year's own dates; the prefix holds that
		// rather than trusting it, so no day is written from another year's
		// range.
		prefix := strconv.Itoa(year) + "-"
		for _, w := range cc.Calendar.Weeks {
			for _, d := range w.Days {
				if !strings.HasPrefix(d.Date, prefix) || d.Date > today {
					continue
				}
				day, err := time.Parse(dayLayout, d.Date)
				if err != nil {
					continue
				}
				points = append(points, sink.Point{
					Measurement: "gh_contribution_day",
					Tags:        map[string]string{"user": h.Login},
					Fields:      withURL(d.fields(), githubPage(h.Login)),
					Time:        day,
				})
			}
		}
		// One yearly total, stamped at the end of its own year so it sits with
		// the days it summarizes rather than with today; the year in progress
		// is stamped at the start of today, a snapshot that the next day's
		// run replaces.
		points = append(points, sink.Point{
			Measurement: "gh_contribution_year",
			Tags:        map[string]string{"user": h.Login, "year": strconv.Itoa(year)},
			Fields: map[string]any{
				"contributions": cc.Calendar.TotalContributions,
				"commits":       cc.TotalCommit, "issues": cc.TotalIssue,
				"pull_requests": cc.TotalPR, "reviews": cc.TotalReview,
				"repositories": cc.TotalRepository, "restricted": cc.Restricted,
				"repos_with_commits": cc.ReposCommits, "repos_with_issues": cc.ReposIssues,
				"repos_with_pulls": cc.ReposPulls, "repos_with_reviews": cc.ReposReviews,
				// Whether the year is still being written. A panel comparing
				// years can grey this bar out; a panel reading "this year so
				// far" can filter on it.
				"partial": partial,
			},
			Time: stamp,
		})
		pageErrs = append(pageErrs, commitsErr, createdErr)
	}
	return points, errors.Join(pageErrs...)
}
