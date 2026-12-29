package daemon

import (
	"net/http"
	"strings"
	"testing"
)

func FuzzResolveClientIP(f *testing.F) {
	f.Add("198.51.100.1", "192.0.2.9", "203.0.113.7")
	f.Add("bad-hop, 198.51.100.2", "198.51.100.3", "203.0.113.7:54321")
	f.Add("2001:db8::1%eth0", "2001:db8::2%en0", "::ffff:c000:02fe")
	f.Add("", "192.0.2.254", "2001:db8::9, 127.0.0.1")

	trusted := parseTrustedProxies([]string{"127.0.0.1/32", "::1/128"})
	f.Fuzz(func(t *testing.T, spoofLeft, spoofRealIP, rawXFF string) {
		// 1. Untrusted TCP peer must NEVER honor X-Forwarded-For or X-Real-IP.
		rUntrusted, _ := http.NewRequest(http.MethodGet, "/_internal/health", nil)
		rUntrusted.RemoteAddr = "198.51.100.55:43210"
		rUntrusted.Header.Set("X-Forwarded-For", rawXFF)
		rUntrusted.Header.Set("X-Real-IP", spoofRealIP)
		if got := resolveClientIP(rUntrusted, trusted); got != "198.51.100.55" {
			t.Fatalf("untrusted peer honored headers: got=%q want=198.51.100.55", got)
		}

		// 2. Trusted local proxy chain appending real client IP 203.0.113.7 followed by
		//    another trusted hop (127.0.0.1) must exercise right-to-left skipping and
		//    ALWAYS resolve to 203.0.113.7 regardless of client-forged left hops or X-Real-IP.
		rTrusted, _ := http.NewRequest(http.MethodGet, "/_internal/health", nil)
		rTrusted.RemoteAddr = "127.0.0.1:43210"
		rTrusted.Header.Add("X-Forwarded-For", spoofLeft)
		rTrusted.Header.Add("X-Forwarded-For", "203.0.113.7")
		rTrusted.Header.Add("X-Forwarded-For", "127.0.0.1")
		rTrusted.Header.Set("X-Real-IP", spoofRealIP)
		if got := resolveClientIP(rTrusted, trusted); got != "203.0.113.7" {
			t.Fatalf("forged left XFF/X-Real-IP bypassed rightmost untrusted hop: spoofLeft=%q realIP=%q got=%q", spoofLeft, spoofRealIP, got)
		}

		// 3. Differential invariance: X-Real-IP must have ZERO effect on resolveClientIP
		//    for arbitrary rawXFF (including hex IPv4-mapped IPv6), and output must never retain %zone.
		rWithReal, _ := http.NewRequest(http.MethodGet, "/_internal/health", nil)
		rWithReal.RemoteAddr = "127.0.0.1:43210"
		rWithReal.Header.Set("X-Forwarded-For", rawXFF)
		rWithReal.Header.Set("X-Real-IP", spoofRealIP)

		rWithoutReal, _ := http.NewRequest(http.MethodGet, "/_internal/health", nil)
		rWithoutReal.RemoteAddr = "127.0.0.1:43210"
		rWithoutReal.Header.Set("X-Forwarded-For", rawXFF)

		gotWith := resolveClientIP(rWithReal, trusted)
		gotWithout := resolveClientIP(rWithoutReal, trusted)
		if gotWith != gotWithout {
			t.Fatalf("X-Real-IP influenced resolveClientIP: rawXFF=%q spoofRealIP=%q with=%q without=%q", rawXFF, spoofRealIP, gotWith, gotWithout)
		}
		if strings.Contains(gotWith, "%") {
			t.Fatalf("resolved IP retained zone qualifier: %q", gotWith)
		}
	})
}
