package collect

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Forks collects who forked a repository and when, and whether GitHub still
// counts each fork.
//
// The repository snapshot carries a fork count, which says how many but never
// when or by whom. The list carries a creation date per fork and, unlike the
// star list, it is short enough to walk in one page even after eight years.
//
// The REST list and GitHub's count disagree, and the count is what a reader
// compares a curve with. Measured on 2026-12-14 against production: the REST
// list of jmrplens/phonometry held 34 forks where GraphQL's held 25 and
// forkCount said 25, and over six repositories the 131 stored rows sat 22
// above GitHub's counts. Every fork REST lists and GraphQL does not belongs to
// an account that answers 404 at /users/{login}, accounts GitHub hides, spam
// among them (the nine phonometry extras were created in one quarter of an
// hour), and ten stored rows were forks deleted since they were read, in
// neither list. GraphQL's list is GitHub's count to the row; the count can sit
// one above it, on two repositories, for a fork no list shows. So each row
// says `listed`, true on every fork either list returned in the pass that
// wrote it and false, written once, on a remembered fork that a read of the
// REST list to its end no longer holds, and `hidden`, whether REST lists it
// and GraphQL does not, and `forks` is 1 only for a fork that is listed and
// not hidden, which is what lets Graphite, which cannot filter on a field,
// count what GitHub counts.
//
// Both are current states on a row dated when the fork was made, the
// exception CLAUDE.md makes for a value no store but SQL could join onto the
// dated row: the curve has to combine each fork's date with whether it is
// still counted, and a row per fork stamped now would be a series per fork
// per sweep. A flip is rare and rewrites one row.
type Forks struct {
	Walk Walk
	// Counted is what the forks batch listed of the repository through
	// GraphQL, the list GitHub's own count follows. Nil where no batch asked,
	// as the probe does: the rows then say nothing about hidden.
	Counted *ForkCount
	// Memory is the forks the state file remembers of the repository, each
	// as a pass that read the REST list to its end last wrote it.
	Memory []ForkSeen
}

// ForkCount is one repository's fork list as GraphQL served it.
type ForkCount struct {
	rows []forkRow
	// whole says the rows are every fork GraphQL lists, which is what lets a
	// fork missing from them be called hidden.
	whole bool
}

