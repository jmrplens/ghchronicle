package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/internal/teardown"
)

// fakeRows answers the rows of a copy: what Rows was asked, and the rows of
// every item named.
type fakeRows struct {
	name  string
	rows  map[string][]teardown.Row
	asked []string
	fail  error
}

func (f *fakeRows) Name() string { return f.name }

func (f *fakeRows) Rows(_ context.Context, aside string, tags, items []string) ([]teardown.Row, error) {
	f.asked = append(f.asked, aside+":"+strings.Join(tags, ",")+":"+strings.Join(items, ","))
	if f.fail != nil {
		return nil, f.fail
	}
	var out []teardown.Row
	for _, item := range items {
		out = append(out, f.rows[item]...)
	}
	return out, nil
}

// alertsAside is the copy of the alerts each store keeps in the tests.
const alertsAside = "gh_dependabot_alert_item-20261208T091004"

// owedAlerts is a state whose influxdb and postgres records owe the alerts
// back, with the copy the migration kept, as -migrate -yes leaves them.
func owedAlerts(t *testing.T, at time.Time) Input {
	t.Helper()
	in := upgradeInput(t, nil, nil, nil)
	Stamp(in.State, in.Config, in.Release)
	for _, store := range []string{"influxdb", "postgres"} {
		rec := in.State.Stores[store]
		rec.MarkApplied(alerts, at)
		rec.OweRefill(alerts, "gh_dependabot_alert_item", []string{"security"}, time.Time{})
		rec.KeepAside(run.Aside{
			Name: alertsAside, Measurement: "gh_dependabot_alert_item", Migration: alerts, At: at,
			ByServer: store == "influxdb",
		})
	}
	return in
}

// withdrawnRows is alert 7 as 2.8.1 wrote it, re-rated so twice at one
// instant, and with the state tag of a build before 1.0.0 on one of them.
func withdrawnRows() map[string][]teardown.Row {
	at := time.Date(2025, 2, 19, 21, 20, 0, 0, time.UTC)
	row := func(severity string, extra map[string]any) teardown.Row {
		cols := map[string]any{
			"ecosystem": "npm", "full_name": "o/r", "ghsa": "GHSA-7", "manifest": "package-lock.json",
			"number": "7", "owner": "o", "package": "vite", "repo": "r", "relationship": "direct",
			"scope": "runtime", "severity": severity, "alert_state": "open", "alerts": int64(1),
			"url": "https://github.com/o/r/security/dependabot/7",
		}
		maps.Copy(cols, extra)
		return teardown.Row{Time: at, Columns: cols}
	}
	return map[string][]teardown.Row{"o/r 7": {
		row("high", nil),
		row("medium", map[string]any{"state": "open"}),
	}}
}

// carrying is an Applying over owedAlerts whose copies hold alerts 5 and 7
// and whose tables, read back, hold 5 alone: 7 is the alert GitHub withdrew.
func carrying(t *testing.T, at time.Time, log *bytes.Buffer) (Input, Applying, map[string][]sink.Point) {
	t.Helper()
	in := owedAlerts(t, at)
	written := map[string][]sink.Point{}
	items := func(name string) *fakeItems {
		return &fakeItems{name: name, tables: map[string][]string{
			alertsAside: {"o/r 5", "o/r 7"}, "gh_dependabot_alert_item": {"o/r 5"},
		}}
	}
	return in, Applying{
		Config: in.Config, State: in.State, Save: func() error { return nil },
		Refill:  func(context.Context, RefillWalk) error { return nil },
		Readers: map[string]teardown.ItemReader{"influxdb": items("influxdb"), "postgres": items("postgres")},
		Rows: map[string]teardown.RowReader{
			"influxdb": &fakeRows{name: "influxdb", rows: withdrawnRows()},
			"postgres": &fakeRows{name: "postgres", rows: withdrawnRows()},
		},
		Carry: func(_ context.Context, store string, points []sink.Point) error {
			written[store] = append(written[store], points...)
			return nil
		},
		Now: func() time.Time { return at.Add(time.Hour) }, Log: slog.New(slog.NewTextHandler(log, nil)),
		Resume: "run it again",
	}, written
}

