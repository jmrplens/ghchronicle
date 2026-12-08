//go:build dockere2e && race

// harness_race_test.go is the race-detector half of the harness build seam. The
// go tool sets the `race` build tag when -race is used, so this file is what is
// compiled by `go test -race -tags dockere2e ./test/e2e/docker/` and
// harness_norace_test.go is what is compiled otherwise.
package docker

import "time"

// collectorBuildArgs returns the `go build` arguments for the collector under
// test, linked with ldflags (see buildArgs), with the detector on.
//
// This seam exists because `go test -race` instruments the test binary and
// nothing else. The collector is a separate process built by this suite, so
// without passing the flag on, a race run would watch the harness's own
// goroutines and say nothing about the collector's, which are the ones this
// suite exists to reach: the sinks writing to real stores, and the exporter
// serving a real Prometheus while a sweep writes, can only be driven as a
// process.
func collectorBuildArgs(out string, ldflags ...string) []string {
	return buildArgs([]string{"build", "-race", "-o", out}, ldflags)
}

// collectorBuildTimeout bounds that build. A race build shares no object cache
// with an ordinary one, so it is a cold build of the whole dependency tree even
// on a machine that has just compiled these tests.
const collectorBuildTimeout = 15 * time.Minute

// raceEnviron is the extra environment an instrumented collector is started
// with.
//
// Without halt_on_error the race runtime prints its report to stderr and lets
// the process continue, and only a clean exit turns into the detector's
// status. The exporter's collector never exits cleanly here: its cleanup ends
// it by canceling its context and discards what Wait returns. A one-shot sweep
// would go on writing to the stores past the race, and what the assertions
// then read back would come from a run the detector had already condemned.
// Halting ends the collector at the first report, so the run stops where the
// race happened with the report as the last thing it printed, and
// racereport.Check fails the test with it.
func raceEnviron() []string {
	return []string{"GORACE=halt_on_error=1"}
}
