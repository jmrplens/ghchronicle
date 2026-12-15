package collect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// maxContributionRepos is the most repositories GraphQL lists in one
// window's breakdown, and the most it accepts as maxRepositories. Past it the
// least active repositories of the window are left out without an error: 74
// answered for 2026 on 2026-12-14, so the ceiling is near.
const maxContributionRepos = 100

// commitPagesMost bounds the pages of commit days read past a window's first:
// a year is 366 days, three more pages of a hundred, and six still reach its
// end when a timeout has halved the page to fifty.
const commitPagesMost = 6

// createdPagesMost bounds the pages of repositories created read past a
// window's first: 63 in 2026 is the most measured, so a second page has never
// been asked of GitHub, and a thousand creations in a year is past any account
// this was written for.
const createdPagesMost = 10

// commitPagesQuery is the next page of every repository's commit days in a
// window, after the first page that the account or the history query asked.
//
// The cursor of a repository's days is an offset, base64 of the count of
// days before it, and every repository of the window shares it: on
// 2026-12-14 the first page of the trailing year ended at "MTAw" ("100") for
// all five repositories with more, and asked again after it each answered
// its own days 101 to 200, or none. So one page asks the next hundred of every
// repository at once, at one point, and only a repository that had more is
// read from it. That is measured, not documented, which is why
// moreCommitDays stops on two cursors that disagree rather than pick one.
//
// It is named so a fake can tell it from the history query, which asks the
// same field of the same range.
var commitPagesQuery = partedQuery{
	name: "commitPages",
	decls: map[string]string{
		"login": gqlString, "from": gqlDateTime, "to": gqlDateTime, "after": "String", "first": "Int!",
	},
	open:   "  user(login: $login) {\n    contributionsCollection(from: $from, to: $to) {",
	close:  "    }\n  }",
	shared: []string{"login", "from", "to", "after", "first"},
	parts: []queryPart{{selection: `      commitContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner isPrivate }
        contributions(first: $first, after: $after) {
          totalCount
          pageInfo { hasNextPage endCursor }
          nodes { occurredAt commitCount }
        }
      }`}},
}

// createdPagesQuery is the next page of the repositories created in a
// window, by the same kind of cursor.
var createdPagesQuery = partedQuery{
	name: "createdPages",
	decls: map[string]string{
		"login": gqlString, "from": gqlDateTime, "to": gqlDateTime, "after": "String", "first": "Int!",
	},
	open:   "  user(login: $login) {\n    contributionsCollection(from: $from, to: $to) {",
	close:  "    }\n  }",
	shared: []string{"login", "from", "to", "after", "first"},
	parts: []queryPart{{selection: `      repositoryContributions(first: $first, after: $after) {
        totalCount
        pageInfo { hasNextPage endCursor }
        nodes { occurredAt repository { nameWithOwner isFork isPrivate } }
      }`}},
}

// windowVars is the variables of a page of the window from to to.
func windowVars(login string, from, to time.Time, after string, first int) map[string]any {
	vars := map[string]any{
		"login": login, "from": from.UTC().Format(time.RFC3339), "to": to.UTC().Format(time.RFC3339),
		"first": first, "after": nil,
	}
	if after != "" {
		vars["after"] = after
	}
	return vars
}

// commitPage is one page of the window's commit days after the cursor, at
// first days a repository or fewer: a page GitHub gives up on is asked again
// smaller on the same cursor, which an offset is valid at whatever the size.
// It answers the size the page was read at, for the next page to start from.
func commitPage(ctx context.Context, c *ghapi.Client, login string, from, to time.Time, after string, first int) (commitContributionRepos, int, error) {
	for {
		var res struct {
			User struct {
				Contributions struct {
					ByRepository commitContributionRepos `json:"commitContributionsByRepository"`
				} `json:"contributionsCollection"`
			} `json:"user"`
		}
		err := commitPagesQuery.ask(ctx, c, windowVars(login, from, to, after, first), &res)
		if err == nil {
			return res.User.Contributions.ByRepository, first, nil
		}
		smaller := smallerPage(err, first)
		if smaller == 0 {
			return nil, first, err
		}
		first = smaller
	}
}

