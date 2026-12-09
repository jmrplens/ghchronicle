package migrate

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
)

// TestTheServiceIsToldToStopBeforeARenameIsRemoved: a start of the running
// service warns of a pending rename the way it warns of a pending change,
// saying first that -migrate -yes will not run beside it, in every store the
// rename is pending in, and nowhere else.
func TestTheServiceIsToldToStopBeforeARenameIsRemoved(t *testing.T) {
	t.Parallel()
	in, _, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	var log bytes.Buffer
	Start{
		Plan: Make(t.Context(), in), Auto: true, State: in.State, Now: in.Now, Service: true,
		DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes",
		Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}.Decide(t.Context())
	for _, store := range []string{"influxdb", "postgres", "elasticsearch", "sql", "telegraf"} {
		if got := linesOf(log.String(), "level=WARN", `msg="repository renamed: rows of the old name are doubled"`,
			"sink="+store+" ", `first="stop this service: -migrate -yes refuses to run beside it"`); len(got) != 1 {
			t.Errorf("%s: the service is not told to stop first:\n%s", store, log.String())
		}
	}
	if got := linesOf(log.String(), "sink=graphite", "repository renamed", "first="); len(got) != 0 {
		t.Errorf("a rename nothing removes tells the service to stop: %q", got)
	}
}

// TestARenameAStoreCouldNotCheckIsAskedAgainAtTheNextStart: a store that fails
// the question a start asks about renames is warned of, with why, and nothing
// is recorded of it, so the next start asks again.
func TestARenameAStoreCouldNotCheckIsAskedAgainAtTheNextStart(t *testing.T) {
	t.Parallel()
	in, stores, _ := renameInput(t, nil)
	in.TrustRecord, in.Resolve = true, nil
	in.Inspectors[0] = renamedFails{fakeStore: stores["influxdb"], err: errors.New("query timed out")}
	var log bytes.Buffer
	Start{
		Plan: Make(t.Context(), in), Auto: true, State: in.State, Now: in.Now,
		DryRun: "ghchronicle -migrate", Apply: "ghchronicle -migrate -yes",
		Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}.Decide(t.Context())
	if got := linesOf(log.String(), "level=WARN", `msg="rename check failed: the store did not answer"`,
		"sink=influxdb ", "from="+oldName, `err="query timed out"`, `next="asked again at the next start"`); len(got) != 1 {
		t.Errorf("the store that did not answer is not warned of once:\n%s", log.String())
	}
	rec := in.State.Stores["influxdb"]
	if _, noted := rec.Noted[renameKeyOf()]; noted || len(rec.Renames) != 0 {
		t.Errorf("a rename nothing checked is recorded: %+v", rec)
	}
}
