package httpx

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Handshake opens a TLS connection to address, presenting serverName, and
// closes it once the handshake is done, sending nothing after it: what it is
// for is the certificate a site serves its visitors, and that is all a
// handshake needs.
//
// The connection is its own, as every client of this program's is, and never
// carries a token, which is the API's alone. It goes the way a browser on the
// same machine would: straight to the host, or, where proxy names one, through
// a tunnel of that proxy, a CONNECT of an http:// or https:// proxy and a
// SOCKS5 CONNECT of a socks5:// or socks5h:// one, the schemes the API
// client's transport takes from the environment (ProxyFor). On a network
// whose only way out is a proxy, a direct dial reached no site, and every site
// was written as one whose host did not answer. A proxy that cannot be reached
// is a *ProxyUnreachableError, so that it is not read as every site's host
// refusing or not answering.
//
// The certificate is verified as a browser would, for serverName against
// roots (nil is the system's) at the instant at hands it, so a verdict is
// dated by the caller's clock and not the wall's. A certificate that does not
// verify ends the handshake with a *tls.CertificateVerificationError, which
// still carries what the server presented, so the caller can say what it was.
func Handshake(ctx context.Context, proxy *url.URL, address, serverName string, roots *x509.CertPool, at func() time.Time, timeout time.Duration) (tls.ConnectionState, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := reach(ctx, proxy, address)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	// The handshake is what was asked for and it is done: a close that fails
	// says nothing about the certificate.
	defer func() { _ = conn.Close() }()
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: serverName,
		RootCAs:    roots,
		Time:       at,
		MinVersion: tls.VersionTLS12,
	})
	if refused := tlsConn.HandshakeContext(ctx); refused != nil {
		return tls.ConnectionState{}, refused
	}
	return tlsConn.ConnectionState(), nil
}

// ProxyFor is the proxy the environment names for a TLS connection to
// address, as the API client's transport reads HTTPS_PROXY and NO_PROXY, and
// nil where it names none.
func ProxyFor(address string) (*url.URL, error) {
	return http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: address}})
}

// ProxyRefusedError is a proxy that would not open the tunnel asked of it:
// a status other than 200 to the CONNECT, or a scheme this tunnel cannot
// speak.
type ProxyRefusedError struct{ Reason string }

func (e *ProxyRefusedError) Error() string { return "the proxy refused the tunnel: " + e.Reason }

// ProxyUnreachableError is a proxy the handshake could not reach, could not
// shake hands with when it is an https:// one, or that hung up or went quiet
// before it opened the tunnel: nothing was asked of any site, so it says
// nothing about one.
//
// It does not unwrap to what failed, on purpose: the certificate an https://
// proxy presented and a machine does not trust would otherwise be read as the
// site's, its issuer and its fault written on the site's row.
type ProxyUnreachableError struct{ Err error }

func (e *ProxyUnreachableError) Error() string {
	return "the proxy could not be reached: " + e.Err.Error()
}

// proxyPorts is the port each scheme a tunnel is asked of listens on when its
// address names none, as the API client's transport assumes.
var proxyPorts = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}

// reach is a connection that leads to address: dialed, or tunneled through
// proxy.
func reach(ctx context.Context, proxy *url.URL, address string) (net.Conn, error) {
	dialer := &net.Dialer{}
	if proxy == nil {
		return dialer.DialContext(ctx, "tcp", address)
	}
	port, known := proxyPorts[proxy.Scheme]
	if !known {
		// Dialing around a proxy this tunnel cannot speak would be the
		// direct route the environment says is not there.
		return nil, &ProxyRefusedError{Reason: "scheme " + proxy.Scheme + " is not one a tunnel is asked of"}
	}
	if proxy.Port() != "" {
		port = proxy.Port()
	}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(proxy.Hostname(), port))
	if err != nil {
		return nil, &ProxyUnreachableError{Err: err}
	}
	if proxy.Scheme == "https" {
		toProxy := tls.Client(conn, &tls.Config{ServerName: proxy.Hostname(), MinVersion: tls.VersionTLS12})
		if refused := toProxy.HandshakeContext(ctx); refused != nil {
			_ = conn.Close()
			return nil, &ProxyUnreachableError{Err: refused}
		}
		conn = toProxy
	}
	ask := connect
	if proxy.Scheme == "socks5" || proxy.Scheme == "socks5h" {
		ask = socksConnect
	}
	if failed := ask(ctx, conn, proxy, address); failed != nil {
		_ = conn.Close()
		// A proxy that hung up or went quiet before the tunnel opened is
		// as unreached as one that never answered: no site was asked yet.
		if _, refused := errors.AsType[*ProxyRefusedError](failed); !refused {
			failed = &ProxyUnreachableError{Err: failed}
		}
		return nil, failed
	}
	return conn, nil
}

// connect asks the proxy on conn for a tunnel to address and reads its
// answer, which ends before the tunnel carries anything: the server speaks
// only once the client's hello reaches it.
func connect(ctx context.Context, conn net.Conn, proxy *url.URL, address string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: http.Header{},
	}
	if user := proxy.User; user != nil {
		password, _ := user.Password()
		req.Header.Set("Proxy-Authorization",
			"Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	if err := req.Write(conn); err != nil {
		return err
	}
	answer := bufio.NewReader(conn)
	resp, err := http.ReadResponse(answer, req)
	if err != nil {
		return err
	}
	// A 200 to CONNECT has no body, and reading one would wait for the
	// server's first words, which never come before the client's hello.
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return &ProxyRefusedError{Reason: fmt.Sprintf("it answered %d to CONNECT", resp.StatusCode)}
	}
	// Bytes read past the answer would be the server's, lost to the
	// handshake that comes next.
	if answer.Buffered() > 0 {
		return &ProxyRefusedError{Reason: "it sent more than its answer to CONNECT"}
	}
	return nil
}

// Unverified is the chain a server presented when the handshake ended because
// it did not verify, and nil for any other failure.
func Unverified(err error) []*x509.Certificate {
	if refused, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return refused.UnverifiedCertificates
	}
	return nil
}
