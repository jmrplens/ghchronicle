package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
	"github.com/jmrplens/ghchronicle/v2/test/e2e/racereport"
)

// A -once on a schedule offers the same history at every run: the calendar's
// trailing year, every alert, every star day. Up to 2.10.0 it kept no write
// ledger and sent all of it every time, and InfluxDB 3 Core, which does not
// compact, keeps every rewrite of a partition as one more Parquet file: hourly,
// gh_contribution_day alone passed 40,000 files in about four and a half days.
// These run the real binary twice and hold the second run to sending only
// what the first did not deliver.

// TestASecondOnceSendsOnlyWhatChanged: two -once runs with nothing changed at
// GitHub between them, the second made to run every family again, and not one
// row of the second is a row the store already took from the first.
func TestASecondOnceSendsOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	rec := newCapture(t, nil)
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))

	sweepOnce(t, cfg)
	first := sentLines(t, rec.Writes())
	if len(first) < 100 || first.count("gh_contribution_day") == 0 {
		t.Fatalf("the first run sent %d rows, %d of the calendar, so this proves nothing",
			len(first), first.count("gh_contribution_day"))
	}
	if _, err := os.Stat(filepath.Join(dir, "state-written.bin")); err != nil {
		t.Fatalf("the first -once saved no write ledger: %v", err)
	}

	forgetLastRun(t, dir)
	before := len(rec.Writes())
	out := sweepOnce(t, cfg)
	second := sentLines(t, rec.Writes()[before:])
	if again := second.sentIn(first); len(again) > 0 {
		t.Errorf("the second -once sent again %d of the %d rows it sent, the store holding every one; for "+
			"instance:\n%s", len(again), len(second), strings.Join(firstOf(again, 5), "\n"))
	}
	// Not a run that had nothing due: it offered the calendar again, and held
	// it back.
	if held := heldBack(out); held < first.count("gh_contribution_day") {
		t.Errorf("the second run held back %d rows, fewer than the %d calendar days it offered again:\n%s",
			held, first.count("gh_contribution_day"), out)
	}
}

// heldBack adds up what each written line of a run's log says the ledger held
// back.
func heldBack(log string) int {
	total := 0
	for _, m := range regexp.MustCompile(`"?unchanged"?[=:](\d+)`).FindAllStringSubmatch(log, -1) {
		n, _ := strconv.Atoi(m[1])
		total += n
	}
	return total
}

// TestAStoreThatRefusedARowGetsItAtTheNextOnce: the ledger records only what
// a store took, so the calendar the store refused at the first -once goes out
// at the second, and nothing the store took the first time goes out again.
func TestAStoreThatRefusedARowGetsItAtTheNextOnce(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	var refusing atomic.Bool
	refusing.Store(true)
	rec := newCapture(t, func(body []byte) (int, string) {
		if refusing.Load() && strings.Contains(string(body), "gh_contribution_day") {
			return 503, `{"error":"the store is starting"}`
		}
		return 0, ""
	})
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))

	out, err := run(t, 2*time.Minute, "-config", cfg, "-once")
	if err != nil {
		t.Fatalf("the first run failed: %v\n%s", err, out)
	}
	var refused []capturedRequest
	for _, r := range rec.Requests() {
		if !r.Accepted {
			refused = append(refused, r)
		}
	}
	calendar := sentLines(t, refused).identities("gh_contribution_day")
	if len(calendar) == 0 {
		t.Fatalf("the store refused no calendar day, so this proves nothing:\n%s", out)
	}
	taken := sentLines(t, rec.Writes())

	refusing.Store(false)
	forgetLastRun(t, dir)
	before := len(rec.Writes())
	sweepOnce(t, cfg)
	second := sentLines(t, rec.Writes()[before:])
	got := second.identities("gh_contribution_day")
	for id := range calendar {
		if !got[id] {
			t.Errorf("the calendar day the store refused never reached it: %s", id)
		}
	}
	if again := second.sentIn(taken); len(again) > 0 {
		t.Errorf("the second -once sent again %d rows the store took from the first; for instance:\n%s",
			len(again), strings.Join(firstOf(again, 5), "\n"))
	}
}

