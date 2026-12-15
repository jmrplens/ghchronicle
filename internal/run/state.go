// Package run schedules the collectors and moves their points to the sinks.
package run

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
)

// State is what a sweep has to remember between runs.
//
// Twenty-two things, and deleting the file costs a different thing for each
// of them. Eight of the twenty-two cost only rate limit, because what is
// collected again overwrites what is already stored. last_head loses something: the
// dependency changes between the head it held and the next one are read from
// a range that nothing can name once the head is gone. So does reported: a
// repository only an inbox thread named, once the thread has gone, is found
// again only when one of its advisories moves. So does open_alerts: an alert
// GitHub withdraws while the file is gone leaves every list before a read
// keeps it again, and its row says open for good. So does stores: which
// release first wrote a store that cannot be asked what shape its rows are
// in, and the history a migration cleared out of a store and has not read
// back, which the store, asked, shows as a store that never held the old
// shape. Nothing reads that history back until a backfill of its families.
// So does held_runs: a run waiting for approval that is approved or closed
// while the file is gone, or a failure still waiting for its job listing to
// answer, once it has left the newest page of its listing, is never asked
// about again. So does package_tags: a container version whose tags all
// leave it, or that is deleted, while the file is gone keeps on its row the
// tags it last carried. So does accepted_answers: an accepted answer taken
// back while the file is gone, once it has left the newest hundred comments,
// stays an answer in the stores. So do the account marks: without
// account_ids a login GitHub gave another account is not caught, without
// accounts_seen another account's rename is not warned of, and without
// account_renames the rows both logins of the account hold stay. repo_ids
// and renames cost what a rename cost before they were kept: a repository renamed while the file is gone is read under
// its new name as a new one, its marks left under the old name, and an
// exclude entry naming the old name no longer excludes it.
//
//   - last_run: when each family last ran, so a restart does not re-collect
//     everything at once. Beside them, actions/unfinished is when the actions
//     pass after a stop last had to be left unmarked for the first time: see
//     leftBehind. One older than last_run's actions means nothing any more.
//     And <family>/refused and <family>/retried are when a sink first refused
//     a family's rows since a pass of it was last delivered, and when the last
//     pass a sink refused ran, which is what spaces the passes after a refusal
//     and gives up on the sink after a day: see Runner.taken. A pass delivered
//     whole removes both. A family a sink refused is not marked as run, and
//     of the marks below that its pass learned only coauthored, a running
//     total every pass writes whole, and the repositories reported found,
//     which only widen the next read, move: see Runner.later.
//   - first_saw: when each repository's one full walk of the stargazer list
//     came back, so that walk happens once instead of every sweep. Written
//     after the walk and only when it returned no error, so a walk a 502 cut
//     short is done again by the next sweep.
//   - history_read: when each repository's daily star history was last read
//     back to the week it was created, so that walk happens once and a sweep
//     reads only its newest page. Absent reads as never, which is what makes
//     the first sweep after an upgrade read every history whole.
//   - deployments_read: when each repository's deployments were last walked
//     to the end of the list with their statuses and every sink took the
//     rows, so that walk happens once and a sweep reads the newest page.
//     Absent reads as never, which is what makes the first sweep after an
//     upgrade to 2.12.0 walk every list whole.
//   - last_head: the commit each repository was on when the dependency diff
//     last ran. Without it the next sweep has only the photograph, no diff.
//   - commit_head: the default branch head each repository's commits were
//     last read up to and delivered, which is how a push is noticed whatever
//     its commits are dated, and the commits of the last thirty days that
//     reached the stores. Absent reads the repository's last thirty days once
//     and writes them all again, which leaves a second row of a commit whose
//     signature is another than when it was first written, and of one whose
//     branch or author is in a store still in the shape before 2.12.0, where
//     both were tags.
//     A repository renamed or transferred has its entry carried to its new
//     name when a sweep's listing finds the rename, as every mark kept by
//     name is (see Runner.followRenames); one renamed before its id was on
//     record is absent under its new name, so its thirty days are written
//     once more under it, as its star history is. Nothing is recorded until every sink took the rows, so while one
//     refuses them a repository that is absent is read and offered again on
//     every pass, its whole month to every sink.
//   - last_full: when each family that normally reads what changed last took
//     the day's read, which for issues is every open item and what moved since
//     the day's read before it, recorded per repository under
//     "issues/<full_name>" since 2.6.5. Absent reads as due, so the next
//     sweep takes it.
//   - last_notified: where the inbox window was cut. Zero asks for the whole
//     inbox.
//   - last_event: the newest event the feed had. Empty reads the whole feed.
//   - accepted_answers: the node ids of the account's accepted discussion
//     answers the last whole walk of that list named, so that one a later
//     walk no longer names is asked by id and written as no answer if its
//     acceptance was taken back. See collect.AcceptedAnswers.
//   - coauthored: the Pair Extraordinaire count and the last day it covers,
//     so the achievements family walks the pull requests merged since instead
//     of the account's whole history. Absent walks the whole history.
//   - reported: every repository outside the account's own where an
//     advisory naming it was found, or that the inbox or the global
//     database named, with when it was first seen; and where the inbox and
//     the global database were last read to, so the next pass reads what
//     changed since. See ReportedMemory.
//   - open_alerts: every Dependabot alert each repository's list last said
//     was open, kept whole, so that one GitHub withdraws, which leaves every
//     list and answers 410 by number, has its row written again as
//     withdrawn. See collect.AlertMemory. Absent keeps nothing, which is
//     every repository after an upgrade to 2.9.0: what was withdrawn before
//     is put right by the migration's refill, not by this.
//   - repo_ids: the full name each repository id was last listed under, so
//     a sweep that lists an id under another name knows it for a rename and
//     not a new repository. Written at every discovery, archived
//     repositories set aside included.
//   - renames: every rename the listing found, each with the name its id
//     has now, which carries every per-repository mark above from the old
//     name to the new. One -migrate finds in a store or on GitHub is not
//     kept here: it lives in that plan, which only names the rows it
//     removes, and each store's record keeps Renames once it is applied
//     there, or -migrate found nothing doubled there. See Rename.
//   - held_runs: the runs waiting for approval, by repository id in decimal,
//     each asked about again until it concludes and written only then, and
//     the runs that concluded and could not be written yet, a failure whose
//     job listing did not answer among them, asked about until a pass writes
//     them. See collect.HeldRun and collect.Holding.Unwritten.
//   - fork_lists: each repository's forks as the last pass that read its REST
//     fork list to the end wrote them, by repository id in decimal, so a
//     fork a later whole read no longer finds is written once as gone. Absent
//     keeps nothing, which is every repository after an upgrade to 2.12.0: a
//     fork deleted before it keeps its row as it was. See collect.ForkList.
//   - package_tags: every container version a pass wrote carrying a tag a
//     person can name, by package, with the repository the package names, so
//     that one whose tags all leave it, or that is deleted, alone or with its
//     package, is written once more with tag_count 0. Absent keeps
//     nothing, which is every package after an upgrade to 2.12.0: a version
//     that loses its last tag before a pass has seen it tagged keeps the tags
//     its row last carried. See PackageTags.
//   - account_ids: the GitHub id of the configured account and of each
//     configured organization, by login, which the start holds GitHub's
//     answer to: a login another account holds now refuses the start, and one
//     GitHub no longer knows is followed by its id. Absent is a first start,
//     which records them. See Runner.CheckAccounts.
//   - accounts_seen: every other account a row named, by id, with its login
//     and the day it was last seen, which is what says it was renamed. Absent
//     loses only the warning of a rename until the account is seen twice.
//   - account_renames: every rename of the configured account or of a
//     configured organization the start found, which -migrate removes the
//     old login's doubles of. Absent loses them, and the rows both logins
//     hold stay until removed by hand. See AccountRename.
//   - stores: per configured store, where it points, which release first
//     wrote it and which last did, the migrations applied to it, the copies
//     set aside there and the refill still owed. See StoreRecord.
type State struct {
	path     string
	LastRun  map[string]time.Time `json:"last_run"`
	FirstSaw map[string]time.Time `json:"first_saw"`
	// HistoryRead is when each repository's daily star history was last read
	// whole. Written only after a walk that reached the end, which is a
	// stricter test than first_saw's: a history cut short by a 502, and one
	// cut short by a later page saying there is nothing here, is then read
	// whole again on the next sweep rather than staying partial until
	// somebody runs a backfill.
	HistoryRead map[string]time.Time `json:"history_read"`
	// DeploymentsRead is when each repository's deployments were last walked
	// whole with their statuses, recorded once every sink took the rows. Here
	// and not in the cache file because it claims the stores hold what every
	// deployment's statuses say: lost, it costs one more walk, and kept past
	// rows no store holds, it would leave them without their phases for good,
	// since a sweep reads only the newest page.
	DeploymentsRead map[string]time.Time `json:"deployments_read,omitempty"`
	// LastHead is the commit each repository was on when the dependency diff
	// last ran, which is what makes the next diff a range rather than a guess.
	LastHead map[string]string `json:"last_head"`
	// CommitHead is the default branch head each repository's commits were
	// last read up to, recorded once the walk reached its end and every sink
	// took its rows. It is here and not in the cache file because it is a
	// claim that a store holds those commits: the cache file only makes a
	// pass cheaper, and a head kept there past rows that never arrived would
	// leave them unread for good. See Runner.commitHistory.
	CommitHead map[string]ReadHead `json:"commit_head"`
	// LastFull is when each family that normally reads what changed last took
	// the day's read as well: see Runner.openPulls. Absent in an older state
	// file, which reads as due, so the first sweep after an upgrade takes it.
	LastFull map[string]time.Time `json:"last_full"`
	// LastNotified is the latest updated_at the inbox has answered with, which
	// is where the next sweep's `since` window is cut from. Zero, which is
	// what an older state file reads as, asks for the whole inbox.
	LastNotified time.Time `json:"last_notified,omitzero"`
	// LastEvent is the id of the newest event the feed had, which is the page
	// the next sweep stops at. Empty reads the whole feed.
	LastEvent string `json:"last_event,omitempty"`
	// AcceptedAnswers is the node ids of the account's accepted discussion
	// answers as the last whole walk of the list read them, which is what
	// an answer taken back is found by: see collect.AcceptedAnswers. It is
	// the account's, not a repository's, so a rename leaves it as it is.
	// Here and not in the cache file because an id forgotten is a row no
	// later pass rewrites. Empty, which is what an older state file reads
	// as, asks nothing and is filled by the next whole walk.
	AcceptedAnswers []string `json:"accepted_answers,omitempty"`
	// Coauthored is the co-authored pull request count as far as the
	// achievements family has settled it. Zero, which is what an older state
	// file reads as, is a count made by no rule, and the next pass walks the
	// whole history for it.
	Coauthored collect.CoauthoredTally `json:"coauthored,omitzero"`
	// Reported is what the reported family found that no single source
	// would find again. Zero, which is what an older state file reads as,
	// reads the last month of the inbox and of the global database.
	Reported ReportedMemory `json:"reported,omitzero"`
	// OpenAlerts is each repository's open Dependabot alerts as the last
	// read that saw all of them left them, by full name, recorded once every
	// sink took that read's rows. A repository no longer collected keeps its
	// entry, which nothing reads, so one collected again asks about what it
	// left open.
	OpenAlerts map[string][]collect.DependabotAlert `json:"open_alerts,omitempty"`
	// RepoIDs is the full name each repository was last listed under, by its
	// GitHub id in decimal: "1475026730" to "jmrplens/safekeel". A name is
	// compared exactly, since a tag is case sensitive.
	RepoIDs map[string]string `json:"repo_ids,omitempty"`
	// Renames is every rename found, each recorded once by its Key and its To
	// kept the name the id has now, so a chain A to B to C reads A to C and
	// B to C.
	Renames []Rename `json:"renames,omitempty"`
	// AccountIDs is the GitHub id of the configured account and of each
	// configured organization, by the login as GitHub spells it, which a
	// configured login matches whatever its case: what the start
	// check holds GitHub's answer to (Runner.CheckAccounts). Kept at once,
	// since it claims nothing about a store.
	AccountIDs map[string]int64 `json:"account_ids,omitempty"`
	// AccountsSeen is every other account a row named in a login field with
	// its id, by the id in decimal: its login and the day it was last seen,
	// forgotten after 180 days unseen. What says an account was renamed
	// (Runner.learnAccounts). Kept at once.
	AccountsSeen map[string]AccountSeen `json:"accounts_seen,omitempty"`
	// AccountRenames is every rename of the configured account or a
	// configured organization the start found, each once by its Key, which
	// -migrate plans the removal of the old login's doubles from.
	AccountRenames []AccountRename `json:"account_renames,omitempty"`
	// HeldRuns is the runs waiting for approval, by the decimal id of their
	// repository, which a rename does not change.
	HeldRuns map[string][]collect.HeldRun `json:"held_runs,omitempty"`
	// ForkLists is each repository's forks as the last pass that read its
	// REST fork list to the end wrote them, by the decimal id of the
	// repository, which a rename does not change. It is what says a fork is
	// gone: one remembered here that a later whole read no longer holds is
	// written once with listed false. In the state file and not the cache
	// file, since losing it loses that row of every fork deleted meanwhile.
	// A repository no longer collected keeps its entry, which nothing reads.
	ForkLists map[string]collect.ForkList `json:"fork_lists,omitempty"`
	// PackageTags is, per package ("<owner>/<type>/<name>", see
	// collect.PackageKey), every version a pass wrote carrying a tag a person
	// can name, by version id, with its created_at, and the repository the
	// package names: the versions to write again with tag_count 0 when the
	// tag leaves them or they are deleted, alone or with their package, which
	// no untagged version GitHub lists can say by itself, and the repository
	// their rows name, which a package deleted whole no longer says. In the state
	// file and not the cache file, since losing it leaves such a version's
	// row carrying a tag it no longer has. A version is added once a pass
	// writes it tagged and forgotten once every sink took its row with
	// tag_count 0: see Runner.notePackageTags.
	PackageTags map[string]collect.TaggedPackage `json:"package_tags,omitempty"`
	// Stores is what this file remembers about each store it has written,
	// keyed by the sink's name in the configuration. Absent in a state file
	// written before 2.6.2, which is itself an answer: every store it served
	// was first written by a release that kept no record.
	Stores map[string]*StoreRecord `json:"stores,omitempty"`

	// loaded is Stores as this process read them, which is what Save tells
	// this process's changes from another's by.
	loaded map[string]*StoreRecord
}