// TestWhatGitHubNoLongerServesIsCarriedOver: an alert the refill did not read
// back, because no list returns a withdrawn one, is written back from the
// copy into the store the copy is in, in the new shape: one row for the two
// the old shape kept, severity, relationship and scope as their fields, and
// the state tag of an older shape left out. The refill is then paid.
func TestWhatGitHubNoLongerServesIsCarriedOver(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	in, a, written := carrying(t, at, &log)
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []string{"influxdb", "postgres"} {
		if in.State.Stores[store].Refill != nil {
			t.Errorf("%s still owes a refill whose rows were carried over", store)
		}
		checkAlertSeven(t, store, written[store])
	}
	got := done.Refill.Reconciled
	if len(got) != 2 || got[0].Carried != 1 || got[0].Owed || got[0].Err != nil || !slices.Equal(got[0].Gone, []string{"o/r 7"}) {
		t.Errorf("reconciled %+v", got)
	}
	if !strings.Contains(log.String(), `level=INFO msg=reconciled sink=influxdb measurement=gh_dependabot_alert_item `+
		`aside=`+alertsAside+` items_before=2 items_after=1 not_served=1 first="o/r 7" carried_over=1`) {
		t.Errorf("the log does not say what was carried over:\n%s", log.String())
	}
	var out bytes.Buffer
	done.Refill.print(&out)
	if !strings.Contains(out.String(), "1 GitHub no longer serves, carried over from the copy in the new shape, 1 row: o/r 7") {
		t.Errorf("the outcome reads:\n%s", out.String())
	}
}

// checkAlertSeven holds what one store was written to alert 7 in the new
// shape.
func checkAlertSeven(t *testing.T, store string, points []sink.Point) {
	t.Helper()
	if len(points) != 1 {
		t.Fatalf("%s was written %v, want alert 7 once", store, points)
	}
	p := points[0]
	want, _ := Tags("gh_dependabot_alert_item")
	if got := slices.Sorted(maps.Keys(p.Tags)); !slices.Equal(got, want) || p.Tags["number"] != "7" {
		t.Errorf("%s: tags %v, want the new shape's %v", store, p.Tags, want)
	}
	if p.Fields["alert_severity"] != "medium" || p.Fields["alert_relationship"] != "direct" ||
		p.Fields["alert_scope"] != "runtime" || p.Fields["alert_state"] != "open" || p.Fields["alerts"] != int64(1) {
		t.Errorf("%s: fields %v", store, p.Fields)
	}
	if _, has := p.Fields["state"]; has {
		t.Errorf("%s: the state tag of a build before 1.0.0 came back as a field", store)
	}
	if p.Measurement != "gh_dependabot_alert_item" || !p.Time.Equal(time.Date(2025, 2, 19, 21, 20, 0, 0, time.UTC)) {
		t.Errorf("%s: %s at %s", store, p.Measurement, p.Time)
	}
}

