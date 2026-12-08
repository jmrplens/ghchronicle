package collect

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// withoutEdge leaves out the points of measurement dated in the oldest second
// of a listing that stopped with more to read: at its page cap on a full page,
// at its Walk's Since, or at an error after the first page.
//
// Only for a measurement whose items are folded into the row of their identity
// (sink.Settle): that second may go on onto the page not read, and the fold of
// the part read would overwrite the row of the whole second, which an earlier
// and deeper read wrote, with a smaller count. A listing that ran out has no
// such edge. What it costs is that second, left to a deeper read: a lone item
// there is not written until one comes.
func withoutEdge(points []sink.Point, measurement string) []sink.Point {
	var oldest time.Time
	for _, p := range points {
		if p.Measurement != measurement {
			continue
		}
		if sec := p.Time.Truncate(time.Second); oldest.IsZero() || sec.Before(oldest) {
			oldest = sec
		}
	}
	if oldest.IsZero() {
		return points
	}
	return slices.DeleteFunc(points, func(p sink.Point) bool {
		return p.Measurement == measurement && p.Time.Truncate(time.Second).Equal(oldest)
	})
}

// member is an id as sink.Point.Member names it.
func member(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// oneEachItem is a batch of runs, jobs and steps with one point per item,
// sorted by the id that decides which of two points is kept: a run listed on
// two pages is one point, and of the steps of two jobs that finished in one
// second under one name, the newest job's is kept, since a step names no run
// or job a store could tell them apart by. The newest job is the one with the
// larger id, and sink.Distinct keeps the last point given.
func oneEachItem(points []sink.Point) []sink.Point {
	slices.SortStableFunc(points, func(a, b sink.Point) int { return cmp.Compare(itemID(a), itemID(b)) })
	return sink.Distinct(points)
}

// itemID is the id oneEachItem sorts a point by: the run of a run, the job of
// a job or a step.
func itemID(p sink.Point) int64 {
	for _, f := range []string{"job_id", "run_id"} {
		if n, ok := sink.Int64Field(p.Fields[f]); ok {
			return n
		}
	}
	return 0
}
