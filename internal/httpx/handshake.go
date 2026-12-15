package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"
)

// Handshake opens a TLS connection to address, presenting serverName, and
// closes it once the handshake is done, sending nothing after it: what it is
// for is the certificate a site serves its visitors, and that is all a
// handshake needs.
//
// The connection is its own, as every client of this program's is, and goes
// straight to the host: not through a proxy from the environment, which is
// there for the GitHub API, and never with a token, which is the API's alone.
// The certificate is verified as a browser would, for serverName against
// roots (nil is the system's) at the instant at hands it, so a verdict is
// dated by the caller's clock and not the wall's. A certificate that does not
// verify ends the handshake with a *tls.CertificateVerificationError, which
// still carries what the server presented, so the caller can say what it was.
func Handshake(ctx context.Context, address, serverName string, roots *x509.CertPool, at func() time.Time, timeout time.Duration) (tls.ConnectionState, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config: &tls.Config{
			ServerName: serverName,
			RootCAs:    roots,
			Time:       at,
			MinVersion: tls.VersionTLS12,
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	// The handshake is what was asked for and it is done: a close that fails
	// says nothing about the certificate.
	defer func() { _ = conn.Close() }()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return tls.ConnectionState{}, fmt.Errorf("a TLS dial to %s answered a %T", address, conn)
	}
	return tlsConn.ConnectionState(), nil
}

// Unverified is the chain a server presented when the handshake ended because
// it did not verify, and nil for any other failure.
func Unverified(err error) []*x509.Certificate {
	if refused, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return refused.UnverifiedCertificates
	}
	return nil
}
