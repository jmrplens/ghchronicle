package migrate

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
	"github.com/jmrplens/ghchronicle/v2/internal/run"
)

// reach is how much of a store this binary can see, which decides who answers
// whether it holds an old shape.
type reach int

const (
	// asked: the store answers queries, so it decides.
	asked reach = iota + 1
	// recorded: the store cannot be asked, so the state file's record of the
	// release that first wrote it decides.
	recorded
	// untouched: nothing kept here has an identity a release could change.
	untouched
)

// store is one configured sink as the planner sees it.
type store struct {
	// name is the sink's key in the configuration.
	name  string
	reach reach
	// destination is where the sink points, from the settings that name the
	// store and never a credential; what a StoreRecord is kept against.
	destination string
	// quiet is why a store that is left untouched needs nothing.
	quiet string
	// fresh says the store was never written, as far as this binary can tell
	// without asking it: a SQL file that is not there.
	fresh bool
	// exclude is the measurements this sink is told never to write.
	exclude []string
	// prefix is the first node of every Graphite path.
	prefix string
	// influx is the InfluxDB sink, for the request that removes a copy a
	// server keeps for good.
	influx *config.InfluxSink
	// prunes is how rows a prune names leave a store that keeps rows: a
	// teardown.Pruner, the record of what was written into it, or a note
	// of why they stay.
	prunes prunes
	// pruneNote is why the rows stay, or what records them gone, as a
	// clause.
	pruneNote string
	// reshapes is how a store that keeps rows is rewritten in a Reshape
	// entry's new shape: a teardown.Reshaper, the record of what was written
	// into it, or a note of why it keeps the old shape; reshapeNote says
	// which, as a clause.
	reshapes    prunes
	reshapeNote string
}

// prunes is how a store that keeps rows loses the ones a prune names.
type prunes int

const (
	// byPruner: teardown.Pruner removes them, after a copy.
	byPruner prunes = iota + 1
	// byRecord: the store cannot be asked, and the state file's record of
	// what was written or done there says they are gone.
	byRecord
	// noted: nothing removes them, and the plan says so.
	noted
)

// storesOf is every store the configuration writes, in the order of the
// configuration's own sinks block.
func storesOf(cfg *config.Config) []store {
	s := cfg.Sinks
	var out []store
	if i := s.Influx; i != nil {
		dest := "url=" + normalURL(i.URL)
		if i.Org != "" {
			dest += " org=" + i.Org
		}
		out = append(out, store{
			name: "influxdb", reach: asked,
			destination: dest + " bucket=" + i.Bucket, exclude: i.Exclude, influx: i,
			prunes: byPruner, pruneNote: "InfluxDB 3 sets the table aside and writes back every other row; " +
				"InfluxDB 2 keeps them, since its delete takes a tag predicate but not the existence of another row",
			reshapes: byPruner, reshapeNote: "InfluxDB 3 sets the table aside and writes every row back in the new " +
				"shape; InfluxDB 2 keeps the old shape, since it keeps no copy of a table and cannot rewrite a row",
		})
	}
	if s.Prometheus != nil {
		out = append(out, store{
			name: "prometheus", reach: untouched,
			quiet: "the exporter holds today's values in memory, and this release starts them in its own shape",
		})
	}
	if s.OTLP != nil {
		out = append(out, store{
			name: "otlp", reach: untouched,
			quiet: "it pushes today's values, which this release sends in its own shape",
		})
	}
	if s.Loki != nil {
		out = append(out, store{
			name: "loki", reach: untouched,
			quiet: "a stream is its job, kind and configured labels, and a tag change moves none of them",
		})
	}
	if s.File != nil {
		out = append(out, store{
			name: "file", reach: untouched,
			quiet: "the file is a record of what was written when, and replayed into a store it brings back " +
				"every shape it holds",
		})
	}
	if s.Stdout {
		out = append(out, store{name: "stdout", reach: untouched, quiet: "nothing printed is kept"})
	}
	if t := s.Telegraf; t != nil {
		out = append(out, store{
			name: "telegraf", reach: recorded, destination: "url=" + normalURL(t.URL),
			prunes: byRecord, pruneNote: "the plan prints the statements for the store behind it, and -migrate -yes " +
				"records the operator's word that they were run",
			reshapes: byRecord, reshapeNote: "the plan prints the block for the store behind it, and -migrate -yes " +
				"records the operator's word that it was run",
		})
	}
	if g := s.Graphite; g != nil {
		out = append(out, store{
			name: "graphite", reach: recorded,
			destination: "addr=" + g.Addr + " prefix=" + g.Prefix, prefix: g.Prefix,
			prunes: noted, pruneNote: "whisper deletes no point, so the rows a prune names stay in their series",
			reshapes: noted, reshapeNote: "it keeps the old shape, whose paths every panel and its history read",
		})
	}
	if q := s.SQL; q != nil {
		out = append(out, store{
			name: "sql", reach: recorded, destination: "path=" + q.Path,
			fresh:  neverWritten(q.Path),
			prunes: byRecord, pruneNote: "-migrate -yes writes one DO block per measurement into the file, which " +
				"removes the rows where it is replayed, and records it written",
			reshapes: byRecord, reshapeNote: "-migrate -yes writes one DO block into the file, which rewrites the " +
				"table where it is replayed, and records it written",
		})
	}
	if p := s.Postgres; p != nil {
		out = append(out, store{
			name: "postgres", reach: asked, destination: postgresDestination(p.DSN),
			prunes: byPruner, pruneNote: "the table is copied and the rows deleted in one transaction",
			reshapes: byPruner, reshapeNote: "the table is copied and rewritten in one transaction",
		})
	}
	if e := s.Elasticsearch; e != nil {
		out = append(out, store{
			name: "elasticsearch", reach: asked,
			destination: "url=" + normalURL(e.URL) + " prefix=" + strings.ToLower(e.Prefix),
			prunes:      byPruner, pruneNote: "the index is cloned and each document deleted by the _id it was read with",
			reshapes: byPruner, reshapeNote: "the index is cloned, and each document written in the new shape " +
				"before the one it came from is deleted",
		})
	}
	return out
}