// sharedCursor is the cursor every repository with more days names, and
// whether any has more. Two that name different cursors are an error: the
// cursor being one offset for every repository is what was measured, and a
// page asked at a guessed one would write the wrong days to the right rows.
func sharedCursor(repos commitContributionRepos) (cursor string, more bool, err error) {
	for _, r := range repos {
		info := r.Contributions.PageInfo
		if !info.HasNextPage {
			continue
		}
		switch {
		case info.EndCursor == "":
			return "", true, fmt.Errorf("contribution pages: %s has more days and no cursor", r.Repository.NameWithOwner)
		case more && info.EndCursor != cursor:
			return "", true, fmt.Errorf("contribution pages: the cursors disagree, %q and %q (%s)",
				cursor, info.EndCursor, r.Repository.NameWithOwner)
		}
		cursor, more = info.EndCursor, true
	}
	return cursor, more, nil
}

// moreCommitDays reads the rest of every repository's commit days in the
// window from to to, after the first page in repos, and answers repos with
// every day read. A failure answers what was read with it: the rows are
// dated, so the next pass writes the days a failure left out, and
// commits_dated says how many until then.
func moreCommitDays(ctx context.Context, c *ghapi.Client, login string, from, to time.Time, repos commitContributionRepos) (commitContributionRepos, error) {
	repos = slices.Clone(repos)
	at := make(map[string]int, len(repos))
	for i, r := range repos {
		at[r.Repository.NameWithOwner] = i
	}
	first := 100
	for page := 0; ; page++ {
		cursor, more, err := sharedCursor(repos)
		if err != nil || !more {
			return repos, err
		}
		if page == commitPagesMost {
			return repos, fmt.Errorf("contribution pages: %d pages read past the first and more days to read", page)
		}
		next, size, err := commitPage(ctx, c, login, from, to, cursor, first)
		if err != nil {
			return repos, err
		}
		first = size
		read := map[string]bool{}
		for _, r := range next {
			i, known := at[r.Repository.NameWithOwner]
			if !known || !repos[i].Contributions.PageInfo.HasNextPage {
				continue
			}
			// A copy of the nodes rather than an append onto them: the
			// slice was cloned shallowly and its days still share the
			// caller's arrays.
			repos[i].Contributions.Nodes = slices.Concat(repos[i].Contributions.Nodes, r.Contributions.Nodes)
			repos[i].Contributions.PageInfo = r.Contributions.PageInfo
			read[r.Repository.NameWithOwner] = true
		}
		for _, r := range repos {
			if r.Contributions.PageInfo.HasNextPage && !read[r.Repository.NameWithOwner] {
				// Asking again would ask the same page for ever.
				return repos, fmt.Errorf("contribution pages: the page after %q did not list %s",
					cursor, r.Repository.NameWithOwner)
			}
		}
	}
}

// commitWindow is the window commitDaysOf reads, and the label a warning
// about it names it by.
type commitWindow struct {
	from, to time.Time
	label    string
}

// commitDaysOf is every repository's commit days in the window from to to,
// whose first page is first, as whichever query asked for it answered.
//
// repos is first with every day read, which is what gh_contribution_repo
// counts. When first names the hundred repositories GitHub lists at most, the
// window is asked again in halves, down to a month (splitCommitDays), and its
// days are taken from them, so that a repository the whole window left out
// still has its days dated: those come back in beyond, with no total, since
// the whole window's total of a repository it did not list is not known.
// warn is told, once per label.
func commitDaysOf(ctx context.Context, c *ghapi.Client, login string, w commitWindow, first commitContributionRepos,
	warn func(string, ...any),
) (repos, beyond commitContributionRepos, err error) {
	from, to, label := w.from, w.to, w.label
	if len(first) < maxContributionRepos {
		repos, err = moreCommitDays(ctx, c, login, from, to, first)
		return repos, nil, err
	}
	if warn != nil {
		warn("contribution breakdown at GitHub's 100 repositories; per-repository totals past it are missing",
			"window", label)
	}
	if !splittable(from, to) {
		repos, err = moreCommitDays(ctx, c, login, from, to, first)
		return repos, nil, err
	}
	days, err := splitCommitDays(ctx, c, login, from, to)
	byName := make(map[string]commitContributionRepo, len(days))
	for _, r := range days {
		byName[r.Repository.NameWithOwner] = r
	}
	repos = slices.Clone(first)
	listed := map[string]bool{}
	for i, r := range repos {
		name := r.Repository.NameWithOwner
		listed[name] = true
		repos[i].Contributions.Nodes = byName[name].Contributions.Nodes
		repos[i].Contributions.PageInfo = pageInfo{}
	}
	for _, r := range days {
		if !listed[r.Repository.NameWithOwner] {
			beyond = append(beyond, r)
		}
	}
	return repos, beyond, err
}

