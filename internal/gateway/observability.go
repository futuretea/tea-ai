package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

const (
	eventRingCapacity    = 256
	subChannelBuffer     = 64
	sseKeepaliveInterval = 25 * time.Second
)

// TelemetryEvent is a strictly allowlisted metadata-only event broadcast on
// GET /v1/tea-ai/events (never contains prompt bodies, outputs, or secrets).
type TelemetryEvent struct {
	ID          uint64  `json:"id"`
	Type        string  `json:"type"` // snapshot | request_start | request_done | cooldown_change | config_reloaded
	Timestamp   int64   `json:"ts"`
	Provider    string  `json:"provider,omitempty"`
	KeyID       string  `json:"key_id,omitempty"`
	Model       string  `json:"model,omitempty"`
	Protocol    string  `json:"protocol,omitempty"`
	ClientKeyID string  `json:"client_key_id,omitempty"`
	StatusCode  int     `json:"status_code,omitempty"`
	Tokens      int64   `json:"tokens,omitempty"`
	CostUSD     float64 `json:"cost_usd,omitempty"`
	DurationMs  int64   `json:"duration_ms,omitempty"`
	Reason      string  `json:"reason,omitempty"`
}

// EventHub broadcasts sanitized operational events to SSE clients with a
// bounded ring buffer supporting Last-Event-ID replay and zero hot-path blocking.
type EventHub struct {
	mu      sync.Mutex
	nextID  uint64
	ring    []TelemetryEvent
	subs    map[uint64]chan TelemetryEvent
	subSeq  uint64
	closed  bool
	closeCh chan struct{}
}

func NewEventHub() *EventHub {
	return &EventHub{
		ring:    make([]TelemetryEvent, 0, eventRingCapacity),
		subs:    make(map[uint64]chan TelemetryEvent),
		closeCh: make(chan struct{}),
	}
}

func (h *EventHub) Publish(ev TelemetryEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.nextID++
	ev.ID = h.nextID
	if ev.Timestamp == 0 {
		ev.Timestamp = time.Now().UTC().Unix()
	}
	if len(h.ring) >= eventRingCapacity {
		copy(h.ring, h.ring[1:])
		h.ring[len(h.ring)-1] = ev
	} else {
		h.ring = append(h.ring, ev)
	}
	for _, ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *EventHub) Subscribe(lastEventID uint64) ([]TelemetryEvent, <-chan TelemetryEvent, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var backlog []TelemetryEvent
	if lastEventID > 0 {
		for _, ev := range h.ring {
			if ev.ID > lastEventID {
				backlog = append(backlog, ev)
			}
		}
	}
	ch := make(chan TelemetryEvent, subChannelBuffer)
	if h.closed {
		close(ch)
		return backlog, ch, func() {}
	}
	h.subSeq++
	id := h.subSeq
	h.subs[id] = ch
	unsub := func() {
		h.mu.Lock()
		if c, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(c)
		}
		h.mu.Unlock()
	}
	return backlog, ch, unsub
}

func (h *EventHub) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	close(h.closeCh)
	for id, ch := range h.subs {
		delete(h.subs, id)
		close(ch)
	}
}

// InFlightRequest summarizes an active request for GET /v1/tea-ai/status.
type InFlightRequest struct {
	ID            string    `json:"id"`
	ClientKeyID   string    `json:"client_key_id"`
	Provider      string    `json:"provider,omitempty"`
	Model         string    `json:"model"`
	Protocol      string    `json:"protocol"`
	StartedAt     int64     `json:"started_at"`
	ElapsedMs     int64     `json:"elapsed_ms"`
	startedAtTime time.Time
}

type InFlightTracker struct {
	mu    sync.Mutex
	seq   atomic.Uint64
	items map[string]InFlightRequest
}

func NewInFlightTracker() *InFlightTracker {
	return &InFlightTracker{items: make(map[string]InFlightRequest)}
}

func (t *InFlightTracker) Start(clientKeyID, provider, model, proto string, now time.Time) string {
	id := fmt.Sprintf("req_%d", t.seq.Add(1))
	t.mu.Lock()
	t.items[id] = InFlightRequest{
		ID: id, ClientKeyID: clientKeyID, Provider: provider, Model: model, Protocol: proto,
		StartedAt: now.UTC().Unix(), startedAtTime: now,
	}
	t.mu.Unlock()
	return id
}

func (t *InFlightTracker) End(id string) {
	t.mu.Lock()
	delete(t.items, id)
	t.mu.Unlock()
}

func (t *InFlightTracker) Snapshot(now time.Time) []InFlightRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]InFlightRequest, 0, len(t.items))
	for _, it := range t.items {
		it.ElapsedMs = max(now.Sub(it.startedAtTime).Milliseconds(), 0)
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// StatusCooldown extends CooldownStatus with the computed remaining seconds
// for GET /v1/tea-ai/status and `tea-ai top --json`.
type StatusCooldown struct {
	CooldownStatus
	RemainingSeconds int64 `json:"remaining_seconds,omitempty"`
}

// StatusSnapshot is the strongly-typed payload returned by GET /v1/tea-ai/status
// and emitted as the initial SSE snapshot event on GET /v1/tea-ai/events.
type StatusSnapshot struct {
	Status         string              `json:"status"`
	Version        string              `json:"version"`
	UptimeSeconds  int64               `json:"uptime_seconds"`
	Mode           string              `json:"mode"`
	SafeMode       bool                `json:"safe_mode"`
	ProvidersCount int                 `json:"providers_count"`
	GroupsCount    int                 `json:"groups_count"`
	Cooldowns      []StatusCooldown    `json:"cooldowns"`
	InFlight       []InFlightRequest   `json:"in_flight"`
	Usage24h       *store.UsageSummary `json:"usage_24h,omitempty"`
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	if !caller.CanObserveAll() {
		writeJSONError(w, http.StatusForbidden, "forbidden", "status endpoint requires admin or readonly role")
		return
	}
	h.ServeControlStatus(w, r)
}

// ServeControlStatus serves the read-only status snapshot for the daemon control plane.
func (h *Handler) ServeControlStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.buildStatusSnapshot())
}

