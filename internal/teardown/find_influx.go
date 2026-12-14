package teardown

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Every Finder question to InfluxDB 3 is asked thirty days at a time, as
// every read of a whole table here is: Core refuses a query that opens more
// Parquet files than its file limit, and a table a sweep writes every few
// minutes is past it in days (see influxWindow). A question is one window's,
// and the answer across windows is put together in Go. No question carries an
// OR: InfluxDB 3 Enterprise 3.12.3 answers an OR of ANDs wrongly (see
// influxItemsWhere), while IN and UNION were measured to answer whole.

// errInfluxV2 is a Finder question to an InfluxDB 2, which keeps no copy and
// cannot be pruned, so is never asked.
var errInfluxV2 = errors.New("InfluxDB 2 is not asked which rows a prune would remove: it cannot remove them")

// asked is the columns of a live table, after the server is known to be an
// InfluxDB 3; none when there is no such table.
func (i *influx) asked(ctx context.Context, measurement string) (map[string]string, error) {
	if err := clearable(measurement); err != nil {
		return nil, err
	}
	if _, err := i.Describe(ctx); err != nil {
		return nil, err
	}
	if i.v2 {
		return nil, errInfluxV2
	}
	return i.typesOf(ctx, measurement)
}

// runAttempt is one attempt of one run.
type runAttempt struct{ run, attempt int64 }

// seconds is what the windows said of one attempt: the second of its rows
// when they are all on one, and whether they are not.
type seconds struct {
	second string
	more   bool
}

// Superseded reads, a window at a time, each attempt's first and last second
// and whether a row of it waits for approval, which names the candidate runs
// as the single query PostgreSQL is asked would (measured on production on
// 2026-12-08: 90 runs, 135 rows), and then reads every row of those runs, in
// the windows they were seen in.
func (i *influx) Superseded(ctx context.Context, measurement string) ([]Row, error) {
	if err := unsupported(measurement); err != nil {
		return nil, err
	}
	types, err := i.asked(ctx, measurement)
	if err != nil || types["run_id"] == "" || types["attempt"] == "" {
		return nil, err
	}
	table := quoteIdent(measurement)
	oldest, found, err := i.oldest(ctx, table)
	if err != nil || !found {
		return nil, err
	}
	byWindow, err := i.candidateRuns(ctx, table, types, oldest)
	if err != nil {
		return nil, fmt.Errorf("reading the attempts of %s: %w", measurement, err)
	}
	var out []Row
	for _, win := range slices.SortedFunc(maps.Keys(byWindow), func(a, b timeWindow) int { return b.from.Compare(a.from) }) {
		runs := slices.Sorted(slices.Values(byWindow[win]))
		for chunk := range slices.Chunk(runs, rowsAsked) {
			ids := make([]string, len(chunk))
			for n, id := range chunk {
				ids[n] = strconv.FormatInt(id, 10)
			}
			rows, readErr := i.window(ctx, table, types, win, "run_id IN ("+strings.Join(ids, ", ")+")")
			if readErr != nil {
				return nil, readErr
			}
			out = append(out, rows...)
		}
	}
	return out, nil
}

// candidateRuns is each run with more than one second in an attempt, or a
// row waiting for approval, under each window it has rows in.
func (i *influx) candidateRuns(ctx context.Context, table string, types map[string]string,
	oldest time.Time,
) (map[timeWindow][]int64, error) {
	waiting := "0"
	if types["conclusion"] != "" {
		waiting = "max(CASE WHEN conclusion = " + sqlString(waitingForApproval) + " THEN 1 ELSE 0 END)"
	}
	attempts := map[runAttempt]*seconds{}
	candidates := map[int64]bool{}
	seenIn := map[int64][]timeWindow{}
	for _, win := range influxWindows(oldest, time.Now()) {
		var read []struct {
			Run     *int64 `json:"run_id"`
			Attempt *int64 `json:"attempt"`
			Lo      string `json:"lo"`
			Hi      string `json:"hi"`
			Waiting int64  `json:"waiting"`
		}
		q := fmt.Sprintf(`SELECT run_id, attempt, min(date_trunc('second', "time")) AS lo, `+
			`max(date_trunc('second', "time")) AS hi, %s AS waiting FROM %s WHERE %s AND run_id IS NOT NULL `+
			`GROUP BY run_id, attempt`, waiting, table, win.where())
		if err := i.sql(ctx, q, &read); err != nil {
			return nil, err
		}
		for _, r := range read {
			if r.Run == nil {
				continue
			}
			key := runAttempt{run: *r.Run}
			if r.Attempt != nil {
				key.attempt = *r.Attempt
			}
			seenIn[key.run] = append(seenIn[key.run], win)
			s := attempts[key]
			if s == nil {
				s = &seconds{second: r.Lo}
				attempts[key] = s
			}
			s.more = s.more || r.Lo != r.Hi || r.Lo != s.second
			if s.more || r.Waiting > 0 {
				candidates[key.run] = true
			}
		}
	}
	byWindow := map[timeWindow][]int64{}
	for run := range candidates {
		for _, win := range slices.CompactFunc(seenIn[run], func(a, b timeWindow) bool { return a == b }) {
			byWindow[win] = append(byWindow[win], run)
		}
	}
	return byWindow, nil
}

