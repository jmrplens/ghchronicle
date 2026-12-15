package collect

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// Filter says which repositories a sweep should touch.
type Filter struct {
	User            string
	Orgs            []string
	Repos           []string
	Exclude         []string
	IncludeForks    bool
	IncludeArchived bool
	IncludePrivate  bool
	// Former is every name a repository had before a rename a sweep found,
	// by its id, which the state file's renames hold. An exclude entry that
	// names a former name still excludes the repository: the entry was
	// written for the repository, and a rename is not the operator changing
	// their mind.
	Former map[int64][]string
	// Warn, when set, is told what the configuration names by a name GitHub
	// no longer gives the repository. The runner hands it warnOnce, so a
	// stale name is one line a process and not one per discovery.
	Warn func(msg string, args ...any)

	// holders is each name the listing gives a repository with an id, in
	// lower case, by that id: a former name another repository has now
	// is that one's, and an exclude entry naming it means that one.
	holders map[string]int64
}

// warn says msg through Warn when there is one.
func (f *Filter) warn(msg string, args ...any) {
	if f.Warn != nil {
		f.Warn(msg, args...)
	}
}

// repoKey is what tells one repository from another in a listing: its id
// when GitHub gave one, its name otherwise. By name alone, a repository the
// account owns and the configuration names by an old name was collected
// twice every sweep, once under each, and one named in another case than the
// listing's twice as well.
func repoKey(r Repo) string {
	if r.ID != 0 {
		return "id:" + strconv.FormatInt(r.ID, 10)
	}
	return "name:" + r.FullName
}

// Discovery is what one read of the listings found.
//
// Repos is what the sweep collects. Archived is the archived repositories the
// filter set aside and nothing else: each of them passed every other rule
// (exclusion, fork, visibility) and was dropped for being archived alone, so
// it is the set that `include_archived: true` would have added. The listing
// already says which repositories are archived, so keeping them here costs
// nothing, and it is what lets a sweep put the archive on record without
// collecting the repositories themselves: measured on this account, eighteen
// of fifty-four repositories are archived, seventeen of them with the fork
// rule applied, and the panel that lists them was an error for as long as
// the filter hid them from every collector.
type Discovery struct {
	Repos    []Repo
	Archived []Repo
	// Configured is, by id, each name in targets.repos that GitHub serves
	// under another and is collected under GitHub's. Up to 2.10.0 such a
	// repository was collected under the configured name, so that is where
	// its marks are when the state file has no id on record for it yet.
	Configured map[int64]string
}

// Discover lists the repositories to collect.
//
// Forks and archived repositories are excluded by default: a fork's traffic is
// almost always zero and an archived repository takes no more work, so walking
// them by default would spend most of the rate limit on rows that never move.
// What does still move on an archived one, its stars, forks and watchers, the
// totals family reads for every repository in Discovery.Archived instead.
func Discover(ctx context.Context, c *ghapi.Client, f *Filter) (Discovery, error) {
	// A copy, since what the listing holds is this discovery's and not the
	// caller's.
	filter := *f
	f = &filter
	seen := map[string]int{}
	aside := map[string]bool{}
	var out Discovery
	keep := func(r Repo, filtered bool) {
		key := repoKey(r)
		if i, dup := seen[key]; dup {
			// The listing collected it already, and the configuration names
			// it too, in another case: the configured spelling is the one
			// its rows have always carried, so it is the one kept.
			if !filtered && out.Repos[i].FullName != r.FullName && strings.EqualFold(out.Repos[i].FullName, r.FullName) {
				out.Repos[i].Owner, out.Repos[i].Name, out.Repos[i].FullName = r.Owner, r.Name, r.FullName
			}
			return
		}
		if filtered && !f.wants(r) {
			if f.archivedAside(r) && !aside[key] {
				aside[key] = true
				out.Archived = append(out.Archived, r)
			}
			return
		}
		seen[key] = len(out.Repos)
		out.Repos = append(out.Repos, r)
	}

	owned, err := f.ownedRepos(ctx, c)
	f.holders = make(map[string]int64, len(owned))
	for _, r := range owned {
		if r.ID != 0 {
			f.holders[strings.ToLower(r.FullName)] = r.ID
		}
	}
	for _, r := range owned {
		keep(r, true)
	}
	if err != nil {
		return out, err
	}

	// Explicitly named repositories are collected whatever the filters say:
	// naming one is the clearest possible statement of intent.
	named, configured, err := namedRepos(ctx, c, f.Repos, owned, f.warn)
	out.Configured = configured
	for _, r := range named {
		keep(r, false)
	}
	// A repository set aside by the listing and then named is collected in
	// full, and a collected repository has its archive on record from its
	// own totals row, so it has no business in the second list as well.
	out.Archived = slices.DeleteFunc(out.Archived, func(r Repo) bool {
		_, collected := seen[repoKey(r)]
		return collected
	})
	return out, err
}

