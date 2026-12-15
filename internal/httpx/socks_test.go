package httpx

import (
	"bytes"
	"strings"
	"testing"
)

// TestSocksAddressNamesTheHostAsSOCKS5Does: an address goes to the proxy as
// an address, anything else by name for the proxy to resolve, then the port,
// and a host or port SOCKS5 cannot carry is refused before anything is sent.
func TestSocksAddressNamesTheHostAsSOCKS5Does(t *testing.T) {
	t.Parallel()
	for address, want := range map[string][]byte{
		"192.0.2.7:443":    {1, 192, 0, 2, 7, 0x01, 0xbb},
		"[2001:db8::1]:80": {4, 0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 80},
		"docs.example:443": append(append([]byte{3, 12}, "docs.example"...), 0x01, 0xbb),
	} {
		got, err := socksAddress(address)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s went as %v (%v), want %v", address, got, err, want)
		}
	}
	for _, address := range []string{strings.Repeat("a", 256) + ".example:443", "docs.example:65536", "docs.example"} {
		if got, err := socksAddress(address); err == nil {
			t.Errorf("%s went as %v, want it refused", address, got)
		}
	}
}