// splittable says whether a window is longer than a month, the shortest that
// is asked in halves.
func splittable(from, to time.Time) bool {
	return to.Sub(from) > 31*24*time.Hour
}

// splitCommitDays is every repository's commit days in the window, asked in
// two halves that meet at a UTC midnight, and each half in halves again while
// it still names a hundred repositories and is longer than a month.
//
// The halves do not overlap: asked on 2026-12-14 as the 1st to the 15th of
// November and the 16th to the 30th, the 32 repositories of the month had no
// day in both, and each repository's total and each day's count were the sum
// of the halves'. A day either half answers is the commits of that half, so a
// day both answered would be added up, never kept once.
func splitCommitDays(ctx context.Context, c *ghapi.Client, login string, from, to time.Time) (commitContributionRepos, error) {
	mid := from.Add(to.Sub(from) / 2).UTC().Truncate(24 * time.Hour)
	if !mid.After(from) {
		mid = from.Add(to.Sub(from) / 2)
	}
	var all commitContributionRepos
	var errs []error
	for _, half := range [][2]time.Time{{from, mid.Add(-time.Second)}, {mid, to}} {
		page, _, err := commitPage(ctx, c, login, half[0], half[1], "", 100)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var got commitContributionRepos
		if len(page) >= maxContributionRepos && splittable(half[0], half[1]) {
			got, err = splitCommitDays(ctx, c, login, half[0], half[1])
		} else {
			got, err = moreCommitDays(ctx, c, login, half[0], half[1], page)
		}
		all = addDays(all, got)
		errs = append(errs, err)
	}
	return all, errors.Join(errs...)
}

// addDays is the days of b added to those of a, repository by repository and
// day by day.
func addDays(a, b commitContributionRepos) commitContributionRepos {
	at := make(map[string]int, len(a))
	for i, r := range a {
		at[r.Repository.NameWithOwner] = i
	}
	for _, r := range b {
		r.Contributions.PageInfo = pageInfo{}
		i, seen := at[r.Repository.NameWithOwner]
		if !seen {
			at[r.Repository.NameWithOwner] = len(a)
			r.Contributions.Nodes = slices.Clone(r.Contributions.Nodes)
			a = append(a, r)
			continue
		}
		mine := &a[i].Contributions
		mine.TotalCount += r.Contributions.TotalCount
		day := make(map[string]int, len(mine.Nodes))
		for j, n := range mine.Nodes {
			day[n.OccurredAt] = j
		}
		for _, n := range r.Contributions.Nodes {
			if j, both := day[n.OccurredAt]; both {
				mine.Nodes[j].CommitCount += n.CommitCount
				continue
			}
			mine.Nodes = append(mine.Nodes, n)
		}
	}
	return a
}

// moreCreated reads the rest of the repositories created in the window, after
// the first page in created. A failure answers what was read with it.
func moreCreated(ctx context.Context, c *ghapi.Client, login string, from, to time.Time, created createdRepos) (createdRepos, error) {
	first := 100
	for page := 0; created.PageInfo.HasNextPage; page++ {
		if created.PageInfo.EndCursor == "" {
			return created, errors.New("repositories created: more to read and no cursor")
		}
		if page == createdPagesMost {
			return created, fmt.Errorf("repositories created: %d pages read past the first and more to read", page)
		}
		var res struct {
			User struct {
				Contributions struct {
					Created createdRepos `json:"repositoryContributions"`
				} `json:"contributionsCollection"`
			} `json:"user"`
		}
		err := createdPagesQuery.ask(ctx, c, windowVars(login, from, to, created.PageInfo.EndCursor, first), &res)
		if err != nil {
			if smaller := smallerPage(err, first); smaller > 0 {
				first = smaller
				page--
				continue
			}
			return created, err
		}
		next := res.User.Contributions.Created
		if next.PageInfo.HasNextPage && next.PageInfo.EndCursor == created.PageInfo.EndCursor {
			return created, fmt.Errorf("repositories created: the page after %q named the same cursor", created.PageInfo.EndCursor)
		}
		created.Nodes = slices.Concat(created.Nodes, next.Nodes)
		created.PageInfo = next.PageInfo
	}
	return created, nil
}

// trailingYear is the window the account asks its commit days and its
// creations of: the year to now, to the second, in UTC.
func trailingYear(now time.Time) (from, to time.Time) {
	to = now.UTC().Truncate(time.Second)
	return to.AddDate(-1, 0, 0), to
}
