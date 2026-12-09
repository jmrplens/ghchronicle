package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
)

// ledgerConfig is a configuration whose write ledger is at its default place
// beside a state file in dir.
func ledgerConfig(dir string) *config.Config {
	state := filepath.Join(dir, "state.json")
	return &config.Config{StateFile: state, Sinks: config.Sinks{DedupeFile: filepath.Join(dir, "state-written.bin")}}
}

// TestAOnceWaitsForTheOnceThatKeepsTheLedger: two runs that each load the
// ledger and save the whole of it on the way out would each put back what
// they loaded, in an order that can leave the file saying a row went out at
// the value the store does not hold. So the second waits, and keeps the
// ledger once the first lets go.
func TestAOnceWaitsForTheOnceThatKeepsTheLedger(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	first, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByOneShot, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	logger, _ := newLogger(config.Log{Level: "info"}, &logs)
	type held struct {
		lock *run.Lock
		keep bool
		err  error
	}
	done := make(chan held, 1)
	go func() {
		lock, keep, holdErr := holdLedger(context.Background(), cfg, run.HeldByOneShot, 0, logger)
		done <- held{lock, keep, holdErr}
	}()
	if !waitUntil(func() bool { return strings.Contains(logs.String(), "waiting for the run holding the write ledger") }) {
		t.Fatalf("the second run never said it waits:\n%s", logs.String())
	}
	select {
	case got := <-done:
		t.Fatalf("the second run took the ledger beside the first: keep %v, %v", got.keep, got.err)
	default:
	}
	if err = first.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || !got.keep {
			t.Fatalf("once the first let go: keep %v, %v", got.keep, got.err)
		}
		_ = got.lock.Release()
	case <-time.After(lockPoll + 5*time.Second):
		t.Fatal("the second run never took the ledger the first let go of")
	}
}

// TestAServiceWaitsForAOnceToo: the service saves the ledger for as long as it
// runs, and a -once still sweeping would save its own over it at its end.
func TestAServiceWaitsForAOnceToo(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	once, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByOneShot, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = once.Release() }()
	logger, _ := newLogger(config.Log{Level: "error"}, &syncBuffer{})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	lock, keep, err := holdLedger(ctx, cfg, run.HeldByService, 0, logger)
	if !errors.Is(err, context.DeadlineExceeded) || keep || lock != nil {
		t.Errorf("a service beside a -once: keep %v, %v; want it still waiting when stopped", keep, err)
	}
}

// TestAOnceBesideTheServiceKeepsNoLedger: the service keeps its ledger for
// weeks, so a -once beside it does not wait; it writes every row it offers,
// as every -once did up to 2.10.0, and saves no ledger over the service's.
func TestAOnceBesideTheServiceKeepsNoLedger(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	service, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByService, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Release() }()
	var logs syncBuffer
	logger, _ := newLogger(config.Log{Level: "warn"}, &logs)
	lock, keep, err := holdLedger(context.Background(), cfg, run.HeldByOneShot, 0, logger)
	if err != nil || keep || lock != nil {
		t.Errorf("a -once beside the service: keep %v, %v", keep, err)
	}
	if !strings.Contains(logs.String(), "this run keeps none and writes every row it offers") {
		t.Errorf("the run did not say why it keeps no ledger:\n%s", logs.String())
	}
	built, ledger, err := buildSinks(&config.Config{StateFile: cfg.StateFile, Sinks: config.Sinks{
		DedupeFile: cfg.Sinks.DedupeFile, SQL: &config.SQLSink{Path: filepath.Join(t.TempDir(), "out.sql")},
	}}, logger, true, keep)
	if err != nil {
		t.Fatal(err)
	}
	closeAll(t, built)
	if ledger != nil {
		t.Error("a -once beside the service opened the service's ledger")
	}
}

// TestAOnceGivesUpOnAOnceThatHoldsTheLedgerPastItsWait: a -once that hung
// holding the ledger would otherwise have every later start of the schedule
// wait behind it, one more at each. Past its wait the -once ends without
// sweeping, saying who holds it, and the next start runs what is due.
func TestAOnceGivesUpOnAOnceThatHoldsTheLedgerPastItsWait(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	hung, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByOneShot, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hung.Release() }()
	logger, _ := newLogger(config.Log{Level: "error"}, &syncBuffer{})
	start := time.Now()
	lock, keep, err := holdLedger(context.Background(), cfg, run.HeldByOneShot, 300*time.Millisecond, logger)
	busy, ok := errors.AsType[*ledgerBusyError](err)
	if !ok || keep || lock != nil {
		t.Fatalf("a -once behind one that hung: keep %v, %v; want it to give up", keep, err)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took > lockPoll+5*time.Second {
		t.Errorf("it gave up after %v, want its wait of 300ms", took)
	}
	if busy.backfill || busy.held == nil || !strings.Contains(busy.Error(), "the next start runs what is due") {
		t.Errorf("it gave up as %+v: %v", busy, busy)
	}
}

