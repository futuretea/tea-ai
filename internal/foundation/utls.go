package foundation

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

const defaultUTLSHandshakeTimeout = 10 * time.Second

// ParseTLSFingerprint validates and canonicalizes an optional outbound uTLS
// fingerprint profile. Empty / "none" / "go" selects standard Go TLS ("").
func ParseTLSFingerprint(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "go":
		return "", nil
	case "chrome":
		return "chrome", nil
	case "firefox":
		return "firefox", nil
	case "safari":
		return "safari", nil
	case "ios":
		return "ios", nil
	case "edge":
		return "edge", nil
	case "random", "randomized":
		return "random", nil
	default:
		return "", fmt.Errorf("unsupported tls_fingerprint %q (expected chrome, firefox, safari, ios, edge, random, or none)", raw)
	}
}

// NormalizeTLSFingerprint returns the canonical uTLS profile name or the
// trimmed raw string when invalid (so callers still fail closed during parse).
func NormalizeTLSFingerprint(raw string) string {
	if norm, err := ParseTLSFingerprint(raw); err == nil {
		return norm
	}
	return strings.TrimSpace(raw)
}

func utlsClientHelloID(profile string, allowH2 bool) (utls.ClientHelloID, bool, error) {
	switch profile {
	case "chrome":
		return utls.HelloChrome_Auto, !allowH2, nil
	case "firefox":
		return utls.HelloFirefox_Auto, !allowH2, nil
	case "safari":
		return utls.HelloSafari_Auto, !allowH2, nil
	case "ios":
		return utls.HelloIOS_Auto, !allowH2, nil
	case "edge":
		return utls.HelloEdge_Auto, !allowH2, nil
	case "random":
		if !allowH2 {
			return utls.HelloRandomizedNoALPN, false, nil
		}
		return utls.HelloRandomizedALPN, false, nil
	default:
		return utls.ClientHelloID{}, false, fmt.Errorf("unsupported tls_fingerprint %q", profile)
	}
}

type utlsHandoffKey struct{}

type utlsHandoffSlot struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *utlsHandoffSlot) take() net.Conn {
	s.mu.Lock()
	c := s.conn
	s.conn = nil
	s.mu.Unlock()
	return c
}

func (s *utlsHandoffSlot) closeUnused() {
	if c := s.take(); c != nil {
		_ = c.Close()
	}
}

// utlsRoundTripper implements http.RoundTripper with uTLS ClientHello
// impersonation across HTTP/2, HTTP/1.1, WebSocket upgrades, and HTTP/SOCKS5
// proxies while preserving strict certificate verification and per-key pooling.
type utlsRoundTripper struct {
	profile               string
	proxyFn               func(*http.Request) (*url.URL, error)
	baseDial              func(ctx context.Context, network, addr string) (net.Conn, error)
	rootCAs               *tls.Config
	handshakeTimeout      time.Duration
	responseHeaderTimeout time.Duration
	plainTr               *http.Transport
	h1Tr                  *http.Transport
	h1UpgradeTr           *http.Transport
	h2Tr                  *http2.Transport //nolint:staticcheck // Go 1.26 http.Transport.DialTLSContext only type-asserts *tls.Conn for ALPN; x/net/http2 is required until go.mod >= 1.27.

	mu        sync.Mutex
	h2Conns   map[string][]*http2.ClientConn //nolint:staticcheck // Required with h2Tr for pre-handshaked *utls.UConn HTTP/2 multiplexing on Go 1.26.
	protoHint map[string]string
}

