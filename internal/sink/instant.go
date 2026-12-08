package sink

import (
	"strconv"
	"time"
)

// Within is t's second with an instant of the item's own inside it: 1 ms to
// 999.999 ms, whole microseconds, from the id alone.
//
// Never from the item's rank in a listing: that was tried in 2.8.1 and moved a
// run onto its neighbour's instant when the neighbour was run again or
// deleted, which left the run at two instants and its neighbour at none. A
// function of the id alone gives an item the same instant whatever else was
// listed beside it, on whichever page.
//
// Whole microseconds because PostgreSQL keeps no finer, at least a millisecond
// because Elasticsearch's doc values keep no finer, and under a second so no
// row changes the second, the day or the bucket it is read in. Two ids of one
// second meet only when they differ by a multiple of 999,000, and the runs and
// jobs measured in one second differed by far less.
func Within(t time.Time, id int64) time.Time {
	sec := t.Truncate(time.Second)
	if id <= 0 {
		return sec
	}
	return sec.Add(time.Duration(1000+id%999000) * time.Microsecond)
}

// ownInstant is the time a point has once its item is given an instant of its
// own, which is where the Reducer and Key count it whatever a store receives.
func ownInstant(p Point) time.Time {
	if p.Own == 0 {
		return p.Time
	}
	return Within(p.Time, p.Own)
}

// Key is what tells one item from another in a batch: the identity a store
// keys a row by, at the item's own instant when it has one, and the member
// when several items are folded into one row (see Settle). Two members of one
// identity are two items, not a row carried twice; and two runs of one second
// are two items, whatever instant a store that has not been moved still
// receives them at.
func Key(p Point) string {
	q := p
	q.Time = ownInstant(p)
	return Identity(q) + "\x00" + p.Member
}

// memberOrder is a member's id as a number, for telling which of a fold's
// members is the newest; an id that does not parse sorts first.
func memberOrder(member string) int64 {
	n, err := strconv.ParseInt(member, 10, 64)
	if err != nil {
		return -1
	}
	return n
}