// Rename is one repository found under a name it no longer has.
type Rename struct {
	RepoID int64  `json:"repo_id"`
	From   string `json:"from"`
	// To is the name the id has now, rewritten when a later rename moves it
	// again, so every old name points at the current one.
	To    string    `json:"to"`
	Found time.Time `json:"found"`
	// By is what found it: "listing" (a sweep listed the id under a new
	// name), which is the only one the state file keeps; the plan of
	// -migrate also finds "store" (a store holds the id under two names)
	// and "github" (GitHub answered the old name with another), never saved.
	By string `json:"by"`
	// AccountID is set, and RepoID not, for a rename of the configured
	// account or a configured organization, the plan's form of an
	// AccountRename: Tag is the tag its rows are written under. Never in the
	// state file's renames, which are repositories'.
	AccountID int64  `json:"account_id,omitempty"`
	Tag       string `json:"tag,omitempty"`
}

// Key names the rename in a store's record of what was applied there. It is
// the id and the old name, never the new one, which a later rename rewrites,
// so a record keeps meaning the same rows. Never reused: a name another
// repository takes later is another id. An account's is AccountRename's, in
// a namespace of its own.
func (r Rename) Key() string {
	if r.Account() {
		return AccountRename{ID: r.AccountID, From: r.From}.Key()
	}
	return "rename/" + strconv.FormatInt(r.RepoID, 10) + "/" + r.From
}

