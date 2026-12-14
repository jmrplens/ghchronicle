package collect

import (
	"context"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// keptPoints is a sink that keeps what it is handed.
type keptPoints struct{ got []sink.Point }

func (k *keptPoints) Name() string { return "graphite" }
func (k *keptPoints) Close() error { return nil }
func (k *keptPoints) Write(_ context.Context, points []sink.Point) (int, error) {
	k.got = append(k.got, points...)
	return len(points), nil
}

// TestAStoreInTheOldShapeGetsTheTagsItHolds: until -migrate -yes reshapes a
// store, and in Graphite and InfluxDB 2 for good, Settle hands each login back
// as the tag it was, and the tag has to be what 2.11.0 wrote, or an item read
// again is a second row beside the stored one. A user, an app and a deleted
// account through each builder whose spelling 2.12.0 could change: the
// discussion builders now spell an app with [bot], which their tag never
// carried, and the pull request ones always did.
func TestAStoreInTheOldShapeGetsTheTagsItHolds(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	repo := Repo{Owner: "o", Name: "r", FullName: "o/r"}
	user := &actor{Login: "carol", Typename: "User", DatabaseID: 103}
	app := &actor{Login: "github-actions", Typename: "Bot", DatabaseID: 41898282}
	for _, c := range []struct {
		by *actor
		// discussion is what 2.11.0's discussion builders tagged (GraphQL's
		// login), pull what its pull request builders tagged (actorLogin).
		discussion, viewers, pull string
	}{
		{user, "carol", "carol", "carol"},
		{app, "github-actions", "github-actions", "github-actions[bot]"},
		{nil, "(ghost)", "octocat", "(ghost)"},
	} {
		d := discussionNode{Number: 4, CreatedAt: at, Author: c.by}
		points := discussionPoints([]discussionNode{d}, repoTags("o", "r"), repo, "octocat")
		points = append(points, discussionComment("octocat", repo, &d, threadComment{ID: 11, By: c.by, When: at}))
		viewers := (&discussionCommentNode{CreatedAt: at, DatabaseID: 12, Author: c.by}).point("octocat", "o/r")
		points = append(points, viewers)
		pr := pullNode{Number: 9, State: "OPEN", CreatedAt: at, Author: c.by}
		points = append(points, Pulls{}.pullPoints([]pullNode{pr}, repoTags("o", "r"), testNow)...)

		kept := &keptPoints{}
		s := sink.Settle(kept, nil).(*sink.Settled)
		carry := map[string]string{"author": "author_login"}
		s.Shape(map[string]map[string]string{
			"gh_discussion": carry, "gh_discussion_comment": carry, "gh_pull_request": carry,
		})
		if _, err := s.Write(context.Background(), points); err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, p := range kept.got {
			want := map[string]string{"gh_discussion": c.discussion, "gh_pull_request": c.pull}[p.Measurement]
			if p.Measurement == "gh_discussion_comment" {
				want = c.discussion
				if p.Tags["comment"] == "12" {
					want = c.viewers
				}
			}
			if want == "" {
				continue
			}
			seen++
			if p.Tags["author"] != want {
				t.Errorf("%s by %v went back as author=%q, which 2.11.0 wrote as %q", p.Measurement, c.by,
					p.Tags["author"], want)
			}
		}
		if seen != 4 {
			t.Errorf("by %v: %d points of the four builders reached the store", c.by, seen)
		}
	}
}