// TestAOnceDoesNotWaitForABackfill: a backfill holds the ledger for hours,
// writing through it, so a -once that finds it ends at once and sweeps
// nothing, rather than writing beside it: a value the backfill read before
// the -once wrote a newer one would land after it, with the ledger saying the
// newer. A backfill waits for a -once, and the service for a backfill.
func TestAOnceDoesNotWaitForABackfill(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	backfill, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByBackfill, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	logger, _ := newLogger(config.Log{Level: "error"}, &syncBuffer{})
	start := time.Now()
	lock, keep, err := holdLedger(context.Background(), cfg, run.HeldByOneShot, time.Hour, logger)
	if busy, ok := errors.AsType[*ledgerBusyError](err); !ok || !busy.backfill || keep || lock != nil {
		t.Fatalf("a -once beside a backfill: keep %v, %v; want it to end at once", keep, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it waited %v for a backfill", took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if lock, keep, err = holdLedger(ctx, cfg, run.HeldByService, 0, logger); !errors.Is(err, context.DeadlineExceeded) ||
		keep || lock != nil {
		t.Errorf("a service beside a backfill: keep %v, %v; want it still waiting when stopped", keep, err)
	}
	if err = backfill.Release(); err != nil {
		t.Fatal(err)
	}

	once, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByOneShot, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if lock, keep, err = holdLedger(ctx, cfg, run.HeldByBackfill, 0, logger); !errors.Is(err, context.DeadlineExceeded) ||
		keep || lock != nil {
		t.Errorf("a backfill beside a -once: keep %v, %v; want it still waiting when stopped", keep, err)
	}
	_ = once.Release()

	service, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByService, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Release() }()
	if lock, keep, err = holdLedger(context.Background(), cfg, run.HeldByBackfill, 0, logger); err != nil || keep ||
		lock != nil {
		t.Errorf("a backfill beside the service: keep %v, %v; want it to keep none and go on", keep, err)
	}
}

// TestOnlyAOnceHasAWait: the shortest cadence the configuration runs, for a
// -once, and no bound for any other run, which a person started or which is
// the service.
func TestOnlyAOnceHasAWait(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		GitHub: config.GitHub{Token: "t"}, Targets: config.Targets{User: "octocat"},
		Every: config.Every{Default: "2h", Families: map[string]string{"actions": "20m"}},
		Sinks: config.Sinks{Stdout: true, DedupeFile: "off"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := onceWait(cfg, &options{once: true}); got != 20*time.Minute {
		t.Errorf("a -once waits %v, want the 20m of its shortest cadence", got)
	}
	for _, o := range []options{{}, {backfill: true}, {migrate: true, yes: true}, {card: "c.svg", cardOnly: true}} {
		if got := onceWait(cfg, &o); got != 0 {
			t.Errorf("%+v waits %v, want no bound", o, got)
		}
	}
}

// TestNoLedgerNoLock: a run that keeps no ledger, or a configuration that
// turns it off, takes no lock and waits for nobody.
func TestNoLedgerNoLock(t *testing.T) {
	t.Parallel()
	cfg := ledgerConfig(t.TempDir())
	held, err := run.TakeLock(cfg.LedgerLockFile(), run.HeldByOneShot, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	logger, _ := newLogger(config.Log{Level: "error"}, &syncBuffer{})
	if lock, keep, holdErr := holdLedger(context.Background(), cfg, "", 0, logger); lock != nil || keep ||
		holdErr != nil {
		t.Errorf("a card-only run: %v, keep %v, %v", lock, keep, holdErr)
	}
	cfg.Sinks.DedupeFile = "off"
	if cfg.LedgerLockFile() != "" {
		t.Errorf("dedupe_file: off has a ledger lock at %q", cfg.LedgerLockFile())
	}
	if lock, keep, holdErr := holdLedger(context.Background(), cfg, run.HeldByOneShot, 0, logger); lock != nil || keep ||
		holdErr != nil {
		t.Errorf("dedupe_file: off: %v, keep %v, %v", lock, keep, holdErr)
	}
}
