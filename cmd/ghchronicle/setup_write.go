package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/dashboards"
	"github.com/jmrplens/ghchronicle/v2/internal/httpx"
)

// What the guided setup writes, and where.

// configName is what the configuration is called wherever it lands.
const configName = "config.yaml"

// configDirMode is what the directory holding a configuration is created with.
// The credentials live beside the file, so nobody else has any reason to walk
// it, and gosec is right to ask.
const configDirMode = 0o750

// probeClient is the probe's own, with a pool of its own rather than
// http.DefaultClient's, for the reason internal/httpx gives.
var probeClient = &http.Client{Transport: httpx.OwnTransport()}

// probe asks whether something is listening, with a short patience: this is a
// courtesy check inside a conversation, and a person waiting thirty seconds
// for it would rather it had not asked.
func probe(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	res, err := probeClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return nil
}

// defaultConfigPath is where a configuration belongs on this system, and
// whether this run can write there. Running as root means the machine's own
// place; anything else means the account's, because a setup that needs sudo to
// answer its last question is one that fails at the end.
func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = ""
	}
	return thisHost().configPath(dir)
}

// configPath is the same for a named machine, with the account's own
// configuration directory passed in because only the process can ask for it.
func (h host) configPath(userConfigDir string) string {
	if h.goos == "windows" {
		if h.appdata != "" {
			return filepath.Join(h.appdata, "ghchronicle", configName)
		}
	}
	if h.root {
		return "/etc/ghchronicle/" + configName
	}
	if userConfigDir != "" {
		return filepath.Join(userConfigDir, "ghchronicle", configName)
	}
	return configName
}

// defaultStatePath is where what a sweep remembers belongs, beside the
// configuration for the same reason.
func defaultStatePath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = ""
	}
	return thisHost().statePath(dir)
}

// statePath is the same for a named machine.
func (h host) statePath(userConfigDir string) string {
	if h.root {
		return "/var/lib/ghchronicle/state.json"
	}
	if userConfigDir == "" {
		return "state.json"
	}
	return filepath.Join(userConfigDir, "ghchronicle", "state.json")
}

// setupConfig is the file the answers come to. Written by hand rather than
// marshaled, because what a reader opens afterwards should read like the
// examples in the documentation: a comment above anything that is not obvious,
// and a credential that is a reference rather than a value.
func setupConfig(a setupAnswers, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by `ghchronicle -setup` on %s.\n", now.Format("2006-01-02"))
	b.WriteString("# A ${VAR} in a credential, an address or a file path is read from the\n")
	b.WriteString("# environment at start-up, so this file carries no credential and can be\n")
	b.WriteString("# copied and kept anywhere. Any other value is read as written.\n\n")
	b.WriteString("github:\n  token: ${GITHUB_TOKEN}\n\n")
	fmt.Fprintf(&b, "targets:\n  user: %s\n\n", a.User)
	b.WriteString("sinks:\n")
	switch a.Sink {
	case "influxdb":
		fmt.Fprintf(&b, "  influxdb:\n    url: %s\n    bucket: %s\n    token: ${INFLUX_TOKEN}\n",
			a.SinkURL, a.Bucket)
	case "postgres":
		b.WriteString("  postgres:\n    dsn: ${DATABASE_URL}\n")
	case "elasticsearch":
		// The prefix every panel reads, with no hyphen of its own: the sink
		// puts one between it and the measurement.
		fmt.Fprintf(&b, "  elasticsearch:\n    url: %s\n    prefix: %s\n",
			a.SinkURL, dashboards.ElasticsearchPrefix)
		if a.SinkKey != "" {
			b.WriteString("    api_key: ${ES_API_KEY}\n")
		}
	case "file":
		fmt.Fprintf(&b, "  file:\n    path: %s\n", a.SinkURL)
	default:
		b.WriteString("  stdout: true\n")
	}
	if a.Dashboard {
		fmt.Fprintf(&b, "\n# The dashboard is published when the collector starts, so a new\n"+
			"# version brings its dashboard with it.\ngrafana:\n  url: %s\n"+
			"  token: ${GRAFANA_TOKEN}\n  publish_on_start: true\n", a.GrafanaURL)
	}
	fmt.Fprintf(&b, "\nstate_file: %s\n", defaultStatePath())
	return b.String()
}