func newUTLSRoundTripper(profile string, baseTr *http.Transport) (http.RoundTripper, error) {
	if _, _, err := utlsClientHelloID(profile, true); err != nil {
		return nil, err
	}
	hsTimeout := baseTr.TLSHandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultUTLSHandshakeTimeout
	}
	var tlsBase *tls.Config
	if baseTr.TLSClientConfig != nil {
		tlsBase = &tls.Config{
			RootCAs:    baseTr.TLSClientConfig.RootCAs,
			MinVersion: baseTr.TLSClientConfig.MinVersion,
		}
	}
	rt := &utlsRoundTripper{
		profile:               profile,
		proxyFn:               baseTr.Proxy,
		baseDial:              baseTr.DialContext,
		rootCAs:               tlsBase,
		handshakeTimeout:      hsTimeout,
		responseHeaderTimeout: baseTr.ResponseHeaderTimeout,
		plainTr:               baseTr.Clone(),
		h2Tr: &http2.Transport{ //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
			ReadIdleTimeout: 30 * time.Second,
			PingTimeout:     15 * time.Second,
			IdleConnTimeout: baseTr.IdleConnTimeout,
		},
		h2Conns:   make(map[string][]*http2.ClientConn), //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
		protoHint: make(map[string]string),
	}
	rt.h1Tr = buildH1UTLSTransport(baseTr, rt.dialH1OrTakeHandoff)
	rt.h1UpgradeTr = buildH1UTLSTransport(baseTr, func(ctx context.Context, _, addr string) (net.Conn, error) {
		return rt.dialUTLS(ctx, addr, false)
	})
	return rt, nil
}

func buildH1UTLSTransport(baseTr *http.Transport, dialTLS func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	tr := baseTr.Clone()
	tr.Proxy = nil // Proxy tunneling is executed before the uTLS handshake.
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	tr.DialTLSContext = dialTLS
	return tr
}

func (rt *utlsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("nil request or URL")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return rt.plainTr.RoundTrip(req)
	}
	if req.URL.Hostname() == "" {
		return nil, errors.New("empty request host")
	}
	if isUpgradeRequest(req.Header) {
		return rt.h1UpgradeTr.RoundTrip(req)
	}
	addr := canonicalTLSAddr(req.URL)
	if cc := rt.getHealthyH2(addr); cc != nil {
		return rt.roundTripReusedH2(addr, cc, req)
	}
	if rt.isH1Hinted(addr) {
		return rt.h1Tr.RoundTrip(req)
	}
	return rt.probeAndRoundTrip(addr, req)
}

func (rt *utlsRoundTripper) probeAndRoundTrip(addr string, req *http.Request) (*http.Response, error) {
	uconn, err := rt.dialUTLS(req.Context(), addr, true)
	if err != nil {
		return nil, err
	}
	if uconn.ConnectionState().NegotiatedProtocol == http2.NextProtoTLS {
		cc, err := rt.h2Tr.NewClientConn(uconn) //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
		if err != nil {
			_ = uconn.Close()
			return nil, err
		}
		cc = rt.storeOrReuseH2(addr, cc)
		resp, err, _ := rt.roundTripH2(addr, cc, req)
		return resp, err
	}
	rt.setH1Hint(addr)
	slot := &utlsHandoffSlot{conn: uconn}
	defer slot.closeUnused()
	return rt.h1Tr.RoundTrip(req.WithContext(context.WithValue(req.Context(), utlsHandoffKey{}, slot)))
}

func (rt *utlsRoundTripper) dialH1OrTakeHandoff(ctx context.Context, _, addr string) (net.Conn, error) {
	if slot, ok := ctx.Value(utlsHandoffKey{}).(*utlsHandoffSlot); ok && slot != nil {
		if c := slot.take(); c != nil {
			return c, nil
		}
	}
	return rt.dialUTLS(ctx, addr, false)
}

func (rt *utlsRoundTripper) dialUTLS(ctx context.Context, addr string, allowH2 bool) (*utls.UConn, error) {
	rawConn, err := dialUTLSUnderlying(ctx, addr, rt.proxyFn, rt.baseDial, rt.rootCAs, rt.handshakeTimeout)
	if err != nil {
		return nil, err
	}
	uconn, err := wrapUTLSConn(rawConn, serverNameFromAddr(addr), rt.profile, allowH2, rt.rootCAs)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	hsCtx, cancel := context.WithTimeout(ctx, rt.handshakeTimeout)
	defer cancel()
	if err := uconn.HandshakeContext(hsCtx); err != nil {
		_ = uconn.Close()
		return nil, err
	}
	return uconn, nil
}

