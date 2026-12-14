package migrate

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// accountRenamed is the account rename these tests plan: the configured
// account, id 583231, from octocat to octocat-new.
var accountRenamed = run.AccountRename{
	Tag: "user", ID: 583231, From: "octocat", To: "octocat-new",
	Found: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), By: "configured",
}

// accountDays is a store's rows of gh_contribution_day under both logins: two
// days each holds, which the rename removes of the old login once GitHub
// confirms it, and late rows of the old login dated after the rename was
// recorded when late is set.
func accountDays(late bool) map[string]map[string][]teardown.Row {
	day := func(d int, user string) teardown.Row {
		return teardown.Row{Time: time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC), Columns: map[string]any{"user": user}}
	}
	from := []teardown.Row{day(1, "octocat"), day(2, "octocat")}
	to := []teardown.Row{day(1, "octocat-new"), day(2, "octocat-new")}
	if late {
		at := accountRenamed.Found.Add(time.Hour)
		from = append(from, teardown.Row{Time: at, Columns: map[string]any{"user": "octocat"}})
		to = append(to, teardown.Row{Time: at, Columns: map[string]any{"user": "octocat-new"}})
	}
	return map[string]map[string][]teardown.Row{"gh_contribution_day": {"octocat": from, "octocat-new": to}}
}

// accountRenameOf is the account rename in one store of a plan.
func accountRenameOf(t *testing.T, p Plan, store string) RenameItem {
	t.Helper()
	for _, st := range p.Stores {
		if st.Name != store {
			continue
		}
		for _, ri := range st.Renames {
			if ri.Rename.Account() {
				return ri
			}
		}
	}
	t.Fatalf("the plan has no account rename in %s", store)
	return RenameItem{}
}

// TestAnAccountRenameGitHubDoesNotConfirmRemovesNothing: -migrate asks GitHub
// by the account's id which login it has now, and removes rows only when the
// answer is the new login, in any case, since GitHub's logins are
// case-insensitive. The old login again is a rename that went back, a third
// login a rename the next start records, a 404 an account deleted or hidden,
// and a failure to answer is asked again: in each, every store's rename is
// noted or unreachable, and no row is counted to go, though the stores hold
// both logins' rows.
func TestAnAccountRenameGitHubDoesNotConfirmRemovesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		login  string
		err    error
		status Status
		says   string
	}{
		{login: "octocat-new", status: Pending, says: "GitHub answers account 583231 as octocat-new"},
		{login: "OctoCat-New", status: Pending, says: "GitHub answers account 583231 as octocat-new"},
		{login: "octocat", status: Noted, says: "as octocat again, so the rename went back"},
		{login: "octocat-third", status: Noted, says: "as octocat-third now, which the next start records"},
		{
			err: &ghapi.UnavailableError{Path: "/user/583231", Status: http.StatusNotFound}, status: Noted,
			says: "GitHub knows no account 583231 any more",
		},
		{err: errors.New("connection reset"), status: Unreachable, says: "GitHub did not answer for account 583231"},
	} {
		in, stores := pruneInput(t, supersededShapes())
		for _, s := range stores {
			s.doubled = accountDays(false)
		}
		in.State.RecordAccountRename(accountRenamed)
		in.Accounts = func(context.Context, string, int64) (string, error) { return c.login, c.err }
		p := Make(t.Context(), in)
		for _, store := range []string{"influxdb", "elasticsearch"} {
			ri := accountRenameOf(t, p, store)
			if ri.Status != c.status || !strings.Contains(ri.Check, c.says) {
				t.Errorf("GitHub answering %q, %v: %s is %s, checked as %q, want %s saying %q", c.login, c.err,
					store, ri.Status, ri.Check, c.status, c.says)
			}
			if want := map[bool]int{true: 2, false: 0}[c.status == Pending]; ri.Total() != want {
				t.Errorf("GitHub answering %q, %v: %s counts %v to go, want %d", c.login, c.err, store,
					ri.Doubled, want)
			}
		}
		chosen, _ := p.Pending(false)
		for _, ch := range chosen {
			if ch.Rename != nil && ch.Rename.Rename.Account() && c.status != Pending {
				t.Errorf("GitHub answering %q, %v: -migrate -yes would apply %s in %s", c.login, c.err,
					ch.Rename.Label(), ch.Store)
			}
		}
	}
}

// TestAnAccountRenameWithRowsDatedAfterItIsRefusedUntouched: a row of the old
// login dated after the rename was recorded, which none of this
// configuration's rows can be, is another configuration writing what GitHub
// now gives that login into the store. The plan notes it and removes nothing,
// and -migrate -yes, which reads the store again whatever the plan said,
// refuses the rename with the store untouched.
func TestAnAccountRenameWithRowsDatedAfterItIsRefusedUntouched(t *testing.T) {
	t.Parallel()
	in, stores := pruneInput(t, supersededShapes())
	for _, s := range stores {
		s.doubled = accountDays(true)
	}
	in.State.RecordAccountRename(accountRenamed)
	in.Accounts = func(context.Context, string, int64) (string, error) { return "octocat-new", nil }
	ri := accountRenameOf(t, Make(t.Context(), in), "influxdb")
	if ri.Status != Noted || !strings.Contains(ri.Evidence, "1 row of octocat dated after the rename was recorded") {
		t.Errorf("the plan says %s, %q, want the late row noted", ri.Status, ri.Evidence)
	}

	store := &pruningStore{fakeStore: stores["influxdb"]}
	a, _ := applyingIn(in, store)
	chosen := Chosen{
		Store: "influxdb", Destination: in.State.Stores["influxdb"].Destination,
		Rename: &RenameItem{
			Rename: accountRenamed.Rename(), Status: Pending, Doubled: map[string]int{"gh_contribution_day": 2},
		},
	}
	done, err := a.Apply(t.Context(), []Chosen{chosen})
	if err != nil || len(done.Results) != 1 || !errors.Is(done.Results[0].Err, teardown.ErrUntouched) ||
		!strings.Contains(done.Results[0].Err.Error(), "dated after the rename was recorded") {
		t.Fatalf("applied %+v, %v, want the rename refused untouched", done.Results, err)
	}
	if len(store.specs) != 0 {
		t.Errorf("a table was rewritten: %v", store.specs)
	}
	if rec := a.State.Stores["influxdb"]; rec != nil && !rec.Renames[accountRenamed.Key()].IsZero() {
		t.Errorf("the refused rename was recorded applied: %v", rec.Renames)
	}
}

// TestTheSQLFileSaysWhereAnAccountRenameIsLookedFor: the SQL file is handed a
// block for every measurement the rename is looked for in, which for an
// account's is every one with a user or org tag; the report said a
// full_name tag, a repository's.
func TestTheSQLFileSaysWhereAnAccountRenameIsLookedFor(t *testing.T) {
	t.Parallel()
	c := Chosen{Store: "sql", Rename: &RenameItem{Rename: accountRenamed.Rename(), In: ownedMeasurements()}}
	did := renameOutcome(c, nil, nil, nil).Did
	if !strings.Contains(did, "measurements with a user or org tag") || strings.Contains(did, "full_name") {
		t.Errorf("the SQL file's report says %q", did)
	}
}
