package webui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/webui"
)

func TestWebUIHeadersNoExternalCDNAndSafeDOM(t *testing.T) {
	h := webui.NewHandler()

	for _, path := range []string{"/", "/index.html", "/style.css", "/render.js", "/app.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("GET %s missing strict CSP: %q", path, csp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", path)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("GET %s missing X-Frame-Options: DENY", path)
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("GET %s missing Referrer-Policy: no-referrer", path)
		}
		body := rec.Body.String()
		if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
			t.Fatalf("GET %s contains external URL / CDN reference", path)
		}
		if path == "/render.js" || path == "/app.js" {
			if strings.Contains(body, "innerHTML") {
				t.Fatalf("%s must not use innerHTML", path)
			}
			if strings.Contains(body, "localStorage") || strings.Contains(body, "sessionStorage") {
				t.Fatalf("%s must keep auth token strictly in memory", path)
			}
		}
		if path == "/render.js" {
			for _, token := range []string{"row.total_tokens", "cooldownRemainingSeconds", "item.until", "cache_read_tokens"} {
				if !strings.Contains(body, token) {
					t.Fatalf("render.js missing expected symbol %q", token)
				}
			}
		}
		if path == "/app.js" {
			for _, token := range []string{`authToken.startsWith("tea_sk_")`, "connGen", "connAbort", "scheduleSSEReconnect", "MAX_SSE_BUFFER_CHARS", "health.safe_mode"} {
				if !strings.Contains(body, token) {
					t.Fatalf("app.js missing expected Batch 3 hardening symbol %q", token)
				}
			}
		}
	}

	// Non-allowlisted path returns 404; POST returns 405.
	miss := httptest.NewRecorder()
	h.ServeHTTP(miss, httptest.NewRequest(http.MethodGet, "/missing.txt", nil))
	if miss.Code != http.StatusNotFound {
		t.Fatalf("GET /missing.txt = %d, want 404", miss.Code)
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d, want 405", post.Code)
	}
}
