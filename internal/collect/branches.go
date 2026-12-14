package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Branches reads both kinds of ref of every repository: the live branch list,
// one row per branch carrying the age of its tip, and the tags of each
// repository that is not a fork, one row per tag dated when it was set.
//
// Nothing else answers "which branches were abandoned". GitHub's own branch
// list sorts by name and forgets, so a branch whose last commit is four months
// old looks exactly like one pushed this morning. Measured on this account on
// 2026-09-10: eighteen repositories, forty-nine branches, one of them
// (Cloudflare-DNS-Updater fix/prefer-local-ipv6-fallback) four months stale.
//
// Deliberately without `associatedPullRequests`. Asking each ref which pull
// requests point at it is the obvious way to separate an abandoned branch from
// one waiting for review, and it is exactly what makes the query expensive:
// measured, fourteen repositories cost 1 point without that connection and 14
// with it. The join belongs in the panel instead. It needs a head branch on
// gh_pull_request, which that measurement does not carry today; adding it
// there is one field on a query that is already being made.
type Branches struct {
	Repos []Repo
	// Batch is how many repositories go into one query. Zero means fourteen,
	// measured at cost 1 and under two seconds for the whole sweep, and at
	// cost 1 in 3.2 s with the tags beside the branches (2026-12-14).
	Batch int
	// Walk pages a repository's tags past the newest hundred, which only a
	// backfill asks for: a sweep reads the hundred newest by commit date of
	// each repository in the batch and rewrites the same rows.
	Walk Walk
}

// branchFragment asks for the refs unordered on purpose.
//
// `refs(orderBy: {field: TAG_COMMIT_DATE, direction: DESC})` answers 200 and
// does not order heads: measured, it returned main (2026-09-06) ahead of
// fix/csp-discard-yandex-metrika (2026-09-07). Sorting, when a reader wants
// it, happens in the panel over days_since_commit.
//
// first: 100 is the cap, and because the refs come back unordered the hundred
// that arrive are an arbitrary hundred: a repository with more heads than that
// can lose its default branch along with the rest, leaving it with no
// is_default=true row at all. gh_repo_total carries a `branches` field read
// from the same refPrefix, so the truncation is visible rather than silent.
// The largest repository on this account has five heads, measured 2026-09-10.
const branchFragment = `
fragment branchInventory on Repository {
  defaultBranchRef { name }
  refs(refPrefix: "refs/heads/", first: 100) {
    totalCount
    nodes { name target { ... on Commit { oid committedDate } } }
  }
}`

type branchInventory struct {
	// A repository with no commits at all has no default branch, so this is a
	// pointer: reading .Name off a value would report every branch as the
	// default when the field is absent.
	DefaultBranchRef *struct {
		Name string `json:"name"`
	} `json:"defaultBranchRef"`
	Refs struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			Name   string `json:"name"`
			Target struct {
				OID           string    `json:"oid"`
				CommittedDate time.Time `json:"committedDate"`
			} `json:"target"`
		} `json:"nodes"`
	} `json:"refs"`
	// URL and Tags are asked only of a repository that is not a fork, and
	// stay empty for one.
	URL  string         `json:"url"`
	Tags *tagConnection `json:"tags"`
}

// tagFragment asks for the tags newest first by the date of the commit each
// points at, which is the one order refs take for tags (it does not order
// heads, above). A sweep reads the newest hundred of each repository; no
// repository of this account was near a hundred on 2026-12-14
// (gitlab-mcp-server held 65 of the 254 tags of the 23 repositories that are
// not forks), so a tag GitHub orders past its repository's newest hundred, a
// lightweight tag set today on an older commit among them, is read only by a
// backfill. The order is not exact either: kubernetes/kubernetes listed
// v1.36.4 (committed 2026-08-20T03:06:27Z) before v1.35.8 (15:16:14Z the same
// day), asked on 2026-12-14.
//
// A fork is not asked. Its tags are its upstream's history, as its default
// branch is: 1,227 of the 1,481 tags of the 73 repositories collected on
// 2026-12-14 were in forks.
const tagFragment = `
fragment tagInventory on Repository {
  url
  tags: refs(refPrefix: "refs/tags/", first: 100, orderBy: {field: TAG_COMMIT_DATE, direction: DESC}) { ...tagPage }
}`

// tagPageFragment is on the connection, so the batch and the backfill's page
// of one repository decode the same nodes.
const tagPageFragment = `
fragment tagPage on RefConnection {
  totalCount
  pageInfo { hasNextPage endCursor }
  nodes {
    name
    target {
      __typename oid
      ... on Commit { committedDate }
      ... on Tag { tagger { date } target { __typename oid ... on Commit { committedDate } } }
    }
  }
}`

// tagPageQuery is the backfill's next page of one repository's tags.
const tagPageQuery = `query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    tags: refs(refPrefix: "refs/tags/", first: $first, after: $after, orderBy: {field: TAG_COMMIT_DATE, direction: DESC}) { ...tagPage }
  }
}` + tagPageFragment

type tagConnection struct {
	TotalCount int       `json:"totalCount"`
	PageInfo   pageInfo  `json:"pageInfo"`
	Nodes      []tagNode `json:"nodes"`
}

