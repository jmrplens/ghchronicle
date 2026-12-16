package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// The guided setup from the command line to a collector that starts: the
// flags as they are parsed, where the files land, and whether what they hold
// reads back.

// onItsOwnMachine makes this run one on a machine nobody uses, with an account
// that is not root, and returns its home. Without it a test that answers yes
// to the service, or takes the default path, writes to whoever runs the tests.
func onItsOwnMachine(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData"))
	// What whoever runs the tests has exported is offered as an answer, and
	// would load a configuration whose credentials were never read.
	for _, name := range []string{"GITHUB_TOKEN", "INFLUX_TOKEN", "GRAFANA_TOKEN", "DATABASE_URL"} {
		t.Setenv(name, "")
	}
	previous := anotherHost
	anotherHost = &host{goos: runtime.GOOS, home: home, appdata: filepath.Join(home, "AppData")}
	t.Cleanup(func() { anotherHost = previous })
	t.Chdir(t.TempDir())
	return home
}

// setupWith runs -setup from a command line, with a scripted set of answers.
func setupWith(t *testing.T, answers string, args ...string) string {
	t.Helper()
	o, err := parseFlags(append([]string{"ghchronicle", "-setup"}, args...), os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	ask := newAsker(strings.NewReader(answers), &said)
	base := githubStub(t, "octocat", http.StatusOK)
	if err = setupAs(t.Context(), ask, o, base, time.Now()); err != nil {
		t.Fatalf("%v\n%s", err, said.String())
	}
	return said.String()
}

// serviceAnswer is the answer to the service question, on a system that is
// asked it.
func serviceAnswer(answer string) string {
	if serviceKind() == "" {
		return ""
	}
	return answer + "\n"
}

// emptyDir fails when anything was written where the command was run.
func emptyDir(t *testing.T) {
	t.Helper()
	left, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("%s was written in the directory the command was run from", e.Name())
	}
}

// TestAPlainSetupWritesWhereTheServiceWillLook. -config has a default of its
// own, config.yaml, so a -setup without it never had an empty path, wrote in
// the directory it was run from, and named that file in the unit, which
// systemd runs from another directory and whose EnvironmentFile it ignores
// when it is relative.
func TestAPlainSetupWritesWhereTheServiceWillLook(t *testing.T) {
	onItsOwnMachine(t)
	said := setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("y"))

	path := defaultConfigPath()
	if !filepath.IsAbs(path) {
		t.Fatalf("defaultConfigPath() = %q, want an absolute one", path)
	}
	emptyDir(t)
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Errorf("loading %s: %v, want only the token missing from this shell", path, err)
	}
	env := filepath.Join(filepath.Dir(path), "ghchronicle.env")
	if written, err := os.ReadFile(env); err != nil || !strings.Contains(string(written), "ghp_atoken") {
		t.Errorf("%s does not hold the token: %v", env, err)
	}
	if !strings.Contains(said, path) {
		t.Errorf("it does not say it wrote %s:\n%s", path, said)
	}
	if serviceKind() == "" {
		return
	}
	unit, err := readServiceFile(servicePath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unit, path) {
		t.Errorf("the service does not name %s:\n%s", path, unit)
	}
	if runtime.GOOS == "linux" && !strings.Contains(unit, "\nEnvironmentFile="+env+"\n") {
		t.Errorf("the unit does not read %s:\n%s", env, unit)
	}
}

// TestASetupNamesARelativeConfigWhole, since a service starts in a directory
// of its own.
func TestASetupNamesARelativeConfigWhole(t *testing.T) {
	onItsOwnMachine(t)
	said := setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("y"), "-config", "mine.yaml")

	path, err := filepath.Abs("mine.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Errorf("the file was not written where -config said: %v", err)
	}
	// A unit that names the directory as one it may write to is refused by
	// systemd when the directory is not there. Asked here, where it is not the
	// directory of the configuration.
	if info, statErr := os.Stat(filepath.Dir(defaultStatePath())); statErr != nil || !info.IsDir() {
		t.Errorf("the state directory was not made: %v", statErr)
	}
	if !strings.Contains(said, "-config "+config.QuotePath(path)+" ") {
		t.Errorf("the command it says to try does not name %s:\n%s", path, said)
	}
	if serviceKind() == "" {
		return
	}
	unit, err := readServiceFile(servicePath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unit, path) {
		t.Errorf("the service does not name %s:\n%s", path, unit)
	}
}

