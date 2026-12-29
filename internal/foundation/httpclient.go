package foundation

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPClientOptions configures an outbound HTTP client created through the
// single repository gate (NewOutboundHTTPClient).
type HTTPClientOptions struct {
	Timeout               time.Duration
	ResponseHeaderTimeout time.Duration
	IdleConnTimeout       time.Duration
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	ProxyURL              string
	TLSFingerprint        string
	BaseTransport         http.RoundTripper
	IsolateTransport      bool
}

// NormalizeProxyKey canonicalizes an optional proxy_url ("direct" / "none" ->
// "direct", lowercasing scheme/host and trimming trailing slashes on valid URLs).
func NormalizeProxyKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "direct") || strings.EqualFold(trimmed, "none") {
		return "direct"
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" && u.User == nil {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		if u.Path == "/" {
			u.Path = ""
		}
		return u.String()
	}
	return trimmed
}

// ParseProxyURL validates an explicit proxy URL (http/https/socks5/socks5h,
// non-empty hostname, and no embedded credentials).
func ParseProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "@") {
		return nil, errors.New("proxy_url must not embed credentials")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("invalid proxy_url")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, fmt.Errorf("unsupported proxy_url scheme %q", u.Scheme)
	}
}

// NewOutboundHTTPClient is the single repository gate for constructing outbound
// HTTP clients. It unconditionally disables redirects (http.ErrUseLastResponse),
// clones transports cleanly, and fails closed on invalid proxy_url values.
func NewOutboundHTTPClient(opts HTTPClientOptions) (*http.Client, error) {
	tr, err := buildOutboundTransport(opts)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: tr,
		Timeout:   opts.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// DefaultOutboundHTTPClient creates a safe redirect-refusing outbound client
// with the specified request timeout (0 for streaming requests).
func DefaultOutboundHTTPClient(timeout time.Duration) *http.Client {
	c, err := NewOutboundHTTPClient(HTTPClientOptions{Timeout: timeout})
	if err != nil {
		// Unreachable with empty ProxyURL; fail closed defensively.
		return &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return c
}

func buildOutboundTransport(opts HTTPClientOptions) (http.RoundTripper, error) {
	key := NormalizeProxyKey(opts.ProxyURL)
	fp, err := ParseTLSFingerprint(opts.TLSFingerprint)
	if err != nil {
		return nil, err
	}
	if key == "" && fp == "" && !opts.IsolateTransport && !hasCustomTransportLimits(opts) {
		// Nil returns http.DefaultTransport singleton so repeated callers reuse pools
		// without leaking per-call idle transports or persistConn goroutines.
		return opts.BaseTransport, nil
	}
	tr, err := cloneTransport(opts.BaseTransport)
	if err != nil {
		return nil, err
	}
	applyTransportLimits(tr, opts, opts.BaseTransport != nil)
	if err := applyProxySetting(tr, key); err != nil {
		return nil, err
	}
	if fp != "" {
		return newUTLSRoundTripper(fp, tr)
	}
	return tr, nil
}

func hasCustomTransportLimits(opts HTTPClientOptions) bool {
	return opts.ResponseHeaderTimeout > 0 || opts.IdleConnTimeout > 0 || opts.MaxIdleConns > 0 || opts.MaxIdleConnsPerHost > 0
}

func applyTransportLimits(tr *http.Transport, opts HTTPClientOptions, preserveBase bool) {
	tr.ResponseHeaderTimeout = pickDurationLimit(tr.ResponseHeaderTimeout, opts.ResponseHeaderTimeout, preserveBase)
	tr.IdleConnTimeout = pickDurationLimit(tr.IdleConnTimeout, opts.IdleConnTimeout, preserveBase)
	tr.MaxIdleConns = pickIntLimit(tr.MaxIdleConns, opts.MaxIdleConns, preserveBase)
	tr.MaxIdleConnsPerHost = pickIntLimit(tr.MaxIdleConnsPerHost, opts.MaxIdleConnsPerHost, preserveBase)
}

func pickDurationLimit(cur, override time.Duration, preserveBase bool) time.Duration {
	if override > 0 && (!preserveBase || cur == 0) {
		return override
	}
	return cur
}

func pickIntLimit(cur, override int, preserveBase bool) int {
	if override > 0 && (!preserveBase || cur == 0) {
		return override
	}
	return cur
}

func cloneTransport(base http.RoundTripper) (*http.Transport, error) {
	if base != nil {
		baseTr, ok := base.(*http.Transport)
		if !ok || baseTr == nil {
			return nil, errors.New("custom non-*http.Transport BaseTransport cannot be cloned for proxy or transport limit overrides")
		}
		return baseTr.Clone(), nil
	}
	if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
		return def.Clone(), nil
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}, nil
}

func applyProxySetting(tr *http.Transport, key string) error {
	switch key {
	case "":
		return nil
	case "direct":
		tr.Proxy = nil
		return nil
	default:
		u, err := ParseProxyURL(key)
		if err != nil {
			return err
		}
		tr.Proxy = http.ProxyURL(u)
		return nil
	}
}

// OutboundClientPool caches proxy-scoped outbound HTTP clients built through
// NewOutboundHTTPClient while preserving the caller's base *http.Client and
// custom Transport when proxy overrides are configured.
type OutboundClientPool struct {
	mu      sync.RWMutex
	base    *http.Client
	optsFn  func(proxyKey string) HTTPClientOptions
	clients map[string]*http.Client
}

// NewOutboundClientPool returns a thread-safe proxy-keyed client pool backed by
// base. When proxyURL is empty, ClientFor returns base. optsFn may be nil.
func NewOutboundClientPool(base *http.Client, optsFn func(proxyKey string) HTTPClientOptions) *OutboundClientPool {
	if base == nil {
		base = DefaultOutboundHTTPClient(0)
	}
	return &OutboundClientPool{
		base:    base,
		optsFn:  optsFn,
		clients: make(map[string]*http.Client),
	}
}

// ClientFor returns base when proxyURL is empty, or a cached redirect-refusing
// outbound client configured for the normalized proxy key.
func (p *OutboundClientPool) ClientFor(proxyURL string) (*http.Client, error) {
	return p.ClientForScope(proxyURL, "")
}

// ClientForScope returns a cached redirect-refusing outbound client isolated
// per (proxyURL, scope) so distinct upstream accounts/keys never share TCP,
// TLS session tickets, or HTTP/2 connections even on the same proxy or direct egress.
func (p *OutboundClientPool) ClientForScope(proxyURL, scope string) (*http.Client, error) {
	return p.ClientForProfile(proxyURL, scope, "")
}

// ClientForProfile returns a cached redirect-refusing outbound client isolated
// per (proxyURL, scope, tlsFingerprint), enabling optional uTLS impersonation.
func (p *OutboundClientPool) ClientForProfile(proxyURL, scope, tlsFingerprint string) (*http.Client, error) {
	proxyKey := NormalizeProxyKey(proxyURL)
	scopeKey := strings.TrimSpace(scope)
	fpKey := NormalizeTLSFingerprint(tlsFingerprint)
	if p == nil {
		return nilPoolClient(proxyKey, fpKey)
	}
	if proxyKey == "" && scopeKey == "" && fpKey == "" {
		return p.base, nil
	}
	if proxyKey == "" && fpKey == "" && !canCloneBaseTransport(p.base) {
		return p.base, nil
	}
	cacheKey := poolCacheKey(proxyKey, scopeKey, fpKey)
	if c := p.cached(cacheKey); c != nil {
		return c, nil
	}
	return p.getOrCreate(cacheKey, proxyKey, fpKey, scopeKey != "")
}

func canCloneBaseTransport(base *http.Client) bool {
	if base == nil || base.Transport == nil {
		return true
	}
	tr, ok := base.Transport.(*http.Transport)
	return ok && tr != nil
}

func poolCacheKey(proxyKey, scopeKey, fpKey string) string {
	if scopeKey == "" && fpKey == "" {
		return proxyKey
	}
	return proxyKey + "\x00" + scopeKey + "\x00" + fpKey
}

func nilPoolClient(key, fpKey string) (*http.Client, error) {
	if key == "" && fpKey == "" {
		return DefaultOutboundHTTPClient(0), nil
	}
	return NewOutboundHTTPClient(HTTPClientOptions{ProxyURL: key, TLSFingerprint: fpKey})
}

func (p *OutboundClientPool) cached(cacheKey string) *http.Client {
	p.mu.RLock()
	c := p.clients[cacheKey]
	p.mu.RUnlock()
	return c
}

func (p *OutboundClientPool) getOrCreate(cacheKey, proxyKey, fpKey string, isolate bool) (*http.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[cacheKey]; ok {
		return c, nil
	}
	opts := p.optionsFor(proxyKey)
	opts.TLSFingerprint = fpKey
	opts.IsolateTransport = isolate
	c, err := NewOutboundHTTPClient(opts)
	if err != nil {
		return nil, err
	}
	p.clients[cacheKey] = c
	return c, nil
}

func (p *OutboundClientPool) optionsFor(key string) HTTPClientOptions {
	var opts HTTPClientOptions
	if p.optsFn != nil {
		opts = p.optsFn(key)
	}
	opts.ProxyURL = key
	if p.base != nil {
		if opts.BaseTransport == nil && p.base.Transport != nil {
			opts.BaseTransport = p.base.Transport
		}
		if opts.Timeout == 0 && p.base.Timeout > 0 {
			opts.Timeout = p.base.Timeout
		}
	}
	return opts
}

// CloseIdleConnections releases idle connections on all pooled proxy clients and base.
func (p *OutboundClientPool) CloseIdleConnections() {
	if p == nil {
		return
	}
	p.mu.RLock()
	clients := make([]*http.Client, 0, len(p.clients)+1)
	for _, c := range p.clients {
		clients = append(clients, c)
	}
	if p.base != nil {
		clients = append(clients, p.base)
	}
	p.mu.RUnlock()
	for _, c := range clients {
		c.CloseIdleConnections()
	}
}

// Reset drops all cached scoped/proxy clients after releasing their idle
// connections so key rotations and config reloads start with fresh TLS sessions.
func (p *OutboundClientPool) Reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	clients := make([]*http.Client, 0, len(p.clients)+1)
	for _, c := range p.clients {
		clients = append(clients, c)
	}
	clear(p.clients)
	if p.base != nil {
		clients = append(clients, p.base)
	}
	p.mu.Unlock()
	for _, c := range clients {
		c.CloseIdleConnections()
	}
}
