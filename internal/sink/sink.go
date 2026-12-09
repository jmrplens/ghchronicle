// Package sink writes measurements out.
//
// Two shapes, because the data has two natures. A Point carries its own
// timestamp and describes something that happened on a given day; it is what
// lets the traffic window be rewritten in full on every sweep, so a collector
// that was down for a day repairs itself on the next run. A Gauge describes
// what is true right now and is served over /metrics, where the scrape decides
// the timestamp.
//
// Prometheus cannot accept the first kind: measured against Prometheus 3.14
// with the OTLP receiver enabled and out_of_order_time_window at 30m, a point
// dated two days back is rejected with HTTP 400. That is the reason this
// package exists rather than everything being an exporter.
package sink

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Point is one dated observation.
type Point struct {
	Measurement string
	Tags        map[string]string
	Fields      map[string]any
	Time        time.Time
	// Past says the row is history read again, or for the first time long
	// after it happened, and not something this sweep found to have just
	// happened. A store that keeps rows takes it like any other, at its own
	// date. The Reducer leaves it out: it publishes what a sweep found and a
	// running total that says when, and has no date to put history at.
	Past bool
	// Own is the item's id when the item has an instant of its own inside
	// its second, Within(Time, Own); zero otherwise. Like Past it is no part
	// of the row. Time stays the second GitHub gave, and which of the two a
	// store receives is decided per store by Settle: a store that still holds
	// rows dated on the whole second gets the whole second, or every item read
	// again would be stored twice.
	Own int64
	// Member names the item when several items of one identity are folded
	// into one row by Settle (see foldRules), and is empty otherwise. Two
	// points of one identity and two members are two items, not a batch
	// carrying a row twice.
	Member string
	// Event is the instant Loki puts the point's line at when that is not
	// Time, and zero otherwise. Like Past it is no part of the row, and no
	// other sink reads it. Loki keeps one entry per instant and text and is
	// handed every point, so a line an earlier release sent at another
	// instant than the row's own is sent at that instant again, where Loki
	// already holds it, rather than a second time at the row's: a job log
	// line without a timestamp, which went to the job's completed_at.
	Event time.Time
}

// Distinct keeps one point of each item, the last one given, in the place the
// first one held. An item is what Key says: two members of one identity, or
// two runs of one second, are two. Two reads that can both render a row, such as the
// day's read of every open pull request and the read of what moved, must not
// hand a sink the row twice: the write ledger reserves the whole batch before
// it records any of it, so it lets both through, and a store keeps one row but
// a sink that prints or streams what it is handed, stdout, the SQL file or
// Loki, carries both. The last is kept because it is the later read.
func Distinct(points []Point) []Point {
	at := make(map[string]int, len(points))
	out := make([]Point, 0, len(points))
	for _, p := range points {
		id := Key(p)
		if i, seen := at[id]; seen {
			if out[i].Own != p.Own {
				// Two ids whose instants meet, which Within makes rare and
				// not impossible: the earlier item is not stored, and this
				// is the only place that can say so.
				slog.Debug("two items share an instant and one is left out", "measurement", p.Measurement,
					"kept", p.Own, "left", out[i].Own, "time", ownInstant(p).Format(time.RFC3339Nano))
			}
			out[i] = p
			continue
		}
		at[id] = len(out)
		out = append(out, p)
	}
	return out
}

