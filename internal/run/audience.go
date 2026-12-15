package run

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// audience is the batched half of the stars and forks families. For stars it
// is the newest hundred of the list for every repository already walked, one
// GraphQL point per ten repositories instead of one REST round trip per
// repository, and nothing on a backfill, which walks the REST lists page by
// page. For forks it is GraphQL's list of every repository asked, which is the
// list GitHub's count follows, kept for the walks to compare the REST list
// with; it writes nothing itself.
func (r *Runner) audience(ctx context.Context, family string, now time.Time) ([]sink.Point, error) {
	if family == "forks" {
		r.forkCounted = map[string]collect.ForkCount{}
		a := collect.Audience{Repos: r.forkRepos(), Forks: true, Counted: func(repo collect.Repo, list collect.ForkCount) {
			r.forkCounted[heldKey(repo)] = list
		}}
		return a.Collect(ctx, r.API, now)
	}
	return collect.Audience{Repos: r.batchedRepos(family), Stars: true}.Collect(ctx, r.API, now)
}

// forkRepos is the repositories the forks family asks about: every one whose
// listing counts a fork, and every one with forks remembered, so that the
// deletion of a repository's last fork is still seen. On 2026-12-14 that was
// eight of the 73 repositories collected, one GraphQL point a pass where the
// batch asked all 73 for eight.
func (r *Runner) forkRepos() []collect.Repo {
	var repos []collect.Repo
	for _, repo := range r.repos {
		if r.asksForks(repo) {
			repos = append(repos, repo)
		}
	}
	return repos
}

// asksForks reports whether the forks family asks about repo.
func (r *Runner) asksForks(repo collect.Repo) bool {
	if repo.Forks > 0 {
		return true
	}
	_, remembered := r.forkList(repo)
	return remembered
}

// forkList is what the state file remembers of a repository's forks. Kept
// under its name before its id was known, it moves under the id first, so a
// rename after that does not leave it behind.
func (r *Runner) forkList(repo collect.Repo) (collect.ForkList, bool) {
	if r.State.ForkLists == nil {
		r.State.ForkLists = map[string]collect.ForkList{}
	}
	key := heldKey(repo)
	if byName, ok := r.State.ForkLists[repo.FullName]; ok && key != repo.FullName {
		delete(r.State.ForkLists, repo.FullName)
		r.State.ForkLists[key] = byName
	}
	list, ok := r.State.ForkLists[key]
	return list, ok
}

// forksOwed reports whether a repository the forks family asks about has no
// fork list on record and has not been asked by this process, which makes the
// family due whatever its cadence: the first sweep after upgrading, and a
// repository newly collected or newly forked, write listed at once rather
// than at the next turn of twelve hours. Until a fork row carries listed, the
// SQL panels, which count only listed forks, leave that fork out; they read
// the column through a union by name (forksRead), so a table no row of which
// carries it yet answers, counting none.
func (r *Runner) forksOwed() bool {
	for _, repo := range r.repos {
		if repo.Forks == 0 || r.forkTried[heldKey(repo)] {
			continue
		}
		if _, remembered := r.forkList(repo); !remembered {
			return true
		}
	}
	return false
}

// forks is the per-repository half of the forks family: the REST list read
// beside what the batch read of GraphQL's, every fork either holds written
// with whether GitHub counts it, and the forks remembered that neither holds
// written once as gone.
//
// A repository the batch did not answer for writes nothing: a fork row
// without hidden would take the field out of its Elasticsearch document. When
// the batch failed it has been counted already, against every repository or
// as the one thing that failed, so it is not counted again here; when it did
// not, the repository answered null, which is a repository gone.
func (r *Runner) forks(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	if !r.asksForks(repo) {
		return nil, nil
	}
	key := heldKey(repo)
	if r.forkTried == nil {
		r.forkTried = map[string]bool{}
	}
	r.forkTried[key] = true
	counted, answered := r.forkCounted[key]
	if !answered {
		return nil, nil
	}
	list, _ := r.forkList(repo)
	pass, err := collect.Forks{Walk: r.walk(), Counted: &counted, Memory: list.Forks}.Read(ctx, r.API, repo, now)
	if err != nil {
		// The memory stays as it was: a list read in part says nothing of a
		// fork it does not hold.
		return pass.Points, err
	}
	// Kept at once, since remembering a fork claims nothing about a store.
	// A list not read to its end leaves the memory as it was, and is still
	// on record, which is what stops forksOwed asking about it again.
	if pass.Whole {
		list.Forks = pass.Memory
	}
	list.Read = now
	r.State.ForkLists[key] = list
	if len(pass.Gone) > 0 {
		// A fork written as gone leaves the memory only once every sink took
		// that row, so one a sink refused is written as gone again.
		gone := pass.Gone
		r.goneForks = append(r.goneForks, pendingMark{repo: repo.FullName, apply: func() { r.forgetForks(key, gone) }})
	}
	return pass.Points, nil
}