// Doubled counts each day's rows under the two names, a window at a time,
// and reads both names' rows of each day that holds rows of both, which are
// then compared in Go. The same counts say how many rows from holds in all.
func (i *influx) Doubled(ctx context.Context, measurement string, tags []string, n Naming) (fromRows, toRows []Row,
	held int, err error,
) {
	from, to := n.From, n.To
	types, err := i.asked(ctx, measurement)
	if err != nil || !strings.HasPrefix(types[n.Tag], "Dictionary(") {
		return nil, nil, 0, err
	}
	table := quoteIdent(measurement)
	oldest, found, err := i.oldest(ctx, table)
	if err != nil || !found {
		return nil, nil, 0, err
	}
	names := influxColumn(n.Tag) + " IN (" + sqlString(from) + ", " + sqlString(to) + ")"
	var fromAll, toAll []Row
	for _, win := range influxWindows(oldest, time.Now()) {
		days, under, daysErr := i.daysOfBoth(ctx, table, win, n.Tag, names, from, to)
		if daysErr != nil {
			return nil, nil, 0, fmt.Errorf("reading the days of %s under %s and %s: %w", measurement, from, to, daysErr)
		}
		held += under
		for _, at := range days {
			rows, readErr := i.window(ctx, table, types, timeWindow{from: at, to: at.Add(24 * time.Hour)}, names)
			if readErr != nil {
				return nil, nil, 0, readErr
			}
			for _, r := range rows {
				if r.Columns[n.Tag] == from {
					fromAll = append(fromAll, r)
				} else {
					toAll = append(toAll, r)
				}
			}
		}
	}
	fromRows, toRows = doubled(fromAll, toAll, tags, n)
	return fromRows, toRows, held, nil
}

// daysOfBoth is each day of a window that holds rows under both names, and
// how many rows the window holds under from.
func (i *influx) daysOfBoth(ctx context.Context, table string, win timeWindow, tag, names, from, to string) (
	days []time.Time, under int, err error,
) {
	var counted []struct {
		Name string `json:"full_name"`
		D    string `json:"d"`
		N    int    `json:"n"`
	}
	sel := influxColumn(tag)
	if tag != "full_name" {
		sel += " AS full_name"
	}
	q := fmt.Sprintf(`SELECT %s, date_trunc('day', "time") AS d, count(*) AS n FROM %s WHERE %s AND %s `+
		`GROUP BY %s, date_trunc('day', "time")`, sel, table, win.where(), names, influxColumn(tag))
	if sqlErr := i.sql(ctx, q, &counted); sqlErr != nil {
		return nil, 0, sqlErr
	}
	held := map[string]map[string]bool{}
	for _, c := range counted {
		if c.Name == from {
			under += c.N
		}
		day, _, _ := strings.Cut(c.D, "T")
		if held[day] == nil {
			held[day] = map[string]bool{}
		}
		held[day][c.Name] = true
	}
	for _, day := range slices.Sorted(maps.Keys(held)) {
		if !held[day][from] || !held[day][to] {
			continue
		}
		at, parseErr := time.Parse(time.DateOnly, day)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("a day read as %q: %w", day, parseErr)
		}
		days = append(days, at)
	}
	return days, under, nil
}

// Renamed asks each table that holds a repository's id beside its name, a
// window at a time from since or its oldest row, for every pair of the two
// and their first and last rows. Measured on production on 2026-12-08 over
// the whole of gh_repo_total in one query: 87 pairs in 0.07 s, one id under
// two names, jmrplens/cxxward and jmrplens/safekeel.
func (i *influx) Renamed(ctx context.Context, since time.Time) ([]RenamedID, error) {
	found := newRenamedIDs()
	for _, m := range renameSources {
		if err := i.namesIn(ctx, m, since, found); err != nil {
			return nil, err
		}
	}
	return found.result(), nil
}

// namesIn adds to found every id and name one table holds together.
func (i *influx) namesIn(ctx context.Context, m string, since time.Time, found *renamedIDs) error {
	types, err := i.asked(ctx, m)
	if err != nil || types["repo_id"] == "" || types["full_name"] == "" {
		return err
	}
	table := quoteIdent(m)
	start := since
	if start.IsZero() {
		oldest, held, oldestErr := i.oldest(ctx, table)
		if oldestErr != nil || !held {
			return oldestErr
		}
		start = oldest
	}
	for _, win := range influxWindows(start, time.Now()) {
		if win.from.Before(since) {
			win.from = since
		}
		rows, readErr := i.sqlNumbers(ctx, fmt.Sprintf(`SELECT repo_id, full_name, min("time") AS first, `+
			`max("time") AS last FROM %s WHERE %s AND repo_id IS NOT NULL GROUP BY repo_id, full_name`,
			table, win.where()))
		if readErr != nil {
			return fmt.Errorf("reading the names of %s: %w", m, readErr)
		}
		for _, r := range rows {
			id, _ := numberOf(r["repo_id"])
			name, _ := r["full_name"].(string)
			first, firstErr := influxTime(r["first"])
			last, lastErr := influxTime(r["last"])
			if err = errors.Join(firstErr, lastErr); err != nil {
				return fmt.Errorf("%s: %w", m, err)
			}
			found.add(m, id, name, first, last)
		}
	}
	return nil
}

// influxTime is a timestamp as the JSON format writes one, without a zone and
// in UTC.
func influxTime(v any) (time.Time, error) {
	s, _ := v.(string)
	at, err := time.Parse("2006-01-02T15:04:05.999999999", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("a time read as %q: %w", s, err)
	}
	return at.UTC(), nil
}

// influxColumn is a tag as a column of a question: full_name as the rename of
// a repository has always asked it, and an account tag quoted, since user is a
// word SQL keeps.
func influxColumn(tag string) string {
	if tag == "full_name" {
		return tag
	}
	return quoteIdent(tag)
}
