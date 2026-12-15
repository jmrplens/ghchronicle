package migrate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// asNumeric casts a value read out of a row's JSON so it compares as a number.
const asNumeric = "::numeric"

// A repository renamed or transferred keeps every row written under its old
// name, and every read after the rename writes its window again under the new
// one: the same run, commit or traffic day is then a row under each name. A
// rename is not a registry entry: it changes a tag's value, not its key, and
// happens at run time to any repository, so the Registry and its tests know
// nothing of it. identity.json does: what it gives a full_name tag is where a
// rename is looked for (Named). Each is a run.Rename, found in the state
// file, in a store or on GitHub, and each store keeps, by its Key, when the
// old name's copy of what the new name holds was removed there and in which
// measurements, since a removal is settled only where it was looked for.
//
// Only that copy goes. What only the old name holds stays under it: much of
// it is history GitHub no longer serves, and moving it under the new name
// would rewrite every table the name is in, for rows that are not doubles.

// Resolver asks GitHub what each repository name is now, following renames.
// A name absent from the answer with no error is one GitHub knows nothing
// at; with an error, one whose question may not have been answered.
type Resolver func(ctx context.Context, names []string) (map[string]collect.Followed, error)

// RenameItem is one rename in one store.
type RenameItem struct {
	Rename run.Rename
	Status Status
	// Found is what found the rename, a clause for each thing that did.
	Found []string
	// Check is what GitHub answered for the old name, as a clause, and
	// empty where it was not asked: a start asks GitHub nothing.
	Check string
	// Doubled is, by measurement, how many rows of the old name the store
	// holds under the new one too, which are what applying removes. Only
	// the measurements that hold one.
	Doubled map[string]int
	// Left is the rows both names hold that are left, one sentence each.
	Left []string
	// Kept is how many rows of the old name stay under it once applying
	// has removed what Doubled counts, and Counted whether -migrate counted
	// them: a start counts nothing.
	Kept    int
	Counted bool
	// Waiting is the measurements whose InfluxDB 3 table a rewrite set
	// aside and has not written back: they answered the count short, and
	// applying writes them back before anything is counted there again.
	Waiting []string
	// Carries is the changes whose refill writes a copy of a table with a
	// full_name tag back in the store, owed by its record or pending in its
	// plan. The copy holds the old name's rows as they were, so the rename
	// waits for that refill and counts those tables again after it, whatever
	// the store holds before.
	Carries []string
	// Evidence is what decided the status, and Action what applying does.
	// Commands is what somebody else has to run where ghchronicle cannot.
	Evidence string
	Action   string
	Commands []string
	// Recorded says the record settled the item and the store was not asked.
	Recorded bool
	// Undirected says nothing found which of the two names is the newer:
	// From and To are in the order of the names, and a start says both
	// names without calling either the old one.
	Undirected bool
	// In is the measurements the rename is looked for in here: every one
	// with a full_name tag where -migrate counts the store, and where it
	// cannot be asked, those its record does not say it was settled in.
	// What a removal is recorded as settled in.
	In []string
	// Unsettled is the measurements of relisted that a rename the store's
	// record says was removed was never looked for in: the list it was
	// looked for in then lacked them.
	Unsettled []string
	// listed is how many measurements with a full_name tag the record of a
	// removal names, none for a record made before it named any.
	listed int
}

// Label names the rename the way every line about it does.
func (ri RenameItem) Label() string {
	if ri.Rename.Account() {
		return fmt.Sprintf("account rename %s to %s (id %d)", ri.Rename.From, ri.Rename.To, ri.Rename.AccountID)
	}
	return fmt.Sprintf("rename %s to %s (id %d)", ri.Rename.From, ri.Rename.To, ri.Rename.RepoID)
}

// Total is how many rows applying removes from the store.
func (ri RenameItem) Total() int {
	n := 0
	for _, c := range ri.Doubled {
		n += c
	}
	return n
}

// renameWindow is how far back a start asks a store for a repository id under
// two names: a rename older than that has been warned of at every start for
// a month, and -migrate, which reads every row, still finds it.
const renameWindow = 30 * 24 * time.Hour

// renamedOnlyByYes is why a start never removes a rename's doubles on its
// own.
const renamedOnlyByYes = "a rename's doubles are removed only by -migrate -yes, which asks GitHub again whether the old " +
	"name still leads to the same repository: the store's own rows are the only copy of what GitHub no longer serves"

// accountWide is every measurement an account-wide family names a repository
// in. A per-repository family names only the repositories the configuration
// covers (run.PerRepository), which the listing knows by id across a rename;
// an account family names whatever GitHub answered it with, somebody else's
// repository, one the filter sets aside or one deleted since, and only GitHub
// says where such a name leads now, so -migrate asks it about every one the
// configuration does not collect. Up to 2.11.0's release it held the first
// five alone, and a rename of a repository named only by the others, a
// contribution day, an event of the feed, a line of the billing report, was
// never found. TestAccountWideIsEveryMeasurementAnAccountFamilyNamesARepositoryIn
// holds it to what each family writes on the fake.
var accountWide = []string{
	"gh_star_given", "gh_external_contribution", "gh_upstream_repo", "gh_discussion_comment", "gh_notification",
	"gh_advisory_fix", "gh_advisory_reported", "gh_billing_usage", "gh_contribution_day_repo",
	"gh_contribution_repo", "gh_event", "gh_issue_comment", "gh_org_billing_usage", "gh_package",
	"gh_package_version", "gh_pinned_item", "gh_repo_archived", "gh_repo_created", "gh_repo_policy",
	"gh_repo_total",
}