// wants reports whether a discovered repository survives the filter.
func (f *Filter) wants(r Repo) bool {
	switch {
	case f.excludes(r):
		return false
	case r.Fork && !f.IncludeForks:
		return false
	case r.Archived && !f.IncludeArchived:
		return false
	case r.Private && !f.IncludePrivate:
		return false
	}
	return true
}

// excludes reports whether an exclude entry matches the repository, by its
// name or by a name it had before a rename.
func (f *Filter) excludes(r Repo) bool {
	if excluded(r.FullName, f.Exclude) {
		return true
	}
	if r.ID == 0 {
		return false
	}
	for _, former := range f.Former[r.ID] {
		// A former name another repository of the listing has now is the
		// other one's: excluding it by that name excludes that one alone.
		if holder, taken := f.holders[strings.ToLower(former)]; taken && holder != r.ID {
			continue
		}
		if excluded(former, f.Exclude) {
			f.warn(fmt.Sprintf("targets.exclude matches %s, a former name of %s (id %d): still excluded; "+
				"update the configuration", former, r.FullName, r.ID))
			return true
		}
	}
	return false
}

// archivedAside reports whether a repository the filter refused was refused
// for being archived and for nothing else: the same repository, live, would
// have been collected. An archived fork under the default fork rule is not
// set aside, because the fork rule is the operator's and stays as configured.
func (f *Filter) archivedAside(r Repo) bool {
	if !r.Archived || f.IncludeArchived {
		return false
	}
	r.Archived = false
	return f.wants(r)
}

// ownedRepos lists everything the token can see for the user and the
// organizations, unfiltered. Whatever it managed to read is returned even when
// a later page fails, so a sweep is not lost to one bad response.
func (f *Filter) ownedRepos(ctx context.Context, c *ghapi.Client) ([]Repo, error) {
	var sources []string
	if f.User != "" {
		// The authenticated form is used when the user is the token's owner,
		// because it is the only one that returns private repositories.
		sources = append(sources, "/user/repos?affiliation=owner&per_page=100")
	}
	for _, org := range f.Orgs {
		sources = append(sources, "/orgs/"+org+"/repos?per_page=100")
	}

	var out []Repo
	for _, src := range sources {
		for page := 1; page <= 20; page++ {
			var batch []struct {
				ID       int64  `json:"id"`
				FullName string `json:"full_name"`
				Name     string `json:"name"`
				Private  bool   `json:"private"`
				Fork     bool   `json:"fork"`
				Archived bool   `json:"archived"`
				// The listing carries this flag; security_and_analysis it
				// does not, checked on 2026-09-11, which is why that one is
				// still read per repository.
				HasDiscussions bool      `json:"has_discussions"`
				HasPages       bool      `json:"has_pages"`
				Forks          int       `json:"forks_count"`
				CreatedAt      time.Time `json:"created_at"`
				Owner          struct {
					Login string `json:"login"`
				} `json:"owner"`
			}
			if _, _, err := c.GetJSON(ctx, fmt.Sprintf("%s&page=%d", src, page), &batch, ""); err != nil {
				if isSkippable(err) {
					break
				}
				return out, err
			}
			for _, r := range batch {
				// A user filter means that user's repositories, even though the
				// authenticated listing can include ones owned elsewhere.
				if f.User != "" && !strings.EqualFold(r.Owner.Login, f.User) && len(f.Orgs) == 0 {
					continue
				}
				out = append(out, Repo{
					ID: r.ID, Owner: r.Owner.Login, Name: r.Name, FullName: r.FullName,
					Private: r.Private, Fork: r.Fork, Archived: r.Archived,
					HasDiscussions: r.HasDiscussions, HasPages: r.HasPages, Forks: r.Forks, CreatedAt: r.CreatedAt,
				})
			}
			if len(batch) < 100 {
				break
			}
		}
	}
	return out, nil
}

