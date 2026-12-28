package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/redact"
)

type Options struct {
	Snapshot   *config.Snapshot
	Catalog    *catalog.Service
	AuthToken  string
	Getenv     func(string) string
	VaultGet   func(string) (string, error)
	HTTPClient *http.Client
	Redactor   *redact.Registry
	OnResult   func(providerID, modelID string, res protocol.Result)
}

type Handler struct {
	opts      Options
	tokenHash [32]byte
	hasToken  bool
	client    *http.Client
	mux       *http.ServeMux
}

func NewHandler(opts Options) *Handler {
	client := opts.HTTPClient
	if client == nil {
		client = newDefaultGatewayHTTPClient()
	}
	h := &Handler{
		opts:   opts,
		client: client,
		mux:    http.NewServeMux(),
	}
	if trimmed := strings.TrimSpace(opts.AuthToken); trimmed != "" {
		h.tokenHash = sha256.Sum256([]byte(trimmed))
		h.hasToken = true
	}
	h.registerRoutes()
	return h
}

func newDefaultGatewayHTTPClient() *http.Client {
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
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorize(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid gateway bearer token")
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) registerRoutes() {
	h.mux.HandleFunc("GET /v1/models", h.handleModels)
	h.mux.HandleFunc("GET /models", h.handleModels)

	h.mux.HandleFunc("POST /v1/chat/completions", h.proxyJSON(protocol.ProtoOpenAIChat, "/chat/completions"))
	h.mux.HandleFunc("POST /chat/completions", h.proxyJSON(protocol.ProtoOpenAIChat, "/chat/completions"))

	h.mux.HandleFunc("POST /v1/responses", h.proxyJSON(protocol.ProtoOpenAIResponses, "/responses"))
	h.mux.HandleFunc("POST /responses", h.proxyJSON(protocol.ProtoOpenAIResponses, "/responses"))

	h.mux.HandleFunc("POST /v1/messages", h.proxyJSON(protocol.ProtoAnthropicMessages, "/messages"))
	h.mux.HandleFunc("POST /messages", h.proxyJSON(protocol.ProtoAnthropicMessages, "/messages"))

	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.proxyJSON(protocol.ProtoAnthropicMessages, "/messages/count_tokens"))
	h.mux.HandleFunc("POST /messages/count_tokens", h.proxyJSON(protocol.ProtoAnthropicMessages, "/messages/count_tokens"))

	h.mux.HandleFunc("POST /v1beta/models/{rest...}", h.handleGemini)
	h.mux.HandleFunc("POST /v1/models/{rest...}", h.handleGemini)
}

func (h *Handler) authorize(r *http.Request) bool {
	if !h.hasToken {
		return false
	}
	for _, candidate := range extractInboundTokens(r) {
		sum := sha256.Sum256([]byte(candidate))
		if subtle.ConstantTimeCompare(sum[:], h.tokenHash[:]) == 1 {
			return true
		}
	}
	return false
}

func extractInboundTokens(r *http.Request) []string {
	var out []string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if tok := strings.TrimSpace(auth[7:]); tok != "" {
			out = append(out, tok)
		}
	}
	if tok := strings.TrimSpace(r.Header.Get("x-api-key")); tok != "" {
		out = append(out, tok)
	}
	if tok := strings.TrimSpace(r.Header.Get("x-goog-api-key")); tok != "" {
		out = append(out, tok)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("key")); q != "" {
		out = append(out, q)
	}
	return out
}

func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := h.currentConfig()
	if cfg == nil || h.opts.Catalog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		return
	}
	force := r.URL.Query().Get("refresh") == "1"
	models := h.opts.Catalog.ListModels(r.Context(), cfg, h.keyResolver(), force)
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

func (h *Handler) proxyJSON(proto protocol.Protocol, suffix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, status, err := protocol.ReadInboundBody(r)
		if err != nil {
			writeJSONError(w, status, "invalid_request", h.cleanError(err))
			return
		}
		rawModel, ok := protocol.ExtractTopLevelModel(body)
		if !ok || strings.TrimSpace(rawModel) == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "request body must include string field \"model\" in <provider>/<model> format")
			return
		}
		spec, providerID, status, err := h.resolveTarget(proto, rawModel, suffix, r.URL.RawQuery, true)
		if err != nil {
			writeJSONError(w, status, "routing_error", h.cleanError(err))
			return
		}
		h.executeForward(w, r, body, providerID, spec)
	}
}

func (h *Handler) handleGemini(w http.ResponseWriter, r *http.Request) {
	body, status, err := protocol.ReadInboundBody(r)
	if err != nil {
		writeJSONError(w, status, "invalid_request", h.cleanError(err))
		return
	}
	rest := extractGeminiRest(r)
	rawModel, action, ok := protocol.ParseGeminiCall(rest)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid Gemini path; expected /v1beta/models/<provider>/<model>:<action>")
		return
	}
	spec, providerID, status, err := h.resolveTarget(protocol.ProtoGemini, rawModel, ":"+action, r.URL.RawQuery, false)
	if err != nil {
		writeJSONError(w, status, "routing_error", h.cleanError(err))
		return
	}
	h.executeForward(w, r, body, providerID, spec)
}

func extractGeminiRest(r *http.Request) string {
	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	for _, prefix := range []string{"/v1beta/models/", "/v1/models/"} {
		if after, ok := strings.CutPrefix(rawPath, prefix); ok {
			return after
		}
	}
	return r.PathValue("rest")
}

func (h *Handler) executeForward(w http.ResponseWriter, r *http.Request, body []byte, providerID string, spec protocol.TargetSpec) {
	res, err := protocol.Forward(r.Context(), w, r, body, spec, h.client)
	if err != nil {
		if !res.HeadersWritten {
			code := http.StatusBadGateway
			if isTimeoutError(err) {
				code = http.StatusGatewayTimeout
			}
			writeJSONError(w, code, "upstream_error", fmt.Sprintf("upstream request failed: %s", h.cleanError(err)))
			return
		}
		// Headers were already committed (e.g., mid-stream SSE failure or oversize line):
		// abort the connection so the client observes an unexpected EOF rather than clean completion.
		if r.Context().Err() == nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if h.opts.OnResult != nil {
		h.opts.OnResult(providerID, spec.UpstreamModel, res)
	}
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (h *Handler) currentConfig() *config.Config {
	if h.opts.Snapshot == nil {
		return nil
	}
	return h.opts.Snapshot.Load()
}

func (h *Handler) keyResolver() catalog.KeyResolver {
	return func(_ string, p config.ProviderConfig) (string, error) {
		return config.ResolveProviderKey(p, h.opts.Getenv, h.opts.VaultGet)
	}
}

func (h *Handler) cleanError(err error) string {
	if err == nil {
		return ""
	}
	if h.opts.Redactor != nil {
		return h.opts.Redactor.Text(err.Error())
	}
	return redact.Text(err.Error())
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}