// relisted is the measurements with a full_name tag that the list a rename
// is looked for in lacked when builds of 2.11.0 before its release recorded
// removals, since the sweep identity.json is made from wrote none of them. A
// removal on record is looked for again in these alone, where the record does
// not name them. A measurement a later release adds reopens nothing: its
// collector writes the name GitHub answers with when it reads, so it holds no
// row of a name given up before it was first written, and a record that lacks
// it is settled. One found missing from the list after a removal was recorded
// belongs here.
var relisted = []string{"gh_contribution_day_repo", "gh_issue_event", "gh_repo_archived", "gh_repo_created"}

// followTheName is the tags a rename changes with the full name: what two
// rows of one item under the two names differ by.
var followTheName = []string{"full_name", "owner", "repo"}

// verdict is what GitHub said of a rename's old name.
type verdict int

const (
	// notAsked: GitHub was not asked, which a start never does.
	notAsked verdict = iota
	// confirmed: the old name leads to the same id.
	confirmed
	// refused: the old name leads to another repository, which took it.
	refused
	// gone: the old name leads nowhere.
	gone
	// silent: GitHub did not answer for it.
	silent
	// goneAccount: the account's id leads nowhere, deleted or hidden.
	goneAccount
)

// renameFound is one rename as the plan found it, before any store is asked
// about its rows.
type renameFound struct {
	run.Rename
	found   []string
	verdict verdict
	check   string
	// tied says that only a store found it, whose newest rows under the two
	// names are at one instant, so From and To are in the order of their
	// names and nothing says which is the newer: what a measurement dated
	// by its event, a star or a comment, holds once a re-read wrote its
	// newest row again under the new name.
	tied bool
}

// renames finds every rename, checks each with GitHub where the plan may ask
// it, and says, store by store, what each store holds of it. After every
// store's registry items, since a rename found in one store is a rename in
// every other.
func (in *Input) renames(ctx context.Context, p *Plan, byName map[string]teardown.Inspector) {
	stores := storesOf(in.Config)
	found := map[string]*renameFound{}
	add := func(rn run.Rename, how string, tied bool) {
		if rn.From == "" || rn.To == "" || rn.From == rn.To || rn.RepoID <= 0 && !rn.Account() {
			return
		}
		key := rn.Key()
		if f := found[key]; f != nil {
			if !slices.Contains(f.found, how) {
				f.found = append(f.found, how)
			}
			f.tied = f.tied && tied
			return
		}
		found[key] = &renameFound{Rename: rn, found: []string{how}, tied: tied}
	}
	in.recorded(add)
	askErrs := map[string]error{}
	for i, st := range stores {
		sp := &p.Stores[i]
		if st.reach != asked || sp.Err != nil {
			continue
		}
		askErrs[st.name] = in.renamedIn(ctx, st, sp, byName[st.name], add)
	}
	var answers map[string]collect.Followed
	var resolveErr error
	if in.Resolve != nil {
		answers, resolveErr = in.followed(ctx, p, stores, byName, found, add)
	}
	orient(found, answers)
	keys := slices.Sorted(maps.Keys(found))
	for _, key := range keys {
		if found[key].Account() {
			in.checkAccount(ctx, found[key])
			continue
		}
		in.check(found[key], answers, resolveErr)
	}
	for i, st := range stores {
		sp := &p.Stores[i]
		if st.reach == untouched || sp.Err != nil {
			continue
		}
		for _, key := range keys {
			sp.Renames = append(sp.Renames, in.renameIn(ctx, st, sp, byName[st.name], found[key], askErrs[st.name]))
		}
	}
}

// recorded adds every rename the state file records: the repositories' the
// listing found, and the configured account's own and its organizations',
// which only the start finds, since GitHub answers an old login 404 and no
// stored row carries the account's id beside the Account tag.
func (in *Input) recorded(add func(run.Rename, string, bool)) {
	for _, rn := range in.State.Renames {
		add(rn, fmt.Sprintf("the state file records it, found by the %s on %s", rn.By,
			rn.Found.UTC().Format(time.DateOnly)), false)
	}
	for _, ar := range in.State.AccountRenames {
		add(ar.Rename(), fmt.Sprintf("the state file records it, found at a start on %s, %s naming %s",
			ar.Found.UTC().Format(time.DateOnly), configuredSetting(ar.Tag), ar.From), false)
	}
}

