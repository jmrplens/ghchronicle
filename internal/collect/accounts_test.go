package collect

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestALoginIsAFieldWithItsID: every actor a row names is a field with the
// fallback the tag had, and the account's id beside it where the answer
// carried one: a user, an app with its databaseId and [bot] spelled as REST
// spells it, and a deleted account as (ghost) with no id.
func TestALoginIsAFieldWithItsID(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	pr := &pullNode{Number: 9, State: "OPEN", CreatedAt: at, Author: &actor{Login: "carol", Typename: "User", DatabaseID: 103}}
	pr.Reviews.Nodes = []reviewNode{
		{
			Author: &actor{Login: "coderabbitai", Typename: "Bot", DatabaseID: 136622811}, State: "COMMENTED",
			SubmittedAt: &at, URL: "https://github.com/o/r/pull/9#pullrequestreview-77", DatabaseID: 77,
		},
		{Author: nil, State: "COMMENTED", SubmittedAt: &at, URL: "https://github.com/o/r/pull/9#pullrequestreview-78", DatabaseID: 78},
	}
	points := Pulls{}.pullPoints([]pullNode{*pr}, map[string]string{"repo": "r"}, testNow)
	pull := find(t, points, "gh_pull_request", map[string]string{"number": "9"})
	if _, tagged := pull.Tags["author"]; tagged || pull.Fields["author_login"] != "carol" || pull.Fields["author_id"] != int64(103) {
		t.Errorf("the pull request = %v %v", pull.Tags, pull.Fields)
	}
	bot := findWith(t, points, "gh_pull_request_review", map[string]string{"reviewer_login": "coderabbitai[bot]"})
	if bot.Fields["reviewer_id"] != int64(136622811) || bot.Fields["review_id"] != int64(77) || bot.Own != 77 {
		t.Errorf("the app's review = %v, own %d", bot.Fields, bot.Own)
	}
	ghost := findWith(t, points, "gh_pull_request_review", map[string]string{"reviewer_login": "(ghost)"})
	if hasField(ghost, "reviewer_id") || ghost.Own != 78 {
		t.Errorf("a deleted reviewer's review = %v, own %d", ghost.Fields, ghost.Own)
	}
	for _, p := range points {
		for _, tag := range []string{"author", "reviewer"} {
			if _, tagged := p.Tags[tag]; tagged {
				t.Errorf("%s still carries the tag %s", p.Measurement, tag)
			}
		}
	}
}

// TestADiscussionSpellsAnAppAsRESTDoes: GraphQL leaves an app's [bot] off its
// login, and the discussion builders read __typename now, as the pull
// request ones do, so one app is one author everywhere.
func TestADiscussionSpellsAnAppAsRESTDoes(t *testing.T) {
	t.Parallel()
	d := &discussionNode{Number: 4, CreatedAt: testNow}
	p := discussionComment("octocat", Repo{Owner: "o", Name: "r", FullName: "o/r"}, d, threadComment{
		ID: 11, By: &actor{Login: "github-actions", Typename: "Bot", DatabaseID: 41898282}, When: testNow,
	})
	if p.Fields["author_login"] != "github-actions[bot]" || p.Fields["author_id"] != int64(41898282) {
		t.Errorf("an app's comment = %v", p.Fields)
	}
	if _, tagged := p.Tags["author"]; tagged {
		t.Errorf("the comment still carries the author as a tag: %v", p.Tags)
	}
}