// Account says the rename is an account's, not a repository's.
func (r Rename) Account() bool { return r.AccountID > 0 }

// Former is every name each repository id had before a rename on record,
// which is what keeps an exclude entry written for an old name excluding the
// repository under its new one.
func (s *State) Former() map[int64][]string {
	if len(s.Renames) == 0 {
		return nil
	}
	out := map[int64][]string{}
	for _, rn := range s.Renames {
		if !slices.Contains(out[rn.RepoID], rn.From) {
			out[rn.RepoID] = append(out[rn.RepoID], rn.From)
		}
	}
	return out
}

// RecordRename keeps rn among the renames, once by its Key, and points every
// earlier record of the same id at rn.To, so a chain A to B to C reads A to C
// and B to C and every old name names the rows of the repository as it is
// now. A record already kept keeps when and how it was first found.
//
// A repository renamed back to a name it had leaves no record from that
// name: pointed at rn.To it would read from a name to itself, every row of
// which has a twin under the same name, and a pruner taking it at its word
// would remove the repository's whole history. The name is no former name
// either while the repository has it.
func (s *State) RecordRename(rn Rename) {
	s.Renames = slices.DeleteFunc(s.Renames, func(old Rename) bool {
		return old.RepoID == rn.RepoID && old.From == rn.To
	})
	if rn.From == rn.To {
		return
	}
	known := false
	for i := range s.Renames {
		if s.Renames[i].RepoID != rn.RepoID {
			continue
		}
		s.Renames[i].To = rn.To
		known = known || s.Renames[i].Key() == rn.Key()
	}
	if !known {
		s.Renames = append(s.Renames, rn)
	}
}

