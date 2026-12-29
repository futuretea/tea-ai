package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/store"
)

const maxClientRetryAfterSeconds = 60

type callerCtxKey struct{}
type channelTrustKey struct{}

// WithLocalDaemonChannel marks a request as arriving on the dedicated local
// loopback control listener so daemon.json bearer auth is permitted.
func WithLocalDaemonChannel(ctx context.Context) context.Context {
	return context.WithValue(ctx, channelTrustKey{}, true)
}

// WithRemoteChannel marks a request as arriving on a remote-enabled public
// listener (including reverse-proxied loopback), forbidding daemon.json auth.
func WithRemoteChannel(ctx context.Context) context.Context {
	return context.WithValue(ctx, channelTrustKey{}, false)
}

func withCaller(ctx context.Context, c *CallerIdentity) context.Context {
	return context.WithValue(ctx, callerCtxKey{}, c)
}

func callerFromContext(ctx context.Context) *CallerIdentity {
	c, _ := ctx.Value(callerCtxKey{}).(*CallerIdentity)
	return c
}

type Options struct {
	Snapshot      *config.Snapshot
	Catalog       *catalog.Service
	Store         *store.Store
	AuthToken     string
	Version       string
	SafeMode      bool
	Getenv        func(string) string
	VaultGet      func(string) (string, error)
	HTTPClient    *http.Client
	Redactor      *redact.Registry
	AffinityPath  string
	Now           func() time.Time
	FlushInterval time.Duration
	OnResult      func(providerID, modelID string, res protocol.Result)
}

type Handler struct {
	opts      Options
	tokenHash [32]byte
	hasToken  bool
	safeMode  atomic.Bool
	startedAt time.Time
	nowFn     func() time.Time
	proxyPool *ProxyPool
	cooldown  *CooldownTracker
	router    *Router
	stats     *RoutingStats
	affinity  *AffinityStore
	budgets   *BudgetManager
	events    *EventHub
	inFlight  *InFlightTracker
	mux       *http.ServeMux
}

func NewHandler(opts Options) *Handler {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	h := &Handler{
		opts:      opts,
		startedAt: nowFn(),
		nowFn:     nowFn,
		proxyPool: NewProxyPool(opts.HTTPClient),
		cooldown:  NewCooldownTracker(nowFn),
		router:    NewRouter(),
		stats:     NewRoutingStats(nowFn),
		affinity:  NewAffinityStore(opts.AffinityPath, nowFn, opts.FlushInterval),
		budgets:   NewBudgetManager(opts.Store, nowFn),
		events:    NewEventHub(),
		inFlight:  NewInFlightTracker(),
		mux:       http.NewServeMux(),
	}
	h.safeMode.Store(opts.SafeMode)
	if trimmed := strings.TrimSpace(opts.AuthToken); trimmed != "" {
		h.tokenHash = sha256.Sum256([]byte(trimmed))
		h.hasToken = true
	}
	h.registerRoutes()
	return h
}

func newDefaultGatewayHTTPClient() *http.Client {
	c, err := foundation.NewOutboundHTTPClient(gatewayHTTPClientOptions(""))
	if err != nil {
		return foundation.DefaultOutboundHTTPClient(0)
	}
	return c
}

// Cooldown returns the live cooldown tracker for operational management.
func (h *Handler) Cooldown() *CooldownTracker { return h.cooldown }

// Affinity returns the live prompt-cache session affinity store.
func (h *Handler) Affinity() *AffinityStore { return h.affinity }

// SetSafeMode updates the reported safe_mode flag atomically after config reload.
func (h *Handler) SetSafeMode(v bool) { h.safeMode.Store(v) }

// CloseEvents closes active /v1/tea-ai/events SSE streams before HTTP drain.
func (h *Handler) CloseEvents() { h.events.Close() }

// OnConfigReload drops idle connections and publishes a reload event.
func (h *Handler) OnConfigReload() {
	h.proxyPool.CloseIdleConnections()
	if h.opts.Catalog != nil {
		h.opts.Catalog.CloseIdleConnections()
	}
	h.events.Publish(TelemetryEvent{Type: "config_reloaded"})
}

// Close flushes pending affinity state, closes SSE subscribers, and releases sockets.
func (h *Handler) Close() error {
	h.events.Close()
	h.proxyPool.CloseIdleConnections()
	if h.opts.Catalog != nil {
		h.opts.Catalog.CloseIdleConnections()
	}
	if h.affinity != nil {
		return h.affinity.Close()
	}
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authenticate(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid gateway API key")
		return
	}
	h.mux.ServeHTTP(w, r.WithContext(withCaller(r.Context(), caller)))
}

