// Command ghchronicle collects every metric GitHub will give about an account
// and writes it where it can be charted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jmrplens/ghchronicle/v2"
	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/ghapi"
	"github.com/jmrplens/ghchronicle/v2/internal/migrate"
	"github.com/jmrplens/ghchronicle/v2/internal/render"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// version, commit and date are stamped at build time with -ldflags
// "-X main.version=... -X main.commit=... -X main.date=...". The Makefile, the
// Dockerfile and GoReleaser all stamp them, and they are the only place a
// release number is injected.
//
// They stay plain uninitialized strings on purpose. The linker's -X only
// reaches a variable that is uninitialized or initialized to a constant
// expression, so writing `var version = ghchronicle.Version` here would make
// every release stamp a silent no-op and the binary would report whatever the
// VERSION file said at the time it was compiled, tag or no tag. The fallback
// belongs in resolveBuild instead.
var (
	version string
	commit  string
	date    string
)

// self is what this binary says about itself, settled once from the stamps
// above and from what the toolchain recorded.
var self buildFacts

func init() {
	self = resolveBuild(version, commit, date, debug.ReadBuildInfo)
	// The rest of the command reads the release number by this name: the
	// backfill checkpoint records it.
	version = self.version
}

// buildFacts is where a binary came from, as far as it can tell.
type buildFacts struct {
	version, commit, date string
	// module is the version the go command gave the main module, kept only
	// when no commit is known. That is a `go install ...@v2.5.1`: the module
	// arrives as a checksummed zip with no checkout in it, so there is no
	// revision and no commit time to read, but the version that was asked for
	// is recorded. For a pseudo-version (@main) it also names the commit and
	// its time, in the go command's words rather than a guess of ours.
	module string
	// toolchain is the Go release that compiled a module build. A release is
	// compiled by the Go its workflow pins; a `go install` by whatever the
	// user has, which is the one fact about that binary nobody else knows.
	toolchain string
}

// resolveBuild decides what this binary says about itself. A stamped value
// always wins, because that is what a release carries and it is the only one
// that can know a tag. Otherwise the version comes from the VERSION file the
// root package embeds, and the commit and the date from the VCS stamps the
// toolchain records in any build made inside a checkout, so an unstamped
// `go build` is honest rather than "dev". With neither, the main module's
// version is the best answer left. `go run`, `-buildvcs=false` and the plain
// Dockerfile (whose context leaves .git out) record it as "(devel)", which
// says nothing, so those still report nothing.
func resolveBuild(ldVersion, ldCommit, ldDate string,
	readBuildInfo func() (*debug.BuildInfo, bool),
) buildFacts {
	b := buildFacts{version: ldVersion, commit: ldCommit, date: ldDate}
	if b.version == "" {
		b.version = ghchronicle.Version
	}
	info, ok := readBuildInfo()
	if !ok || info == nil {
		return b
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if b.commit == "" {
				b.commit = s.Value
			}
		case "vcs.time":
			if b.date == "" {
				b.date = s.Value
			}
		}
	}
	if b.commit == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		b.module = info.Main.Version
		b.toolchain = info.GoVersion
		if b.toolchain == "" {
			b.toolchain = runtime.Version()
		}
	}
	return b
}

// line is what -version prints: one line, because a release smoke test greps
// it and a bug report is pasted from it. The smoke tests match the leading
// "ghchronicle <version> ", so every shape keeps it.
func (b buildFacts) line() string {
	if b.module != "" {
		return fmt.Sprintf("ghchronicle %s (module %s, built with %s)", b.version, b.module, b.toolchain)
	}
	c, d := b.commit, b.date
	if c == "" {
		c = "unknown"
	}
	if d == "" {
		d = "unknown"
	}
	return fmt.Sprintf("ghchronicle %s (commit %s, built %s)", b.version, c, d)
}

// buildLine is the line for the running binary.
func buildLine() string {
	return self.line() + clockLine()
}

// options is what the command line asked for, once parseFlags has read it.
// One value rather than a dozen loose pointers, so the run functions below can
// be handed the whole answer and take from it what they need.
type options struct {
	path string
	// envFile is the credentials file to read into the environment before
	// the configuration expands its ${VAR}: what systemd's EnvironmentFile
	// does, for the systems and the shells that have none.
	envFile  string
	once     bool
	list     bool
	showVer  bool
	backfill bool
	// setup asks what a working configuration needs and writes it, which is
	// the shortest honest answer to "how do I start".
	setup bool
	// uninstall names what to take away, and yes is the word that makes it
	// happen: without it the run prints the list and removes nothing, because
	// the alternative is a typo that empties a store.
	uninstall string
	yes       bool
	// migrate prints what this release would change in every configured
	// store, and changes nothing; with yes it applies every pending change,
	// and with migrateOthers also the ones in a store holding rows of
	// accounts this configuration does not collect.
	migrate       bool
	migrateOthers bool
	// publishDashboard reconciles the Grafana datasource and dashboard for
	// every store this writes to, then exits. Like backfillStatus it asks
	// GitHub nothing, so it needs no token.
	publishDashboard bool
	// backfillStatus reads the checkpoint and prints it, and is the one run
	// that neither asks GitHub anything nor writes anywhere.
	backfillStatus bool
	// retry is how long a backfill waits before going back for the families a
	// pass left behind. Zero never goes back, which is what it did before
	// this existed.
	retry time.Duration
	since string
	// families is -families as given, and only the names it lists: a
	// backfill of those families and no other.
	families string
	only     []string
	card     string
	theme    string
	layout   string
	fields   string
	motion   string
	width    int
	speed    float64
	layouts  bool
	cardOnly bool
	groups   bool
}

// parseFlags reads the command line, args[0] being the program name the usage
// is printed under, the way flag.CommandLine names it.
//
// It parses a set of its own that continues on error rather than the global
// one that exits, so the exit is taken in execute, through exitProcess. The
// flag package has printed the reason and the usage to stderr either way.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.path, "config", "config.yaml", "path to the configuration file")
	fs.StringVar(&o.envFile, "env-file", "",
		"read NAME=value lines from this file into the environment before the configuration is read, "+
			"leaving any variable already set as it is; without it, "+config.EnvFileVariable+" names one")
	fs.BoolVar(&o.once, "once", false, "run one sweep and exit")
	fs.BoolVar(&o.list, "list", false, "list the repositories that would be collected and exit")
	fs.BoolVar(&o.showVer, "version", false,
		"print the version, the commit and the build date, then exit")

	fs.BoolVar(&o.backfill, "backfill", false,
		"reach as far back as each surface allows, waiting for the rate limit to reset rather than stopping")
	fs.StringVar(&o.since, "backfill-since", "",
		"bound the backfill: a date (2024-01-01), a duration (720h), days (90d) or years (2y); empty means no bound")
	fs.BoolVar(&o.setup, "setup", false,
		"ask what a working configuration needs, check each answer, and write it")
	fs.StringVar(&o.uninstall, "uninstall", "",
		"remove what this put in place and exit: "+strings.Join(uninstallTargets, ", ")+
			", comma separated; prints the list and removes nothing without -yes")
	fs.BoolVar(&o.yes, "yes", false,
		"go ahead with -uninstall or -migrate rather than only listing what it would do")
	fs.BoolVar(&o.migrate, "migrate", false,
		"print, for every configured store, what an earlier release left there in a shape this one no longer "+
			"writes and what bringing it along would take, then exit; changes nothing without -yes, and with "+
			"it applies every pending change and reads the history it cleared again")
	fs.BoolVar(&o.migrateOthers, strings.TrimPrefix(flagOthers, "-"), false,
		"with -migrate -yes, also apply a change to a store that holds rows of accounts this configuration "+
			"does not collect, which come back only when whoever collects them reads them again, or whose "+
			"rows could not be compared with it")
	fs.BoolVar(&o.publishDashboard, "publish-dashboard", false,
		"publish the Grafana dashboard and the datasource it reads from, then exit; "+
			"needs the grafana section of the config and asks GitHub nothing")
	fs.BoolVar(&o.backfillStatus, "backfill-status", false,
		"print how far the backfill in progress has got, and exit; asks GitHub nothing and writes nothing")
	fs.DurationVar(&o.retry, "backfill-retry", 0,
		"after a backfill ends with families left, wait this long and go back for them, until a pass records nothing new; zero does not go back")
	fs.StringVar(&o.families, "families", "",
		"with -backfill, walk only these families, comma separated; -groups lists them. Its checkpoint is refused by "+
			"a backfill of other families, and theirs by it")
	fs.StringVar(&o.card, "card", "", "run one sweep and write a summary SVG to this path")
	fs.StringVar(&o.theme, "card-theme", "auto",
		"card theme: dark, light, auto, or both to write the light card at -card and the dark one beside it with _dark before the extension")
	fs.StringVar(&o.layout, "card-layout", "summary", "card layout; see -card-layouts")
	fs.StringVar(&o.fields, "card-fields", "",
		"comma-separated fields the card shows; empty means the layout's default")
	fs.StringVar(&o.motion, "card-motion", render.MotionOnce,
		"how an animated layout moves: once, loop or off; a layout that does not move ignores it")
	fs.IntVar(&o.width, "card-width", 0,
		"card width in pixels; 0 draws the layout at its own width. Each layout draws between two ends of "+
			"its own and refuses anything outside them, and -card-layouts states both. Only "+
			"activity-heatmap turns the room into more data, one more week of the contribution calendar at "+
			"a time until the year it holds is drawn, which is also where its far end is; every other "+
			"layout spreads the same content wider. badge-row ignores it: its width follows its pills")
	fs.Float64Var(&o.speed, "card-speed", render.SpeedDefault,
		"how fast an animated layout plays, as a decimal from 0 to 1: 0 is the slowest animation and 1 the "+
			"fastest, and 0.5 is the pace the cards have always been drawn at, to the byte. Every animated "+
			"layout scales together, the continuous motions with the rest. 0 is not a still card: "+
			"-card-motion off is what draws one")
	fs.BoolVar(&o.layouts, "card-layouts", false, "list the card layouts and their fields, then exit")
	fs.BoolVar(&o.groups, "groups", false, "list the metric groups and the families in each, then exit")
	fs.BoolVar(&o.cardOnly, "card-only", false, "with -card, write the SVG and nothing else")
	if err := fs.Parse(args[1:]); err != nil {
		return o, err
	}
	// A command line that asks for something no run does is refused the way
	// one that does not parse is, rather than run as if the flag were not
	// there: -migrate-others on a sweep would say nothing and change nothing.
	if o.migrateOthers && !o.migrate {
		err := errors.New(flagOthers + " goes with -migrate -yes")
		fmt.Fprintln(stderr, err)
		return o, err
	}
	var err error
	if o.only, err = onlyFamilies(o); err != nil {
		fmt.Fprintln(stderr, err)
		return o, err
	}
	if o.setup {
		given := false
		fs.Visit(func(f *flag.Flag) { given = given || f.Name == "config" })
		if o.path, err = setupPath(o.path, given); err != nil {
			fmt.Fprintln(stderr, err)
			return o, err
		}
	}
	return o, nil
}

