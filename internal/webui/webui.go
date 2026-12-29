package webui

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed assets/index.html assets/style.css assets/render.js assets/app.js
var assetsFS embed.FS

const cspHeader = "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

type staticAsset struct {
	file        string
	contentType string
}

var allowedAssets = map[string]staticAsset{
	"":           {file: "assets/index.html", contentType: "text/html; charset=utf-8"},
	"index.html": {file: "assets/index.html", contentType: "text/html; charset=utf-8"},
	"style.css":  {file: "assets/style.css", contentType: "text/css; charset=utf-8"},
	"render.js":  {file: "assets/render.js", contentType: "application/javascript; charset=utf-8"},
	"app.js":     {file: "assets/app.js", contentType: "application/javascript; charset=utf-8"},
}

// NewHandler serves the embedded single-page Web UI with strict CSP,
// anti-clickjacking, no-store caching, and an explicit static asset allowlist.
func NewHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/")
		asset, ok := allowedAssets[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		data, err := assetsFS.ReadFile(asset.file)
		if err != nil {
			http.Error(w, "asset unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", asset.contentType)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", cspHeader)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}
