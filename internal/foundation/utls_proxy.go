package foundation

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

const defaultUTLSDialTimeout = 30 * time.Second

type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func dialUTLSUnderlying(
	ctx context.Context,
	targetAddr string,
	proxyFn func(*http.Request) (*url.URL, error),
	baseDial dialContextFunc,
	tlsBase *tls.Config,
	handshakeTimeout time.Duration,
) (net.Conn, error) {
	dialer := resolveBaseDialer(baseDial)
	hsTimeout := handshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultUTLSHandshakeTimeout
	}
	var proxyURL *url.URL
	if proxyFn != nil {
		var err error
		proxyURL, err = proxyFn(&http.Request{URL: &url.URL{Scheme: "https", Host: targetAddr}})
		if err != nil {
			return nil, fmt.Errorf("resolve proxy: %w", err)
		}
	}
	if proxyURL == nil {
		dialCtx, cancel := context.WithTimeout(ctx, defaultUTLSDialTimeout)
		defer cancel()
		return dialer(dialCtx, "tcp", targetAddr)
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "socks5", "socks5h":
		return dialViaSOCKS5(ctx, proxyURL, targetAddr, dialer, hsTimeout)
	case "http", "https":
		return dialViaHTTPConnect(ctx, proxyURL, targetAddr, dialer, tlsBase, hsTimeout)
	default:
		return nil, fmt.Errorf("unsupported proxy_url scheme %q", proxyURL.Scheme)
	}
}

func resolveBaseDialer(baseDial dialContextFunc) dialContextFunc {
	if baseDial != nil {
		return baseDial
	}
	d := &net.Dialer{Timeout: defaultUTLSDialTimeout, KeepAlive: 30 * time.Second}
	return d.DialContext
}

type funcDialer struct{ fn dialContextFunc }

func (f funcDialer) Dial(network, addr string) (net.Conn, error) {
	return f.fn(context.Background(), network, addr)
}

func (f funcDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f.fn(ctx, network, addr)
}

func dialViaSOCKS5(ctx context.Context, proxyURL *url.URL, targetAddr string, baseDial dialContextFunc, timeout time.Duration) (net.Conn, error) {
	socksCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d, err := proxy.FromURL(proxyURL, funcDialer{fn: baseDial})
	if err != nil {
		return nil, fmt.Errorf("configure SOCKS5 proxy: %w", err)
	}
	var conn net.Conn
	if cd, ok := d.(proxy.ContextDialer); ok {
		conn, err = cd.DialContext(socksCtx, "tcp", targetAddr)
	} else {
		conn, err = d.Dial("tcp", targetAddr)
	}
	if err != nil {
		if socksCtx.Err() != nil {
			return nil, socksCtx.Err()
		}
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func dialViaHTTPConnect(ctx context.Context, proxyURL *url.URL, targetAddr string, baseDial dialContextFunc, tlsBase *tls.Config, handshakeTimeout time.Duration) (net.Conn, error) {
	dialCtx, dialCancel := context.WithTimeout(ctx, defaultUTLSDialTimeout)
	defer dialCancel()
	conn, err := baseDial(dialCtx, "tcp", canonicalProxyAddr(proxyURL))
	if err != nil {
		return nil, err
	}
	hsCtx, hsCancel := context.WithTimeout(dialCtx, handshakeTimeout)
	defer hsCancel()
	if strings.EqualFold(proxyURL.Scheme, "https") {
		proxyTLS := &tls.Config{ServerName: proxyURL.Hostname()}
		if tlsBase != nil {
			proxyTLS.RootCAs = tlsBase.RootCAs
			proxyTLS.MinVersion = tlsBase.MinVersion
		}
		tlsConn := tls.Client(conn, proxyTLS)
		if err := tlsConn.HandshakeContext(hsCtx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("HTTPS proxy handshake: %w", err)
		}
		conn = tlsConn
	}
	stopCancel := context.AfterFunc(hsCtx, func() { _ = conn.SetDeadline(time.Now()) })
	tunnel, err := performHTTPConnect(conn, targetAddr)
	stopped := stopCancel()
	if err != nil {
		_ = conn.Close()
		if hsCtx.Err() != nil {
			return nil, hsCtx.Err()
		}
		return nil, err
	}
	if !stopped {
		_ = conn.Close()
		return nil, hsCtx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	return tunnel, nil
}

func performHTTPConnect(conn net.Conn, targetAddr string) (net.Conn, error) {
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("write proxy CONNECT: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("read proxy CONNECT response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy CONNECT rejected with HTTP %d", resp.StatusCode)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func canonicalProxyAddr(u *url.URL) string {
	if _, _, err := net.SplitHostPort(u.Host); err == nil {
		return u.Host
	}
	port := "80"
	if strings.EqualFold(u.Scheme, "https") {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func isUpgradeRequest(h http.Header) bool {
	if strings.TrimSpace(h.Get("Upgrade")) != "" {
		return true
	}
	for _, raw := range h.Values("Connection") {
		for part := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
				return true
			}
		}
	}
	return false
}

func canonicalTLSAddr(u *url.URL) string {
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), "443")
}

func serverNameFromAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return strings.Trim(host, "[]")
}