func (h *Handler) buildStatusSnapshot() StatusSnapshot {
	now := h.nowFn()
	cfg := h.currentConfig()
	provCount, groupCount := 0, 0
	mode := "local"
	if cfg != nil {
		provCount = len(cfg.Providers)
		groupCount = len(cfg.Groups)
		if cfg.Server.AllowRemote {
			mode = "remote"
		}
	}
	rawCooldowns := h.cooldown.Snapshot()
	cooldowns := make([]StatusCooldown, 0, len(rawCooldowns))
	for _, c := range rawCooldowns {
		var rem int64
		if d := c.Until.Sub(now); d > 0 {
			rem = int64(math.Ceil(d.Seconds()))
		}
		cooldowns = append(cooldowns, StatusCooldown{
			CooldownStatus:   c,
			RemainingSeconds: rem,
		})
	}
	snap := StatusSnapshot{
		Status:         "ok",
		Version:        h.opts.Version,
		UptimeSeconds:  max(int64(now.Sub(h.startedAt).Seconds()), 0),
		Mode:           mode,
		SafeMode:       h.isSafeMode(),
		ProvidersCount: provCount,
		GroupsCount:    groupCount,
		Cooldowns:      cooldowns,
		InFlight:       h.inFlight.Snapshot(now),
	}
	if h.opts.Store != nil {
		if rep, err := h.opts.Store.QueryUsage(store.UsageQuery{Range: "24h", Limit: 1, Now: now}); err == nil {
			sum := rep.Summary
			snap.Usage24h = &sum
		}
	}
	return snap
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	if !caller.CanObserveAll() {
		writeJSONError(w, http.StatusForbidden, "forbidden", "events endpoint requires admin or readonly role")
		return
	}
	h.ServeControlEvents(w, r)
}

// ServeControlEvents streams allowlisted telemetry SSE events for the daemon control plane.
func (h *Handler) ServeControlEvents(w http.ResponseWriter, r *http.Request) {
	var lastID uint64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		lastID, _ = strconv.ParseUint(raw, 10, 64)
	}
	backlog, ch, unsub := h.events.Subscribe(lastID)
	defer unsub()

	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	protocol.WriteSSEHeaders(w, http.StatusOK)
	rc := http.NewResponseController(w)

	if writeSSEEvent(w, rc, 0, "snapshot", h.buildStatusSnapshot()) != nil {
		return
	}
	for _, ev := range backlog {
		if writeSSEEvent(w, rc, ev.ID, ev.Type, ev) != nil {
			return
		}
	}
	streamEventsLoop(r, w, rc, ch)
}

func streamEventsLoop(r *http.Request, w http.ResponseWriter, rc *http.ResponseController, ch <-chan TelemetryEvent) {
	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			_ = rc.Flush()
		case ev, ok := <-ch:
			if !ok || writeSSEEvent(w, rc, ev.ID, ev.Type, ev) != nil {
				return
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, rc *http.ResponseController, id uint64, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if id > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\n", id); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
		return err
	}
	_ = rc.Flush()
	return nil
}

func (h *Handler) handleUsage(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	clientKeyID := strings.TrimSpace(r.URL.Query().Get("client_key_id"))
	if !caller.CanObserveAll() {
		clientKeyID = caller.ID()
	}
	h.serveUsage(w, r, clientKeyID)
}

// ServeControlUsage serves usage metrics for the daemon control plane.
func (h *Handler) ServeControlUsage(w http.ResponseWriter, r *http.Request) {
	h.serveUsage(w, r, strings.TrimSpace(r.URL.Query().Get("client_key_id")))
}

func (h *Handler) serveUsage(w http.ResponseWriter, r *http.Request, clientKeyID string) {
	if h.opts.Store == nil {
		writeJSON(w, http.StatusOK, store.UsageReport{Range: "24h", ByModel: []store.ModelUsageBreakdown{}, Records: []store.UsageRecord{}})
		return
	}
	cursor, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("cursor")), 10, 64)
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	rep, err := h.opts.Store.QueryUsage(store.UsageQuery{
		Range:       r.URL.Query().Get("range"),
		ClientKeyID: clientKeyID,
		Cursor:      cursor,
		Limit:       limit,
		Now:         h.nowFn(),
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", h.cleanError(err))
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil {
		writeJSON(w, http.StatusOK, map[string]any{"key_id": "local", "name": "local-daemon", "role": "admin"})
		return
	}
	used, inFlight := h.budgets.Snapshot(caller.Key.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"key_id":         caller.Key.ID,
		"name":           caller.Key.Name,
		"key_prefix":     caller.Key.KeyPrefix,
		"role":           caller.Key.Role,
		"allowed_models": caller.Key.AllowedModels,
		"model_aliases":  caller.Key.ModelAliases,
		"limits":         caller.Key.Limits,
		"used":           used,
		"in_flight":      inFlight,
	})
}