// TestOverlappingOnceRunsTakeTurnsWithTheLedger: a -once from cron that runs
// past the next start meets the next one. Each loads the ledger and saves the
// whole of it on its way out, so beside each other they would put back what
// they loaded, in an order that can leave the file saying a row went out at
// the value the store does not hold. The second waits for the first, and the
// ledger they leave is whole and holds what both sent.
func TestOverlappingOnceRunsTakeTurnsWithTheLedger(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	gate := make(chan struct{})
	var arrived atomic.Int32
	rec := newCapture(t, func(body []byte) (int, string) {
		if len(body) > 0 {
			arrived.Add(1)
			select {
			case <-gate:
			case <-time.After(time.Minute):
			}
		}
		return 0, ""
	})
	dir := t.TempDir()
	// Hourly, so that nothing the first run marks is due again when the
	// second gets the ledger, however slowly the first ends.
	cfg := writeSinkConfigAt(t, dir, gh.URL(), influxConfig(rec, ""), everyFamilyAt("1h"))

	first := startOnce(t, cfg)
	if !waitFor(time.Minute, func() bool { return arrived.Load() > 0 || first.exited() }) || first.exited() {
		close(gate)
		t.Fatalf("the first run never wrote:\n%s", first.wait(t))
	}
	second := startOnce(t, cfg)
	waited := waitFor(30*time.Second, func() bool {
		return strings.Contains(second.output(), "waiting for the run holding the write ledger") || second.exited()
	})
	close(gate)
	firstOut, secondOut := first.wait(t), second.wait(t)
	if !waited || !strings.Contains(secondOut, "waiting for the run holding the write ledger") {
		t.Fatalf("the second -once ran beside the first instead of waiting for it:\n%s", secondOut)
	}
	for _, out := range []string{firstOut, secondOut} {
		if strings.Contains(out, "sink write failed") {
			t.Errorf("a sink failed to write:\n%s", out)
		}
	}
	// It read the state file once it had the ledger, so it started from the
	// marks the first left and found every family swept within the hour. Read
	// before the wait, the state file was the one the first had not yet
	// marked, and the second swept every family again.
	if written := strings.Count(secondOut, "msg=written"); written > 0 {
		t.Errorf("the second -once wrote %d families after waiting, want none due:\n%s", written, secondOut)
	}

	path := filepath.Join(dir, "state-written.bin")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const magic, record = "GHCLDG1\n", 20
	if !strings.HasPrefix(string(raw), magic) || (len(raw)-len(magic))%record != 0 {
		t.Fatalf("the ledger the two runs left is torn: %d bytes", len(raw))
	}
	if n := sink.LoadLedger(path, 0, 0).Len(); n < 100 {
		t.Fatalf("the ledger the two runs left remembers %d rows", n)
	}

	// The second started from the marks the first left, so it had little or
	// nothing due; a third that runs every family again sends nothing either
	// of them delivered, which is the ledger holding what both sent.
	delivered := sentLines(t, rec.Writes())
	forgetLastRun(t, dir)
	before := len(rec.Writes())
	sweepOnce(t, cfg)
	if again := sentLines(t, rec.Writes()[before:]).sentIn(delivered); len(again) > 0 {
		t.Errorf("after two overlapping runs a third sent again %d rows the store held; for instance:\n%s",
			len(again), strings.Join(firstOf(again, 5), "\n"))
	}
}

// lines is the rows a store was sent, each by its identity and its values,
// in a form that does not depend on the order the sink wrote fields in.
type lines map[string]string

// sentLines reads the line protocol of the given requests.
func sentLines(t *testing.T, reqs []capturedRequest) lines {
	t.Helper()
	var body strings.Builder
	for _, r := range reqs {
		body.Write(r.Body)
		body.WriteString("\n")
	}
	out := lines{}
	for _, p := range parseLineProtocol(t, body.String()) {
		id := lineIdentity(p)
		keys := make([]string, 0, len(p.Fields))
		for k, v := range p.Fields {
			keys = append(keys, fmt.Sprintf("%s=%#v", k, v))
		}
		sort.Strings(keys)
		out[id+" "+strings.Join(keys, ",")] = id
	}
	return out
}

