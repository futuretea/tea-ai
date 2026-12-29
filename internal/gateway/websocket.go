package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

const wsFirstFrameTimeout = 60 * time.Second

func (h *Handler) handleResponsesWebSocket(w http.ResponseWriter, r *http.Request) {
	caller := callerFromContext(r.Context())
	if !caller.CanGenerate() {
		writeJSONError(w, http.StatusForbidden, "forbidden", "readonly key cannot invoke generation endpoints")
		return
	}
	if !protocol.IsWebSocketUpgrade(r) {
		writeJSONError(w, http.StatusUpgradeRequired, "upgrade_required", "GET /v1/responses requires WebSocket upgrade")
		return
	}
	if !h.enterWS() {
		writeJSONError(w, http.StatusServiceUnavailable, "shutting_down", "gateway is shutting down")
		return
	}
	defer h.wsWG.Done()

	clientConn, err := protocol.AcceptResponsesWebSocket(w, r)
	if err != nil {
		return
	}
	defer func() { _ = clientConn.CloseNow() }()

	connCtx, connCancel := context.WithCancel(r.Context())
	defer connCancel()
	if h.wsCtx != nil {
		stopDrain := context.AfterFunc(h.wsCtx, connCancel)
		defer stopDrain()
	}
	h.serveResponsesWebSocket(connCtx, r, caller, clientConn)
}

func (h *Handler) serveResponsesWebSocket(ctx context.Context, r *http.Request, caller *CallerIdentity, clientConn *websocket.Conn) {
	firstFrame, ok := h.readFirstWSFrame(ctx, clientConn)
	if !ok {
		return
	}
	cfg := h.currentConfig()
	route, signals, errType, errMsg := h.resolveInitialWSRoutePayload(r, caller, cfg, firstFrame)
	if errMsg != "" {
		h.failWSClient(ctx, clientConn, errType, errMsg)
		return
	}
	// Reserve Turn 1 caller budget/concurrency BEFORE dialing upstream so
	// exhausted tenants cannot open upstream sockets or burn shared RPM/leases.
	initResv, initEstTok, initEstUSD, errType, errMsg := h.budgets.reserveForFrame(caller, firstFrame, route.Candidates)
	if errMsg != "" {
		h.failWSClient(ctx, clientConn, errType, errMsg)
		return
	}
	initHandedOff := false
	defer func() {
		if !initHandedOff {
			h.budgets.Settle(initResv, 0, 0)
		}
	}()
	sessionID, withinTurn := sessionSignalFromSignals(signals)
	affTarget, _ := h.affinity.Lookup(route.Scope, sessionID, route.Affinity, withinTurn)
	ordered := h.router.Order(route.Scope, route.Strategy, route.Candidates, h.cooldown, h.stats, affTarget)
	if len(ordered) == 0 {
		errType, errMsg := h.noCandidatesWSError(route.Candidates)
		h.failWSClient(ctx, clientConn, errType, errMsg)
		return
	}
	dialed, ok := h.dialResponsesUpstreamWS(ctx, r, cfg, route, firstFrame, signals, ordered, clientConn)
	if !ok {
		return
	}
	defer dialed.lease.Release()
	defer func() { _ = dialed.conn.CloseNow() }()
	reqID := h.inFlight.Start(caller.ID(), dialed.cand.ProviderID, route.Scope, string(protocol.ProtoOpenAIResponses), h.nowFn())
	defer h.inFlight.End(reqID)
	h.events.Publish(TelemetryEvent{
		Type: "request_start", Provider: dialed.cand.ProviderID, Model: route.Scope,
		Protocol: string(protocol.ProtoOpenAIResponses), ClientKeyID: caller.ID(),
	})
	sess := &wsTurnSession{
		h: h, cfg: cfg, caller: caller, route: route, sessionID: sessionID, dialed: dialed,
		initResv: initResv, initEstTok: initEstTok, initEstUSD: initEstUSD,
	}
	initHandedOff = true
	defer sess.settleAbandoned()
	_ = protocol.RelayResponsesWebSocket(ctx, clientConn, dialed.conn, firstFrame, protocol.WebSocketRelayHooks{
		OnClientText: sess.onClientText, OnUpstreamText: sess.onUpstreamText,
	})
}

func (h *Handler) readFirstWSFrame(ctx context.Context, clientConn *websocket.Conn) ([]byte, bool) {
	readCtx, cancel := context.WithTimeout(ctx, wsFirstFrameTimeout)
	defer cancel()
	mt, frame, err := clientConn.Read(readCtx)
	if err != nil {
		return nil, false
	}
	if mt != websocket.MessageText {
		h.failWSClient(ctx, clientConn, "invalid_request", "first WebSocket frame must be a JSON text message")
		return nil, false
	}
	return frame, true
}

