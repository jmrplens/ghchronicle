package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// The credentials file, read by the binary itself.
//
// systemd reads it as an EnvironmentFile and hands the process what it holds,
// but launchd has no such setting and a scheduled task has no environment of
// its own at all, so on those two the binary has to read the file itself, and
// it does so before ${VAR} is expanded anywhere in the configuration. One way
// on every system, so a one-shot run typed into any shell is the same command.

// EnvFileVariable names the credentials file when -env-file does not. The
// launchd agent -setup wrote from 2.4.0 to 2.8.x set it and nothing read it,
// so every one of those agents started without a token; reading it here is
// what makes them start as they were written.
const EnvFileVariable = "GHCHRONICLE_ENV_FILE"

// EnvAssignment is one NAME=value line of a credentials file.
type EnvAssignment struct {
	Name, Value string
	// Line is where it was written, for an error that has to point at it
	// without quoting what it holds.
	Line int
}

// ParseEnvFile reads what the credentials file holds: one NAME=value per line,
// in the subset of systemd.exec(5)'s EnvironmentFile that -setup writes and a
// person writes by hand, so one file reads the same to systemd and to this.
//
//   - Blank lines and lines starting with # or ; are skipped, and a leading
//     `export ` is allowed, for a file a shell also sources.
//   - A value in double quotes has \" \\ \` and \$ undone, and keeps any
//     other backslash as written, as systemd does inside double quotes.
//   - A value in single quotes is taken exactly as written.
//   - An unquoted value loses the whitespace around it, and a backslash
//     before a character stands for that character, as systemd reads it.
//
// An error names the line and never what is on it: the file holds secrets,
// and an error reaches the log, the journal and whatever the log is sent to.
func ParseEnvFile(r io.Reader) ([]EnvAssignment, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	// Windows PowerShell 5.1 writes UTF-16 with `>` and Out-File, and the
	// bytes of one read as UTF-8 are a NUL after every letter: no name in
	// it would ever match, and nothing would say why.
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		return nil, errors.New("it is UTF-16; save it as UTF-8")
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})

	var out []EnvAssignment
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimLeft(strings.TrimSuffix(scanner.Text(), "\r"), " \t")
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		name, raw, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !found || !validEnvName(name) {
			return nil, fmt.Errorf("line %d is not NAME=value", n)
		}
		value, valueErr := envValue(strings.TrimLeft(raw, " \t"))
		if valueErr != nil {
			return nil, fmt.Errorf("line %d, %s: %w", n, name, valueErr)
		}
		out = append(out, EnvAssignment{Name: name, Value: value, Line: n})
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return nil, scanErr
	}
	return out, nil
}

// validEnvName is a name a shell, systemd and the ${VAR} of the configuration
// all take for one.
func validEnvName(name string) bool {
	if name == "" || ('0' <= name[0] && name[0] <= '9') {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_'
	})
}

// envValue undoes the quoting of one value.
func envValue(raw string) (string, error) {
	switch {
	case strings.HasPrefix(raw, `"`):
		var b strings.Builder
		for i := 1; i < len(raw); i++ {
			switch c := raw[i]; {
			case c == '\\' && i+1 < len(raw):
				i++
				if !strings.ContainsRune("\"\\`$", rune(raw[i])) {
					b.WriteByte('\\')
				}
				b.WriteByte(raw[i])
			case c == '"':
				if strings.TrimSpace(raw[i+1:]) != "" {
					return "", errors.New("something follows the closing quote")
				}
				return b.String(), nil
			default:
				b.WriteByte(c)
			}
		}
		return "", errors.New("the double quote is not closed on its line")
	case strings.HasPrefix(raw, "'"):
		value, rest, closed := strings.Cut(raw[1:], "'")
		if !closed {
			return "", errors.New("the single quote is not closed on its line")
		}
		if strings.TrimSpace(rest) != "" {
			return "", errors.New("something follows the closing quote")
		}
		return value, nil
	default:
		raw = strings.TrimRight(raw, " \t")
		var b strings.Builder
		for i := 0; i < len(raw); i++ {
			if raw[i] == '\\' && i+1 < len(raw) {
				i++
			}
			b.WriteByte(raw[i])
		}
		return b.String(), nil
	}
}

// LoadEnvFile puts what the credentials file at path holds into the
// environment, through lookup and set so a test need not touch its own. A
// variable already set to something is left as it is: what the service
// manager, the shell or the Action gave the process is the more deliberate
// answer, and a file that overrode it would make `GITHUB_TOKEN=... ghchronicle`
// mean nothing. One set to the empty string is filled, because that is what a
// compose file or a unit that names a variable without a value hands over.
//
// It returns what is worth a warning, which is a file other accounts can read
// or change. Never what it holds.
func LoadEnvFile(path string, lookup func(string) (string, bool), set func(string, string) error) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var warnings []string
	if info, statErr := f.Stat(); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory", path)
		}
		if w := looseEnvFile(runtime.GOOS, path, info.Mode()); w != "" {
			warnings = append(warnings, w)
		}
	}
	assignments, err := ParseEnvFile(f)
	if err != nil {
		return warnings, fmt.Errorf("%s: %w", path, err)
	}
	// Whether a name was already set is asked of the environment as it was
	// before the file, and not again after each line: a name the file assigns
	// twice takes the last, as systemd and a shell take it, so a token rotated
	// by adding a line is the new one here too, and not the revoked one the
	// first line had just set.
	given := map[string]bool{}
	for _, a := range assignments {
		if current, ok := lookup(a.Name); ok && current != "" {
			given[a.Name] = true
		}
	}
	for _, a := range assignments {
		if given[a.Name] {
			continue
		}
		if setErr := set(a.Name, a.Value); setErr != nil {
			return warnings, fmt.Errorf("%s: line %d, %s: %w", path, a.Line, a.Name, setErr)
		}
	}
	return warnings, nil
}

// looseEnvFile is the warning for a credentials file that accounts other than
// its owner can read or change, or "" when there is none to give. Windows
// keeps no such mode: Go reports one made up from the read-only attribute, so
// there it says nothing rather than something untrue, and the guided setup
// says on Windows how to close the file by hand.
func looseEnvFile(goos, path string, mode os.FileMode) string {
	if goos == "windows" || mode.Perm()&0o066 == 0 {
		return ""
	}
	return fmt.Sprintf("the credentials file %s is mode %04o, so accounts other than its owner can read or change it: "+
		"chmod 600 it, owned by the account that runs this", path, mode.Perm())
}
