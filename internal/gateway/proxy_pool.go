package gateway

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ProxyPool reuses per-proxy_url HTTP clients that always clone DefaultTransport,
// enforce ResponseHeaderTimeout, and refuse cross-origin redirects.
type ProxyPool struct {
	mu      sync.Mutex
	base    *http.Client
	clients map[string]*http.Client
}

func NewProxyPool(base *http.Client) *ProxyPool {
	if base == nil {
		base = newDefaultGatewayHTTPClient()
	}
	return &ProxyPool{
		base:    base,
		clients: make(map[string]*http.Client),
	}
}

// ClientFor returns a pooled *http.Client for proxyURL. Empty string uses the
// base client; "direct" / "none" explicitly bypasses environment proxy vars.
func (p *ProxyPool) ClientFor(proxyURL string) *http.Client {
	key := normalizeProxyKey(proxyURL)
	if key == "" {
		return p.base
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[key]; ok {
		return c
	}
	c := buildProxyClient(key)
	p.clients[key] = c
	return c
}

// CloseIdleConnections releases idle keep-alive sockets across pooled transports.
func (p *ProxyPool) CloseIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.CloseIdleConnections()
	}
	p.base.CloseIdleConnections()
}

func normalizeProxyKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "direct") || strings.EqualFold(trimmed, "none") {
		return "direct"
	}
	return trimmed
}

func buildProxyClient(key string) *http.Client {
	tr := cloneBaseTransport()
	if key == "direct" {
		tr.Proxy = nil
	} else if u, err := url.Parse(key); err == nil && u.Host != "" {
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func cloneBaseTransport() *http.Transport {
	var tr *http.Transport
	if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
		tr = def.Clone()
	} else {
		tr = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ForceAttemptHTTP2:     true,
		}
	}
	tr.ResponseHeaderTimeout = 120 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}
