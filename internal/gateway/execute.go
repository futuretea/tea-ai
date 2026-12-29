package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

func (h *Handler) executeRoute(
	w http.ResponseWriter,
	r *http.Request,
	cfg *config.Config,
	proto protocol.Protocol,
	body []byte,
	suffix string,
	rawQuery string,
	rewriteBody bool,
	route resolvedRoute,
) {
	caller := callerFromContext(r.Context())
	resv, estTokens, estUSD, ok := h.reserveCallerBudget(w, caller, body, route)
	if !ok {
		return
	}
	var actualTokens int64
	var actualUSD float64
	defer func() {
		h.budgets.Settle(resv, actualTokens, actualUSD)
	}()

	sessionID, withinTurn := ExtractSessionSignal(r, body, proto)
	affTarget, _ := h.affinity.Lookup(route.Scope, sessionID, route.Affinity, withinTurn)
	ordered := h.router.Order(route.Scope, route.Strategy, route.Candidates, h.cooldown, h.stats, affTarget)
	if len(ordered) == 0 {
		writeJSONError(w, http.StatusServiceUnavailable, "routing_error", "no available upstream candidates")
		return
	}

	reqID := h.inFlight.Start(caller.ID(), ordered[0].ProviderID, route.Scope, string(proto), h.nowFn())
	defer h.inFlight.End(reqID)
	h.events.Publish(TelemetryEvent{
		Type: "request_start", Provider: ordered[0].ProviderID, Model: route.Scope,
		Protocol: string(proto), ClientKeyID: caller.ID(),
	})

	var hadFailover, failoverQuota bool
	for idx, cand := range ordered {
		hasNext := idx < len(ordered)-1
		done, decision, outcome, err := h.tryCandidate(w, r, cfg, proto, body, suffix, rawQuery, rewriteBody, route, cand, hasNext, sessionID, hadFailover, failoverQuota, idx, estTokens, estUSD, &actualTokens, &actualUSD)
		if done {
			return
		}
		hadFailover = true
		failoverQuota = failoverQuota || decision.IsQuotaOrAuth
		if !decision.ShouldContinue() || !hasNext {
			h.recordFailedUsage(caller, cand, proto, outcome, decision, idx)
			h.writeFinalFailure(w, cand, outcome, decision, err)
			return
		}
	}
}

func (h *Handler) reserveCallerBudget(w http.ResponseWriter, caller *CallerIdentity, body []byte, route resolvedRoute) (*BudgetReservation, int64, float64, bool) {
	estTokens := max(int64(len(body)/4), 1)
	estUSD := EstimateMaxRequestUSD(route.Candidates, estTokens)
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil {
		return nil, estTokens, estUSD, true
	}
	resv, err := h.budgets.Reserve(caller.Key, estTokens, estUSD)
	if err == nil {
		return resv, estTokens, estUSD, true
	}
	if errors.Is(err, ErrBudgetStoreDown) {
		writeJSONError(w, http.StatusServiceUnavailable, "budget_store_unavailable", err.Error())
		return nil, 0, 0, false
	}
	writeJSONError(w, http.StatusTooManyRequests, "budget_exceeded", err.Error())
	return nil, 0, 0, false
}

func (h *Handler) tryCandidate(
	w http.ResponseWriter,
	r *http.Request,
	cfg *config.Config,
	proto protocol.Protocol,
	body []byte,
	suffix string,
	rawQuery string,
	rewriteBody bool,
	route resolvedRoute,
	cand Candidate,
	hasNext bool,
	sessionID string,
	hadFailover bool,
	failoverQuota bool,
	failoverCount int,
	estTokens int64,
	estUSD float64,
	actualTokens *int64,
	actualUSD *float64,
) (bool, FailureDecision, protocol.AttemptOutcome, error) {
	seq := h.cooldown.NextSeq()
	spec, err := h.buildTargetSpec(cand, proto, body, suffix, rawQuery, rewriteBody, route.ThinkingOverride)
	if err != nil {
		dec := FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindAuthBilling,
			Reason: "key_resolve_error", IsQuotaOrAuth: true, NoClientRetry: true,
		}
		h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, dec, cfg.Routing, cand.DisableCooling)
		return false, dec, protocol.AttemptOutcome{}, err
	}

	h.stats.MarkProbed(cand.ID)
	client := h.proxyPool.ClientFor(cand.ProxyURL)
	hold := protocol.HoldOptions{
		Enabled:                 hasNext,
		BootstrapTimeout:        route.BootstrapTimeout,
		DisableBootstrapTimeout: route.DisableBootstrapTimeout || (cand.Provider.PassthroughOnly && route.BootstrapTimeout == 0),
	}
	outcome, err := protocol.ForwardAttempt(r.Context(), w, r, body, spec, client, hold)
	if outcome.Committed {
		h.finishCommittedAttempt(r, cfg, cand, proto, seq, route, sessionID, hadFailover, failoverQuota, failoverCount, estTokens, estUSD, outcome.Result, err, actualTokens, actualUSD)
		return true, FailureDecision{}, outcome, nil
	}
	if ctxErr := r.Context().Err(); ctxErr != nil {
		h.recordFailedUsage(callerFromContext(r.Context()), cand, proto, outcome, FailureDecision{Reason: "client_canceled"}, failoverCount)
		return true, FailureDecision{}, outcome, ctxErr
	}
	dec := h.classifyOutcome(outcome, err, cfg.Routing)
	h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, dec, cfg.Routing, cand.DisableCooling)
	if !cand.DisableCooling && dec.ShouldCooldown() {
		h.events.Publish(TelemetryEvent{
			Type: "cooldown_change", Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID, Reason: dec.Reason,
		})
	}
	return false, dec, outcome, err
}

