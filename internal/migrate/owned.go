package migrate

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

	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// accountTags is the tags that say whose rows these are: the configured
// account's login, or a configured organization's. The only tags that hold a
// login since 2.12.0, beside the repository's owner (tagLogins says so of
// every tag), which is why a rename of the account itself is looked for in
// them and nowhere else.
var accountTags = []string{"user", "org"}

// Owned is, by measurement, the account tag of every measurement that carries
// one, from identity.json: where a rename of the configured account or of a
// configured organization leaves rows under both logins. GitHub's logins of
// users and organizations share one namespace, so a login in either tag is
// one account.
func Owned() map[string]string {
	out := map[string]string{}
	for m, tags := range identity() {
		for _, t := range accountTags {
			if slices.Contains(tags, t) {
				out[m] = t
			}
		}
	}
	return out
}

// ownedMeasurements is Owned's measurements, sorted.
func ownedMeasurements() []string { return slices.Sorted(maps.Keys(Owned())) }

// lookedIn is the measurements a rename is looked for in: those with a
// full_name tag for a repository's, and those with an account tag for an
// account's.
func lookedIn(rn run.Rename) []string {
	if rn.Account() {
		return ownedMeasurements()
	}
	return Named()
}

// naming is how a rename reads one measurement's rows under the new name.
func naming(measurement string, rn run.Rename) teardown.Naming {
	if rn.Account() {
		return teardown.AccountNaming(Owned()[measurement], rn.From, rn.To)
	}
	return teardown.RepoNaming(rn.From, rn.To)
}

// AccountResolver asks GitHub which login an account has now, by its id: GET
// /user/{id} for a user's, /organizations/{id} for an organization's.
type AccountResolver func(ctx context.Context, tag string, id int64) (string, error)

// checkAccount is what GitHub's answer for a renamed account says of the
// rename: the id has to answer as the new login, since one that answers as
// the old login renamed back, and one that answers as a third is a rename the
// start records first.
func (in *Input) checkAccount(ctx context.Context, f *renameFound) {
	if in.Accounts == nil {
		f.verdict = notAsked
		if !in.TrustRecord {
			f.check = fmt.Sprintf("GitHub was not asked whether account %d is still %s, which -migrate -yes asks "+
				"before anything is removed", f.AccountID, f.To)
		}
		return
	}
	login, err := in.Accounts(ctx, f.Tag, f.AccountID)
	var gone *ghapi.UnavailableError
	switch {
	case errors.As(err, &gone) && gone.Status == http.StatusNotFound:
		f.verdict, f.check = goneAccount, fmt.Sprintf("GitHub knows no account %d any more, deleted or hidden, "+
			"so nothing says whose the rows under %s are; they are left as they are", f.AccountID, f.To)
	case err != nil:
		f.verdict, f.check = silent, fmt.Sprintf("GitHub did not answer for account %d, which is asked before "+
			"anything is removed: %s", f.AccountID, oneLine(err.Error()))
	// GitHub's logins are case-insensitive, and so is the comparison.
	case strings.EqualFold(login, f.To):
		f.verdict, f.check = confirmed, fmt.Sprintf("GitHub answers account %d as %s", f.AccountID, f.To)
	case strings.EqualFold(login, f.From):
		f.verdict, f.check = refused, fmt.Sprintf("GitHub serves account %d as %s again, so the rename went back "+
			"and its rows are left as they are", f.AccountID, f.From)
	default:
		f.verdict, f.check = refused, fmt.Sprintf("GitHub serves account %d as %s now, which the next start "+
			"records; its rows are left until it is on record", f.AccountID, login)
	}
}

// renameSQLOf is a rename as one DELETE of a measurement, a repository's or
// an account's.
func renameSQLOf(measurement string, rn run.Rename) string {
	if rn.Account() {
		return accountSQL(measurement, rn)
	}
	return renameSQL(measurement, rn)
}

// accountSQL is an account's rename as one DELETE of a measurement in
// PostgreSQL: the rows under the old login, dated before the rename was
// recorded, whose instant and every other tag, read under the new login,
// a row under the new login holds, with the fold's guard renameSQL has. The
// owner and the owner part of full_name read as the new login too, since
// every repository of the account was renamed with it. Every column but the
// login and the time is read through to_jsonb, for renameSQL's reason.
func accountSQL(measurement string, rn run.Rename) string {
	table := `"` + measurement + `"`
	tags, _ := Tags(measurement)
	tag := Owned()[measurement]
	from, to := sqlLiteral(rn.From), sqlLiteral(rn.To)
	jsonOf := func(alias, column string) string { return "(to_jsonb(" + alias + ") ->> " + sqlLiteral(column) + ")" }
	same := []string{`n."` + tag + `" = ` + to, `n."time" = o."time"`}
	for _, t := range tags {
		if t == tag {
			continue
		}
		old := coalesce(jsonOf("o", t), "''")
		read := old
		switch t {
		case "owner":
			read = "CASE WHEN " + old + " = " + from + " THEN " + to + " ELSE " + old + " END"
		case "full_name":
			prefix := sqlLiteral(rn.From + "/")
			read = "CASE WHEN left(" + old + ", " + strconv.Itoa(len(rn.From)+1) + ") = " + prefix + " THEN " + to +
				" || substr(" + old + ", " + strconv.Itoa(len(rn.From)+1) + ") ELSE " + old + " END"
		}
		same = append(same, coalesce(jsonOf("n", t), "''")+" = "+read)
	}
	if fold := sink.FoldCount(measurement); fold != "" {
		same = append(same, coalesce(jsonOf("o", fold)+asNumeric, "1")+" <= "+
			coalesce(jsonOf("n", fold)+asNumeric, "1"))
	}
	return "DELETE FROM " + table + ` o WHERE o."` + tag + `" = ` + from + ` AND o."time" < ` +
		sqlLiteral(rn.Found.UTC().Format(time.RFC3339Nano)) + " AND EXISTS (SELECT 1 FROM " + table + " n WHERE " +
		strings.Join(same, " AND ") + ")"
}

// configuredSetting is the configuration setting an account tag's login comes
// from, for a sentence.
func configuredSetting(tag string) string {
	if tag == "org" {
		return "targets.orgs"
	}
	return "targets.user"
}