type tagNode struct {
	Name   string `json:"name"`
	Target struct {
		Typename      string    `json:"__typename"`
		OID           string    `json:"oid"`
		CommittedDate time.Time `json:"committedDate"`
		// An annotated tag: the tag object, who made it and when, and what
		// it points at. A lightweight tag is the commit itself.
		Tagger *struct {
			Date time.Time `json:"date"`
		} `json:"tagger"`
		Target *struct {
			Typename      string    `json:"__typename"`
			OID           string    `json:"oid"`
			CommittedDate time.Time `json:"committedDate"`
		} `json:"target"`
	} `json:"target"`
}

// commit is the commit a tag points at and that commit's date, empty for a tag
// of a tree, a blob or another tag, which name no commit of the history.
func (n *tagNode) commit() (string, time.Time) {
	switch n.Target.Typename {
	case "Commit":
		return n.Target.OID, n.Target.CommittedDate
	case "Tag":
		if t := n.Target.Target; t != nil && t.Typename == "Commit" {
			return t.OID, t.CommittedDate
		}
	}
	return "", time.Time{}
}

// tagPoints renders one row per tag, dated when the tag was set.
//
// An annotated tag carries that date, its tagger's, normalised to UTC: GitHub
// answers it in the tagger's own offset ("2026-12-10T00:47:35+01:00" for
// v2.11.0 of this project). A lightweight tag is a bare name for a commit and
// GitHub keeps no date for it at all, so it is dated at its commit's
// committedDate, the nearest date there is; an annotated tag without a tagger
// date, which git allows, falls back to the same. A tag moved to another commit
// has a new tagger date, or a new commit's, and so is a new row where it was
// set again, while its old row stays where it was: v2, the Action's major tag,
// becomes a row per release. So the newest row of a tag is where it was last
// set, except for a lightweight tag moved back to an older commit, whose new
// row is dated before the one it replaced; and a deleted tag's rows stay,
// since nothing GitHub answers says it went.
func tagPoints(repo Repo, repoURL string, nodes []tagNode) []sink.Point {
	base := repoTags(repo.Owner, repo.Name)
	points := make([]sink.Point, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		oid, committed := n.commit()
		if n.Name == "" || oid == "" {
			continue
		}
		at := committed
		annotated := n.Target.Typename == "Tag"
		if annotated && n.Target.Tagger != nil && !n.Target.Tagger.Date.IsZero() {
			at = n.Target.Tagger.Date
		}
		if at.IsZero() {
			continue
		}
		// The release page of the tag, which GitHub serves for a tag with no
		// release too, under the repository's own address so that it follows
		// a GitHub Enterprise Server's host.
		page := pageURL(repoURL, append([]string{"releases", "tag"}, escapedSegments(n.Name)...)...)
		points = append(points, sink.Point{
			Measurement: "gh_tag",
			Tags:        merge(base, map[string]string{"tag": n.Name}),
			Fields: withURL(map[string]any{
				"tags":      1,
				"annotated": annotated,
				"commit":    oid,
			}, page),
			Time: at.UTC(),
		})
	}
	return points
}

func (b Branches) Collect(ctx context.Context, c *ghapi.Client, now time.Time) ([]sink.Point, error) {
	if len(b.Repos) == 0 {
		return nil, nil
	}
	size := b.Batch
	if size <= 0 {
		size = 14
	}
	day := now.UTC().Truncate(24 * time.Hour)
	var points []sink.Point
	var failed error

	for start := 0; start < len(b.Repos); start += size {
		end := min(start+size, len(b.Repos))
		batch := b.Repos[start:end]

		var res map[string]json.RawMessage
		if graphQLErr := c.GraphQL(ctx, branchQuery(batch), nil, &res); graphQLErr != nil {
			// A batch the gateway gave up on, or GitHub answered with its
			// resource limit, is halved as aliasBatch halves one. A
			// repository it still refuses alone has no smaller query left,
			// and is a failure rather than a repository with no branches.
			tooLarge := askedTooMuch(graphQLErr)
			if tooLarge && len(batch) == 1 || !tooLarge && !isSkippableGraphQL(graphQLErr) {
				failed = errors.Join(failed, graphQLErr)
				continue
			}
			// One repository renamed away takes the whole batch with it: the
			// gateway answers 200 with the data of the other thirteen and a
			// NOT_FOUND in the errors array, and the client reports the error
			// rather than the partial data. Halving isolates the one that
			// went and keeps the rest, at one point per extra query.
			if len(batch) > 1 {
				half, err := Branches{Repos: batch, Batch: len(batch) / 2, Walk: b.Walk}.Collect(ctx, c, now)
				points = append(points, half...)
				failed = errors.Join(failed, err)
			}
			continue
		}
		for i, repo := range batch {
			raw, ok := res[fmt.Sprintf("r%d", i)]
			if !ok || string(raw) == "null" {
				continue
			}
			var inv branchInventory
			if err := json.Unmarshal(raw, &inv); err != nil {
				continue
			}
			got, err := b.repoPoints(ctx, c, repo, &inv, now, day)
			points = append(points, got...)
			failed = errors.Join(failed, err)
		}
	}
	return points, failed
}

