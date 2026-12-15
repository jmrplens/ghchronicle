package collect

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/httpx"
)

// ServedSites reads the certificate each Pages site really serves, which is
// not always the one GitHub names.
//
// GitHub's https_certificate is the certificate GitHub holds for the domain,
// and its state is GitHub's attempt to renew it. A site whose domain is
// served through a proxy in front of GitHub Pages is never shown that
// certificate: measured on 2026-12-15, the eleven sites under docs.jmrp.io,
// behind Cloudflare's proxy since 2026-10-14, served Google Trust Services' WE1
// with 63 days left while GitHub named its own in state bad_authz with 28, a
// renewal GitHub cannot finish because the ACME challenge reaches Cloudflare
// and not GitHub. kleidos.dev, approved by GitHub with 35 days left, served
// the same issuer's with 68. So GitHub's state alone cannot tell an expected
// bad_authz from a site about to break, and only a handshake with the host
// says what a visitor gets.
//
// One handshake per host and pass: a project site under a custom domain
// shares the account site's host, so the twelve sites of the account above
// are two handshakes. It is a handshake and nothing more, no request is sent
// after it, through httpx.Handshake, never through the API's client, through
// the proxy the environment names where it names one, and a host that does
// not answer is written as such on its rows and never fails the family: one
// unreachable site is a fact about that site.
type ServedSites struct {
	// Roots is what a certificate is verified against; nil is the system's,
	// which is what a visitor's browser has.
	Roots *x509.CertPool
	// Timeout bounds each handshake, the dial included. Zero is
	// servedTimeout.
	Timeout time.Duration
	// Proxy is the proxy a handshake with address goes through, nil for
	// none; a nil Proxy is httpx.ProxyFor, the one the environment names for
	// the API client, so that a network whose only way out is a proxy still
	// reaches each site the way a browser there would.
	Proxy func(address string) (*url.URL, error)

	mu    sync.Mutex
	hosts map[string]*servedRead
}

// servedTimeout is long enough for a handshake across the world and short
// enough that a host which never answers costs the pass little: the four
// hosts measured on 2026-12-15 answered in 82 to 382 ms.
const servedTimeout = 5 * time.Second

// servedRead is what one host served in one pass.
type servedRead struct {
	once  sync.Once
	chain []*x509.Certificate
	err   error
}

// read is what the host of siteURL served in this pass, asked once whatever
// the number of sites behind it, and whether it was asked at all: a reader
// that is nil, a site with no host to name and a pass being stopped ask
// nothing, and none of them says anything about the site.
func (s *ServedSites) read(ctx context.Context, siteURL string, now time.Time) (*servedRead, bool) {
	if s == nil {
		return nil, false
	}
	u, err := url.Parse(siteURL)
	if err != nil || u.Hostname() == "" {
		return nil, false
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		// GitHub's own address of a site that does not enforce HTTPS is
		// http://, and the site still serves its certificate on 443.
		port = "443"
	}
	address := net.JoinHostPort(host, port)
	s.mu.Lock()
	if s.hosts == nil {
		s.hosts = map[string]*servedRead{}
	}
	r, ok := s.hosts[address]
	if !ok {
		r = &servedRead{}
		s.hosts[address] = r
	}
	s.mu.Unlock()
	r.once.Do(func() {
		timeout := s.Timeout
		if timeout <= 0 {
			timeout = servedTimeout
		}
		proxyFor := s.Proxy
		if proxyFor == nil {
			proxyFor = httpx.ProxyFor
		}
		proxy, proxyErr := proxyFor(address)
		if proxyErr != nil {
			r.err = proxyErr
			return
		}
		state, handshakeErr := httpx.Handshake(ctx, proxy, address, host, s.Roots, func() time.Time { return now }, timeout)
		if handshakeErr != nil {
			r.chain, r.err = httpx.Unverified(handshakeErr), handshakeErr
			return
		}
		r.chain = state.PeerCertificates
	})
	if r.err != nil && ctx.Err() != nil {
		return nil, false
	}
	return r, true
}

// leaf is the certificate the host presented for itself, nil when it
// presented none.
func (r *servedRead) leaf() *x509.Certificate {
	if r == nil || len(r.chain) == 0 {
		return nil
	}
	return r.chain[0]
}

// namedCertificate is the certificate GitHub says it holds for a site.
type namedCertificate struct {
	State     string   `json:"state"`
	Domains   []string `json:"domains"`
	ExpiresAt string   `json:"expires_at"`
}

// issuerOf is who issued a certificate: the organization, or the common name
// of an issuer that names none.
func issuerOf(c *x509.Certificate) string {
	if len(c.Issuer.Organization) > 0 {
		return c.Issuer.Organization[0]
	}
	return c.Issuer.CommonName
}

// isNamed says whether leaf is the certificate GitHub names: it expires on the
// day GitHub says, and it covers every domain GitHub lists. GitHub names the
// day alone, which on 2026-12-15 was the UTC date of the served certificate's
// NotAfter on all three sites measured that serve GitHub's (jekyllrb.com,
// blog.rust-lang.org, mermaid.js.org).
func isNamed(leaf *x509.Certificate, domains []string, expires time.Time) bool {
	if !leaf.NotAfter.UTC().Truncate(24 * time.Hour).Equal(expires) {
		return false
	}
	for _, d := range domains {
		if leaf.VerifyHostname(d) != nil {
			return false
		}
	}
	return true
}

// servedNames is every name the leaf is valid for, its addresses after its
// domains.
func servedNames(leaf *x509.Certificate) []string {
	names := append([]string{}, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		names = append(names, ip.String())
	}
	return names
}

// servedProblem says in a few fixed words why a visitor would not get the
// site, so that the value is the same on every row with the same fault and a
// panel can list it: an error's own text names addresses and ports.
func servedProblem(err error, chain []*x509.Certificate, now time.Time) string {
	var (
		unknown  x509.UnknownAuthorityError
		hostname x509.HostnameError
		invalid  x509.CertificateInvalidError
		dns      *net.DNSError
		netErr   net.Error
		proxy    *httpx.ProxyRefusedError
		away     *httpx.ProxyUnreachableError
	)
	switch {
	case errors.As(err, &away):
		// Whatever the proxy answered, the site was never reached.
		return "proxy unreachable"
	case errors.As(err, &unknown):
		return "unknown authority"
	case errors.As(err, &hostname):
		return "not valid for this host"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		if len(chain) > 0 && now.Before(chain[0].NotBefore) {
			return "not valid yet"
		}
		return "expired"
	case errors.As(err, &invalid):
		return "invalid certificate"
	case errors.As(err, &dns) && dns.IsNotFound:
		// Only the resolver's answer that the name does not exist: a lookup
		// that timed out or a server that failed says nothing of the name.
		return "no such host"
	case errors.As(err, &proxy):
		return "proxy refused"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case len(chain) > 0:
		return "invalid certificate"
	}
	return "handshake failed"
}

// expiry is the day GitHub names, empty when it names no certificate.
func (n *namedCertificate) expiry() string {
	if n == nil {
		return ""
	}
	return n.ExpiresAt
}

// domains is what GitHub names the certificate for, none when it names no
// certificate.
func (n *namedCertificate) domains() []string {
	if n == nil {
		return nil
	}
	return n.Domains
}
