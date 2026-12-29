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
			for _, token := range []string{"sessionMode", "can_mutate", "connGen", "connAbort", "scheduleSSEReconnect", "MAX_SSE_BUFFER_CHARS", "Retry-After"} {
				if !strings.Contains(body, token) {
					t.Fatalf("app.js missing expected hardening symbol %q", token)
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

func TestWebUIExplicitAuthModeAndControlObservabilityAssets(t *testing.T) {
	h := webui.NewHandler()

	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /index.html = %d, want 200", htmlRec.Code)
	}
	htmlBody := htmlRec.Body.String()
	for _, token := range []string{`id="auth-mode"`, `id="panel-events"`, `id="panel-config"`} {
		if !strings.Contains(htmlBody, token) {
			t.Errorf("index.html missing expected control/mode element %s", token)
		}
	}

	appRec := httptest.NewRecorder()
	h.ServeHTTP(appRec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if appRec.Code != http.StatusOK {
		t.Fatalf("GET /app.js = %d, want 200", appRec.Code)
	}
	appBody := appRec.Body.String()
	for _, token := range []string{"can_mutate", "/_internal/status", "/_internal/usage", "/_internal/events", "Retry-After"} {
		if !strings.Contains(appBody, token) {
			t.Errorf("app.js missing expected control observability / preflight symbol %q", token)
		}
	}
}
