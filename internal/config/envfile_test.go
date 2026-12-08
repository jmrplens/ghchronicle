package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestTheCredentialsFileReadsAsSystemdReadsIt, for the forms a person writes
// by hand as well as the one -setup writes.
func TestTheCredentialsFileReadsAsSystemdReadsIt(t *testing.T) {
	t.Parallel()
	const file = "\uFEFF# a comment\r\n" +
		"; another\n" +
		"\n" +
		"PLAIN=ghp_abc123\r\n" +
		"  SPACED = value with  spaces  \n" +
		"export EXPORTED=yes\n" +
		`DOUBLE="a \"b\" \\c \$d` + "\\`e`" + ` \x"` + "\n" +
		`SINGLE='a \"b\" $c'` + "\n" +
		`UNQUOTED=a\ b\\c` + "\n" +
		"EMPTY=\n" +
		"EQUALS=a=b==\n" +
		"PLAIN=last wins\n"
	got, err := ParseEnvFile(strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]string{}
	for _, a := range got {
		read[a.Name] = a.Value
	}
	for name, want := range map[string]string{
		"PLAIN":    "last wins",
		"SPACED":   "value with  spaces",
		"EXPORTED": "yes",
		"DOUBLE":   "a \"b\" \\c $d`e` \\x",
		"SINGLE":   `a \"b\" $c`,
		"UNQUOTED": `a b\c`,
		"EMPTY":    "",
		"EQUALS":   "a=b==",
	} {
		if value, ok := read[name]; !ok || value != want {
			t.Errorf("%s = %q (%v), want %q", name, value, ok, want)
		}
	}
	if len(read) != 8 {
		t.Errorf("read %d names, want 8: %v", len(read), read)
	}
}

// TestALineItCannotReadIsNamedAndNotQuoted. The file holds secrets, and an
// error reaches the journal and whatever the log is sent to.
func TestALineItCannotReadIsNamedAndNotQuoted(t *testing.T) {
	t.Parallel()
	for file, line := range map[string]string{
		"OK=1\nghp_secretwithoutname\n":        "line 2",
		"OK=1\n\nTOKEN=\"ghp_secretunclosed\n": "line 3, TOKEN",
		"TOKEN='ghp_secret' trailing\n":        "line 1, TOKEN",
		"1BAD=ghp_secret\n":                    "line 1",
		"BAD-NAME=ghp_secret\n":                "line 1",
	} {
		_, err := ParseEnvFile(strings.NewReader(file))
		if err == nil {
			t.Errorf("%q read without an error", file)
			continue
		}
		if !strings.Contains(err.Error(), line) {
			t.Errorf("%q: %v, want it to name %s", file, err, line)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: the error quotes what the file holds: %v", file, err)
		}
	}
}

// TestAUTF16FileSaysSo. Windows PowerShell 5.1 writes one with `>`, and read
// as UTF-8 it has no name that matches anything.
func TestAUTF16FileSaysSo(t *testing.T) {
	t.Parallel()
	_, err := ParseEnvFile(strings.NewReader("\xff\xfeG\x00=\x00"))
	if err == nil || !strings.Contains(err.Error(), "UTF-16") {
		t.Errorf("err = %v, want it to say the file is UTF-16", err)
	}
}

// TestWhatIsAlreadySetIsKept: the file fills what the environment lacks, and
// a variable set to nothing is lacking it.
func TestWhatIsAlreadySetIsKept(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ghchronicle.env")
	if err := os.WriteFile(path, []byte("A=from file\nB=from file\nC=from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"A": "from the shell", "B": ""}
	lookup := func(name string) (string, bool) { v, ok := env[name]; return v, ok }
	set := func(name, value string) error { env[name] = value; return nil }
	warnings, err := LoadEnvFile(path, lookup, set)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("LoadEnvFile = %v, %v", warnings, err)
	}
	if env["A"] != "from the shell" || env["B"] != "from file" || env["C"] != "from file" {
		t.Errorf("the environment is %v", env)
	}
	if _, err = LoadEnvFile(filepath.Join(t.TempDir(), "absent.env"), lookup, set); err == nil {
		t.Error("a file that is not there was read as an empty one")
	}
}

// TestANameAssignedTwiceTakesTheLast, as systemd and a shell take it: a token
// rotated by adding a line has to be the new one on every system, and the
// first line setting it must not make the second look like something already
// given. What the environment held before the file still wins over both.
func TestANameAssignedTwiceTakesTheLast(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file string
		before     map[string]string
		want       string
	}{
		{"value then value", "GITHUB_TOKEN=ghp_old\nGITHUB_TOKEN=ghp_new\n", map[string]string{}, "ghp_new"},
		{"empty then value", "GITHUB_TOKEN=\nGITHUB_TOKEN=ghp_new\n", map[string]string{}, "ghp_new"},
		{"value then empty", "GITHUB_TOKEN=ghp_old\nGITHUB_TOKEN=\n", map[string]string{}, ""},
		{"empty beforehand", "GITHUB_TOKEN=ghp_old\nGITHUB_TOKEN=ghp_new\n", map[string]string{"GITHUB_TOKEN": ""}, "ghp_new"},
		{"set beforehand", "GITHUB_TOKEN=ghp_old\nGITHUB_TOKEN=ghp_new\n", map[string]string{"GITHUB_TOKEN": "ghp_shell"}, "ghp_shell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "ghchronicle.env")
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			env := tc.before
			lookup := func(name string) (string, bool) { v, ok := env[name]; return v, ok }
			set := func(name, value string) error { env[name] = value; return nil }
			if _, err := LoadEnvFile(path, lookup, set); err != nil {
				t.Fatal(err)
			}
			if env["GITHUB_TOKEN"] != tc.want {
				t.Errorf("GITHUB_TOKEN is %q, want %q", env["GITHUB_TOKEN"], tc.want)
			}
		})
	}
}

// TestAFileOthersCanReadIsWarnedAbout, where a mode means something.
func TestAFileOthersCanReadIsWarnedAbout(t *testing.T) {
	t.Parallel()
	for mode, warned := range map[os.FileMode]bool{0o600: false, 0o400: false, 0o640: true, 0o604: true, 0o620: true} {
		if got := looseEnvFile("linux", "/x/ghchronicle.env", mode) != ""; got != warned {
			t.Errorf("mode %04o: warned %v, want %v", mode, got, warned)
		}
	}
	if w := looseEnvFile("windows", `C:\x\ghchronicle.env`, 0o666); w != "" {
		t.Errorf("on Windows, whose mode Go makes up: %q", w)
	}
	if runtime.GOOS == "windows" {
		return
	}
	path := filepath.Join(t.TempDir(), "ghchronicle.env")
	if err := os.WriteFile(path, []byte("A=ghp_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	//#nosec G302 -- the file has to be open to others for the warning to be given
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	warnings, err := LoadEnvFile(path, func(string) (string, bool) { return "", false },
		func(string, string) error { return nil })
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "0644") ||
		strings.Contains(warnings[0], "ghp_secret") {
		t.Errorf("LoadEnvFile = %q, %v, want one warning naming the mode and nothing it holds", warnings, err)
	}
}
