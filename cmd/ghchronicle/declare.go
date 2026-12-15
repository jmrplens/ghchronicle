package main

import (
	"context"
	"log/slog"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// declareTables tells each store that can be told, InfluxDB 3 and
// PostgreSQL, of every table it holds no row of yet, so that a dashboard
// panel over a measurement no family has written there answers nothing
// rather than an error: after an upgrade, the panels of every measurement the
// release adds were red until their family first ran (see sink.Declarer).
//
// After the start's migrations, which set tables aside and fill them again
// through the sinks, and never in -migrate -yes, which returns before this:
// a table declared there would stand empty where a migration's clear left
// none. A store that refuses is warned of and written to as before, where a
// table appears with its first row.
func declareTables(ctx context.Context, sinks []sink.Sink, log *slog.Logger) {
	for _, s := range sinks {
		declared, ok, err := sink.Declare(ctx, s)
		if !ok {
			continue
		}
		if err != nil {
			log.Warn("could not create the tables the store holds no row of yet; "+
				"a dashboard panel over one of them reads an error until its first row is written",
				"sink", s.Name(), "declared", len(declared), "err", err)
			continue
		}
		if len(declared) > 0 {
			log.Info("created the tables the store held no row of yet", "sink", s.Name(), "tables", len(declared))
		}
	}
}
