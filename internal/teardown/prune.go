package teardown

import (
	"context"
	"time"
)

// A prune removes rows a release no longer writes, each only where the store
// holds the row that replaces it: a run's row superseded by a later row of
// the same run, or a renamed repository's row under its old name beside the
// same row under its new one. What decides which rows go is worked out
// elsewhere, from the store's own answers; a Pruner is handed the rows by
// their whole identity, and removes those and nothing else.

// Identity is one stored row by everything that keys it: its instant and the
// value of each tag of the key it carries. A tag the row lacks is absent from
// Tags, which is not the same row as one holding the empty string: a tag a
// release dropped stays in a PostgreSQL key holding the empty string, and a tag first seen
// within one process is a plain column there that can be NULL.
type Identity struct {
	Time time.Time
	Tags map[string]string
	// ID is the _id Elasticsearch read the document with, empty from every
	// other store.
	ID string
}

// IdentityOf is the identity of a row read back from a store, by the tags
// named: the key the measurement has in that store.
func IdentityOf(r Row, tags []string) Identity {
	out := Identity{Time: r.Time, Tags: map[string]string{}, ID: r.ID}
	for _, tag := range tags {
		if v, ok := r.Columns[tag].(string); ok {
			out.Tags[tag] = v
		}
	}
	return out
}

// PruneSpec is what a store is asked to remove from one measurement.
type PruneSpec struct {
	Measurement string
	// Tags is the tags this release writes on the measurement: the key, and
	// what a store that does not keep tags apart from fields is written back
	// with.
	Tags []string
	// Drop is every row to remove, each by its whole identity. Every reason
	// one -migrate -yes has to remove rows of the measurement is in this one
	// list, so the table is set aside at most once.
	Drop []Identity
	// Spool is where InfluxDB 3 writes every row it keeps before it touches
	// the table: config.RewriteFile of the measurement.
	Spool string
	// Steps is the registry IDs and the rename keys this drop applies,
	// recorded with the spool so that a rewrite resumed later records
	// applied exactly what it removed, whatever is pending by then.
	Steps []string
}

// Pruner is a store that can remove chosen rows of a measurement, keeping a
// copy of what it held first. Every name it touches is the measurement named
// or the copy it makes.
type Pruner interface {
	// Name is the sink's name in the config.
	Name() string
	// Prune removes every row spec.Drop names and returns the copy it kept,
	// an Aside with no Name when there was nothing to remove. A failure
	// wrapping ErrUntouched left the store as it was.
	Prune(ctx context.Context, spec PruneSpec, at time.Time) (Aside, error)
}

// Finder is a store that can be asked which of its rows a prune would
// remove. It only reads.
type Finder interface {
	// Name is the sink's name in the config.
	Name() string
	// Superseded is every row of each item the measurement's candidate read
	// names: of gh_workflow_run, every run with a row waiting for approval or
	// an attempt stored at more than one second. Which of them a later row
	// replaces is the registry entry's rule, decided in Go over these.
	Superseded(ctx context.Context, measurement string) ([]Row, error)
	// Doubled is the rows under the full name from whose identity, with to in
	// place of from and owner and repo following it, is also a row of the
	// store, as fromRows, and those rows under to, as toRows. The identity is
	// the time and every tag named, a tag a row lacks comparing as the empty
	// string.
	Doubled(ctx context.Context, measurement string, tags []string, from, to string) (fromRows, toRows []Row, err error)
	// Renamed is every repository id the store holds under more than one
	// full name, in gh_repo_total and in the repo_id field of the
	// account-wide measurements that name other people's repositories, from
	// rows dated since then. A zero since reads every row.
	Renamed(ctx context.Context, since time.Time) ([]RenamedID, error)
}

// RenamedID is one repository id a store holds under more than one name.
type RenamedID struct {
	RepoID int64
	// Names is each full name the id is stored under, ordered by the newest
	// row of each, so the last is the name the id has now.
	Names []StoredName
	// In is the measurements that hold the id under more than one name.
	In []string
}

// StoredName is one full name a repository id is stored under, and the
// oldest and the newest row that carries it.
type StoredName struct {
	FullName    string
	First, Last time.Time
}