// ForkSeen is one fork as a pass last wrote it, which is what the state file
// keeps of it: the whole row, because Elasticsearch replaces a document whole
// and the row that says a fork is gone has to carry its stars, its push and
// its url as they were.
type ForkSeen struct {
	FullName string `json:"full_name"`
	// ID is the fork repository's GitHub id, which is what the fork is
	// known by: neither its name nor its owner's login survives a rename.
	ID int64  `json:"id,omitempty"`
	By string `json:"by"`
	// ByID is the owner's GitHub id.
	ByID      int64     `json:"by_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	PushedAt  time.Time `json:"pushed_at,omitzero"`
	Stars     int       `json:"stars,omitempty"`
	URL       string    `json:"url,omitempty"`
	// Hidden is what the row last said, nil where it said nothing.
	Hidden *bool `json:"hidden,omitempty"`
}

// ForkList is what the state file keeps of one repository's forks: when they
// were last read, and every fork of the last REST list read to its end. A list
// read in part changes no fork of it, since a fork missing from such a list is
// not known to be gone.
type ForkList struct {
	Read  time.Time  `json:"read"`
	Forks []ForkSeen `json:"forks,omitempty"`
}

// ForkPass is what one read of a repository's forks found.
type ForkPass struct {
	Points []sink.Point
	// Memory is what the state file keeps of the repository from now on:
	// every fork either list held, and every fork this pass wrote as gone,
	// which leaves only once the row saying so reached every sink. Set only
	// when Whole is.
	Memory []ForkSeen
	// Whole says the REST list was read to its end. A list that was not
	// says nothing of a fork it does not hold, so the memory stays as the
	// last whole read left it: a repository past the walk's 500 forks is
	// never read whole and remembers nothing it did not before, and a list
	// GitHub refused once does not cost the forks remembered of it.
	Whole bool
	// Gone is every remembered fork this pass wrote with listed false.
	Gone []ForkSeen
}

// forkRow is one fork as the REST list reports it. The GraphQL lists are
// converted into this shape, so both render a fork the same way.
type forkRow struct {
	ID        int64     `json:"id"`
	FullName  string    `json:"full_name"`
	CreatedAt time.Time `json:"created_at"`
	PushedAt  time.Time `json:"pushed_at"`
	Stars     int       `json:"stargazers_count"`
	HTMLURL   string    `json:"html_url"`
	Owner     struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	} `json:"owner"`
}

// forkNode is one fork as GraphQL serves it, in the batch and in the walk of a
// list longer than the batch reads.
type forkNode struct {
	DatabaseID    int64     `json:"databaseId"`
	NameWithOwner string    `json:"nameWithOwner"`
	CreatedAt     time.Time `json:"createdAt"`
	PushedAt      time.Time `json:"pushedAt"`
	Stars         int       `json:"stargazerCount"`
	URL           string    `json:"url"`
	Owner         struct {
		Login      string `json:"login"`
		DatabaseID int64  `json:"databaseId"`
	} `json:"owner"`
}

// forkNodeFields is the selection both GraphQL reads ask of a fork.
const forkNodeFields = "nodes { databaseId nameWithOwner createdAt pushedAt stargazerCount url " +
	"owner { login ... on User { databaseId } ... on Organization { databaseId } } }"

// forkRows converts GraphQL's nodes into the rows the REST list decodes.
func forkRows(nodes []forkNode) []forkRow {
	rows := make([]forkRow, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		var row forkRow
		row.FullName, row.CreatedAt, row.PushedAt = n.NameWithOwner, n.CreatedAt, n.PushedAt
		row.Stars, row.HTMLURL, row.Owner.Login = n.Stars, n.URL, n.Owner.Login
		row.ID, row.Owner.ID = n.DatabaseID, n.Owner.DatabaseID
		rows = append(rows, row)
	}
	return rows
}

// Same reports whether two forks are one fork: by the fork's id, which
// neither a rename of the fork nor one of its owner's account changes, and
// where either lacks one, by who made it and when.
func (s ForkSeen) Same(o ForkSeen) bool {
	if s.ID > 0 && o.ID > 0 {
		return s.ID == o.ID
	}
	return s.maker() == o.maker()
}

// maker is who made the fork and when: what told one fork from another before
// the fork's id was kept, and what a fork remembered without one, by a build
// before 2.12.0 kept the id, is still matched by.
func (s ForkSeen) maker() string {
	return s.By + "@" + strconv.FormatInt(s.CreatedAt.UnixNano(), 10)
}

// forkSet is forks a pass holds, matched as Same matches them.
type forkSet struct {
	byID map[int64]bool
	// byMaker is every fork by who made it and when, and unnamed those of
	// them no answer gave an id.
	byMaker, unnamed map[string]bool
}

func newForkSet() forkSet {
	return forkSet{byID: map[int64]bool{}, byMaker: map[string]bool{}, unnamed: map[string]bool{}}
}

func (w forkSet) add(s ForkSeen) {
	w.byMaker[s.maker()] = true
	if s.ID > 0 {
		w.byID[s.ID] = true
		return
	}
	w.unnamed[s.maker()] = true
}

// has says whether the set holds the fork: by its id, or by who made it and
// when where the fork or the one held has no id. A fork remembered without
// its id and listed with it is the same fork, not one gone and one new.
func (w forkSet) has(s ForkSeen) bool {
	if s.ID > 0 {
		return w.byID[s.ID] || w.unnamed[s.maker()]
	}
	return w.byMaker[s.maker()]
}

// seen is the row as the state file keeps it.
func (f *forkRow) seen(hidden *bool) ForkSeen {
	return ForkSeen{
		FullName: f.FullName, ID: f.ID, By: f.Owner.Login, ByID: f.Owner.ID, CreatedAt: f.CreatedAt,
		PushedAt: f.PushedAt, Stars: f.Stars, URL: f.HTMLURL, Hidden: hidden,
	}
}

// Collect reads the forks and renders them, for a caller that keeps no
// memory and asked no batch: every fork REST lists, listed, and nothing said
// about hidden.
func (f Forks) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	pass, err := f.Read(ctx, c, repo, now)
	return pass.Points, err
}

// Read reads the REST list, and GraphQL's past the batch's hundred, and
// renders every fork either holds, and each remembered fork neither holds
// once the REST list was read to its end.
//
// A repository whose GraphQL list could not be read whole past the batch
// fails and writes nothing: a row without hidden would take the field out of
// the fork's Elasticsearch document.
func (f Forks) Read(ctx context.Context, c *ghapi.Client, repo Repo, _ time.Time) (ForkPass, error) {
	counted := f.Counted
	if counted != nil && !counted.whole {
		more, err := f.countAll(ctx, c, repo)
		if err != nil {
			return ForkPass{}, err
		}
		counted = &more
	}
	rest, whole, restErr := f.restList(ctx, c, repo)

	// Every comparison below is by the fork's id, and not by its name: a fork
	// its owner renamed keeps its row, and read by name the old name in the
	// memory was written gone after the new one was written listed, two
	// points of one row of which the store kept the last, the fork GitHub
	// still counts out of every curve. Nor by who made it: an owner who
	// renamed the account is the same fork. Only a fork remembered without
	// its id, by a build that kept none, is matched by who made it and when.
	in := newForkSet()
	if counted != nil {
		for i := range counted.rows {
			in.add(counted.rows[i].seen(nil))
		}
	}
	hidden := func(row *forkRow) *bool {
		if counted == nil || !counted.whole {
			return nil
		}
		h := !in.has(row.seen(nil))
		return &h
	}

	var pass ForkPass
	written := newForkSet()
	var seen []ForkSeen
	add := func(row *forkRow, hide *bool) {
		s := row.seen(hide)
		if written.has(s) {
			return
		}
		written.add(s)
		seen = append(seen, s)
		pass.Points = append(pass.Points, forkPoint(s, repo, true))
	}
	for i := range rest {
		add(&rest[i], hidden(&rest[i]))
	}
	if restErr != nil {
		return pass, restErr
	}
	// A fork GraphQL lists and REST does not: REST lags a new fork, or the
	// fork lies past the REST walk's bound. GitHub counts it either way.
	if counted != nil {
		notHidden := false
		for i := range counted.rows {
			add(&counted.rows[i], &notHidden)
		}
	}
	if !whole {
		return pass, nil
	}
	// The list was read to its end, so a remembered fork in neither list is
	// gone: deleted. Written once, from the memory, and kept there until
	// every sink took the row. A fork renamed by its owner, or whose owner
	// renamed the account, is the fork just written, by its id, and the old
	// names leave the memory with nothing written.
	for _, m := range f.Memory {
		if written.has(m) {
			continue
		}
		written.add(m)
		seen = append(seen, m)
		pass.Gone = append(pass.Gone, m)
		pass.Points = append(pass.Points, forkPoint(m, repo, false))
	}
	pass.Memory, pass.Whole = seen, true
	return pass, nil
}

// restList reads the REST list oldest first, conditionally, to its end or the
// walk's bound, and says whether it reached the end: a page shorter than a
// hundred. A list GitHub refuses to show, or to page further, was not read to
// its end, so no fork missing from it is called gone.
func (f Forks) restList(ctx context.Context, c *ghapi.Client, repo Repo) ([]forkRow, bool, error) {
	var rows []forkRow
	most := f.Walk.limit(5)
	for page := 1; page <= most; page++ {
		var batch []forkRow
		path := fmt.Sprintf("/repos/%s/forks?per_page=100&sort=oldest&page=%d", repo.FullName, page)
		if _, _, err := c.GetJSON(ctx, path, &batch, ""); err != nil {
			if isSkippable(err) || isPaginationLimit(err) {
				return rows, false, nil
			}
			return rows, false, err
		}
		rows = append(rows, batch...)
		if len(batch) < 100 {
			return rows, true, nil
		}
	}
	return rows, false, nil
}

// forkListQuery pages one repository's forks oldest first, for a list longer
// than the hundred the batch reads.
const forkListQuery = `
query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    forks(first: $first, after: $after, orderBy: {field: CREATED_AT, direction: ASC}) {
      pageInfo { hasNextPage endCursor }
      ` + forkNodeFields + `
    }
  }
}`

// countAll pages GraphQL's list of one repository, as far as the walk allows,
// and says whether it reached the end.
func (f Forks) countAll(ctx context.Context, c *ghapi.Client, repo Repo) (ForkCount, error) {
	var out ForkCount
	after, first := "", 100
	most := f.Walk.limit(5)
	for page := 1; page <= most; page++ {
		var res struct {
			Repository *struct {
				Forks struct {
					PageInfo pageInfo   `json:"pageInfo"`
					Nodes    []forkNode `json:"nodes"`
				} `json:"forks"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": repo.Owner, "name": repo.Name, "first": first}
		if after != "" {
			vars["after"] = after
		}
		if err := c.GraphQL(ctx, forkListQuery, vars, &res); err != nil {
			if n := smallerPage(err, first); n > 0 {
				first = n
				page--
				continue
			}
			if isSkippableGraphQL(err) {
				return out, nil
			}
			return out, err
		}
		if res.Repository == nil {
			return out, nil
		}
		forks := res.Repository.Forks
		out.rows = append(out.rows, forkRows(forks.Nodes)...)
		if !forks.PageInfo.HasNextPage {
			out.whole = true
			return out, nil
		}
		after = forks.PageInfo.EndCursor
	}
	return out, nil
}

// forkPoint stamps a fork at the moment it was created, so re-reading the
// list rewrites the same row rather than adding to it.
func forkPoint(f ForkSeen, repo Repo, listed bool) sink.Point {
	counted := 0
	if listed && (f.Hidden == nil || !*f.Hidden) {
		counted = 1
	}
	// forked is the fork itself, 1, as every item Settle folds carries its
	// count: the fold sums it into the row, and Loki, OTLP and the
	// exporters, handed each fork unfolded, read it as it is.
	fields := map[string]any{"forked": 1, "forks": counted, "stars": f.Stars, "listed": listed}
	if f.Hidden != nil {
		fields["hidden"] = *f.Hidden
	}
	// Whether the fork was ever pushed to separates a real derivative from a
	// bookmark, which is most of them, and how long after the fork that last
	// push came says how long it stayed a derivative. Negative when GitHub
	// reports a push older than the fork itself, which is what a fork of a
	// repository nobody has touched since looks like.
	//
	// Counted from the fork's own date rather than from now, because the row
	// is dated at the fork. As `days_since_push` this was one more day every
	// day, on a row dated whenever the fork was made: the value meant "when
	// the sweep ran" rather than anything about the fork, and every rewrite
	// cost a parquet file in the fork's original bucket, 569 files for 592
	// rows measured on 2026-09-17. What a reader wants, how long it has been
	// idle, is that bucket's own arithmetic: now() less the row's time, less
	// this.
	if !f.PushedAt.IsZero() {
		fields["seconds_to_push"] = int(f.PushedAt.Sub(f.CreatedAt).Seconds())
		fields["advanced"] = f.PushedAt.After(f.CreatedAt.Add(time.Minute))
	}
	// Who made it is a field and never a tag: an owner who renamed the
	// account was a second row of the fork at the same instant (three here).
	// Two forks made in one second are then one identity, folded into one
	// row that counts them in forked, adds up forks and names both owners
	// (sink.Settle), told apart by the fork's id; a stored fork row carries
	// no id a move to an instant of its own could read.
	fields["forked_by"] = orNone(f.By)
	withID(fields, "forked_by_id", f.ByID)
	withID(fields, "fork_id", f.ID)
	return sink.Point{
		Measurement: "gh_fork",
		Tags:        repoTags(repo.Owner, repo.Name),
		Fields:      withURL(fields, f.URL),
		Time:        f.CreatedAt,
		Member:      memberOf(f.ID),
	}
}

