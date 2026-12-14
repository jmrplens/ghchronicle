package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// An account is known by its id. GitHub frees a renamed login at once, keeps
// no redirect from it (GET /users/{login} answers 404), and gives it to
// whoever asks next: AntFi03, a stargazer of one of this account's
// repositories renamed to antonfm-itx, names another account since
// 2026-11-06. So the configured account and each configured organization are
// recorded by id at the start of every process, and every other account a
// row names is remembered by the id beside its login (collect.LoginFields).

// AccountSeen is one account other than the configured ones, as the newest
// row that named it named it: its login and the UTC date it was last seen.
type AccountSeen struct {
	Login string `json:"login"`
	Seen  string `json:"seen"`
}

// accountForgotten is how long an account no row has named stays in
// accounts_seen: past it, what a rename would be compared with is stale, and
// the entry is about 40 bytes of a state file read at every start.
const accountForgotten = 180 * 24 * time.Hour

// AccountRename is the configured account, or a configured organization,
// answering under a login other than the one on record: Tag is the tag its
// rows are written under, user or org, and ID the account's GitHub id, which
// the rename kept.
type AccountRename struct {
	Tag  string `json:"tag"`
	ID   int64  `json:"id"`
	From string `json:"from"`
	// To is the login the id has now, rewritten when a later rename moves it
	// again, so every old login points at the current one.
	To    string    `json:"to"`
	Found time.Time `json:"found"`
	// By is what found it: "configured", a start whose configured login
	// GitHub no longer knows, or whose configured login was recorded under
	// another, older one.
	By string `json:"by"`
}

// Key names the rename in a store's record, beside the repository renames:
// "account/" and not "rename/", so an account's id and a repository's never
// name one record, and every 2.11.0 key keeps its meaning.
func (r AccountRename) Key() string {
	return "account/" + strconv.FormatInt(r.ID, 10) + "/" + r.From
}

// Rename is the rename as -migrate plans it, beside the repositories'.
func (r AccountRename) Rename() Rename {
	return Rename{AccountID: r.ID, Tag: r.Tag, From: r.From, To: r.To, Found: r.Found, By: r.By}
}

// RecordAccountRename keeps rn among the account renames, once by its Key,
// and points every earlier record of the same id at rn.To, so a chain A to B
// to C reads A to C and B to C; a return to a former login leaves no record
// of the round trip.
func (s *State) RecordAccountRename(rn AccountRename) {
	s.AccountRenames = slices.DeleteFunc(s.AccountRenames, func(old AccountRename) bool {
		return old.ID == rn.ID && strings.EqualFold(old.From, rn.To)
	})
	if strings.EqualFold(rn.From, rn.To) {
		return
	}
	known := false
	for i := range s.AccountRenames {
		if s.AccountRenames[i].ID != rn.ID {
			continue
		}
		s.AccountRenames[i].To = rn.To
		known = known || s.AccountRenames[i].Key() == rn.Key()
	}
	if !known {
		s.AccountRenames = append(s.AccountRenames, rn)
	}
}

// recordedAccount is the id on record for a login, and the spelling it is
// recorded under. GitHub's logins are case-insensitive (it answered
// JMRPLENS/GHCHRONICLE as jmrplens/ghchronicle), so a configuration that
// spells the login otherwise names the same account: the spelling recorded
// first, then any other.
func (s *State) recordedAccount(login string) (spelled string, id int64, known bool) {
	if id, known = s.AccountIDs[login]; known {
		return login, id, true
	}
	for _, k := range slices.Sorted(maps.Keys(s.AccountIDs)) {
		if strings.EqualFold(k, login) {
			return k, s.AccountIDs[k], true
		}
	}
	return "", 0, false
}

// AccountRefusedError is a start refused because a configured login does not
// lead to the account whose history the state file holds, or to any.
type AccountRefusedError struct{ Reason string }

func (e *AccountRefusedError) Error() string { return e.Reason }

// configured is one login of the configuration the start check asks about.
type configured struct {
	tag   string // user or org
	login string
	alias string
}

// accountAnswer is what the start check reads of one account.
type accountAnswer struct {
	ID         string `json:"id"`
	DatabaseID int64  `json:"databaseId"`
	Login      string `json:"login"`
}

// accountCheckQuery is one question for every configured login: the
// account's node id, its GitHub id and the login GitHub spells it with. One
// point, which replaces the node id question a fork's commits asked.
func accountCheckQuery(all []configured) string {
	var q strings.Builder
	q.WriteString("query accountCheck(")
	for i, c := range all {
		if i > 0 {
			q.WriteString(", ")
		}
		q.WriteString("$" + c.alias + ": String!")
	}
	q.WriteString(") {")
	for _, c := range all {
		if c.tag == "user" {
			q.WriteString(" " + c.alias + ": user(login: $" + c.alias + ") { id databaseId login }")
			continue
		}
		q.WriteString(" " + c.alias + ": organization(login: $" + c.alias + ") { databaseId login }")
	}
	q.WriteString(" }")
	return q.String()
}

