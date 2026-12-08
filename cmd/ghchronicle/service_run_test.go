package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

// What each service -setup writes hands the binary, run for real.
//
// Every earlier test of these files read them for strings, and passed while
// the launchd agent and the Windows task started a binary with no token: the
// agent named the credentials file in a variable nothing read, and the task
// did not name it at all. So this one reads each file the way its system does,
// takes the command line and the environment it gives, starts this test binary
// in the collector's place with those and nothing else, and asks whether the
// token reached GitHub.

// runAsBinary, set in a child's environment, makes this test binary the
// collector: TestMain runs main with the child's own arguments instead of the
// tests. It is the one thing in that environment the service did not put
// there.
const runAsBinary = "GHC_TEST_RUN_AS_BINARY"

func TestMain(m *testing.M) {
	if os.Getenv(runAsBinary) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// serviceToken is the token the credentials file holds and GitHub has to see.
const serviceToken = "ghp_servicetoken0123"

// TestEachServiceHandsTheBinaryItsToken, for the three systems on whichever
// one this runs: a file for another system is still a command line and an
// environment, and this binary runs with them anywhere.
func TestEachServiceHandsTheBinaryItsToken(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			s := newServiceRig(t)
			body, _ := host{goos: goos, root: true, account: `HOST\someone`}.serviceFile(
				s.binary, s.config, s.env, filepath.Join(s.dir, "service"),
			)
			argv, env := s.readService(t, goos, body)

			out, seen := s.run(t, argv, env)
			if len(seen) == 0 {
				t.Fatalf("the binary started from the %s service asked GitHub nothing:\n%s", goos, out)
			}
			for _, auth := range seen {
				if auth != "Bearer "+serviceToken {
					t.Errorf("GitHub was asked with %q, want the token in the credentials file\n%s", auth, out)
				}
			}
		})
	}
}

// TestWithoutTheCredentialsFileTheTokenIsMissing is the control: the same
// binary and configuration with nothing handing it the file is the failure
// the agent and the task of 2.8.x met, so the test above cannot pass on
// something else.
func TestWithoutTheCredentialsFileTheTokenIsMissing(t *testing.T) {
	t.Parallel()
	s := newServiceRig(t)
	out, seen := s.run(t, []string{s.binary, "-config", s.config}, nil)
	if len(seen) != 0 || !strings.Contains(out, "GITHUB_TOKEN is unset") {
		t.Errorf("with no credentials file: GitHub saw %v, and the binary said:\n%s", seen, out)
	}
}

// TestAVariableAlreadySetIsNotReplaced. What the service manager or the shell
// gave the process is the deliberate answer; the file fills what is missing.
func TestAVariableAlreadySetIsNotReplaced(t *testing.T) {
	t.Parallel()
	s := newServiceRig(t)
	_, seen := s.run(t, []string{s.binary, "-config", s.config, "-env-file", s.env},
		[]string{"GITHUB_TOKEN=ghp_fromtheshell"})
	if len(seen) == 0 || seen[0] != "Bearer ghp_fromtheshell" {
		t.Errorf("GitHub saw %v, want the token the environment already held", seen)
	}
}

// TestTheVariableTheOldAgentSetIsRead: every agent -setup wrote up to 2.8.x
// names the file in GHCHRONICLE_ENV_FILE and nothing else, and starts once the
// binary is replaced.
func TestTheVariableTheOldAgentSetIsRead(t *testing.T) {
	t.Parallel()
	s := newServiceRig(t)
	_, seen := s.run(t, []string{s.binary, "-config", s.config}, []string{"GHCHRONICLE_ENV_FILE=" + s.env})
	if len(seen) == 0 || seen[0] != "Bearer "+serviceToken {
		t.Errorf("GitHub saw %v, want the token in the file the variable names", seen)
	}
}

// serviceFiles names the directory TestWriteTheServiceFilesForTheSystem writes
// into, which the cross-platform CI job gives after -args so that a later step
// can hand each file to the tool of the system it is for: plutil on macOS, and
// schtasks on Windows, which registers it and deletes it again.
var serviceFiles = flag.String("service-files", "",
	"write the service files -setup writes into this directory, for the system's own tools to read")

// TestWriteTheServiceFilesForTheSystem writes the agent, the task and the unit
// by the path -setup takes, for a CI step to read; with nowhere named, it has
// nothing to do. The configuration sits in a directory whose name needs every
// escape, so the system's own reader meets them too.
func TestWriteTheServiceFilesForTheSystem(t *testing.T) {
	dir := *serviceFiles
	if dir == "" {
		t.Skip("-service-files names no directory to write them to")
	}
	configPath := filepath.Join(dir, "R&D 100%done", configName)
	if err := os.MkdirAll(filepath.Dir(configPath), 0o750); err != nil {
		t.Fatal(err)
	}
	account := thisHost().account
	for goos, name := range map[string]string{
		"linux":   "ghchronicle.service",
		"darwin":  "io.jmrp.ghchronicle.plist",
		"windows": "ghchronicle-task.xml",
	} {
		previous := anotherHost
		anotherHost = &host{goos: goos, account: account}
		var said strings.Builder
		err := writeServiceAt(newAsker(strings.NewReader(""), &said), configPath, filepath.Join(dir, name))
		anotherHost = previous
		if err != nil {
			t.Fatalf("%s: %v\n%s", goos, err, said.String())
		}
	}
}