// renamedIn asks one store for every repository id it holds under more than
// one name, and adds each older name as a rename to the newest. A start asks
// only for the last days, by reads alone; InfluxDB 2 is never asked, since
// nothing can be removed from it.
func (in *Input) renamedIn(ctx context.Context, st store, sp *StorePlan, asker teardown.Inspector,
	add func(run.Rename, string, bool),
) error {
	if in.StoreTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.StoreTimeout)
		defer cancel()
	}
	if sp.Server == "" && asker != nil {
		server, err := asker.Describe(ctx)
		if err != nil {
			return err
		}
		sp.Server = server
	}
	if isInfluxDB2(sp.Server) {
		return nil
	}
	finder, ok := asker.(teardown.Finder)
	if !ok {
		return errors.New("this store cannot be asked which repository ids it holds under two names")
	}
	var since time.Time
	ask := finder.Renamed
	if in.TrustRecord {
		since = in.Now.Add(-renameWindow)
		if g, glances := asker.(teardown.Glancer); glances {
			ask = g.RenamedLately
		}
	}
	ids, err := ask(ctx, since)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if len(id.Names) < 2 {
			continue
		}
		to := id.Names[len(id.Names)-1]
		where := ""
		if len(id.In) > 0 {
			where = " in " + quoted(id.In)
		}
		for _, n := range id.Names[:len(id.Names)-1] {
			add(run.Rename{RepoID: id.RepoID, From: n.FullName, To: to.FullName, Found: in.Now, By: "store"},
				fmt.Sprintf("%s holds id %d under both names%s, %s last on %s", st.name, id.RepoID, where,
					n.FullName, n.Last.UTC().Format(time.DateOnly)), n.Last.Equal(to.Last))
		}
	}
	return nil
}

// followed asks GitHub, in one question, what every old name found so far is
// now, and every name the account-wide measurements hold that the
// configuration does not collect, which is how a rename of somebody else's
// repository, or of one of the account's own the filter sets aside, is found:
// a name answered with another is one.
func (in *Input) followed(ctx context.Context, p *Plan, stores []store, byName map[string]teardown.Inspector,
	found map[string]*renameFound, add func(run.Rename, string, bool),
) (map[string]collect.Followed, error) {
	held := in.othersHeld(ctx, p, stores, byName)
	names := slices.Sorted(maps.Keys(held))
	asked := maps.Clone(held)
	for _, key := range slices.Sorted(maps.Keys(found)) {
		f := found[key]
		if f.Account() {
			continue
		}
		// Both names of a tied rename, which orient needs to say which
		// is the newer.
		for i, name := range []string{f.From, f.To} {
			if !asked[name] && (i == 0 || f.tied) {
				asked[name] = true
				names = append(names, name)
			}
		}
	}
	answers, err := in.Resolve(ctx, names)
	var nowhere []string
	for name := range held {
		f, ok := answers[name]
		switch {
		case !ok && err == nil:
			nowhere = append(nowhere, name)
		case ok && f.Name != name:
			add(run.Rename{RepoID: f.ID, From: name, To: f.Name, Found: in.Now, By: "github"},
				fmt.Sprintf("the account-wide measurements name %s, which GitHub answers with another name", name),
				false)
		}
	}
	if len(nowhere) > 0 {
		slices.Sort(nowhere)
		p.Notes = append(p.Notes, fmt.Sprintf("%d %s that the account-wide measurements name (stars given, work "+
			"elsewhere, the event feed, the inbox, the billing report and the rest) and the configuration does "+
			"not collect lead to no repository on GitHub, deleted or never shown to this token, so nothing says "+
			"whose they are now, and their rows are left as they are: %s", len(nowhere),
			plural(len(nowhere), "repository", "repositories"), sample(nowhere)))
	}
	if err != nil {
		p.Notes = append(p.Notes, "GitHub did not answer for every repository name it was asked about, so a rename "+
			"of a repository the configuration does not collect may not be listed: "+oneLine(err.Error()))
	}
	return answers, err
}

// othersHeld is every name the account-wide measurements of the stores that
// can be asked hold of a repository the configuration does not collect. A
// store that fails the question adds nothing: the names are a search for
// renames, and the ones found from the stores and the state file stand alone.
func (in *Input) othersHeld(ctx context.Context, p *Plan, stores []store,
	byName map[string]teardown.Inspector,
) map[string]bool {
	held := map[string]bool{}
	for i, st := range stores {
		if st.reach != asked || p.Stores[i].Err != nil || byName[st.name] == nil ||
			isInfluxDB2(p.Stores[i].Server) {
			continue
		}
		for _, m := range accountWide {
			spread, err := byName[st.name].Spread(ctx, m, []teardown.Distinct{namesIn(m)})
			if err != nil {
				continue
			}
			for _, name := range spread.Values["full_name"] {
				if isRepoName(name) {
					held[name] = true
				}
			}
		}
	}
	repos, _ := in.list(ctx)
	for name := range held {
		if slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(name, r) }) {
			delete(held, name)
		}
	}
	return held
}

// namesIn is the question that reads the names of repositories one
// account-wide measurement holds. A pinned gist is a row of gh_pinned_item
// whose full_name is the account's login and the gist's hash, the shape of a
// repository's name that no repository answers to, so asked about it would be
// listed as a repository that leads nowhere at every -migrate; its kind field
// is what says it is a gist, and every store othersHeld asks reads a field as
// a column beside the tags (measured on InfluxDB 3 Enterprise 3.12.3, where
// kind is a Utf8 column of the catalog).
func namesIn(measurement string) teardown.Distinct {
	d := teardown.Distinct{Tag: "full_name"}
	if measurement == "gh_pinned_item" {
		d.ExceptTag, d.Except = "kind", "gist"
	}
	return d
}

// isRepoName says whether a full_name tag names a repository, an owner and a
// name. A row about no repository, a line of the billing report of none,
// holds the empty tag's sentinel there, which is no name GitHub can be asked
// about: collect.FollowNames drops it unasked, and counted here it would be
// listed as a repository that leads nowhere.
func isRepoName(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	return ok && owner != "" && repo != "" && !strings.Contains(repo, "/")
}