type dialedWSUpstream struct {
	conn                       *websocket.Conn
	cand                       Candidate
	spec                       protocol.TargetSpec
	lease                      *CapacityLease
	seq                        uint64
	hadFailover, failoverQuota bool
	failoverCount              int
}

func (h *Handler) dialResponsesUpstreamWS(ctx context.Context, r *http.Request, cfg *config.Config, route resolvedRoute, firstFrame []byte, signals protocol.InboundSignals, ordered []Candidate, clientConn *websocket.Conn) (dialedWSUpstream, bool) {
	inReq := inboundRequest{Proto: protocol.ProtoOpenAIResponses, Body: firstFrame, Suffix: "/responses", RawQuery: r.URL.RawQuery, RewriteBody: true, Signals: signals}
	attempted, skipped := make(map[string]struct{}, len(ordered)), make(map[string]struct{})
	queueTimeout := resolveQueueTimeout(cfg)
	var hadFailover, failoverQuota bool

	for attempts := 0; ; attempts++ {
		remaining := filterViableCandidates(ordered, attempted, skipped)
		if len(remaining) == 0 {
			h.failWSClient(ctx, clientConn, "upstream_error", "all upstream WebSocket candidates failed")
			return dialedWSUpstream{}, false
		}
		cand, lease, _, capErr := h.limiter.Acquire(ctx, remaining, queueTimeout)
		if capErr != nil {
			if errors.Is(capErr, ErrUpstreamCapacity) {
				h.failWSClient(ctx, clientConn, "upstream_capacity_limit", ErrUpstreamCapacity.Error())
			}
			return dialedWSUpstream{}, false
		}
		attempted[cand.ID] = struct{}{}
		upConn, spec, seq, dec, err := h.tryDialOneWS(ctx, r, cfg, cand, inReq, route.ThinkingOverride)
		if err == nil {
			return dialedWSUpstream{conn: upConn, cand: cand, spec: spec, lease: lease, seq: seq, hadFailover: hadFailover, failoverQuota: failoverQuota, failoverCount: attempts}, true
		}
		lease.Release()
		if !h.shouldContinueWSDial(ctx, clientConn, ordered, attempted, skipped, cand, dec, err) {
			return dialedWSUpstream{}, false
		}
		hadFailover, failoverQuota = true, failoverQuota || dec.IsQuotaOrAuth
	}
}

func (h *Handler) shouldContinueWSDial(ctx context.Context, clientConn *websocket.Conn, ordered []Candidate, attempted, skipped map[string]struct{}, cand Candidate, dec FailureDecision, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if dec.SkipSameProvider {
		skipped[cand.ProviderID] = struct{}{}
	}
	if dec.ShouldContinue() && len(filterViableCandidates(ordered, attempted, skipped)) > 0 {
		return true
	}
	h.failWSClient(ctx, clientConn, "upstream_error", fmt.Sprintf("upstream WebSocket handshake failed: %s", h.cleanError(err)))
	return false
}

func (h *Handler) tryDialOneWS(ctx context.Context, r *http.Request, cfg *config.Config, cand Candidate, inReq inboundRequest, thinking *protocol.ThinkingSpec) (*websocket.Conn, protocol.TargetSpec, uint64, FailureDecision, error) {
	seq := h.cooldown.NextSeq()
	spec, err := h.buildTargetSpec(cand, inReq, thinking)
	if err != nil {
		return nil, protocol.TargetSpec{}, seq, h.classifyWSSpecError(cand, seq, cfg.Routing, err), err
	}
	h.stats.MarkProbed(cand.ID)
	client, err := h.proxyPool.ClientForScope(cand.ProxyURL, cand.ProviderID+"/"+cand.KeyID)
	if err != nil {
		dec := ClassifyTransportError("invalid_proxy_url")
		h.recordCandidateCooldown(cand, seq, dec, cfg.Routing)
		return nil, spec, seq, dec, err
	}
	upConn, hs, err := protocol.DialUpstreamWebSocket(ctx, r.Header, spec, client)
	if err == nil {
		return upConn, spec, seq, FailureDecision{}, nil
	}
	dec := h.classifyWSDialError(hs, cfg.Routing, err)
	h.recordCandidateCooldown(cand, seq, dec, cfg.Routing)
	return nil, spec, seq, dec, err
}

