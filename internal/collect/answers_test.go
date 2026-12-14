package collect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// The node ids of the two accepted answers viewer_discussion_answers.json
// lists: one older than the newest page of comments, and one both walks see.
const (
	olderAnswer  = "DC_kwDO7654321"
	newestAnswer = "DC_kwDO18283966"
)

// takenBackServer serves the account's comment walks: the newest page of
// comments as one with older pages behind it, the accepted answers with the
// ids in dropped left out, and the comments asked by id through byID, which
// is handed the ids of each such query.
type takenBackServer struct {
	*fixtureServer
	// asked is the ids of each query that asked comments by id.
	asked [][]string
}

func newTakenBackServer(t *testing.T, answers func(w http.ResponseWriter, vars map[string]any), byID func(w http.ResponseWriter, ids []string)) *takenBackServer {
	t.Helper()
	s := &takenBackServer{fixtureServer: newFixtureServer(t)}
	s.graphQL(func(w http.ResponseWriter, _ *http.Request, query string, vars map[string]any) {
		switch {
		case strings.Contains(query, "nodes(ids:"):
			var ids []string
			for _, id := range vars["ids"].([]any) {
				ids = append(ids, id.(string))
			}
			s.asked = append(s.asked, ids)
			byID(w, ids)
		case strings.Contains(query, "starredRepositories(first:"):
			s.write(w, "graphql_starred.json")
		case strings.Contains(query, "search(type: ISSUE"):
			s.write(w, "graphql_search_issues.json")
		case strings.Contains(query, "repositoryDiscussions(first:"):
			s.write(w, "graphql_discussions_elsewhere.json")
		case strings.Contains(query, "onlyAnswers: true"):
			answers(w, vars)
		case strings.Contains(query, "repositoryDiscussionComments"):
			b := strings.Replace(string(fixture(t, "viewer_discussion_comments.json")), `"hasPreviousPage": false`, `"hasPreviousPage": true`, 1)
			_, _ = w.Write([]byte(b))
		default:
			s.write(w, "viewer_issue_comments.json")
		}
	})
	return s
}

// answersWithout is the accepted answers fixture without the comments whose
// node ids are given, as GitHub lists them once those were taken back.
func answersWithout(t *testing.T, dropped ...string) func(http.ResponseWriter, map[string]any) {
	t.Helper()
	return func(w http.ResponseWriter, _ map[string]any) {
		var page map[string]any
		if err := json.Unmarshal(fixture(t, "viewer_discussion_answers.json"), &page); err != nil {
			t.Error(err)
			return
		}
		conn := page["data"].(map[string]any)["viewer"].(map[string]any)["repositoryDiscussionComments"].(map[string]any)
		conn["nodes"] = slices.DeleteFunc(conn["nodes"].([]any), func(n any) bool {
			return slices.Contains(dropped, n.(map[string]any)["id"].(string))
		})
		writeAnswer(t, w, page)
	}
}

// olderAnswerNode is the older accepted answer as GitHub serves it by id,
// with isAnswer and its thread's isAnswered set to answer.
func olderAnswerNode(t *testing.T, answer bool) map[string]any {
	t.Helper()
	var page map[string]any
	if err := json.Unmarshal(fixture(t, "viewer_discussion_answers.json"), &page); err != nil {
		t.Fatal(err)
	}
	nodes := page["data"].(map[string]any)["viewer"].(map[string]any)["repositoryDiscussionComments"].(map[string]any)["nodes"].([]any)
	for _, n := range nodes {
		node := n.(map[string]any)
		if node["id"] == olderAnswer {
			node["isAnswer"] = answer
			node["discussion"].(map[string]any)["isAnswered"] = answer
			if !answer {
				node["discussion"].(map[string]any)["answer"] = nil
			}
			return node
		}
	}
	t.Fatalf("viewer_discussion_answers.json does not hold %s", olderAnswer)
	return nil
}

