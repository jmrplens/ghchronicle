package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// Followed is what GitHub serves under a repository name now: the name it
// answers with, following a rename or a transfer, and the repository's id.
type Followed struct {
	Name string
	ID   int64
}

// followBatch is how many names one query asks after: a repository and two
// scalars each, a point per batch, the size the movement gate measured safe
// against the gateway's ten seconds.
const followBatch = 25

// followFragment is what each alias asks of the repository a name leads to.
const followFragment = ` fragment followed on Repository { nameWithOwner databaseId }`

// followedNode is one alias's answer.
type followedNode struct {
	NameWithOwner string `json:"nameWithOwner"`
	DatabaseID    int64  `json:"databaseId"`
}

// FollowNames asks GitHub what each name is now, following renames, in
// aliased batches. A name that leads nowhere is absent from the answer. With
// an error, a name the answer lacks may be one whose batch failed, so the
// caller reads every name it lacks as unknown, never as gone.
//
// Asked by -migrate for every old name of a rename it found, before any row
// is removed under it: a name another repository has taken since answers
// that repository's id, which is what refuses the rename.
func FollowNames(ctx context.Context, c *ghapi.Client, names []string) (map[string]Followed, error) {
	var repos []Repo
	for _, name := range names {
		owner, repo, ok := strings.Cut(name, "/")
		if !ok || owner == "" || repo == "" {
			continue
		}
		repos = append(repos, Repo{Owner: owner, Name: repo, FullName: name})
	}
	out := make(map[string]Followed, len(repos))
	var failed error
	for start := 0; start < len(repos); start += followBatch {
		failed = errors.Join(failed, followIn(ctx, c, repos[start:min(start+followBatch, len(repos))], out))
	}
	return out, failed
}

// followIn asks after one batch of names and, when one of them leads nowhere
// or the batch is too large, after each half on its own. GitHub answers a
// batch with a name it does not serve with the others' data and a NOT_FOUND
// for that alias, and the client keeps only the error, so the name has to
// be found by asking again. aliasBatch asks again one name at a time, which
// is right for a sweep that meets a renamed repository once; here most names
// are somebody else's and a few of every batch can be gone: measured against
// production on 2026-12-09, one at a time took 60 queries and 26.6 s, a point
// each.
func followIn(ctx context.Context, c *ghapi.Client, batch []Repo, out map[string]Followed) error {
	var b strings.Builder
	b.WriteString("query {")
	for i, r := range batch {
		fmt.Fprintf(&b, " r%d: repository(owner: %q, name: %q, followRenames: true) { ...followed }", i, r.Owner, r.Name)
	}
	b.WriteString(" }")
	b.WriteString(followFragment)
	var res map[string]json.RawMessage
	err := c.GraphQL(ctx, b.String(), nil, &res)
	if err == nil {
		decodeAliases(batch, res, func(repo Repo, n followedNode) {
			if n.NameWithOwner != "" && n.DatabaseID != 0 {
				out[repo.FullName] = Followed{Name: n.NameWithOwner, ID: n.DatabaseID}
			}
		})
		return nil
	}
	_, tooLarge := errors.AsType[*ghapi.TooLargeError](err)
	switch {
	case len(batch) > 1 && (tooLarge || isSkippableGraphQL(err)):
		half := len(batch) / 2
		return errors.Join(followIn(ctx, c, batch[:half], out), followIn(ctx, c, batch[half:], out))
	case isSkippableGraphQL(err):
		// The one name GitHub does not serve, or does not show this token.
		return nil
	}
	return err
}