// settleGoneForks forgets the gone forks whose rows were delivered, for repo,
// or for every repository when repo is empty, and keeps the rest remembered.
//
// Not a mark of later: the day after which a refused family is marked as run
// whatever its sinks say does not apply here. The memory is the only record
// that a fork was there, so a fork forgotten before its gone row reached a
// store is counted there for good, which a store down for more than a day
// would otherwise get. Kept, it costs that fork's row in every pass until the
// store takes it, and the ledger sends it only to the stores that lack it.
func (r *Runner) settleGoneForks(repo string, delivered bool) {
	kept := r.goneForks[:0]
	for _, m := range r.goneForks {
		switch {
		case repo != "" && m.repo != repo:
			kept = append(kept, m)
		case delivered:
			m.apply()
		}
	}
	r.goneForks = kept
}

// forgetForks takes the forks given out of a repository's memory, by who made
// each and when, which is what the row is keyed by.
func (r *Runner) forgetForks(key string, gone []collect.ForkSeen) {
	list, ok := r.State.ForkLists[key]
	if !ok {
		return
	}
	list.Forks = slices.DeleteFunc(slices.Clone(list.Forks), func(f collect.ForkSeen) bool {
		return slices.ContainsFunc(gone, f.Same)
	})
	r.State.ForkLists[key] = list
}

// audienceWalk is the per-repository half of the same two families: the REST
// walk of the list, for the repositories the batch does not serve, and for
// stars the daily star history of every repository, served by the batch or
// not.
//
// The history is read everywhere because it is where the dated star counts
// come from. Since July 2026 GitHub gives the stargazer list only to a
// repository's admins and collaborators, so a repository the token merely
// reads answers the list with a 404 and the batch with an empty connection,
// and its stars would be in no dated count at all. The history answers
// anyone who can read the repository, and it costs one request a sweep, most
// of them a 304 that GitHub does not charge.
func (r *Runner) audienceWalk(ctx context.Context, family string, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	if family == "forks" {
		return r.forks(ctx, repo, now)
	}
	// Asked once, before the walk: MarkSeen below changes the answer.
	rest := r.walksInREST(family, repo)
	var list []sink.Point
	var listErr error
	if rest {
		// The full paginated walk happens the first time a repository is seen,
		// and in a backfill; an ordinary sweep of a repository already walked
		// reads the newest hundred through the batch instead. Recorded only
		// once the walk returned no error, so one that failed part way is
		// walked whole again by the next sweep, as starHistory does for the
		// history.
		//
		// A backfill walks a recorded repository whole as well. Before 2.5.1 a
		// first walk that failed recorded the repository all the same, and a
		// backfill read its list by page one and the last, so nothing ever
		// reached the stars in between; walking every list whole is what a
		// backfill is asked for, and the only way to get those back.
		full := r.State.FirstSight(repo.FullName)
		list, listErr = collect.Stargazers{Full: full || r.Backfill}.Collect(ctx, r.API, repo, now)
		if full && listErr == nil {
			// And once its rows are delivered, since no sweep walks it again:
			// see later.
			r.later(repo.FullName, func() { r.State.MarkSeen(repo.FullName, now) })
		}
	}
	history, historyErr := r.starHistory(ctx, repo, now)
	if historyErr != nil && !rest && r.batchFailed(family) && !rateLimited(historyErr) {
		// This sweep's batch failed and collectFamily has counted it already,
		// against every repository it served or as the one thing that failed
		// when some of them answered. Returning this error would count the
		// same repository a second time, and a family whose one repository
		// failed twice reads as one where not every repository failed: it
		// would be marked as run with nothing collected. So it is reported
		// here, the way collectFamily reports it, and not counted again. A
		// spent budget is the exception, because collectFamily stops the
		// family on it and has to see it to do so.
		r.Log.Error("collector failed", "family", family, "repo", repo.FullName, "err", historyErr)
		r.noteRepoFailure(family, repo, historyErr)
		historyErr = nil
	}
	// Both halves' rows whichever of them failed: the list's rows are not made
	// untrue by the history failing, nor the other way round, and
	// collectFamily keeps whatever a repository gathered beside its error.
	return append(list, history...), errors.Join(listErr, historyErr)
}

