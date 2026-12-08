package main

import (
	"fmt"
	"log/slog"
	"os"
	"time"
)

// clockFrom names the environment variable whose RFC 3339 instant every sweep
// of this process dates itself by, and is set only by a link:
// -ldflags "-X main.clockFrom=GHC_E2E_NOW". The containerised suite loads the
// stores it compares from three processes started apart, and a value computed
// from the clock (days_since_rotation, seconds_open, a row stamped now)
// disagreed between them whenever a fixture's time of day fell between two
// starts: 2.9.0's release stopped once on it. Empty in every release build, so
// there no environment can freeze anything (TestNoReleaseBuildFreezesTheClock).
// A build that has it never runs a second pass in service mode: nothing comes
// due, backs off or ages a day under a clock that does not move.
//
// Uninitialized for the reason version is: -X reaches nothing else. And -X
// naming a variable that does not exist links without a word, so the suite
// asks the binary's -version whether it took (sqlStoresBuild).
var clockFrom string

// frozen is the instant clockFrom's variable named when the process started,
// settled once so that no run reads the environment twice, or the reason it
// could not be read. Zero, with no error, in every build without clockFrom.
var frozen struct {
	at  time.Time
	err error
}

func init() {
	frozen.at, frozen.err = resolveClock(clockFrom, os.Getenv)
}

// resolveClock is the instant a build linked with clockFrom = name dates its
// sweeps by. A variable that is unset or that does not hold an instant is an
// error rather than the wall clock, because a typo would otherwise run the
// suite on three clocks again and pass until the next fixture's time of day.
func resolveClock(name string, getenv func(string) string) (time.Time, error) {
	if name == "" {
		return time.Time{}, nil
	}
	value := getenv(name)
	if value == "" {
		return time.Time{}, fmt.Errorf("this build was linked with -X main.clockFrom=%s, so it dates every sweep "+
			"at the instant %s holds, and %s is not set", name, name, name)
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("this build was linked with -X main.clockFrom=%s, and %s=%q is not "+
			"an RFC 3339 instant: %w", name, name, value, err)
	}
	return at.UTC().Truncate(time.Second), nil
}

// sweepClock is the clock a runner dates its sweeps by: nil, the wall clock,
// in every build but one linked with clockFrom.
func sweepClock() func() time.Time {
	if frozen.at.IsZero() {
		return nil
	}
	at := frozen.at
	return func() time.Time { return at }
}

// now is the instant for what the command compares with a runner's own:
// a backfill's bound and the checkpoints its sweeps are dated against. Read
// from the wall clock beside a frozen runner, a refill's checkpoint opened
// after the instant would report a negative time running.
func now() time.Time {
	if !frozen.at.IsZero() {
		return frozen.at
	}
	return time.Now()
}

// warnFrozen says so first thing in the log of a frozen build, for whoever
// finds one running where it should not be.
func warnFrozen(logger *slog.Logger) {
	if frozen.at.IsZero() {
		return
	}
	logger.Warn("this build dates every sweep at one instant, which only the test suites link",
		"variable", clockFrom, "at", frozen.at.Format(time.RFC3339))
}

// clockLine is what -version adds for a frozen build, so that the suite can
// ask the binary whether the link took and a reader of a bug report can see a
// build that should never have left a test.
func clockLine() string {
	if frozen.at.IsZero() {
		return ""
	}
	return fmt.Sprintf("; clock from %s at %s", clockFrom, frozen.at.Format(time.RFC3339))
}
