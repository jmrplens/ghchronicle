package run

import (
	"context"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/collect"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// events reads the activity feed down to the page that carries the newest
// event the previous sweep saw, and remembers this sweep's newest for the
// next once its rows are delivered (see later): the feed keeps three hundred
// events, so a mark past events no store holds is a stop at a page those
// events are gone from by the time anything reads it again. A backfill reads
// the whole feed, which is three pages at most.
func (r *Runner) events(ctx context.Context, login string, now time.Time) ([]sink.Point, error) {
	feed := &collect.Events{Login: login}
	if !r.Backfill {
		feed.After = r.State.LastEvent
	}
	points, err := feed.Collect(ctx, r.API, now)
	if newest := feed.Newest; err == nil && newest != "" {
		r.later("", func() { r.State.LastEvent = newest })
	}
	return points, err
}

// fullInboxEvery is how often the inbox is read whole rather than from the
// last thread that moved.
//
// Every read lists read threads as well as unread ones (all=true): the
// threads of one second are folded into one row that counts them (see
// sink.Settle), and a windowed read that listed the unread ones alone would
// write a smaller count over the row the whole read wrote, every quarter of an
// hour, and the row would alternate once a day. Measured on 2026-12-08 over
// two hours: 14 threads unread alone and 20 with the read ones, one page either
// way. That is also what closes a thread: one read without a reply comes back
// with unread false and the same updated_at, rewriting its row.
//
// The whole read still does what a windowed one cannot. It bounds what the
// `since` window can miss: GitHub applies the filter, on updated_at, and a
// thread it leaves out stays out of every windowed sweep until a read without
// the window lists it again. And it closes a thread read after it left the
// window. Once a day bounds both to a day, at twenty pages a day instead of
// twenty every quarter hour.
const fullInboxEvery = 24 * time.Hour

// notifications reads the threads that moved from the newest updated_at the
// previous sweep saw, minus two cadences so a late sweep still overlaps the
// one before, and the whole inbox once a day, on a backfill, and when the
// state has no window to cut from, which is what a first sweep and an older
// state file both look like. Both list read threads too. Where the window was
// cut and when the whole inbox was read move once the rows are delivered: see
// later.
func (r *Runner) notifications(ctx context.Context, now time.Time) ([]sink.Point, error) {
	full := r.Backfill || r.State.LastNotified.IsZero() || r.State.FullDue("notifs", fullInboxEvery-r.slack(), now)
	inbox := &collect.Notifications{All: true, Walk: r.walk(), AdvisoryTitles: r.Cfg.Advisories.UnpublishedDetails}
	if !full {
		every, _ := r.Cfg.Interval("notifs")
		inbox.Since = r.State.LastNotified.Add(-2 * every)
	}
	points, err := inbox.Collect(ctx, r.API, now)
	if err != nil {
		return points, err
	}
	newest := inbox.Newest
	r.later("", func() {
		if newest.After(r.State.LastNotified) {
			r.State.LastNotified = newest
		}
		if full {
			r.State.MarkFull("notifs", now)
		}
	})
	return points, nil
}

// issueEvents is the issue event collector for this run: the timeline of
// the items updated in twice the cadence on a sweep, so a late sweep still
// overlaps the one before, and further back when the family last ran earlier
// than that, the way pulls does, so the hours a stopped process missed are
// read by its first sweep rather than left out of the series; thirty days on
// the first sweep, which is the collector's own default, so a fresh install
// does not chart transitions that start an hour ago; and the per-issue walk
// back to BackfillSince on a backfill.
func (r *Runner) issueEvents(now time.Time) collect.IssueEvents {
	if r.Backfill {
		return collect.IssueEvents{Walk: r.walk()}
	}
	last, ran := r.State.LastRun["issueevents"]
	if !ran {
		return collect.IssueEvents{}
	}
	every, _ := r.Cfg.Interval("issueevents")
	since := now.Add(-2 * every)
	if last.Before(since) {
		since = last.Add(-every)
	}
	return collect.IssueEvents{Since: since}
}