// TestACarryThatFailedLeavesTheRefillOwedAndTheCopyKept: the rows are only in
// the copy, so a store whose carry failed still owes the refill, which the
// next run walks and carries again, and the copy is not purged while it does,
// whatever its age. A store whose carry went through owes nothing.
func TestACarryThatFailedLeavesTheRefillOwedAndTheCopyKept(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	in, a, _ := carrying(t, at, &log)
	carry := a.Carry
	a.Carry = func(ctx context.Context, store string, points []sink.Point) error {
		if store == "postgres" {
			return errors.New("connection refused")
		}
		return carry(ctx, store, points)
	}
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if in.State.Stores["influxdb"].Refill != nil || in.State.Stores["postgres"].Refill == nil {
		t.Errorf("owed after: influxdb %v, postgres %v; want postgres alone", in.State.Stores["influxdb"].Refill,
			in.State.Stores["postgres"].Refill)
	}
	if r := done.Refill.Reconciled[1]; r.Store != "postgres" || !r.Owed || r.Err == nil ||
		!strings.Contains(r.Err.Error(), "not carried over: writing them: connection refused") {
		t.Errorf("postgres reconciled as %+v", r)
	}
	if !strings.Contains(log.String(), `level=WARN msg="refill still owed: what GitHub no longer serves was not carried over from the copy" sink=postgres`) {
		t.Errorf("the log does not say the refill is still owed:\n%s", log.String())
	}
	var out bytes.Buffer
	done.Refill.print(&out)
	if !strings.Contains(out.String(), "gh_dependabot_alert_item in postgres: what GitHub no longer serves was not "+
		"carried over, so the refill is still owed and "+alertsAside+" is kept") {
		t.Errorf("the outcome reads:\n%s", out.String())
	}

	purger := &fakePurger{name: "postgres"}
	p := Purging{
		Config: in.Config, State: in.State, Purgers: []teardown.Purger{purger},
		Now: at.Add(30 * 24 * time.Hour), Log: slog.New(slog.DiscardHandler),
	}
	p.Run(t.Context())
	if len(purger.calls) != 0 || len(in.State.Stores["postgres"].SetAside) != 1 {
		t.Errorf("a copy whose rows are still owed was purged: %v", purger.calls)
	}
	in.State.Stores["postgres"].Refill = nil
	p.Run(t.Context())
	if !slices.Equal(purger.calls, []string{"purge " + alertsAside}) {
		t.Errorf("once nothing was owed the purge sent %v", purger.calls)
	}
}

// TestACarryThatCannotBeMadeIsSaidAndNotOwed: a build with no way to read a
// copy's rows back, or a copy the store no longer holds, would owe the refill
// for ever, so each is said and the refill paid; a reading that failed is owed.
func TestACarryThatCannotBeMadeIsSaidAndNotOwed(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	for _, c := range []struct {
		name  string
		spoil func(*Applying)
		owed  bool
		err   string
	}{
		{"no way to carry", func(a *Applying) { a.Carry = nil }, false, "this build cannot read the copy's rows back"},
		{"the copy is gone", func(a *Applying) {
			a.Rows["postgres"] = &fakeRows{name: "postgres", fail: fmt.Errorf("%s is %w", alertsAside, teardown.ErrNotThere)}
		}, false, "not there"},
		{"the copy did not answer", func(a *Applying) {
			a.Rows["postgres"] = &fakeRows{name: "postgres", fail: errors.New("timeout")}
		}, true, "reading the copy's rows: timeout"},
		{"the comparison failed", func(a *Applying) {
			a.Readers["postgres"] = &fakeItems{name: "postgres"}
		}, true, "reading the copy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			in, a, _ := carrying(t, at, &bytes.Buffer{})
			c.spoil(&a)
			done, err := a.Apply(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			r := done.Refill.Reconciled[len(done.Refill.Reconciled)-1]
			if r.Store != "postgres" || r.Owed != c.owed || r.Err == nil || !strings.Contains(r.Err.Error(), c.err) {
				t.Errorf("reconciled %+v, want owed %v and %q", r, c.owed, c.err)
			}
			if owed := in.State.Stores["postgres"].Refill != nil; owed != c.owed {
				t.Errorf("postgres owes the refill: %v, want %v", owed, c.owed)
			}
		})
	}
}