// orient puts each tied rename the right way round, or drops it for the same
// rename another source found the right way round. Another source's word, a
// rename on record or a store whose newest rows say it, is taken first; then
// GitHub's, which answers both names with the one it serves now. A tied
// rename neither settles stays as it is, and says so: a start, which asks
// GitHub nothing, warns of it without naming a direction, and -migrate
// refuses it when GitHub still serves the name it would remove.
func orient(found map[string]*renameFound, answers map[string]collect.Followed) {
	for _, key := range slices.Sorted(maps.Keys(found)) {
		f := found[key]
		if f == nil || !f.tied {
			continue
		}
		back := run.Rename{RepoID: f.RepoID, From: f.To, To: f.From, Found: f.Found, By: f.By}
		if r := found[back.Key()]; r != nil && !r.tied {
			r.found = appendNew(r.found, f.found...)
			delete(found, key)
			continue
		}
		from, fromOK := answers[f.From]
		to, toOK := answers[f.To]
		switch {
		case fromOK && toOK && from.ID == f.RepoID && to.ID == f.RepoID && from.Name == f.From && to.Name == f.From:
			delete(found, key)
			if r := found[back.Key()]; r != nil {
				r.found, r.tied = appendNew(r.found, f.found...), false
				continue
			}
			found[back.Key()] = &renameFound{Rename: back, found: f.found}
		case fromOK && from.ID == f.RepoID && from.Name == f.To:
			f.tied = false
		}
	}
}

// appendNew is list with every one of more it does not hold yet.
func appendNew(list []string, more ...string) []string {
	for _, m := range more {
		if !slices.Contains(list, m) {
			list = append(list, m)
		}
	}
	return list
}

// check is what GitHub's answer for a rename's old name says of it. The old
// name has to lead to the same id: one that leads to another has been taken
// by another repository since, whose rows its name may hold.
func (in *Input) check(f *renameFound, answers map[string]collect.Followed, err error) {
	if in.Resolve == nil {
		f.verdict = notAsked
		// A start asks GitHub nothing and prints no plan; a dry run
		// without a token says what it could not check.
		switch {
		case in.TrustRecord:
		case f.tied:
			f.check = fmt.Sprintf("the newest rows under %s and %s are at one instant, so the store does not say "+
				"which name is the newer, and GitHub was not asked, which -migrate -yes asks before anything is "+
				"removed", f.From, f.To)
		default:
			f.check = fmt.Sprintf("GitHub was not asked whether %s still leads to id %d, which -migrate -yes "+
				"asks before anything is removed", f.From, f.RepoID)
		}
		return
	}
	a, ok := answers[f.From]
	switch {
	case !ok && err != nil:
		f.verdict, f.check = silent, "GitHub did not answer for "+f.From+", which is asked before anything "+
			"is removed: "+oneLine(err.Error())
	case !ok:
		f.verdict, f.check = gone, "GitHub knows no repository at "+f.From+" any more, so nothing says the rows "+
			"under it are the same repository's; they are left as they are"
	case a.ID != f.RepoID:
		f.verdict, f.check = refused, fmt.Sprintf("GitHub serves another repository at %s (id %d), so its rows "+
			"are left as they are", f.From, a.ID)
	case a.Name == f.From:
		// A store names the newest name by its newest row, and a row
		// written late under the old name, a star GitHub listed late,
		// would turn the rename around and remove the current name's rows.
		// Compared exactly: GitHub answers a name in any case with the
		// one it serves, and a rename that changed only the case, which
		// every tag keeps as written, is answered with its new name.
		f.verdict, f.check = refused, fmt.Sprintf("GitHub still serves id %d as %s, so that is the name now and "+
			"its rows are left as they are", f.RepoID, f.From)
	case a.Name != f.To:
		f.verdict, f.check = confirmed, fmt.Sprintf("GitHub answers %s as %s with the same id", f.From, a.Name)
	default:
		f.verdict, f.check = confirmed, fmt.Sprintf("GitHub answers %s as %s with the same id", f.From, f.To)
	}
}