// lineIdentity is what a store keys a row by.
func lineIdentity(p lpPoint) string {
	keys := make([]string, 0, len(p.Tags))
	for k, v := range p.Tags {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	return p.Measurement + "," + strings.Join(keys, ",") + " " + time.Unix(0, p.Time).UTC().Format(time.RFC3339Nano)
}

// count is how many rows of measurement there are.
func (l lines) count(measurement string) int {
	return len(l.identities(measurement))
}

// identities is the identity of every row of measurement.
func (l lines) identities(measurement string) map[string]bool {
	out := map[string]bool{}
	for _, id := range l {
		if strings.HasPrefix(id, measurement+",") {
			out[id] = true
		}
	}
	return out
}

// sentIn is every row of l that other holds with the same values.
func (l lines) sentIn(other lines) []string {
	var out []string
	for row := range l {
		if _, ok := other[row]; ok {
			out = append(out, row)
		}
	}
	sort.Strings(out)
	return out
}

// firstOf is at most n of rows.
func firstOf(rows []string, n int) []string {
	return rows[:min(n, len(rows))]
}

// forgetLastRun takes every family's mark out of the state file, so the next
// -once runs them all again and offers what the last one offered.
func forgetLastRun(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return // a run stopped before it marked anything
	}
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	delete(state, "last_run")
	if raw, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// onceProcess is a run in the background, whose log the test reads while it
// runs.
type onceProcess struct {
	cmd  *exec.Cmd
	out  *syncBuffer
	done chan error
	gone atomic.Bool
}

// startOnce starts a -once and leaves it running.
func startOnce(t *testing.T, cfg string) *onceProcess {
	t.Helper()
	return startRun(t, "-config", cfg, "-once")
}

// startRun starts the binary with args and leaves it running.
func startRun(t *testing.T, args ...string) *onceProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = collectorEnviron()
	prepareForTermination(cmd)
	p := &onceProcess{cmd: cmd, out: &syncBuffer{}, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = p.out, p.out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the binary: %v", err)
	}
	go func() {
		err := cmd.Wait()
		p.gone.Store(true)
		p.done <- err
	}()
	return p
}

func (p *onceProcess) output() string { return p.out.String() }

func (p *onceProcess) exited() bool { return p.gone.Load() }

// stop asks the run to stop the way a timer or Ctrl-C does, waits for it to
// end however it ends, and returns what it printed.
func (p *onceProcess) stop(t *testing.T) string {
	t.Helper()
	if err := signalTermination(p.cmd.Process); err != nil {
		t.Fatalf("stopping the run: %v", err)
	}
	err := <-p.done
	p.done <- err
	out := p.out.String()
	racereport.Check(t, out)
	return out
}

// wait waits for the run to end, fails the test if it failed, and returns
// what it printed.
func (p *onceProcess) wait(t *testing.T) string {
	t.Helper()
	err := <-p.done
	out := p.out.String()
	racereport.Check(t, out)
	if err != nil {
		t.Errorf("ghchronicle -once failed: %v\n%s", err, out)
	}
	p.done <- err
	return out
}

// everyFamilyAt is a cadence for every family the fake answers.
func everyFamilyAt(every string) map[string]string {
	out := make(map[string]string, len(families))
	for _, f := range families {
		out[f] = every
	}
	return out
}

