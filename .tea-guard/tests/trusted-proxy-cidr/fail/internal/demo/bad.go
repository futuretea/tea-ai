package demo

import (
	"net"
	"net/netip"
)

func bad1(raw string) netip.Prefix         { return netip.MustParsePrefix(raw) }
func bad2(raw string) (net.IP, *net.IPNet) { ip, n, _ := net.ParseCIDR(raw); return ip, n }