// renameIn is one rename in one store.
func (in *Input) renameIn(ctx context.Context, st store, sp *StorePlan, asker teardown.Inspector, f *renameFound,
	askErr error,
) RenameItem {
	ri := RenameItem{Rename: f.Rename, Found: f.found, Check: f.check, Undirected: f.tied}
	key := f.Key()
	rec := in.State.Stores[st.name]
	if rec != nil && rec.Destination != st.destination {
		rec = nil
	}
	r := recordedRename(rec, key, &ri)
	appliedAt, applied := r.at, r.applied
	if in.TrustRecord && rec != nil {
		if r.settled {
			ri.Status, ri.Evidence, ri.Recorded = Applied, appliedEvidence+appliedAt.UTC().Format(time.DateOnly), true
			return ri
		}
		if when, ok := rec.Noted[key]; ok && !applied {
			ri.Status, ri.Evidence, ri.Recorded = Noted, "noted on "+when.UTC().Format(time.DateOnly), true
			return ri
		}
	}
	switch f.verdict {
	case refused, gone, goneAccount:
		ri.Status, ri.Evidence, ri.Action = Noted, f.check, "nothing is changed"
		return ri
	case silent:
		ri.Status, ri.Evidence = Unreachable, f.check
		return ri
	}
	switch {
	case st.prunes == noted:
		ri.Status, ri.Evidence = Noted, "whisper deletes no point, so the old name's points stay in their series"
		ri.Action = "nothing is changed: removing the old name's directory by hand would also remove the history " +
			"only it holds"
		return ri
	case st.reach != asked:
		return renameUnasked(st, sp, ri, r)
	case isInfluxDB2(sp.Server):
		ri.Status, ri.Evidence = Noted, "InfluxDB 2's delete takes a tag predicate but not the existence of "+
			"another row, so it cannot remove only the rows the new name also holds"
		ri.Action = "nothing is changed: a panel over the days both names were written counts them twice"
		return ri
	case askErr != nil:
		ri.Status, ri.Evidence = Unreachable, oneLine(askErr.Error())
		return ri
	case in.TrustRecord:
		// A start counts nothing: the join is -migrate's, at tens of seconds.
		ri.Status, ri.Evidence = Pending, "-migrate counts the rows both names hold"
		if applied {
			ri.Evidence = unsettledSaid(appliedAt, ri.listed, ri.Unsettled) + "; -migrate counts the rows " +
				"both names hold there"
		}
		return ri
	}
	return in.renameCounted(ctx, st, sp, asker, ri, applied, appliedAt)
}

// renameRecord is what a store's record says of one rename.
type renameRecord struct {
	at time.Time
	// applied says the record holds the rename removed, and settled that it
	// names every measurement with a full_name tag as looked at.
	applied, settled bool
}

// recordedRename reads a store's record of a rename, nil for none, and sets
// on the item where it is still to be looked for: every measurement with a
// full_name tag for a rename not removed, and for one removed, those of
// relisted its record does not name, which is where a store that cannot be
// asked is handed the rule again.
func recordedRename(rec *run.StoreRecord, key string, ri *RenameItem) renameRecord {
	var r renameRecord
	if rec != nil {
		r.at, r.applied = rec.Renames[key]
	}
	if !r.applied {
		ri.In = lookedIn(ri.Rename)
		return r
	}
	if ri.Rename.Account() {
		// No account rename was recorded by a release whose list it was
		// looked for in lacked a measurement.
		r.settled = true
		return r
	}
	ri.Unsettled, _ = rec.RenameUnsettled(key, relisted)
	ri.In = ri.Unsettled
	for _, m := range rec.RenamedIn[key] {
		if slices.Contains(Named(), m) {
			ri.listed++
		}
	}
	r.settled = len(ri.Unsettled) == 0
	return r
}

// renameUnasked is a rename in a store that cannot be asked, the SQL file or
// Telegraf: settled only by its record.
func renameUnasked(st store, sp *StorePlan, ri RenameItem, r renameRecord) RenameItem {
	if r.settled {
		ri.Status, ri.Evidence = Applied, appliedEvidence+r.at.UTC().Format(time.DateOnly)
		return ri
	}
	ri.Status, ri.Evidence = Pending, "this store cannot be asked, and what it is replayed into or feeds may "+
		"hold rows under both names: only the removal recorded as done says otherwise"
	if r.applied {
		ri.Evidence = unsettledSaid(r.at, ri.listed, ri.Unsettled) + "; " + ri.Evidence
	}
	ri.Action = renameAction(st, sp.Server, ri.Rename, nil, len(ri.In))
	return ri
}