// Planning collects labels and milestones.
//
// A milestone is the only place GitHub records an intention with a due date,
// and its completion percentage is computed server side. Labels say how the
// work is classified, which the per-issue label count cannot.
type Planning struct{}

const planningQuery = `
query($owner: String!, $name: String!, $labels: Int!, $labelsAfter: String, $withLabels: Boolean!, $milestones: Int!, $milestonesAfter: String, $withMilestones: Boolean!) {
  repository(owner: $owner, name: $name) {
    labels(first: $labels, after: $labelsAfter) @include(if: $withLabels) {
      pageInfo { hasNextPage endCursor }
      nodes { name url issues { totalCount } pullRequests { totalCount } }
    }
    milestones(first: $milestones, after: $milestonesAfter, orderBy: {field: UPDATED_AT, direction: DESC}) @include(if: $withMilestones) {
      pageInfo { hasNextPage endCursor }
      nodes {
        title state url createdAt dueOn closedAt progressPercentage
        issues { totalCount }
        pullRequests { totalCount }
      }
    }
  }
}`

// planningLabels and planningMilestones are the page sizes planningQuery
// starts at, which were its one page before it paged: every label, sixty a
// page, and the thirty milestones updated last, which is all the milestones
// the family has ever written. A page GitHub gives up on is asked again at
// half the size and the walk reads on to the same thirty, so a smaller page
// costs a query and never a row.
const (
	planningLabels     = 60
	planningMilestones = 30
)

// repoLabel is one label of a repository, with the counts that say whether
// anybody classifies work with it.
type repoLabel struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	Issues       count  `json:"issues"`
	PullRequests count  `json:"pullRequests"`
}

// repoMilestone is one milestone, including the completion percentage GraphQL
// computes and nothing here has to.
type repoMilestone struct {
	Title              string     `json:"title"`
	State              string     `json:"state"`
	URL                string     `json:"url"`
	CreatedAt          time.Time  `json:"createdAt"`
	DueOn              *time.Time `json:"dueOn"`
	ClosedAt           *time.Time `json:"closedAt"`
	ProgressPercentage float64    `json:"progressPercentage"`
	Issues             count      `json:"issues"`
	PullRequests       count      `json:"pullRequests"`
}

// planningRepository is the half of a repository planningQuery asks for: how
// its work is classified, and what it is due under.
type planningRepository struct {
	Labels struct {
		PageInfo reportedPageInfo `json:"pageInfo"`
		Nodes    []repoLabel      `json:"nodes"`
	} `json:"labels"`
	Milestones struct {
		PageInfo reportedPageInfo `json:"pageInfo"`
		Nodes    []repoMilestone  `json:"nodes"`
	} `json:"milestones"`
}

// planningPages reads every label and the thirty milestones updated last, a
// page of each per query while both have pages to read.
func planningPages(ctx context.Context, c *ghapi.Client, repo Repo) (labels []repoLabel, milestones []repoMilestone, err error) {
	vars := map[string]any{
		"owner": repo.Owner, "name": repo.Name,
		"labels": planningLabels, "withLabels": true,
		"milestones": planningMilestones, "withMilestones": true,
	}
	// Twenty pages of labels is 1,200 at the starting size, a ceiling and
	// not an estimate.
	for page := 1; page <= 20 && (vars["withLabels"] == true || vars["withMilestones"] == true); page++ {
		var res struct {
			Repository planningRepository `json:"repository"`
		}
		if askErr := c.GraphQL(ctx, planningQuery, vars, &res); askErr != nil {
			nl, _ := vars["labels"].(int)
			nm, _ := vars["milestones"].(int)
			if smaller := smallerPage(askErr, max(nl, nm)); smaller > 0 {
				vars["labels"], vars["milestones"] = min(nl, smaller), min(nm, smaller)
				page--
				continue
			}
			// A repository with no labels and no milestones answers
			// NOT_FOUND on the fields rather than returning empty
			// connections, and that is not a failure. Anything else is.
			if isSkippableGraphQL(askErr) && page == 1 {
				return nil, nil, nil
			}
			return labels, milestones, askErr
		}
		r := &res.Repository
		if vars["withLabels"] == true {
			labels = append(labels, r.Labels.Nodes...)
			vars["withLabels"] = r.Labels.PageInfo.HasNextPage && len(r.Labels.Nodes) > 0
			vars["labelsAfter"] = r.Labels.PageInfo.EndCursor
		}
		if vars["withMilestones"] == true {
			milestones = append(milestones, r.Milestones.Nodes...)
			if len(milestones) >= planningMilestones {
				milestones = milestones[:planningMilestones]
			}
			vars["withMilestones"] = r.Milestones.PageInfo.HasNextPage && len(r.Milestones.Nodes) > 0 &&
				len(milestones) < planningMilestones
			vars["milestonesAfter"] = r.Milestones.PageInfo.EndCursor
		}
	}
	return labels, milestones, nil
}

func (Planning) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	labels, milestones, err := planningPages(ctx, c, repo)
	base := repoTags(repo.Owner, repo.Name)
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point

	for _, l := range labels {
		if l.Issues.TotalCount+l.PullRequests.TotalCount == 0 {
			continue // a label nobody has used is noise, not a metric
		}
		points = append(points, sink.Point{
			Measurement: "gh_label",
			Tags:        merge(base, map[string]string{"label": l.Name}),
			Fields: map[string]any{
				"issues": l.Issues.TotalCount, "pull_requests": l.PullRequests.TotalCount,
				"used": l.Issues.TotalCount + l.PullRequests.TotalCount, "url": l.URL,
			},
			Time: day,
		})
	}
	for _, m := range milestones {
		fields := map[string]any{
			"progress": m.ProgressPercentage, "milestone_state": m.State,
			"issues": m.Issues.TotalCount, "pull_requests": m.PullRequests.TotalCount,
			"url": m.URL,
		}
		if m.DueOn != nil {
			fields["days_to_due"] = int(m.DueOn.Sub(now).Hours() / 24)
		}
		if m.ClosedAt != nil {
			fields["seconds_to_close"] = int(m.ClosedAt.Sub(m.CreatedAt).Seconds())
		}
		// Stamped at the day rather than at the sweep: a milestone is a
		// standing intention, and one row a day is enough to draw its progress.
		// Its state is a field: the day's row is rewritten by every pass, and
		// as a tag a milestone closed after the day's first pass was written
		// under both states at one instant (7 of the 9 closes stored here,
		// 2026-12-14).
		points = append(points, sink.Point{
			Measurement: "gh_milestone",
			Tags:        merge(base, map[string]string{"milestone": m.Title}),
			Fields:      fields,
			Time:        day,
		})
	}
	return points, err
}