// TestTheCredentialsAreKeptWithoutAService. The configuration names them and
// holds none, so throwing away what was typed left a file that loads nowhere.
func TestTheCredentialsAreKeptWithoutAService(t *testing.T) {
	onItsOwnMachine(t)
	setupWith(t, "ghp_atoken\n\n2\npostgres://u:p@db:5432/metrics\nn\n"+serviceAnswer("n"))
	if _, err := os.Stat(servicePath()); err == nil {
		t.Fatal("a service was written after a no")
	}
	if kept := readBesideConfig(t); !strings.Contains(kept, "GITHUB_TOKEN=ghp_atoken\n") ||
		!strings.Contains(kept, "DATABASE_URL=postgres://u:p@db:5432/metrics\n") {
		t.Errorf("the credentials file does not hold what was typed:\n%s", kept)
	}
}

// TestTheCredentialsAreKeptBesideAServiceLeftAlone, which is the other no.
func TestTheCredentialsAreKeptBesideAServiceLeftAlone(t *testing.T) {
	onItsOwnMachine(t)
	if serviceKind() == "" {
		t.Skip("no service is written on this system")
	}
	if err := os.MkdirAll(filepath.Dir(servicePath()), configDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(servicePath(), []byte("mine\n"), serviceMode); err != nil { //nolint:gosec // the mode -setup writes a service file with, which this test reproduces
		t.Fatal(err)
	}
	setupWith(t, "ghp_atoken\n\n5\ny\nn\n")
	if kept := readBesideConfig(t); !strings.Contains(kept, "GITHUB_TOKEN=ghp_atoken\n") {
		t.Errorf("the credentials file does not hold the token:\n%s", kept)
	}
}

// TestACredentialsFileIsNotReplacedWithoutBeingAsked. It is written on every
// setup now, and one written by hand may hold what no question asks for.
func TestACredentialsFileIsNotReplacedWithoutBeingAsked(t *testing.T) {
	onItsOwnMachine(t)
	env := credentialsPath(defaultConfigPath())
	if err := os.MkdirAll(filepath.Dir(env), configDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte("MINE=keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(env, serviceMode); err != nil { //nolint:gosec // the mode -setup writes a service file with, which this test reproduces
		t.Fatal(err)
	}
	var said strings.Builder
	ask := newAsker(strings.NewReader("ghp_atoken\n\n5\n"+serviceAnswer("n")+"\n"), &said)
	o, err := parseFlags([]string{"ghchronicle", "-setup"}, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	err = setupAs(t.Context(), ask, o, githubStub(t, "octocat", http.StatusOK), time.Now())
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("err = %v, want it to say nothing was written", err)
	}
	if kept, _ := os.ReadFile(env); string(kept) != "MINE=keep\n" {
		t.Errorf("the credentials file was replaced anyway:\n%s", kept)
	}
	if _, statErr := os.Stat(defaultConfigPath()); statErr == nil {
		t.Error("a configuration was written beside a credentials file it was told to keep")
	}

	setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("n")+"y\n")
	info, err := os.Stat(env)
	if err != nil {
		t.Fatal(err)
	}
	// What was there was readable by everyone, and the setup says it is not.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the credentials file is %v, want 0600", info.Mode().Perm())
	}
}

// readBesideConfig is the credentials file beside the default configuration.
func readBesideConfig(t *testing.T) string {
	t.Helper()
	written, err := os.ReadFile(filepath.Join(filepath.Dir(defaultConfigPath()), "ghchronicle.env"))
	if err != nil {
		t.Fatal(err)
	}
	return string(written)
}

