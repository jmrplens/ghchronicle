package collect

import (
	"context"
	"errors"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Commits collects the commit history with its size and its signature.
//
// This is what replaces `stats/code_frequency`, which is not called: it
// answered 202 on every ask on 2026-09-07, and answers 200 since, once a 202
// has started the computation (measured 2026-12-14), but GraphQL gives lines
// added and removed per commit, which is the same number aggregated, and gives
// it attributed to an author and dated to the commit rather than to a week.
//
// The signature comes with it. Nothing else in the project records whether the
// history is signed, and it is one query either way.
//
// The REST list is not an alternative: it carries `verification` but not
// `stats`, so the sizes would cost one request per commit.
type Commits struct {
	// Since bounds the walk. A zero value means the last 100 commits.
	Since time.Time
	// First is how many commits to ask for, capped by GitHub at 100.
	First int
	// Walk pages further back through the history, fifty commits at a time,
	// or fewer once the gateway has given up on a page. One page is the
	// increment a sweep needs; a backfill walks it all, because without that
	// the lines-changed series begins on install day.
	Walk Walk
	// Author is the account's GraphQL node id, set for a fork: its default
	// branch is its upstream's history, synced in, and none of that is the
	// account's work. GitHub filters the history by author itself, so a fork
	// costs a page however long its upstream is: measured on 2026-11-17,
	// jmrplens/renovate's default branch held 27,158 commits and none by the
	// account. Empty reads every commit, which is a repository of its own.
	//
	// With an author the history is never read from before the repository
	// was created, which for a fork is when the account forked it. GitHub
	// filters by author by walking the history, so a whole history is a walk
	// of the upstream's: on 2026-11-17 the first page of six of
	// jmrplens/winget-pkgs took 9.3 s unbounded, and a backfill's walk of it
	// met the gateway's ten seconds at the smallest page, where bounded by the
	// fork's creation the same page took 3.0 s and held the same eleven
	// commits.
	Author string
	// Head, when not nil, is given the oid of the branch head this walk read
	// down from, once the walk has reached its end: the last page, or Since.
	// A walk that failed, that GitHub answered with nothing here, or that
	// stopped at the pages it was allowed leaves it alone, because the commits
	// past where it stopped were not read. It is the head GitHub answered this
	// walk with, and not the one another query named a moment before: a push
	// or a lagging replica between the two would otherwise record a head whose
	// commits nobody read. Every later page is of that same head, whose oid is
	// part of the cursor.
	Head *string
}

const commitsQuery = `
query($owner: String!, $name: String!, $first: Int!, $since: GitTimestamp, $after: String, $author: CommitAuthor) {
  repository(owner: $owner, name: $name) {
    defaultBranchRef {
      name
      target {
        oid
        ... on Commit {
          history(first: $first, since: $since, after: $after, author: $author) {
            totalCount
            pageInfo { hasNextPage endCursor }
            nodes {
              oid url committedDate additions deletions changedFilesIfAvailable
              messageHeadline
              author { name user { login } }
              signature { isValid state }
              associatedPullRequests(first: 1) { nodes { number } }
              statusCheckRollup {
                state
                contexts(first: 100) {
                  totalCount
                  nodes {
                    __typename
                    ... on CheckRun { name conclusion completedAt detailsUrl checkSuite { app { slug } } }
                    ... on StatusContext { context state createdAt targetUrl }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}`

// checkRollup is the gate state of one commit and the contexts behind it.
type checkRollup struct {
	State    string `json:"state"`
	Contexts struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			Typename    string     `json:"__typename"`
			Name        string     `json:"name"`
			Conclusion  string     `json:"conclusion"`
			CompletedAt *time.Time `json:"completedAt"`
			DetailsURL  string     `json:"detailsUrl"`
			TargetURL   string     `json:"targetUrl"`
			CheckSuite  checkSuite `json:"checkSuite"`
			Context     string     `json:"context"`
			State       string     `json:"state"`
			CreatedAt   *time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"contexts"`
}

// checkSuite is the suite a check run belongs to, read only for the app that
// ran it: nothing else in a context names the provider behind the check.
type checkSuite struct {
	App *struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

type commitRef struct {
	Name   string `json:"name"`
	Target struct {
		OID     string        `json:"oid"`
		History commitHistory `json:"history"`
	} `json:"target"`
}

// commitHistory is one page of a branch's history, newest first.
type commitHistory struct {
	TotalCount int      `json:"totalCount"`
	PageInfo   pageInfo `json:"pageInfo"`
	Nodes      []struct {
		OID             string       `json:"oid"`
		URL             string       `json:"url"`
		CommittedDate   time.Time    `json:"committedDate"`
		Additions       int          `json:"additions"`
		Deletions       int          `json:"deletions"`
		ChangedFiles    int          `json:"changedFilesIfAvailable"`
		MessageHeadline string       `json:"messageHeadline"`
		Author          commitAuthor `json:"author"`
		Signature       *struct {
			IsValid bool   `json:"isValid"`
			State   string `json:"state"`
		} `json:"signature"`
		AssociatedPullRequests struct {
			Nodes []struct {
				Number int `json:"number"`
			} `json:"nodes"`
		} `json:"associatedPullRequests"`
		StatusCheckRollup *checkRollup `json:"statusCheckRollup"`
	} `json:"nodes"`
}

// commitAuthor is who wrote a commit: the name git recorded, and the GitHub
// account GraphQL matched it to, which is absent for an email it knows nobody
// by.
type commitAuthor struct {
	Name string `json:"name"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (cm Commits) Collect(ctx context.Context, c *ghapi.Client, repo Repo, now time.Time) ([]sink.Point, error) {
	first := cm.First
	if first <= 0 || first > 100 {
		first = 100
	}
	// Each commit carries up to a hundred check contexts, which is what makes
	// the gate state free of extra requests and the page expensive. Measured:
	// fifty commits of a busy repository is 5,050 nodes and 3.8 seconds, and a
	// hundred would sit on the gateway's ten second ceiling.
	if first > 50 {
		first = 50
	}
	w := cm.Walk
	if w.Since.IsZero() {
		w.Since = cm.Since
	}
	base := repoTags(repo.Owner, repo.Name)
	var points []sink.Point
	after, head := "", ""
	// What the walk may read is counted in commits rather than in pages, so a
	// page halved below reads the span it was given in more requests: a sweep
	// asks one page, and at twenty-five that is two.
	for left := w.limit(1) * first; left > 0; {
		vars := cm.variables(repo, first, after)
		// A new value for every page. Decoded over the page before, a branch
		// deleted between the two, which GitHub answers with a null ref, would
		// leave that page and its cursor in place, and a walk with no page
		// limit would go round on it.
		var res struct {
			Repository struct {
				DefaultBranchRef commitRef `json:"defaultBranchRef"`
			} `json:"repository"`
		}
		if err := c.GraphQL(ctx, commitsQuery, vars, &res); err != nil {
			if _, tooLarge := errors.AsType[*ghapi.TooLargeError](err); tooLarge && first > 10 {
				// Same cursor, half the page, while it is larger than ten, as
				// the pull request walk does: fifty is asked again at 25, 12
				// and 6. The contexts of a busy repository's checks are what
				// outlast the gateway: the production proxy's log from
				// 2026-09-11 to 2026-09-29 holds twelve of this query's pages
				// answered with GitHub's timeout, all of fifty commits, in six
				// repositories, and each ended its walk as though the history
				// had run out. Measured on 2026-09-29 on the newest commits of
				// jmrplens/phonometry: fifty answered 502 after 10.9 s, and the
				// same page at twenty-five answered in 4.8 s, the next
				// twenty-five in 7.8 s and twelve in 3.9 s.
				first /= 2
				continue
			}
			// An empty repository has no default branch, which is not a
			// failure. A page the gateway still gives up on at the smallest
			// size the halving reaches, six from fifty, is, and so are a
			// spent budget and a canceled sweep: each is handed up with the
			// pages walked so far, which the runner writes, reports and keeps
			// out of a backfill's checkpoint.
			if isSkippableGraphQL(err) {
				return points, nil
			}
			return points, err
		}
		left -= first
		if after == "" {
			head = res.Repository.DefaultBranchRef.Target.OID
		}
		pts, next := commitPoints(res.Repository.DefaultBranchRef, base, PushReach(now))
		points = append(points, pts...)
		// The since argument already bounds the server side; this stops the
		// walk once a page has clearly gone past it, which saves the request.
		if next == "" || (len(pts) > 0 && w.past(pts[len(pts)-1].Time)) {
			if res.Repository.DefaultBranchRef.Target.OID == "" {
				// The branch went away between two pages, so what was behind
				// this one was not read.
				head = ""
			}
			cm.reached(head)
			break
		}
		after = next
	}
	return points, nil
}

// variables is what one page of the history is asked with.
func (cm Commits) variables(repo Repo, first int, after string) map[string]any {
	vars := map[string]any{"owner": repo.Owner, "name": repo.Name, "first": first}
	if cm.Author != "" {
		vars["author"] = map[string]any{"id": cm.Author}
	}
	if since := cm.floor(repo); !since.IsZero() {
		vars["since"] = since.UTC().Format(time.RFC3339)
	}
	if after != "" {
		vars["after"] = after
	}
	return vars
}

// reached hands the head of a walk that came to its end to whoever asked for
// it. An empty repository has none.
func (cm Commits) reached(head string) {
	if cm.Head != nil && head != "" {
		*cm.Head = head
	}
}

// floor is the earliest commit the history is read from: Since, or for a
// history filtered by author, the repository's creation if that is later.
func (cm Commits) floor(repo Repo) time.Time {
	if cm.Author != "" && repo.CreatedAt.After(cm.Since) {
		return repo.CreatedAt
	}
	return cm.Since
}

// PushReach is how far back the commits of a push are read: thirty days.
//
// history(since:) filters by when each commit was made, and GitHub dates no
// commit by its push, so the bound is a guess at how old a commit may be when
// it is pushed. Of the 295 commits of two repositories the two hour window
// missed in production between 2026-11-22 and 2026-12-02, half had waited under
// seven hours in one and under thirteen in the other; thirty days is what a
// first sweep reads, and it holds a branch that took a month to merge. A commit
// older than that when it reaches the default branch needs a backfill of
// commits.
//
// It is also how far back a commit GitHub answers without checks is written as
// gated by nothing: only a backfill reads further, and there no rollup is not
// a fact about the commit (see commitPoints).
func PushReach(now time.Time) time.Time { return now.AddDate(0, 0, -30) }

// commitPoints renders one page and returns the cursor of the next, or empty
// when the history ends. A commit made before reach that GitHub answers with
// no rollup is written without a gate.
func commitPoints(ref commitRef, base map[string]string, reach time.Time) (points []sink.Point, next string) {
	branch := ref.Name
	for i := range ref.Target.History.Nodes {
		cmt := &ref.Target.History.Nodes[i]
		// Who wrote it and on which branch it was read are fields, never
		// tags: GitHub matches a commit's email to an account after the
		// commit, so 3fa2df962b9d of jmrplens/gitlab-mcp-server was stored
		// once as bfs2021 and again as zgy, and a default branch renamed or
		// switched would have been a second row of every commit read again.
		author := cmt.Author.Name
		if cmt.Author.User != nil && cmt.Author.User.Login != "" {
			author = cmt.Author.User.Login
		}
		// An unsigned commit reports no signature at all, which is a different
		// fact from a signature that failed to verify.
		sigState := "unsigned"
		valid := false
		if cmt.Signature != nil {
			sigState, valid = cmt.Signature.State, cmt.Signature.IsValid
		}
		fields := map[string]any{
			"additions": cmt.Additions, "deletions": cmt.Deletions,
			"churn": cmt.Additions + cmt.Deletions, "changed_files": cmt.ChangedFiles,
			"commits": 1, "signed": valid, "oid": cmt.OID,
			"headline": cmt.MessageHeadline, "url": cmt.URL,
			"commit_author": author, "default_branch": branch,
		}
		if n := cmt.AssociatedPullRequests.Nodes; len(n) > 0 {
			fields["pull_request"] = n[0].Number
		}
		gateOf(fields, cmt.StatusCheckRollup, cmt.CommittedDate.Before(reach))
		sha := cmt.OID[:min(12, len(cmt.OID))]
		points = append(points, sink.Point{
			Measurement: "gh_commit",
			Tags: merge(base, map[string]string{
				// The hash is the identity of the fact. Two commits in the same
				// second by the same author would otherwise share a row.
				"sha":       sha,
				"signature": sigState,
			}),
			Fields: fields,
			Time:   cmt.CommittedDate,
		})
		points = append(points, commitCheckPoints(cmt.StatusCheckRollup, base, sha, cmt.CommittedDate)...)
	}
	if ref.Target.History.PageInfo.HasNextPage {
		return points, ref.Target.History.PageInfo.EndCursor
	}
	return points, ""
}

// gateOf writes whether the commit itself came out green. A workflow run that
// failed says one job failed; this says the gate did, which is the number a
// reader means by "how often is main red". A field and not a tag: the row is
// dated when the commit was made and the gate finishes later, so as the tag
// `checks` a commit seen PENDING by one sweep and FAILURE by the next was two
// rows at the same instant for ever. Under a new name so a database that
// already holds the tag column keeps accepting writes.
//
// A commit GitHub answers with no rollup is gated by nothing only while it is
// recent. GitHub forgets the checks of older commits: every gated commit
// production held from before March 2026, 34 of 34, answered no rollup and no
// check suite on 2026-12-14, exactly as a commit nothing ran on, while 81 of
// 81 sampled from 2026-03-31 to 2026-11-14 still answered one. So past the push
// reach, which only a backfill reads, no rollup writes none of the three
// fields, and a store that merges a row's fields keeps the gate it holds.
func gateOf(fields map[string]any, r *checkRollup, old bool) {
	switch {
	case r != nil:
		fields["gate"] = r.State
		fields["checks_total"] = r.Contexts.TotalCount
		fields["checks_failed"] = boolInt(r.State == "FAILURE")
	case !old:
		fields["gate"] = "none"
	}
}

// checkPoints records the checks that are not GitHub Actions.
//
// Everything Actions runs is already in gh_workflow_run and gh_workflow_job in
// far more detail. What is invisible today is everything else that gates a
// commit: on the account this was written against, SonarQubeCloud accounts for
// thirty seven of the sixteen hundred contexts on fifty commits, and Dependabot
// for one. Those are the ones worth a row, and they cost nothing extra: they
// arrive in the same query as the commit.
func commitCheckPoints(rollup *checkRollup, base map[string]string, sha string, committed time.Time) []sink.Point {
	if rollup == nil {
		return nil
	}
	var points []sink.Point
	for i := range rollup.Contexts.Nodes {
		ctx := &rollup.Contexts.Nodes[i]
		app, name, conclusion, stamp := "", ctx.Name, ctx.Conclusion, ctx.CompletedAt
		link := ctx.DetailsURL
		if ctx.Typename == "StatusContext" {
			link = ctx.TargetURL
			// A commit status rather than a check run: an older mechanism, and
			// the one integrations that predate the Checks API still use.
			app, name, conclusion, stamp = "status", ctx.Context, ctx.State, ctx.CreatedAt
		} else if ctx.CheckSuite.App != nil {
			app = ctx.CheckSuite.App.Slug
		}
		if app == "github-actions" || app == "" {
			continue // already collected, in more detail, by the actions family
		}
		when := committed
		if stamp != nil {
			when = *stamp
		}
		points = append(points, sink.Point{
			Measurement: "gh_commit_check",
			Tags: merge(base, map[string]string{
				"sha": sha, "app": app, "check": name, "conclusion": conclusion,
			}),
			Fields: map[string]any{
				"checks": 1, "failed": boolInt(conclusion == "FAILURE" || conclusion == "ERROR"),
				"url": link,
			},
			Time: when,
		})
	}
	return points
}
