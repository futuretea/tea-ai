package foundation

import (
	"net"
	"net/netip"
	"strings"
)

// IsLoopbackHost reports whether host is localhost or a loopback IP
// (including bracketed IPv6, zone-qualified IPv6, and IPv4-mapped IPv6).
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.WithZone("").Unmap().IsLoopback()
}

// IsLoopbackAddr reports whether addr is a valid host:port targeting loopback.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	return IsLoopbackHost(host)
}