// Rename moves every mark the state keeps by a repository's full name from
// one name to the other, and says which it moved. The new name's own mark
// wins where it has one, since it is a claim about the rows under the name
// they are written with now, and the old name's goes either way: nothing is
// discovered under it any more, and a repository that takes the name later
// is another one and owes its own walks.
//
// last_run is per family, held_runs and repo_ids by id, and reported names
// other people's repositories, none of which a rename of the account's moves.
// TestEveryRepositoryKeyOfTheStateIsCarried holds every map of State to being
// moved here or named there with its reason.
func (s *State) Rename(from, to string) (carried []string) {
	return s.byName(from, to, true)
}

// Forget drops every mark the state keeps under a repository's full name,
// and says which, for a name another repository took: what is kept under it
// is the other one's.
func (s *State) Forget(full string) (forgotten []string) {
	return s.byName(full, "", false)
}

// byName drops every mark kept under full, moving each to the name to first
// when move is set, and returns the name in the file of each field it found
// one in.
func (s *State) byName(full, to string, move bool) []string {
	var fields []string
	take := func(field string, m any) {
		var found bool
		switch m := m.(type) {
		case map[string]time.Time:
			found = takeKey(m, full, to, move)
		case map[string]string:
			found = takeKey(m, full, to, move)
		case map[string]ReadHead:
			found = takeKey(m, full, to, move)
		case map[string][]collect.DependabotAlert:
			found = takeKey(m, full, to, move)
		}
		if found {
			fields = append(fields, field)
		}
	}
	take("first_saw", s.FirstSaw)
	take("history_read", s.HistoryRead)
	take("deployments_read", s.DeploymentsRead)
	take("last_head", s.LastHead)
	take("commit_head", s.CommitHead)
	take("open_alerts", s.OpenAlerts)
	// last_full keeps one key per family that takes a day's read of a
	// repository, "<family>/<full_name>", beside the families' own: a family
	// name holds no slash, so what follows the first one is the repository.
	var days []string
	for key := range s.LastFull {
		if _, repo, perRepo := strings.Cut(key, "/"); perRepo && repo == full {
			days = append(days, key)
		}
	}
	slices.Sort(days)
	for _, key := range days {
		family, _, _ := strings.Cut(key, "/")
		takeKey(s.LastFull, key, family+"/"+to, move)
		fields = append(fields, "last_full/"+family)
	}
	return fields
}