// renameCounted is a rename in a store -migrate asks which rows both names
// hold: pending while it holds any, whatever the state file says.
func (in *Input) renameCounted(ctx context.Context, st store, sp *StorePlan, asker teardown.Inspector,
	ri RenameItem, applied bool, appliedAt time.Time,
) RenameItem {
	finder, ok := asker.(teardown.Finder)
	if !ok {
		ri.Status, ri.Evidence = Unreachable, "this store cannot be asked which rows both names hold"
		return ri
	}
	if in.StoreTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, in.StoreTimeout)
		defer cancel()
	}
	// Every measurement, whatever the record settled: a row written under
	// the old name after the removal is a double again.
	ri.In = lookedIn(ri.Rename)
	d, err := doubledIn(ctx, finder, ri.Rename, ri.In)
	if err != nil {
		ri.Status, ri.Evidence = Unreachable, oneLine(err.Error())
		return ri
	}
	ri.Doubled, ri.Left = d.counts(), d.left
	ri.Kept, ri.Counted = d.held-ri.Total(), true
	var waits []string
	if st.name == "influxdb" {
		// A table a rewrite set aside answers without the rows its spool
		// has not written back, the old name's doubles among them, so it
		// would be counted clean and the rename recorded done there, while
		// only a pass handed that table writes the spool back.
		if ri.Waiting, waits, err = rewritesWaiting(in.Config, lookedIn(ri.Rename)); err != nil {
			ri.Status, ri.Evidence = Unreachable, oneLine(err.Error())
			return ri
		}
	}
	ri.Carries = in.carries(st, sp, ri.In)
	switch {
	case d.late > 0:
		ri.Status, ri.Action = Noted, "nothing is changed"
		ri.Evidence = fmt.Sprintf("%s %s of %s dated after the rename was recorded on %s %s also stored under %s: "+
			"another configuration may be writing what GitHub now gives that login into this store, so no row "+
			"of it is removed here", thousands(int64(d.late)), plural(d.late, "row", "rows"), ri.Rename.From,
			ri.Rename.Found.UTC().Format(time.DateOnly), plural(d.late, "is", "are"), ri.Rename.To)
	case len(ri.Waiting) > 0:
		ri.Status, ri.Evidence = Pending, strings.Join(waits, "; ")
		if ri.Total() > 0 {
			ri.Evidence = doubledSaid(ri.Rename, ri.Doubled) + "; " + ri.Evidence
		}
		ri.Action = "write back what was set aside of " + quoted(ri.Waiting) + " and remove the rows both names " +
			"hold everywhere else; a table the move of it writes back is counted again from the whole table " +
			"once the move is applied, and one a rewrite left by the -migrate -yes after it"
	case len(ri.Carries) > 0:
		ri.Status, ri.Evidence = Pending, carriesSaid(ri.Rename, ri.Carries)
		if ri.Total() > 0 {
			ri.Evidence = doubledSaid(ri.Rename, ri.Doubled) + "; " + ri.Evidence
		}
		ri.Action = "once the refill has written the copy back, count " + quoted(carriedBy(ri.Carries)) +
			" again with the rest and remove the rows both names hold; held back while the change is not applied"
	case ri.Total() > 0:
		ri.Status, ri.Evidence = Pending, doubledSaid(ri.Rename, ri.Doubled)
		switch {
		case applied && len(ri.Unsettled) > 0:
			ri.Evidence += "; " + unsettledSaid(appliedAt, ri.listed, ri.Unsettled)
		case applied:
			ri.Evidence += fmt.Sprintf("; the state file records them removed on %s, and rows both names hold "+
				"are there again", appliedAt.UTC().Format(time.DateOnly))
		}
		ri.Action = renameAction(st, sp.Server, ri.Rename, ri.Doubled, len(ri.In))
	case applied:
		ri.Status, ri.Evidence = Applied, appliedEvidence+appliedAt.UTC().Format(time.DateOnly)
		if len(ri.Unsettled) > 0 {
			ri.Evidence += fmt.Sprintf("; no row both names hold is left in %s either, which the record did not "+
				"name and -migrate -yes adds to it", sample(ri.Unsettled))
		}
	default:
		ri.Status, ri.Evidence = NotNeeded, "no row of "+ri.Rename.From+" is also stored under "+ri.Rename.To
	}
	return ri
}

