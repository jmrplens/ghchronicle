package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jmrplens/ghchronicle/v2/internal/dashboards"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/grafana"
)

// The guided setup.
//
// It exists because the shortest honest description of getting started used to
// be: read four pages, write a YAML file by hand, find out at the first sweep
// whether the token has the right scopes, and then write a service unit. Every
// one of those steps is one this can do, and the last two are ones it can
// check rather than hope.
//
// So every answer is tried against the thing it names before the next question
// is asked. A token that cannot read the account says so here, not in an hour.
// A database nobody is listening on says so here, not as an empty dashboard.

// setupAnswers is what the conversation collects.
type setupAnswers struct {
	Token   string
	User    string
	Sink    string
	SinkURL string
	SinkKey string
	Bucket  string
	// Prefix is an Elasticsearch prefix kept from the configuration this
	// replaces, when it was not the dashboard's; see keepPrefix.
	Prefix string

	Dashboard    bool
	GrafanaURL   string
	GrafanaToken string

	Service bool
}

// setupSinks are the destinations the guided setup offers. The whole list is
// eleven and most of them are for somebody who already knows they want one, so
// this is the short list: the reference store, the two other databases a
// person is likely to already run, and the two that need nothing at all.
func setupSinks() []choice {
	return []choice{
		{"influxdb", "the reference store, and what the dashboard is built against"},
		{"postgres", "a PostgreSQL you already run"},
		{"elasticsearch", "an Elasticsearch or OpenSearch you already run"},
		{"file", "a file on disk, to look at before deciding"},
		{"stdout", "the screen, to see it work and nothing else"},
	}
}

// runSetup is the whole conversation. It takes its streams rather than the
// process's so a test can hold both ends of it.
func runSetup(ctx context.Context, ask *asker, path, apiBase string, now time.Time) error {
	ask.sayf("This writes a configuration that works, asking only what it cannot")
	ask.sayf("work out, and checking each answer before going on.")
	ask.sayf("")

	answers := setupAnswers{}
	if err := askGitHub(ctx, ask, &answers, apiBase); err != nil {
		return err
	}
	if err := askSink(ctx, ask, &answers); err != nil {
		return err
	}
	if err := askDashboard(ctx, ask, &answers); err != nil {
		return err
	}
	if err := askService(ask, &answers); err != nil {
		return err
	}
	return writeSetup(ask, answers, path, now)
}

// askGitHub takes the token and the account, and proves the first can see the
// second.
func askGitHub(ctx context.Context, ask *asker, answers *setupAnswers, apiBase string) error {
	ask.sayf("A GitHub token. Create one at https://github.com/settings/tokens")
	ask.sayf("with repo, read:org, read:user, read:packages, security_events,")
	ask.sayf("read:public_key, read:ssh_signing_key and read:gpg_key.")
	token, err := ask.secret("  token", os.Getenv("GITHUB_TOKEN"))
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("a token is needed: everything this collects is behind one")
	}
	login, err := whoAmI(ctx, token, apiBase)
	if err != nil {
		return fmt.Errorf("that token did not work: %w", err)
	}
	ask.sayf("  the token belongs to %s.", login)
	answers.Token = token

	user, err := ask.text("Which account to collect", login)
	if err != nil {
		return err
	}
	answers.User = user
	ask.sayf("")
	return nil
}

// whoAmI asks GitHub who the token is, which is the cheapest question that
// proves it works at all.
func whoAmI(ctx context.Context, token, apiBase string) (string, error) {
	api := ghapi.New(token, 30*time.Second)
	if apiBase != "" {
		api.SetBaseURL(apiBase)
	}
	var who struct {
		Login string `json:"login"`
	}
	if _, _, err := api.GetJSON(ctx, "/user", &who, ""); err != nil {
		return "", err
	}
	if who.Login == "" {
		return "", errors.New("GitHub answered without a login, which a valid token never does")
	}
	return who.Login, nil
}

// askSink takes the destination and whatever it needs, and checks it answers.
func askSink(ctx context.Context, ask *asker, answers *setupAnswers) error {
	sink, err := ask.pick("Where should the numbers go?", setupSinks())
	if err != nil {
		return err
	}
	answers.Sink = sink
	switch sink {
	case "influxdb":
		if answers.SinkURL, err = ask.text("  its address", "http://localhost:8181"); err != nil {
			return err
		}
		if answers.Bucket, err = ask.text("  the database to write to", "github"); err != nil {
			return err
		}
		if answers.SinkKey, err = ask.secret("  its token", os.Getenv("INFLUX_TOKEN")); err != nil {
			return err
		}
		reach(ctx, ask, answers.SinkURL+"/health")
	case "postgres":
		if answers.SinkURL, err = ask.required(
			"  its connection string, postgres://user:pass@host:5432/db",
		); err != nil {
			return err
		}
	case "elasticsearch":
		if answers.SinkURL, err = ask.text("  its address", "http://localhost:9200"); err != nil {
			return err
		}
		if answers.SinkKey, err = ask.secret("  an api key, or nothing", ""); err != nil {
			return err
		}
		reach(ctx, ask, answers.SinkURL)
	case "file":
		if answers.SinkURL, err = ask.text("  where to write it",
			"/var/lib/ghchronicle/points.lp"); err != nil {
			return err
		}
	}
	ask.sayf("")
	return nil
}

