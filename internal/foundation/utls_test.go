package foundation_test

import (
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func TestParseTLSFingerprintValidation(t *testing.T) {
	for raw, want := range map[string]string{
		"":           "",
		"none":       "",
		"go":         "",
		"Chrome":     "chrome",
		"firefox":    "firefox",
		"safari":     "safari",
		"ios":        "ios",
		"edge":       "edge",
		"random":     "random",
		"randomized": "random",
	} {
		got, err := foundation.ParseTLSFingerprint(raw)
		if err != nil || got != want {
			t.Fatalf("ParseTLSFingerprint(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := foundation.ParseTLSFingerprint("invalid-ja3"); err == nil {
		t.Fatalf("expected invalid tls_fingerprint to fail closed")
	}
	if _, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{TLSFingerprint: "bogus"}); err == nil {
		t.Fatalf("NewOutboundHTTPClient accepted invalid tls_fingerprint")
	}
}

func TestUTLSH2GzipH1FallbackWebSocketAndHeaderTimeout(t *testing.T) {
	beforeG := runtime.NumGoroutine()

	// 1. HTTP/2 TLS server returning gzip-compressed response + slow-headers path + streaming path.
	h2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-headers":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		case "/slow-stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: part1\n\n")
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(180 * time.Millisecond)
			_, _ = io.WriteString(w, "data: part2\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		default:
			w.Header().Set("X-Seen-Proto", r.Proto)
			if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				gz := gzip.NewWriter(w)
				_, _ = io.WriteString(gz, "hello-h2-gzip")
				_ = gz.Close()
				return
			}
			_, _ = io.WriteString(w, "hello-h2-plain")
		}
	}))
	h2Srv.EnableHTTP2 = true
	h2Srv.StartTLS()
	defer h2Srv.Close()

	pool := foundation.NewOutboundClientPool(h2Srv.Client(), func(proxyKey string) foundation.HTTPClientOptions {
		return foundation.HTTPClientOptions{
			ProxyURL:              proxyKey,
			ResponseHeaderTimeout: 120 * time.Millisecond,
		}
	})
	defer pool.Reset()

	chromeClient, err := pool.ClientForProfile("", "prov/k1", "chrome")
	if err != nil {
		t.Fatalf("ClientForProfile(chrome): %v", err)
	}

	// Verify HTTP/2 negotiation + transparent gzip decompression.
	resp, err := chromeClient.Get(h2Srv.URL + "/ok")
	if err != nil {
		t.Fatalf("H2 GET failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.Header.Get("X-Seen-Proto") != "HTTP/2.0" || string(raw) != "hello-h2-gzip" {
		t.Fatalf("H2 response = proto=%q body=%q, want HTTP/2.0 hello-h2-gzip", resp.Header.Get("X-Seen-Proto"), string(raw))
	}

	// Verify ResponseHeaderTimeout aborts hung headers...
	if r, err := chromeClient.Get(h2Srv.URL + "/slow-headers"); err == nil {
		_ = r.Body.Close()
		t.Fatalf("expected ResponseHeaderTimeout error on /slow-headers")
	}

	// ...while NOT aborting healthy slow-streaming responses whose headers arrived promptly.
	sResp, err := chromeClient.Get(h2Srv.URL + "/slow-stream")
	if err != nil {
		t.Fatalf("H2 /slow-stream failed: %v", err)
	}
	sBody, err := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	if err != nil || !strings.Contains(string(sBody), "data: part2") {
		t.Fatalf("ResponseHeaderTimeout truncated healthy H2 stream: err=%v body=%q", err, string(sBody))
	}

	// 2. HTTP/1.1-only TLS server (no H2 ALPN) + WebSocket upgrade over TLS with uTLS firefox profile.
	h1Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			mt, msg, err := c.Read(r.Context())
			if err == nil {
				_ = c.Write(r.Context(), mt, append([]byte("echo:"), msg...))
			}
			return
		}
		w.Header().Set("X-Seen-Proto", r.Proto)
		_, _ = io.WriteString(w, "hello-h1")
	}))
	defer h1Srv.Close()

	h1Client, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:  h1Srv.Client().Transport,
		TLSFingerprint: "firefox",
	})
	if err != nil {
		t.Fatalf("NewOutboundHTTPClient(firefox): %v", err)
	}
	defer h1Client.CloseIdleConnections()

	for range 2 {
		r1, err := h1Client.Get(h1Srv.URL + "/h1")
		if err != nil {
			t.Fatalf("H1 uTLS GET failed: %v", err)
		}
		b1, _ := io.ReadAll(r1.Body)
		_ = r1.Body.Close()
		if r1.Header.Get("X-Seen-Proto") != "HTTP/1.1" || string(b1) != "hello-h1" {
			t.Fatalf("H1 uTLS response = proto=%q body=%q", r1.Header.Get("X-Seen-Proto"), string(b1))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "wss" + strings.TrimPrefix(h1Srv.URL, "https") + "/ws"
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: h1Client})
	if err != nil {
		t.Fatalf("uTLS WebSocket dial failed: %v", err)
	}
	if err := wsConn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, echo, err := wsConn.Read(ctx)
	_ = wsConn.CloseNow()
	if err != nil || string(echo) != "echo:ping" {
		t.Fatalf("uTLS WebSocket echo = %q err=%v", string(echo), err)
	}

	// 3. HTTP CONNECT proxy tunneling with uTLS.
	var connectHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		connectHits.Add(1)
		upConn, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = upConn.Close()
			return
		}
		cliConn, _, err := hj.Hijack()
		if err != nil {
			_ = upConn.Close()
			return
		}
		_, _ = io.WriteString(cliConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(upConn, cliConn); _ = upConn.Close() }()
		go func() { defer wg.Done(); _, _ = io.Copy(cliConn, upConn); _ = cliConn.Close() }()
		wg.Wait()
	}))
	defer proxySrv.Close()

	proxiedClient, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:  h2Srv.Client().Transport,
		ProxyURL:       proxySrv.URL,
		TLSFingerprint: "safari",
	})
	if err != nil {
		t.Fatalf("NewOutboundHTTPClient(proxy+safari): %v", err)
	}
	defer proxiedClient.CloseIdleConnections()

	pResp, err := proxiedClient.Get(h2Srv.URL + "/ok")
	if err != nil {
		t.Fatalf("uTLS over HTTP CONNECT proxy failed: %v", err)
	}
	pBody, _ := io.ReadAll(pResp.Body)
	_ = pResp.Body.Close()
	if connectHits.Load() < 1 || string(pBody) != "hello-h2-gzip" {
		t.Fatalf("proxy uTLS result: connects=%d body=%q", connectHits.Load(), string(pBody))
	}

	// Clean up idle connections and verify no runaway goroutine leaks.
	pool.Reset()
	h1Client.CloseIdleConnections()
	proxiedClient.CloseIdleConnections()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= beforeG+8 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("uTLS goroutine leak: before=%d after=%d", beforeG, runtime.NumGoroutine())
}