// Outbound collects the stars the account gave to other people's repositories,
// and the work it did outside its own repositories.
//
// Everything else here measures what the account owns. This is the other half:
// what it reads and what it contributes to. All of it comes from GraphQL, one
// point a query, since 2026-09-11. It used to come from REST, which served the
// same rows wrapped in everything else it knows about a repository or an
// issue: the star list was 617 KB uncompressed for 93 stars against 13.5 KB
// here, and the five searches 387 KB against 21 KB, none of it with an ETag.
// Measured that day, row by row, against the REST answers of the same
// minute: the 93 stars came back in the same order with the same language and
// count, and the 69 items of the five searches were the same items with the
// same title, dates and url. One `comments` count differed, on an issue whose
// only comment had been deleted: REST still said 1 and GraphQL, which counts
// the comments that exist, said 0.
type Outbound struct {
	Login string
	// Collected is left out of every search beside the account's own
	// repositories, and of the account's discussions: its pull requests,
	// issues and discussions are the repository families' rows already. See
	// Collected.
	Collected Collected
	Walk      Walk
	// Moved bounds a sweep's closed searches by time rather than by page:
	// each reads until a page ends on an item that last moved before it,
	// however many pages that takes. The runner sets it a cadence before the
	// previous outbound sweep, which is what lets a sweep promise every item
	// closed since that one, whatever else moved in between. Zero reads the
	// Walk's pages, one by default, and a backfill leaves it zero because its
	// Walk carries the bound.
	Moved time.Time
	// Warn is where a search that stopped short of its own count is said:
	// GitHub serves a thousand results of any search and no more, and the
	// rows past that are missing without anything failing. Nil means silence.
	Warn func(msg string, args ...any)
	// Answers carries the accepted answers the last whole walk named in, and
	// what they are now out: see AcceptedAnswers. Nil asks nothing by id.
	Answers *AcceptedAnswers
}

// starredQuery is the stars the account gave, newest first, which is the
// order the REST listing served them in.
const starredQuery = `
query($first: Int!, $after: String) {
  viewer {
    starredRepositories(first: $first, after: $after, orderBy: {field: STARRED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      edges {
        starredAt
        node { nameWithOwner databaseId stargazerCount primaryLanguage { name } }
      }
    }
  }
}`

// upstreamSelection is what both halves of outboundSearchQuery read of the
// repository an item went to: its name for the row's tags, and the rest for
// gh_upstream_repo. Scalars on a node the search already returns, so they cost
// nothing: measured on 2026-09-26 over the five searches of this account, 102
// items in 51 repositories, rateLimit.cost was 1 a page with them and the
// pull request's size and without all of them, and the five answers grew
// from 35.9 KB to 52.9 KB.
const upstreamSelection = `repository {
          nameWithOwner databaseId stargazerCount forkCount isPrivate url primaryLanguage { name }
        }`

// outboundSearchQuery is one page of an issue search, a hundred items with the
// fields a contribution row is made of, and what it takes to read the next:
// the cursor, and the count the walk is held against when the pages run out.
const outboundSearchQuery = `
query($query: String!, $after: String, $first: Int!) {
  search(type: ISSUE, first: $first, after: $after, query: $query) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      ... on Issue {
        number title url createdAt updatedAt closedAt
        comments { totalCount }
        ` + upstreamSelection + `
      }
      ... on PullRequest {
        number title url createdAt updatedAt closedAt mergedAt
        additions deletions changedFiles
        comments { totalCount }
        ` + upstreamSelection + `
      }
    }
  }
}`

// outboundSearch is one of the searches Collect runs: the state it stands for
// and the qualifiers that select it.
type outboundSearch struct {
	kind, state, filter string
	// open is a state an item is still in today. Its row is stamped at the
	// start of each day it stays there, so every one of them is read on
	// every sweep, however old it is.
	open bool
}

// outboundSearches are the searches, one per state rather than one for
// everything, because the state is the interesting part and search will not
// return it any other way: a pull request that was merged, one that is still
// open, one that was closed unmerged and an issue opened elsewhere are
// different facts about the same person.
var outboundSearches = []outboundSearch{
	{kind: "pull_request", state: "merged", filter: "is:pr is:merged"},
	{kind: "pull_request", state: "open", filter: "is:pr is:open", open: true},
	{kind: "pull_request", state: "closed", filter: "is:pr is:closed is:unmerged"},
	{kind: "issue", state: "open", filter: "is:issue is:open", open: true},
	{kind: "issue", state: "closed", filter: "is:issue is:closed"},
}

// outboundSearchPage is one answer of outboundSearchQuery.
type outboundSearchPage struct {
	Search struct {
		IssueCount int            `json:"issueCount"`
		PageInfo   pageInfo       `json:"pageInfo"`
		Nodes      []outboundItem `json:"nodes"`
	} `json:"search"`
}

// outboundItem is a pull request or an issue the account opened in somebody
// else's repository.
type outboundItem struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	URL       string     `json:"url"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	ClosedAt  *time.Time `json:"closedAt"`
	MergedAt  *time.Time `json:"mergedAt"`
	// The size of the change, which only the PullRequest half asks for. An
	// issue answers without the keys, and nil is what keeps that from
	// reading as a pull request that changed nothing.
	Additions    *int               `json:"additions"`
	Deletions    *int               `json:"deletions"`
	ChangedFiles *int               `json:"changedFiles"`
	Comments     count              `json:"comments"`
	Repository   upstreamRepository `json:"repository"`
}

// upstreamRepository is the repository an outbound item went to, as
// upstreamSelection reads it.
type upstreamRepository struct {
	NameWithOwner string `json:"nameWithOwner"`
	DatabaseID    int64  `json:"databaseId"`
	Stars         int    `json:"stargazerCount"`
	Forks         int    `json:"forkCount"`
	IsPrivate     bool   `json:"isPrivate"`
	URL           string `json:"url"`
	Language      *struct {
		Name string `json:"name"`
	} `json:"primaryLanguage"`
}

func (o Outbound) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	// Stars given, each dated when it was given.
	points, failed := o.starred(ctx, c)
	if failed != nil {
		return points, failed
	}

	// Work in repositories the account does not own. Nothing else sees it for
	// long: it is not in this account's repositories, and the event feed keeps
	// only its last three hundred events, none older than thirty days.
	upstream := map[string]upstreamRepository{}
	for _, s := range outboundSearches {
		// Kept whether or not the walk failed part way: the pages that
		// answered are rows the store does not have yet.
		pts, err := o.search(ctx, c, s, now, upstream)
		points = append(points, pts...)
		if err != nil {
			if isSkippableGraphQL(err) {
				continue
			}
			return append(points, upstreamPoints(upstream, now)...), err
		}
	}
	// The discussions it opened there, from the account's own list rather
	// than a search: measured on 2026-12-14, search(type: DISCUSSION) with
	// the same qualifiers found 2 of the 4 the list holds, leaving out the
	// two on github.com/orgs/community. Kept whatever the error, as the
	// searches' are.
	opened, failed := o.discussions(ctx, c, now, upstream)
	points = append(points, opened...)
	if failed != nil && !isSkippableGraphQL(failed) {
		return append(points, upstreamPoints(upstream, now)...), failed
	}
	points = append(points, upstreamPoints(upstream, now)...)

	// Comments and discussion answers, anywhere. Both come from `viewer`, a
	// GraphQL point a page, and both see other people's repositories, which
	// is the half of the work that owning no repository there makes
	// invisible.
	var unsettled error
	for _, collect := range []func(context.Context, *ghapi.Client, time.Time) ([]sink.Point, error){
		o.discussionComments, o.issueComments,
	} {
		// Kept whatever the error, as the searches' are: the accepted
		// answers are a second walk, and one failing leaves the newest
		// hundred read before it.
		pts, err := collect(ctx, c, now)
		points = append(points, pts...)
		if err != nil {
			if isSkippable(err) {
				continue
			}
			// The answers taken back are asked after once both comment
			// walks are read, so their failure costs the mark and not the
			// issue comments still to read.
			if _, ok := errors.AsType[*answersUnsettledError](err); ok {
				unsettled = err
				continue
			}
			return points, err
		}
	}
	return points, unsettled
}

// answersUnsettledError is the asking after the accepted answers taken back
// failing, once every page of both discussion walks was read.
type answersUnsettledError struct{ err error }

func (e *answersUnsettledError) Error() string {
	return "asking after the accepted answers taken back: " + e.err.Error()
}

func (e *answersUnsettledError) Unwrap() error { return e.err }

// discussionCommentNode is one comment on a discussion, wherever it was left.
// It is a named type because two collectors read the same shape: the walk over
// everything this account wrote anywhere, and the walk over everything anyone
// wrote in this account's own repositories.
type discussionCommentNode struct {
	// ID is the comment's node id, which is what it is asked again by once
	// it leaves the accepted answers: see AcceptedAnswers.
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"createdAt"`
	IsAnswer    bool      `json:"isAnswer"`
	UpvoteCount int       `json:"upvoteCount"`
	URL         string    `json:"url"`
	DatabaseID  int64     `json:"databaseId"`
	ReplyTo     *struct {
		DatabaseID int64 `json:"databaseId"`
	} `json:"replyTo"`
	Author     *actor           `json:"author"`
	Discussion discussionThread `json:"discussion"`
}