// Sink accepts dated points. Implementations must be safe for concurrent use.
type Sink interface {
	// Write sends one family's points and reports how many of them this sink
	// took: wrote, buffered for a flush, or sent. A point the sink drops
	// before the store ever sees it is not accepted, whatever the reason, and
	// neither is one the store refused.
	//
	// The count is in the signature because no caller can work it out. Every
	// sink here drops something inside this method and none of it is visible
	// from outside: InfluxDB skips the measurements its exclude names, Loki
	// keeps only the dozen measurements it has a rendering for, five more
	// skip a point that renders no line, and the exporters skip a measurement
	// with no rule. The runner used to log what it handed over as what was
	// stored, and production read "points=440" for a measurement InfluxDB has
	// never held a row of. A sink cannot report more than it took without
	// saying so here.
	//
	// A *RejectedError or *DroppedError is a partial success: everything the
	// store would accept was written and accepted counts it, the error counts
	// the rest. Any other error is a failed write, and accepted says how much
	// of the batch had already landed.
	Write(ctx context.Context, points []Point) (accepted int, err error)
	// Name identifies the sink in log lines, so an operator can tell which
	// of several configured stores a warning is about.
	Name() string
	// Close flushes anything buffered and releases the connection, file or
	// listener behind the sink. It is called once, at shutdown.
	Close() error
}

// LineProtocol renders a point as InfluxDB line protocol.
//
// Tag values are escaped, never rewritten: a space in "Cloudflare, Inc." has to
// survive as a space or the series stops matching the ones written by anything
// else. Fields keep their Go type so integers do not silently become floats.
func LineProtocol(p Point) string {
	var b strings.Builder
	b.WriteString(escapeMeasurement(p.Measurement))

	keys := make([]string, 0, len(p.Tags))
	for k := range p.Tags {
		if p.Tags[k] != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys) // sorted tags let InfluxDB skip a sort on ingest
	for _, k := range keys {
		b.WriteString("," + escapeTag(k) + "=" + escapeTag(p.Tags[k]))
	}

	b.WriteString(" ")
	fkeys := make([]string, 0, len(p.Fields))
	for k := range p.Fields {
		fkeys = append(fkeys, k)
	}
	sort.Strings(fkeys)
	first := true
	for _, k := range fkeys {
		// A name cannot be both a tag and a field: InfluxDB rejects such a
		// line, and rejects the whole batch with it. The tag wins because it
		// is the one that can be grouped by, and a collector that produces
		// both meant the tag.
		if _, clash := p.Tags[k]; clash && p.Tags[k] != "" {
			continue
		}
		v, ok := formatField(p.Fields[k])
		if !ok {
			continue
		}
		if !first {
			b.WriteString(",")
		}
		b.WriteString(escapeTag(k) + "=" + v)
		first = false
	}
	if first {
		return "" // a point with no usable field is not a point
	}
	b.WriteString(" " + strconv.FormatInt(p.Time.UnixNano(), 10))
	return b.String()
}

func formatField(v any) (string, bool) {
	switch t := v.(type) {
	case int:
		return fmt.Sprintf("%di", t), true
	case int64:
		return fmt.Sprintf("%di", t), true
	case float64:
		return fmt.Sprintf("%g", t), true
	case bool:
		return strconv.FormatBool(t), true
	case string:
		if t == "" {
			return "", false
		}
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(oneLine(t)) + `"`, true
	case time.Time:
		if t.IsZero() {
			return "", false
		}
		return fmt.Sprintf("%di", t.Unix()), true
	case nil:
		return "", false
	}
	return "", false
}

var (
	tagEscaper         = strings.NewReplacer(`\`, `\\`, ` `, `\ `, `,`, `\,`, `=`, `\=`)
	measurementEscaper = strings.NewReplacer(`\`, `\\`, ` `, `\ `, `,`, `\,`)
)

func escapeTag(s string) string         { return tagEscaper.Replace(oneLine(s)) }
func escapeMeasurement(s string) string { return measurementEscaper.Replace(oneLine(s)) }

// oneLine folds control characters into spaces.
//
// Line protocol is line oriented and has no escape for a newline inside a tag,
// so a value containing one splits the record in two and the second half is
// rejected as malformed, taking the whole batch with it. GitHub produces such
// values without asking: a step with no `name:` is named after its `run:`
// block, and a multi-line block becomes a multi-line name.
//
// Folding rather than dropping, because the words still identify the thing.
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\n\r\t\v\f") {
		return s // the overwhelmingly common case, no allocation
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r == '\v' || r == '\f' {
			return ' '
		}
		return r
	}, s)
}
