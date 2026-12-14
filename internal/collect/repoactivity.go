package collect

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// RepoActivity collects the shape of work in a repository: commits per week,
// the hour-of-week distribution, the workflows that exist and the discussions.
//
// Of the `stats` endpoints only these two are called. `stats/code_frequency`
// and `stats/contributors` are not: on 2026-09-07 they answered 202 on every
// ask, and though since then a 202 starts the computation and a later ask
// answers 200 (measured 2026-12-14), Commits already holds what they would
// give, per commit and dated to it rather than to a week.
//
// The contributors list, `GET /repos/{r}/contributors`, is read: GitHub's own
// count of commits on the default branch per account over the repository's
// whole life, its apps included, which gh_commit, bounded by the window it
// reads, cannot give. It answered at once on all 58 repositories asked on
// 2026-12-14.
type RepoActivity struct {
	// Login is the account collected, which marks its own row of each
	// contributors list as own, so a panel of the people other than the
	// account can leave it out without knowing the login.
	Login string
	// Walk pages the contributors list. A sweep reads its first page of a
	// hundred, the most commits first; a backfill reads it whole.
	Walk Walk
	// Refusals keeps the contributors list's 403, GitHub's answer for a
	// history too large to list, for a day: a refusal carries no ETag and
	// is charged in full every time it is asked.
	Refusals *Refusals
}

func (a RepoActivity) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point
	for _, read := range []func(context.Context, *ghapi.Client, Repo, map[string]string, time.Time) ([]sink.Point, error){
		weeklyCommitPoints, punchCardPoints, workflowPoints, a.contributorPoints,
	} {
		pts, err := read(ctx, c, repo, base, now)
		// A paged read that fails part way hands back the pages before the
		// failure; dropped here, a backfill's contributors list lost its
		// first hundred rows to an error on its second page.
		points = append(points, pts...)
		if err != nil {
			if isSkippable(err) {
				continue
			}
			return points, err
		}
	}
	return points, nil
}

// weeklyCommitPoints reads the weekly commits for the last year, split into
// the owner's and everyone's. GitHub returns 52 numbers ending with the
// current week, so each is dated backwards from now and rewrites its own row
// on the next sweep.
func weeklyCommitPoints(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time) ([]sink.Point, error) {
	var part struct {
		All   []int `json:"all"`
		Owner []int `json:"owner"`
	}
	if _, _, err := c.GetJSON(ctx, repoPathPrefix+repo.FullName+"/stats/participation", &part, ""); err != nil {
		return nil, err
	}
	// Anchored to the Sunday that starts GitHub's current week, not to
	// "today minus N days": a sweep on Tuesday and one on Friday have to
	// land on the same row for the same week, or every re-read writes a
	// second copy of the year.
	sunday := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -int(now.UTC().Weekday()))
	n := len(part.All)
	points := make([]sink.Point, 0, n)
	for i := range n {
		week := sunday.AddDate(0, 0, -7*(n-1-i))
		// A fork's "all" is its upstream's history, synced in, and none of it
		// the account's work: measured on 2026-11-17, the forks under
		// targets.repos put six to seven thousand commits a week into
		// "Commits per week" where the account's own were one or two. In a
		// fork the account's commits are the owner's.
		commits := part.All[i]
		if repo.Fork && i < len(part.Owner) {
			commits = part.Owner[i]
		}
		f := map[string]any{"commits": commits}
		if i < len(part.Owner) {
			f["owner_commits"] = part.Owner[i]
		}
		points = append(points, sink.Point{
			Measurement: "gh_commits_week", Tags: base, Fields: f, Time: week,
		})
	}
	return points, nil
}

// punchCardPoints reads the punch card, which is a distribution, not a
// history: 168 buckets of day-of-week and hour. It is stamped now because it
// describes the whole life of the repository as of this moment.
//
// A fork has none: its punch card is its upstream's whole history, which
// GitHub does not split by author, and it put tens of thousands of commits by
// other people into "Commits by hour of day".
func punchCardPoints(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time) ([]sink.Point, error) {
	if repo.Fork {
		return nil, nil
	}
	var punch [][3]int
	if _, _, err := c.GetJSON(ctx, repoPathPrefix+repo.FullName+"/stats/punch_card", &punch, ""); err != nil {
		return nil, err
	}
	days := [...]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	var points []sink.Point
	for _, row := range punch {
		if row[2] == 0 {
			continue // an empty hour is the absence of a fact, not a zero worth storing
		}
		if row[0] < 0 || row[0] > 6 {
			continue
		}
		points = append(points, sink.Point{
			Measurement: "gh_commit_punchcard",
			Tags: merge(base, map[string]string{
				"weekday": days[row[0]], "hour": twoDigits(row[1]),
			}),
			Fields: map[string]any{"commits": row[2]},
			Time:   now,
		})
	}
	return points, nil
}

