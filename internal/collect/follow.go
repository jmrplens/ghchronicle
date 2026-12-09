package collect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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

// followIn asks after one batch of names. GitHub answers a batch with a name
// it does not serve, or does not show this token, with the others' data, null
// for that alias and a NOT_FOUND or FORBIDDEN whose path is the alias, so such
// an answer is read whole and the name is left out. Only a batch too large,
// or one whose errors do not each name an alias of its own, is asked again in
// halves. Halving was how the name was found while the client kept the error
// alone: measured against production on 2026-12-09, the 223 names -migrate
// asks about took 29 queries in 22 s, a point each, where they are 9 batches,
// since a batch of 25 holding two such names took 13; one name at a time, as
// aliasBatch asks, took 60 queries and 26.6 s for 98 names.
func followIn(ctx context.Context, c *ghapi.Client, batch []Repo, out map[string]Followed) error {
	var b strings.Builder
	b.WriteString("query {")
	for i, r := range batch {
		fmt.Fprintf(&b, " r%d: repository(owner: %q, name: %q, followRenames: true) { ...followed }", i, r.Owner, r.Name)
	}
	b.WriteString(" }")
	b.WriteString(followFragment)
	var res map[string]json.RawMessage
	err := c.GraphQLPartial(ctx, b.String(), nil, &res)
	if partial, ok := errors.AsType[*ghapi.PartialError](err); ok && aliasesLeadNowhere(partial, len(batch)) {
		err = nil
	}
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

// aliasesLeadNowhere says whether every error of an answer is a repository
// GitHub does not serve or does not show, each at an alias of the batch, so
// the data beside them is every other name's answer. An error without such a
// path is about the query and not one name, and the batch is asked again.
func aliasesLeadNowhere(p *ghapi.PartialError, size int) bool {
	for _, e := range p.Errors {
		if e.Type != "NOT_FOUND" && e.Type != "FORBIDDEN" || len(e.Path) == 0 {
			return false
		}
		alias, _ := e.Path[0].(string)
		i, err := strconv.Atoi(strings.TrimPrefix(alias, "r"))
		if !strings.HasPrefix(alias, "r") || err != nil || i < 0 || i >= size {
			return false
		}
	}
	return true
}
