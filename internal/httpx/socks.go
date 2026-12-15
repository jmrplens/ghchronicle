package httpx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

// The bytes of SOCKS5 (RFC 1928) and of its username and password
// subnegotiation (RFC 1929) that socksConnect speaks.
const (
	socksVersion      = 5
	socksNoAuth       = 0
	socksPassword     = 2
	socksNoMethod     = 0xff
	socksPasswordVer  = 1
	socksConnectCmd   = 1
	socksIPv4         = 1
	socksName         = 3
	socksIPv6         = 4
	socksSucceeded    = 0
	socksLongestField = 255
)

// socksReplies is what each failure a SOCKS5 server may answer a CONNECT with
// means, as RFC 1928 names them.
var socksReplies = map[byte]string{
	1: "general failure",
	2: "connection not allowed by ruleset",
	3: "network unreachable",
	4: "host unreachable",
	5: "connection refused",
	6: "TTL expired",
	7: "command not supported",
	8: "address type not supported",
}

// socksConnect asks the SOCKS5 proxy on conn for a tunnel to address, with
// the credentials the proxy's address carries where it carries any, and reads
// its answer, which ends before the tunnel carries anything.
//
// The host goes to the proxy by name, so that the proxy resolves it, as the
// API client's transport does for socks5:// and socks5h:// alike: on a
// network whose only way out is a proxy, the name may resolve nowhere else.
func socksConnect(ctx context.Context, conn net.Conn, proxy *url.URL, address string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	target, err := socksAddress(address)
	if err != nil {
		return err
	}
	if greetErr := socksGreet(conn, proxy.User); greetErr != nil {
		return greetErr
	}
	if _, err = conn.Write(append([]byte{socksVersion, socksConnectCmd, 0}, target...)); err != nil {
		return err
	}
	return socksAnswer(conn)
}

// socksGreet offers the proxy no authentication, and the username and
// password user carries where it is not nil, and logs in where the proxy
// chooses them.
func socksGreet(conn net.Conn, user *url.Userinfo) error {
	hello := []byte{socksVersion, 1, socksNoAuth}
	if user != nil {
		hello = []byte{socksVersion, 2, socksNoAuth, socksPassword}
	}
	if _, err := conn.Write(hello); err != nil {
		return err
	}
	var chosen [2]byte
	if _, err := io.ReadFull(conn, chosen[:]); err != nil {
		return err
	}
	switch {
	case chosen[0] != socksVersion:
		return &ProxyRefusedError{Reason: "it does not speak SOCKS5"}
	case chosen[1] == socksPassword && user != nil:
		return socksLogIn(conn, user)
	case chosen[1] != socksNoAuth:
		return &ProxyRefusedError{Reason: "it takes none of the ways offered to authenticate"}
	}
	return nil
}

// socksAnswer reads the proxy's answer to CONNECT, and past it the address
// and port it bound for the tunnel, set aside, since what comes after them is
// the site's.
func socksAnswer(conn net.Conn) error {
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return err
	}
	if head[0] != socksVersion {
		return &ProxyRefusedError{Reason: "it does not speak SOCKS5"}
	}
	if head[1] != socksSucceeded {
		reason, known := socksReplies[head[1]]
		if !known {
			reason = "reply " + strconv.Itoa(int(head[1]))
		}
		return &ProxyRefusedError{Reason: "it answered " + reason + " to CONNECT"}
	}
	var bound int
	switch head[3] {
	case socksIPv4:
		bound = net.IPv4len
	case socksIPv6:
		bound = net.IPv6len
	case socksName:
		var n [1]byte
		if _, err := io.ReadFull(conn, n[:]); err != nil {
			return err
		}
		bound = int(n[0])
	default:
		return &ProxyRefusedError{Reason: fmt.Sprintf("it bound an address of unknown type %d", head[3])}
	}
	_, err := io.CopyN(io.Discard, conn, int64(bound+2))
	return err
}

// socksLogIn hands the proxy the username and password the proxy's address
// carries.
func socksLogIn(conn net.Conn, user *url.Userinfo) error {
	password, _ := user.Password()
	name, nameErr := prefixed(user.Username())
	secret, secretErr := prefixed(password)
	if nameErr != nil || secretErr != nil {
		return &ProxyRefusedError{Reason: "its credentials are longer than SOCKS5 carries"}
	}
	if _, err := conn.Write(append(append([]byte{socksPasswordVer}, name...), secret...)); err != nil {
		return err
	}
	var status [2]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return err
	}
	if status[1] != socksSucceeded {
		return &ProxyRefusedError{Reason: "it refused the credentials"}
	}
	return nil
}

// errTooLong is a name or a credential longer than the one byte SOCKS5 counts
// it in.
var errTooLong = errors.New("longer than SOCKS5 carries")

// prefixed is s after the one byte of its length, as SOCKS5 carries a name
// or a credential.
func prefixed(s string) ([]byte, error) {
	if len(s) > socksLongestField {
		return nil, errTooLong
	}
	return append([]byte{byte(len(s))}, s...), nil //nolint:gosec // bounded by socksLongestField above
}

// socksAddress is address as a SOCKS5 request names it: an IP address as
// one, any other host by name, then the port.
func socksAddress(address string) ([]byte, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", portText, err)
	}
	var out []byte
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		kind := byte(socksIPv6)
		if ip.Is4() {
			kind = socksIPv4
		}
		out = append([]byte{kind}, ip.AsSlice()...)
	} else {
		name, tooLong := prefixed(host)
		if tooLong != nil {
			return nil, fmt.Errorf("host %q: %w", host, tooLong)
		}
		out = append([]byte{socksName}, name...)
	}
	return binary.BigEndian.AppendUint16(out, uint16(port)), nil
}