// workflowPoints reads the workflows that exist, so a run count can be
// attributed to a workflow that is disabled rather than to one that simply
// did not fire.
func workflowPoints(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time) ([]sink.Point, error) {
	var wf struct {
		Workflows []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			// The two dates arrive with a local offset (+01:00, +02:00) and a
			// fractional second rather than in Z like the rest of the API,
			// measured on all eleven workflows of one repository. RFC 3339
			// covers both, which is why this is still a time.Time.
			CreatedAt time.Time `json:"created_at"`
			UpdatedAt time.Time `json:"updated_at"`
			State     string    `json:"state"`
			HTMLURL   string    `json:"html_url"`
		} `json:"workflows"`
	}
	if _, _, err := c.GetJSON(ctx, repoPathPrefix+repo.FullName+"/actions/workflows?per_page=100", &wf, ""); err != nil {
		return nil, err
	}
	points := make([]sink.Point, 0, len(wf.Workflows))
	for _, w := range wf.Workflows {
		fields := map[string]any{"active": w.State == "active", "url": w.HTMLURL}
		// When the definition was written and when it last changed. A run
		// whose duration jumps on the day days_since_change goes back to
		// zero is a workflow that was edited, which had no record here.
		if !w.CreatedAt.IsZero() {
			fields["age_days"] = int(now.Sub(w.CreatedAt).Hours() / 24)
		}
		if !w.UpdatedAt.IsZero() {
			fields["days_since_change"] = int(now.Sub(w.UpdatedAt).Hours() / 24)
		}
		points = append(points, sink.Point{
			Measurement: "gh_workflow",
			Tags: merge(base, map[string]string{
				"workflow": w.Name, "path": w.Path, "state": w.State,
			}),
			Fields: fields,
			Time:   now,
		})
	}
	return points, nil
}

func twoDigits(n int) string { return fmt.Sprintf("%02d", n) }

// contributor is one entry of a repository's contributors list.
type contributor struct {
	ID            int64  `json:"id"`
	Login         string `json:"login"`
	Type          string `json:"type"`
	Contributions int    `json:"contributions"`
	HTMLURL       string `json:"html_url"`
}

// contributorPoints reads the contributors list as a daily snapshot: a
// contributor has no date of its own, and the list is a current state that
// moves with every commit on the default branch, so each day's rows are
// stamped at 00:00 UTC and rewritten through the day.
//
// The row is keyed by the contributor's GitHub id and the login is a field:
// a login can be renamed, and as a tag a rename opened a second row on the
// day it happened. The list leaves out every commit whose author GitHub cannot
// tie to an account (it names those only when asked with anon=1, and then by
// an email, which is not asked).
//
// A fork has none: its default branch is its upstream's history, synced in,
// and its list is the upstream's. A repository with no commits answers 204,
// which decodes to no entry and writes nothing.
func (a RepoActivity) contributorPoints(ctx context.Context, c *ghapi.Client, repo Repo, base map[string]string, now time.Time) ([]sink.Point, error) {
	if repo.Fork {
		return nil, nil
	}
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point
	most := a.Walk.limit(1)
	for page := 1; page <= most; page++ {
		path := fmt.Sprintf("%s%s/contributors?per_page=100", repoPathPrefix, repo.FullName)
		if page > 1 {
			path += "&page=" + strconv.Itoa(page)
		}
		var list []contributor
		if _, _, err := a.Refusals.GetJSON(ctx, c, path, &list, ""); err != nil {
			if page > 1 && (isSkippable(err) || isPaginationLimit(err)) {
				return points, nil
			}
			return points, err
		}
		for _, who := range list {
			if who.ID == 0 || who.Login == "" {
				continue // an anonymous entry, which only anon=1 lists
			}
			fields := map[string]any{
				"contributors": 1, "contributions": who.Contributions, "login": who.Login,
				// GitHub types its apps' accounts Bot. An account run by a
				// script but registered as a person (actions-user,
				// step-security-bot, measured on 2026-12-14) is typed User and
				// is a person here too: nothing in the answer says otherwise.
				"bot": who.Type == "Bot",
				"own": a.Login != "" && strings.EqualFold(who.Login, a.Login),
			}
			points = append(points, sink.Point{
				Measurement: "gh_contributor",
				Tags:        merge(base, map[string]string{"contributor": strconv.FormatInt(who.ID, 10)}),
				Fields:      withURL(fields, who.HTMLURL),
				Time:        day,
			})
		}
		if len(list) < 100 {
			break
		}
	}
	return points, nil
}