// reach says whether something answered, and does not stop the setup when it
// did not: a database that is not up yet is an ordinary thing to be setting
// this up before, and the line is the warning.
func reach(ctx context.Context, ask *asker, url string) {
	if err := probe(ctx, url); err != nil {
		ask.sayf("  note: nothing answered at %s yet (%v).", url, err)
		ask.sayf("  the configuration is written anyway; the first sweep will need it up.")
		return
	}
	ask.sayf("  it answers.")
}

// askDashboard takes Grafana, when it is wanted, and proves the token works.
func askDashboard(ctx context.Context, ask *asker, answers *setupAnswers) error {
	if answers.Sink == "stdout" || answers.Sink == "file" {
		return nil
	}
	wanted, err := ask.yes("Publish the Grafana dashboard for it?", true)
	if err != nil || !wanted {
		ask.sayf("")
		return err
	}
	answers.Dashboard = true
	if answers.GrafanaURL, err = ask.text("  Grafana's address", "http://localhost:3000"); err != nil {
		return err
	}
	ask.sayf("  a service account token. Publishing needs an Editor; letting this")
	ask.sayf("  make the datasource as well needs permission to create one.")
	if answers.GrafanaToken, err = ask.secret("  token", os.Getenv("GRAFANA_TOKEN")); err != nil {
		return err
	}
	client := grafana.Client{URL: answers.GrafanaURL, Token: answers.GrafanaToken}
	if _, err = client.Do(ctx, "GET", "/api/org", nil, 15*time.Second); err != nil {
		ask.sayf("  note: Grafana did not answer (%v). Written anyway.", err)
	} else {
		ask.sayf("  it answers.")
	}
	ask.sayf("")
	return nil
}

// askService asks the last question, which only means anything where this can
// write something that runs it.
func askService(ask *asker, answers *setupAnswers) error {
	kind := serviceKind()
	if kind == "" {
		return nil
	}
	wanted, err := ask.yes(fmt.Sprintf("Set it up to run by itself, as %s?", kind), true)
	if err != nil {
		return err
	}
	answers.Service = wanted
	ask.sayf("")
	return nil
}

// writeSetup puts the configuration where it was asked for, the credentials
// beside it, and says what to do next.
func writeSetup(ask *asker, answers setupAnswers, path string, now time.Time) error {
	if err := mayReplace(ask, path, credentialsPath(path)); err != nil {
		return err
	}
	if err := keepPrefix(ask, &answers, path); err != nil {
		return err
	}
	// The state's directory as well as the configuration's: a unit names it as
	// the one place it may write, and systemd refuses to start one whose place
	// is not there.
	for _, dir := range []string{filepath.Dir(path), filepath.Dir(defaultStatePath())} {
		if err := os.MkdirAll(dir, configDirMode); err != nil {
			return err
		}
	}
	// Written over rather than replaced, so a configuration already there
	// keeps its owner and its mode, and a new one is the account's alone. It
	// holds no credential, so its mode protects nothing this writes, and the
	// systemd page installs it world readable for a service that runs as an
	// account of its own: a chmod 0600, or a file replaced by root's, would
	// leave that service unable to read its configuration at the next start.
	if err := os.WriteFile(path, []byte(setupConfig(answers, now)), 0o600); err != nil {
		return err
	}
	ask.sayf("Wrote %s", path)
	if err := writeCredentials(ask, answers, path); err != nil {
		return err
	}

	if answers.Service {
		if err := writeService(ask, path); err != nil {
			return err
		}
	}
	sayNext(ask, path)
	return nil
}