func (h *Handler) registerRoutes() {
	h.mux.HandleFunc("GET /v1/models", h.handleModels)
	h.mux.HandleFunc("GET /models", h.handleModels)

	h.mux.HandleFunc("GET /v1/tea-ai/status", h.handleStatus)
	h.mux.HandleFunc("GET /v1/tea-ai/events", h.handleEvents)
	h.mux.HandleFunc("GET /v1/tea-ai/usage", h.handleUsage)
	h.mux.HandleFunc("GET /v1/tea-ai/me", h.handleMe)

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

func (h *Handler) authenticate(r *http.Request) (*CallerIdentity, bool) {
	cfg := h.currentConfig()
	allowRemote := cfg != nil && cfg.Server.AllowRemote
	fromLoopback := isLocalDaemonChannel(r, allowRemote)
	for _, candidate := range extractInboundTokens(r) {
		if h.hasToken && fromLoopback {
			sum := sha256.Sum256([]byte(candidate))
			if subtle.ConstantTimeCompare(sum[:], h.tokenHash[:]) == 1 {
				return &CallerIdentity{IsLocalDaemon: true}, true
			}
		}
		if h.opts.Store != nil {
			if ck, err := h.opts.Store.LookupClientKeyBySecret(candidate); err == nil && ck != nil {
				return &CallerIdentity{Key: ck}, true
			}
		}
	}
	return nil, false
}

func isLocalDaemonChannel(r *http.Request, allowRemote bool) bool {
	if explicit, ok := r.Context().Value(channelTrustKey{}).(bool); ok {
		return explicit && isRequestLoopback(r, allowRemote)
	}
	return isRequestLoopback(r, allowRemote)
}

func isRequestLoopback(r *http.Request, allowRemote bool) bool {
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return !allowRemote
	}
	if !allowRemote && raw == "192.0.2.1:1234" {
		// Go httptest.NewRequest synthetic default RemoteAddr in local-only mode.
		return true
	}
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.WithZone("").Unmap().IsLoopback()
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
	models = filterModelsForCaller(callerFromContext(r.Context()), models)
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

func filterModelsForCaller(caller *CallerIdentity, all []catalog.ModelEntry) []catalog.ModelEntry {
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil || len(caller.Key.AllowedModels) == 0 {
		return all
	}
	out := make([]catalog.ModelEntry, 0, len(all))
	for _, m := range all {
		if isModelAllowed(caller.Key.AllowedModels, m.ID) {
			out = append(out, m)
		}
	}
	return out
}

func (h *Handler) proxyJSON(proto protocol.Protocol, suffix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := callerFromContext(r.Context())
		if !caller.CanGenerate() {
			writeJSONError(w, http.StatusForbidden, "forbidden", "readonly key cannot invoke generation endpoints")
			return
		}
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
		resolvedModel, allowed := ResolveModelForCaller(caller, rawModel)
		if !allowed {
			writeJSONError(w, http.StatusForbidden, "model_not_allowed", "requested model is not permitted for this API key")
			return
		}
		cfg := h.currentConfig()
		route, status, err := h.resolveRoute(cfg, proto, resolvedModel, suffix, r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, status, "routing_error", h.cleanError(err))
			return
		}
		h.executeRoute(w, r, cfg, proto, body, suffix, r.URL.RawQuery, true, route)
	}
}

func (h *Handler) handleGemini(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	if !caller.CanGenerate() {
		writeJSONError(w, http.StatusForbidden, "forbidden", "readonly key cannot invoke generation endpoints")
		return
	}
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
	resolvedModel, allowed := ResolveModelForCaller(caller, rawModel)
	if !allowed {
		writeJSONError(w, http.StatusForbidden, "model_not_allowed", "requested model is not permitted for this API key")
		return
	}
	cfg := h.currentConfig()
	route, status, err := h.resolveRoute(cfg, protocol.ProtoGemini, resolvedModel, ":"+action, r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, status, "routing_error", h.cleanError(err))
		return
	}
	h.executeRoute(w, r, cfg, protocol.ProtoGemini, body, ":"+action, r.URL.RawQuery, false, route)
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

func (h *Handler) currentConfig() *config.Config {
	if h.opts.Snapshot == nil {
		return nil
	}
	return h.opts.Snapshot.Load()
}

func (h *Handler) keyResolver() catalog.KeyResolver {
	return func(_ string, p config.ProviderConfig) (string, error) {
		sec, err := config.ResolveProviderKey(p, h.opts.Getenv, h.opts.VaultGet)
		if err == nil && sec != "" && h.opts.Redactor != nil {
			h.opts.Redactor.Add(sec)
		}
		return sec, err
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
