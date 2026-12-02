package run

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// stand puts the fake's default branch on these commits, the newest its head.
func (f *branchFake) stand(branch string, commits []branchCommit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branch, f.commits, f.head = branch, slices.Clone(commits), commits[0].oid
}

// TestASwitchedDefaultBranchLeavesOneRowACommit: the default branch moves to
// one thirty commits behind and is then brought level with the first. Every
// commit was stored under the first name, branch is a tag, and a commit written
// again under the second is a row of its own for good. The list of delivered
// commits was replaced by the second branch's, so the thirty it lacked were
// forgotten and written again; and its head, new on record and old in the
// stores, was read again for its checks.
func TestASwitchedDefaultBranchLeavesOneRowACommit(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	all := monthOf(60, now.Add(-20*time.Hour))
	fake := &branchFake{branch: "main", author: "o", commits: all, head: id(60)}
	r, got := branchRunner(t, fake, now)
	rows := map[string]bool{}
	for hour := range 9 {
		switch hour {
		case 2:
			fake.stand("develop", all[30:])
		case 5:
			// The process may have been restarted in between.
			r, got = restart(t, fake, r)
		case 7:
			fake.stand("develop", all)
		}
		sweepAt(t, r, now.Add(time.Duration(hour)*time.Hour))
		for _, p := range got.take("gh_commit") {
			rows[sink.Identity(p)] = true
		}
		if len(rows) != 60 {
			t.Fatalf("hour %d: %d rows for 60 commits", hour, len(rows))
		}
	}
	if got.total() != 0 {
		t.Errorf("the running total counts %d commits delivered long before", got.total())
	}
}

// TestABranchMovedBackAndForthCountsNothing: the commits a branch lost and got
// back were counted when they were first delivered. The branch is moved back to
// a commit of the month, and to one older than any push is read back to, whose
// head is recorded without reading anything.
func TestABranchMovedBackAndForthCountsNothing(t *testing.T) {
	t.Parallel()
	for _, back := range []int{30, 800} {
		now := time.Now().UTC().Truncate(time.Second)
		all := monthOf(900, now.Add(-20*time.Hour))
		fake := &branchFake{branch: "main", author: "o", commits: all, head: all[0].oid}
		r, got := branchRunner(t, fake, now)
		sweepAt(t, r, now)
		got.take("gh_commit")
		fake.stand("main", all[back:])
		sweepAt(t, r, now.Add(time.Hour))
		fake.stand("main", all)
		sweepAt(t, r, now.Add(2*time.Hour))
		sweepAt(t, r, now.Add(3*time.Hour))
		if n := len(got.take("gh_commit")); n != 0 || got.total() != 0 {
			t.Errorf("%d commits back and forth: %d rows written again and a total of %d, want none", back, n, got.total())
		}
	}
}

// TestTheDeliveredCommitsStayBounded: what is added to is also emptied. An id
// goes once its commit is older than a push is read back to, and one without a
// day, which no release wrote, goes with the next head.
func TestTheDeliveredCommitsStayBounded(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	day := func(n int) string { return now.AddDate(0, 0, -n).Format(time.DateOnly) }
	r := branchOnly(t)
	r.State.CommitHead["o/r"] = ReadHead{OID: "old", Commits: "kept@" + day(29) + " edge@" + day(30) +
		" gone@" + day(31) + " both@" + day(3) + " undated"}
	r.recordHead("o/r", ReadHead{OID: "new", Commits: "both@" + day(3) + " fresh@" + day(0)}, now)
	want := fmt.Sprintf("both@%s fresh@%s kept@%s edge@%s", day(3), day(0), day(29), day(30))
	if got := r.State.CommitHead["o/r"]; got.Commits != want || !got.Pushed.Equal(now) {
		t.Errorf("on record %q, pushed %s; want %q, pushed now", got.Commits, got.Pushed, want)
	}
	// A head already delivered is not a push.
	r.recordHead("o/r", ReadHead{OID: "fresh" + strings.Repeat("0", 35)}, now.Add(time.Hour))
	if got := r.State.CommitHead["o/r"]; !got.Pushed.IsZero() || len(strings.Fields(got.Commits)) != 4 {
		t.Errorf("a delivered head is on record as pushed at %s with %q", got.Pushed, got.Commits)
	}
}

// branchOnly is a runner with nothing to sweep.
func branchOnly(t *testing.T) *Runner {
	t.Helper()
	r, _ := branchRunner(t, &branchFake{}, time.Now())
	return r
}