// Discussions collects the forum half of a repository.
//
// Discussions are invisible to every issue and pull request endpoint, and an
// answered question is a support cost that never appears in the issue numbers.
// One GraphQL query per repository covers them.
type Discussions struct {
	// First, Comments and Replies are the three page sizes, and together
	// they are what the query costs: GitHub charges for the nodes asked for,
	// not the nodes returned. Measured against the live API on 2026-09-11 on
	// a repository with no discussions at all, as first/comments/replies:
	//
	//	50/20/20  cost 11
	//	50/10/10  cost  6
	//	10/20/20  cost  2
	//	10/10/10  cost  1
	//
	// Zero means fifty, twenty and twenty, which is the backfill's shape and
	// the one the probe uses. A sweep asks for ten threads with the same
	// twenty comments and twenty replies each: the threads are newest-updated
	// first, so the ten most recently touched are the ones whose rows can
	// have moved, but comments and replies arrive oldest first, so a smaller
	// page there is not a fresher one, it is the eleventh comment of a busy
	// thread never being recorded by a sweep.
	First    int
	Comments int
	Replies  int
	Walk     Walk
	// Login is the account being collected, so a comment reached from here
	// carries the same identity as the same comment reached from the account's
	// own walk over everything it wrote anywhere.
	Login string
}

const discussionsQuery = `
query($owner: String!, $name: String!, $first: Int!, $comments: Int!, $replies: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    databaseId
    discussions(first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url createdAt updatedAt isAnswered upvoteCount
        answerChosenAt answerChosenBy { login }
        answer { author { login } }
        closed closedAt stateReason
        author { ` + actorFields + ` }
        category { name isAnswerable }
        reactions { totalCount }
        comments(first: $comments) {
          totalCount
          nodes {
            databaseId createdAt url upvoteCount isAnswer
            author { ` + actorFields + ` }
            replies(first: $replies) {
              totalCount
              nodes { databaseId createdAt url upvoteCount author { ` + actorFields + ` } }
            }
          }
        }
      }
    }
  }
}`

// discussionActor is the login of whoever chose an answer, and of whoever
// wrote it. GitHub declares both nullable, a deleted account answering as
// null, so both are reached through a pointer. The three authors below are
// actors, asked with their id and whether they are an app, as every author a
// row names in a field is (actorFields).
type discussionActor struct {
	Login string `json:"login"`
}

// discussionConnection is a page of a repository's discussions: GraphQL hands
// every connection back this way, the total beside the slice of nodes.
type discussionConnection struct {
	TotalCount int              `json:"totalCount"`
	PageInfo   pageInfo         `json:"pageInfo"`
	Nodes      []discussionNode `json:"nodes"`
}