func (h *Handler) failWSClient(ctx context.Context, clientConn *websocket.Conn, errType, msg string) {
	wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = protocol.WriteWebSocketError(wCtx, clientConn, errType, msg)
	_ = clientConn.CloseNow()
}

type wsTurnSession struct {
	mu                     sync.Mutex
	h                      *Handler
	cfg                    *config.Config
	caller                 *CallerIdentity
	route                  resolvedRoute
	sessionID              string
	dialed                 dialedWSUpstream
	initResv, resv         *BudgetReservation
	initEstTok, estTokens  int64
	initEstUSD, estUSD     float64
	active                 bool
	turnModel              string
	turnSeq                uint64
	sniffer                *protocol.UsageSniffer
	turnStart              time.Time
}

type wsTurnSnapshot struct {
	resv      *BudgetReservation
	modelID   string
	seq       uint64
	estTokens int64
	estUSD    float64
	usage     protocol.Usage
	duration  time.Duration
	errBody   []byte
}

func (s *wsTurnSession) onClientText(relayCtx context.Context, frame []byte, isFirst bool) ([]byte, string, string, error) {
	eventType := protocol.ExtractWebSocketEventType(frame)
	rawModel, hasModel := protocol.ExtractTopLevelModel(frame)
	if !isFirst && eventType != "response.create" && !hasModel {
		return frame, "", "", nil
	}
	if !isFirst && s.isTurnActive() {
		return nil, "concurrent_turn_unsupported", "a response is already in progress on this WebSocket connection; wait for completion before sending another response.create", nil
	}
	turnSpec, rejectType, rejectMsg := resolveWSTurnModelSpec(s.caller, s.dialed.cand, s.route.Scope, s.dialed.spec, rawModel, hasModel, isFirst)
	if rejectMsg != "" {
		return nil, rejectType, rejectMsg, nil
	}
	out, err := protocol.PrepareResponsesWSOutboundFrame(frame, turnSpec)
	if err != nil {
		return nil, "invalid_request", s.h.cleanError(err), nil
	}
	rejectType, rejectMsg, err = s.commitClientTurn(relayCtx, frame, turnSpec.UpstreamModel, isFirst)
	if err != nil || rejectMsg != "" {
		return nil, rejectType, rejectMsg, err
	}
	return out, "", "", nil
}

func (s *wsTurnSession) commitClientTurn(relayCtx context.Context, frame []byte, upstreamModel string, isFirst bool) (string, string, error) {
	resv, estTok, estUSD, rejectType, rejectMsg := s.reserveTurnBudget(frame, upstreamModel, isFirst)
	if rejectMsg != "" {
		return rejectType, rejectMsg, nil
	}
	if !isFirst {
		if rejectType, rejectMsg, err := s.acquireNextTurnRPM(relayCtx); err != nil || rejectMsg != "" {
			s.h.budgets.Settle(resv, 0, 0)
			return rejectType, rejectMsg, err
		}
	}
	turnSeq := s.dialed.seq
	if !isFirst {
		turnSeq = s.h.cooldown.NextSeq()
	}
	if !s.activateTurn(upstreamModel, turnSeq, resv, estTok, estUSD) {
		s.h.budgets.Settle(resv, 0, 0)
		return "concurrent_turn_unsupported", "a response is already in progress on this WebSocket connection", nil
	}
	return "", "", nil
}

func (s *wsTurnSession) isTurnActive() bool {
	s.mu.Lock()
	v := s.active
	s.mu.Unlock()
	return v
}

func (s *wsTurnSession) acquireNextTurnRPM(relayCtx context.Context) (string, string, error) {
	if _, err := s.h.limiter.AcquireRPMSlot(relayCtx, s.dialed.cand, resolveQueueTimeout(s.cfg)); err != nil {
		if errors.Is(err, ErrUpstreamCapacity) {
			return "upstream_capacity_limit", ErrUpstreamCapacity.Error(), nil
		}
		return "", "", err
	}
	return "", "", nil
}

func (s *wsTurnSession) reserveTurnBudget(frame []byte, upstreamModel string, isFirst bool) (*BudgetReservation, int64, float64, string, string) {
	if isFirst {
		s.mu.Lock()
		resv, estTok, estUSD := s.initResv, s.initEstTok, s.initEstUSD
		s.initResv = nil
		s.mu.Unlock()
		return resv, estTok, estUSD, "", ""
	}
	turnCand := s.dialed.cand
	turnCand.ModelID = upstreamModel
	return s.h.budgets.reserveForFrame(s.caller, frame, []Candidate{turnCand})
}

