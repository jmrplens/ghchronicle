package collect

import (
	"context"
	"strconv"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// discussionsElsewhereQuery is a page of the discussions the account opened,
// in any repository, newest created first.
//
// The list is the account's own and not a search, so it has no cap of a
// thousand and no qualifier to leave out what is collected: Collected.holds
// does that on each node. Measured on 2026-12-09 and again on 2026-12-14
// against the account this was written for: 13 discussions, one page,
// rateLimit.cost 1, answered in about a second; nine of them in its own
// repositories or in kleidos-dev, which the discussions family writes as
// gh_discussion, and four elsewhere that nothing wrote.
//
// Newest created first for the reason an open search is: a page cursor taken
// in an order an item moves in whenever somebody comments can carry an item
// from an unread page onto a read one, and creation moves nothing.
const discussionsElsewhereQuery = `
query($login: String!, $first: Int!, $after: String) {
  user(login: $login) {
    repositoryDiscussions(first: $first, after: $after, orderBy: {field: CREATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url createdAt closed closedAt stateReason
        isAnswered answerChosenAt upvoteCount
        comments { totalCount }
        category { name isAnswerable }
        ` + upstreamSelection + `
      }
    }
  }
}`

// elsewhereDiscussion is a discussion the account opened, as
// discussionsElsewhereQuery reads it.
type elsewhereDiscussion struct {
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	CreatedAt   time.Time  `json:"createdAt"`
	Closed      bool       `json:"closed"`
	ClosedAt    *time.Time `json:"closedAt"`
	StateReason string     `json:"stateReason"`
	// Null, decoded as false, in a category that takes no answer, which is
	// why answerable travels beside it.
	IsAnswered     bool       `json:"isAnswered"`
	AnswerChosenAt *time.Time `json:"answerChosenAt"`
	UpvoteCount    int        `json:"upvoteCount"`
	Comments       count      `json:"comments"`
	Category       struct {
		Name         string `json:"name"`
		IsAnswerable bool   `json:"isAnswerable"`
	} `json:"category"`
	Repository upstreamRepository `json:"repository"`
}

// discussions records the discussions the account opened in repositories the
// configuration does not collect, as gh_external_contribution of kind
// discussion. Up to 2.11.0 no family wrote them: gh_discussion is each
// collected repository's forum, and the account's comments elsewhere are
// gh_discussion_comment, but the thread it opened in a stranger's repository
// was nowhere, four of the account's thirteen on 2026-12-09, one of them on
// github.com/orgs/community.
//
// Every page is read on every pass. An open discussion is rewritten at the
// start of each day it stays open, as an open pull request or issue is, so
// every one of those is read every day whatever its age; and the list is the
// account's own, a hundred a point, where an account opens a few a year.
//
// Every repository a discussion went to is recorded in upstream, as the
// searches record theirs, so the row upstreamPoints writes covers it too.
func (o Outbound) discussions(ctx context.Context, c *ghapi.Client, now time.Time,
	upstream map[string]upstreamRepository,
) ([]sink.Point, error) {
	var points []sink.Point
	vars := map[string]any{"login": o.Login, "first": 100}
	for {
		var res struct {
			User struct {
				Discussions struct {
					PageInfo pageInfo              `json:"pageInfo"`
					Nodes    []elsewhereDiscussion `json:"nodes"`
				} `json:"repositoryDiscussions"`
			} `json:"user"`
		}
		if err := c.GraphQL(ctx, discussionsElsewhereQuery, vars, &res); err != nil {
			if n := smallerPage(err, pageSize(vars)); n > 0 {
				vars["first"] = n
				continue
			}
			return points, err
		}
		page := &res.User.Discussions
		for i := range page.Nodes {
			d := &page.Nodes[i]
			name := d.Repository.NameWithOwner
			if name == "" || o.Collected.holds(o.Login, name) {
				continue
			}
			points = append(points, o.discussionElsewhere(d, now))
			upstream[name] = d.Repository
		}
		if !page.PageInfo.HasNextPage || len(page.Nodes) == 0 {
			return points, nil
		}
		vars["after"] = page.PageInfo.EndCursor
	}
}

// discussionElsewhere is the row of one discussion opened elsewhere.
//
// Its state is one of the two GitHub gives a discussion, open or closed, and
// is dated the way a pull request's or an issue's is: at the start of each
// day it stays open, and when it closed once it has. Everything else can move
// after that date and is a field, so a change rewrites the row rather than
// opening a second identity beside it: an answer is chosen, or unmarked, long
// after the thread opened (al-folio's of 2021 was closed in 2024), a thread
// is moved to another category, and votes and comments keep coming. The
// names are gh_discussion's, so a discussion in a collected repository and
// one elsewhere are read with the same words.
func (o Outbound) discussionElsewhere(d *elsewhereDiscussion, now time.Time) sink.Point {
	stamp, state := now.UTC().Truncate(24*time.Hour), "open"
	if d.Closed && d.ClosedAt != nil {
		stamp, state = *d.ClosedAt, "closed"
	}
	fields := withURL(map[string]any{
		"contributions": 1, "title": d.Title, "comments": d.Comments.TotalCount,
		"seconds_open": int(stamp.Sub(d.CreatedAt).Seconds()),
		"private":      d.Repository.IsPrivate,
		"upvotes":      d.UpvoteCount,
		"has_answer":   d.IsAnswered,
		// Whether the category takes an answer at all: an idea nobody
		// answered is not a question nobody answered.
		"answerable": d.Category.IsAnswerable,
	}, d.URL)
	withRepoID(fields, d.Repository.DatabaseID)
	setNonEmpty(fields, "category", d.Category.Name)
	// RESOLVED, OUTDATED and DUPLICATE are three different ends, and REOPENED
	// is what an open thread that was closed once carries.
	setNonEmpty(fields, "state_reason", d.StateReason)
	if d.AnswerChosenAt != nil {
		fields["seconds_to_answer"] = int(d.AnswerChosenAt.Sub(d.CreatedAt).Seconds())
	}
	return sink.Point{
		Measurement: "gh_external_contribution",
		Tags: merge(fullNameTags(d.Repository.NameWithOwner), map[string]string{
			"user":   o.Login,
			"number": strconv.Itoa(d.Number), "kind": "discussion", "state": state,
		}),
		Fields: fields,
		Time:   stamp,
	}
}