// TestTheCommandItSaysToTryLoadsTheCredentials, by running it through a
// shell. The line was the binary alone, which answered that GITHUB_TOKEN was
// unset: only systemd ever read the file beside the configuration. It now
// hands the binary that file, and what the binary reads from it is what was
// typed.
func TestTheCommandItSaysToTryLoadsTheCredentials(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("the command is for a POSIX shell, which this is not")
	}
	onItsOwnMachine(t)
	const dsn = `postgres://u:a&b;$c d"e'f@db:5432/metrics?x=1&y=2`
	// A space in the path, which the command carries quoted.
	said := setupWith(t, "ghp_atoken\n\n2\n"+dsn+"\nn\n"+serviceAnswer("n"),
		"-config", filepath.Join("my setup", "config.yaml"))

	line := ""
	for l := range strings.Lines(said) {
		if strings.Contains(l, " -once") {
			line = strings.TrimSpace(l)
		}
	}
	// A script in the binary's place, which prints what it was started with.
	stub := filepath.Join(t.TempDir(), "stub")
	if err = os.WriteFile(stub, []byte("printf '%s\\n' \"$@\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, exeName()+" -config ") {
		t.Fatalf("no command to try in:\n%s", said)
	}
	line = strings.Replace(line, exeName()+" ", "sh "+stub+" ", 1)
	cmd := exec.CommandContext(t.Context(), sh, "-c", line)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%q: %v\n%s", line, err, got)
	}
	path, _ := filepath.Abs(filepath.Join("my setup", "config.yaml"))
	env := credentialsPath(path)
	want := strings.Join([]string{"-config", path, "-env-file", env, "-once", ""}, "\n")
	if string(got) != want {
		t.Fatalf("%q ran with\n%s\nwant\n%s", line, got, want)
	}
	read := map[string]string{}
	if _, err = config.LoadEnvFile(env, func(string) (string, bool) { return "", false },
		func(name, value string) error { read[name] = value; return nil }); err != nil {
		t.Fatal(err)
	}
	if read["GITHUB_TOKEN"] != "ghp_atoken" || read["DATABASE_URL"] != dsn {
		t.Errorf("the binary reads %q from %s, want what was typed", read, env)
	}
}

// credentialValues are values a person can type for a credential, each one
// with a character that some reader of the file takes as more than itself.
var credentialValues = []string{
	"ghp_plain0123",
	"postgres://u:p@db:5432/metrics?sslmode=disable",
	"postgres://u:p@db/m?a=1&b=2",
	"with;semicolon", "with $dollar ${BRACES} $(echo no)", "with`backquote`",
	`with"double`, `ends with "`, `with'single`, `back\slash`, `ends with \`, `\"`,
	"two  spaces", "#hash", "a #hash", "~/tilde", "a:~/tilde", "star*?[x]", "!bang", "(paren)<>|",
	"percent%h%%", "eñe", "=equals=", "=ls", "a:=ls", "ends==", "'quoted'", `"quoted"`,
}

// TestEveryCredentialReadsBackFromAShell, sourced by hand, which the file
// is still written to take: somebody running a command of their own with the
// credentials loaded does it this way.
func TestEveryCredentialReadsBackFromAShell(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a POSIX shell reads this file on Linux and macOS")
	}
	for _, name := range []string{"sh", "bash", "dash", "zsh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		for _, value := range credentialValues {
			env := writeCredentialFile(t, value)
			cmd := exec.CommandContext(t.Context(), shell, "-c",
				"set -a; . "+config.QuotePathFor("linux", env)+"; set +a"+`; printf '%s|' "$GITHUB_TOKEN" "$DATABASE_URL"; printenv DATABASE_URL`)
			got, runErr := cmd.CombinedOutput()
			want := "t|" + value + "|" + value + "\n"
			if runErr != nil || string(got) != want {
				t.Errorf("%s read %q as %q (%v), want %q", name, value, got, runErr, want)
			}
		}
	}
}

// TestWhatOnlyZshExpandsIsQuoted, held apart from running one because zsh is
// the shell of macOS and on few other machines. It reads an equals sign at the
// start of a value, or after a colon, as the path of the command it names. A
// token that only ends in them, as InfluxDB's does, stays as it was typed.
func TestWhatOnlyZshExpandsIsQuoted(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"=ls": `X="=ls"`, "a:=ls": `X="a:=ls"`, "dG9rZW4==": "X=dG9rZW4==", "a=b": "X=a=b",
	} {
		if got := envLine("X", value); got != want+"\n" {
			t.Errorf("envLine(%q) = %q, want %q", value, got, want)
		}
	}
}