// writeAnswer writes v as a GraphQL answer.
func writeAnswer(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Error(err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// An answer taken back leaves the accepted list, and once it is older than
// the newest hundred comments neither walk reads it again: it stayed
// answers=1 for good. The id the list no longer names is asked by id, and
// the comment that answers isAnswer false is written again at its own
// instant with answers=0, with the same identity; the mark becomes the ids
// the list names now.
func TestAnAnswerTakenBackIsWrittenAsNoAnswer(t *testing.T) {
	t.Parallel()
	s := newTakenBackServer(t, answersWithout(t, olderAnswer), func(w http.ResponseWriter, _ []string) {
		writeAnswer(t, w, map[string]any{"data": map[string]any{"nodes": []any{olderAnswerNode(t, false)}}})
	})
	answers := &AcceptedAnswers{Known: []string{newestAnswer, olderAnswer}}
	points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checkPoints(t, points)
	if len(s.asked) != 1 || !slices.Equal(s.asked[0], []string{olderAnswer}) {
		t.Fatalf("asked by id %v, want the one answer the list dropped alone", s.asked)
	}
	taken := find(t, points, "gh_discussion_comment", map[string]string{"comment": "7654321"})
	if fieldInt(t, taken, "answers") != 0 || taken.Fields["discussion_answered"] != false {
		t.Errorf("the answer taken back = %v, want answers 0 on a thread no longer answered", taken.Fields)
	}
	if want := time.Date(2023, 11, 20, 16, 30, 0, 0, time.UTC); !taken.Time.Equal(want) {
		t.Errorf("stamped %s, want when the comment was written, %s", taken.Time, want)
	}
	if taken.Tags["full_name"] != "someone/else" || taken.Tags["number"] != "57" || taken.Tags["user"] != "octocat" ||
		taken.Tags["own"] != "false" || taken.Tags["is_reply"] != "false" {
		t.Errorf("the answer taken back is keyed %v, want the identity it was written with", taken.Tags)
	}
	// Since 2.12.0 the author is a field, written beside the account's id as
	// on every other read of the comment.
	if taken.Fields["author_login"] != "octocat" {
		t.Errorf("the answer taken back names its author %v, want octocat", taken.Fields["author_login"])
	}
	if !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer}) {
		t.Errorf("the mark became %v (settled %v), want the answer still listed alone", answers.Now, answers.Settled)
	}
}

// A comment GitHub no longer serves, deleted or out of the token's sight,
// answers null beside a NOT_FOUND at its place in the list. Nothing says it
// was still the answer when it went, so its row is left as it was, and it is
// forgotten so that no later pass asks after it again.
func TestADeletedAnswerIsLeftAsItWas(t *testing.T) {
	t.Parallel()
	for _, refusal := range []string{"NOT_FOUND", "FORBIDDEN"} {
		t.Run(refusal, func(t *testing.T) {
			t.Parallel()
			s := newTakenBackServer(t, answersWithout(t, olderAnswer), func(w http.ResponseWriter, ids []string) {
				writeAnswer(t, w, map[string]any{
					"data": map[string]any{"nodes": []any{nil}},
					"errors": []any{map[string]any{
						"type": refusal, "path": []any{"nodes", 0},
						"message": fmt.Sprintf("Could not resolve to a node with the global id of '%s'", ids[0]),
					}},
				})
			})
			answers := &AcceptedAnswers{Known: []string{newestAnswer, olderAnswer}}
			points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range only(t, points, "gh_discussion_comment") {
				if p.Tags["comment"] == "7654321" {
					t.Errorf("the comment GitHub no longer serves was written: %v", p.Fields)
				}
			}
			if !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer}) {
				t.Errorf("the mark became %v (settled %v), want the deleted one forgotten", answers.Now, answers.Settled)
			}
		})
	}
}

// A comment the list dropped that GitHub still serves as the answer, accepted
// again since or not yet listed, is written as the answer and kept in the
// mark, to be asked after again until the list names it.
func TestAnAnswerTheListHasNotCaughtUpWithIsKept(t *testing.T) {
	t.Parallel()
	s := newTakenBackServer(t, answersWithout(t, olderAnswer), func(w http.ResponseWriter, _ []string) {
		writeAnswer(t, w, map[string]any{"data": map[string]any{"nodes": []any{olderAnswerNode(t, true)}}})
	})
	answers := &AcceptedAnswers{Known: []string{newestAnswer, olderAnswer}}
	points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := find(t, points, "gh_discussion_comment", map[string]string{"comment": "7654321"}); fieldInt(t, got, "answers") != 1 {
		t.Errorf("the answer still accepted = %v, want answers 1", got.Fields)
	}
	if !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer, olderAnswer}) {
		t.Errorf("the mark became %v (settled %v), want both answers", answers.Now, answers.Settled)
	}
}

