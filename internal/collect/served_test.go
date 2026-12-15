package collect

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/ghchronicle/v2/internal/httpx"
	"github.com/jmrplens/ghchronicle/v2/internal/sink"
)

// testCA signs the certificates a test calls valid, and is the only root the
// reader is given, so nothing here depends on the machine's own roots.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Organization: []string{"Test Trust Services"}, CommonName: "TT1"},
		NotBefore:    testNow.AddDate(-1, 0, 0), NotAfter: testNow.AddDate(5, 0, 0),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return testCA{cert: cert, key: key, pool: pool}
}

func serial(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// leaf is a server certificate for names, valid between the two instants and
// signed by ca, or by itself when ca is nil.
func leaf(t *testing.T, ca *testCA, names []string, from, until time.Time) tls.Certificate {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: serial(t),
		Subject:      pkix.Name{Organization: []string{"Somebody"}, CommonName: names[0]},
		NotBefore:    from, NotAfter: until,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	parent, signer := tmpl, key
	if ca != nil {
		parent, signer = ca.cert, ca.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// siteServer is a TLS server presenting cert, which counts the connections it
// was asked for and keeps the host name each handshake presented.
type siteServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	sni   []string
	conns int
}

func newSiteServer(t *testing.T, cert tls.Certificate) *siteServer {
	t.Helper()
	s := &siteServer{srv: httptest.NewUnstartedServer(http.NotFoundHandler())}
	// The certificate twice: a handshake that names no host, as one with an
	// address does not, is served Certificates and never asks
	// GetCertificate, which keeps the name every other one presented.
	s.srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			s.mu.Lock()
			s.sni = append(s.sni, hello.ServerName)
			s.mu.Unlock()
			return &cert, nil
		},
	}
	// The reader hangs up after the handshake and refuses the certificates
	// it does not trust, which the server would print on every case.
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.mu.Lock()
			s.conns++
			s.mu.Unlock()
		}
	}
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	return s
}

func (s *siteServer) port() string {
	_, port, _ := net.SplitHostPort(s.srv.Listener.Addr().String())
	return port
}

// connections is how many times the host was dialed.
func (s *siteServer) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

func (s *siteServer) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sni...)
}