// onlyFamilies reads -families: every name a family, each once, and only
// beside -backfill, which is the one run that walks some families and not
// others on purpose. A name that is not a family is refused rather than
// walked as nothing, which is what a misspelled one would otherwise be: a
// backfill that finishes at once having read none of what it was asked for.
func onlyFamilies(o options) ([]string, error) {
	if strings.TrimSpace(o.families) == "" {
		if o.families != "" {
			return nil, errors.New("-families names no family")
		}
		return nil, nil
	}
	if !o.backfill {
		return nil, errors.New("-families goes with -backfill")
	}
	var out []string
	for name := range strings.SplitSeq(o.families, ",") {
		name = strings.TrimSpace(name)
		if !slices.Contains(config.Families(), name) {
			return nil, fmt.Errorf("-families: %q is not a family; -groups lists them", name)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// exitProcess is every exit execute takes, so a test can drive execute through
// each of its ends and read the status back instead of having the test binary
// end. execute returns right after calling it for the same reason: os.Exit
// never returns, and a test's replacement does.
//
// It is an exit rather than a status execute hands back on purpose. A fatal
// error leaves without closing the log file, as it always has, and a returned
// status would run that deferred close first. The sinks are closed before the
// exit a failed or stopped sweep takes, since closing them saves the write
// ledger, and left open before that.
var exitProcess = os.Exit

// notifyContext is how execute learns of SIGINT and SIGTERM. It is a variable
// so a test can end the serve loop the way SIGTERM does, by canceling a
// context of its own, without signaling the test binary: that is not
// something every platform the tests build on can do.
var notifyContext = signal.NotifyContext

func main() {
	execute(os.Args, os.Stdout, os.Stderr)
}

// execute is the whole command. The arguments and the two streams are passed
// in rather than taken from the process, so a test can drive every path
// through it; every exit goes through exitProcess.
func execute(args []string, stdout, stderr io.Writer) {
	o, goOn := readCommandLine(args, stdout, stderr)
	if !goOn {
		return
	}

	envWarnings, goOn := beforeConfig(o, stdout, stderr)
	if !goOn {
		return
	}

	cfg, err := config.LoadWith(o.path, config.Relax{
		NoSinks: o.cardOnly,
		NoToken: o.needsNoToken(),
	})
	if err != nil {
		fatal(stderr, err)
		return
	}

	logger, logCloser := newLogger(cfg.Log, stderr)
	if logCloser != nil {
		defer func() { _ = logCloser.Close() }()
	}
	warnFrozen(logger)
	for _, w := range append(envWarnings, cfg.Warnings()...) {
		//#nosec G706 -- each warning is built from the operator's own configuration and environment, never from an answer of GitHub's
		logger.Warn(w)
	}
	logSelection(cfg, logger)
	api := newAPI(cfg, o.backfill, logger)

	ctx, stop := notifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if reported(ctx, o, cfg, api, stdout, stderr) {
		return
	}

	// Before anything is read from the state file, so that a service that
	// waited for a migration starts from what the migration left.
	lock, goOn := holdIfServing(ctx, cfg, !o.oneShot(), logger, stderr)
	if !goOn {
		return
	}
	defer func() { _ = lock.Release() }()
	ledgerLock, keep, state, goOn := holdLedgerAndOpenState(ctx, cfg, &o, logger, stderr)
	if !goOn {
		return
	}
	defer func() { _ = ledgerLock.Release() }()
	sinks, ledger, err := buildSinks(cfg, logger, o.oneShot(), keep)
	if err != nil {
		fatal(stderr, err)
		return
	}
	if o.migrate {
		// Only -migrate -yes gets this far: the dry run was answered above,
		// and builds no sink.
		migrateAndClose(ctx, migration{cfg: cfg, api: api, sinks: sinks, log: logger}, o, stdout, stderr)
		return
	}

	accumulator, sinks := withCard(cfg, o, sinks)
	closeSinks := sync.OnceFunc(func() {
		for _, s := range sinks {
			_ = s.Close()
		}
	})
	defer closeSinks()

	publishOnStart(ctx, cfg, o, logger)

	runner := sweepRunner(cfg, api, sinks, ledger, state, logger, &o)
	m := migration{api: api, sinks: sinks, ledger: ledger, log: logger, retry: o.retry}
	if err = stampStores(ctx, runner, cfg, &o, m); err != nil {
		closeSinks()
		fatal(stderr, err)
		return
	}
	declareTables(ctx, sinks, logger)
	err = runMode(ctx, runner, cfg, accumulator, &o, logger)
	// Before the error is looked at, because a sweep that failed or was
	// stopped still learned what it asked, and the next start pays for
	// whatever is not written here.
	if saveErr := runner.SaveCache(); saveErr != nil {
		logger.Warn("cache file not saved", "file", cfg.CacheFile(), "err", saveErr)
	}
	if err != nil {
		// Closed first for the same reason, which fatal's exit would skip:
		// closing is what saves the write ledger, and a -once stopped by a
		// signal or a timer, or one a failure ended, has recorded every row
		// a store took up to there. Left unsaved, the next run sent them all
		// again, which on InfluxDB 3 Core is a file per partition.
		closeSinks()
		fatal(stderr, err)
	}
}

// runMode runs what the command line asked for once the stores are stamped: a
// backfill's walk, a one-shot sweep or card, or the service's loop until its
// context ends.
func runMode(ctx context.Context, runner *run.Runner, cfg *config.Config, accumulator *render.Accumulator,
	o *options, logger *slog.Logger,
) error {
	var err error
	switch {
	case o.backfill:
		err = runBackfill(ctx, runner, cfg, accumulator, o, logger)
	case o.once || o.card != "":
		err = runSweep(ctx, runner, accumulator, o, logger)
	case ctx.Err() != nil:
		// A service stopped while a migration read back what it cleared,
		// which can take minutes: what it wrote is in the stores and its
		// checkpoint says where it got to, so the next start resumes it, and
		// the first sweep would be one the stop has already cut. A one-shot
		// run goes on to its sweep or its walk, which say how a stop left
		// them.
	default:
		// A service runs for weeks, so what a migration set aside is purged
		// between its sweeps once it has been kept its day, rather than at
		// the next restart. Nothing is asked of a store until a copy is due.
		runner.AfterSweep = func(ctx context.Context) {
			purging(migration{cfg: cfg, state: runner.State, log: logger}, false).Run(ctx)
		}
		// Serve ends when the context does, and a stop asked for by a signal
		// is a clean exit, not a failure.
		if err = runner.Serve(ctx); err != nil && ctx.Err() != nil {
			err = nil
		}
	}
	return err
}

// stampStores brings the state file's record of each store up to date before
// the first sweep marks anything, which is what lets it tell a first start
// from an upgrade, and then brings along what an upgrade left in them. A
// card-only run writes to no store and saves no state, so it records nothing
// and has nothing to bring along. m carries the run's API client, sinks,
// ledger and logger; the rest is filled in here.
//
// Then each store is told whether it receives each run and job at its own
// instant, which the plan the start made decides, before anything is written.
//
// The one failure it returns is the configured accounts' check, which the
// start runs before it applies anything (see migrateOnStart).
func stampStores(ctx context.Context, runner *run.Runner, cfg *config.Config, o *options, m migration) error {
	if o.cardOnly {
		return nil
	}
	m.cfg, m.state, m.configPath, m.fresh = cfg, runner.State, o.path, runner.State.Fresh()
	m.accounts = runner.CheckAccountsOnce
	// Before Stamp, which settles the difference it looks for.
	runner.Retargeted = migrate.Retargeted(runner.State, cfg)
	for _, store := range runner.Retargeted {
		m.log.Info("this store's sink points somewhere other than the state file recorded, so everything is "+
			"sent to it again and the jobs of the runs the cache file remembers are listed again", "sink", store)
	}
	for _, w := range migrate.Stamp(runner.State, cfg, version) {
		m.log.Warn(w)
	}
	// Before anything is written: a migration applied by an earlier run has
	// to be forgotten by this run's ledger too.
	saltLedger(m.ledger, runner.State)
	plan, err := migrateOnStart(ctx, m, !o.oneShot())
	if err != nil {
		return err
	}
	moveStores(m.sinks, migrate.Instants(plan, runner.State), m.log)
	shapeStores(m.sinks, migrate.Shapes(plan, runner.State), m.log)
	holdStores(m.sinks, migrate.Undecided(plan, runner.State), askAgain(m.cfg),
		migrate.Unanswered(plan, runner.State), m.log)
	return nil
}

// shapeStores tells each store behind sink.Settle which tags of an old shape
// it still holds, and so is handed back from their fields. A store the plan
// does not name keeps what it was built with: the dumps get the new shape
// from the start, and every store that keeps rows the old one until the plan
// says it holds none.
func shapeStores(sinks []sink.Sink, shapes map[string]map[string]map[string]string, log *slog.Logger) {
	for _, s := range sinks {
		settled, ok := s.(*sink.Settled)
		if !ok {
			continue
		}
		old, named := shapes[s.Name()]
		if !named {
			continue
		}
		settled.Shape(old)
		for measurement, carry := range old {
			log.Debug("this store holds the old shape: each tag is put back from its field", "sink", s.Name(),
				"measurement", measurement, "tags", strings.Join(slices.Sorted(maps.Keys(carry)), ","))
		}
	}
}

// moveStores tells each store behind sink.Settle which measurements it now
// receives at each item's own instant. A store the plan does not name keeps
// what it was built with: the dumps and Graphite are moved from the start,
// and every store that keeps rows waits for the plan to say it holds none on
// the second.
func moveStores(sinks []sink.Sink, moved map[string]map[string]bool, log *slog.Logger) {
	for _, s := range sinks {
		settled, ok := s.(*sink.Settled)
		if !ok {
			continue
		}
		of, named := moved[s.Name()]
		if !named {
			continue
		}
		settled.Move(func(measurement string) bool { return of[measurement] })
		for measurement, at := range of {
			log.Debug("where the store receives each item", "sink", s.Name(), "measurement", measurement,
				"own_instant", at)
		}
	}
}

// holdAgain is how long a store held back (see holdStores) is left before it
// is asked again: long enough that a store that does not answer costs a sweep
// one question, not one a repository, and short enough that the service's
// next tick finds it asked.
const holdAgain = 2 * time.Minute

// holdStores keeps runs and jobs back from each store that neither said at
// this start whether it holds them on the second nor has a record that says,
// until it answers, and so with the measurements of a reshape it did not say
// the shape of. Sent the second or the instant, or either shape, on a guess,
// such a store doubles every one read again, which on the Action's new state
// file is a month of runs: held back, they are refused, the family stays
// unmarked, and they are read again once the store has said.
func holdStores(sinks []sink.Sink, undecided map[string][]string,
	ask func(store string) func(context.Context) (sink.Decision, error), why map[string]error, log *slog.Logger,
) {
	for _, s := range sinks {
		settled, ok := s.(*sink.Settled)
		if !ok {
			continue
		}
		held := undecided[s.Name()]
		if len(held) == 0 {
			continue
		}
		settled.Hold(held, ask(s.Name()), holdAgain, why[s.Name()])
		log.Warn("this store did not say whether it holds these on the second or in an earlier shape, and nothing "+
			"on record does: they are held back from it until it answers, and read again then",
			"sink", s.Name(), "measurements", strings.Join(held, ","), "err", why[s.Name()])
	}
}

// askAgain asks one store what the start asked it about each move and each
// reshape, within the time the start gave it.
func askAgain(cfg *config.Config) func(store string) func(context.Context) (sink.Decision, error) {
	return func(store string) func(context.Context) (sink.Decision, error) {
		return func(ctx context.Context) (sink.Decision, error) {
			ctx, cancel := context.WithTimeout(ctx, storeQuestionTimeout)
			defer cancel()
			// The store is held only when no record settles its moves and
			// reshapes, which an empty record answers the same, and the
			// runner's own is not read from a writer's goroutine.
			in := migrate.Input{Config: cfg, State: &run.State{}, Release: version, Now: time.Now()}
			moved, old, err := in.AskInstants(ctx, store)
			if err != nil {
				return sink.Decision{}, err
			}
			return sink.Decision{Moved: func(measurement string) bool { return moved[measurement] }, Old: old}, nil
		}
	}
}

// holdLedgerAndOpenState takes the write ledger for the run, when it keeps
// one, and then reads the state file: in that order, so that a -once that
// waited for the one before it starts from the marks, the cache file and the
// ledger that one left, and runs only what is still due. It reports whether
// the run goes on; when it does not, any exit it needed has been taken.
func holdLedgerAndOpenState(ctx context.Context, cfg *config.Config, o *options, logger *slog.Logger,
	stderr io.Writer,
) (ledgerLock *run.Lock, keep bool, state *run.State, goOn bool) {
	ledgerLock, keep, err := holdLedger(ctx, cfg, o.ledgerHolder(), onceWait(cfg, o), logger)
	if busy, ok := errors.AsType[*ledgerBusyError](err); ok {
		// Nothing is lost by ending here: what is due now is still due at
		// the next start, which a schedule makes soon.
		//#nosec G706 -- fixed text, this configuration's own lock path, and the holder another ghchronicle wrote there
		logger.Warn(busy.Error(), "holder", busy.held.Holder.String(), "lock", busy.held.Path,
			"waited", busy.waited.Round(time.Second).String())
		return nil, false, nil, false
	}
	if err != nil {
		// A stop asked for while it waited is a clean exit, as for the
		// service waiting for the state file.
		if ctx.Err() == nil {
			fatal(stderr, err)
		}
		return nil, false, nil, false
	}
	if state, err = openState(cfg, o); err != nil {
		_ = ledgerLock.Release()
		fatal(stderr, err)
		return nil, false, nil, false
	}
	return ledgerLock, keep, state, true
}

// openState is the state file this run reads, once the command line is held
// to the configuration, which is what a run needs before it builds a sink.
//
// A backfill of a family the configuration switches off is refused here,
// before the start asks GitHub or the stores anything about migrations or
// applies one, since the walk would read none of it. A run that writes to the
// stores refuses a state file it cannot read, which is where a migration
// records the history it still owes them (see run.OpenState); a card-only run
// writes to none and saves nothing, so it reads what it can as every release
// did.
func openState(cfg *config.Config, o *options) (*run.State, error) {
	if err := walkable(cfg, o.only); err != nil {
		return nil, err
	}
	if o.cardOnly && o.card != "" {
		return run.LoadState(cfg.StateFile), nil
	}
	return run.OpenState(cfg.StateFile)
}

// oneShot says the run ends after what it was asked to do rather than
// serving. Such a run starts no exporter, since it would serve nobody and its
// port collides with the one a long-running instance holds, and it does not
// hold the state file: the push sinks still all run.
func (o *options) oneShot() bool {
	return o.once || o.backfill || o.card != "" || o.migrate
}

// ledgerHolder is who the run holds the write ledger as, empty for a run that
// keeps none: see holdLedger.
//
// The service and a sweep that writes to the stores, a -once or a card with
// sinks, keep it, saving it on their way out so that the next run sends only
// what changed. A backfill holds it too, writing everything it walks, since it
// is how a store that lacks rows is filled, and recording what it wrote over:
// see sink.Ledger.WriteThrough. A card-only run writes to no store, and
// -migrate -yes reads again what it cleared and writes it whole, the salt it
// records making every later run's ledger forget that measurement in that
// store.
func (o *options) ledgerHolder() string {
	switch {
	case o.cardOnly, o.migrate:
		return ""
	case o.backfill:
		return run.HeldByBackfill
	case o.oneShot():
		return run.HeldByOneShot
	}
	return run.HeldByService
}

// onceWait is how long a -once waits for another one-shot run holding the
// write ledger before it ends without sweeping, zero for every other run,
// which waits for as long as it takes.
//
// A -once is started again on a schedule, so the one that finds the ledger
// held for longer than the configuration's shortest cadence has nothing to
// wait for that the next start does not run, and one that waited for ever
// behind a run that hung would be joined by another at every start.
func onceWait(cfg *config.Config, o *options) time.Duration {
	if o.ledgerHolder() != run.HeldByOneShot {
		return 0
	}
	var shortest time.Duration
	for _, family := range config.Families() {
		if every, on := cfg.Interval(family); on && every > 0 && (shortest == 0 || every < shortest) {
			shortest = every
		}
	}
	if shortest == 0 {
		return time.Hour
	}
	return shortest
}

// needsNoToken says whether the run asked for can do without a GitHub token:
// the runs that report on a configuration or on its stores ask GitHub nothing
// they cannot do without, and -migrate, which asks for the repository list,
// says in its plan what it could not compare when there is no token.
func (o *options) needsNoToken() bool {
	return o.backfillStatus || o.publishDashboard || o.uninstall != "" || o.migrate
}

// loadEnvFile reads the credentials file -env-file names, or the one
// GHCHRONICLE_ENV_FILE names without it, into the process's environment, and
// returns what is worth a warning once there is a logger to give it. Before
// -setup too, which offers what the environment holds as its answers.
func loadEnvFile(path string) ([]string, error) {
	if path == "" {
		path = os.Getenv(config.EnvFileVariable)
	}
	if path == "" {
		return nil, nil
	}
	warnings, err := config.LoadEnvFile(path, os.LookupEnv, os.Setenv)
	if err != nil {
		return warnings, fmt.Errorf("the credentials file: %w", err)
	}
	return warnings, nil
}

// readCommandLine parses args and answers the flags that print and stop. It
// reports whether the run goes on; when it does not, any exit it needed has
// been taken.
func readCommandLine(args []string, stdout, stderr io.Writer) (options, bool) {
	// Before every command, -version included: a frozen build that fell back
	// to the wall clock would pass its suite on three clocks again.
	if frozen.err != nil {
		fmt.Fprintln(stderr, "ghchronicle:", frozen.err)
		exitProcess(2)
		return options{}, false
	}
	o, err := parseFlags(args, stderr)
	if err != nil {
		// What flag.ExitOnError does: help asked for is a success, anything
		// else the flag package could not read is a 2.
		if errors.Is(err, flag.ErrHelp) {
			exitProcess(0)
		} else {
			exitProcess(2)
		}
		return o, false
	}
	return o, !printOnly(&o, stdout)
}

// sweepRunner is the runner execute sweeps with: newRunner's, holding the
// state openState read and telling the ledger each sweep's instant, which is
// the runner's own clock and so a frozen build's instant.
func sweepRunner(cfg *config.Config, api *ghapi.Client, sinks []sink.Sink, ledger *sink.Ledger,
	state *run.State, logger *slog.Logger, o *options,
) *run.Runner {
	runner := newRunner(cfg, api, sinks, logger, o)
	runner.State = state
	if o.backfill {
		// Before anything is written: see options.ledgerHolder.
		ledger.WriteThrough()
	}
	runner.OnSweep = ledger.BeginSweep
	runner.Refill, runner.RefillEveryStart = ledgerForgot(cfg, ledger, o.oneShot())
	return runner
}

// newRunner is the sweep scheduler for the run the command line asked for,
// with no state: execute hands it the one openState read.
func newRunner(cfg *config.Config, api *ghapi.Client, sinks []sink.Sink,
	logger *slog.Logger, o *options,
) *run.Runner {
	return &run.Runner{
		Cfg: cfg, API: api, Sinks: sinks, Log: logger, Now: sweepClock(),
		// Every kind of run reads it, and every kind but a card-only one and
		// a backfill writes it back: see run.Runner's CacheFile.
		CacheFile: cfg.CacheFile(),
		// Only the in-memory exporter needs it, and only when it will serve:
		// a push sink has already delivered what it collected, and -once
		// starts no exporter to fill. What -once does not do is collect every
		// family: a family that is not due is skipped there as in any sweep,
		// which is why a card asks for Card below rather than riding on this.
		Prime: cfg.Sinks.Prometheus != nil && !cfg.Sinks.Prometheus.NoPrime && !o.once && o.card == "",
		// A backfill runs every family whatever the state says, because that
		// is the whole point of asking for one.
		Backfill: o.backfill,
		// A card is drawn from one sweep, so that sweep runs every family
		// whatever the state says; and when it feeds nothing but the card it
		// leaves the state file alone. See run.Runner's Card and CardOnly.
		Card:     o.card != "",
		CardOnly: o.card != "" && o.cardOnly,
	}
}

// printOnly answers the flags that print something and exit, and reports
// whether one of them was given, so that nothing else runs after it.
func printOnly(o *options, stdout io.Writer) bool {
	switch {
	case o.showVer:
		fmt.Fprintln(stdout, buildLine())
	case o.layouts:
		printLayouts(stdout)
	case o.groups:
		printGroups(stdout)
	default:
		return false
	}
	return true
}

// printLayouts lists the card layouts and the fields each one draws by default.
func printLayouts(w io.Writer) {
	for _, l := range render.Layouts() {
		fmt.Fprintf(w, "%-18s %-10s %s\n", l.Name, l.Family, l.Description)
		fmt.Fprintf(w, "%-18s %-10s %s\n", "", "", layoutWidth(l))
		fmt.Fprintf(w, "%-18s %-10s default: %s\n", "", "", strings.Join(l.Fields, ", "))
	}
	fmt.Fprintln(w, "fields:", strings.Join(render.Fields(), ", "))
}

// layoutWidth is the width line -card-layouts prints under a layout, which is
// what a reader needs before -card-width is any use to him: the width he gets
// if he says nothing, and the two ends of what the layout accepts.
func layoutWidth(l render.Layout) string {
	if l.Width == 0 {
		return "width: follows its content"
	}
	return fmt.Sprintf("width: %d, from %d to %d", l.Width, l.MinWidth, l.MaxWidth)
}

// printGroups lists the metric groups and the families in each, so the
// authoritative list is the binary and the documentation never has to repeat
// thirty-two names.
//
// It takes a writer rather than printing to standard output directly, because
// a list nothing can read back is a list nothing can test.
func printGroups(w io.Writer) {
	for _, group := range config.Groups() {
		fmt.Fprintf(w, "%-11s %s\n", group, config.GroupDescription(group))
		fmt.Fprintf(w, "%-11s %s\n", "", strings.Join(config.FamiliesIn(group), ", "))
	}
}

// logSelection says once, at start-up, which groups this run collects for.
//
// It names groups and not dashboard sections. A family feeds several sections
// and a section is fed by several families, so "Security will not render"
// would be false while repo still fills three of its panels; the prose in
// docs/configuration.md can say "some panels" honestly, and a log attribute
// cannot.
// A default start gains no line at all.
func logSelection(cfg *config.Config, logger *slog.Logger) {
	on, off, narrowed := cfg.Selection()
	if !narrowed {
		return
	}
	families := config.Families()
	running := 0
	for _, name := range families {
		if _, enabled := cfg.Interval(name); enabled {
			running++
		}
	}
	logger.Info("metric groups selected",
		"on", strings.Join(on, ","),
		"off", strings.Join(off, ","),
		"families", fmt.Sprintf("%d of %d", running, len(families)),
		"note", "the dashboards are generated for the full set of metrics; "+
			"the panels fed by a group that is off will fail, which is expected, see docs/configuration.md")
}

// newAPI is the GitHub client the whole run shares.
//
// The brake lives in the client because that is the only place that sees every
// request. One repository's workflow runs can be a thousand of them, and a
// brake checked between repositories is never reached in time. A backfill
// waits for the window; a sweep refuses and moves on.
func newAPI(cfg *config.Config, backfill bool, logger *slog.Logger) *ghapi.Client {
	api := ghapi.New(cfg.GitHub.Token, cfg.GitHub.HTTPTimeout())
	api.SetBaseURL(cfg.GitHub.BaseURL)
	api.SetReserve(cfg.GitHub.ReserveRate, backfill)
	api.OnWait = func(bucket string, d time.Duration) {
		logger.Info("budget spent, waiting for the window to reset",
			"bucket", bucket, "wait", d.Round(time.Second).String())
	}
	return api
}

// beforeConfig is what comes before the configuration is read: the
// credentials file its ${VAR} are filled from, and the modes that run without
// one. It returns the warnings for the logger the configuration makes, and
// whether the run goes on to read it.
//
// Only -setup runs without one so far, and its whole reason is that: the
// ordinary time to run it is when there is no configuration yet, so loading
// one first would refuse the very case it exists for.
func beforeConfig(o options, stdout, stderr io.Writer) ([]string, bool) {
	warnings, err := loadEnvFile(o.envFile)
	if err != nil {
		fatal(stderr, err)
		return nil, false
	}
	if !o.setup {
		return warnings, true
	}
	if err = setupFrom(context.Background(), o, os.Stdin, stdout); err != nil {
		fatal(stderr, err)
	}
	return nil, false
}

// withCard adds the thing that draws the SVG to the destinations, when one
// was asked for.
//
// One sweep, one SVG. This is the shape a GitHub Action wants: run it on a
// schedule, commit the file into a profile README, and the card is drawn from
// the same points the databases get rather than from a second pass over the
// API.
func withCard(cfg *config.Config, o options, sinks []sink.Sink) (*render.Accumulator, []sink.Sink) {
	if o.card == "" {
		return nil, sinks
	}
	accumulator := render.NewAccumulator(cfg.Targets.User)
	if o.cardOnly {
		// Nothing else runs, so a card can be produced with no database
		// configured at all.
		return accumulator, []sink.Sink{accumulator}
	}
	return accumulator, append(sinks, accumulator)
}

// reported runs the flags that answer a question and return, and says whether
// one of them did.
//
// Together rather than as two branches of execute, which each new one would
// grow by two: they have the same shape, they write to stdout, and the run
// ends after them.
func reported(ctx context.Context, o options, cfg *config.Config,
	api *ghapi.Client, stdout, stderr io.Writer,
) bool {
	var err error
	switch {
	case o.backfillStatus:
		// This run asks GitHub nothing: it reads the file a backfill leaves
		// behind and prints it.
		err = reportBackfill(cfg, o.path, stdout, now())
	case o.publishDashboard:
		// This one asks GitHub nothing either. It talks to Grafana instead.
		err = publishDashboards(ctx, cfg, stdout)
	case o.uninstall != "":
		// Nor this one, which takes away rather than collects.
		err = uninstall(ctx, cfg, o.uninstall, o.yes, stdout)
	case o.migrate && !o.yes:
		// This one asks GitHub for the repository list and, through
		// followRenames, what each old name and each name of somebody
		// else's repository the stores hold is now, and the stores what
		// they hold. With -yes it changes them, which takes the sinks and is
		// not a report.
		err = migratePlan(ctx, cfg, api, o.path, stdout, time.Now())
	case o.list:
		err = listRepositories(ctx, api, cfg, stdout)
	default:
		return false
	}
	if err != nil {
		fatal(stderr, err)
	}
	return true
}

// listRepositories prints what a sweep would collect and collects nothing.
// retryLimit is how many passes a backfill will make in one run.
//
// A backstop and not a tuning knob: what actually stops a retrying backfill is
// a pass that records nothing new, and that catches the case worth catching,
// which is an obstacle no amount of waiting clears. This is here so that a
// walk which creeps forward by one repository a pass cannot run for a week
// unattended.
const retryLimit = 10

// verdict is what to do after a backfill pass.
type verdict int

const (
	// stop: the walk covered everything, or it was stopped, or going back was
	// never asked for.
	stop verdict = iota
	// stuck: the pass recorded nothing new, so waiting will not help.
	stuck
	// atLimit: there is work left and passes have run out.
	atLimit
	// again: wait, then go back for what is left.
	again
)

// afterPass decides what a backfill does once a pass has ended.
//
// A function of its own, and of four plain values, because this is the whole
// of the thinking: the loop around it only waits. stopped is a run that was
// asked to end, left is the families the checkpoint still does not hold,
// retry is what the reader asked for, and gained says the pass recorded
// something it had not before.
//
// It decides by what the checkpoint gained rather than by the errors the pass
// reported. Sorting errors into the transient and the permanent means a list
// that is wrong the moment GitHub answers something new; "did this pass record
// anything" needs no list and answers the question that matters, which is
// whether coming back has any chance of helping.
func afterPass(stopped bool, left []string, retry time.Duration, gained bool, passes int) verdict {
	switch {
	case stopped || len(left) == 0 || retry <= 0:
		return stop
	case !gained:
		return stuck
	case passes >= retryLimit:
		return atLimit
	default:
		return again
	}
}

// walkUntilDoneOrStuck runs the walk, and for as long as retry asks, goes back
// for whatever a pass left behind.
//
// A pass can end with families left and no error at all: a family truncated by
// a secondary rate limit is handed back as a pass, and one that failed on every
// repository is deliberately left unmarked. Both are usually a bad few minutes
// at the other end rather than anything about this account, and the checkpoint
// makes going back cheap, because a resume walks only what it does not already
// hold.
func walkUntilDoneOrStuck(ctx context.Context, runner *run.Runner,
	retry time.Duration, logger *slog.Logger,
) error {
	for passes := 1; ; passes++ {
		families, repos := runner.Progress.Recorded()
		if err := runner.Once(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		left := runner.Progress.Unfinished()
		after, afterRepos := runner.Progress.Recorded()
		gained := after != families || afterRepos != repos
		switch afterPass(ctx.Err() != nil, left, retry, gained, passes) {
		case stop:
			return nil
		case stuck:
			logger.Info("this pass recorded nothing new, so waiting will not help; not going back again",
				"families_left", strings.Join(left, ","), "passes", passes)
			return nil
		case atLimit:
			logger.Warn("stopping after the pass limit, with families still left",
				"families_left", strings.Join(left, ","), "passes", passes,
				"resume", "run the same command again")
			return nil
		case again:
		}
		logger.Info("waiting before going back for the families this pass left",
			"families_left", strings.Join(left, ","), "waiting", retry.String(), "pass", passes+1)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
		// The pass just run marked the families it collected, so without this
		// the next one honors those cadences and skips the family it came
		// back for.
		runner.PrimeAgain()
	}
}

// reportBackfill prints how far the backfill in progress has got.
//
// It reads the checkpoint and nothing else: no request, no sink, no write, and
// no checkpoint created for a walk nobody is running. The file was always
// meant to be read, and until this existed reading it meant knowing the path
// and parsing JSON by hand.
//
// Success either way. "There is no backfill in progress" is an answer, and a
// status command that exits non-zero for an ordinary state is one nobody can
// put in a script.
func reportBackfill(cfg *config.Config, configPath string, stdout io.Writer, now time.Time) error {
	path := cfg.BackfillProgressFile()
	progress, inProgress, err := run.ReadProgress(path)
	if err != nil {
		return err
	}
	if !inProgress {
		fmt.Fprintln(stdout, "no backfill in progress")
		fmt.Fprintf(stdout, "  the checkpoint one leaves behind is not there: %s\n", shownPath(path))
	} else {
		fmt.Fprintln(stdout, "backfill in progress")
		reportWalk(progress, path, config.CommandLine(configPath, resumeFlags(cfg, progress.Scope)...), stdout, now)
	}
	// The refill of a migration keeps a checkpoint of its own, and is said
	// only when there is one: most runs never have a refill to make.
	path = cfg.RefillProgressFile()
	if progress, inProgress, err = run.ReadProgress(path); err != nil || !inProgress {
		return err
	}
	fmt.Fprintln(stdout, "refill in progress, reading back what a migration cleared")
	fmt.Fprintf(stdout, "  writing      %s\n", writtenBy(progress.Scope.Measurements))
	reportWalk(progress, path, config.CommandLine(configPath, flagMigrate, flagYes)+
		", or the next start under migrate: auto", stdout, now)
	return nil
}

// reportWalk is the lines a checkpoint says about its walk.
func reportWalk(progress *run.Progress, path, resume string, stdout io.Writer, now time.Time) {
	left := progress.Unfinished()
	families, inFlight, repos := progress.Where()
	fmt.Fprintf(stdout, "  started      %s (%s ago)\n",
		progress.Started.Format(time.RFC3339), since(progress.Started, now))
	fmt.Fprintf(stdout, "  last written %s ago\n", since(progress.Updated, now))
	fmt.Fprintf(stdout, "  families     %d of %d complete\n", families, len(progress.Scope.Families))
	if inFlight != "" {
		fmt.Fprintf(stdout, "  in flight    %s, %d repositories written\n", inFlight, repos)
	}
	if len(left) > 0 {
		fmt.Fprintf(stdout, "  left         %s\n", strings.Join(left, ", "))
	}
	fmt.Fprintf(stdout, "  written by   %s\n", progress.WrittenBy)
	fmt.Fprintf(stdout, "  checkpoint   %s\n", path)
	fmt.Fprintf(stdout, "  resume       %s\n", resume)
}

// resumeFlags is what resumes a backfill's checkpoint: -backfill, and what
// the walk was asked for that the configuration alone does not ask, since a
// resume under anything else is refused as another walk.
func resumeFlags(cfg *config.Config, scope run.Scope) []string {
	flags := []string{"-backfill"}
	if scope.Since != strings.TrimSpace(cfg.Backfill.Since) && scope.Since != "" {
		flags = append(flags, "-backfill-since", scope.Since)
	}
	if every := run.ScopeOf(cfg, "").Families; !slices.Equal(scope.Families, every) &&
		len(scope.Families) > 0 && len(scope.Families) < len(every) {
		flags = append(flags, "-families", strings.Join(scope.Families, ","))
	}
	return flags
}

// writtenBy names what a refill writes where.
func writtenBy(measurements map[string][]string) string {
	parts := make([]string, 0, len(measurements))
	for _, store := range slices.Sorted(maps.Keys(measurements)) {
		parts = append(parts, strings.Join(measurements[store], ",")+" to "+store)
	}
	return quotedList(parts)
}

// since is how long ago an instant was, rounded to the second, and never
// negative: a clock that moved backwards is not worth reporting as the future.
func since(then, now time.Time) time.Duration {
	d := now.Sub(then).Round(time.Second)
	if d < 0 {
		return 0
	}
	return d
}

// shownPath names the file, or says there is none to name: a configuration
// with no state file keeps no checkpoint, and "" in a sentence reads as a bug.
func shownPath(path string) string {
	if path == "" {
		return "there is none, because this configuration sets no state_file"
	}
	return path
}

// listRepositories prints what a sweep collects, one repository a line, and
// then the archived repositories the filter sets aside. A sweep still writes
// two rows for each of those, the date it was archived and its lifetime
// totals, which is where the account's stars and forks count it, and a
// backfill collects the rest of it.
func listRepositories(ctx context.Context, api *ghapi.Client, cfg *config.Config, stdout io.Writer) error {
	// The former names a sweep found are read from the state file, which
	// this only reads, so an exclude entry naming one lists what a sweep
	// collects.
	filter := run.DiscoveryFilter(cfg, false)
	filter.Former = run.LoadState(cfg.StateFile).Former()
	found, err := collect.Discover(ctx, api, filter)
	if err != nil {
		return err
	}
	for _, r := range found.Repos {
		fmt.Fprintln(stdout, r.FullName)
	}
	for _, r := range found.Archived {
		fmt.Fprintln(stdout, r.FullName, "(archived: its archive date and lifetime totals; a backfill collects the rest)")
	}
	return nil
}

// runBackfill reaches as far back as each surface allows. The bound is the one
// asked for on the command line, or the configured one, or none at all, in
// which case it stops where the API does.
//
// A sweep cut short by a signal is not a failure: what it reached is written,
// the checkpoint keeps the repositories it had already delivered, and the log
// says where it stopped. Running the same command again carries on from there.
func runBackfill(ctx context.Context, runner *run.Runner, cfg *config.Config,
	accumulator *render.Accumulator, o *options, logger *slog.Logger,
) error {
	runner.Prime = true
	files, err := planCards(accumulator, o)
	if err != nil {
		return err
	}
	bound := cfg.Backfill.Since
	if o.since != "" {
		bound = o.since
	}
	runner.BackfillSince, err = config.Backfill{Since: bound}.SinceTime(now())
	if err != nil {
		return err
	}
	scope := run.ScopeOf(cfg, bound)
	if o.only != nil {
		// walkable has refused a family this configuration switches off,
		// before the start: see execute.
		runner.Only, scope = set(o.only), scope.Narrowed(o.only, nil)
		logger.Info("backfill of some families only", "families", strings.Join(o.only, ","))
	}
	// Opened before anything is collected, because the one thing it can say is
	// that this walk must not be resumed, and a refusal is only worth
	// something before the quota is spent. The bound goes in as it was
	// spelled, not as it just resolved: see run.Scope.
	if runner.Progress, err = run.OpenProgress(cfg.BackfillProgressFile(), version, scope, now()); err != nil {
		return err
	}
	if runner.BackfillSince.IsZero() {
		logger.Info("backfill has no lower bound; it stops where the API does")
	} else {
		logger.Info("backfill bounded", "since", runner.BackfillSince.Format("2006-01-02"))
	}
	logger.Info("backfill starting, this reaches as far back as GitHub allows and may take a while",
		"checkpoint", runner.Progress.Path())
	// Its own name: reusing err here is a re-assignment one linter wants
	// written as a declaration and another reads as shadowing the one above.
	if walked := walkUntilDoneOrStuck(ctx, runner, o.retry, logger); walked != nil {
		return walked
	}
	logger.Info("backfill finished")
	// A backfill asked for a card draws it from what the backfill collected,
	// the same way a sweep does, and a backfill cut short by a signal draws it
	// from what it reached: its points have been written, and a card is a
	// picture of those points.
	//
	// A resumed one is the case where that sentence needs saying out loud. The
	// accumulator is a sink, so it holds what this process collected and not
	// what the process before it did: the families the first half finished are
	// skipped, and the card is drawn without them. Said rather than refused,
	// because a partial card is still a picture of real points and the reader
	// is the one who knows whether that will do.
	if o.card != "" && runner.Progress.Resumed() {
		logger.Warn("this card is drawn from the part of the walk this process did; "+
			"the families the walk it resumes had already finished are not in it",
			"complete_before_this_process", len(runner.Progress.Complete))
	}
	return writeCards(accumulator, files, o, logger)
}

// set is a list as a set.
func set(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// walkable refuses a family -families names that this configuration switches
// off. A backfill runs only what the configuration collects, so such a family
// would be walked as nothing and the backfill would end at once, complete,
// having read none of it.
func walkable(cfg *config.Config, families []string) error {
	for _, f := range families {
		if _, enabled := cfg.Interval(f); !enabled {
			return fmt.Errorf("-families: this configuration switches %s off, so a backfill would read none of it; "+
				"give it a cadence under every.families to walk it", f)
		}
	}
	return nil
}

// runSweep runs one sweep and, when one was asked for, draws the card from
// what that sweep collected. Under -card-theme both that is the light card at
// -card and the dark one beside it with _dark before the extension, both from
// the one sweep, so the two can never disagree about the moment they show.
func runSweep(ctx context.Context, runner *run.Runner, accumulator *render.Accumulator,
	o *options, logger *slog.Logger,
) error {
	files, err := planCards(accumulator, o)
	if err != nil {
		return err
	}
	if sweepErr := runner.Once(ctx); sweepErr != nil {
		return sweepErr
	}
	return writeCards(accumulator, files, o, logger)
}

// planCards settles the files a run writes before it collects anything, and
// returns none for a run that was not asked for a card. Checked this early
// because a typo in the theme, the motion or a field found after the sweep
// has already spent the rate limit; see checkCardFiles.
func planCards(accumulator *render.Accumulator, o *options) ([]cardFile, error) {
	if accumulator == nil {
		return nil, nil
	}
	files := cardFiles(o.card, o.theme)
	if err := checkCardFiles(o, files); err != nil {
		return nil, err
	}
	return files, nil
}

// writeCards draws every file planCards named from what the run collected, so
// a sweep and a backfill write the same card in the same way: one accumulator,
// the options already checked, and under -card-theme both the light card at
// -card and the dark one beside it.
func writeCards(accumulator *render.Accumulator, files []cardFile,
	o *options, logger *slog.Logger,
) error {
	if accumulator == nil {
		return nil
	}
	built := accumulator.Card()
	for _, f := range files {
		if err := writeCard(f.path, &built, f.opts); err != nil {
			return err
		}
		logger.Info("card written", "path", f.path, "theme", f.theme, "motion", o.motion)
	}
	return nil
}

// splitFields turns the comma-separated -card-fields flag into the trimmed
// field names render.Options takes; empty stays nil so the layout's default
// applies.
func splitFields(fields string) []string {
	if fields == "" {
		return nil
	}
	out := strings.Split(fields, ",")
	for i := range out {
		out[i] = strings.TrimSpace(out[i])
	}
	return out
}

// checkCardFiles settles each file's options and renders a placeholder card
// with them before the sweep, because a typo in the theme, the motion or a
// field found after the sweep has already spent the rate limit on a card that
// was never going to be written. It sets files[i].opts rather than building a
// second value later: the write loop draws with this exact *render.Options,
// never a value cardOptions was asked to build again, so what is checked here
// is what is drawn, not something that merely looks the same today.
func checkCardFiles(o *options, files []cardFile) error {
	for i := range files {
		files[i].opts = cardOptions(o, files[i].theme)
		if _, err := render.SVG(&render.Card{Login: "check"}, files[i].opts); err != nil {
			return err
		}
	}
	return nil
}

// cardFile is one SVG a run writes, the palette it is drawn in, and the
// options it is drawn with. opts starts nil: cardFiles only names the files
// -card-theme asks for, and checkCardFiles fills it in from the one call to
// cardOptions that both the placeholder check and the later write read from,
// so the two can never draw from different options.
type cardFile struct {
	path, theme string
	opts        *render.Options
}

// cardFiles is what -card-theme asks for: one file, or under both the light
// card at the path given and the dark one beside it with _dark before the
// extension, from the same sweep.
func cardFiles(path, theme string) []cardFile {
	if theme != "both" {
		return []cardFile{{path: path, theme: theme}}
	}
	ext := filepath.Ext(path)
	return []cardFile{
		{path: path, theme: "light"},
		{path: strings.TrimSuffix(path, ext) + "_dark" + ext, theme: "dark"},
	}
}

// cardOptions turns the command line into the renderer's options for one theme.
func cardOptions(o *options, theme string) *render.Options {
	return &render.Options{
		Theme: theme, Layout: o.layout, Motion: o.motion,
		Fields: splitFields(o.fields), Width: o.width, Speed: &o.speed,
	}
}

// ledgerForgot reports whether no write ledger remembers what the stores hold
// at this start, so that every point is offered to them again: a -once beside
// the service opens none, a backfill writes through its own and holds nothing
// back, `dedupe_file: off`, a store's own `dedupe: false` and the SQL sink of a
// one-shot run (sqlDedupe) keep none for it, and a ledger file that was
// deleted, which is how a wiped store is filled again, reads empty. See
// run.Runner's Refill for what the runner does with it.
//
// everyStart says the answer is the configuration's and not this start's: a
// run that opens no ledger or writes through it, a store that keeps none, and
// sinks none of which can keep one (Loki, OTLP, the exporter, stdout, the
// file) forget at every start alike. Only a ledger this configuration keeps
// that reads empty is news, the deleted file above among it, and the runner
// says so at Info for that one alone: said at every start, it was the one line
// a cron job, the Action and a Docker one-shot printed about a ledger they kept
// none of up to 2.10.0.
func ledgerForgot(cfg *config.Config, ledger *sink.Ledger, oneShot bool) (forgot, everyStart bool) {
	s := cfg.Sinks
	var own []*bool
	if s.Influx != nil {
		own = append(own, s.Influx.Dedupe)
	}
	if s.Telegraf != nil {
		own = append(own, s.Telegraf.Dedupe)
	}
	if s.Graphite != nil {
		own = append(own, s.Graphite.Dedupe)
	}
	if s.SQL != nil {
		own = append(own, sqlDedupe(s.SQL, oneShot))
	}
	if s.Postgres != nil {
		own = append(own, s.Postgres.Dedupe)
	}
	if s.Elasticsearch != nil {
		own = append(own, s.Elasticsearch.Dedupe)
	}
	for _, on := range own {
		if !config.Enabled(on) {
			return true, true
		}
	}
	switch {
	case ledger == nil, ledger.WritesThrough():
		return true, true
	case ledger.Len() > 0:
		return false, false
	case len(own) == 0:
		return true, true
	default:
		return true, false
	}
}

// sqlDedupe is whether the SQL sink keeps the write ledger: as its own
// setting says, which by default is on, except in a run that ends with its
// sweep, where only `dedupe: true` set in so many words keeps it.
//
// The SQL sink's write is done once the statements are in the file or on
// standard output, and nothing tells it whether they were ever loaded: psql
// reading a -once through a pipe goes on past a statement it refused, and a
// file can rotate away before whatever loads it has. Recorded as taken, a row
// of a past day was then held back from the next -once for good, where up to
// 2.10.0 the next one sent it again and PostgreSQL took it as the same row.
// What the ledger spares a -once is InfluxDB 3 Core's files, which a SQL load
// does not make. The service keeps it, as it always has.
func sqlDedupe(q *config.SQLSink, oneShot bool) *bool {
	if oneShot && q.Dedupe == nil {
		off := false
		return &off
	}
	return q.Dedupe
}

// lokiLookbacks is how far back each Loki stream looks, for the families this
// configuration runs; a family that is off writes nothing to look for. Every
// line is dated at a moment only the next pass of its family can see: a
// release at its publication, first seen by the repo pass after it, a fork at
// its creation by the forks pass twelve hours on. One that happened just
// after a pass read it is a cadence old when the next pass writes, plus
// however late that pass runs, and max_age alone left it out, every later
// pass seeing it only older: up to 2.8.1 at the defaults, eleven forks in
// twelve. So a stream looks back its family's cadence plus max_age, which lets
// a pass be as late as the sink lets any entry be.
func lokiLookbacks(cfg *config.Config, maxAge time.Duration) map[string]time.Duration {
	out := map[string]time.Duration{}
	for _, s := range sink.LokiStreams() {
		if every, ok := cfg.Interval(s.Family); ok {
			out[s.Kind] = every + maxAge
		}
	}
	return out
}

// holdLedger takes the write ledger for a run that holds it as kind, and says
// whether the run keeps it.
//
// One process at a time keeps a ledger file. Each loads it when it starts and
// saves the whole of it when it ends, so two beside each other would each put
// back what it loaded, which only costs rewrites, and the order they wrote in
// could leave the file saying a row went out at one value where the store holds
// the other: a -once that read an alert open wrote it after one that read it
// fixed, the ledger recording fixed, and every later run offering fixed and
// holding it back, for a row of a past day for ever. A backfill that kept none
// beside a -once was the same: a value it read before the -once wrote over it
// at a newer one, and the ledger saying the newer.
//
// So a -once waits for a -once before it, which on a schedule is one that ran
// past the next start, up to wait, past which it ends with a *ledgerBusyError; it
// does not wait for a backfill, which runs for hours, and ends at once. A
// backfill waits for a -once, and a service for either. Beside a service,
// which keeps its ledger for as long as it runs, a -once or a backfill keeps
// none and writes every row it offers, as both did up to 2.10.0.
//
// A lock file that cannot be made at all is said, and the ledger kept, as
// holdStateFile does for the service: refused, a directory that takes no lock
// would have cost the service its ledger.
func holdLedger(ctx context.Context, cfg *config.Config, kind string, wait time.Duration, logger *slog.Logger,
) (*run.Lock, bool, error) {
	path := cfg.LedgerLockFile()
	if kind == "" || path == "" {
		return nil, false, nil
	}
	var waitingSince time.Time
	for {
		lock, err := run.TakeLock(path, kind, version, time.Now())
		if err == nil {
			return lock, true, nil
		}
		held, isHeld := run.IsHeld(err)
		switch {
		case !isHeld:
			logger.Warn("the write ledger cannot be locked, so a -once beside this run could save it over this one's",
				"lock", path, "err", err)
			return nil, true, nil
		case held.Holder.Run == run.HeldByService && kind != run.HeldByService:
			logger.Warn("a ghchronicle service keeps this write ledger, so this run keeps none and writes every row "+
				"it offers", "holder", held.Holder.String(), "lock", held.Path)
			return nil, false, nil
		case held.Holder.Run == run.HeldByBackfill && kind == run.HeldByOneShot:
			return nil, false, &ledgerBusyError{held: held, backfill: true}
		case waitingSince.IsZero():
			logger.Info("waiting for the run holding the write ledger to finish", "holder", held.Holder.String(),
				"lock", held.Path)
			waitingSince = time.Now()
		case wait > 0 && time.Since(waitingSince) >= wait:
			return nil, false, &ledgerBusyError{held: held, waited: time.Since(waitingSince)}
		}
		pause := lockPoll
		if wait > 0 {
			pause = min(pause, wait)
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// ledgerBusyError is a -once that ends without sweeping because another run holds
// the write ledger: a backfill, or a one-shot run still holding it past the
// -once's wait.
type ledgerBusyError struct {
	held     *run.HeldError
	waited   time.Duration
	backfill bool
}

func (e *ledgerBusyError) Error() string {
	if e.backfill {
		return "a backfill holds the write ledger, so this run sweeps nothing: the first start after it ends runs " +
			"what is due"
	}
	return "another run still holds the write ledger, so this run sweeps nothing: the next start runs what is due"
}

// buildSinks builds the configured sinks, and hands back the write ledger they
// share, nil when this run opens none. keep is holdLedger's answer.
func buildSinks(cfg *config.Config, log *slog.Logger, oneShot, keep bool) ([]sink.Sink, *sink.Ledger, error) {
	var out []sink.Sink

	// One ledger, shared by the stores that keep history. It answers per sink
	// and records only what its sink took, so a destination that was down is
	// sent whatever a later pass offers again, which is what a family whose
	// rows it refused reads again: see run.Runner.taken.
	// A -once keeps it as the service does, and saves it on its way out: on a
	// schedule it offers the same history every run. A backfill keeps it
	// writing through, and a card-only run and -migrate -yes open none: see
	// options.ledgerHolder.
	var ledger *sink.Ledger
	if keep && cfg.Sinks.DedupeFile != "off" {
		ledger = sink.LoadLedger(cfg.Sinks.DedupeFile, cfg.Sinks.DedupeAge(), 0)
		log.Debug("loaded the written-points ledger",
			"file", cfg.Sinks.DedupeFile, "points", ledger.Len())
	}
	// dedupe returns the ledger a sink should use: its own setting, defaulting
	// to on, and nil when the ledger is off altogether.
	dedupe := func(enabled *bool) *sink.Ledger {
		if !config.Enabled(enabled) {
			return nil
		}
		return ledger
	}
	if i := cfg.Sinks.Influx; i != nil {
		influx := sink.NewInflux(i.URL, i.Token, i.Org, i.Bucket, i.Batch, cfg.GitHub.HTTPTimeout())
		influx.Exclude = map[string]bool{}
		for _, m := range i.Exclude {
			influx.Exclude[m] = true
		}
		influx.OnReject = func(line string) {
			log.Error("influxdb rejected a line as unparseable", "line", line)
		}
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(influx, dedupe(i.Dedupe)), nil)))
	}
	if o := cfg.Sinks.OTLP; o != nil {
		otlp := sink.NewOTLP(o.Endpoint, o.Service, o.Headers, o.Raw, o.Batch, cfg.GitHub.HTTPTimeout())
		otlp.Repeat = o.RepeatEvery()
		otlp.Start()
		out = append(out, otlp)
	}
	if l := cfg.Sinks.Loki; l != nil {
		loki := sink.NewLoki(l.URL, l.TenantID, l.Labels, l.Batch, l.Age(), cfg.GitHub.HTTPTimeout())
		loki.Lookback = lokiLookbacks(cfg, loki.MaxAge)
		out = append(out, loki)
	}
	if f := cfg.Sinks.File; f != nil {
		// A dump keeps nothing an instant could double: it is what the
		// collector found, each item at its own instant. Replayed into a store
		// an earlier release wrote, it waits for that store's -migrate -yes.
		out = append(out, sink.Settle(sink.NewFile(f.Path, f.Format, f.MaxBytes, f.Keep), sink.Moved))
	}
	if p := cfg.Sinks.Prometheus; p != nil && !oneShot {
		exporter := sink.NewProm(p.Listen, p.Path)
		// Started here rather than lazily, so a port already in use is an
		// error at start-up instead of a silently missing exporter.
		if err := exporter.Start(); err != nil {
			return nil, nil, fmt.Errorf("prometheus exporter: %w", err)
		}
		out = append(out, exporter)
	}
	if t := cfg.Sinks.Telegraf; t != nil {
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(
			sink.NewTelegraf(t.URL, t.Username, t.Password, t.Batch, cfg.GitHub.HTTPTimeout()),
			dedupe(t.Dedupe),
		), nil)))
	}
	if g := cfg.Sinks.Graphite; g != nil {
		// A path holds one value a second, so an item's own instant lands
		// where it was; and a path is a node per tag, so Graphite keeps the
		// old shape of every reshape, which its panels read.
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(
			sink.NewGraphite(g.Addr, g.Prefix, g.Batch, cfg.GitHub.HTTPTimeout()),
			dedupe(g.Dedupe),
		), sink.Moved)))
	}
	if s := cfg.Sinks.SQL; s != nil {
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(sink.NewSQL(s.Dialect, s.Path, s.MaxBytes, s.Keep),
			dedupe(sqlDedupe(s, oneShot))), nil)))
	}
	if s := cfg.Sinks.Postgres; s != nil {
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(sink.NewPostgres(s.DSN, s.Batch), dedupe(s.Dedupe)), nil)))
	}
	if e := cfg.Sinks.Elasticsearch; e != nil {
		es := sink.NewElasticsearch(e.URL, e.Prefix, e.Username, e.Password, e.APIKey, e.Batch, cfg.GitHub.HTTPTimeout())
		es.OnReject = func(reason string) {
			log.Error("elasticsearch rejected a document", "reason", reason)
		}
		out = append(out, oldShaped(sink.Settle(sink.OnlyChanged(es, dedupe(e.Dedupe)), nil)))
	}
	if cfg.Sinks.Stdout {
		if cfg.Sinks.StdoutFormat == "json" {
			out = append(out, sink.Settle(sink.NewStdoutJSON(), sink.Moved))
		} else {
			out = append(out, sink.Settle(sink.NewStdout(), sink.Moved))
		}
	}
	return out, ledger, nil
}