// takeKey removes from, putting its value under to first when move is set
// and to has no value of its own, and reports whether there was one.
func takeKey[V any](m map[string]V, from, to string, move bool) bool {
	v, has := m[from]
	if !has {
		return false
	}
	delete(m, from)
	if _, own := m[to]; move && !own {
		m[to] = v
	}
	return true
}

// ReadHead is a default branch head whose commits were read and delivered.
type ReadHead struct {
	OID string `json:"oid"`
	// Pushed is the sweep that found it in place of another, and zero for the
	// first head a repository has on record, which says nothing about when it
	// was pushed. The checks of a push finish after it, and for a commit
	// pushed late this is the only sign that the push is recent.
	Pushed time.Time `json:"pushed,omitzero"`
	// Commits is the `sha` tag of every commit of the last thirty days that
	// was delivered, under this head or an earlier one, with the day it was
	// made: sha@2026-12-02, separated by spaces. The walk of the next push
	// writes the ones that are not here and leaves the rest. A row written
	// again is not always the same row: the branch, the author and the
	// signature of a commit are tags, and a commit read again after one of
	// them changed is a second row of it for good. It is added to and never
	// replaced, since a commit the default branch lost is still stored and may
	// come back, and the day is what lets an old one go. In one string because
	// a list is a line a commit in this file, and the busiest repository
	// measured has two thousand of them.
	Commits string `json:"commits,omitempty"`
}

