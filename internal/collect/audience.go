package collect

import (
	"context"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// Audience reads the newest stars of every repository in one GraphQL batch,
// which is what an ordinary sweep of the stars family does once a repository
// has been walked in full, and GraphQL's fork list of every repository with
// forks, which is what tells the forks family which forks GitHub counts.
//
// The REST paths in stars.go and community.go stay for what GraphQL is not
// asked to do: the first sight of a repository, when every page of its star
// list is read, and a backfill. After that only the newest page of the star
// list can change, and GraphQL serves that page for every repository at once.
// Measured on 2026-09-11 over the eighteen repositories of the account: one
// query of eighteen aliases asking both connections answered 33,838 bytes at
// cost 1 with 274 stars and 67 forks, where REST is thirty seven requests,
// thirty six of them 304 after the first sweep and each of them a round trip.
// The same rows came back in the same order: `last: 100` ascending by starred
// date is the last hundred rows of the REST walk, and the fork nodes matched
// the REST list field for field.
//
// The forks are no longer rendered here. The REST list holds forks GraphQL
// does not, and GitHub's count follows GraphQL: on 2026-12-14, 34 REST forks
// of jmrplens/phonometry against 25 in GraphQL and in forkCount, each extra
// of an account that answers 404. Since 2.12.0 the batch reports each
// repository's list through Counted, and the forks family renders every row
// from the REST list beside it, which is the one that still names a fork
// GitHub hides, so that each row can say whether GitHub counts it.
//
// One query for all eighteen took 7.7 to 8.9 s, too close to the ten seconds
// the gateway allows, so the batch defaults to ten: measured at 2.0 s for the
// stars of ten repositories and 1.3 s for their forks.
type Audience struct {
	Repos []Repo
	// Stars and Forks say which connection to ask for. The runner sets one
	// per family, because the two families run on different cadences; a
	// query carrying both costs the same one point.
	Stars bool
	Forks bool
	// Batch is how many repositories go into one query. Zero means ten.
	Batch int
	// Counted is told, for every repository the batch answered for, the
	// forks GraphQL listed: the newest hundred, and whether they are the
	// whole list. A repository it is not told of is one the batch could not
	// ask, or one that is gone.
	Counted func(repo Repo, list ForkCount)
}

// audienceBatch is the batch size measured above.
const audienceBatch = 10

// audienceStars is the newest hundred stars, oldest first, the order the REST
// list serves them in, so the two paths agree on what "the last page" holds.
const audienceStars = `
  stargazers(last: 100, orderBy: {field: STARRED_AT, direction: ASC}) {
    edges { starredAt node { login databaseId } }
  }`

// audienceForks is the newest hundred forks, oldest first, which is the order
// the REST list is asked for with sort=oldest. totalCount says whether those
// hundred are the whole list; the forks family pages the rest itself.
const audienceForks = `
  forks(last: 100, orderBy: {field: CREATED_AT, direction: ASC}) {
    totalCount
    ` + forkNodeFields + `
  }`

// fragment writes the selection the flags ask for.
func (a Audience) fragment() string {
	var b strings.Builder
	b.WriteString("fragment audience on Repository {")
	if a.Stars {
		b.WriteString(audienceStars)
	}
	if a.Forks {
		b.WriteString(audienceForks)
	}
	b.WriteString("\n}")
	return b.String()
}

// audienceNode is one repository's answer. Both connections are optional,
// because the query only asks for the ones the flags name.
type audienceNode struct {
	Stargazers struct {
		Edges []struct {
			StarredAt time.Time `json:"starredAt"`
			Node      struct {
				Login      string `json:"login"`
				DatabaseID int64  `json:"databaseId"`
			} `json:"node"`
		} `json:"edges"`
	} `json:"stargazers"`
	Forks struct {
		TotalCount int        `json:"totalCount"`
		Nodes      []forkNode `json:"nodes"`
	} `json:"forks"`
}

// stars converts the edges into the rows the REST path decodes, so the same
// starPoints renders both.
func (n *audienceNode) stars() []starRow {
	rows := make([]starRow, 0, len(n.Stargazers.Edges))
	for _, e := range n.Stargazers.Edges {
		var row starRow
		row.StarredAt, row.User.Login, row.User.ID = e.StarredAt, e.Node.Login, e.Node.DatabaseID
		rows = append(rows, row)
	}
	return rows
}

func (a Audience) Collect(ctx context.Context, c *ghapi.Client, _ time.Time) ([]sink.Point, error) {
	if len(a.Repos) == 0 || (!a.Stars && !a.Forks) {
		return nil, nil
	}
	size := a.Batch
	if size <= 0 {
		size = audienceBatch
	}
	fragment := a.fragment()
	build := func(batch []Repo) string {
		return aliasQuery(batch, func(int) string { return "...audience" }, fragment)
	}
	var points []sink.Point
	failed := aliasBatch(ctx, c, a.Repos, size, build, func(repo Repo, node audienceNode) {
		if a.Stars {
			base := repoTags(repo.Owner, repo.Name)
			points = append(points, starPoints([][]starRow{node.stars()}, base,
				githubPage(repo.FullName, "stargazers"))...)
		}
		if a.Forks && a.Counted != nil {
			rows := forkRows(node.Forks.Nodes)
			a.Counted(repo, ForkCount{rows: rows, whole: len(rows) >= node.Forks.TotalCount})
		}
	})
	// Both: aliasBatch already kept every repository that answered, and the
	// error goes back with them rather than being dropped because some of
	// them did. Whether a family that half failed is marked as having run is
	// the runner's decision and is made there; here it is a fact, and a fact
	// nobody was told cost five repositories their whole history once.
	return points, failed
}
