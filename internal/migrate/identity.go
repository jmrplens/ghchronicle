package migrate

import (
	// The //go:embed directive below reads identity.json at compile time,
	// which only works in a file that imports embed. Nothing here calls it.
	_ "embed"
	"encoding/json"
	"slices"
	"sync"
)

// identityFile is the tag keys of every measurement one sweep of the fake
// GitHub writes, measurement by measurement, under the overlay that makes the
// sweep write every measurement a collector writes (fakegh.EveryMeasurement).
// It is the gate that makes an
// identity change impossible to ship unregistered: the test beside it sweeps
// the fake again, fails on any difference, and rewrites this file with
// -update only when Registry explains every tag that went away. The planner
// reads it too, for the one thing only a tag count gives: how deep Graphite
// nested a measurement's old paths.
//
//go:embed identity.json
var identityFile []byte

// identity is identityFile read once. A file that does not parse is a build
// that cannot have passed its own tests, so it reads as empty rather than as
// a reason to stop a collector.
var identity = sync.OnceValue(func() map[string][]string {
	out := map[string][]string{}
	if err := json.Unmarshal(identityFile, &out); err != nil {
		return map[string][]string{}
	}
	return out
})

// Tags is the tag keys this release writes on a measurement, sorted, and
// whether the sweep the file was made from wrote it at all.
func Tags(measurement string) ([]string, bool) {
	tags, ok := identity()[measurement]
	return slices.Clone(tags), ok
}

// Named is every measurement this release writes with a full_name tag,
// sorted: the ones a renamed repository leaves rows of under its old name.
// Complete only because the file is: up to 2.11.0's release it lacked four,
// and a rename recorded removed kept its rows under both names in them.
func Named() []string {
	var out []string
	for m, tags := range identity() {
		if slices.Contains(tags, "full_name") {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}