// lookup is where GitHub names an account by its id: /user/{id} for a user,
// /organizations/{id} for an organization.
func lookup(tag string, id int64) string {
	if tag == "user" {
		return "/user/" + strconv.FormatInt(id, 10)
	}
	return "/organizations/" + strconv.FormatInt(id, 10)
}

// setting is the configuration setting a login came from, for a message.
func setting(tag string) string {
	if tag == "user" {
		return "targets.user"
	}
	return "targets.orgs"
}

// CheckAccounts asks GitHub, once a process, which account each configured
// login is, and holds the answer to the ids the state file recorded:
//
//   - a login with no id on record has its id recorded;
//   - a login GitHub answers with another account than the one on record
//     refuses the start, since collecting it would write a stranger's account
//     into the series of the one this state file holds;
//   - a login GitHub no longer knows, with an id on record, is followed: the
//     account's current login is asked by id, the run collects under it and
//     every start warns to update the setting, as a repository named under its
//     old name in targets.repos is collected under GitHub's;
//   - a login GitHub no longer knows, with no id on record, refuses the start,
//     naming GET /user/{id} as the way to find the new login.
//
// A failure to ask refuses nothing: it is warned of, and the next start asks
// again.
func (r *Runner) CheckAccounts(ctx context.Context) error {
	var all []configured
	if u := r.Cfg.Targets.User; u != "" {
		all = append(all, configured{tag: "user", login: u, alias: "u"})
	}
	for i, o := range r.Cfg.Targets.Orgs {
		all = append(all, configured{tag: "org", login: o, alias: "o" + strconv.Itoa(i)})
	}
	if len(all) == 0 {
		return nil
	}
	vars := map[string]any{}
	for _, c := range all {
		vars[c.alias] = c.login
	}
	answers := map[string]*accountAnswer{}
	err := r.API.GraphQLPartial(ctx, accountCheckQuery(all), vars, &answers)
	missing := map[string]bool{}
	if p, partial := errors.AsType[*ghapi.PartialError](err); partial {
		err = nil
		for _, e := range p.Errors {
			alias, _ := firstOf(e.Path)
			if e.Type == "NOT_FOUND" && alias != "" {
				missing[alias] = true
				continue
			}
			err = errors.Join(err, &ghapi.PartialError{Errors: []ghapi.GraphQLError{e}})
		}
	}
	if err != nil {
		r.Log.Warn("the configured accounts could not be asked for their ids; nothing is checked until the "+
			"next start", "err", err)
		return nil
	}
	if r.State.AccountIDs == nil {
		r.State.AccountIDs = map[string]int64{}
	}
	now := r.clock()
	for _, c := range all {
		a := answers[c.alias]
		switch {
		case a != nil && a.DatabaseID > 0:
			if refused := r.answered(c, a, now); refused != nil {
				return refused
			}
		case missing[c.alias]:
			if refused := r.follow(ctx, c, now); refused != nil {
				return refused
			}
		default:
			// An answer that names neither the account nor its absence
			// says nothing either way.
			r.Log.Warn("GitHub did not say which account a configured login is; nothing is checked until the "+
				"next start", "setting", setting(c.tag), "login", c.login)
		}
	}
	return nil
}

// firstOf is the first element of a GraphQL error's path, the alias in an
// aliased query.
func firstOf(path []any) (string, bool) {
	if len(path) == 0 {
		return "", false
	}
	s, ok := path[0].(string)
	return s, ok
}

// answered holds what GitHub answered for one configured login to the record.
func (r *Runner) answered(c configured, a *accountAnswer, now time.Time) error {
	if c.tag == "user" && a.ID != "" {
		r.accountNodeID = a.ID
	}
	// Recorded, and compared, as GitHub spells the login, which is how the
	// rows a rename leaves are tagged by the account families that read the
	// account itself; a configuration that spells it in another case names
	// the same account, and changing only that is no rename.
	login := a.Login
	if login == "" {
		login = c.login
	}
	spelled, recorded, known := r.State.recordedAccount(c.login)
	switch {
	case known && recorded != a.DatabaseID:
		return &AccountRefusedError{fmt.Sprintf("%s %s is now account %d, not %d whose history this state file "+
			"holds; GET %s names the login %d has now. Collecting it would write another account into the same "+
			"series: set %s to that login, or start from another state file and stores to collect the new account",
			setting(c.tag), c.login, a.DatabaseID, recorded, lookup(c.tag, recorded), recorded, setting(c.tag))}
	case known:
		if spelled != login {
			delete(r.State.AccountIDs, spelled)
			r.State.AccountIDs[login] = recorded
		}
		return nil
	}
	// Recorded under an older login: the configuration was edited to follow a
	// rename the record has not seen, and the rows under the older login are
	// that account's history.
	for _, old := range slices.Sorted(maps.Keys(r.State.AccountIDs)) {
		if r.State.AccountIDs[old] == a.DatabaseID && !strings.EqualFold(old, login) {
			r.State.RecordAccountRename(AccountRename{
				Tag: c.tag, ID: a.DatabaseID, From: old, To: login, Found: now, By: "configured",
			})
		}
	}
	r.State.AccountIDs[login] = a.DatabaseID
	return nil
}