// oldShaped is a store that keeps rows as it is built: every measurement a
// reshape made fields of in its old shape, as it is moved to no instant, until
// the plan of the start says otherwise (see shapeStores). A run that makes no
// plan, a card's, writes the shape every store held before the reshape.
func oldShaped(s sink.Sink) sink.Sink {
	if settled, ok := s.(*sink.Settled); ok {
		settled.Shape(migrate.OldShapes())
	}
	return s
}

// writeCard renders the SVG through a temporary file, so a reader watching the
// path in a repository never sees a half-written document.
func writeCard(path string, c *render.Card, opts *render.Options) error {
	svg, err := render.SVG(c, opts)
	if err != nil {
		return err
	}
	return replaceFile(path, svg)
}

// replaceFile writes data next to path and renames it into place. A rename
// within one directory is atomic, so the path holds either the old file or the
// whole new one.
//
// The path is the one -card was given, and it is cleaned before anything is
// written so that it means what it says on every system. Windows resolves a
// `..` before it looks at the disk, while Linux and macOS walk every step and
// fail on one that does not exist; read as written, `out/../card.svg` is the
// card beside out on all three, whether or not out is there.
//
// The temporary file is always a new one. A mode is only asked for when a file
// is created, so one left there readable by everyone would keep its own and
// the rename would carry it over, to a card and to the credentials alike.
func replaceFile(path string, data []byte) error {
	return replaceFileMode(path, data, 0o600)
}