// namedRepos reads the repositories the configuration named one by one.
//
// A name the listings already returned is taken from them instead. A listing
// entry carries the four flags wanted here, and they are the same answer:
// compared on 2026-09-27 over the 67 repositories of this account, the
// listing and GET /repos/{owner}/{repo} agreed on all four for every one.
// Read again, each named fork cost a request an hour, and more often than not
// a charged one, because a fork's body embeds its parent's counters, which
// move: 212 of the 405 reads of the fifteen forks the production
// configuration names came back 200 in 30.9 hours. What is left to read is a
// name no listing returned, another owner's repository or one of an
// organization not listed, and a name GitHub no longer gives the repository.
//
// The match ignores case, as GitHub does when it serves a name, and the
// repository keeps the spelling the configuration gave it, which is the one
// every tag has always carried.
//
// A name GitHub serves under another, a repository renamed or transferred
// since the configuration was written, is collected under GitHub's name: the
// old one answers 301 to /repositories/{id} (measured on 2026-12-08 for
// jmrplens/cxxward, renamed jmrplens/safekeel), which the client follows with
// the token, and the body names the repository as it is now. Collected under
// the configured name, its rows went on under a name nobody reads, and when
// the account also owned it, the listing collected it a second time under
// the other. warn is told, so the configuration can be put right.
//
// A repository the token cannot see still counts as named: it is listed with
// what little is known about it rather than dropped, because the name in the
// configuration is the statement of intent.
//
// configured is, by id, each name collected under GitHub's instead.
func namedRepos(ctx context.Context, c *ghapi.Client, names []string, listed []Repo, warn func(string, ...any)) (
	out []Repo, configured map[int64]string, err error,
) {
	known := make(map[string]Repo, len(listed))
	byID := make(map[int64]Repo, len(listed))
	for _, r := range listed {
		known[strings.ToLower(r.FullName)] = r
		if r.ID != 0 {
			byID[r.ID] = r
		}
	}
	for _, full := range names {
		owner, name, ok := strings.Cut(full, "/")
		if !ok {
			return out, configured, fmt.Errorf("targets.repos: %q is not owner/name", full)
		}
		if r, found := known[strings.ToLower(full)]; found {
			r.Owner, r.Name, r.FullName = owner, name, full
			out = append(out, r)
			continue
		}
		repo, renamed, askErr := askNamed(ctx, c, full, byID)
		if askErr != nil {
			return out, configured, askErr
		}
		if renamed {
			warn(fmt.Sprintf("targets.repos names %s, which GitHub now calls %s (id %d): collected as %s; "+
				"update the configuration", full, repo.FullName, repo.ID, repo.FullName))
			if configured == nil {
				configured = map[int64]string{}
			}
			configured[repo.ID] = full
		}
		out = append(out, repo)
	}
	return out, configured, nil
}

// askNamed reads a configured name no listing returned, and says whether
// GitHub serves it under another name, which it is then kept under: the
// listing's own entry when the listing has the id under that name.
func askNamed(ctx context.Context, c *ghapi.Client, full string, byID map[int64]Repo) (Repo, bool, error) {
	var r struct {
		ID             int64     `json:"id"`
		FullName       string    `json:"full_name"`
		Private        bool      `json:"private"`
		Fork           bool      `json:"fork"`
		Archived       bool      `json:"archived"`
		HasDiscussions bool      `json:"has_discussions"`
		HasPages       bool      `json:"has_pages"`
		Forks          int       `json:"forks_count"`
		CreatedAt      time.Time `json:"created_at"`
	}
	if _, _, err := c.GetJSON(ctx, "/repos/"+full, &r, ""); err != nil && !isSkippable(err) {
		return Repo{}, false, err
	}
	owner, name, _ := strings.Cut(full, "/")
	repo := Repo{
		ID: r.ID, Owner: owner, Name: name, FullName: full,
		Private: r.Private, Fork: r.Fork, Archived: r.Archived,
		HasDiscussions: r.HasDiscussions, HasPages: r.HasPages, Forks: r.Forks, CreatedAt: r.CreatedAt,
	}
	nowOwner, nowName, named := strings.Cut(r.FullName, "/")
	if r.ID == 0 || !named || strings.EqualFold(r.FullName, full) {
		return repo, false, nil
	}
	if l, listedToo := byID[r.ID]; listedToo {
		return l, true, nil
	}
	repo.Owner, repo.Name, repo.FullName = nowOwner, nowName, r.FullName
	return repo, true, nil
}

// excluded matches a repository against the exclusion patterns, which accept
// shell globs so a whole prefix can be dropped with one line.
func excluded(full string, patterns []string) bool {
	for _, p := range patterns {
		if p == full {
			return true
		}
		if ok, _ := path.Match(p, full); ok {
			return true
		}
	}
	return false
}

// FirstSeen records when a repository entered the sweep, so a collector that
// needs a one-off full walk (the star history) knows to do it once.
type FirstSeen map[string]time.Time