// An answer taken back that is still on the newest page was written from it
// as it is now, so it is not asked after again, and leaves the mark.
func TestAnAnswerTakenBackOnTheNewestPageIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	const onNewestPage = "DC_kwDO18200001"
	s := newTakenBackServer(t, answersWithout(t), func(w http.ResponseWriter, _ []string) {
		t.Error("a comment the newest page read was asked by id")
		writeAnswer(t, w, map[string]any{"data": map[string]any{"nodes": []any{}}})
	})
	answers := &AcceptedAnswers{Known: []string{olderAnswer, onNewestPage, newestAnswer}}
	points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := find(t, points, "gh_discussion_comment", map[string]string{"comment": "18200001"}); fieldInt(t, got, "answers") != 0 {
		t.Errorf("the newest page's comment = %v, want answers 0", got.Fields)
	}
	if len(s.asked) != 0 || !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer, olderAnswer}) {
		t.Errorf("asked %v and the mark became %v (settled %v), want nothing asked and the two listed answers",
			s.asked, answers.Now, answers.Settled)
	}
}

// A walk of the list cut short lists less than there is, and an id it did not
// reach is not an answer taken back: nothing is asked by id and the mark is
// left as it was, whether the walk stopped at a sweep's five pages or at an
// error, or the asking by id failed.
func TestACutWalkOfTheAnswersChangesNothing(t *testing.T) {
	t.Parallel()
	more := func(w http.ResponseWriter, _ map[string]any) {
		b := strings.Replace(string(fixture(t, "viewer_discussion_answers.json")), `"hasPreviousPage": false`, `"hasPreviousPage": true`, 1)
		b = strings.Replace(b, `"id": "`+olderAnswer+`"`, `"id": "DC_kwDOelsewhere"`, 1)
		_, _ = w.Write([]byte(b))
	}
	failing := func(w http.ResponseWriter, _ map[string]any) { _, _ = w.Write([]byte(accountInternalError)) }
	served := func(w http.ResponseWriter, _ []string) {
		writeAnswer(t, w, map[string]any{"data": map[string]any{"nodes": []any{olderAnswerNode(t, false)}}})
	}
	broken := func(w http.ResponseWriter, _ []string) { _, _ = w.Write([]byte(accountInternalError)) }
	for _, tc := range []struct {
		name    string
		answers func(http.ResponseWriter, map[string]any)
		byID    func(http.ResponseWriter, []string)
		asks    int
		fails   bool
	}{
		{"at a sweep's page bound", more, served, 0, false},
		{"at an error", failing, served, 0, true},
		{"asking by id failed", answersWithout(t, olderAnswer), broken, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTakenBackServer(t, tc.answers, tc.byID)
			answers := &AcceptedAnswers{Known: []string{newestAnswer, olderAnswer}}
			points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
			if (err != nil) != tc.fails {
				t.Fatalf("err = %v, want a failure %v", err, tc.fails)
			}
			if len(s.asked) != tc.asks {
				t.Errorf("asked by id %d times, want %d", len(s.asked), tc.asks)
			}
			if answers.Settled || answers.Now != nil {
				t.Errorf("the mark became %v (settled %v), want it left as it was", answers.Now, answers.Settled)
			}
			for _, p := range points {
				if p.Measurement == "gh_discussion_comment" && p.Tags["comment"] == "7654321" && fieldInt(t, p, "answers") == 0 {
					t.Errorf("a cut walk wrote the answer as taken back")
				}
			}
		})
	}
}

// The ids the list dropped are asked in batches of answersBatch, and a batch
// the gateway gives up on is asked again in halves. A state file with no mark,
// an older one, asks nothing and takes the ids the list names.
func TestTheAnswersTakenBackAreAskedInBatches(t *testing.T) {
	t.Parallel()
	var known []string
	for i := range 30 {
		known = append(known, fmt.Sprintf("DC_kwDOgone%02d", i))
	}
	tooLarge := true
	s := newTakenBackServer(t, answersWithout(t), func(w http.ResponseWriter, ids []string) {
		if len(ids) == answersBatch && tooLarge {
			tooLarge = false
			gatewayGaveUp(w)
			return
		}
		nodes := make([]any, len(ids))
		errs := make([]any, len(ids))
		for i, id := range ids {
			errs[i] = map[string]any{"type": "NOT_FOUND", "path": []any{"nodes", i}, "message": id}
		}
		writeAnswer(t, w, map[string]any{"data": map[string]any{"nodes": nodes}, "errors": errs})
	})
	answers := &AcceptedAnswers{Known: known}
	if _, err := (Outbound{Login: "octocat", Answers: answers}).Collect(ctx(t), s.Client, testNow); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, ids := range s.asked {
		sizes = append(sizes, len(ids))
	}
	if !slices.Equal(sizes, []int{25, 12, 13, 5}) {
		t.Errorf("asked batches of %v, want 25 refused and asked again as 12 and 13, then the last 5", sizes)
	}
	if !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer, olderAnswer}) {
		t.Errorf("the mark became %v (settled %v), want the two the list names", answers.Now, answers.Settled)
	}

	fresh := &AcceptedAnswers{}
	s.asked = nil
	if _, err := (Outbound{Login: "octocat", Answers: fresh}).Collect(ctx(t), s.Client, testNow); err != nil {
		t.Fatal(err)
	}
	if len(s.asked) != 0 || !fresh.Settled || !slices.Equal(fresh.Now, []string{newestAnswer, olderAnswer}) {
		t.Errorf("with no mark: asked %v, mark %v (settled %v), want nothing asked and the two listed",
			s.asked, fresh.Now, fresh.Settled)
	}
}

