package e2e

import (
	"context"
	"encoding/json"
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
	cfg := writeSinkConfig(t, dir, gh.URL(), influxConfig(rec, ""))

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

// onceProcess is a -once running in the background, whose log the test reads
// while it runs.
type onceProcess struct {
	out  *syncBuffer
	done chan error
	gone atomic.Bool
}

// startOnce starts a -once and leaves it running.
func startOnce(t *testing.T, cfg string) *onceProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-config", cfg, "-once")
	cmd.Env = collectorEnviron()
	p := &onceProcess{out: &syncBuffer{}, done: make(chan error, 1)}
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
func (p *onceProcess) exited() bool   { return p.gone.Load() }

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
