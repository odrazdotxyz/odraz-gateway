package editor

import (
	"net/netip"
	"testing"
)

// Addresses that lead inside although they do not look private: reserved ranges, and IPv6 forms that carry an
// IPv4 address a translator or tunnel will deliver to.
func TestIsBlockedReservedAndEmbedded(t *testing.T) {
	for ip, want := range map[string]bool{
		// NAT64 (RFC 6052) and its local-use prefix
		"64:ff9b::a9fe:a9fe": true, "64:ff9b::a00:5": true, "64:ff9b::7f00:1": true, "64:ff9b:1::808:808": true,
		"64:ff9b::808:808": false, // a public address through NAT64: how an IPv6-only host reaches it
		// 6to4
		"2002:a00:1::1": true, "2002:a9fe:a9fe::": true, "2002:808:808::1": false,
		// IPv4-compatible, Teredo, site-local, discard
		"::10.0.0.1": true, "::127.0.0.1": true, "2001::1": true, "2001:0:4136:e378::1": true, "fec0::1": true, "100::1": true,
		// reserved IPv4
		"0.1.2.3": true, "192.0.0.8": true, "192.88.99.1": true, "198.18.0.1": true, "198.19.255.255": true, "240.0.0.1": true, "255.255.255.255": true,
		"::ffff:198.18.0.1": true,
		// still public
		"1.1.1.1": false, "198.20.0.1": false, "192.0.1.1": false, "223.255.255.254": false, "2001:4860:4860::8888": false, "2a00:1450::1": false,
	} {
		if got := IsBlocked(netip.MustParseAddr(ip)); got != want {
			t.Errorf("IsBlocked(%s) = %v, want %v", ip, got, want)
		}
	}
}