// follow is a configured login GitHub no longer knows: followed by its id
// when the record holds one.
func (r *Runner) follow(ctx context.Context, c configured, now time.Time) error {
	spelled, recorded, known := r.State.recordedAccount(c.login)
	if !known {
		return &AccountRefusedError{fmt.Sprintf("%s %s is no account GitHub knows; a renamed account keeps no "+
			"redirect from its old login, and GET /user/{id}, or /organizations/{id}, with the account's id names the "+
			"login it has now", setting(c.tag), c.login)}
	}
	var current struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	}
	_, _, err := r.API.GetJSON(ctx, lookup(c.tag, recorded), &current, "")
	if u, gone := errors.AsType[*ghapi.UnavailableError](err); gone && u.Status == http.StatusNotFound {
		return &AccountRefusedError{fmt.Sprintf("%s %s is no account GitHub knows, and account %d, whose history "+
			"this state file holds under it, answers 404 at GET %s: deleted, or hidden by GitHub", setting(c.tag),
			c.login, recorded, lookup(c.tag, recorded))}
	}
	if err != nil || current.Login == "" {
		r.Log.Warn("the configured account could not be followed by its id; nothing is checked until the next start",
			"setting", setting(c.tag), "login", c.login, "id", recorded, "err", err)
		return nil
	}
	r.Log.Warn(fmt.Sprintf("%s names %s, which GitHub now calls %s (id %d); set %s: %s", setting(c.tag), c.login,
		current.Login, recorded, setting(c.tag), current.Login))
	r.State.RecordAccountRename(AccountRename{
		Tag: c.tag, ID: recorded, From: spelled, To: current.Login, Found: now, By: "configured",
	})
	r.State.AccountIDs[current.Login] = recorded
	if c.tag == "user" {
		r.Cfg.Targets.User = current.Login
		r.accountNodeID = ""
		return nil
	}
	for i, o := range r.Cfg.Targets.Orgs {
		if o == c.login {
			r.Cfg.Targets.Orgs[i] = current.Login
		}
	}
	return nil
}

// learnAccounts reads, from the points a family is about to hand the sinks,
// every account a login field names with its id: a new id is kept, a known
// one refreshes the day it was seen, and a known one under another login
// takes the new login and is warned of once a process. It reads the points
// before Settle, so every member of a folded second is seen.
//
// Nothing else follows: no mark is keyed by another account's login, and the
// login being a field, a rename doubles no row in a store that holds this
// release's shape. Two logins that differ only by a trailing [bot] are one
// spelling of an app, never a rename.
func (r *Runner) learnAccounts(points []sink.Point) {
	today := r.clock().UTC().Format(time.DateOnly)
	for _, p := range points {
		for _, a := range collect.AccountsOf(p) {
			if r.State.AccountsSeen == nil {
				r.State.AccountsSeen = map[string]AccountSeen{}
			}
			key := strconv.FormatInt(a.ID, 10)
			was, known := r.State.AccountsSeen[key]
			if known && was.Login != a.Login && !collect.SameAccountLogin(was.Login, a.Login) {
				r.warnOnce("account renamed: rows read from now on carry the new login, and a row already stored "+
					"keeps the old one until it is read again", "id", a.ID, "from", was.Login, "to", a.Login,
					"measurement", p.Measurement)
			}
			login := a.Login
			if known && collect.SameAccountLogin(was.Login, a.Login) {
				login = was.Login
			}
			r.State.AccountsSeen[key] = AccountSeen{Login: login, Seen: today}
		}
	}
}

// forgetAccounts drops every account no row has named for accountForgotten.
func (r *Runner) forgetAccounts(now time.Time) {
	for key, a := range r.State.AccountsSeen {
		seen, err := time.Parse(time.DateOnly, a.Seen)
		if err != nil || now.Sub(seen) > accountForgotten {
			delete(r.State.AccountsSeen, key)
		}
	}
}