// repoPoints renders one repository's alias as its branch rows and, for a
// repository that is not a fork, its tag rows, paging the tags on where the
// walk wants more than the batch read.
func (b Branches) repoPoints(ctx context.Context, c *ghapi.Client, repo Repo, inv *branchInventory, now, day time.Time) ([]sink.Point, error) {
	points := inv.points(repo, now, day)
	if repo.Fork || inv.Tags == nil {
		return points, nil
	}
	points = append(points, tagPoints(repo, inv.URL, inv.Tags.Nodes)...)
	if !b.morePages(inv.Tags) {
		return points, nil
	}
	more, err := b.moreTags(ctx, c, repo, inv.URL, inv.Tags.PageInfo.EndCursor)
	return append(points, more...), err
}

// branchQuery asks every repository of the batch for its branches, and each
// one that is not a fork for its tags too. The tag fragment is written only
// when an alias spreads it, since GraphQL refuses a query that defines a
// fragment it never uses.
func branchQuery(batch []Repo) string {
	var q strings.Builder
	q.WriteString("query {")
	tags := false
	for i, repo := range batch {
		selection := "...branchInventory"
		if !repo.Fork {
			selection += " ...tagInventory"
			tags = true
		}
		fmt.Fprintf(&q, " r%d: repository(owner: %q, name: %q) { %s }", i, repo.Owner, repo.Name, selection)
	}
	q.WriteString(" }")
	q.WriteString(branchFragment)
	if tags {
		q.WriteString(tagFragment)
		q.WriteString(tagPageFragment)
	}
	return q.String()
}

// morePages says whether a repository's tags go on past the page the batch
// read and the walk wants them: only a backfill does, and to the end of the
// tags whatever its Since. The tags come in the order of the commits they
// point at, and an annotated tag is dated when it was set, which can be any
// time after its commit, so no commit date on a page says that the pages
// after it hold no tag set inside the bound.
func (b Branches) morePages(tags *tagConnection) bool {
	return b.Walk.limit(1) > 1 && tags.PageInfo.HasNextPage && len(tags.Nodes) > 0
}

// moreTags pages one repository's tags on from the cursor the batch ended at,
// alone, so the other repositories of the batch are not asked again. A page
// GitHub gives up on is asked again smaller on the same cursor; one it still
// refuses at the smallest is a failure handed up with the rows read, never the
// end of the tags.
func (b Branches) moreTags(ctx context.Context, c *ghapi.Client, repo Repo, repoURL, after string) ([]sink.Point, error) {
	var points []sink.Point
	first := 100
	most := b.Walk.limit(1)
	for page := 2; page <= most && after != ""; page++ {
		var res struct {
			Repository *struct {
				Tags tagConnection `json:"tags"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": repo.Owner, "name": repo.Name, "first": first, "after": after}
		if err := c.GraphQL(ctx, tagPageQuery, vars, &res); err != nil {
			if n := smallerPage(err, first); n > 0 {
				first = n
				page--
				continue
			}
			if isSkippableGraphQL(err) {
				return points, nil
			}
			return points, err
		}
		if res.Repository == nil {
			return points, nil
		}
		tags := &res.Repository.Tags
		points = append(points, tagPoints(repo, repoURL, tags.Nodes)...)
		if !b.morePages(tags) {
			break
		}
		after = tags.PageInfo.EndCursor
	}
	return points, nil
}

// points renders one row per branch, stamped at the start of the UTC day.
//
// This is an inventory and not an event: the tip of a branch moves, and the
// branch itself is deleted when its pull request merges. Dating a row at the
// commit it happens to point at today would scatter the same branch across
// the year and make "how many branches are stale right now" unanswerable.
func (inv *branchInventory) points(repo Repo, now, day time.Time) []sink.Point {
	base := repoTags(repo.Owner, repo.Name)
	var def string
	if inv.DefaultBranchRef != nil {
		def = inv.DefaultBranchRef.Name
	}
	var points []sink.Point
	for _, ref := range inv.Refs.Nodes {
		if ref.Name == "" {
			continue
		}
		// The name is what makes this a per-item measurement, the same reason
		// gh_pull_request tags its number: with the name in a field, every
		// branch of a repository shares one series and one timestamp, and the
		// four branches of jmrp.io would be stored as one row that the last
		// one read overwrites. The audit asked for a field to keep the
		// cardinality of dependabot/* branches down, which is a real cost,
		// but it is the cost of storing the thing at all.
		fields := map[string]any{"branches": 1}
		if ref.Target.OID != "" {
			fields["oid"] = ref.Target.OID
		}
		if !ref.Target.CommittedDate.IsZero() {
			fields["days_since_commit"] = int(now.Sub(ref.Target.CommittedDate).Hours() / 24)
		}
		points = append(points, sink.Point{
			Measurement: "gh_branch",
			Tags: merge(base, map[string]string{
				"branch":     ref.Name,
				"is_default": boolTag(def != "" && ref.Name == def),
			}),
			Fields: fields,
			Time:   day,
		})
	}
	return points
}