// pagesAt answers the repository's Pages endpoint with a site at siteURL
// whose certificate GitHub names as expiring on expires for domains.
func pagesAt(t *testing.T, f *fixtureServer, siteURL, expires string, domains ...string) {
	t.Helper()
	cert := "null"
	if expires != "" {
		named, err := json.Marshal(namedCertificate{State: "bad_authz", Domains: domains, ExpiresAt: expires})
		if err != nil {
			t.Fatal(err)
		}
		cert = string(named)
	}
	f.handle("/repos/octocat/hello-world/pages", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"status":null,"cname":null,"html_url":%q,"build_type":"workflow",`+
			`"public":true,"https_enforced":true,"https_certificate":%s}`, siteURL, cert)
	})
}

// servedRow is the gh_pages row one inventory pass writes for a site at
// siteURL, read through served.
func servedRow(t *testing.T, served *ServedSites, siteURL, expires string, domains ...string) sink.Point {
	t.Helper()
	f := newFixtureServer(t)
	inventoryRoutes(f)
	pagesAt(t, f, siteURL, expires, domains...)
	repo := testRepo
	repo.HasPages = true
	points, err := RepoInventory{Served: served}.Collect(ctx(t), f.Client, repo, testNow)
	if err != nil {
		t.Fatalf("a site that cannot be read failed the family: %v", err)
	}
	return only(t, points, "gh_pages")[0]
}

// The certificates each kind of host below presents are valid from a month
// before testNow to two months after it, unless the case is their expiry.
var (
	servedFrom  = testNow.AddDate(0, -1, 0)
	servedUntil = testNow.AddDate(0, 2, 0)
	// 2026-11-08 00:00 UTC is 61 days after the day of testNow, 2026-09-08.
	servedDaysLeft = int64(startOfDay(servedUntil).Sub(startOfDay(testNow)).Hours() / 24)
)

// TestServedCertificateValidForItsHost is the one kind of host below whose
// certificate a browser takes: it is valid, says who issued it, the names it
// covers and its days left, and the handshake presented the site's host.
func TestServedCertificateValidForItsHost(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	site := newSiteServer(t, leaf(t, &ca, []string{"localhost"}, servedFrom, servedUntil))
	p := servedRow(t, &ServedSites{Roots: ca.pool}, "https://localhost:"+site.port()+"/project/", "")
	if p.Fields["served_valid"] != true || hasField(p, "served_error") {
		t.Errorf("a valid certificate wrote %v", p.Fields)
	}
	if p.Fields["served_issuer"] != "Test Trust Services" || p.Fields["served_issuer_cn"] != "TT1" ||
		p.Fields["served_domains"] != "localhost" || fieldInt(t, p, "served_days_left") != servedDaysLeft {
		t.Errorf("fields = %v, want the issuer, the names and %d days", p.Fields, servedDaysLeft)
	}
	// GitHub names no certificate for the site, so whether it is GitHub's is
	// not a question this row can answer.
	if hasField(p, "served_by_github") {
		t.Errorf("served_by_github = %v with no certificate named", p.Fields["served_by_github"])
	}
	if got := site.asked(); len(got) != 1 || got[0] != "localhost" {
		t.Errorf("the handshakes presented %q, want the site's host once", got)
	}
}

// TestServedCertificatesABrowserRefuses are the kinds of host that present a
// certificate a browser does not take: self-signed, expired, and one for
// another host. Each is written as not valid, with why in a few fixed words
// and what it is beside it, and none fails the family.
func TestServedCertificatesABrowserRefuses(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	for _, c := range []struct {
		name      string
		cert      tls.Certificate
		why, cn   string
		days      int64
		certNames string
	}{
		{
			"self-signed", leaf(t, nil, []string{"127.0.0.1"}, servedFrom, servedUntil),
			"unknown authority", "127.0.0.1", servedDaysLeft, "127.0.0.1",
		},
		{
			"expired", leaf(t, &ca, []string{"127.0.0.1"}, servedFrom, testNow.AddDate(0, 0, -3)),
			"expired", "TT1", -3, "127.0.0.1",
		},
		{
			"for another host", leaf(t, &ca, []string{"elsewhere.example"}, servedFrom, servedUntil),
			"not valid for this host", "TT1", servedDaysLeft, "elsewhere.example",
		},
	} {
		site := newSiteServer(t, c.cert)
		p := servedRow(t, &ServedSites{Roots: ca.pool}, "https://127.0.0.1:"+site.port()+"/", "")
		if p.Fields["served_valid"] != false || p.Fields["served_error"] != c.why ||
			p.Fields["served_issuer_cn"] != c.cn || p.Fields["served_domains"] != c.certNames ||
			fieldInt(t, p, "served_days_left") != c.days {
			t.Errorf("%s: wrote %v, want %q, issued by %s for %s with %d days",
				c.name, p.Fields, c.why, c.cn, c.certNames, c.days)
		}
	}
}

// TestServedHostThatRefuses is a host that does not answer: the row says so,
// carries nothing a certificate would have told, keeps GitHub's answer whole,
// and the family does not fail.
func TestServedHostThatRefuses(t *testing.T) {
	t.Parallel()
	// Port 0 is connected to on no system, so nothing can answer it, where a
	// port a listener here freed can be taken by another test's server before
	// the dial, as one was on CI for TestServedProxyThatCannotBeReached.
	p := servedRow(t, &ServedSites{}, "https://127.0.0.1:0/", "2027-01-12", "docs.example.com")
	if p.Fields["served_valid"] != false {
		t.Errorf("a host that refused wrote %v", p.Fields)
	}
	// Linux answers port 0 with the refusal itself (measured on 2026-12-15);
	// the other systems name it with errors of their own.
	if want := "connection refused"; runtime.GOOS == "linux" && p.Fields["served_error"] != want {
		t.Errorf("served_error = %v, want %q", p.Fields["served_error"], want)
	}
	for _, absent := range []string{"served_issuer", "served_days_left", "served_domains", "served_by_github"} {
		if hasField(p, absent) {
			t.Errorf("%s = %v, with no certificate read", absent, p.Fields[absent])
		}
	}
	if p.Fields["cert_state"] != "bad_authz" || !hasField(p, "cert_days_left") {
		t.Errorf("fields = %v, want GitHub's certificate beside the failure", p.Fields)
	}
}

// TestServedCertificateIsGitHubs tells the certificate GitHub names from
// another one served at the same host: GitHub names its expiry by day and
// its domains, and only a leaf that expires that day and covers every one of
// them is GitHub's.
func TestServedCertificateIsGitHubs(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	until := time.Date(2026, 11, 20, 8, 16, 48, 0, time.UTC)
	site := newSiteServer(t, leaf(t, &ca, []string{"localhost", "www.localhost"}, testNow.AddDate(0, -2, 0), until))
	siteURL := "https://localhost:" + site.port() + "/"
	for _, c := range []struct {
		expires string
		domains []string
		want    bool
	}{
		{"2026-11-20", []string{"localhost", "www.localhost"}, true},
		{"2026-11-20", []string{"localhost"}, true},
		// A proxy's certificate for the same host, renewed on another day.
		{"2026-10-13", []string{"localhost"}, false},
		{"2026-11-20", []string{"localhost", "docs.localhost"}, false},
	} {
		p := servedRow(t, &ServedSites{Roots: ca.pool}, siteURL, c.expires, c.domains...)
		if p.Fields["served_by_github"] != c.want {
			t.Errorf("GitHub naming %v to %s: served_by_github = %v, want %v",
				c.domains, c.expires, p.Fields["served_by_github"], c.want)
		}
	}
}

// TestServedSitesAskEachHostOncePerPass holds the cost of a project site:
// every site under one host is served the same certificate, so a pass asks
// the host once and writes the answer on each of them, and the next pass asks
// again.
func TestServedSitesAskEachHostOncePerPass(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	site := newSiteServer(t, leaf(t, &ca, []string{"localhost"}, testNow.AddDate(0, -1, 0), testNow.AddDate(0, 2, 0)))
	pass := &ServedSites{Roots: ca.pool}
	for _, path := range []string{"/", "/one/", "/two/"} {
		p := servedRow(t, pass, "https://localhost:"+site.port()+path, "")
		if p.Fields["served_valid"] != true {
			t.Errorf("the site at %s wrote %v", path, p.Fields)
		}
	}
	if got := site.connections(); got != 1 {
		t.Errorf("three sites under one host cost %d handshakes in one pass, want 1", got)
	}
	servedRow(t, &ServedSites{Roots: ca.pool}, "https://localhost:"+site.port()+"/", "")
	if got := site.connections(); got != 2 {
		t.Errorf("the next pass made %d handshakes in all, want it to ask again", got)
	}
}

// TestNoServedReaderAsksNoHost is what the existing callers of the collector
// rely on: without a reader no host is asked and no served field is written.
func TestNoServedReaderAsksNoHost(t *testing.T) {
	t.Parallel()
	site := newSiteServer(t, leaf(t, nil, []string{"127.0.0.1"}, testNow.AddDate(0, -1, 0), testNow.AddDate(0, 2, 0)))
	p := servedRow(t, nil, "https://127.0.0.1:"+site.port()+"/", "")
	if hasField(p, "served_valid") || site.connections() != 0 {
		t.Errorf("a collector with no reader asked the host %d times and wrote %v", site.connections(), p.Fields)
	}
}

// connectProxy is an HTTP proxy that opens a CONNECT tunnel, or answers
// status instead when it is not 200, and keeps what each request asked.
type connectProxy struct {
	addr   string
	status int
	// to is where the tunnel leads whatever host it was asked for, empty
	// for that host: a name no resolver here knows reaches a test's site.
	to    string
	mu    sync.Mutex
	asked []string
	auth  []string
}

func newConnectProxy(t *testing.T, status int, to string) *connectProxy {
	t.Helper()
	p := &connectProxy{status: status, to: to}
	p.addr = listen(t, p.serve)
	return p
}

// listen serves each connection to a new address of the loopback with serve,
// and is that address.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, acceptErr := l.Accept()
			if acceptErr != nil {
				return
			}
			go serve(conn)
		}
	}()
	return l.Addr().String()
}

// tunnel carries bytes both ways between conn and target until either side
// stops.
func tunnel(conn, target net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(target, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, target); done <- struct{}{} }()
	<-done
}

func (p *connectProxy) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	req, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil {
		return
	}
	p.mu.Lock()
	p.asked = append(p.asked, req.Method+" "+req.Host)
	p.auth = append(p.auth, req.Header.Get("Proxy-Authorization"))
	p.mu.Unlock()
	if p.status != http.StatusOK || req.Method != http.MethodConnect {
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d Refused\r\nContent-Length: 0\r\n\r\n", p.status)
		return
	}
	to := req.Host
	if p.to != "" {
		to = p.to
	}
	target, err := (&net.Dialer{}).Dial("tcp", to)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer func() { _ = target.Close() }()
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
	tunnel(conn, target)
}

func (p *connectProxy) requests() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...), append([]string(nil), p.auth...)
}

// TestServedHandshakeGoesThroughTheProxy is a network whose only way out is a
// proxy: the handshake is tunneled through the one named for the host, with
// its credentials, and reads the certificate the site serves, where a direct
// dial would have written every site as one whose host did not answer.
func TestServedHandshakeGoesThroughTheProxy(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	site := newSiteServer(t, leaf(t, &ca, []string{"localhost"}, servedFrom, servedUntil))
	proxy := newConnectProxy(t, http.StatusOK, "")
	address := "localhost:" + site.port()
	var named []string
	served := &ServedSites{Roots: ca.pool, Proxy: func(a string) (*url.URL, error) {
		named = append(named, a)
		return &url.URL{Scheme: "http", Host: proxy.addr, User: url.UserPassword("me", "secret")}, nil
	}}
	p := servedRow(t, served, "https://"+address+"/", "")
	if p.Fields["served_valid"] != true || fieldInt(t, p, "served_days_left") != servedDaysLeft {
		t.Errorf("a site reached through the proxy wrote %v", p.Fields)
	}
	asked, auth := proxy.requests()
	if len(asked) != 1 || asked[0] != "CONNECT "+address {
		t.Errorf("the proxy was asked %q, want one CONNECT to %s", asked, address)
	}
	if len(auth) != 1 || auth[0] != "Basic bWU6c2VjcmV0" {
		t.Errorf("the proxy was handed %q, want the credentials its address carries", auth)
	}
	if len(named) != 1 || named[0] != address {
		t.Errorf("the proxy was looked up for %q, want the site's host and port", named)
	}
	if got := site.asked(); len(got) != 1 || got[0] != "localhost" {
		t.Errorf("the handshake through the tunnel presented %q, want the site's host", got)
	}
}

// TestServedProxyThatRefuses is a proxy that will not open the tunnel: the
// site is written with that reason, which is not a fault of its certificate,
// and nothing fails.
func TestServedProxyThatRefuses(t *testing.T) {
	t.Parallel()
	proxy := newConnectProxy(t, http.StatusProxyAuthRequired, "")
	served := &ServedSites{Proxy: func(string) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: proxy.addr}, nil
	}}
	p := servedRow(t, served, "https://docs.example.com/", "")
	if p.Fields["served_valid"] != false || p.Fields["served_error"] != "proxy refused" {
		t.Errorf("a proxy that refused wrote %v", p.Fields)
	}
	if asked, _ := proxy.requests(); len(asked) != 1 || asked[0] != "CONNECT docs.example.com:443" {
		t.Errorf("the proxy was asked %q, want a CONNECT to the site's host on 443", asked)
	}
}

// socksProxy is a SOCKS5 proxy that asks for user and password when user is
// not empty, opens the tunnel to to, or answers reply instead when it is not
// 0, and keeps what each request asked and each login it was handed.
type socksProxy struct {
	addr           string
	user, password string
	reply          byte
	to             string
	mu             sync.Mutex
	asked          []string
	logins         []string
}

func newSocksProxy(t *testing.T, user, password string, reply byte, to string) *socksProxy {
	t.Helper()
	p := &socksProxy{user: user, password: password, reply: reply, to: to}
	p.addr = listen(t, p.serve)
	return p
}

// field reads one length-prefixed field of a SOCKS5 message.
func field(conn net.Conn) (string, error) {
	var n [1]byte
	if _, err := io.ReadFull(conn, n[:]); err != nil {
		return "", err
	}
	b := make([]byte, n[0])
	_, err := io.ReadFull(conn, b)
	return string(b), err
}

func (p *socksProxy) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	var hello [1]byte
	if _, err := io.ReadFull(conn, hello[:]); err != nil || hello[0] != 5 {
		return
	}
	methods, err := field(conn)
	if err != nil {
		return
	}
	method := byte(0)
	if p.user != "" {
		method = 2
		if !strings.ContainsRune(methods, 2) {
			_, _ = conn.Write([]byte{5, 0xff})
			return
		}
	}
	_, _ = conn.Write([]byte{5, method})
	if method == 2 {
		var version [1]byte
		if _, err = io.ReadFull(conn, version[:]); err != nil {
			return
		}
		name, nameErr := field(conn)
		password, passwordErr := field(conn)
		if nameErr != nil || passwordErr != nil {
			return
		}
		p.mu.Lock()
		p.logins = append(p.logins, name+":"+password)
		p.mu.Unlock()
		if name != p.user || password != p.password {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	}
	var req [4]byte
	if _, err = io.ReadFull(conn, req[:]); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 3:
		if host, err = field(conn); err != nil {
			return
		}
	case 1, 4:
		ip := make([]byte, map[byte]int{1: 4, 4: 16}[req[3]])
		if _, err = io.ReadFull(conn, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	}
	var port [2]byte
	if _, err = io.ReadFull(conn, port[:]); err != nil {
		return
	}
	p.mu.Lock()
	p.asked = append(p.asked, fmt.Sprintf("%d %s", req[1],
		net.JoinHostPort(host, strconv.Itoa(int(port[0])<<8|int(port[1])))))
	p.mu.Unlock()
	if p.reply != 0 {
		_, _ = conn.Write([]byte{5, p.reply, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	target, err := (&net.Dialer{}).Dial("tcp", p.to)
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = target.Close() }()
	// The address it bound, by name, which the reader has to read past.
	_, _ = conn.Write(append(append([]byte{5, 0, 0, 3, 13}, "bound.example"...), 0x04, 0x38))
	tunnel(conn, target)
}

func (p *socksProxy) requests() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...), append([]string(nil), p.logins...)
}

// TestServedHandshakeGoesThroughASocksProxy is the same network with a SOCKS5
// proxy, which the API client's transport takes from HTTPS_PROXY too: the
// tunnel is asked of it by the site's name, which only the proxy may resolve,
// with the credentials its address carries.
func TestServedHandshakeGoesThroughASocksProxy(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	site := newSiteServer(t, leaf(t, &ca, []string{"site.example"}, servedFrom, servedUntil))
	for _, scheme := range []string{"socks5", "socks5h"} {
		proxy := newSocksProxy(t, "me", "secret", 0, site.srv.Listener.Addr().String())
		served := &ServedSites{Roots: ca.pool, Proxy: func(string) (*url.URL, error) {
			return &url.URL{Scheme: scheme, Host: proxy.addr, User: url.UserPassword("me", "secret")}, nil
		}}
		address := "site.example:" + site.port()
		p := servedRow(t, served, "https://"+address+"/", "")
		if p.Fields["served_valid"] != true || fieldInt(t, p, "served_days_left") != servedDaysLeft {
			t.Errorf("%s: a site reached through the proxy wrote %v", scheme, p.Fields)
		}
		asked, logins := proxy.requests()
		if len(asked) != 1 || asked[0] != "1 "+address {
			t.Errorf("%s: the proxy was asked %q, want one CONNECT to %s by name", scheme, asked, address)
		}
		if len(logins) != 1 || logins[0] != "me:secret" {
			t.Errorf("%s: the proxy was handed %q, want the credentials its address carries", scheme, logins)
		}
	}
	if got := site.asked(); len(got) != 2 || got[0] != "site.example" || got[1] != "site.example" {
		t.Errorf("the handshakes through the tunnels presented %q, want the site's host", got)
	}
}

// TestServedSocksProxyThatRefuses is a SOCKS5 proxy that will not open the
// tunnel, for the site or for the credentials it was handed: proxy refused, as
// for an HTTP proxy.
func TestServedSocksProxyThatRefuses(t *testing.T) {
	t.Parallel()
	for name, proxy := range map[string]*socksProxy{
		"refused":     newSocksProxy(t, "", "", 5, ""),
		"credentials": newSocksProxy(t, "me", "secret", 0, ""),
		"no login":    newSocksProxy(t, "me", "secret", 0, ""),
	} {
		user := url.UserPassword("me", "wrong")
		if name != "credentials" {
			user = nil
		}
		served := &ServedSites{Proxy: func(string) (*url.URL, error) {
			return &url.URL{Scheme: "socks5", Host: proxy.addr, User: user}, nil
		}}
		p := servedRow(t, served, "https://docs.example.com/", "")
		if p.Fields["served_valid"] != false || p.Fields["served_error"] != "proxy refused" {
			t.Errorf("%s: a SOCKS5 proxy that refused wrote %v", name, p.Fields)
		}
	}
}

// TestServedProxyThatCannotBeReached is a proxy that is not there: the
// network's refusal is the proxy's, and the site is written as proxy
// unreachable, not as a host that refused, since nothing reached it.
func TestServedProxyThatCannotBeReached(t *testing.T) {
	t.Parallel()
	// Port 0 is dialed nowhere, on every system: a port freed by a listener
	// of this test could be taken by another test's server before the dial,
	// which on CI answered the CONNECT as a refusal.
	const gone = "127.0.0.1:0"
	// An https:// proxy whose certificate the machine does not trust is not
	// reached either, and what it presented is not the site's.
	untrusted := newSiteServer(t, leaf(t, nil, []string{"127.0.0.1"}, servedFrom, servedUntil))
	// A proxy that hangs up before it answers the tunnel's request has not
	// reached any site either.
	hangsUp := listen(t, func(conn net.Conn) { _ = conn.Close() })
	for scheme, at := range map[string]string{
		"http": gone, "https": gone, "socks5": gone,
		"https untrusted": untrusted.srv.Listener.Addr().String(),
		"http hangs up":   hangsUp, "socks5 hangs up": hangsUp,
	} {
		served := &ServedSites{Proxy: func(string) (*url.URL, error) {
			return &url.URL{Scheme: strings.Fields(scheme)[0], Host: at}, nil
		}}
		p := servedRow(t, served, "https://docs.example.com/", "")
		if p.Fields["served_valid"] != false || p.Fields["served_error"] != "proxy unreachable" ||
			hasField(p, "served_issuer") {
			t.Errorf("%s: a proxy that could not be reached wrote %v", scheme, p.Fields)
		}
	}
}

// servedChild says the test is the process TestServedSitesAskTheEnvironment
// started, with an environment of its own.
const servedChild = "GHC_TEST_SERVED_CHILD"

// TestServedSitesAskTheEnvironment: a reader given no Proxy goes through the
// one HTTPS_PROXY names, honoring NO_PROXY. net/http reads the environment
// once per process, at its first request, and the fixtures of other tests
// have made one by now, so the test runs again in a process of its own,
// which sets the environment before anything asks.
func TestServedSitesAskTheEnvironment(t *testing.T) {
	if os.Getenv(servedChild) == "" {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), os.Args[0], //nolint:gosec // this test's own binary
			"-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), servedChild+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
			t.Fatalf("the test in a process of its own: %v\n%s", err, out)
		}
		return
	}
	ca := newTestCA(t)
	site := newSiteServer(t, leaf(t, &ca, []string{"site.example"}, servedFrom, servedUntil))
	proxy := newConnectProxy(t, http.StatusOK, site.srv.Listener.Addr().String())
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", "http://"+proxy.addr)
	t.Setenv("NO_PROXY", "direct.example")
	address := "site.example:" + site.port()
	p := servedRow(t, &ServedSites{Roots: ca.pool}, "https://"+address+"/", "")
	if p.Fields["served_valid"] != true {
		t.Errorf("a site behind the proxy the environment names wrote %v", p.Fields)
	}
	if asked, _ := proxy.requests(); len(asked) != 1 || asked[0] != "CONNECT "+address {
		t.Errorf("the proxy the environment names was asked %q, want one CONNECT to %s", asked, address)
	}
	if through, err := httpx.ProxyFor("direct.example:443"); err != nil || through != nil {
		t.Errorf("a host NO_PROXY names goes through %v (%v), want straight", through, err)
	}
}

// TestServedProblemTellsATimedOutLookupFromAMissingName: only the resolver's
// answer that the name does not exist is no such host. A lookup that timed
// out is written as timed out, and a resolver that failed otherwise, which
// says nothing of the name either, as the handshake that failed.
func TestServedProblemTellsATimedOutLookupFromAMissingName(t *testing.T) {
	t.Parallel()
	for want, err := range map[string]error{
		"timed out":    &net.OpError{Op: "dial", Err: &net.DNSError{Name: "docs.example.com", IsTimeout: true}},
		"no such host": &net.OpError{Op: "dial", Err: &net.DNSError{Name: "docs.example.com", IsNotFound: true}},
		"handshake failed": &net.OpError{Op: "dial", Err: &net.DNSError{
			Name: "docs.example.com", Err: "server misbehaving", IsTemporary: true,
		}},
	} {
		if got := servedProblem(err, nil, testNow); got != want {
			t.Errorf("%v was written as %q, want %q", err, got, want)
		}
	}
}

// TestAPassStoppedDuringTheHandshakeSaysSo: a pass stopped while a host was
// being asked writes the row without what the host served and returns the
// stop, so that a backfill does not record the repository as done and a
// resumed one asks the host again.
func TestAPassStoppedDuringTheHandshakeSaysSo(t *testing.T) {
	t.Parallel()
	c, cancel := context.WithCancel(ctx(t))
	defer cancel()
	// A host that takes the connection and stops the pass instead of
	// answering it.
	host := listen(t, func(conn net.Conn) {
		cancel()
		<-c.Done()
		_ = conn.Close()
	})
	f := newFixtureServer(t)
	inventoryRoutes(f)
	pagesAt(t, f, "https://"+host+"/", "")
	repo := testRepo
	repo.HasPages = true
	points, err := RepoInventory{Served: &ServedSites{}}.Collect(c, f.Client, repo, testNow)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a pass stopped during the handshake returned %v, want the stop", err)
	}
	if rows := only(t, points, "gh_pages"); hasField(rows[0], "served_valid") {
		t.Errorf("a host not heard from wrote %v", rows[0].Fields)
	}
}
