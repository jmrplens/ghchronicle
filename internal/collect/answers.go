package collect

import (
	"context"
	"errors"
	"slices"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
)

// AcceptedAnswers is the mark that lets an accepted answer taken back be
// written as no answer.
//
// A maintainer takes an acceptance back as easily as they give it, and the
// comment then leaves the accepted list (onlyAnswers). The outbound family
// reads that list and the newest hundred comments, so an answer taken back
// once it is older than the newest hundred is read by neither walk again,
// and its row stays answers=1 for good. Checked on 2026-12-14: the 30 accepted
// answers GitHub lists were exactly the 30 stored with answers above 0, so no
// row was wrong yet, and nothing else would have made one right.
//
// So the node ids the last whole walk of the list named are remembered, and
// each one the next whole walk no longer names is asked by id. A comment that
// answers isAnswer false is written again, at its own instant, with
// answers=0: the same identity, since answers is a field. A comment GitHub no
// longer serves, deleted or out of this token's sight, is left as it was and
// forgotten, because nothing it answers says whether it was still the answer
// when it went.
//
// The runner keeps Known in the state file and sets it to Now only once every
// sink took the pass's rows, as every mark that narrows a read is: the ids
// forgotten are rows no later pass rewrites.
type AcceptedAnswers struct {
	// Known is the node ids of the accepted answers the last whole walk read.
	Known []string
	// Now is what Known becomes, and Settled says whether this pass may make
	// it so: only once the walk of the list read every page and every id it
	// dropped was answered. A walk cut short by its page bound, a timeout or
	// an error lists less than there is, and an id it did not reach is not an
	// answer taken back.
	Now     []string
	Settled bool
}

// answersBatch is how many comments one query asks after by id. Each is a
// comment with its thread and repository, a point per query whatever the
// count up to a hundred; twenty five is the batch the movement gate measured
// safe against the gateway's ten seconds, and a sweep asks only the answers
// taken back since the last one, which is none on almost every pass.
const answersBatch = 25

// discussionNodesQuery reads comments by their node ids, with what the walks
// read of each.
const discussionNodesQuery = `
query($ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on DiscussionComment {` + discussionCommentFields + `
    }
  }
}`

// settle asks after every remembered answer the whole walk no longer listed
// and the newest page did not read, hands each comment GitHub still serves to
// render, and records what Known becomes. rendered is whether each comment
// the walks read was the answer, by node id.
func (a *AcceptedAnswers) settle(ctx context.Context, c *ghapi.Client, listed, rendered map[string]bool, render func(*discussionCommentNode)) error {
	now := make([]string, 0, len(listed))
	for id := range listed {
		now = append(now, id)
	}
	var ask []string
	for _, id := range a.Known {
		if id == "" || listed[id] {
			continue
		}
		// Read on the newest page: its row was written as it is now, and an
		// answer there that the list has not caught up with is still one.
		if answer, read := rendered[id]; read {
			if answer {
				now = append(now, id)
			}
			continue
		}
		ask = append(ask, id)
	}
	visit := func(n *discussionCommentNode) {
		// Still the answer, accepted again since the walk or not yet
		// listed: written as such, and asked after again until listed.
		if n.IsAnswer {
			now = append(now, n.ID)
		}
		render(n)
	}
	for start := 0; start < len(ask); start += answersBatch {
		if err := askAnswers(ctx, c, ask[start:min(start+answersBatch, len(ask))], visit); err != nil {
			return err
		}
	}
	slices.Sort(now)
	a.Now, a.Settled = slices.Compact(now), true
	return nil
}

// askAnswers reads one batch of comments by id, handing each one GitHub
// serves to visit. An id GitHub serves nowhere, or not to this token, answers
// null beside the others' data with a NOT_FOUND or FORBIDDEN at its place in
// the list (measured on 2026-12-14: a list of four with one made-up id, a
// point, the three comments and null), and is left out. A batch too large is
// asked again in halves, down to one comment; any other error is the pass's,
// and the mark stays as it was.
func askAnswers(ctx context.Context, c *ghapi.Client, ids []string, visit func(*discussionCommentNode)) error {
	var res struct {
		Nodes []*discussionCommentNode `json:"nodes"`
	}
	err := c.GraphQLPartial(ctx, discussionNodesQuery, map[string]any{"ids": ids}, &res)
	if partial, ok := errors.AsType[*ghapi.PartialError](err); ok && nodesServedNowhere(partial, len(ids)) {
		err = nil
	}
	if err == nil {
		for _, n := range res.Nodes {
			// A node of another type than a comment decodes to no id. The id
			// is not compared with the one asked: GitHub answers a node by its
			// canonical id, which for an id written another way is not the
			// text asked (measured on 2026-12-14).
			if n != nil && n.ID != "" {
				visit(n)
			}
		}
		return nil
	}
	if _, tooLarge := errors.AsType[*ghapi.TooLargeError](err); tooLarge && len(ids) > 1 {
		half := len(ids) / 2
		if first := askAnswers(ctx, c, ids[:half], visit); first != nil {
			return first
		}
		return askAnswers(ctx, c, ids[half:], visit)
	}
	return err
}

// nodesServedNowhere says whether every error of an answer is a node GitHub
// does not serve or does not show, each at its own place in the list asked,
// so the data beside them is every other comment's answer.
func nodesServedNowhere(p *ghapi.PartialError, size int) bool {
	for _, e := range p.Errors {
		if e.Type != "NOT_FOUND" && e.Type != "FORBIDDEN" || len(e.Path) != 2 || e.Path[0] != "nodes" {
			return false
		}
		i, ok := e.Path[1].(float64)
		if !ok || i < 0 || int(i) >= size || float64(int(i)) != i {
			return false
		}
	}
	return true
}
