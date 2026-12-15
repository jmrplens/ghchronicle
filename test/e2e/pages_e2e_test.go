package e2e

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/test/e2e/fakegh"
)

// TestAPagesHostThatRefusesFailsNothing is a site whose host does not answer
// the handshake: the row says so and the sweep reports no failure, since one
// unreachable site says nothing about the family that read it.
func TestAPagesHostThatRefusesFailsNothing(t *testing.T) {
	t.Parallel()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	// The base fixture's answer with the site at an address nothing listens on.
	overlay := t.TempDir()
	answer := `{"status":null,"cname":"docs.example.com","html_url":"https://` + closed + `/",` +
		`"build_type":"workflow","public":true,"protected_domain_state":"verified",` +
		`"https_certificate":{"state":"bad_authz","domains":["docs.example.com"],"expires_at":"@DAYS_AHEAD_29@"},` +
		`"https_enforced":true}`
	if err = os.WriteFile(filepath.Join(overlay, "pages.json"), []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	gh := fakegh.New(t, "testdata", overlay)
	dir := t.TempDir()
	cfg := writeConfig(t, dir, gh.URL(), "e2e-token", login, "")
	out, err := run(t, 2*time.Minute, "-config", cfg, "-once")
	if err != nil {
		t.Fatalf("ghchronicle -once failed: %v\n%s", err, out)
	}
	if bytes.Contains(out, []byte("collector failed")) {
		t.Errorf("a Pages host that refused failed the sweep:\n%s", out)
	}
	var site *point
	for _, p := range readPoints(t, filepath.Join(dir, "points.jsonl")) {
		if p.Measurement == "gh_pages" {
			site = &p
		}
	}
	if site == nil {
		t.Fatal("no Pages row was written")
	}
	if site.Fields["served_valid"] != false || site.Fields["served_error"] == nil || site.Fields["served_issuer"] != nil ||
		site.Fields["cert_state"] != "bad_authz" {
		t.Errorf("the site whose host refused wrote %v", site.Fields)
	}
}
