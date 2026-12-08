package dashboards

import (
	"strings"
	"testing"
)

// TestEachStoreSaysWhatItDoesWithAStarIn2_9_0sShape: a store not brought
// along holds a star given in both shapes, and each store's query treats the
// old one its own way, so the panel says so in that store's terms and in no
// other's. The SQL stores read one row per star and find no language on an
// old one; Prometheus counts the old label under its language; Elasticsearch
// reads only documents with the field; Graphite only the paths 2.10.0 writes.
// A sentence true of one store was said in all five, and in Prometheus and
// Elasticsearch it contradicted the query beside it.
func TestEachStoreSaysWhatItDoesWithAStarIn2_9_0sShape(t *testing.T) {
	t.Parallel()
	const (
		leftOut   = "has no language to be counted by, and is left out"
		noLang    = "is listed with no language"
		promOld   = "is counted under that language too"
		esCounts  = "a star a store holds only in 2.9.0's shape is left out"
		esLists   = "Elasticsearch lists the stars read since 2.10.0"
		grDepth   = "Graphite reads the paths 2.10.0 writes"
		languages = "Languages starred"
		recent    = "Recently starred"
	)
	cases := []struct {
		store, title, kind string
		says, never        []string
	}{
		{"influxdb", languages, "barchart", []string{leftOut}, []string{promOld, esCounts}},
		{"postgres", languages, "barchart", []string{leftOut}, []string{promOld, esCounts}},
		{"prometheus", languages, "barchart", []string{promOld}, []string{leftOut, esCounts}},
		{"elasticsearch", languages, "barchart", []string{esCounts}, []string{leftOut, promOld}},
		{"influxdb", recent, "table", []string{noLang}, []string{esLists, grDepth}},
		{"postgres", recent, "table", []string{noLang}, []string{esLists, grDepth}},
		{"prometheus", recent, "table", nil, []string{noLang, esLists, grDepth}},
		{"elasticsearch", recent, "table", []string{esLists}, []string{noLang, grDepth}},
		{"graphite", recent, "table", []string{grDepth}, []string{noLang, esLists}},
	}
	for _, c := range cases {
		desc, _ := panelOf(t, mustBuild(t, c.store), c.title, c.kind)["description"].(string)
		for _, want := range c.says {
			if !strings.Contains(desc, want) {
				t.Errorf("%s: %q does not say %q:\n%s", c.store, c.title, want, desc)
			}
		}
		for _, wrong := range c.never {
			if strings.Contains(desc, wrong) {
				t.Errorf("%s: %q says %q, which its query does not do:\n%s", c.store, c.title, wrong, desc)
			}
		}
	}
}