// setupEnvironment is the credentials the configuration refers to, which do not
// go in it. The guided setup writes them beside it, readable by nobody else.
func setupEnvironment(a setupAnswers) (string, bool) {
	var b strings.Builder
	b.WriteString(envLine("GITHUB_TOKEN", a.Token))
	if a.Sink == "influxdb" && a.SinkKey != "" {
		b.WriteString(envLine("INFLUX_TOKEN", a.SinkKey))
	}
	if a.Sink == "postgres" {
		b.WriteString(envLine("DATABASE_URL", a.SinkURL))
	}
	if a.Sink == "elasticsearch" && a.SinkKey != "" {
		b.WriteString(envLine("ES_API_KEY", a.SinkKey))
	}
	if a.Dashboard && a.GrafanaToken != "" {
		b.WriteString(envLine("GRAFANA_TOKEN", a.GrafanaToken))
	}
	return b.String(), b.Len() > 0
}

// envLine is one assignment of the credentials file, which two readers take:
// systemd as an EnvironmentFile, and a shell that sources it. A connection
// string with an & in it is two commands to the second.
//
// Double quotes with the four characters a POSIX shell reads inside them
// escaped, which systemd reads back the same way. Not single quotes: the way a
// shell writes a single quote between them is one systemd reads as something
// else. A value with nothing to protect, as a token of GitHub's, InfluxDB's or
// Grafana's is, stays as it was typed, for whatever else reads the file.
func envLine(name, value string) string {
	// zsh, which is what macOS types into, reads an equals sign that starts a
	// value or follows a colon as the path of the command it names. Anywhere
	// else it is itself, as at the end of an InfluxDB token.
	expands := strings.HasPrefix(value, "=") || strings.Contains(value, ":=")
	if expands || strings.ContainsFunc(value, needsQuoting) {
		value = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", `$`, `\$`).Replace(value) + `"`
	}
	return name + "=" + value + "\n"
}

// needsQuoting is whether a character is one a shell or systemd may read as
// more than itself. Listed the other way around, by what is known to be safe.
func needsQuoting(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		return false
	default:
		return !strings.ContainsRune("_-./:@%+=,", r)
	}
}

// credentialsPath is the file the credentials go in, beside the configuration
// that names them.
func credentialsPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "ghchronicle.env")
}

// writeCredentials writes the credentials beside the configuration, not inside
// it, and only the account that runs this can read them.
//
// Whether or not a service was asked for: the configuration names them and
// holds none, so without this file it loads nowhere and what was typed is
// gone.
func writeCredentials(ask *asker, answers setupAnswers, configPath string) error {
	env, hasAny := setupEnvironment(answers)
	if !hasAny {
		return nil
	}
	path := credentialsPath(configPath)
	// Replaced rather than written over, because a mode is only asked for when
	// a file is created, and the line below says who can read this one.
	if err := replaceFile(path, []byte(env)); err != nil {
		return err
	}
	ask.sayf("Wrote %s, which holds the credentials.", path)
	// Said only where it is true. Go asks the operating system for a mode
	// and Windows does not keep one: the file lands readable by everyone
	// on the machine, and a line claiming otherwise would be worse than
	// no line, because somebody would believe it.
	if runtime.GOOS == "windows" {
		ask.sayf("Windows does not take the permissions this asked for, so restrict it")
		ask.sayf("yourself: right-click, Properties, Security, and remove everyone else.")
	} else {
		ask.sayf("Only you can read it.")
	}
	return nil
}

// loadCredentials is what puts the credentials file into the environment of
// the shell of goos. The system is passed rather than read, so that the form
// for another one is at least built on every machine.
func loadCredentials(goos, path string) string {
	quoted := config.QuotePathFor(goos, path)
	if goos == "windows" {
		// PowerShell sources no such file, so this reads what envLine writes:
		// a name, and a value with or without quotes around it and with its
		// escapes undone.
		return "Get-Content -Encoding UTF8 -LiteralPath " + quoted +
			` | ForEach-Object { if ($_ -match '^(\w+)="?(.*?)"?$') ` +
			`{ Set-Item "Env:$($Matches[1])" ($Matches[2] -replace '\\(.)', '$1') } }`
	}
	return "set -a; . " + quoted + "; set +a"
}

// tryOnce is the command that runs one sweep with the credentials loaded, as
// the lines to type. In a subshell where there is one, so that they are that
// run's and not left in the shell it was typed into.
func tryOnce(goos, configPath string) []string {
	once := exeName() + " -config " + config.QuotePathFor(goos, configPath) + " -once"
	env := credentialsPath(configPath)
	if goos == "windows" {
		return []string{loadCredentials(goos, env), once}
	}
	return []string{"( " + loadCredentials(goos, env) + "; " + once + " )"}
}
