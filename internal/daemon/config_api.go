package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/store"
)

const (
	maxConfigPutBytes      = 1 << 20 // 1 MiB
	minManagementSecretLen = 16
)

// ValidateManagementSecret enforces minimum strength and plane-separation rules
// on server.management_secret without ever echoing the secret value in errors.
func ValidateManagementSecret(secret string) error {
	if secret == "" {
		return nil
	}
	trimmed := strings.TrimSpace(secret)
	if strings.HasPrefix(trimmed, store.ClientKeyPrefix) {
		return foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategorySecurity,
			"server.management_secret must not start with client key prefix tea_sk_",
		)
	}
	if len(trimmed) < minManagementSecretLen {
		return foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategorySecurity,
			"server.management_secret must be at least 16 characters",
		)
	}
	return nil
}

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
		writeStatusJSON(w, http.StatusInternalServerError, map[string]string{"error": s.cleanError(err)})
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
		writeStatusJSON(w, status, map[string]string{"error": s.cleanError(err)})
		return
	}
	w.Header().Set("ETag", newETag)
	w.Header().Set("Cache-Control", "no-store")
	writeStatusJSON(w, http.StatusOK, map[string]any{"updated": true, "etag": newETag})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ok, canMutate := s.authorizeManagementWithCaps(w, r, false)
	if !ok {
		return
	}
	writeStatusJSON(w, http.StatusOK, HealthStatus{
		Status:    "ok",
		PID:       s.meta.PID,
		Addr:      s.meta.Addr,
		Version:   s.meta.Version,
		SafeMode:  s.EffectiveSafeMode(),
		CanMutate: canMutate,
		StartedAt: s.meta.StartedAt,
	})
}

func (s *Server) handleControlStatus(w http.ResponseWriter, r *http.Request) {
	s.serveControlReadOnly(w, r, s.onControlStatus, "control status API not configured")
}

func (s *Server) handleControlUsage(w http.ResponseWriter, r *http.Request) {
	s.serveControlReadOnly(w, r, s.onControlUsage, "control usage API not configured")
}

func (s *Server) handleControlEvents(w http.ResponseWriter, r *http.Request) {
	s.serveControlReadOnly(w, r, s.onControlEvents, "control events API not configured")
}

func (s *Server) serveControlReadOnly(w http.ResponseWriter, r *http.Request, fn http.HandlerFunc, unconfiguredMsg string) {
	if !s.authorizeManagement(w, r, false) {
		return
	}
	if fn == nil {
		writeStatusJSON(w, http.StatusNotImplemented, map[string]string{"error": unconfiguredMsg})
		return
	}
	fn(w, r)
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	writeStatusJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
	go func() {
		_ = s.Shutdown(context.Background())
	}()
}

func (s *Server) cleanError(err error) string {
	if err == nil {
		return ""
	}
	if s.redactor != nil {
		return s.redactor.Text(err.Error())
	}
	return redact.Text(err.Error())
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	if s.onReload == nil {
		writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": false})
		return
	}
	changed, err := s.onReload(r.Context())
	if err != nil {
		writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": s.cleanError(err)})
		return
	}
	writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": changed})
}

func (s *Server) handleCooldownReset(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	var payload struct {
		Provider string `json:"provider"`
		KeyID    string `json:"key_id"`
		Model    string `json:"model"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
			writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request body"})
			return
		}
	}
	cleared := 0
	if s.onCooldownReset != nil {
		cleared = s.onCooldownReset(
			strings.TrimSpace(payload.Provider),
			strings.TrimSpace(payload.KeyID),
			strings.TrimSpace(payload.Model),
		)
	}
	writeStatusJSON(w, http.StatusOK, map[string]any{"cleared": cleared})
}