// replaceFileMode is replaceFile for a file that others are meant to read,
// such as a systemd unit, which is why the mode is the caller's. The umask
// still applies, and can only take permissions away.
func replaceFileMode(path string, data []byte, mode os.FileMode) error {
	path = filepath.Clean(path)
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// newLogger is the run's logger, writing to stderr and, when the config names
// a file, to that as well.
func newLogger(l config.Log, stderr io.Writer) (*slog.Logger, io.Closer) {
	out := stderr
	var closer io.Closer
	if l.File != "" {
		// Both, not instead: under systemd the journal is where anyone looks
		// first, and a log file that silently replaced it would be a trap.
		w := sink.NewLogWriter(l.File, l.MaxBytes, l.Keep)
		out, closer = sink.Tee(stderr, w), w
	}

	opts := &slog.HandlerOptions{Level: l.SlogLevel()}
	if l.UsesJSON() {
		return slog.New(slog.NewJSONHandler(out, opts)), closer
	}
	return slog.New(slog.NewTextHandler(out, opts)), closer
}

// fatal reports what stopped the run and exits with 1, leaving the sinks and
// the log file as they are; see exitProcess.
func fatal(stderr io.Writer, err error) {
	fmt.Fprintln(stderr, "ghchronicle:", err)
	exitProcess(1)
}