// delivered reports whether the commit of this id is one of Commits.
func (h ReadHead) delivered(oid string) bool {
	for entry := range strings.FieldsSeq(h.Commits) {
		if sha, _, _ := strings.Cut(entry, "@"); sha != "" && strings.HasPrefix(oid, sha) {
			return true
		}
	}
	return false
}

// ReportedMemory is the reported family's memory between runs.
type ReportedMemory struct {
	// Repos is each repository worth asking again, with when it was first
	// seen. Nothing is removed: a repository is one request, a 304 when its
	// list has not moved, and a report there can move years later.
	Repos map[string]time.Time `json:"repos,omitempty"`
	// Notified is a little before the last complete read of the inbox
	// started.
	Notified time.Time `json:"notified,omitzero"`
	// Scanned is a little before the last complete walk of the global
	// database started.
	Scanned time.Time `json:"scanned,omitzero"`
	// Fixes is the account's pull requests last seen open in an advisory's
	// temporary private fork, keyed by PendingFix.Key. They are kept here and
	// not in the cache file because publishing the advisory deletes the fork:
	// what was in it is read afterwards only by asking upstream for the head
	// this remembers, and a fix forgotten stays open in the stores for good.
	Fixes map[string]collect.PendingFix `json:"fixes,omitempty"`
}

// PendingFixes lists the fixes still open on record, in a stable order.
func (m *ReportedMemory) PendingFixes() []collect.PendingFix {
	keys := make([]string, 0, len(m.Fixes))
	for k := range m.Fixes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]collect.PendingFix, 0, len(keys))
	for _, k := range keys {
		out = append(out, m.Fixes[k])
	}
	return out
}

// SettleFixes keeps every fix seen open and forgets every one settled.
func (m *ReportedMemory) SettleFixes(open []collect.PendingFix, settled []string) {
	for _, p := range open {
		if m.Fixes == nil {
			m.Fixes = map[string]collect.PendingFix{}
		}
		m.Fixes[p.Key()] = p
	}
	for _, k := range settled {
		delete(m.Fixes, k)
	}
}

// Known lists the remembered repositories in a stable order.
func (m *ReportedMemory) Known() []string {
	out := make([]string, 0, len(m.Repos))
	for full := range m.Repos {
		out = append(out, full)
	}
	slices.Sort(out)
	return out
}

// Remember keeps each repository not already kept, dated now.
func (m *ReportedMemory) Remember(names []string, now time.Time) {
	for _, full := range names {
		if m.Repos == nil {
			m.Repos = map[string]time.Time{}
		}
		if _, kept := m.Repos[full]; !kept {
			m.Repos[full] = now
		}
	}
}

// LoadState is the state file at path, or a state with nothing in it when
// there is none or it cannot be read: see OpenState for a run that acts on
// what the file says.
func LoadState(path string) *State {
	s := readState(path)
	s.path = path
	s.loaded = s.storesCopy()
	return s
}

// OpenState is the state file at path for a run that writes to the stores:
// what is not there is a first run, and what is there and cannot be read, or
// does not parse, is an error rather than a first run.
//
// The difference matters since the file records which stores a migration
// cleared and still owes the history of. Read as a first run, a file another
// user left unreadable, root's after a -migrate -yes run as root most often,
// forgot every one of those, and the run's first save then renamed its own
// file over it, which lost them for good.
func OpenState(path string) (*State, error) {
	if path == "" {
		return LoadState(path), nil
	}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return LoadState(path), nil
	case err != nil:
		return nil, fmt.Errorf("the state file %s cannot be read (%w); a run as another user, root most often, "+
			"leaves it so: give it back to the user this runs as. Moved aside instead, the next run starts from a "+
			"new one and forgets what it recorded, a refill a migration still owes among it", path, err)
	}
	if !json.Valid(b) {
		return nil, fmt.Errorf("the state file %s does not parse; a new one is made by moving it aside, and "+
			"forgets what it recorded, a refill a migration still owes among it", path)
	}
	s := decodeState(b)
	s.path = path
	s.loaded = s.storesCopy()
	return s, nil
}