// starHistory reads one repository's daily star history: back to its first
// week the first time, and after that the newest page on a sweep and back to
// BackfillSince on a backfill. The whole walk is recorded only once it reached
// the end of the history, so one cut short is walked whole again by the next
// sweep instead of leaving the older weeks unread until a backfill. Cut short
// is a 502 and it is also an answer that there is nothing here: a 403 past
// page one is a secondary limit that came without its headers, and a 404 on
// page one is what every repository answers on a GitHub Enterprise Server
// that does not serve the history. Walking such a repository whole again
// costs the one request a sweep makes of it anyway.
func (r *Runner) starHistory(ctx context.Context, repo collect.Repo, now time.Time) ([]sink.Point, error) {
	walk, whole := r.walk(), r.State.HistoryDue(repo.FullName)
	if whole {
		walk = collect.Unbounded
	}
	points, complete, err := collect.StarHistory{Walk: walk}.Read(ctx, r.API, repo, now)
	if whole && complete {
		// Once its rows are delivered as well: see later.
		r.later(repo.FullName, func() { r.State.MarkHistory(repo.FullName, now) })
	}
	return points, err
}

// batchFailed reports whether this sweep's batch of family has failed, which
// collectFamily records on the family's own row before it walks a single
// repository, and nothing else records there until the walk is over.
func (r *Runner) batchFailed(family string) bool {
	run := r.health.runs[family]
	return run != nil && run.Err != nil
}

// rateLimited reports whether err is the budget running out.
func rateLimited(err error) bool {
	_, limited := errors.AsType[*ghapi.RateLimitedError](err)
	return limited
}

// walksInREST reports whether this sweep reads a repository's star list page
// by page through REST rather than in the batch, which only serves the newest
// hundred: a backfill always, since it reads every page of every list,
// recorded or not; and a repository whose full walk of the list has not come
// back yet, which is read whole once, and again after a first walk that
// failed. The forks family reads every fork list through REST and asks this
// nothing.
func (r *Runner) walksInREST(family string, repo collect.Repo) bool {
	if r.Backfill {
		return true
	}
	return family == "stars" && r.State.FirstSight(repo.FullName)
}

// batchedRepos is the repositories the stars batch serves this sweep: every
// one whose list the REST walk is not reading.
func (r *Runner) batchedRepos(family string) []collect.Repo {
	var repos []collect.Repo
	for _, repo := range r.repos {
		if !r.walksInREST(family, repo) {
			repos = append(repos, repo)
		}
	}
	return repos
}

// batched reports how many repositories a failed batch of family took with
// it: every one of them for a family that collects nowhere else, the ones
// the batch was serving for stars, every one this pass covers for forks, and
// none for a family whose per-repository part reads the same thing again. It
// is what collectFamily counts as failed when the batch fails, so a sweep in
// which the batch was the whole family is left unmarked the way a family that
// failed on every repository is.
//
// Stars still counts the repositories it served although each of them also
// has its daily history read, because the names of their newest stars are
// what the batch reads and nothing else does; a history that then fails for
// one of them is kept from counting it twice by audienceWalk.
//
// Forks counts every repository the pass covers, not only the ones it asks:
// without the batch no repository writes a fork row, and the ones not asked
// had nothing to write, so a batch that answered for none is a pass that did
// nothing, which is how it read before the batch asked only the repositories
// with forks.
func (r *Runner) batched(family string) int {
	switch {
	case batchOnlyFamilies[family]:
		return len(r.repos)
	case family == "forks":
		return r.reposToCover(family)
	case family == "stars":
		return len(r.batchedRepos(family))
	}
	return 0
}