// keepPrefix asks, before a configuration that writes to Elasticsearch is
// replaced, whether to keep the index prefix it names when that is not the one
// the dashboard reads. -setup from 2.4.0 to 2.8.0 wrote `ghchronicle-`, which
// with the sink's own hyphen is `ghchronicle--gh_repo`, and a setup run again
// over it changed the prefix without a word: the rows already stored stayed in
// the old indices, and the write ledger, which keys on the sink and not on the
// index, never sent them to the new ones. Keeping it is the default, because
// moving takes a reindex this cannot do.
func keepPrefix(ask *asker, answers *setupAnswers, path string) error {
	if answers.Sink != "elasticsearch" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	old := elasticsearchPrefix(data)
	// The sink lowercases every index it names, and an empty prefix is its
	// default, which is the dashboard's.
	if old == "" || strings.EqualFold(old, dashboards.ElasticsearchPrefix) {
		return nil
	}
	from := strings.ToLower(old) + "-<measurement>"
	to := dashboards.ElasticsearchPrefix + "-<measurement>"
	ask.sayf("%s writes to the indices %s, and the dashboard reads %s.", path, from, to)
	ask.sayf("A new prefix starts empty indices: what is stored stays where it is, and")
	ask.sayf("rows already written are not sent again.")
	keep, err := ask.yes("Keep writing where it does?", true)
	if err != nil {
		return err
	}
	if keep {
		answers.Prefix = old
		ask.sayf("  kept %s. For the dashboard to read it: stop the service, reindex", old)
		ask.sayf("  each %s into %s, change prefix to %s and start it.", from, to, dashboards.ElasticsearchPrefix)
	} else {
		ask.sayf("  writing %s. The dashboard shows what is written from now on until you", dashboards.ElasticsearchPrefix)
		ask.sayf("  reindex each %s into %s.", from, to)
	}
	ask.sayf("")
	return nil
}

// elasticsearchPrefix is the prefix a configuration's Elasticsearch sink
// names, or "" for none. One that does not parse is being replaced because it
// does not, and wrote to no index anybody can find.
func elasticsearchPrefix(data []byte) string {
	var existing struct {
		Sinks struct {
			Elasticsearch *struct {
				Prefix string `yaml:"prefix"`
			} `yaml:"elasticsearch"`
		} `yaml:"sinks"`
	}
	if yaml.Unmarshal(data, &existing) != nil || existing.Sinks.Elasticsearch == nil {
		return ""
	}
	return strings.TrimSpace(existing.Sinks.Elasticsearch.Prefix)
}

// mayReplace asks once about whatever is already where the setup is about to
// write. The credentials file too: one written by hand may hold what no
// question here asks for.
func mayReplace(ask *asker, paths ...string) error {
	var there []string
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			there = append(there, path)
		}
	}
	if len(there) == 0 {
		return nil
	}
	question := there[0] + " is already there. Replace it?"
	if len(there) > 1 {
		question = strings.Join(there, " and ") + " are already there. Replace them?"
	}
	replace, err := ask.yes(question, false)
	if err != nil {
		return err
	}
	if !replace {
		return errors.New("nothing was written")
	}
	return nil
}

// sayNext says how to run one sweep by hand, with the credentials the
// configuration only names, and where every other command finds it.
func sayNext(ask *asker, path string) {
	where := "Try it once, before anything runs on a timer"
	h := thisHost()
	if h.root {
		// The credentials are root's alone, so this run by anybody else
		// answers that it may not read them.
		where += ", as root"
	}
	ask.sayf("")
	ask.sayf("%s:", where)
	ask.sayf("")
	ask.sayf("  %s", tryOnce(h.goos, path))
	ask.sayf("")
	ask.sayf("Every other command needs that -config too, and -env-file wherever the")
	ask.sayf("credentials are not already in the environment. Without -config, it")
	ask.sayf("reads %s in the directory it is run from.", configName)
}

// exeName is how to call this from a shell, which is its name and not its
// path once it is installed.
func exeName() string {
	if path, err := os.Executable(); err == nil {
		return filepath.Base(path)
	}
	return "ghchronicle"
}

// setupFrom is -setup from the command line, which needs a terminal to ask in.
func setupFrom(ctx context.Context, o options, stdin *os.File, stdout io.Writer) error {
	if !interactive(stdin) {
		return errNotATerminal
	}
	ask := newAsker(stdin, stdout)
	ask.hidden = hiddenReader(stdin)
	return setupAs(ctx, ask, o, "", time.Now())
}

// setupAs is the guided setup as a command line asked for it, once there is
// somebody to answer. Apart from setupFrom, which refuses anything but a
// terminal, so that a test starts from the flags as they are parsed: every
// path a test passed by hand was absolute, and the one a plain -setup gets was
// not.
func setupAs(ctx context.Context, ask *asker, o options, apiBase string, now time.Time) error {
	return runSetup(ctx, ask, strings.TrimSpace(o.path), apiBase, now)
}

// setupPath is where -setup writes the configuration: the path -config gives,
// or the system's own place when it gives none. The flag has a default of its
// own for every other run, so whether it was given is asked rather than read
// off its value.
//
// Absolute either way, because what is written from it is read from somewhere
// else: a service starts in a directory of its own, and systemd ignores an
// EnvironmentFile that is not absolute.
func setupPath(path string, given bool) (string, error) {
	path = strings.TrimSpace(path)
	if !given || path == "" {
		path = defaultConfigPath()
	}
	return filepath.Abs(path)
}