// TestAnIssueEventIsNamedByItsNodeIDOnBothRoads: the REST list's node_id and
// the timeline's id are one id, so an event either road reads is the same
// member of its second, and its logins are fields with their ids.
func TestAnIssueEventIsNamedByItsNodeIDOnBothRoads(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	issue := &issueEventIssue{Number: 3, HTMLURL: "https://github.com/o/r/issues/3"}
	rest := issueEventPoint(nil, &issueEventRow{
		NodeID: "MEE_kwDO1", Event: "mentioned", CreatedAt: at, Issue: issue,
		Actor: &issueEventActor{Login: "bob", ID: 102},
	})
	timeline := (&timelineItem{
		ID: "MEE_kwDO1", Typename: "MentionedEvent", CreatedAt: at,
		Actor: &timelineActor{Login: "bob", Typename: "User", DatabaseID: 102},
	}).row(issue)
	road := issueEventPoint(nil, timeline)
	if rest.Member != "MEE_kwDO1" || road.Member != rest.Member {
		t.Errorf("the REST road names the event %q and the timeline %q", rest.Member, road.Member)
	}
	for _, p := range []sink.Point{rest, road} {
		if p.Fields["mentioned_login"] != "bob" || p.Fields["mentioned_id"] != int64(102) ||
			p.Fields["actor_login"] != noneTag || hasField(p, "actor_id") {
			t.Errorf("a mention = %v", p.Fields)
		}
	}
	none := issueEventPoint(nil, &issueEventRow{Event: "closed", CreatedAt: at, Issue: issue})
	if none.Member != "" {
		t.Errorf("an event with no id is a member %q, and would be folded with another", none.Member)
	}
}

// TestTwoOfOneSecondAreOneRowNamingBoth: two stars, two forks, two mentions
// of one comment and two sponsorships of one second are one row a store
// keeps, counting them, its logins joined bytewise, and (none) left out
// beside a login.
func TestTwoOfOneSecondAreOneRowNamingBoth(t *testing.T) {
	t.Parallel()
	at := time.Date(2024, 8, 22, 15, 5, 44, 0, time.UTC)
	base := repoTags("o", "r")
	stars := starPoints([][]starRow{{
		{StarredAt: at, User: struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		}{"antonfm-itx", 117532145}},
		{StarredAt: at, User: struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		}{"AntFi03", 353552287}},
	}}, base, "https://github.com/o/r/stargazers")
	repo := Repo{Owner: "o", Name: "r", FullName: "o/r"}
	forks := []sink.Point{
		forkPoint(ForkSeen{ID: 1, By: "santo-git-glitch", ByID: 342022503, CreatedAt: at, Stars: 1}, repo, true),
		forkPoint(ForkSeen{ID: 2, By: "arifulislamsanto", ByID: 342022503, CreatedAt: at, Stars: 3}, repo, false),
	}
	issue := &issueEventIssue{Number: 3}
	mentions := []sink.Point{
		issueEventPoint(base, &issueEventRow{
			NodeID: "a", Event: "mentioned", CreatedAt: at, Issue: issue,
			Actor: &issueEventActor{Login: "zed", ID: 1},
		}),
		issueEventPoint(base, &issueEventRow{
			NodeID: "b", Event: "mentioned", CreatedAt: at, Issue: issue,
			Actor: &issueEventActor{Login: "Amy", ID: 2},
		}),
	}
	for _, c := range []struct {
		points       []sink.Point
		count, login string
		n            int
		want         string
	}{
		{stars, "starred", "stargazer", 2, "AntFi03,antonfm-itx"},
		{forks, "forked", "forked_by", 2, "arifulislamsanto,santo-git-glitch"},
		{mentions, "events", "mentioned_login", 2, "Amy,zed"},
	} {
		folded := sink.Fold(c.points)
		if len(folded) != 1 {
			t.Errorf("%s: %d rows of one second", c.points[0].Measurement, len(folded))
			continue
		}
		row := folded[0]
		if fmt.Sprint(row.Fields[c.count]) != strconv.Itoa(c.n) || row.Fields[c.login] != c.want {
			t.Errorf("%s: %s %v and %s %v, want %d and %s", row.Measurement, c.count, row.Fields[c.count], c.login,
				row.Fields[c.login], c.n, c.want)
		}
		if row.Measurement == "gh_issue_event" && row.Fields["actor_login"] != noneTag {
			t.Errorf("two mentions with no actor read actor_login %v", row.Fields["actor_login"])
		}
		if row.Measurement == "gh_fork" && (fmt.Sprint(row.Fields["forks"]) != "1" || row.Fields["listed"] != true ||
			fmt.Sprint(row.Fields["stars"]) != "3") {
			t.Errorf("two forks of one second = %v, want forks 1, listed and the larger stars", row.Fields)
		}
	}
	mixed := sink.Fold([]sink.Point{
		issueEventPoint(base, &issueEventRow{NodeID: "a", Event: "closed", CreatedAt: at, Issue: issue}),
		issueEventPoint(base, &issueEventRow{
			NodeID: "b", Event: "closed", CreatedAt: at, Issue: issue,
			Actor: &issueEventActor{Login: "bob", ID: 102},
		}),
	})
	if len(mixed) != 1 || mixed[0].Fields["actor_login"] != "bob" {
		t.Errorf("(none) beside a login = %v", mixed)
	}
}