func TestUTLSResetDrainsActiveStreamStaleH2RetryProxiesAndProfiles(t *testing.T) {
	// Ensure baseTr.Proxy: nil is NOT hijacked by process HTTPS_PROXY env var.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	streamRelease := make(chan struct{})
	h2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hold-stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: chunk1\n\n")
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-streamRelease:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: chunk2\n\n")
			if fl != nil {
				fl.Flush()
			}
		case "/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("X-Proto", r.Proto)
			_, _ = w.Write(body)
		default:
			w.Header().Set("X-Proto", r.Proto)
			_, _ = io.WriteString(w, "ok")
		}
	}))
	h2Srv.EnableHTTP2 = true
	h2Srv.StartTLS()
	defer h2Srv.Close()

	// 1. P0-1: pool.Reset() / CloseIdleConnections() MUST drain active H2 streams instead of force-aborting them.
	pool := foundation.NewOutboundClientPool(h2Srv.Client(), nil)
	chromeCli, err := pool.ClientForProfile("", "p/k1", "chrome")
	if err != nil {
		t.Fatalf("ClientForProfile: %v", err)
	}
	streamResp, err := chromeCli.Get(h2Srv.URL + "/hold-stream")
	if err != nil {
		t.Fatalf("open hold-stream: %v", err)
	}
	buf := make([]byte, 32)
	n, err := streamResp.Body.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "chunk1") {
		t.Fatalf("first chunk = %q err=%v", string(buf[:n]), err)
	}
	// Trigger Reset() (as happens on config.yaml hot reload) while stream is live!
	pool.Reset()
	close(streamRelease)
	rest, err := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	if err != nil || !strings.Contains(string(rest), "chunk2") {
		t.Fatalf("pool.Reset() force-aborted live H2 stream: err=%v rest=%q", err, string(rest))
	}

	// 2. P1-4: Stale/closed H2 connection transparently redials and replays POST body.
	retryCli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:  h2Srv.Client().Transport,
		TLSFingerprint: "edge",
	})
	if err != nil {
		t.Fatalf("edge client: %v", err)
	}
	defer retryCli.CloseIdleConnections()
	rWarm, err := retryCli.Post(h2Srv.URL+"/echo", "application/json", strings.NewReader(`{"warm":1}`))
	if err != nil {
		t.Fatalf("warm POST: %v", err)
	}
	_, _ = io.ReadAll(rWarm.Body)
	_ = rWarm.Body.Close()
	// Force server to close all idle H2 sockets so cached ClientConn becomes stale.
	h2Srv.CloseClientConnections()
	time.Sleep(30 * time.Millisecond)
	rRetry, err := retryCli.Post(h2Srv.URL+"/echo", "application/json", strings.NewReader(`{"replayed":true}`))
	if err != nil {
		t.Fatalf("stale H2 POST failed instead of redialing: %v", err)
	}
	echoed, _ := io.ReadAll(rRetry.Body)
	_ = rRetry.Body.Close()
	if string(echoed) != `{"replayed":true}` {
		t.Fatalf("stale H2 replayed body = %q, want {\"replayed\":true}", string(echoed))
	}

	// 3. P2-2: Empty hostname fails closed; ios/edge/random work for both H2 and WSS (ALPS stripped).
	if r, err := retryCli.Get("https:///no-host"); err == nil {
		_ = r.Body.Close()
		t.Fatalf("expected error on empty HTTPS hostname")
	}
	wsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		mt, msg, err := c.Read(r.Context())
		if err == nil {
			_ = c.Write(r.Context(), mt, msg)
		}
	}))
	defer wsSrv.Close()
	for _, prof := range []string{"ios", "edge", "random", "chrome"} {
		iters := 1
		if prof == "random" {
			iters = 10 // Exercise randomized ClientHello seeds to ensure X25519MLKEM768 HRR sanitization holds.
		}
		for range iters {
			cli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
				BaseTransport:  h2Srv.Client().Transport,
				TLSFingerprint: prof,
			})
			if err != nil {
				t.Fatalf("profile %s: %v", prof, err)
			}
			resp, err := cli.Get(h2Srv.URL + "/ok")
			if err != nil {
				cli.CloseIdleConnections()
				t.Fatalf("profile %s H2 GET: %v", prof, err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cli.CloseIdleConnections()
		}

		wsCli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
			BaseTransport:  wsSrv.Client().Transport,
			TLSFingerprint: prof,
		})
		if err != nil {
			t.Fatalf("profile %s ws client: %v", prof, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		wsURL := "wss" + strings.TrimPrefix(wsSrv.URL, "https")
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: wsCli})
		if err != nil {
			cancel()
			wsCli.CloseIdleConnections()
			t.Fatalf("profile %s WSS dial failed: %v", prof, err)
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(prof))
		_, got, err := conn.Read(ctx)
		_ = conn.CloseNow()
		cancel()
		wsCli.CloseIdleConnections()
		if err != nil || string(got) != prof {
			t.Fatalf("profile %s WSS echo = %q err=%v", prof, string(got), err)
		}
	}

	// 4. P1-2: HTTPS CONNECT proxy inherits RootCAs, SOCKS5h proxy works, and stalled proxies time out.
	httpsProxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		upConn, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		hj, _ := w.(http.Hijacker)
		cliConn, _, err := hj.Hijack()
		if err != nil {
			_ = upConn.Close()
			return
		}
		_, _ = io.WriteString(cliConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(upConn, cliConn); _ = upConn.Close() }()
		go func() { _, _ = io.Copy(cliConn, upConn); _ = cliConn.Close() }()
	}))
	defer httpsProxy.Close()

	// Combine RootCAs from h2Srv and httpsProxy into BaseTransport.
	combinedTr := h2Srv.Client().Transport.(*http.Transport).Clone()
	combinedTr.TLSClientConfig = combinedTr.TLSClientConfig.Clone()
	combinedTr.TLSClientConfig.RootCAs.AddCert(httpsProxy.Certificate())
	httpsProxyCli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:  combinedTr,
		ProxyURL:       httpsProxy.URL,
		TLSFingerprint: "chrome",
	})
	if err != nil {
		t.Fatalf("HTTPS proxy client: %v", err)
	}
	defer httpsProxyCli.CloseIdleConnections()
	hpResp, err := httpsProxyCli.Get(h2Srv.URL + "/ok")
	if err != nil {
		t.Fatalf("uTLS via HTTPS CONNECT proxy failed: %v", err)
	}
	_, _ = io.ReadAll(hpResp.Body)
	_ = hpResp.Body.Close()

	// Minimal SOCKS5h proxy listener verifying socks5h uTLS tunneling.
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = socksLn.Close() }()
	go serveMinimalSOCKS5(socksLn)
	socksCli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:  h2Srv.Client().Transport,
		ProxyURL:       "socks5h://" + socksLn.Addr().String(),
		TLSFingerprint: "safari",
	})
	if err != nil {
		t.Fatalf("SOCKS5h client: %v", err)
	}
	defer socksCli.CloseIdleConnections()
	sResp, err := socksCli.Get(h2Srv.URL + "/ok")
	if err != nil {
		t.Fatalf("uTLS via SOCKS5h proxy failed: %v", err)
	}
	_, _ = io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()

	// Stalled proxy (accepts TCP and never replies) MUST bound handshake within TLSHandshakeTimeout.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stallLn.Close() }()
	var heldConns []net.Conn
	var heldMu sync.Mutex
	defer func() {
		heldMu.Lock()
		for _, c := range heldConns {
			_ = c.Close()
		}
		heldMu.Unlock()
	}()
	go func() {
		for {
			c, err := stallLn.Accept()
			if err != nil {
				return
			}
			heldMu.Lock()
			heldConns = append(heldConns, c)
			heldMu.Unlock()
		}
	}()
	fastTr := h2Srv.Client().Transport.(*http.Transport).Clone()
	fastTr.TLSHandshakeTimeout = 100 * time.Millisecond
	for _, scheme := range []string{"http://", "https://", "socks5h://"} {
		stCli, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
			BaseTransport:  fastTr,
			ProxyURL:       scheme + stallLn.Addr().String(),
			TLSFingerprint: "chrome",
		})
		if err != nil {
			t.Fatalf("stalled %s client: %v", scheme, err)
		}
		start := time.Now()
		r, err := stCli.Get(h2Srv.URL + "/ok")
		elapsed := time.Since(start)
		if err == nil {
			_ = r.Body.Close()
			t.Fatalf("stalled %s proxy unexpectedly succeeded", scheme)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("stalled %s proxy took %v (expected bounded ~100ms timeout)", scheme, elapsed)
		}
		stCli.CloseIdleConnections()
	}
}

func serveMinimalSOCKS5(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go handleMinimalSOCKS5(c)
	}
}

func handleMinimalSOCKS5(c net.Conn) {
	defer func() { _ = c.Close() }()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	_, _ = c.Write([]byte{5, 0})
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 1:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		dom := make([]byte, l[0])
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 4:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(c, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(c, portBuf); err != nil {
		return
	}
	port := int(portBuf[0])<<8 | int(portBuf[1])
	target := net.JoinHostPort(host, formatPort(port))
	upConn, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = upConn.Close() }()
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(upConn, c); _ = upConn.Close() }()
	go func() { defer wg.Done(); _, _ = io.Copy(c, upConn); _ = c.Close() }()
	wg.Wait()
}

func formatPort(p int) string {
	if p == 0 {
		return "0"
	}
	var digits [5]byte
	i := len(digits)
	for p > 0 {
		i--
		digits[i] = byte('0' + p%10)
		p /= 10
	}
	return string(digits[i:])
}