func (h *Handler) finishCommittedAttempt(
	r *http.Request,
	cfg *config.Config,
	cand Candidate,
	proto protocol.Protocol,
	seq uint64,
	route resolvedRoute,
	sessionID string,
	hadFailover bool,
	failoverQuota bool,
	failoverCount int,
	estTokens int64,
	estUSD float64,
	res protocol.Result,
	err error,
	actualTokens *int64,
	actualUSD *float64,
) {
	totalTokens := res.Usage.InputTokens + res.Usage.OutputTokens + res.Usage.CacheReadTokens + res.Usage.CacheWriteTokens
	costUSD := ComputeActualCostUSD(cand.ModelID, cand.Provider, res.Usage)
	if err != nil {
		// Prevent abort-before-[DONE] budget bypass: settle observed usage or conservative input estimate.
		*actualTokens = max(totalTokens, estTokens)
		*actualUSD = maxFloat(costUSD, estUSD)
		reason := "stream_error"
		if r.Context().Err() != nil {
			reason = "client_canceled"
		}
		h.recordFailedUsage(callerFromContext(r.Context()), cand, proto, protocol.AttemptOutcome{Result: res}, FailureDecision{Reason: reason}, failoverCount)
		if r.Context().Err() == nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || res.InlineErrorSeen {
		reason := "upstream_error"
		if res.InlineErrorSeen {
			reason = "inline_stream_error"
			h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, ClassifyTransportError(reason), cfg.Routing, cand.DisableCooling)
		}
		h.recordFailedUsage(callerFromContext(r.Context()), cand, proto, protocol.AttemptOutcome{Result: res}, FailureDecision{Reason: reason}, failoverCount)
		return
	}
	h.cooldown.RecordSuccess(cand.ProviderID, cand.KeyID, cand.ModelID, seq)
	*actualTokens = totalTokens
	*actualUSD = costUSD
	h.stats.RecordObservation(cand.ID, totalTokens, res.TTFT)
	h.affinity.Record(route.Scope, sessionID, cand.ID, route.Affinity, res.Usage, hadFailover, failoverQuota)
	h.recordSuccessUsage(callerFromContext(r.Context()), cand, proto, res, costUSD, failoverCount)
	if h.opts.OnResult != nil {
		h.opts.OnResult(cand.ProviderID, cand.ModelID, res)
	}
}

func (h *Handler) recordSuccessUsage(caller *CallerIdentity, cand Candidate, proto protocol.Protocol, res protocol.Result, costUSD float64, failovers int) {
	totalTokens := res.Usage.InputTokens + res.Usage.OutputTokens + res.Usage.CacheReadTokens + res.Usage.CacheWriteTokens
	if h.opts.Store != nil {
		h.opts.Store.RecordUsageAsync(store.UsageRecord{
			Timestamp: h.nowFn().UTC().Unix(), ClientKeyID: caller.ID(),
			Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID, Protocol: string(proto),
			StatusCode: res.StatusCode, InputTokens: res.Usage.InputTokens, OutputTokens: res.Usage.OutputTokens,
			CacheReadTokens: res.Usage.CacheReadTokens, CacheWriteTokens: res.Usage.CacheWriteTokens,
			ReasoningTokens: res.Usage.ReasoningTokens, CostUSD: costUSD,
			TTFTMs: res.TTFT.Milliseconds(), DurationMs: res.Duration.Milliseconds(),
			Streamed: res.Streamed, FailoverCount: failovers,
		})
	}
	h.events.Publish(TelemetryEvent{
		Type: "request_done", Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID,
		Protocol: string(proto), ClientKeyID: caller.ID(), StatusCode: res.StatusCode,
		Tokens: totalTokens, CostUSD: costUSD, DurationMs: res.Duration.Milliseconds(),
	})
}