// TestAForkWhoseOwnerRenamedTheAccountIsNotGone: the REST list names a fork
// under its owner's new login; remembered under the old one, it is the same
// fork by its id, written once, listed, and the old login leaves the memory.
func TestAForkWhoseOwnerRenamedTheAccountIsNotGone(t *testing.T) {
	t.Parallel()
	notHidden := false
	old := ForkSeen{
		FullName: "santo-git-glitch/hello-world", ID: 2001, By: "santo-git-glitch", ByID: 101,
		CreatedAt: time.Date(2025, 2, 10, 10, 0, 0, 0, time.UTC), Hidden: &notHidden,
	}
	f := forkFixture(t, false, false)
	pass, err := Forks{Counted: counted(t, true), Memory: []ForkSeen{old}}.Read(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(pass.Gone) != 0 {
		t.Errorf("gone %v, want none: the owner renamed the account", pass.Gone)
	}
	alice := findWith(t, pass.Points, "gh_fork", map[string]string{"forked_by": "alice"})
	if alice.Fields["listed"] != true || alice.Member != "2001" {
		t.Errorf("the fork under its owner's new login = %v, member %q", alice.Fields, alice.Member)
	}
	for _, m := range pass.Memory {
		if m.By == "santo-git-glitch" {
			t.Errorf("the old login is still remembered: %+v", pass.Memory)
		}
	}
}

// TestAForkRememberedWithoutItsIDIsNotGone: a memory saved by a build that
// kept no fork's id, as builds of 2.12.0 before the forks were known by their
// ids saved it, is matched by who made each fork and when, so a pass that
// lists every one of them writes none gone: written gone, each listed row was
// overwritten with listed false and forks 0 for a whole forks cadence.
func TestAForkRememberedWithoutItsIDIsNotGone(t *testing.T) {
	t.Parallel()
	f := forkFixture(t, false, false)
	first, err := Forks{Counted: counted(t, true)}.Read(ctx(t), f.Client, testRepo, testNow)
	if err != nil || len(first.Memory) == 0 {
		t.Fatalf("the first pass remembered %v, %v", first.Memory, err)
	}
	var memory []ForkSeen
	for _, m := range first.Memory {
		if m.ID == 0 {
			t.Fatalf("the fixture's fork %s has no id, so this test proves nothing", m.FullName)
		}
		m.ID, m.ByID = 0, 0
		memory = append(memory, m)
	}
	pass, err := Forks{Counted: counted(t, true), Memory: memory}.Read(ctx(t), f.Client, testRepo, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(pass.Gone) != 0 {
		t.Errorf("%d forks remembered without their ids were written gone: %+v", len(pass.Gone), pass.Gone)
	}
	for _, p := range pass.Points {
		if p.Fields["listed"] != true {
			t.Errorf("a fork was written unlisted: %v", p.Fields)
		}
	}
	if len(pass.Memory) != len(first.Memory) {
		t.Errorf("the memory holds %d forks, want %d", len(pass.Memory), len(first.Memory))
	}
	for _, m := range pass.Memory {
		if m.ID == 0 {
			t.Errorf("the memory keeps %s without the id the listing gave", m.FullName)
		}
	}
}