// readState is the state file at path, with every map there to write into
// whatever the file held. A path with nothing readable at it reads as a state
// file with nothing in it, which is a first run and not an error.
func readState(path string) *State {
	// A read that fails hands back nothing, which decodes as the empty state.
	b, _ := os.ReadFile(path)
	return decodeState(b)
}

// decodeState reads a state file's contents. What does not parse is left as
// the empty state it would have been, since a first run is what a state file
// nobody can read makes of it anyway.
func decodeState(b []byte) *State {
	s := &State{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, s)
	}
	if s.LastRun == nil {
		s.LastRun = map[string]time.Time{}
	}
	if s.FirstSaw == nil {
		s.FirstSaw = map[string]time.Time{}
	}
	if s.HistoryRead == nil {
		s.HistoryRead = map[string]time.Time{}
	}
	if s.DeploymentsRead == nil {
		s.DeploymentsRead = map[string]time.Time{}
	}
	if s.LastHead == nil {
		s.LastHead = map[string]string{}
	}
	if s.CommitHead == nil {
		s.CommitHead = map[string]ReadHead{}
	}
	if s.LastFull == nil {
		s.LastFull = map[string]time.Time{}
	}
	if s.RepoIDs == nil {
		s.RepoIDs = map[string]string{}
	}
	if s.HeldRuns == nil {
		s.HeldRuns = map[string][]collect.HeldRun{}
	}
	if s.ForkLists == nil {
		s.ForkLists = map[string]collect.ForkList{}
	}
	if s.PackageTags == nil {
		s.PackageTags = map[string]collect.TaggedPackage{}
	}
	if s.AccountIDs == nil {
		s.AccountIDs = map[string]int64{}
	}
	if s.AccountsSeen == nil {
		s.AccountsSeen = map[string]AccountSeen{}
	}
	if s.Stores == nil {
		s.Stores = map[string]*StoreRecord{}
	}
	for name, rec := range s.Stores {
		if rec == nil {
			delete(s.Stores, name)
		}
	}
	return s
}