// normalURL is a URL as a destination names it, so that two spellings of one
// server are one store: the scheme and host in lower case, the port a scheme
// takes by default left out, and no slash at the end. A record kept against
// one spelling was otherwise replaced by a record with nothing in it when the
// other was written, a refill it still owed with it.
func normalURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if port := u.Port(); u.Scheme == "http" && port == "80" || u.Scheme == "https" && port == "443" {
		u.Host = u.Hostname()
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String()
}

// postgresDestination names the database a DSN reaches without the DSN, which
// is a secret: the host, the port, the database and the schema a search_path
// sets. The same database under another password is the same store.
func postgresDestination(dsn string) string {
	c, err := pgx.ParseConfig(dsn)
	if err != nil {
		// The sink cannot connect with it either, so there is no store to
		// keep a record of; a fixed word keeps the DSN out of the file.
		return "unreadable dsn"
	}
	dest := fmt.Sprintf("host=%s port=%s database=%s", c.Host, strconv.Itoa(int(c.Port)), c.Database)
	if schema := c.RuntimeParams["search_path"]; schema != "" {
		dest += " schema=" + schema
	}
	return dest
}

// neverWritten says whether a SQL file sink has written nothing yet: neither
// the file nor a rotation of it is there. Standard output cannot be looked at.
func neverWritten(path string) bool {
	if path == "" || path == "-" {
		return false
	}
	matches, err := filepath.Glob(path + "*")
	return err == nil && len(matches) == 0
}

// Stamp brings the state file's record of every store this configuration
// writes up to date, at the start of a run that is about to write to them.
//
// It has to run before the first sweep marks anything, because the first
// thing it reads is whether the state file has ever recorded a run: a file
// that has not is a first start, and every store is then first written by
// this release. It returns what is worth a warning.
func Stamp(state *run.State, cfg *config.Config, release string) []string {
	fresh := state.Fresh()
	// A state file that already keeps records was written by a release that
	// keeps them, so a store it has none for was added to the configuration
	// since, and this release is the first to write it.
	aware := len(state.Stores) > 0
	var warnings []string
	for _, s := range storesOf(cfg) {
		if s.reach == untouched {
			continue
		}
		rec := state.Stores[s.name]
		var former []*run.StoreRecord
		if rec != nil {
			former = rec.Former
		}
		if rec != nil && rec.Destination != s.destination {
			if rec, former = retarget(rec, s.destination); rec == nil {
				// Pointed at a store this file has no history of: whoever
				// wrote it first is not known, and the planner reads that
				// as older than anything. Nothing has been sent there
				// either, whatever the write ledger remembers sending the
				// store it pointed at before.
				rec = &run.StoreRecord{Destination: s.destination, Ledger: s.destination}
			}
		}
		switch {
		case rec != nil && rec.Destination == s.destination:
		case rec == nil && (fresh || aware), s.fresh:
			rec = &run.StoreRecord{Destination: s.destination, FirstWrittenBy: release}
		default:
			// A state file from before the record, or a sink pointed at a
			// store this file has no history of: whoever wrote it first is
			// not known, and the planner reads that as older than anything.
			rec = &run.StoreRecord{Destination: s.destination}
		}
		rec.Former = former
		for _, f := range former {
			if f.Refill != nil {
				warnings = append(warnings, fmt.Sprintf("the state file records a refill owed to %s at %s, where "+
					"it no longer points: a migration cleared %s there and its history was not read back. Point "+
					"the sink there again for a start or -migrate -yes to read it, or read it with "+
					"-backfill -families %s from a configuration that writes there", s.name, f.Destination,
					quoted(f.Refill.Measurements), strings.Join(f.Refill.Families, ",")))
			}
		}
		if compareRelease(rec.WrittenBy, release) > 0 {
			warnings = append(warnings, fmt.Sprintf("the state file says %s was last written by %s, "+
				"newer than this %s; a release this old does not know every change a newer one made to "+
				"what it stores", s.name, rec.WrittenBy, release))
		}
		rec.WrittenBy = release
		state.Stores[s.name] = rec
	}
	return warnings
}

// Retargeted is every store this configuration writes whose sink the state
// file last recorded pointed somewhere else, which Stamp is about to give a
// record of its new destination: what was remembered of the old store, the
// jobs and logs the cache file says every store holds among it, is not true
// of this one. Asked before Stamp, which settles the difference.
func Retargeted(state *run.State, cfg *config.Config) []string {
	var out []string
	for _, s := range storesOf(cfg) {
		if s.reach == untouched {
			continue
		}
		if rec := state.Stores[s.name]; rec != nil && rec.Destination != s.destination {
			out = append(out, s.name)
		}
	}
	return out
}

// retarget is a store record for a sink now pointed at dest: the record kept
// for dest among the former ones, taken back, or none; and the former
// records, the one being left among them when it still owes something where
// it pointed.
func retarget(rec *run.StoreRecord, dest string) (back *run.StoreRecord, former []*run.StoreRecord) {
	for _, f := range rec.Former {
		if f.Destination == dest {
			back = f
			continue
		}
		former = append(former, f)
	}
	left := *rec
	left.Former = nil
	if left.Owes() {
		former = append(former, &left)
	}
	return back, former
}

// quoted names a list the way a sentence does.
func quoted(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