// Asking after the answers taken back is the last step of the comment walks
// and not a reason to skip the issue comments behind it: a by-id read that
// fails is the pass's failure, the mark stays as it was, and every
// gh_issue_comment is read all the same. Handed up as the walks' failure, one
// failing query cost the pass every issue comment, on every pass for as long
// as it kept failing, since the mark it leaves asks the same ids again.
func TestAFailedAskingAfterTheAnswersLeavesTheIssueComments(t *testing.T) {
	t.Parallel()
	s := newTakenBackServer(t, answersWithout(t, olderAnswer), func(w http.ResponseWriter, _ []string) {
		_, _ = w.Write([]byte(accountInternalError))
	})
	answers := &AcceptedAnswers{Known: []string{newestAnswer, olderAnswer}}
	points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
	if err == nil || !strings.Contains(err.Error(), "INTERNAL") {
		t.Fatalf("err = %v, want the by-id read's failure", err)
	}
	if got := len(only(t, points, "gh_issue_comment")); got == 0 {
		t.Error("no gh_issue_comment, want the issue comments read past the failure")
	}
	if len(only(t, points, "gh_discussion_comment")) == 0 {
		t.Error("no gh_discussion_comment, want the walks' rows kept")
	}
	if answers.Settled {
		t.Errorf("the mark became %v, want it left as it was", answers.Now)
	}
}

// An error GitHub places anywhere but at one comment's place in the list is
// not one comment's, and a batch carrying it is asked again in halves, as
// FollowNames asks a batch whose errors name no alias, until each id is asked
// alone. A comment that still answers NOT_FOUND or FORBIDDEN alone, here at
// its thread, which this token is not shown, is one GitHub does not serve
// whole: left as it was and forgotten, and the others are read. Read as the
// pass's failure, it would have failed every pass until the comment came back.
func TestAnErrorAtNoCommentsPlaceIsAskedAgainOneAtATime(t *testing.T) {
	t.Parallel()
	const hidden = "DC_kwDOhidden"
	s := newTakenBackServer(t, answersWithout(t, olderAnswer), func(w http.ResponseWriter, ids []string) {
		nodes := make([]any, len(ids))
		var errs []any
		for i, id := range ids {
			if id == hidden {
				errs = append(errs, map[string]any{
					"type": "FORBIDDEN", "path": []any{"nodes", i, "discussion"},
					"message": "Resource not accessible by integration",
				})
				continue
			}
			nodes[i] = olderAnswerNode(t, false)
		}
		answer := map[string]any{"data": map[string]any{"nodes": nodes}}
		if errs != nil {
			answer["errors"] = errs
		}
		writeAnswer(t, w, answer)
	})
	answers := &AcceptedAnswers{Known: []string{hidden, newestAnswer, olderAnswer}}
	points, err := Outbound{Login: "octocat", Answers: answers}.Collect(ctx(t), s.Client, testNow)
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, ids := range s.asked {
		sizes = append(sizes, len(ids))
	}
	if !slices.Equal(sizes, []int{2, 1, 1}) {
		t.Errorf("asked batches of %v, want the two refused and each asked again alone", sizes)
	}
	if got := find(t, points, "gh_discussion_comment", map[string]string{"comment": "7654321"}); fieldInt(t, got, "answers") != 0 {
		t.Errorf("the answer taken back beside the hidden one = %v, want answers 0", got.Fields)
	}
	if !answers.Settled || !slices.Equal(answers.Now, []string{newestAnswer}) {
		t.Errorf("the mark became %v (settled %v), want the hidden one forgotten", answers.Now, answers.Settled)
	}
}