// Save writes through a temporary file so a crash mid-write cannot leave a
// truncated state that would trigger a full re-collection. What another
// process recorded of the stores since this one read the file is kept: see
// takeTheirs.
func (s *State) Save() error {
	if s.path == "" {
		return nil
	}
	if dir := filepath.Dir(s.path); dir != "." {
		// 0750, matching the 0600 of the file itself: the only thing this
		// directory is created to hold is the state, and nothing outside the
		// owner and its group could read that anyway.
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	s.takeTheirs()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if writeErr := replaceFile(s.path, b); writeErr != nil {
		return writeErr
	}
	s.loaded = s.storesCopy()
	return nil
}

// replaceFile writes b beside path and renames it over path, so a reader sees
// either the old file whole or the new one whole and never a half.
//
// The rename is what makes that true for a reader. It is not what makes it
// true for a machine that loses power: a rename can reach the disk before the
// contents it renames, and what comes back is then a name with nothing under
// it. So the contents are flushed before the rename and the directory after
// it, which is the pair that turns "never a half" into something that survives
// the plug being pulled. The backfill checkpoint is saved this way after every
// repository and is read back by a walk that will skip whatever it names, so a
// zero length file there is not a cosmetic problem; the sweep's state pays one
// flush a sweep for the same guarantee.
func replaceFile(path string, b []byte) error {
	return replaceFileWith(path, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// replaceFileWith is replaceFile for contents written as they are produced
// rather than held whole first, which the cache file is: tens of megabytes
// that would otherwise be in memory twice for the length of every save.
func replaceFileWith(path string, write func(io.Writer) error) error {
	tmp := path + ".tmp"
	if err := writeWhole(tmp, write); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// writeWhole writes path through write and flushes it, so what the rename
// above puts in place is the contents and not just the name of them.
func writeWhole(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	buffered := bufio.NewWriterSize(f, 1<<16)
	if err = write(buffered); err == nil {
		err = buffered.Flush()
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// syncDir flushes the directory entry the rename above created.
//
// Its failure is not reported, and that is deliberate rather than lazy: a
// directory cannot be opened for this on every platform the binary is built
// for, Windows among them, and the file's own contents have already been
// flushed. A saved state under a name that has not reached the disk yet is the
// small half of the problem; refusing a save that worked would be the larger
// one.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// Detached is a copy of the state that is never saved: whatever a run marks
// in it goes nowhere.
//
// The refill of a migration reads as a backfill reads, from what the state
// file knows, and must leave none of its own marks there, for the reason a
// card-only sweep leaves none: every field is a claim that something reached
// the stores, and a refill hands the stores one measurement of each family
// it runs. A family marked as run would skip its next sweep, which the
// other measurements of that family wait for; a history marked as read would
// leave the daily star counts it did not write unread for good.
func (s *State) Detached() *State {
	// What is marshaled here is what LoadState reads back, so it marshals;
	// were it ever not to, the copy is a state with nothing in it, which a
	// backfill reads as a first run and which is never saved either way.
	b, err := json.Marshal(s)
	if err != nil {
		return decodeState(nil)
	}
	return decodeState(b)
}

// Due reports whether a family should run now.
func (s *State) Due(family string, every time.Duration, now time.Time) bool {
	last, ok := s.LastRun[family]
	return !ok || now.Sub(last) >= every
}

func (s *State) Mark(family string, now time.Time) { s.LastRun[family] = now }

// FullDue reports whether a family's whole-page read is due: never done, or
// done longer ago than every.
func (s *State) FullDue(family string, every time.Duration, now time.Time) bool {
	last, ok := s.LastFull[family]
	return !ok || now.Sub(last) >= every
}

func (s *State) MarkFull(family string, now time.Time) { s.LastFull[family] = now }

// FirstSight reports whether a repository still owes its one full walk of the
// stargazer list. It records nothing: MarkSeen does, once the walk came back.
func (s *State) FirstSight(full string) bool {
	_, seen := s.FirstSaw[full]
	return !seen
}

// MarkSeen records that a repository's full walk of the stargazer list came
// back. A list GitHub hides from the token comes back too, as a 404 the
// collector reads as nothing to collect, and walking it again would find the
// same.
//
// Only a walk that returned no error calls it. Recorded before the walk, as it
// used to be, a first walk that a 502 cut short retired the repository all the
// same: every later sweep read its newest hundred through the batch, and the
// older stars stayed unread until somebody ran a backfill, which since 2.5.1
// walks every stargazer list whole and before it did not.
func (s *State) MarkSeen(full string, now time.Time) { s.FirstSaw[full] = now }

// HistoryDue reports whether a repository's daily star history has never been
// read whole, which a repository seen for the first time and every repository
// of a state file older than the field both answer yes to.
func (s *State) HistoryDue(full string) bool {
	_, read := s.HistoryRead[full]
	return !read
}

// MarkHistory records that a repository's daily star history was read back to
// its first week. Only a walk that got there calls it.
func (s *State) MarkHistory(full string, now time.Time) { s.HistoryRead[full] = now }

// DeploymentsDue reports whether a repository's deployments have never been
// walked whole with their statuses, which a repository seen for the first
// time and every repository of a state file older than the field both answer
// yes to.
func (s *State) DeploymentsDue(full string) bool {
	_, read := s.DeploymentsRead[full]
	return !read
}

// MarkDeployments records that a repository's deployments were walked whole
// with their statuses. Only a walk that got to the end of the list calls it,
// once every sink took the rows.
func (s *State) MarkDeployments(full string, now time.Time) { s.DeploymentsRead[full] = now }

// KeepOpenAlerts records a repository's open Dependabot alerts, and forgets
// the repository when it has none, so a file does not keep a key for every
// repository ever swept.
func (s *State) KeepOpenAlerts(full string, alerts []collect.DependabotAlert) {
	if len(alerts) == 0 {
		delete(s.OpenAlerts, full)
		return
	}
	if s.OpenAlerts == nil {
		s.OpenAlerts = map[string][]collect.DependabotAlert{}
	}
	s.OpenAlerts[full] = alerts
}