// TestACopyKeptPastItsDayIsCarriedFrom: a copy ghchronicle purges itself is
// kept past its day while the refill it backs is owed, so a refill that ends
// two days on still carries from it, and only then is the copy purged. A copy
// InfluxDB removes on its own is gone at its day whatever is owed, and is
// said and not owed.
func TestACopyKeptPastItsDayIsCarriedFrom(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	in, a, written := carrying(t, at, &bytes.Buffer{})
	later := at.Add(48 * time.Hour)
	a.Now = func() time.Time { return later }
	purger := &fakePurger{name: "postgres"}
	p := Purging{
		Config: in.Config, State: in.State, Purgers: []teardown.Purger{purger}, Now: later,
		Log: slog.New(slog.DiscardHandler),
	}
	if p.Run(t.Context()); len(purger.calls) != 0 {
		t.Fatalf("a copy whose refill is owed was purged: %v", purger.calls)
	}
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := done.Refill.Reconciled[1]; r.Store != "postgres" || r.Err != nil || r.Carried != 1 || r.Owed {
		t.Errorf("postgres, two days on, reconciled as %+v", r)
	}
	checkAlertSeven(t, "postgres", written["postgres"])
	if in.State.Stores["postgres"].Refill != nil {
		t.Error("postgres still owes the refill its copy paid")
	}
	if p.Run(t.Context()); !slices.Equal(purger.calls, []string{"purge " + alertsAside}) {
		t.Errorf("once the refill was paid the purge sent %v", purger.calls)
	}

	in, a, written = carrying(t, at, &bytes.Buffer{})
	a.Now = func() time.Time { return at.Add(73 * time.Hour) }
	done, err = a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := done.Refill.Reconciled[0]; r.Store != "influxdb" || r.Owed || r.Err == nil ||
		!strings.Contains(r.Err.Error(), "due to be purged") || len(written["influxdb"]) != 0 {
		t.Errorf("influxdb, past the day it purges its copy, reconciled as %+v", r)
	}
	if in.State.Stores["influxdb"].Refill != nil {
		t.Error("influxdb owes a refill no run could pay")
	}
}

// TestAnOwedCarryLeavesTheRunFailed: -migrate -yes exits 1 when anything was
// left, and a refill still owed because a carry failed is left.
func TestAnOwedCarryLeavesTheRunFailed(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	_, a, _ := carrying(t, at, &bytes.Buffer{})
	a.Carry = func(context.Context, string, []sink.Point) error { return errors.New("connection refused") }
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := Report{Results: done.Results, Refill: done.Refill, Resume: "Run the same command again."}
	var out bytes.Buffer
	r.Print(&out)
	if !r.Failed() || !strings.HasSuffix(out.String(), "\nNothing to apply, and the refill is still owed. Run the same command again.\n") {
		t.Errorf("failed %v, the report ends:\n%s", r.Failed(), out.String())
	}
	_, a, _ = carrying(t, at, &bytes.Buffer{})
	done, _ = a.Apply(t.Context(), nil)
	if r = (Report{Refill: done.Refill}); r.Failed() {
		t.Error("a refill whose carry went through reads as failed")
	}
}

// TestATableNothingCameBackToIsEveryItemGone: a refill that wrote no row of
// the measurement leaves no table, which is every item of the copy gone, not
// a comparison that failed.
func TestATableNothingCameBackToIsEveryItemGone(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	in, a, written := carrying(t, at, &bytes.Buffer{})
	a.Readers["postgres"] = &notThere{fakeItems{name: "postgres", tables: map[string][]string{alertsAside: {"o/r 7"}}}}
	done, err := a.Apply(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := done.Refill.Reconciled[1]; r.Err != nil || r.After != 0 || r.Carried != 1 || in.State.Stores["postgres"].Refill != nil {
		t.Errorf("reconciled %+v", r)
	}
	if len(written["postgres"]) != 1 {
		t.Errorf("postgres was written %v", written["postgres"])
	}
}

// notThere answers the store's own not-there for a table it was not given.
type notThere struct{ fakeItems }

func (n *notThere) Items(ctx context.Context, table string, tags []string) ([]string, error) {
	if _, ok := n.tables[table]; !ok {
		return nil, fmt.Errorf("%s is %w", table, teardown.ErrNotThere)
	}
	return n.fakeItems.Items(ctx, table, tags)
}

// TestACarryNamesOnlyTheItemsGone: the copy is asked for the rows of the
// items the table lacks, by the item's tags, and nothing else.
func TestACarryNamesOnlyTheItemsGone(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 8, 9, 10, 4, 0, time.UTC)
	_, a, _ := carrying(t, at, &bytes.Buffer{})
	if _, err := a.Apply(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if got := a.Rows["influxdb"].(*fakeRows).asked; !slices.Equal(got, []string{alertsAside + ":full_name,number:o/r 7"}) {
		t.Errorf("the copy was asked %v", got)
	}
}
