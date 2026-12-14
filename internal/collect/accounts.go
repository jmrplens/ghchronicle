package collect

import (
	"strconv"
	"strings"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// A login is a value, never the key of somebody else's row. GitHub frees a
// renamed login at once, keeps no redirect from it (all 26 stored logins that
// no longer resolve answered GET /users/{login} with 404 on 2026-12-14), and
// gives it to whoever asks next: AntFi03, a stargazer of TFG-TFM_EPS renamed
// to antonfm-itx, names another account since 2026-11-06. Up to 2.11.0
// fourteen measurements tagged a row about somebody else with their login, so
// a pass that read the item again after a rename wrote it a second time
// beside the first: four stars, three forks and an issue here. Each now
// carries the login as a field, written on every row with the fallback the tag
// had, and the account's GitHub id beside it wherever the answer already
// carries one, and tells two items apart by what GitHub names the item by.

// actorFields is what every GraphQL actor a row names is asked for: the login,
// whether it is an app (GraphQL spells an app's login without the [bot] REST
// gives it, see appLogin), and the account's id, which no rename changes.
// Every concrete actor but EnterpriseUserAccount has a databaseId; asked
// through the interface it is refused, so each type is named. Scalars add no
// point: pullsQuery's shape cost 6 with them and without them.
const actorFields = "login __typename ... on User { databaseId } ... on Bot { databaseId } " +
	"... on Mannequin { databaseId } ... on Organization { databaseId }"

// LoginField is one field that names another account by login, and the field
// beside it holding that account's GitHub id.
type LoginField struct {
	Login string
	// ID is the field of the account's id, "" where the row carries none,
	// and then Why says why not.
	ID  string
	Why string
}

// LoginFields is, by measurement, every field that holds the login of an
// account other than the configured one where a tag held it up to 2.11.0, and
// every such field a later release adds. The runner learns each account's id
// from them (learnAccounts), and a test holds every point of the fake's sweep
// to carrying the id each names.
var LoginFields = map[string][]LoginField{
	"gh_star": {{Login: "stargazer", ID: "stargazer_id"}},
	// fork_id beside these names the fork repository, which is what tells two
	// forks of one second apart; the owner's id is in the same answer.
	"gh_fork":                {{Login: "forked_by", ID: "forked_by_id"}},
	"gh_issue":               {{Login: "author_login", ID: "author_id"}},
	"gh_pull_request":        {{Login: "author_login", ID: "author_id"}},
	"gh_pull_request_review": {{Login: "author_login", ID: "author_id"}, {Login: "reviewer_login", ID: "reviewer_id"}},
	"gh_review_thread":       {{Login: "author_login", ID: "author_id"}},
	"gh_discussion":          {{Login: "author_login", ID: "author_id"}},
	"gh_discussion_comment":  {{Login: "author_login", ID: "author_id"}},
	"gh_issue_event": {
		{Login: "actor_login", ID: "actor_id"},
		{Login: "mentioned_login", ID: "mentioned_id"},
		{Login: "requested_reviewer_login", ID: "requested_reviewer_id"},
		{Login: "review_requester_login", ID: "review_requester_id"},
	},
	"gh_workflow_run": {{Login: "actor_login", Why: "the run listing's decoded type would change, and every " +
		"listing be asked once at full price, 393 pages a day measured, for a run its own id already names"}},
	"gh_repo_activity": {{Login: "actor_login", Why: "the row names every actor of its second, so one id " +
		"would name one of them, and 152 listing pages a day would be asked once"}},
	"gh_rule_suite":        {{Login: "actor_login", ID: "actor_id"}},
	"gh_rule_failure":      {{Login: "actor_login", ID: "actor_id"}},
	"gh_sponsorship":       {{Login: "party", ID: "party_id"}},
	"gh_sponsors_activity": {{Login: "party", ID: "party_id"}},
}

// noLogin says a login field holds one of the words written where GitHub
// names no account: nobody, a deleted account, a party hidden by its privacy.
func noLogin(login string) bool {
	return login == "" || login == noneTag || login == ghostLogin || login == privateParty
}

// NoLogin is noLogin for the runner and the tests: a value of a login field
// that names no account, so no id stands beside it.
func NoLogin(login string) bool { return noLogin(login) }

// ghostLogin is what a row says of an account GitHub has deleted, which it
// answers as a null actor, and REST's own name for every such account.
const ghostLogin = "(ghost)"

// privateParty is what a sponsorship says of a party hidden by its privacy.
const privateParty = "private"

// SameAccountLogin says two logins of one id are one spelling of it, never a
// rename: an app's login is spelled with [bot] by REST and without it by
// GraphQL, and a road this package missed would otherwise read as a rename.
func SameAccountLogin(a, b string) bool {
	return strings.TrimSuffix(a, "[bot]") == strings.TrimSuffix(b, "[bot]")
}

// accountID is an actor's GitHub id, 0 where the answer named none: a deleted
// account, or EnterpriseUserAccount, which has no databaseId.
func accountID(a *actor) int64 {
	if a == nil {
		return 0
	}
	return a.DatabaseID
}

// withID writes an account's id beside its login, and nothing where there is
// none, so the field is absent rather than a 0 that names nobody.
func withID(fields map[string]any, field string, id int64) {
	if id > 0 {
		fields[field] = id
	}
}

// memberOf is the id that tells one item of a folded second from another, as
// Point.Member holds it: "" where the answer carried none, which is never
// folded with another.
func memberOf(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// NamedAccount is one account a point names in a login field, with its id.
type NamedAccount struct {
	Login string
	ID    int64
}

// AccountsOf reads, from one point, every account a login field names with
// its id, the logins that name no account and a folded row's joined logins
// left out. The runner learns renames from them.
func AccountsOf(p sink.Point) []NamedAccount {
	var out []NamedAccount
	for _, f := range LoginFields[p.Measurement] {
		if f.ID == "" {
			continue
		}
		login, _ := p.Fields[f.Login].(string)
		id, ok := sink.Int64Field(p.Fields[f.ID])
		if !ok || id <= 0 || noLogin(login) || strings.Contains(login, ",") {
			continue
		}
		out = append(out, NamedAccount{Login: login, ID: id})
	}
	return out
}
