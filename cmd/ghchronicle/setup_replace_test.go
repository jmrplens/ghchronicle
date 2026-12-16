package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// What -setup does to what an earlier run, or a person, left where it writes.

// asHost makes this run one on a machine of goos for the length of a test.
func asHost(t *testing.T, h host) {
	t.Helper()
	previous := anotherHost
	anotherHost = &h
	t.Cleanup(func() { anotherHost = previous })
}

// TestAnAgentIsClosedEvenWhenItReplacesOne. A mode is only asked for when a
// file is created, so writing over the 0644 agent an earlier release left kept
// 0644, whatever this one asked for.
func TestAnAgentIsClosedEvenWhenItReplacesOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps no such mode")
	}
	asHost(t, host{goos: "darwin", home: t.TempDir()})
	dir := t.TempDir()
	agent := filepath.Join(dir, "io.jmrp.ghchronicle.plist")
	if err := os.WriteFile(agent, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(agent, serviceMode); err != nil { //nolint:gosec // the mode -setup writes a service file with, which this test reproduces
		t.Fatal(err)
	}
	var said strings.Builder
	if err := writeServiceAt(newAsker(strings.NewReader("y\n"), &said), filepath.Join(dir, "config.yaml"), agent); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(agent)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != agentMode {
		t.Errorf("the agent is %v after replacing one, want %v", info.Mode().Perm(), os.FileMode(agentMode))
	}
	if written, _ := os.ReadFile(agent); !bytes.Contains(written, []byte("<string>-env-file</string>")) {
		t.Errorf("the agent was not replaced:\n%s", written)
	}
}

// TestATaskIsWrittenInTheEncodingItDeclares, by the path -setup takes.
func TestATaskIsWrittenInTheEncodingItDeclares(t *testing.T) {
	asHost(t, host{goos: "windows", appdata: t.TempDir(), account: `PC\x`})
	task := filepath.Join(t.TempDir(), "ghchronicle-task.xml")
	var said strings.Builder
	if err := writeServiceAt(newAsker(strings.NewReader(""), &said), filepath.Join(t.TempDir(), "config.yaml"), task); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(task)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte{0xff, 0xfe, '<', 0}) {
		t.Errorf("the task begins % x, want UTF-16LE behind a byte order mark", raw[:min(len(raw), 6)])
	}
	if !strings.Contains(said.String(), "schtasks /run /tn ghchronicle") {
		t.Errorf("it does not say how to start the task without logging on again:\n%s", said.String())
	}
}

// TestAConfigurationWrittenOverKeepsItsMode. It holds no credential, and the
// systemd page installs it world readable for a service running as an account
// of its own, which a chmod 0600 would leave unable to read it.
func TestAConfigurationWrittenOverKeepsItsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps no such mode")
	}
	onItsOwnMachine(t)
	path := defaultConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), configDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, serviceMode); err != nil { //nolint:gosec // the mode -setup writes a service file with, which this test reproduces
		t.Fatal(err)
	}
	setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("n")+"y\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("the configuration is %v after -setup wrote over it, want the 0644 it had", info.Mode().Perm())
	}
	if written, _ := os.ReadFile(path); strings.Contains(string(written), "old: true") {
		t.Errorf("the configuration was not written over:\n%s", written)
	}
	// A new one is the account's alone.
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("n")+"y\n")
	if info, err = os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("a new configuration is %v (%v), want 0600", info.Mode().Perm(), err)
	}
}

// TestAnElasticsearchPrefixIsNotChangedWithoutAWord. -setup from 2.4.0 to
// 2.8.0 wrote `ghchronicle-`, and running it again moved the writes to new
// indices while the history stayed in the old ones, which the write ledger
// never sends again.
func TestAnElasticsearchPrefixIsNotChangedWithoutAWord(t *testing.T) {
	for _, tc := range []struct {
		name, answer, want string
	}{
		{"kept by default", "\n", "prefix: ghchronicle-\n"},
		{"moved when asked", "n\n", "prefix: ghchronicle\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onItsOwnMachine(t)
			path := defaultConfigPath()
			if err := os.MkdirAll(filepath.Dir(path), configDirMode); err != nil {
				t.Fatal(err)
			}
			old := "sinks:\n  elasticsearch:\n    url: http://127.0.0.1:1\n    prefix: ghchronicle-\n"
			if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			// token, account, elasticsearch, its address, no key, no
			// dashboard, the service, replace it, and the prefix.
			said := setupWith(t, "ghp_atoken\n\n3\nhttp://127.0.0.1:1\n\nn\n"+serviceAnswer("n")+"y\n"+tc.answer)
			if !strings.Contains(said, "ghchronicle--<measurement>") {
				t.Errorf("it does not say where the rows are:\n%s", said)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(written), tc.want) {
				t.Errorf("the configuration does not carry %q:\n%s", tc.want, written)
			}
		})
	}
}

// TestThePrefixTheDashboardReadsIsNotAskedAbout, nor a configuration that
// wrote nowhere else.
func TestThePrefixTheDashboardReadsIsNotAskedAbout(t *testing.T) {
	for _, old := range []string{
		"sinks:\n  elasticsearch:\n    url: http://127.0.0.1:1\n    prefix: GHChronicle\n",
		"sinks:\n  elasticsearch:\n    url: http://127.0.0.1:1\n",
		"sinks:\n  stdout: true\n",
	} {
		onItsOwnMachine(t)
		path := defaultConfigPath()
		if err := os.MkdirAll(filepath.Dir(path), configDirMode); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		said := setupWith(t, "ghp_atoken\n\n3\nhttp://127.0.0.1:1\n\nn\n"+serviceAnswer("n")+"y\n")
		if strings.Contains(said, "Keep writing where it does?") {
			t.Errorf("asked about the prefix of\n%s\n%s", old, said)
		}
	}
}