// TestALeftoverTemporaryFileOpensNothing. A mode is asked for when a file is
// created, so a .tmp already there, readable by everyone, would carry its own
// over to the credentials.
func TestALeftoverTemporaryFileOpensNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps no such mode")
	}
	onItsOwnMachine(t)
	env := credentialsPath(defaultConfigPath())
	if err := os.MkdirAll(filepath.Dir(env), configDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env+".tmp", []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(env+".tmp", serviceMode); err != nil { //nolint:gosec // the mode -setup writes a service file with, which this test reproduces
		t.Fatal(err)
	}
	setupWith(t, "ghp_atoken\n\n5\n"+serviceAnswer("n"))
	info, err := os.Stat(env)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the credentials file is %v, want 0600", info.Mode().Perm())
	}
}

// TestEveryCredentialReadsBackFromTheBinary, which reads the file itself
// wherever no systemd does: the launchd agent, the Windows task and the
// command -setup prints all hand it -env-file. It has to read each value as
// systemd reads it, or the one file means two things.
func TestEveryCredentialReadsBackFromTheBinary(t *testing.T) {
	t.Parallel()
	for _, value := range credentialValues {
		env := writeCredentialFile(t, value)
		read := map[string]string{}
		if _, err := config.LoadEnvFile(env, func(string) (string, bool) { return "", false },
			func(name, value string) error { read[name] = value; return nil }); err != nil {
			t.Errorf("%q: %v", value, err)
			continue
		}
		if read["GITHUB_TOKEN"] != "t" || read["DATABASE_URL"] != value {
			t.Errorf("read %q as %q", value, read["DATABASE_URL"])
		}
		raw, _ := strings.CutPrefix(strings.TrimSuffix(envLine("X", value), "\n"), "X=")
		if systemd := systemdReads(raw); systemd != read["DATABASE_URL"] {
			t.Errorf("%s: systemd reads %q and the binary %q", raw, systemd, read["DATABASE_URL"])
		}
	}
}

// writeCredentialFile writes the environment file with value in it, and
// returns where.
func writeCredentialFile(t *testing.T, value string) string {
	t.Helper()
	env, _ := setupEnvironment(setupAnswers{Token: "t", Sink: "postgres", SinkURL: value})
	path := filepath.Join(t.TempDir(), "ghchronicle.env")
	if err := os.WriteFile(path, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestEveryCredentialReadsBackFromSystemd, by the rules systemd.exec(5) gives
// for an EnvironmentFile. What sh reads is not enough: a single quote closed,
// escaped and opened again is one character in a shell and not in a unit.
func TestEveryCredentialReadsBackFromSystemd(t *testing.T) {
	t.Parallel()
	for _, value := range credentialValues {
		raw, ok := strings.CutPrefix(envLine("X", value), "X=")
		if !ok || !strings.HasSuffix(raw, "\n") {
			t.Fatalf("envLine wrote %q, want one assignment on one line", raw)
		}
		if got := systemdReads(strings.TrimSuffix(raw, "\n")); got != value {
			t.Errorf("systemd reads %s as %q, want %q", strings.TrimSpace(raw), got, value)
		}
	}
}

// systemdReads is a value of an EnvironmentFile as systemd.exec(5) documents
// its reading. Single quotes are left out on purpose: the one form this
// writes is the double quoted one, and a second would need a test of its own.
func systemdReads(raw string) string {
	var b strings.Builder
	quoted := strings.HasPrefix(raw, `"`)
	if quoted {
		raw = strings.TrimSuffix(raw[1:], `"`)
	} else if strings.HasPrefix(raw, "'") {
		return "not read: single quotes"
	}
	runes := []rune(raw)
	for i := 0; i < len(runes); i++ {
		if runes[i] == '\\' && i+1 < len(runes) {
			i++
			if quoted && !slices.Contains([]rune{'"', '\\', '`', '$'}, runes[i]) {
				b.WriteRune('\\')
			}
		}
		b.WriteRune(runes[i])
	}
	return b.String()
}