func wrapUTLSConn(rawConn net.Conn, serverName, profile string, allowH2 bool, tlsBase *tls.Config) (*utls.UConn, error) {
	helloID, stripH2ALPN, err := utlsClientHelloID(profile, allowH2)
	if err != nil {
		return nil, err
	}
	cfg := &utls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: false,
	}
	if tlsBase != nil {
		cfg.RootCAs = tlsBase.RootCAs
		cfg.MinVersion = tlsBase.MinVersion
	}
	if !stripH2ALPN && profile != "random" {
		return utls.UClient(rawConn, cfg, helloID), nil
	}
	spec, err := utls.UTLSIdToSpec(helloID)
	if err != nil {
		return nil, fmt.Errorf("build uTLS spec for %s: %w", profile, err)
	}
	if profile == "random" {
		ensureHybridKeyShare(&spec)
	}
	if stripH2ALPN {
		forceHTTP11ALPN(&spec)
	}
	uconn := utls.UClient(rawConn, cfg, utls.HelloCustom)
	if err := uconn.ApplyPreset(&spec); err != nil {
		return nil, fmt.Errorf("apply uTLS spec for %s: %w", profile, err)
	}
	return uconn, nil
}

// ensureHybridKeyShare works around utls v1.8.2's HelloRandomized* bug where
// X25519MLKEM768 can be advertised in SupportedCurves without a matching
// KeyShare, causing TLS 1.3 HelloRetryRequest failures against Go 1.24+/modern
// servers because utls does not support selecting X25519MLKEM768 in HRR.
func ensureHybridKeyShare(spec *utls.ClientHelloSpec) {
	var hasMLKEMKeyShare bool
	var curvesExt *utls.SupportedCurvesExtension
	for _, ext := range spec.Extensions {
		switch e := ext.(type) {
		case *utls.KeyShareExtension:
			for _, ks := range e.KeyShares {
				if ks.Group == utls.X25519MLKEM768 {
					hasMLKEMKeyShare = true
				}
			}
		case *utls.SupportedCurvesExtension:
			curvesExt = e
		}
	}
	if curvesExt == nil || hasMLKEMKeyShare {
		return
	}
	filtered := curvesExt.Curves[:0]
	for _, c := range curvesExt.Curves {
		if c != utls.X25519MLKEM768 {
			filtered = append(filtered, c)
		}
	}
	curvesExt.Curves = filtered
}

func forceHTTP11ALPN(spec *utls.ClientHelloSpec) {
	filtered := spec.Extensions[:0]
	hasALPN := false
	for _, ext := range spec.Extensions {
		switch e := ext.(type) {
		case *utls.ApplicationSettingsExtension, *utls.ApplicationSettingsExtensionNew:
			continue
		case *utls.ALPNExtension:
			e.AlpnProtocols = []string{"http/1.1"}
			hasALPN = true
		}
		filtered = append(filtered, ext)
	}
	if !hasALPN {
		filtered = append(filtered, &utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}})
	}
	spec.Extensions = filtered
}

func (rt *utlsRoundTripper) isH1Hinted(addr string) bool {
	rt.mu.Lock()
	v := rt.protoHint[addr] == "http/1.1"
	rt.mu.Unlock()
	return v
}

func (rt *utlsRoundTripper) setH1Hint(addr string) {
	rt.mu.Lock()
	rt.protoHint[addr] = "http/1.1"
	rt.mu.Unlock()
}

// CloseIdleConnections releases idle HTTP/1.1 and HTTP/2 uTLS sockets while
// draining any active HTTP/2 streams gracefully instead of force-aborting them.
func (rt *utlsRoundTripper) CloseIdleConnections() {
	rt.plainTr.CloseIdleConnections()
	rt.h1Tr.CloseIdleConnections()
	rt.h1UpgradeTr.CloseIdleConnections()
	rt.mu.Lock()
	var conns []*http2.ClientConn //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	for _, list := range rt.h2Conns {
		conns = append(conns, list...)
	}
	clear(rt.h2Conns)
	clear(rt.protoHint)
	rt.mu.Unlock()
	retireH2Conns(conns)
}