func (s *wsTurnSession) activateTurn(upstreamModel string, seq uint64, resv *BudgetReservation, estTok int64, estUSD float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		return false
	}
	s.active, s.turnModel, s.turnSeq, s.resv, s.estTokens, s.estUSD = true, upstreamModel, seq, resv, estTok, estUSD
	s.sniffer, s.turnStart = protocol.NewUsageSniffer(protocol.ProtoOpenAIResponses), s.h.nowFn()
	return true
}

func (s *wsTurnSession) onUpstreamText(frame []byte) []byte {
	evType := protocol.ExtractWebSocketEventType(frame)
	failed := evType == "response.failed" || evType == "error"
	terminal := failed || evType == "response.completed" || evType == "response.incomplete"
	s.mu.Lock()
	if s.sniffer != nil {
		s.sniffer.ObserveJSON(frame)
	}
	var snap wsTurnSnapshot
	var popped bool
	if terminal {
		snap, popped = s.popActiveTurnLocked()
	}
	s.mu.Unlock()
	if popped {
		if failed {
			snap.errBody = protocol.CapInlineErrorBody(frame)
		}
		s.settleCompletedTurn(snap, !failed, "ws_"+evType)
	}
	return frame
}

func (s *wsTurnSession) popActiveTurnLocked() (wsTurnSnapshot, bool) {
	if !s.active {
		return wsTurnSnapshot{}, false
	}
	s.active = false
	modelID := s.turnModel
	if modelID == "" {
		modelID = s.dialed.cand.ModelID
	}
	snap := wsTurnSnapshot{resv: s.resv, modelID: modelID, seq: s.turnSeq, estTokens: s.estTokens, estUSD: s.estUSD, usage: s.sniffer.Usage(), duration: s.h.nowFn().Sub(s.turnStart)}
	s.resv = nil
	return snap, true
}

func (s *wsTurnSession) settleCompletedTurn(snap wsTurnSnapshot, succeeded bool, failReason string) {
	totalTokens := usageTokens(snap.usage)
	costUSD := ComputeActualCostUSD(snap.modelID, s.dialed.cand.Provider, snap.usage)
	s.h.budgets.Settle(snap.resv, totalTokens, costUSD)
	cand := s.dialed.cand
	cand.ModelID = snap.modelID
	res := protocol.Result{StatusCode: http.StatusSwitchingProtocols, HeadersWritten: true, Streamed: true, Usage: snap.usage, Duration: snap.duration, InlineErrorSeen: !succeeded}
	if !succeeded {
		dec := s.h.classifyInlineStreamFailure(snap.errBody, failReason, s.cfg.Routing)
		s.h.recordCandidateCooldown(cand, snap.seq, dec, s.cfg.Routing)
		s.h.recordFailedUsage(s.caller, cand, protocol.ProtoOpenAIResponses, protocol.AttemptOutcome{Result: res}, dec, s.dialed.failoverCount)
		return
	}
	s.h.cooldown.RecordSuccess(cand.ProviderID, cand.KeyID, cand.ModelID, snap.seq)
	s.h.stats.RecordObservation(cand.ID, totalTokens, snap.duration)
	s.h.affinity.Record(s.route.Scope, s.sessionID, cand.ID, s.route.Affinity, snap.usage, s.dialed.hadFailover, s.dialed.failoverQuota)
	s.h.recordSuccessUsage(s.caller, cand, protocol.ProtoOpenAIResponses, res, costUSD, s.dialed.failoverCount)
	if s.h.opts.OnResult != nil {
		s.h.opts.OnResult(cand.ProviderID, cand.ModelID, res)
	}
}

func (s *wsTurnSession) settleAbandoned() {
	s.mu.Lock()
	unusedInit := s.initResv
	s.initResv = nil
	snap, ok := s.popActiveTurnLocked()
	s.mu.Unlock()
	if unusedInit != nil {
		s.h.budgets.Settle(unusedInit, 0, 0)
	}
	if !ok {
		return
	}
	s.h.budgets.Settle(snap.resv, max(usageTokens(snap.usage), snap.estTokens), maxFloat(ComputeActualCostUSD(snap.modelID, s.dialed.cand.Provider, snap.usage), snap.estUSD))
	cand := s.dialed.cand
	cand.ModelID = snap.modelID
	s.h.recordFailedUsage(s.caller, cand, protocol.ProtoOpenAIResponses, protocol.AttemptOutcome{
		Result: protocol.Result{StatusCode: http.StatusSwitchingProtocols, Streamed: true, Usage: snap.usage, Duration: snap.duration},
	}, FailureDecision{Reason: "ws_abandoned"}, s.dialed.failoverCount)
}
