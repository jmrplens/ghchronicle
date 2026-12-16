package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notes runs the command against the repository and returns its status and
// both streams.
func notes(t *testing.T, r repo, args ...string) (status int, stdout, stderr string) {
	t.Helper()
	var out, errOut strings.Builder
	all := append([]string{
		"release_notes",
		"-changelog", r.p.changelog, "-summaries", r.p.summaries, "-goreleaser", r.p.goreleaser,
	}, args...)
	status = run(all, &out, &errOut)
	return status, out.String(), errOut.String()
}

func TestTheBodyIsWrittenToStdoutOrAFile(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	status, stdout, stderr := notes(t, r, "-version", "v2.1.0")
	if status != 0 || stdout != "- **Old.** Wrapped there.\n" || stderr != "" {
		t.Errorf("to stdout = %d, %q, %q, want the joined section, a leading v taken off", status, stdout, stderr)
	}

	r.summary("2.12.0", summaryText)
	out := filepath.Join(t.TempDir(), "notes.md")
	status, stdout, stderr = notes(t, r, "-version", "2.12.0", "-out", out)
	if status != 0 || stderr != "" || !strings.Contains(stdout, "from the 2.12.0 section") ||
		!strings.Contains(stdout, "its summary above it") {
		t.Errorf("to a file = %d, %q, %q, want a line saying what was written", status, stdout, stderr)
	}
	body, err := os.ReadFile(out)
	if err != nil || !strings.HasPrefix(string(body), "## What's new\n") {
		t.Errorf("file = %q, %v, want the body", body, err)
	}

	if status, stdout, _ = notes(t, r, "-version", "2.1.0", "-out", out); status != 0 || !strings.Contains(stdout, "no summary") {
		t.Errorf("without a summary = %d, %q, want it said", status, stdout)
	}
	if status, _, stderr = notes(t, r, "-version", "2.1.0", "-out", t.TempDir()); status != 1 || stderr == "" {
		t.Errorf("to a directory = %d, %q, want the write's failure", status, stderr)
	}
}

func TestAFailureIsSaidOnStderr(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	status, stdout, stderr := notes(t, r, "-version", "2.12.0")
	if status != 1 || stdout != "" || !strings.Contains(stderr, "2.12.0.md is missing") {
		t.Errorf("a summary owed = %d, %q, %q, want status 1 and the reason", status, stdout, stderr)
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	if status, _, stderr := notes(t, r, "-check"); status != 1 || !strings.Contains(stderr, "2.12.0.md is missing") {
		t.Errorf("check with a summary owed = %d, %q, want the summary named", status, stderr)
	}
	r.summary("2.12.0", summaryText)
	if status, stdout, stderr := notes(t, r, "-check"); status != 0 || stderr != "" ||
		!strings.Contains(stdout, "with a summary builds: 2.12.0") {
		t.Errorf("check = %d, %q, %q, want a pass naming what it built", status, stdout, stderr)
	}
}

func TestTheFlagsAreHeldToOneTask(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(oldSection))
	for _, c := range []struct {
		args   []string
		status int
	}{
		{nil, 2},
		{[]string{"-check", "-version", "2.1.0"}, 2},
		{[]string{"-unknown"}, 2},
		{[]string{"-h"}, 0},
	} {
		if status, _, _ := notes(t, r, c.args...); status != c.status {
			t.Errorf("%q = %d, want %d", c.args, status, c.status)
		}
	}
}

// refusing is a stdout that takes nothing, as a full disk or a closed pipe.
type refusing struct{}

func (refusing) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestABodyStdoutRefusesIsAFailure(t *testing.T) {
	t.Parallel()
	r := newRepo(t, changelogOf(newSection, oldSection))
	var errOut strings.Builder
	status := run([]string{
		"release_notes", "-changelog", r.p.changelog, "-summaries", r.p.summaries,
		"-goreleaser", r.p.goreleaser, "-version", "2.1.0",
	}, refusing{}, &errOut)
	if status != 1 || !strings.Contains(errOut.String(), "no space left") {
		t.Errorf("status = %d, stderr %q, want 1 and the write's failure", status, errOut.String())
	}
}
