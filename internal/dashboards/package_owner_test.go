package dashboards

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// TestEveryPackageTableNamesItsOwner holds the two tables of packages to the
// owner an organization's package is written under: one package name under
// the account and under an organization is two packages, so each store's
// query names `user` and draws it as Owner. Without it the Graphite count of
// tags published summed the two owners into one row, and the other stores
// listed two publications nobody could tell apart.
func TestEveryPackageTableNamesItsOwner(t *testing.T) {
	t.Parallel()
	checked := 0
	for _, store := range AllStores() {
		for _, title := range []string{"Packages", "Container tags published"} {
			p := titled(t, store.Name, title)
			if p["type"] != "table" {
				continue // a store that cannot answer the panel says why in its text
			}
			for _, raw := range targetList(p) {
				target, _ := raw.(map[string]any)
				checked++
				if missing := ownerMissing(t, store.Name, p, target); missing != "" {
					t.Errorf("%s: %q %s", store.Name, title, missing)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no package table has a query, so this checked nothing")
	}
}

// ownerMissing says how one query of a package table fails to name the
// owner, in the terms of its store, or nothing when it names it.
func ownerMissing(t *testing.T, store string, p, target map[string]any) string {
	t.Helper()
	switch store {
	case "influxdb", "postgres":
		if sql, _ := target["rawSql"].(string); !strings.Contains(sql, `AS "Owner"`) {
			return "selects no Owner:\n" + sql
		}
	case "prometheus":
		if expr, _ := target["expr"].(string); !strings.Contains(expr, "by (user, ") {
			return "does not keep the owner apart: " + expr
		}
	case "graphite":
		expr, _ := target["target"].(string)
		var found []string
		names := graphiteNodeTags(parseGraphiteCall(&exprParser{t: t, s: expr}), &found)
		if !slices.Contains(names, "user") || !slices.Contains(names, "package") {
			return fmt.Sprintf("names its rows by %v, which does not keep two owners' "+
				"packages of one name apart: %s", names, expr)
		}
	case "elasticsearch":
		tf := asJSON(t, p["transformations"])
		if !strings.Contains(tf, `"user":"Owner"`) && !strings.Contains(tf, `"user.keyword":"Owner"`) {
			return "draws no Owner from user: " + tf
		}
	}
	return ""
}

// accountKeys is one key of each shape the keys family writes (Keys.Collect
// in internal/collect/profile.go): an SSH key used, one never used, a GPG key
// with no expiry and an SSH signing key, which GitHub serves no last use for.
// What each carries beside `keys` and `age_days` is what decides whether a
// table built from one field has a row for it.
var accountKeys = []sink.Point{
	{
		Measurement: "gh_key", Tags: map[string]string{"user": "octocat", "kind": "ssh", "key": "laptop"},
		Fields: map[string]any{"keys": 1.0, "age_days": 400.0, "days_since_use": 2.0},
	},
	{
		Measurement: "gh_key", Tags: map[string]string{"user": "octocat", "kind": "ssh", "key": "spare"},
		Fields: map[string]any{"keys": 1.0, "age_days": 900.0, "never_used": 1.0},
	},
	{
		Measurement: "gh_key", Tags: map[string]string{"user": "octocat", "kind": "gpg", "key": "3AA5C34371567BD2"},
		Fields: map[string]any{"keys": 1.0, "age_days": 700.0, "emails": 1.0},
	},
	{
		Measurement: "gh_key", Tags: map[string]string{"user": "octocat", "kind": "ssh_signing", "key": "signer"},
		Fields: map[string]any{"keys": 1.0, "age_days": 30.0},
	},
}

// TestEveryAccountKeyHasARowWhereTheTableSaysSo is the Account keys table,
// whose description says an SSH signing key is listed with no use to show.
// Prometheus merges its queries on the key, so a key none of them answers
// for has no row: the signing key, and a GPG key with no expiry, were absent
// until one query read a gauge every key has. Graphite draws a row per series
// of one field and has no merge, so its description names the keys it leaves
// out, and this holds it to exactly those.
func TestEveryAccountKeyHasARowWhereTheTableSaysSo(t *testing.T) {
	t.Parallel()
	every := map[string]bool{}
	for _, k := range accountKeys {
		every[k.Tags["kind"]+"/"+k.Tags["key"]] = true
	}

	var series []promSample
	for _, g := range sink.Summarize(accountKeys) {
		for field, raw := range g.Fields {
			v, ok := raw.(float64)
			if !ok {
				continue
			}
			labels := map[string]string{"__name__": "github_key_" + field}
			maps.Copy(labels, g.Tags)
			series = append(series, promSample{labels, v})
		}
	}
	prom, _ := ByName("prometheus")
	listed := map[string]bool{}
	for _, raw := range targetList(panelOf(t, prom.Build(nil), "Account keys", "table")) {
		target, _ := raw.(map[string]any)
		for _, s := range evalPromSeries(t, target["expr"].(string), series) {
			listed[s.labels["kind"]+"/"+s.labels["key"]] = true
		}
	}
	if !maps.Equal(listed, every) {
		t.Errorf("Prometheus lists %v, want every key %v", slices.Sorted(maps.Keys(listed)),
			slices.Sorted(maps.Keys(every)))
	}

	var paths []grSeries
	for _, p := range accountKeys {
		for field, raw := range p.Fields {
			v, _ := raw.(float64)
			paths = append(paths, grSeries{name: "github.key." + p.Tags["key"] + "." + p.Tags["kind"] + "." +
				p.Tags["user"] + "." + field, value: v})
		}
	}
	gr, _ := ByName("graphite")
	panel := panelOf(t, gr.Build(nil), "Account keys", "table")
	drawn := map[string]bool{}
	for _, raw := range targetList(panel) {
		target, _ := raw.(map[string]any)
		for _, s := range evalGraphiteSeries(t, target["target"].(string), paths) {
			parts := strings.Split(s.name, ".")
			drawn[parts[1]+"/"+parts[0]] = true
		}
	}
	desc, _ := panel["description"].(string)
	// The words the description names each key it leaves out by, and none
	// for the key it draws.
	saysAbsent := map[string]string{
		"ssh/laptop":           "",
		"ssh/spare":            "an SSH key nobody has used",
		"gpg/3AA5C34371567BD2": "a GPG key",
		"ssh_signing/signer":   "an SSH signing key",
	}
	for key := range every {
		says := saysAbsent[key]
		switch {
		case drawn[key] && says != "":
			t.Errorf("Graphite lists %s, which its description says is absent", key)
		case !drawn[key] && (says == "" || !strings.Contains(desc, says)):
			t.Errorf("Graphite leaves %s out and its description does not say so: %s", key, desc)
		}
	}
}

// titled is the one panel of a store's dashboard with this title, whatever
// its type: a store that cannot answer a table renders it as text.
func titled(t *testing.T, store, title string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, p := range renderedPanels(t, store) {
		if p["title"] == title {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: %d panels called %q, want one", store, len(found), title)
	}
	return found[0]
}