// TestAStorePointedElsewhereIsSentEverything: the ledger keys by sink, and a
// sink pointed at another InfluxDB keeps its name, so a -once that kept the
// state directory sent the new store only what changed since the last run,
// and the calendar, every alert and every star day never reached it. The
// state file records where the sink pointed, and the new store is sent
// everything, the jobs of the runs the cache file remembers among it.
func TestAStorePointedElsewhereIsSentEverything(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	a := newCapture(t, nil)
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(a, ""))
	sweepOnce(t, cfg)
	toA := sentLines(t, a.Writes())

	b := newCapture(t, nil)
	if again := writeSinkConfig(t, dir, gh.URL(), influxConfig(b, "")); again != cfg {
		t.Fatalf("the configuration moved from %s to %s", cfg, again)
	}
	forgetLastRun(t, dir)
	out := sweepOnce(t, cfg)
	toB := sentLines(t, b.Writes())
	for _, m := range []string{"gh_contribution_day", "gh_dependabot_alert_item", "gh_star_day", "gh_workflow_job"} {
		if toA.count(m) == 0 {
			t.Fatalf("the first store got no %s, so this proves nothing", m)
		}
		if toB.count(m) < toA.count(m) {
			t.Errorf("the store the sink now points at got %d of the %d rows of %s the first got", toB.count(m),
				toA.count(m), m)
		}
	}
	if !strings.Contains(out, "points somewhere other than the state file recorded") {
		t.Errorf("the run did not say the store was pointed elsewhere:\n%s", out)
	}

	// And the new store is then kept like any other: nothing is sent twice.
	forgetLastRun(t, dir)
	before := len(b.Writes())
	sweepOnce(t, cfg)
	if again := sentLines(t, b.Writes()[before:]).sentIn(toB); len(again) > 0 {
		t.Errorf("the next -once sent the new store again %d rows it took; for instance:\n%s", len(again),
			strings.Join(firstOf(again, 5), "\n"))
	}
}

// TestAOnceThroughAPipeSendsTheSQLAgain: the documented `-once | psql` gives
// the SQL sink no way to know what psql loaded, which goes on past a statement
// it refused, so a -once keeps no ledger for it and prints every row at every
// run, as up to 2.10.0. Recorded, a row of a past day the load refused was
// never printed again. Told `dedupe: true` in so many words, it keeps one.
func TestAOnceThroughAPipeSendsTheSQLAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, setting string
		again         bool
	}{
		{"the default", "", true},
		{"dedupe: true", "\n    dedupe: true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := newFakeGitHub(t)
			dir := t.TempDir()
			cfg := writeSinkConfig(t, dir, gh.URL(), "  sql:\n    dialect: postgres\n    path: \"-\""+tc.setting)
			calendar := func() int {
				out, _, err := runSplit(t, 2*time.Minute, "-config", cfg, "-once")
				if err != nil {
					t.Fatalf("ghchronicle -once failed: %v", err)
				}
				return strings.Count(out, `INSERT INTO "gh_contribution_day"`)
			}
			first := calendar()
			if first == 0 {
				t.Fatal("the first run printed no calendar day, so this proves nothing")
			}
			forgetLastRun(t, dir)
			second := calendar()
			if tc.again && second < first {
				t.Errorf("the second -once printed %d of the %d calendar days the first printed to a pipe", second,
					first)
			}
			if !tc.again && second != 0 {
				t.Errorf("told to keep a ledger, the second -once printed %d calendar days again", second)
			}
		})
	}
}

// TestAOnceStoppedMidSweepSavesWhatItDelivered: closing the sinks is what
// saves the ledger, and a -once stopped by a timer or Ctrl-C, or ended by a
// failure, left by an exit that skipped it, so the next run sent again every
// row the store had taken, which on InfluxDB 3 Core is a file per partition.
func TestAOnceStoppedMidSweepSavesWhatItDelivered(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	gate := make(chan struct{})
	var stopping atomic.Bool
	var taken atomic.Int32
	rec := newCapture(t, func(body []byte) (int, string) {
		if len(body) == 0 {
			return 0, ""
		}
		if stopping.Load() || taken.Add(1) > 5 {
			select {
			case <-gate:
			case <-time.After(time.Minute):
			}
			return 503, `{"error":"stopped"}`
		}
		return 0, ""
	})
	t.Cleanup(func() { close(gate) })
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))

	p := startOnce(t, cfg)
	if !waitFor(time.Minute, func() bool { return taken.Load() > 5 || p.exited() }) || p.exited() {
		t.Fatalf("the run never reached a write it would be stopped in:\n%s", p.wait(t))
	}
	stopping.Store(true)
	delivered := sentLines(t, rec.Writes())
	if len(delivered) == 0 {
		t.Fatal("the store took nothing before the stop, so this proves nothing")
	}
	out := p.stop(t)
	if n := sink.LoadLedger(filepath.Join(dir, "state-written.bin"), 0, 0).Len(); n == 0 {
		t.Fatalf("stopped, the -once left no ledger:\n%s", out)
	}

	stopping.Store(false)
	taken.Store(-1 << 20)
	forgetLastRun(t, dir)
	before := len(rec.Writes())
	sweepOnce(t, cfg)
	if again := sentLines(t, rec.Writes()[before:]).sentIn(delivered); len(again) > 0 {
		t.Errorf("after the stop the next -once sent again %d rows the store took; for instance:\n%s",
			len(again), strings.Join(firstOf(again, 5), "\n"))
	}
}