// carries is every change whose refill writes a copy of a table with a
// full_name tag back in the store: one its record owes the refill of, and
// one pending in its plan, which -migrate -yes applies before any rename.
func (in *Input) carries(st store, sp *StorePlan, looked []string) []string {
	var out []string
	if rec := in.State.Stores[st.name]; rec != nil && rec.Destination == st.destination && rec.Refill != nil {
		for _, id := range rec.Refill.Migrations {
			if _, ok := carriesIn(id, looked); ok && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	for _, it := range sp.Items {
		if _, ok := carriesIn(it.Migration.ID, looked); ok && it.Status == Pending && !slices.Contains(out, it.Migration.ID) {
			out = append(out, it.Migration.ID)
		}
	}
	slices.Sort(out)
	return out
}

// carriedBy is the measurements the changes named write back from a copy.
func carriedBy(ids []string) []string {
	var out []string
	for _, id := range ids {
		if m, ok := carriesNamed(id); ok && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

// carriesSaid is the clause of the refill a rename waits for.
func carriesSaid(rn run.Rename, ids []string) string {
	return fmt.Sprintf("the refill of %s this store owes, or that applying the change pending here leaves, "+
		"writes back a copy of the old rows, %s's among them, beside what GitHub serves under %s",
		quoted(carriedBy(ids)), rn.From, rn.To)
}

// doubledSaid is the sentence of the rows a rename leaves under both names.
func doubledSaid(rn run.Rename, counts map[string]int) string {
	total, each := byMeasurement(counts)
	return fmt.Sprintf("%s %s of %s %s also stored under %s, %s", thousands(int64(total)),
		plural(total, "row", "rows"), rn.From, plural(total, "is", "are"), rn.To, each)
}

// removedSaid is the clause of the rows a rename's removal took.
func removedSaid(rn run.Rename, counts map[string]int) string {
	total, each := byMeasurement(counts)
	return fmt.Sprintf("the %s %s of %s that %s also holds, %s", thousands(int64(total)),
		plural(total, "row", "rows"), rn.From, rn.To, each)
}

// byMeasurement is a count of rows by measurement as its total and a clause,
// the largest first.
func byMeasurement(counts map[string]int) (total int, clause string) {
	for _, n := range counts {
		total += n
	}
	ms := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, len(ms))
	for i, m := range ms {
		parts[i] = m + " " + thousands(int64(counts[m]))
	}
	clause = fmt.Sprintf("in %d %s: %s", len(ms), plural(len(ms), "measurement", "measurements"),
		strings.Join(parts, ", "))
	return total, clause
}

// unsettledSaid is the clause of a removal recorded before the measurements
// unsettled were in the list a rename is looked for in: listed is how many
// the record names, none for a record that names no measurement.
func unsettledSaid(at time.Time, listed int, unsettled []string) string {
	when := at.UTC().Format(time.DateOnly)
	if listed == 0 {
		return fmt.Sprintf("the state file records the rows both names hold removed on %s without the "+
			"measurements they were looked for in, as only builds of 2.11.0 before its release recorded it, whose "+
			"list lacked %s, which %s looked at now", when, sample(unsettled),
			plural(len(unsettled), "is", "are"))
	}
	return fmt.Sprintf("the state file records the rows both names hold removed on %s in %d %s with a full_name "+
		"tag, and %s %s not among them", when, listed, plural(listed, "measurement", "measurements"),
		sample(unsettled), plural(len(unsettled), "was", "were"))
}

// renameAction is what -migrate -yes does about a rename in one store, and
// what somebody else has to run where ghchronicle cannot: in the file and
// behind Telegraf, a block for each of the named measurements with a
// full_name tag the rename is looked for in.
func renameAction(st store, server string, rn run.Rename, counts map[string]int, named int) string {
	what := "the rows of " + rn.From + " whose every other tag and instant " + rn.To + " also holds"
	tagged := "with a full_name tag"
	if rn.Account() {
		what = "the rows of " + rn.From + ", dated before the rename was recorded, whose every other tag and " +
			"instant, its repositories read under the new login, " + rn.To + " also holds"
		tagged = "with a user or org tag"
	}
	n := len(counts)
	switch st.name {
	case "influxdb":
		return fmt.Sprintf("remove %s: for %s, every other row is first written to a file beside the state "+
			"file, then the table is set aside, which InfluxDB keeps %s, and the file is written back, with any "+
			"prune of the same table in the same pass", what, theOrEach(n, "the table", "tables"), influxKeeps(server))
	case "postgres":
		return fmt.Sprintf("remove %s: for %s, one transaction copies it, kept for 24 hours, and deletes each "+
			"row by its time and every column of its key", what, theOrEach(n, "the table", "tables"))
	case "elasticsearch":
		return fmt.Sprintf("remove %s: %s cloned, kept for 24 hours, and each document is deleted by the _id it "+
			"was read with", what, theOrEach(n, "the index is", "indices is"))
	case "sql":
		return fmt.Sprintf("write into the file, for each of the %d measurements %s, a DO block "+
			"that deletes %s wherever the file is replayed", named, tagged, what)
	case "telegraf":
		return fmt.Sprintf("nothing is sent: in the store behind Telegraf, delete %s; -migrate -yes prints, for "+
			"each of the %d measurements %s, the PostgreSQL block that does it and does nothing "+
			"where the table is not there, and records your word that they were run", what, named, tagged)
	}
	return ""
}

// theOrEach is what a rename's removal goes through as renameAction says it:
// the one table or index, or each of the n.
func theOrEach(n int, one, many string) string {
	return plural(n, one, "each of the "+strconv.Itoa(n)+" "+many)
}

// doubles is what a store holds of one rename: by measurement, the old
// name's rows the new name holds too that go, the pairs left, and how many
// rows the old name holds in all.
type doubles struct {
	drop map[string][]teardown.Row
	left []string
	held int
	// late is how many rows of an account's old login both logins hold
	// that are dated at or after the rename was recorded, which none of
	// this configuration's rows can be: the start that found the rename
	// collected under the new login from then on.
	late int
}

// counts is how many rows go, by measurement, only where some do.
func (d doubles) counts() map[string]int {
	out := map[string]int{}
	for m, rows := range d.drop {
		if len(rows) > 0 {
			out[m] = len(rows)
		}
	}
	return out
}

// doubledIn asks one store, measurement by measurement, for the rows under
// both names of a rename, and applies the rule to them.
func doubledIn(ctx context.Context, finder teardown.Finder, rn run.Rename, measurements []string) (doubles, error) {
	d := doubles{drop: map[string][]teardown.Row{}}
	for _, m := range measurements {
		tags, _ := Tags(m)
		fromRows, toRows, held, err := finder.Doubled(ctx, m, tags, naming(m, rn))
		if err != nil {
			return doubles{}, fmt.Errorf("reading the rows of %s under %s and %s: %w", m, rn.From, rn.To, err)
		}
		d.held += held
		for _, r := range fromRows {
			if rn.Account() && !r.Time.Before(rn.Found) {
				d.late++
			}
		}
		drop, left := renameRule(m, tags, rn, fromRows, toRows)
		if len(drop) > 0 {
			d.drop[m] = drop
		}
		d.left = append(d.left, left...)
	}
	return d, nil
}

// renameRule is which of the old name's rows go: each whose instant and every
// other tag the new name also holds, the new name's being the fresher read.
// A pair either row of which carries another repository's id is left, since
// a name can name two repositories over time; and so is a pair of a folded
// measurement whose old row counts more items than the new one, since a fold
// of part of a second must not replace a whole one.
func renameRule(measurement string, tags []string, rn run.Rename, fromRows, toRows []teardown.Row) (drop []teardown.Row,
	left []string,
) {
	n := naming(measurement, rn)
	byKey := map[string]teardown.Row{}
	for _, r := range toRows {
		byKey[n.Key(r, tags)] = r
	}
	fold := sink.FoldCount(measurement)
	otherID, larger, late := 0, 0, 0
	var firstLarger time.Time
	for _, r := range fromRows {
		to, ok := byKey[n.Key(r, tags)]
		if !ok {
			continue
		}
		switch {
		case rn.Account() && !r.Time.Before(rn.Found):
			late++
		case !rn.Account() && (anotherRepo(r, rn.RepoID) || anotherRepo(to, rn.RepoID)):
			otherID++
		case fold != "" && countOf(r, fold) > countOf(to, fold):
			if larger == 0 {
				firstLarger = r.Time
			}
			larger++
		default:
			drop = append(drop, r)
		}
	}
	if late > 0 {
		left = append(left, fmt.Sprintf("%d %s of %s under %s %s dated after the rename was recorded, and %s left",
			late, plural(late, "row", "rows"), measurement, rn.From, plural(late, "is", "are"),
			plural(late, "is", "are")))
	}
	if otherID > 0 {
		left = append(left, fmt.Sprintf("%d %s of %s under both names %s another repository's id, and %s left",
			otherID, plural(otherID, "row", "rows"), measurement, plural(otherID, "carries", "carry"),
			plural(otherID, "is", "are")))
	}
	if larger > 0 {
		left = append(left, fmt.Sprintf("%d %s of %s under %s %s more items than the same row under %s, the first "+
			"at %s, and %s left: a fold of part of a second must not replace a whole one", larger,
			plural(larger, "row", "rows"), measurement, rn.From, plural(larger, "counts", "count"), rn.To,
			firstLarger.UTC().Format(time.RFC3339Nano), plural(larger, "is", "are")))
	}
	return drop, left
}

// anotherRepo says whether a row carries a repository id that is not id.
func anotherRepo(r teardown.Row, id int64) bool {
	got, ok := wholeNumber(r.Columns["repo_id"])
	return ok && got != id
}

// countOf is a folded row's count of items, 1 where the row has none: a row
// written before the fold stands for one item.
func countOf(r teardown.Row, field string) int64 {
	if n, ok := wholeNumber(r.Columns[field]); ok {
		return n
	}
	return 1
}

// renameSQL is a rename as one DELETE of a measurement in PostgreSQL: the
// rows of the old name whose instant and every other tag a row of the new
// name holds, under the same two guards the rule has in Go. Every column but
// the name and the time is read through to_jsonb, which answers NULL for a
// column the table lacks: a table older than repo_id or the fold, or than a
// tag a later release added, which no PostgreSQL sink adds to a table an
// earlier release made. Named directly, such a column would end the DELETE
// with undefined_column, which PruneBlock swallows, and the rows both names
// hold would stay while the rename is recorded as removed. Read as NULL, it
// compares as the empty string, the way the rule in Go and Finder.Doubled
// compare a tag a row lacks.
func renameSQL(measurement string, rn run.Rename) string {
	table := `"` + measurement + `"`
	tags, _ := Tags(measurement)
	id := strconv.FormatInt(rn.RepoID, 10)
	jsonOf := func(alias, column string) string { return "(to_jsonb(" + alias + ") ->> " + sqlLiteral(column) + ")" }
	sameID := func(alias string) string {
		return coalesce(jsonOf(alias, "repo_id")+asNumeric, id) + " = " + id
	}
	same := []string{"n.full_name = " + sqlLiteral(rn.To), `n."time" = o."time"`, sameID("n")}
	for _, t := range tags {
		if slices.Contains(followTheName, t) {
			continue
		}
		same = append(same, coalesce(jsonOf("n", t), "''")+" = "+coalesce(jsonOf("o", t), "''"))
	}
	if fold := sink.FoldCount(measurement); fold != "" {
		same = append(same, coalesce(jsonOf("o", fold)+asNumeric, "1")+" <= "+
			coalesce(jsonOf("n", fold)+asNumeric, "1"))
	}
	return "DELETE FROM " + table + " o WHERE o.full_name = " + sqlLiteral(rn.From) + " AND " + sameID("o") +
		" AND EXISTS (SELECT 1 FROM " + table + " n WHERE " + strings.Join(same, " AND ") + ")"
}

// coalesce is SQL's coalesce of an expression with what stands for it when
// it is NULL, which is how to_jsonb reads a column the table lacks.
func coalesce(expr, otherwise string) string { return "coalesce(" + expr + ", " + otherwise + ")" }

// sqlLiteral is a SQL string literal.
func sqlLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// SettleRenames records, at -migrate -yes, what the plan found of each rename
// that nothing is applied to, so that a start, which counts nothing, stops
// warning about it: a store found to hold no row under both names as done
// there, in every measurement it was counted in, and a rename that is only
// spoken about as noted. A removal recorded before a measurement was in the
// list, counted clean now, is settled in it too, keeping its date.
func (p Plan) SettleRenames(state *run.State, now time.Time) {
	for _, st := range p.Stores {
		for _, ri := range st.Renames {
			counted := ri.Status == Applied && ri.Counted
			if ri.Recorded || ri.Status != NotNeeded && ri.Status != Noted && !counted {
				continue
			}
			rec := state.Stores[st.Name]
			if rec == nil || rec.Destination != st.Destination {
				rec = &run.StoreRecord{Destination: st.Destination}
				state.Stores[st.Name] = rec
			}
			key := ri.Rename.Key()
			switch {
			case ri.Status == Noted:
				rec.MarkNoted(key, now)
			case counted:
				if when, ok := rec.Renames[key]; ok {
					rec.MarkRenamed(key, ri.In, when)
				}
			default:
				rec.MarkRenamed(key, ri.In, now)
			}
		}
	}
}