// serviceRig is a binary, a configuration, a credentials file and a GitHub
// that writes down what it was asked with, in a directory whose name holds
// what each of the three files has to escape: a space, and a %d that systemd
// reads as its credentials directory, for the unit, and an & for both XML
// files.
type serviceRig struct {
	dir, binary, config, env string

	mu   sync.Mutex
	auth []string
	url  string
}

func newServiceRig(t *testing.T) *serviceRig {
	t.Helper()
	s := &serviceRig{dir: filepath.Join(t.TempDir(), "R&D 100%done")}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL

	s.binary = filepath.Join(s.dir, "ghc bin")
	if runtime.GOOS == "windows" {
		s.binary += ".exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	linkOrCopy(t, self, s.binary)

	s.config = filepath.Join(s.dir, configName)
	cfg := "github:\n  token: ${GITHUB_TOKEN}\n  base_url: " + s.url + "\n  timeout: 10s\n" +
		"targets:\n  user: octocat\nsinks:\n  stdout: true\n" +
		"state_file: " + yamlScalar(filepath.Join(s.dir, "state.json")) + "\n"
	if err = os.WriteFile(s.config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// What -setup writes, by the function that writes it.
	s.env = credentialsPath(s.config)
	env, _ := setupEnvironment(setupAnswers{Token: serviceToken, Sink: "postgres", SinkURL: "postgres://u:p@db/m?a=1&b=2"})
	if err = os.WriteFile(s.env, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// linkOrCopy puts this test binary where the service will look for the
// collector. A hard link where the two are on one volume, which they are on
// every runner, and a copy where they are not.
func linkOrCopy(t *testing.T, from, to string) {
	t.Helper()
	if os.Link(from, to) == nil {
		return
	}
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(to, data, 0o700); err != nil { //nolint:gosec // an executable, which 0600 is not
		t.Fatal(err)
	}
}

// run starts argv with env and nothing else, one sweep's first question
// being enough: -list asks GitHub for the repositories and stops.
func (s *serviceRig) run(t *testing.T, argv, env []string) (string, []string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), argv[0], append(argv[1:], "-list")...) //nolint:gosec // this test's own binary
	cmd.Env = append([]string{runAsBinary + "=1"}, env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("%v could not be started: %v", argv, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(out), append([]string(nil), s.auth...)
}

// readService is the command line and the environment the file for goos
// gives the binary, read the way that system reads it.
func (s *serviceRig) readService(t *testing.T, goos, body string) (argv, env []string) {
	t.Helper()
	switch goos {
	case "linux":
		return s.readUnit(t, body)
	case "darwin":
		return readAgent(t, body)
	default:
		return readTask(t, host{goos: goos}.encode(body))
	}
}

// readUnit takes ExecStart= and EnvironmentFile= as systemd.service(5) and
// systemd.exec(5) read them, and where systemd-analyze is installed has it
// check the unit too: a word it splits differently names a command that is
// not there, which it reports.
func (s *serviceRig) readUnit(t *testing.T, unit string) (argv, env []string) {
	t.Helper()
	// systemd's own reading first, so what it says does not hang on the
	// reading below agreeing with it.
	if analyze, lookErr := exec.LookPath("systemd-analyze"); lookErr == nil && runtime.GOOS == "linux" {
		path := filepath.Join(s.dir, "ghchronicle.service")
		if err := os.WriteFile(path, []byte(unit), 0o600); err != nil {
			t.Fatal(err)
		}
		out, verifyErr := exec.CommandContext(t.Context(), analyze, "verify", path).CombinedOutput()
		if verifyErr != nil || strings.Contains(string(out), "ghchronicle.service:") {
			t.Errorf("systemd-analyze verify: %v\n%s\n%s", verifyErr, out, unit)
		}
	}
	var execStart, envFile string
	for line := range strings.Lines(unit) {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "ExecStart="); ok {
			execStart = v
		}
		if v, ok := strings.CutPrefix(line, "EnvironmentFile="); ok {
			envFile = strings.ReplaceAll(v, "%%", "%")
		}
	}
	argv = systemdSplit(t, execStart)
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("EnvironmentFile=%s: %v", envFile, err)
	}
	for line := range strings.Lines(string(data)) {
		name, raw, _ := strings.Cut(strings.TrimSpace(line), "=")
		env = append(env, name+"="+systemdReads(raw))
	}
	return argv, env
}

// systemdSplit is a command line as systemd.syntax(7) splits it: words apart
// at whitespace, double quotes grouping, a backslash taking the next
// character inside them, and %% and $$ standing for % and $.
func systemdSplit(t *testing.T, line string) []string {
	t.Helper()
	var words []string
	var word strings.Builder
	inWord, quoted := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quoted && c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
		case c == '"':
			quoted, inWord = !quoted, true
		case !quoted && (c == ' ' || c == '\t'):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case (c == '%' || c == '$') && i+1 < len(line) && line[i+1] == c:
			i++
			word.WriteByte(c)
			inWord = true
		case c == '%' || c == '$':
			t.Fatalf("a lone %c in %q, which systemd expands", c, line)
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if quoted {
		t.Fatalf("an unclosed quote in %q", line)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// readAgent takes ProgramArguments and EnvironmentVariables from a property
// list, which is all launchd hands the program, and where plutil is installed
// has it lint the file first.
func readAgent(t *testing.T, plist string) (argv, env []string) {
	t.Helper()
	lintAgent(t, plist)
	d := xml.NewDecoder(strings.NewReader(plist))
	key := ""
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the agent is not XML: %v\n%s", err, plist)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		var e struct {
			Keys    []string `xml:"key"`
			Strings []string `xml:"string"`
		}
		switch {
		case start.Name.Local == "key":
			err = d.DecodeElement(&key, &start)
		case key == "ProgramArguments" && start.Name.Local == "array":
			err = d.DecodeElement(&e, &start)
			argv = e.Strings
		case key == "EnvironmentVariables" && start.Name.Local == "dict":
			err = d.DecodeElement(&e, &start)
			for i := range min(len(e.Keys), len(e.Strings)) {
				env = append(env, e.Keys[i]+"="+e.Strings[i])
			}
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(argv) == 0 {
		t.Fatalf("the agent names no program:\n%s", plist)
	}
	return argv, env
}

// lintAgent has plutil, where it is installed, read the agent as launchd will.
func lintAgent(t *testing.T, plist string) {
	t.Helper()
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		return
	}
	path := filepath.Join(t.TempDir(), "agent.plist")
	if err = os.WriteFile(path, []byte(plist), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, lintErr := exec.CommandContext(t.Context(), plutil, "-lint", path).CombinedOutput(); lintErr != nil {
		t.Errorf("plutil -lint: %v\n%s", lintErr, out)
	}
}

// readServiceFile is the text of a service file as written, which for a
// Windows task is UTF-16LE behind a byte order mark.
func readServiceFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(raw, []byte{0xff, 0xfe}) {
		return string(raw), err
	}
	units := make([]uint16, 0, len(raw)/2)
	for i := 2; i+1 < len(raw); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(raw[i:]))
	}
	return string(utf16.Decode(units)), nil
}

// readTask takes the action's command and arguments from a task as Task
// Scheduler reads it, which is UTF-16 when it says so. A task gives the
// process no environment of its own.
func readTask(t *testing.T, raw []byte) (argv, env []string) {
	t.Helper()
	if !bytes.HasPrefix(raw, []byte{0xff, 0xfe}) || len(raw)%2 != 0 {
		t.Fatalf("the task is not UTF-16LE with a byte order mark: % x", raw[:min(len(raw), 8)])
	}
	path := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := readServiceFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d := xml.NewDecoder(strings.NewReader(text))
	// Decoded already: the declaration says UTF-16 and the text is now Go's.
	d.CharsetReader = func(label string, r io.Reader) (io.Reader, error) {
		if !strings.EqualFold(label, "UTF-16") {
			return nil, errors.New("declared " + label)
		}
		return r, nil
	}
	var task struct {
		Principals struct {
			Principal struct {
				UserID    string `xml:"UserId"`
				LogonType string
			}
		}
		Actions struct {
			Exec struct {
				Command   string
				Arguments string
			}
		}
	}
	if err = d.Decode(&task); err != nil {
		t.Fatalf("the task is not XML: %v", err)
	}
	if task.Principals.Principal.UserID != `HOST\someone` || task.Principals.Principal.LogonType == "" {
		t.Errorf("the task runs as %+v, want the account that set it up", task.Principals.Principal)
	}
	return append([]string{task.Actions.Exec.Command}, windowsSplit(task.Actions.Exec.Arguments)...), nil
}

// windowsSplit is an argument string as a Windows program splits it, for what
// this writes: double quotes group, and a backslash is itself, which it is
// wherever it does not stand before a quote.
func windowsSplit(s string) []string {
	var words []string
	var word strings.Builder
	inWord, quoted := false, false
	for _, r := range s {
		switch {
		case r == '"':
			quoted, inWord = !quoted, true
		case !quoted && r == ' ':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}
