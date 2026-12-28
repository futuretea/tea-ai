package daemon

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/redact"
)

const maxConfigPutBytes = 1 << 20 // 1 MiB

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, false) {
		return
	}
	if s.onConfigRead == nil {
		writeStatusJSON(w, http.StatusNotImplemented, map[string]string{"error": "config API not configured"})
		return
	}
	raw, etag, err := s.onConfigRead(r.Context())
	if err != nil {
		writeStatusJSON(w, http.StatusInternalServerError, map[string]string{"error": redact.Text(err.Error())})
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleConfigPut(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	if s.onConfigWrite == nil {
		writeStatusJSON(w, http.StatusNotImplemented, map[string]string{"error": "config API not configured"})
		return
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if ifMatch == "" || ifMatch == "*" {
		writeStatusJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "exact If-Match ETag header is required"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigPutBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeStatusJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "config payload exceeds 1 MiB limit"})
			return
		}
		writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read config request body"})
		return
	}
	newETag, err := s.onConfigWrite(r.Context(), ifMatch, raw)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, config.ErrConfigConflict) {
			status = http.StatusPreconditionFailed
		}
		writeStatusJSON(w, status, map[string]string{"error": redact.Text(err.Error())})
		return
	}
	w.Header().Set("ETag", newETag)
	w.Header().Set("Cache-Control", "no-store")
	writeStatusJSON(w, http.StatusOK, map[string]any{"updated": true, "etag": newETag})
}
