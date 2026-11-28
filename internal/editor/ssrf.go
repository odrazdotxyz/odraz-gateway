package editor

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlocked means an address is not allowed because it is private, loopback, link-local or otherwise internal.
var ErrBlocked = errors.New("editor: address not allowed (private or internal)")

func prefixes(list ...string) (out []netip.Prefix) {
	for _, p := range list {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

// reserved are the special-purpose ranges the methods of netip.Addr do not cover.
var reserved = prefixes(
	"0.0.0.0/8",      // "this network"
	"100.64.0.0/10",  // carrier-grade NAT
	"192.0.0.0/24",   // IETF protocol assignments
	"192.88.99.0/24", // 6to4 relays
	"198.18.0.0/15",  // benchmarking
	"240.0.0.0/4",    // reserved, with the broadcast address
	"::/96",          // IPv4-compatible
	"64:ff9b:1::/48", // NAT64 for local use
	"100::/64",       // discard
	"2001::/32",      // Teredo
	"fec0::/10",      // site-local
)

// IPv6 forms that carry an IPv4 address which a translator or relay delivers to.
var (
	nat64   = netip.MustParsePrefix("64:ff9b::/96") // the address is the last four bytes
	sixToIv = netip.MustParsePrefix("2002::/16")    // it follows the prefix
)

// IsBlocked reports whether ip is an address a user-supplied URL must not reach.
func IsBlocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return true
		}
	}
	b := ip.As16()
	switch {
	case nat64.Contains(ip): // how an IPv6-only host reaches public IPv4 addresses: judged by the one inside
		return IsBlocked(netip.AddrFrom4([4]byte(b[12:16])))
	case sixToIv.Contains(ip):
		return IsBlocked(netip.AddrFrom4([4]byte(b[2:6])))
	}
	return false
}

// ParseURL checks that raw is an http(s) URL with a host and no credentials, and returns it without a
// trailing slash. It does not resolve names: the connection itself is checked by NewClient.
func ParseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("the editor URL must look like https://editor.example.com")
	}
	u.RawQuery, u.Fragment = "", ""
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// NewClient returns an HTTP client for talking to the editor server. Unless allowPrivate is set it refuses to
// connect to private and internal addresses. The check runs on the address actually dialled, after name
// resolution, so a name that later resolves somewhere else (DNS rebinding) is caught too. It never follows
// redirects and never uses a proxy from the environment.
func NewClient(allowPrivate bool, timeout time.Duration) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	if !allowPrivate {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return ErrBlocked
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || IsBlocked(ip) {
				return ErrBlocked
			}
			return nil
		}
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{DialContext: d.DialContext, Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// SameOrigin reports whether raw is an absolute URL on the same scheme, host and port as base.
func SameOrigin(base *url.URL, raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && strings.EqualFold(u.Scheme, base.Scheme) && strings.EqualFold(u.Host, base.Host)
}