// TestAOnceBesideABackfillSweepsNothing: a backfill holds the ledger for
// hours, writing through it, so a -once that starts meanwhile ends at once,
// cleanly, and writes nothing: beside it, a value the backfill read before
// the -once wrote a newer one would land after it, the ledger saying the
// newer, and that row of a past day would be held back for good.
func TestAOnceBesideABackfillSweepsNothing(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	gate := make(chan struct{})
	var arrived atomic.Int32
	rec := newCapture(t, func(body []byte) (int, string) {
		if len(body) > 0 {
			arrived.Add(1)
			select {
			case <-gate:
			case <-time.After(time.Minute):
			}
		}
		return 0, ""
	})
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))

	backfill := startRun(t, "-config", cfg, "-backfill", "-backfill-since", "30d", "-families", "account")
	if !waitFor(time.Minute, func() bool { return arrived.Load() > 0 || backfill.exited() }) || backfill.exited() {
		close(gate)
		t.Fatalf("the backfill never wrote:\n%s", backfill.wait(t))
	}
	before := len(rec.Requests())
	out, err := run(t, 30*time.Second, "-config", cfg, "-once")
	written := len(rec.Requests()) - before
	close(gate)
	backfillOut := backfill.wait(t)
	if err != nil {
		t.Fatalf("a -once beside a backfill failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "a backfill holds the write ledger, so this run sweeps nothing") {
		t.Errorf("the -once did not say why it swept nothing:\n%s", out)
	}
	if written > 0 || strings.Contains(string(out), "msg=written") {
		t.Errorf("the -once beside the backfill wrote %d requests:\n%s", written, out)
	}
	if !strings.Contains(backfillOut, "backfill") || strings.Contains(backfillOut, "sink write failed") {
		t.Errorf("the backfill did not end as it should:\n%s", backfillOut)
	}
}

// TestABackfillWritesWhatTheLedgerHolds: a backfill holds the ledger, so that
// no -once writes beside it, and writes through it: every row it walks goes
// out, the ones the ledger remembers among them, since a backfill is how a
// store missing rows is filled.
func TestABackfillWritesWhatTheLedgerHolds(t *testing.T) {
	t.Parallel()
	gh := newFakeGitHub(t)
	rec := newCapture(t, nil)
	dir := t.TempDir()
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))
	sweepOnce(t, cfg)
	calendar := sentLines(t, rec.Writes()).identities("gh_contribution_day")
	if len(calendar) == 0 {
		t.Fatal("the -once sent no calendar day, so this proves nothing")
	}

	before := len(rec.Writes())
	out, err := run(t, 2*time.Minute, "-config", cfg, "-backfill", "-backfill-since", "30d", "-families", "account")
	if err != nil {
		t.Fatalf("the backfill failed: %v\n%s", err, out)
	}
	again := 0
	for id := range sentLines(t, rec.Writes()[before:]).identities("gh_contribution_day") {
		if calendar[id] {
			again++
		}
	}
	if again == 0 {
		t.Errorf("the backfill wrote none of the calendar days the ledger remembers:\n%s", out)
	}
	if held := heldBack(string(out)); held > 0 {
		t.Errorf("the backfill held back %d rows:\n%s", held, out)
	}
}
