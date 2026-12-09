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
		lock, keep, holdErr := holdLedger(context.Background(), cfg, true, false, logger)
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
	lock, keep, err := holdLedger(ctx, cfg, true, true, logger)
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
	lock, keep, err := holdLedger(context.Background(), cfg, true, false, logger)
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
	if lock, keep, holdErr := holdLedger(context.Background(), cfg, false, false, logger); lock != nil || keep ||
		holdErr != nil {
		t.Errorf("a backfill: %v, keep %v, %v", lock, keep, holdErr)
	}
	cfg.Sinks.DedupeFile = "off"
	if cfg.LedgerLockFile() != "" {
		t.Errorf("dedupe_file: off has a ledger lock at %q", cfg.LedgerLockFile())
	}
	if lock, keep, holdErr := holdLedger(context.Background(), cfg, true, false, logger); lock != nil || keep ||
		holdErr != nil {
		t.Errorf("dedupe_file: off: %v, keep %v, %v", lock, keep, holdErr)
	}
}
