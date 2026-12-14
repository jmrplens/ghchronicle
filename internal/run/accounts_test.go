package run

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// accountGitHub answers the start check with the given answer for the user
// alias, and GET /user/{id} with byID's login, or 404 where it is empty.
func accountGitHub(t *testing.T, check string, byID map[string]string) (*Runner, *bytes.Buffer) {
	t.Helper()
	r := sweepRunner(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch {
		case req.URL.Path == "/graphql":
			_, _ = w.Write([]byte(check))
		case strings.HasPrefix(req.URL.Path, "/user/"):
			login := byID[strings.TrimPrefix(req.URL.Path, "/user/")]
			if login == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"login":"` + login + `","id":1}`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	var log bytes.Buffer
	r.Log = slog.New(slog.NewTextHandler(&log, nil))
	return r, &log
}

const (
	foundAs7   = `{"data":{"u":{"id":"U_7","databaseId":7,"login":"o"}}}`
	notFoundAt = `{"data":{"u":null},"errors":[{"type":"NOT_FOUND","path":["u"],"message":"Could not resolve to a User"}]}`
)

// TestAConfiguredLoginIsRecordedByItsID: the first start records the id the
// configured login answers with, and takes the node id from the same answer.
func TestAConfiguredLoginIsRecordedByItsID(t *testing.T) {
	t.Parallel()
	r, _ := accountGitHub(t, foundAs7, nil)
	if err := r.CheckAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.State.AccountIDs["o"] != 7 || r.accountNodeID != "U_7" {
		t.Errorf("recorded %v and node id %q", r.State.AccountIDs, r.accountNodeID)
	}
}

// TestTheConfiguredLoginTakenByAnotherAccountRefusesToStart: a login the
// state file holds under one id that GitHub now answers with another is
// somebody else's account, AntFi03's case, and collecting it would write a
// stranger into the series: the start is refused, naming GET /user/{id}.
func TestTheConfiguredLoginTakenByAnotherAccountRefusesToStart(t *testing.T) {
	t.Parallel()
	r, _ := accountGitHub(t, foundAs7, nil)
	r.State.AccountIDs["o"] = 5
	err := r.CheckAccounts(t.Context())
	var refused *AccountRefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "targets.user o is now account 7, not 5") ||
		!strings.Contains(err.Error(), "GET /user/5") {
		t.Fatalf("the start = %v, want it refused naming both ids", err)
	}
	if err = r.Once(t.Context()); !errors.As(err, &refused) {
		t.Errorf("a sweep collected a login another account holds: %v", err)
	}
}

// TestTheConfiguredAccountRenamedIsFollowed: GitHub no longer knows the
// configured login, the state file holds its id, and GET /user/{id} answers
// the login it has now: the run collects under it, warns to update the
// setting, and records the rename for -migrate.
func TestTheConfiguredAccountRenamedIsFollowed(t *testing.T) {
	t.Parallel()
	r, log := accountGitHub(t, notFoundAt, map[string]string{"7": "o-new"})
	r.State.AccountIDs["o"] = 7
	if err := r.CheckAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.Cfg.Targets.User != "o-new" || r.State.AccountIDs["o-new"] != 7 {
		t.Errorf("collects as %q, ids %v", r.Cfg.Targets.User, r.State.AccountIDs)
	}
	if len(r.State.AccountRenames) != 1 || r.State.AccountRenames[0].Key() != "account/7/o" ||
		r.State.AccountRenames[0].To != "o-new" || r.State.AccountRenames[0].By != "configured" {
		t.Errorf("recorded %+v", r.State.AccountRenames)
	}
	if !strings.Contains(log.String(), "targets.user names o, which GitHub now calls o-new (id 7); set targets.user: o-new") {
		t.Errorf("the start did not warn:\n%s", log)
	}

	// A deleted or hidden account cannot be followed.
	r, _ = accountGitHub(t, notFoundAt, nil)
	r.State.AccountIDs["o"] = 7
	if err := r.CheckAccounts(t.Context()); err == nil || !strings.Contains(err.Error(), "answers 404 at GET /user/7") {
		t.Errorf("an account gone by its id too = %v", err)
	}
}

// TestANewStateFileFailsNamingTheIDLookup: a configured login GitHub does
// not know, with no id on record, as the Action's new state file always has
// none, fails the start, naming the way to find the new login.
func TestANewStateFileFailsNamingTheIDLookup(t *testing.T) {
	t.Parallel()
	r, _ := accountGitHub(t, notFoundAt, nil)
	err := r.CheckAccounts(t.Context())
	if err == nil || !strings.Contains(err.Error(), "GET /user/{id}") {
		t.Errorf("an unknown login on a new state file = %v", err)
	}
}

// TestAStartGitHubDoesNotAnswerRefusesNothing: a failure to ask is warned of
// and the next start asks again.
func TestAStartGitHubDoesNotAnswerRefusesNothing(t *testing.T) {
	t.Parallel()
	r, log := accountGitHub(t, `{"message":"boom"}`, nil)
	r.State.AccountIDs["o"] = 5
	if err := r.CheckAccounts(t.Context()); err != nil {
		t.Errorf("a GitHub that did not answer refused the start: %v", err)
	}
	if !strings.Contains(log.String(), "could not be asked") {
		t.Errorf("nothing was warned:\n%s", log)
	}
}

// TestAnAccountSeenUnderANewLoginIsWarnedOnce: an id a row named under one
// login and then under another is a rename, warned of once a process, and
// the record follows a chain and a return; two spellings of one app are not
// a rename.
func TestAnAccountSeenUnderANewLoginIsWarnedOnce(t *testing.T) {
	t.Parallel()
	r, log := accountGitHub(t, foundAs7, nil)
	star := func(login string, id int64) sink.Point {
		return sink.Point{Measurement: "gh_star", Fields: map[string]any{"stargazer": login, "stargazer_id": id}}
	}
	review := func(login string, id int64) sink.Point {
		return sink.Point{Measurement: "gh_pull_request_review", Fields: map[string]any{"reviewer_login": login, "reviewer_id": id}}
	}
	r.learnAccounts([]sink.Point{star("Akshay-Katiyar", 192348432), review("dependabot", 49699333)})
	r.learnAccounts([]sink.Point{star("AxkshayKatiyar", 192348432), star("AxkshayKatiyar", 192348432)})
	r.learnAccounts([]sink.Point{review("dependabot[bot]", 49699333)})
	if got := strings.Count(log.String(), "account renamed"); got != 1 {
		t.Errorf("warned %d times, want once:\n%s", got, log)
	}
	if r.State.AccountsSeen["192348432"].Login != "AxkshayKatiyar" || r.State.AccountsSeen["49699333"].Login != "dependabot" {
		t.Errorf("seen %v", r.State.AccountsSeen)
	}
	r.learnAccounts([]sink.Point{star("Akshay-Katiyar", 192348432)})
	if r.State.AccountsSeen["192348432"].Login != "Akshay-Katiyar" || strings.Count(log.String(), "account renamed") != 2 {
		t.Errorf("a return to the first login: seen %v\n%s", r.State.AccountsSeen, log)
	}
}

// TestAnAccountUnseenFor180DaysIsForgotten: accounts_seen keeps an account
// for 180 days after a row last named it.
func TestAnAccountUnseenFor180DaysIsForgotten(t *testing.T) {
	t.Parallel()
	r, _ := accountGitHub(t, foundAs7, nil)
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	r.State.AccountsSeen["1"] = AccountSeen{Login: "old", Seen: now.AddDate(0, 0, -181).Format(time.DateOnly)}
	r.State.AccountsSeen["2"] = AccountSeen{Login: "recent", Seen: now.AddDate(0, 0, -179).Format(time.DateOnly)}
	r.forgetAccounts(now)
	if _, kept := r.State.AccountsSeen["1"]; kept {
		t.Error("an account unseen for 181 days is kept")
	}
	if _, kept := r.State.AccountsSeen["2"]; !kept {
		t.Error("an account seen 179 days ago is forgotten")
	}
}

// TestAnAccountRenameChainReadsToTheLatestLogin: A to B to C reads A to C
// and B to C, and a return to a former login leaves no round trip.
func TestAnAccountRenameChainReadsToTheLatestLogin(t *testing.T) {
	t.Parallel()
	s := LoadState("")
	s.RecordAccountRename(AccountRename{Tag: "user", ID: 7, From: "a", To: "b"})
	s.RecordAccountRename(AccountRename{Tag: "user", ID: 7, From: "b", To: "c"})
	if len(s.AccountRenames) != 2 || s.AccountRenames[0].To != "c" || s.AccountRenames[1].To != "c" {
		t.Errorf("a chain reads %+v", s.AccountRenames)
	}
	s.RecordAccountRename(AccountRename{Tag: "user", ID: 7, From: "c", To: "b"})
	for _, rn := range s.AccountRenames {
		if rn.From == "b" {
			t.Errorf("a return to b keeps b's rename: %+v", s.AccountRenames)
		}
	}
}

// TestALoginInAnotherCaseIsTheSameAccount: GitHub's logins are
// case-insensitive, so a configuration that spells the account's login in
// another case names the same account: no rename is recorded, nothing is
// refused, and the id is kept under GitHub's spelling, which is how the
// account families tag the rows a rename would leave. A configuration edited
// to follow a rename records it in GitHub's spelling too.
func TestALoginInAnotherCaseIsTheSameAccount(t *testing.T) {
	t.Parallel()
	for _, recorded := range []string{"o", "O"} {
		r, _ := accountGitHub(t, foundAs7, nil)
		r.Cfg.Targets.User = "O"
		r.State.AccountIDs[recorded] = 7
		if err := r.CheckAccounts(t.Context()); err != nil {
			t.Fatalf("recorded as %s: %v", recorded, err)
		}
		if len(r.State.AccountRenames) != 0 || len(r.State.AccountIDs) != 1 || r.State.AccountIDs["o"] != 7 {
			t.Errorf("recorded as %s, configured as O: renames %+v, ids %v, want none and o", recorded,
				r.State.AccountRenames, r.State.AccountIDs)
		}
	}

	r, _ := accountGitHub(t, `{"data":{"u":{"id":"U_7","databaseId":7,"login":"o-new"}}}`, nil)
	r.Cfg.Targets.User = "O-NEW"
	r.State.AccountIDs["o"] = 7
	if err := r.CheckAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.State.AccountRenames) != 1 || r.State.AccountRenames[0].From != "o" ||
		r.State.AccountRenames[0].To != "o-new" || r.State.AccountIDs["o-new"] != 7 {
		t.Errorf("a configuration edited to follow a rename recorded %+v, ids %v, want o to o-new as GitHub "+
			"spells it", r.State.AccountRenames, r.State.AccountIDs)
	}

	// Followed by its id under a configured login in another case: the
	// rename is from the spelling on record.
	r, _ = accountGitHub(t, notFoundAt, map[string]string{"7": "o-new"})
	r.Cfg.Targets.User = "O"
	r.State.AccountIDs["o"] = 7
	if err := r.CheckAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.State.AccountRenames) != 1 || r.State.AccountRenames[0].Key() != "account/7/o" {
		t.Errorf("followed under another case: %+v", r.State.AccountRenames)
	}

	var s State
	s.RecordAccountRename(AccountRename{Tag: "user", ID: 7, From: "o", To: "O"})
	if len(s.AccountRenames) != 0 {
		t.Errorf("a change of case alone was recorded as a rename: %+v", s.AccountRenames)
	}
}