func (h *Handler) recordFailedUsage(caller *CallerIdentity, cand Candidate, proto protocol.Protocol, outcome protocol.AttemptOutcome, dec FailureDecision, failovers int) {
	u := outcome.Result.Usage
	totalTokens := u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
	costUSD := ComputeActualCostUSD(cand.ModelID, cand.Provider, u)
	status := outcome.Result.StatusCode
	if h.opts.Store != nil {
		h.opts.Store.RecordUsageAsync(store.UsageRecord{
			Timestamp: h.nowFn().UTC().Unix(), ClientKeyID: caller.ID(),
			Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID, Protocol: string(proto),
			StatusCode: status, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
			ReasoningTokens: u.ReasoningTokens, CostUSD: costUSD,
			DurationMs: outcome.Result.Duration.Milliseconds(),
			Streamed:   outcome.Result.Streamed, FailoverCount: failovers, ErrorReason: dec.Reason,
		})
	}
	h.events.Publish(TelemetryEvent{
		Type: "request_done", Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID,
		Protocol: string(proto), ClientKeyID: caller.ID(), StatusCode: status,
		Tokens: totalTokens, CostUSD: costUSD, DurationMs: outcome.Result.Duration.Milliseconds(), Reason: dec.Reason,
	})
}

func (h *Handler) classifyOutcome(outcome protocol.AttemptOutcome, err error, rc config.RoutingConfig) FailureDecision {
	if errors.Is(err, protocol.ErrInvalidRequest) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "invalid_request"}
	}
	if outcome.EmptyStream {
		return ClassifyTransportError("empty_stream")
	}
	if outcome.TimedOut {
		return ClassifyTransportError("bootstrap_timeout")
	}
	if outcome.HeldResponse != nil {
		status := outcome.HeldResponse.StatusCode
		if outcome.InlineError && status == http.StatusOK {
			status = 0
		}
		errBody := outcome.HeldResponse.ErrorBody
		if len(errBody) == 0 {
			errBody = outcome.HeldResponse.Body
		}
		return ClassifyHTTPFailure(status, outcome.HeldResponse.Headers, errBody, rc.RequestScopedErrors, h.nowFn())
	}
	reason := "transport_error"
	if isTimeoutError(err) {
		reason = "upstream_timeout"
	}
	return ClassifyTransportError(reason)
}

func (h *Handler) applyFinalFailureHeaders(headers http.Header, status int, passthroughOnly bool, dec FailureDecision) {
	if !passthroughOnly {
		CapRetryAfterHeader(headers, h.nowFn(), maxClientRetryAfterSeconds, dec.NoClientRetry)
		return
	}
	if dec.NoClientRetry || dec.IsQuotaOrAuth || status == http.StatusTooManyRequests || status == 529 {
		headers.Set("X-Should-Retry", "false")
	}
}

func (h *Handler) writeFinalFailure(w http.ResponseWriter, cand Candidate, outcome protocol.AttemptOutcome, dec FailureDecision, err error) {
	if outcome.HeldResponse != nil {
		hr := *outcome.HeldResponse
		if hr.Headers != nil {
			hr.Headers = hr.Headers.Clone()
		} else {
			hr.Headers = http.Header{}
		}
		h.applyFinalFailureHeaders(hr.Headers, hr.StatusCode, cand.Provider.PassthroughOnly, dec)
		_ = hr.WriteTo(w)
		return
	}
	if errors.Is(err, protocol.ErrInvalidRequest) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", h.cleanError(err))
		return
	}
	code := http.StatusBadGateway
	if isTimeoutError(err) || outcome.TimedOut {
		code = http.StatusGatewayTimeout
	}
	msg := "upstream request failed"
	if err != nil {
		msg = fmt.Sprintf("upstream request failed: %s", h.cleanError(err))
	}
	writeJSONError(w, code, "upstream_error", msg)
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, protocol.ErrBootstrapTimeout) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// ProxyPool reuses per-proxy_url HTTP clients that always clone DefaultTransport,
// enforce ResponseHeaderTimeout, and refuse cross-origin redirects.
type ProxyPool struct {
	mu      sync.Mutex
	base    *http.Client
	clients map[string]*http.Client
}

func NewProxyPool(base *http.Client) *ProxyPool {
	if base == nil {
		base = newDefaultGatewayHTTPClient()
	}
	return &ProxyPool{base: base, clients: make(map[string]*http.Client)}
}

func (p *ProxyPool) ClientFor(proxyURL string) *http.Client {
	key := normalizeProxyKey(proxyURL)
	if key == "" {
		return p.base
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[key]; ok {
		return c
	}
	c := buildProxyClient(key)
	p.clients[key] = c
	return c
}

func (p *ProxyPool) CloseIdleConnections() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.CloseIdleConnections()
	}
	p.base.CloseIdleConnections()
}

func normalizeProxyKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "direct") || strings.EqualFold(trimmed, "none") {
		return "direct"
	}
	return trimmed
}

func buildProxyClient(key string) *http.Client {
	tr := cloneBaseTransport()
	if key == "direct" {
		tr.Proxy = nil
	} else if u, err := url.Parse(key); err == nil && u.Host != "" {
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func cloneBaseTransport() *http.Transport {
	var tr *http.Transport
	if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
		tr = def.Clone()
	} else {
		tr = &http.Transport{
			Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second, ForceAttemptHTTP2: true,
		}
	}
	tr.MaxIdleConns = 128
	tr.MaxIdleConnsPerHost = 64
	tr.ResponseHeaderTimeout = 120 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}