type discussionNode struct {
	Number         int              `json:"number"`
	Title          string           `json:"title"`
	URL            string           `json:"url"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
	IsAnswered     bool             `json:"isAnswered"`
	UpvoteCount    int              `json:"upvoteCount"`
	AnswerChosenAt *time.Time       `json:"answerChosenAt"`
	AnswerChosenBy *discussionActor `json:"answerChosenBy"`
	Answer         *struct {
		Author *discussionActor `json:"author"`
	} `json:"answer"`
	Closed      bool       `json:"closed"`
	ClosedAt    *time.Time `json:"closedAt"`
	StateReason string     `json:"stateReason"`
	Author      *actor     `json:"author"`
	Category    struct {
		Name         string `json:"name"`
		IsAnswerable bool   `json:"isAnswerable"`
	} `json:"category"`
	Reactions count `json:"reactions"`
	Comments  struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			DatabaseID  int64     `json:"databaseId"`
			CreatedAt   time.Time `json:"createdAt"`
			URL         string    `json:"url"`
			UpvoteCount int       `json:"upvoteCount"`
			IsAnswer    bool      `json:"isAnswer"`
			Author      *actor    `json:"author"`
			Replies     struct {
				TotalCount int `json:"totalCount"`
				Nodes      []struct {
					DatabaseID  int64     `json:"databaseId"`
					CreatedAt   time.Time `json:"createdAt"`
					URL         string    `json:"url"`
					UpvoteCount int       `json:"upvoteCount"`
					Author      *actor    `json:"author"`
				} `json:"nodes"`
			} `json:"replies"`
		} `json:"nodes"`
	} `json:"comments"`
}

// context is the thread's own state, rendered onto every comment in it the
// same way the account-wide walk renders it, so the two converge on one row.
func (d *discussionNode) context() *discussionContext {
	c := &discussionContext{
		Created:     d.CreatedAt,
		Answered:    d.IsAnswered,
		AnsweredAt:  d.AnswerChosenAt,
		Closed:      d.Closed,
		ClosedAt:    d.ClosedAt,
		StateReason: d.StateReason,
		Category:    d.Category.Name,
		Answerable:  d.Category.IsAnswerable,
	}
	if a := d.Answer; a != nil && a.Author != nil {
		c.AnsweredBy = a.Author.Login
	}
	if by := d.AnswerChosenBy; by != nil {
		c.ChosenBy = by.Login
	}
	return c
}

func (d Discussions) Collect(ctx context.Context, c *ghapi.Client, repo Repo, _ time.Time) ([]sink.Point, error) {
	first, comments, replies := d.First, d.Comments, d.Replies
	if first <= 0 {
		first = 50
	}
	if comments <= 0 {
		comments = 20
	}
	if replies <= 0 {
		replies = 20
	}
	var res struct {
		Repository struct {
			// Asked here rather than taken from the listing, so that a
			// comment this walk reads carries the repo_id the account-wide
			// walk writes for the same comment: one row written by two
			// families, and a field only one of them set would come and go
			// with whichever wrote it last.
			DatabaseID  int64                `json:"databaseId"`
			Discussions discussionConnection `json:"discussions"`
		} `json:"repository"`
	}
	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point
	after := ""
	most := d.Walk.limit(1)
	for page := 1; page <= most; page++ {
		vars := map[string]any{
			"owner": repo.Owner, "name": repo.Name,
			"first": first, "comments": comments, "replies": replies,
		}
		if after != "" {
			vars["after"] = after
		}
		res.Repository.Discussions.Nodes = nil
		if err := c.GraphQL(ctx, discussionsQuery, vars, &res); err != nil {
			if n := smallerPage(err, first); n > 0 {
				first = n
				page--
				continue
			}
			// Discussions can be switched off, which is not a failure. A
			// spent budget answers the same call and is.
			if isSkippableGraphQL(err) {
				return points, nil
			}
			return points, err
		}
		nodes := res.Repository.Discussions.Nodes
		if id := res.Repository.DatabaseID; id != 0 {
			repo.ID = id
		}
		points = append(points, discussionPoints(nodes, base, repo, d.Login)...)
		pi := res.Repository.Discussions.PageInfo
		if !pi.HasNextPage || len(nodes) == 0 || d.Walk.past(nodes[len(nodes)-1].UpdatedAt) {
			break
		}
		after = pi.EndCursor
	}
	return points, nil
}

func discussionPoints(nodes []discussionNode, base map[string]string, repo Repo, user string) []sink.Point {
	var points []sink.Point
	for i := range nodes {
		d := &nodes[i]
		replies := 0
		for _, cm := range d.Comments.Nodes {
			replies += cm.Replies.TotalCount
		}
		fields := map[string]any{
			// Comments are the answers to the discussion itself; replies are
			// the answers to those. GitHub's own count on the page is the two
			// added together, and keeping them apart is what says whether a
			// thread was a conversation or a queue of separate answers.
			"comments": d.Comments.TotalCount, "replies": replies,
			"reactions": d.Reactions.TotalCount,
			"upvotes":   d.UpvoteCount, "url": d.URL, "title": d.Title,
		}
		// How long a question waited for its answer is the number that says
		// whether the forum is working.
		if d.AnswerChosenAt != nil {
			fields["seconds_to_answer"] = int(d.AnswerChosenAt.Sub(d.CreatedAt).Seconds())
		}
		// Whether it has its answer is a field and not a tag: the row is
		// dated when the discussion was opened and the answer comes later,
		// so as the tag `answered` a question answered after the first sweep
		// was two rows at the same instant for ever. Under a new name so a
		// database that already holds the tag column keeps accepting writes.
		fields["has_answer"] = d.IsAnswered
		// Closing is a separate act from answering, and a thread closed as
		// OUTDATED or DUPLICATE is not the same fact as one closed RESOLVED.
		fields["closed"] = d.Closed
		// Who opened it is a field: the number names the discussion, and an
		// account renamed would make it a second row as a tag.
		authorFields(fields, "author", d.Author)
		if d.StateReason != "" {
			fields["state_reason"] = d.StateReason
		}
		if d.ClosedAt != nil {
			fields["seconds_to_close"] = int(d.ClosedAt.Sub(d.CreatedAt).Seconds())
		}
		points = append(points, sink.Point{
			Measurement: "gh_discussion",
			Tags: merge(base, map[string]string{
				"category": d.Category.Name,
				// Whether the category even allows an answer. A question with
				// no answer in a category that cannot be answered is not an
				// unanswered question.
				"answerable": boolTag(d.Category.IsAnswerable),
				"number":     strconv.Itoa(d.Number),
			}),
			Fields: fields,
			Time:   d.CreatedAt,
		})

		// Every comment on the thread, and every reply to a comment. Until
		// this existed a discussion was a row with a comment count and the
		// answers themselves were nowhere: not the account's own replies, not
		// anyone else's, and not the reply to a reply, which is where most of
		// the back and forth in a thread happens.
		for _, cm := range d.Comments.Nodes {
			points = append(points, discussionComment(user, repo, d, threadComment{
				ID: cm.DatabaseID, By: cm.Author, URL: cm.URL,
				Upvotes: cm.UpvoteCount, IsAnswer: cm.IsAnswer, When: cm.CreatedAt,
			}))
			for _, rp := range cm.Replies.Nodes {
				points = append(points, discussionComment(user, repo, d, threadComment{
					ID: rp.DatabaseID, ReplyTo: cm.DatabaseID, By: rp.Author,
					URL: rp.URL, Upvotes: rp.UpvoteCount, When: rp.CreatedAt,
				}))
			}
		}
	}
	return points
}

// threadComment is one entry of a discussion thread as GraphQL returns it. A
// comment and a reply to a comment are two anonymous types in two places of
// the same response and are written as one row, so what they have in common is
// named here once: passed as a row of bare arguments, the two int64 identities
// and the two strings were four positions nothing distinguished.
type threadComment struct {
	ID int64
	// ReplyTo is the comment this answers, or zero for a comment left on the
	// thread itself.
	ReplyTo  int64
	By       *actor
	URL      string
	Upvotes  int
	IsAnswer bool
	When     time.Time
}

// discussionComment renders one comment or reply with the identity the
// account-wide walk gives the same thing, so the two converge on one row
// instead of writing two.
func discussionComment(user string, repo Repo, d *discussionNode, c threadComment) sink.Point {
	full := repo.FullName
	fields := map[string]any{
		"comments": 1, "upvotes": c.Upvotes, "title": d.Title,
		// The accepted answer as a field only, for the account walk's
		// reason: see discussionCommentNode.point.
		"answers": boolInt(c.IsAnswer), "url": c.URL,
		// The account walk reads this off the comment's repository; here the
		// listing that found the repository has already said it.
		"private": repo.Private,
	}
	if c.ReplyTo != 0 {
		fields["reply_to"] = c.ReplyTo
	}
	// The same fields the account-wide walk writes. Leaving them out here
	// would give gh_discussion_comment two shapes, and half its rows would
	// answer "was this thread ever answered" with nothing at all.
	d.context().addTo(fields)
	withRepoID(fields, repo.ID)
	authorFields(fields, "author", c.By)
	return sink.Point{
		Measurement: "gh_discussion_comment",
		Tags: merge(fullNameTags(full), map[string]string{
			"user":     user,
			"own":      boolTag(isOwn(full, user)),
			"is_reply": boolTag(c.ReplyTo != 0),
			"comment":  strconv.FormatInt(c.ID, 10),
			"number":   strconv.Itoa(d.Number),
		}),
		Fields: fields,
		Time:   c.When,
	}
}