// discussionThread is the discussion a comment hangs on, as both comment walks
// ask for it. It is read because the comment's own row carries the thread's
// state with it: see discussionContext.
type discussionThread struct {
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	CreatedAt      time.Time  `json:"createdAt"`
	IsAnswered     bool       `json:"isAnswered"`
	AnswerChosenAt *time.Time `json:"answerChosenAt"`
	AnswerChosenBy *struct {
		Login string `json:"login"`
	} `json:"answerChosenBy"`
	Answer      *discussionAnswer `json:"answer"`
	Closed      bool              `json:"closed"`
	ClosedAt    *time.Time        `json:"closedAt"`
	StateReason string            `json:"stateReason"`
	Category    struct {
		Name string `json:"name"`
		// isAnswered is null, not false, for a discussion in a category
		// that cannot be answered. Go decodes that null to false, so
		// without this the nine comments this account has left on
		// announcements and general threads would read exactly like a
		// question nobody answered.
		IsAnswerable bool `json:"isAnswerable"`
	} `json:"category"`
	Repository commentedRepository `json:"repository"`
}

// discussionAnswer is the comment chosen as the answer, read only for who
// wrote it: answering one's own question and being answered by somebody else
// are different facts.
type discussionAnswer struct {
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// context is what the thread says about itself, carried onto the comment.
func (n *discussionCommentNode) context() *discussionContext {
	c := &discussionContext{
		Created:     n.Discussion.CreatedAt,
		Answered:    n.Discussion.IsAnswered,
		AnsweredAt:  n.Discussion.AnswerChosenAt,
		Closed:      n.Discussion.Closed,
		ClosedAt:    n.Discussion.ClosedAt,
		StateReason: n.Discussion.StateReason,
		Category:    n.Discussion.Category.Name,
		Answerable:  n.Discussion.Category.IsAnswerable,
	}
	if a := n.Discussion.Answer; a != nil && a.Author != nil {
		c.AnsweredBy = a.Author.Login
	}
	if by := n.Discussion.AnswerChosenBy; by != nil {
		c.ChosenBy = by.Login
	}
	return c
}

// discussionContext is what a comment's own row cannot say: whether the
// question it sits under was ever answered, by whom, and whether the thread
// was closed.
//
// Without it an unanswered discussion and one somebody else answered are the
// same row, both carrying answers=0. Measured against the live API on
// 2026-09-10 over the 71 comments this account has left anywhere: 61 sit on
// discussions with no accepted answer, 5 are the accepted answer, and 5 sit on
// answered threads without being the answer, two of them on threads a
// different person won.
//
// It travels as fields, not as tags. A new tag changes the Graphite path depth
// of gh_discussion_comment, and both collectors that write that measurement
// would have to agree on a value for every row of it.
type discussionContext struct {
	Created    time.Time
	Answered   bool
	AnsweredAt *time.Time
	// AnsweredBy is the author of the accepted answer, which is the one that
	// says whether this account won the thread. ChosenBy is the actor who
	// marked it, usually the person who asked: measured on the 7 answered
	// threads here, the two are the same person exactly once.
	AnsweredBy string
	ChosenBy   string
	// Answerable is whether the category allows an answer at all. Measured
	// over the 71 comments: 9 sit in categories that cannot be answered, and
	// all four discussions in this account's own repositories are in one.
	// Answered is false on every one of them, which is not the same fact as a
	// question left unanswered.
	Answerable  bool
	Closed      bool
	ClosedAt    *time.Time
	StateReason string
	Category    string
}

// addTo writes the thread's context onto a comment's fields. A pointer
// receiver because the struct is a hundred and twenty bytes and every comment
// of every thread goes through here.
func (c *discussionContext) addTo(fields map[string]any) {
	fields["discussion_answered"] = c.Answered
	fields["discussion_answerable"] = c.Answerable
	fields["discussion_closed"] = c.Closed
	for name, value := range map[string]string{
		"answered_by":      c.AnsweredBy,
		"answer_chosen_by": c.ChosenBy,
		"state_reason":     c.StateReason,
		"category":         c.Category,
	} {
		if value != "" {
			fields[name] = value
		}
	}
	if c.Created.IsZero() {
		return
	}
	// The same definitions gh_discussion and gh_milestone use, so a thread in
	// somebody else's repository, which gh_discussion never sees, is measured
	// the way one's own is.
	if c.AnsweredAt != nil {
		fields["seconds_to_answer"] = int(c.AnsweredAt.Sub(c.Created).Seconds())
	}
	if c.ClosedAt != nil {
		fields["seconds_to_close"] = int(c.ClosedAt.Sub(c.Created).Seconds())
	}
}

// point renders one discussion comment. The identity is the comment's own id,
// so the same comment reached from either walk is the same row rather than two.
func (n *discussionCommentNode) point(login, repo string) sink.Point {
	// The viewer's own walk names its own comments, whose author is the
	// account: a null author there is the account, not a deleted one.
	author := n.Author
	if author == nil || author.Login == "" {
		author = &actor{Login: login}
	}
	fields := map[string]any{
		"comments": 1, "upvotes": n.UpvoteCount,
		"title": n.Discussion.Title,
		// Whether this comment is its discussion's accepted answer, and
		// only as a field. A maintainer accepts an answer days after the
		// comment was written, and unaccepts it as easily, so the value
		// moves after the row's own date; until 2.6.1 it was also the tag
		// is_answer, and a comment read before it was accepted and again
		// after was two rows at the same instant, the stale one kept for
		// ever. As a field the row is rewritten in place, and a panel
		// totals accepted answers by adding it up.
		"answers": boolInt(n.IsAnswer),
		"url":     n.URL,
		"private": n.Discussion.Repository.IsPrivate,
	}
	n.context().addTo(fields)
	withRepoID(fields, n.Discussion.Repository.DatabaseID)
	authorFields(fields, "author", author)
	return sink.Point{
		Measurement: "gh_discussion_comment",
		Tags: merge(fullNameTags(repo), map[string]string{
			"user": login,
			"own":  boolTag(isOwn(repo, login)),
			// A reply to a reply is a different thing from a comment on the
			// discussion itself, and only this tag separates them.
			"is_reply": boolTag(n.ReplyTo != nil),
			"comment":  strconv.FormatInt(n.DatabaseID, 10),
			"number":   strconv.Itoa(n.Discussion.Number),
		}),
		Fields: fields,
		Time:   n.CreatedAt,
	}
}

// discussionCommentFields is what every read of one of the account's
// discussion comments asks of it: both walks, and the answers taken back,
// asked by id. One text for all three, because a comment two of them see has
// to render to one row: a field only one of them asked for would be a zero
// value on the other's copy of it.
const discussionCommentFields = `
        id createdAt isAnswer upvoteCount url databaseId
        replyTo { databaseId }
        author { ` + actorFields + ` }
        discussion {
          number title createdAt
          isAnswered answerChosenAt answerChosenBy { login }
          answer { author { login } }
          closed closedAt stateReason
          category { name isAnswerable }
          repository { nameWithOwner isPrivate databaseId }
        }`

// discussionCommentPage is what both walks of the account's discussion
// comments ask of a page.
const discussionCommentPage = `
      totalCount
      pageInfo { hasPreviousPage startCursor }
      nodes {` + discussionCommentFields + `
      }`

const discussionCommentsQuery = `
query($last: Int!, $before: String) {
  viewer {
    repositoryDiscussionComments(last: $last, before: $before) {` + discussionCommentPage + `
    }
  }
}`

// discussionAnswersQuery is the same connection filtered to the comments that
// are their discussion's accepted answer, whatever their age.
const discussionAnswersQuery = `
query($last: Int!, $before: String) {
  viewer {
    repositoryDiscussionComments(last: $last, before: $before, onlyAnswers: true) {` + discussionCommentPage + `
    }
  }
}`

// backwardPageInfo is the page info of a connection walked from its end,
// which is how the two viewer comment connections are read: see
// discussionComments.
type backwardPageInfo struct {
	HasPreviousPage bool   `json:"hasPreviousPage"`
	StartCursor     string `json:"startCursor"`
}

// discussionCommentConnection is a page of
// viewer.repositoryDiscussionComments, read from its end like the walk that
// asks for it.
type discussionCommentConnection struct {
	TotalCount int                     `json:"totalCount"`
	PageInfo   backwardPageInfo        `json:"pageInfo"`
	Nodes      []discussionCommentNode `json:"nodes"`
}

// discussionComments records every comment left on a discussion, in any
// repository.
//
// gh_discussion sees only the discussions inside the account's own
// repositories, which on the account this was written against is three rows.
// The work happens in other people's: sixty six comments across twenty six
// repositories going back to 2021, four of them accepted as the answer, a
// number that existed nowhere.
//
// The connection is read from its end. Both viewer comment connections list
// oldest first, and repositoryDiscussionComments takes no orderBy at all,
// measured on 2026-09-12: first: 15 answered the comment of 2021 first, and
// the sweep, which reads one page, read the same oldest hundred on every
// pass. An answer given today reached the store only when a backfill walked
// the whole list, and a comment that became the accepted answer after that
// was never seen again. last: 100 with before is the newest hundred, and a
// backfill walks back from there until the API runs out or Since is passed.
//
// Reading from the end moved that boundary rather than removing it: the
// newest hundred is a window measured in comments, and an answer can be
// accepted after its comment has left it. Measured on 2026-09-26, one answer
// waited fourteen days, and the newest hundred of this account's 108
// comments no longer held one of its 15 accepted answers. So the accepted
// answers are then read on their own, the same connection with onlyAnswers,
// which lists them oldest first like the rest and is read from the same end:
// five pages on a sweep, where the ones that matter are the recent ones, and
// every page on a backfill, whose date bound they do not take, since a sweep
// reads its five whatever their dates and a backfill is not to read less.
// An answer the first walk rendered is not rendered again. The store would
// keep one row of the two, but both reach the sinks in one batch, which the
// ledger does not dedupe within, and the exporter would count it twice.
//
// An answer taken back leaves the accepted list, and once it is older than
// the newest hundred neither walk reads it again, so it would stay answers=1
// for good: see AcceptedAnswers, which asks each one by id.
func (o Outbound) discussionComments(ctx context.Context, c *ghapi.Client, _ time.Time) ([]sink.Point, error) {
	var points []sink.Point
	seen := map[int64]bool{}
	// Whether each comment rendered was the answer when it was read, by node
	// id, which is what the accepted answers are remembered by.
	rendered := map[string]bool{}
	render := func(n *discussionCommentNode) {
		seen[n.DatabaseID] = true
		if n.ID != "" {
			rendered[n.ID] = n.IsAnswer
		}
		points = append(points, n.point(o.Login, n.Discussion.Repository.NameWithOwner))
	}
	if _, err := viewerDiscussionComments(ctx, c, discussionCommentsQuery, o.Walk.limit(1), o.Walk, render); err != nil {
		return points, err
	}
	listed := map[string]bool{}
	whole, err := viewerDiscussionComments(ctx, c, discussionAnswersQuery, o.Walk.limit(5), Walk{}, func(n *discussionCommentNode) {
		if n.ID != "" {
			listed[n.ID] = true
		}
		if !seen[n.DatabaseID] {
			render(n)
		}
	})
	if err != nil || !whole || o.Answers == nil {
		return points, err
	}
	if unsettled := o.Answers.settle(ctx, c, listed, rendered, func(n *discussionCommentNode) {
		if !seen[n.DatabaseID] {
			render(n)
		}
	}); unsettled != nil {
		return points, &answersUnsettledError{err: unsettled}
	}
	return points, nil
}

// viewerDiscussionComments walks one query of the account's discussion
// comments back from its newest page, handing each comment to visit, until
// the pages run out, most have been read, or a page begins past walk's bound.
// whole says the pages ran out, so every comment the connection lists was
// handed to visit.
func viewerDiscussionComments(ctx context.Context, c *ghapi.Client, query string, most int, walk Walk, visit func(*discussionCommentNode)) (whole bool, _ error) {
	before, last := "", 100
	for page := 1; page <= most; page++ {
		var res struct {
			Viewer struct {
				Comments discussionCommentConnection `json:"repositoryDiscussionComments"`
			} `json:"viewer"`
		}
		vars := map[string]any{"last": last}
		if before != "" {
			vars["before"] = before
		}
		if err := c.GraphQL(ctx, query, vars, &res); err != nil {
			if n := smallerPage(err, last); n > 0 {
				last = n
				page--
				continue
			}
			return false, err
		}
		cs := res.Viewer.Comments
		for i := range cs.Nodes {
			visit(&cs.Nodes[i])
		}
		if !cs.PageInfo.HasPreviousPage || len(cs.Nodes) == 0 {
			return true, nil
		}
		// The page is oldest first, so its first node is the oldest seen.
		if walk.past(cs.Nodes[0].CreatedAt) {
			return false, nil
		}
		before = cs.PageInfo.StartCursor
	}
	return false, nil
}

const issueCommentsQuery = `
query($last: Int!, $before: String) {
  viewer {
    issueComments(last: $last, before: $before) {
      totalCount
      pageInfo { hasPreviousPage startCursor }
      nodes {
        createdAt url
        issue { number repository { nameWithOwner isPrivate } }
      }
    }
  }
}`

// issueCommentConnection is a page of viewer.issueComments, walked from its
// end, which is why it carries the backward page info.
type issueCommentConnection struct {
	TotalCount int                `json:"totalCount"`
	PageInfo   backwardPageInfo   `json:"pageInfo"`
	Nodes      []issueCommentNode `json:"nodes"`
}

// issueCommentNode is one comment the account left, anywhere.
type issueCommentNode struct {
	CreatedAt time.Time      `json:"createdAt"`
	URL       string         `json:"url"`
	Issue     commentedIssue `json:"issue"`
}

// commentedIssue is the issue or pull request a comment sits on, read only for
// where it is: the repository is what tells a comment left in the account's own
// work from one left in a stranger's.
type commentedIssue struct {
	Number     int                 `json:"number"`
	Repository commentedRepository `json:"repository"`
}

// commentedRepository is where a comment was left, as both account-wide comment
// walks read it.
//
// Whether it is private travels with the comment for the reason it does on
// gh_external_contribution: the walks are authenticated and see private
// repositories beside public ones, and `own` does not tell them apart, since
// the account's own repositories can be private or public and an
// organisation's are not the account's own at all.
// Measured on 2026-09-26: one of the newest hundred issue comments sits in a
// private repository, and asking costs nothing, rateLimit.cost 1 a page for
// all three walks with it and without it.
type commentedRepository struct {
	NameWithOwner string `json:"nameWithOwner"`
	IsPrivate     bool   `json:"isPrivate"`
	// DatabaseID is asked by the discussion comment walks only: see
	// withRepoID. Zero on an issue comment, whose query does not ask it.
	DatabaseID int64 `json:"databaseId"`
}

// issueComments records every comment the account left on an issue or a pull
// request, anywhere.
//
// The REST shape of this is one call per repository and sees only the ones
// swept. `viewer` is one call, costs one point, and includes the repositories
// the account does not own, which is where most of them are.
//
// Read from the end, for the reason discussionComments gives: the connection
// lists oldest first (measured on 2026-09-12, first: 3 of 706 answered the
// three of 2020), so a sweep reading its one page from the front wrote the
// same hundred comments of 2020 and 2021 on every pass and never the one
// left this morning.
func (o Outbound) issueComments(ctx context.Context, c *ghapi.Client, _ time.Time) ([]sink.Point, error) {
	var points []sink.Point
	before, last := "", 100
	most := o.Walk.limit(1)
	for page := 1; page <= most; page++ {
		var res struct {
			Viewer struct {
				Comments issueCommentConnection `json:"issueComments"`
			} `json:"viewer"`
		}
		vars := map[string]any{"last": last}
		if before != "" {
			vars["before"] = before
		}
		if err := c.GraphQL(ctx, issueCommentsQuery, vars, &res); err != nil {
			if n := smallerPage(err, last); n > 0 {
				last = n
				page--
				continue
			}
			return points, err
		}
		cs := res.Viewer.Comments
		for _, n := range cs.Nodes {
			repo := n.Issue.Repository.NameWithOwner
			points = append(points, sink.Point{
				Measurement: "gh_issue_comment",
				Tags: merge(fullNameTags(repo), map[string]string{
					"user":   o.Login,
					"own":    boolTag(isOwn(repo, o.Login)),
					"number": strconv.Itoa(n.Issue.Number),
				}),
				Fields: map[string]any{
					"comments": 1, "url": n.URL, "private": n.Issue.Repository.IsPrivate,
				},
				Time: n.CreatedAt,
			})
		}
		if !cs.PageInfo.HasPreviousPage || len(cs.Nodes) == 0 || o.Walk.past(cs.Nodes[0].CreatedAt) {
			break
		}
		before = cs.PageInfo.StartCursor
	}
	return points, nil
}

// isOwn reports whether a full name belongs to the account being collected.
// The comment left in one's own repository and the one left in a stranger's
// are different facts, and only the second is invisible everywhere else.
func isOwn(fullName, login string) bool {
	owner, _, ok := strings.Cut(fullName, "/")
	return ok && strings.EqualFold(owner, login)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// starredConnection is a page of viewer.starredRepositories. The star's own
// date hangs on the edge rather than on the repository, which is why this is
// read as edges.
type starredConnection struct {
	PageInfo pageInfo      `json:"pageInfo"`
	Edges    []starredEdge `json:"edges"`
}

// starredEdge is one star the account gave: when it was given, and to what.
type starredEdge struct {
	StarredAt time.Time         `json:"starredAt"`
	Node      starredRepository `json:"node"`
}

// starredRepository is as much of a starred repository as the row says: what
// it is called and its id, how many stars it has, and what it is written in.
type starredRepository struct {
	NameWithOwner string `json:"nameWithOwner"`
	DatabaseID    int64  `json:"databaseId"`
	Stars         int    `json:"stargazerCount"`
	Language      *struct {
		Name string `json:"name"`
	} `json:"primaryLanguage"`
}

// starred reads the stars the account gave, a page of a hundred per point,
// as far as the walk allows: five pages on a sweep, everything on a backfill.
func (o Outbound) starred(ctx context.Context, c *ghapi.Client) ([]sink.Point, error) {
	var points []sink.Point
	after, first := "", 100
	most := o.Walk.limit(5)
	for page := 1; page <= most; page++ {
		var res struct {
			Viewer struct {
				Starred starredConnection `json:"starredRepositories"`
			} `json:"viewer"`
		}
		vars := map[string]any{"first": first}
		if after != "" {
			vars["after"] = after
		}
		if err := c.GraphQL(ctx, starredQuery, vars, &res); err != nil {
			if n := smallerPage(err, first); n > 0 {
				first = n
				page--
				continue
			}
			if isSkippableGraphQL(err) {
				break
			}
			return points, err
		}
		st := res.Viewer.Starred
		for i := range st.Edges {
			s := &st.Edges[i]
			language := ""
			if s.Node.Language != nil {
				language = s.Node.Language.Name
			}
			points = append(points, sink.Point{
				Measurement: "gh_star_given",
				Tags:        merge(fullNameTags(s.Node.NameWithOwner), map[string]string{"user": o.Login}),
				// The starred repository's language and stars are as last
				// read, not as they were at the star: GitHub keeps no history
				// of either, and no store but SQL could join a row stamped
				// now onto a star dated in the past. So both are fields,
				// rewritten in place for the newest stars each pass. Until
				// 2.10.0 the language was a tag, and a language GitHub
				// detected again made the star two rows at one instant
				// (measured 2026-12-08: 3 of 98 starred repositories).
				// A repository GitHub detects no language in answers null,
				// 9 of 93 on 2026-09-10, written as (none) so that a panel
				// grouping by it names the group.
				Fields: withRepoID(withURL(map[string]any{
					"stars": 1, "repo_stars": s.Node.Stars, "repo_language": orNone(language),
				}, githubPage(s.Node.NameWithOwner)), s.Node.DatabaseID),
				Time: s.StarredAt,
			})
		}
		if !st.PageInfo.HasNextPage || len(st.Edges) == 0 || o.Walk.past(st.Edges[len(st.Edges)-1].StarredAt) {
			break
		}
		after = st.PageInfo.EndCursor
	}
	return points, nil
}

// search walks one issue search scoped to other people's repositories.
//
// One GraphQL point a page, out of the same bucket as the rest of the sweep.
// The REST search API this came from has a budget of its own, thirty a
// minute, but a page of a hundred items there is a hundred bodies, users and
// label lists for the seven fields a row is made of, and never a 304: a
// contribution search was 100 KB uncompressed against 8 KB here.
//
// The order is asked for rather than left to GitHub, whose default is newest
// created first (measured on 2026-09-26: the same hundred, in the same order,
// as sort:created-desc).
//
// A closed state is read by when it last moved. Its row is written once, when
// the item closes, and what a sweep has to catch is the item that closed since
// the last one, which newest created first leaves behind as soon as the item
// is older than a page: measured on 2026-09-26, 53 of the first hundred of one
// account's closed issues by updated-desc had been opened before the oldest of
// the first hundred by creation and closed after it, one of them opened in
// 2014 and closed on 1 September 2026. So a sweep reads until a page ends past
// Moved, and a backfill until the pages run out or a page ends past Since; a
// page count alone would not do, since a hundred items that moved after one
// closed, a bot locking old threads or a relabel, carry it to a page nobody
// reads. Closing an item moves its updatedAt, so nothing after that page
// closed inside the bound: measured that day, closedAt was not after
// updatedAt on any of 1,000 merged pull requests, and on one of 373 closed
// unmerged, by a day in 2011. The order is the search index's copy of
// updatedAt and can lag the item's own by years (facebook/flow pull requests
// updated in 2019 sort among 2017), but a copy is never ahead of what it
// copies, so the bound errs towards a page more and never stops short.
//
// An open state is read whole on every sweep, by creation date. The cursor is
// an offset ("cursor:100"), so an order an item moves in whenever somebody
// comments can carry it from an unread page onto a read one and skip it for
// the day; newest created first moves an item only when one is opened or
// leaves the state.
//
// Every repository an item went to is recorded in upstream, by name, for the
// row upstreamPoints writes about it once the searches are done.
func (o Outbound) search(ctx context.Context, c *ghapi.Client, s outboundSearch, now time.Time,
	upstream map[string]upstreamRepository,
) ([]sink.Point, error) {
	walk := o.Walk
	if !o.Moved.IsZero() {
		walk = Walk{Pages: -1, Since: o.Moved}
	}
	order, most := "sort:updated-desc", walk.limit(1)
	if s.open {
		order, most = "sort:created-desc", Unbounded.limit(0)
	}
	vars := map[string]any{
		"query": fmt.Sprintf("%s author:%s %s %s", s.filter, o.Login, o.Collected.notIn(o.Login), order),
		"first": 100,
	}
	var points []sink.Point
	read := 0
	for page := 1; page <= most; page++ {
		var res outboundSearchPage
		if err := c.GraphQL(ctx, outboundSearchQuery, vars, &res); err != nil {
			// The page carries each item's repository, and from 2026-10-17
			// to 2026-11-16 the production proxy logged fifteen of these
			// searches answered with GitHub's timeout after 10.6 to 10.8 s,
			// each ending the family's pass as a failure.
			if n := smallerPage(err, pageSize(vars)); n > 0 {
				vars["first"] = n
				page--
				continue
			}
			return points, err
		}
		found := &res.Search
		for i := range found.Nodes {
			it := &found.Nodes[i]
			points = append(points, o.contribution(it, s, now))
			if name := it.Repository.NameWithOwner; name != "" {
				upstream[name] = it.Repository
			}
		}
		read += len(found.Nodes)
		if !found.PageInfo.HasNextPage {
			// The pages ran out before the count did, which is how GitHub's
			// cap looks from here: measured on 2026-09-26, 2,860 merged pull
			// requests answered ten pages of a hundred and then no next page.
			// Nothing fails, so this line is the only place it shows.
			if found.IssueCount > read {
				o.warn("outbound search read fewer items than it counts, GitHub serves a thousand at most",
					"kind", s.kind, "state", s.state, "count", found.IssueCount, "read", read)
			}
			break
		}
		if len(found.Nodes) == 0 || (!s.open && walk.past(found.Nodes[len(found.Nodes)-1].UpdatedAt)) {
			break
		}
		vars["after"] = found.PageInfo.EndCursor
	}
	return points, nil
}

// contribution is the row of one item of a search.
func (o Outbound) contribution(it *outboundItem, s outboundSearch, now time.Time) sink.Point {
	// Dated when it closed, or at the start of the day while it is still
	// open, so an open item rewrites one row a day instead of one an hour.
	stamp := now.UTC().Truncate(24 * time.Hour)
	if it.ClosedAt != nil {
		stamp = *it.ClosedAt
	}
	fields := withURL(map[string]any{
		"contributions": 1, "title": it.Title, "comments": it.Comments.TotalCount,
		"seconds_open": int(stamp.Sub(it.CreatedAt).Seconds()),
		// The search is authenticated, so an organisation's private
		// repository comes back beside the public ones, and this is what
		// tells a consumer which rows it must not show to anyone else. A
		// field, because a new tag would give every row already written a
		// second identity beside it.
		"private": it.Repository.IsPrivate,
	}, it.URL)
	withRepoID(fields, it.Repository.DatabaseID)
	if it.MergedAt != nil {
		fields["merged"] = 1
		fields["seconds_to_merge"] = int(it.MergedAt.Sub(it.CreatedAt).Seconds())
	}
	// The names gh_pull_request uses for the account's own pull requests, so
	// work here and work elsewhere are measured the same way.
	for name, n := range map[string]*int{
		"additions": it.Additions, "deletions": it.Deletions, "changed_files": it.ChangedFiles,
	} {
		if n != nil {
			fields[name] = *n
		}
	}
	return sink.Point{
		Measurement: "gh_external_contribution",
		Tags: merge(fullNameTags(it.Repository.NameWithOwner), map[string]string{
			"user":   o.Login,
			"number": strconv.Itoa(it.Number), "kind": s.kind, "state": s.state,
		}),
		Fields: fields,
		Time:   stamp,
	}
}

// upstreamPoints is one row per repository the searches reached, stamped at
// the sweep.
//
// The star count is what a reader weighs "merged into X" by, and the only
// other one in the store, gh_star_given.repo_stars, exists where the account
// happened to star the repository: measured on 2026-09-26, 2 of the 18 that
// hold this account's 33 merged pull requests. It is a measurement of its own
// rather than a field of gh_external_contribution because it is the
// repository as it stands now, and that row is dated when the item closed: a
// count that moves nearly every day would rewrite a row of the past each
// time, at the cost of a file in that row's old partition. Here a move is a
// row of today.
//
// A repository is read as often as a search reads an item in it. A closed
// search reads its first page on every sweep, and on this account none of the
// three holds more than a page (33, 11 and 19 items), so all 51 are here every
// hour; an account with more has the ones past that page refreshed when one
// of their items moves, or by a backfill.
func upstreamPoints(upstream map[string]upstreamRepository, now time.Time) []sink.Point {
	points := make([]sink.Point, 0, len(upstream))
	for _, name := range slices.Sorted(maps.Keys(upstream)) {
		r := upstream[name]
		fields := withRepoID(withURL(map[string]any{
			"stars": r.Stars, "forks": r.Forks, "private": r.IsPrivate,
		}, r.URL), r.DatabaseID)
		// A field: GitHub recomputes it as the code changes, so as a tag it
		// would open a second series for the repository the day it did.
		if r.Language != nil {
			setNonEmpty(fields, "language", r.Language.Name)
		}
		points = append(points, sink.Point{
			Measurement: "gh_upstream_repo",
			Tags:        fullNameTags(name),
			Fields:      fields,
			Time:        now,
		})
	}
	return points
}

// warn reports through Warn when there is one.
func (o Outbound) warn(msg string, args ...any) {
	if o.Warn != nil {
		o.Warn(msg, args...)
	}
}
