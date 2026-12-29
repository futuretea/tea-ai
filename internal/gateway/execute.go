package gateway

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

type inboundRequest struct {
	Proto       protocol.Protocol
	Body        []byte
	Suffix      string
	RawQuery    string
	RewriteBody bool
	Signals     protocol.InboundSignals
}

type attemptSession struct {
	h                *Handler
	w                http.ResponseWriter
	r                *http.Request
	in               inboundRequest
	cfg              *config.Config
	route            resolvedRoute
	caller           *CallerIdentity
	sessionID        string
	resv             *BudgetReservation
	estTokens        int64
	estUSD           float64
	actualTokens     int64
	actualUSD        float64
	hadFailover      bool
	failoverQuota    bool
	failoverCount    int
	isTokenCount     bool
	skippedProviders map[string]struct{}
}

func isTokenCountSuffix(suffix string) bool { return suffix == "/messages/count_tokens" || suffix == ":countTokens" }
func (s *attemptSession) settle()           { s.h.budgets.Settle(s.resv, s.actualTokens, s.actualUSD) }
func usageTokens(u protocol.Usage) int64    { return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens }

func (h *Handler) executeRoute(w http.ResponseWriter, r *http.Request, in inboundRequest, cfg *config.Config, route resolvedRoute) {
	caller := callerFromContext(r.Context())
	resv, estTokens, estUSD, ok := h.reserveCallerBudget(w, caller, in.Body, route)
	if !ok {
		return
	}
	sessionID, withinTurn := sessionSignalFromSignals(in.Signals)
	isAux := isTokenCountSuffix(in.Suffix)
	sess := &attemptSession{
		h: h, w: w, r: r, in: in, cfg: cfg, route: route, caller: caller,
		sessionID: sessionID, resv: resv, estTokens: estTokens, estUSD: estUSD, isTokenCount: isAux,
	}
	defer sess.settle()

	affTarget, _ := h.affinity.Lookup(route.Scope, sessionID, route.Affinity, withinTurn)
	var ordered []Candidate
	if isAux {
		ordered = h.router.OrderReadOnly(route.Scope, route.Strategy, route.Candidates, h.cooldown, h.stats, affTarget)
		if len(ordered) > 1 {
			ordered = ordered[:1]
		}
	} else {
		ordered = h.router.Order(route.Scope, route.Strategy, route.Candidates, h.cooldown, h.stats, affTarget)
	}
	if len(ordered) == 0 {
		h.writeNoAvailableCandidates(w, route.Candidates)
		return
	}

	reqID := h.inFlight.Start(caller.ID(), ordered[0].ProviderID, route.Scope, string(in.Proto), h.nowFn())
	defer h.inFlight.End(reqID)
	h.events.Publish(TelemetryEvent{
		Type: "request_start", Provider: ordered[0].ProviderID, Model: route.Scope,
		Protocol: string(in.Proto), ClientKeyID: caller.ID(),
	})

	sess.run(ordered)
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

func (s *attemptSession) run(ordered []Candidate) {
	if s.isTokenCount {
		done, dec, outcome, err := s.tryCandidate(ordered[0], false)
		if !done {
			s.finishFinalFailure(ordered[0], outcome, dec, err)
		}
		return
	}
	attempted := make(map[string]struct{}, len(ordered))
	queueTimeout := resolveQueueTimeout(s.cfg)
	for attempts := 0; ; attempts++ {
		remaining := filterViableCandidates(ordered, attempted, s.skippedProviders)
		if len(remaining) == 0 {
			return
		}
		cand, lease, retryAfter, capErr := s.h.limiter.Acquire(s.r.Context(), remaining, queueTimeout)
		if capErr != nil {
			s.handleCapacityError(remaining[0], retryAfter, capErr)
			return
		}
		attempted[cand.ID] = struct{}{}
		s.failoverCount = attempts
		done, dec, outcome, err := s.tryCandidateWithLease(cand, lease, len(remaining) > 1)
		if done {
			return
		}
		if !s.shouldContinueAfterFailure(cand, dec, ordered, attempted) {
			s.finishFinalFailure(cand, outcome, dec, err)
			return
		}
	}
}

func (s *attemptSession) shouldContinueAfterFailure(cand Candidate, dec FailureDecision, ordered []Candidate, attempted map[string]struct{}) bool {
	if dec.SkipSameProvider {
		s.markProviderSkipped(cand.ProviderID)
	}
	s.hadFailover = true
	s.failoverQuota = s.failoverQuota || dec.IsQuotaOrAuth
	return dec.ShouldContinue() && len(filterViableCandidates(ordered, attempted, s.skippedProviders)) > 0
}

func (s *attemptSession) tryCandidateWithLease(cand Candidate, lease *CapacityLease, hasNext bool) (bool, FailureDecision, protocol.AttemptOutcome, error) {
	defer lease.Release()
	return s.tryCandidate(cand, hasNext)
}

func filterViableCandidates(ordered []Candidate, attempted, skippedProviders map[string]struct{}) []Candidate {
	out := make([]Candidate, 0, len(ordered))
	for _, c := range ordered {
		if _, tried := attempted[c.ID]; tried {
			continue
		}
		if _, skip := skippedProviders[c.ProviderID]; skip {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (s *attemptSession) handleCapacityError(fallbackCand Candidate, retryAfter time.Duration, err error) {
	if errors.Is(err, ErrUpstreamCapacity) {
		s.w.Header().Set("Retry-After", strconv.Itoa(max(int(math.Ceil(retryAfter.Seconds())), 1)))
		s.h.recordFailedUsage(s.caller, fallbackCand, s.in.Proto, protocol.AttemptOutcome{
			Result: protocol.Result{StatusCode: http.StatusTooManyRequests},
		}, FailureDecision{Reason: "upstream_capacity_limit"}, s.failoverCount)
		writeJSONError(s.w, http.StatusTooManyRequests, "upstream_capacity_limit", ErrUpstreamCapacity.Error())
		return
	}
	s.settleObservedOrEstimated(fallbackCand, protocol.Usage{})
	s.h.recordFailedUsage(s.caller, fallbackCand, s.in.Proto, protocol.AttemptOutcome{}, FailureDecision{Reason: "client_canceled"}, s.failoverCount)
}

func (s *attemptSession) markProviderSkipped(providerID string) {
	if s.skippedProviders == nil {
		s.skippedProviders = make(map[string]struct{})
	}
	s.skippedProviders[providerID] = struct{}{}
}

func (s *attemptSession) tryCandidate(cand Candidate, hasNext bool) (bool, FailureDecision, protocol.AttemptOutcome, error) {
	seq := s.h.cooldown.NextSeq()
	spec, err := s.h.buildTargetSpec(cand, s.in, s.route.ThinkingOverride)
	if err != nil {
		return false, s.failSpecBuild(cand, seq, err), protocol.AttemptOutcome{}, err
	}

	if !s.isTokenCount {
		s.h.stats.MarkProbed(cand.ID)
	}
	client, clientErr := s.h.proxyPool.ClientForScope(cand.ProxyURL, cand.ProviderID+"/"+cand.KeyID)
	if clientErr != nil {
		dec := ClassifyTransportError("invalid_proxy_url")
		if !s.isTokenCount {
			s.h.recordCandidateCooldown(cand, seq, dec, s.cfg.Routing)
		}
		return false, dec, protocol.AttemptOutcome{}, clientErr
	}
	hold := protocol.HoldOptions{
		Enabled:                 hasNext,
		BootstrapTimeout:        s.route.BootstrapTimeout,
		DisableBootstrapTimeout: s.route.DisableBootstrapTimeout || (cand.Provider.PassthroughOnly && s.route.BootstrapTimeout == 0),
	}
	outcome, err := protocol.ForwardAttempt(s.r.Context(), s.w, s.r, s.in.Body, spec, client, hold)
	if outcome.Committed {
		s.finishCommitted(cand, seq, outcome.Result, err)
		return true, FailureDecision{}, outcome, nil
	}
	if ctxErr := s.r.Context().Err(); ctxErr != nil {
		s.settleObservedOrEstimated(cand, outcome.Result.Usage)
		s.h.recordFailedUsage(s.caller, cand, s.in.Proto, outcome, FailureDecision{Reason: "client_canceled"}, s.failoverCount)
		return true, FailureDecision{}, outcome, ctxErr
	}
	dec := s.h.classifyOutcome(outcome, err, s.cfg.Routing)
	if !s.isTokenCount {
		s.h.recordCandidateCooldown(cand, seq, dec, s.cfg.Routing)
	}
	return false, dec, outcome, err
}

func (s *attemptSession) failSpecBuild(cand Candidate, seq uint64, err error) FailureDecision {
	if errors.Is(err, protocol.ErrInvalidRequest) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "invalid_request"}
	}
	dec := FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindAuthBilling,
		Reason: "key_resolve_error", IsQuotaOrAuth: true, NoClientRetry: true,
	}
	if !s.isTokenCount {
		s.h.recordCandidateCooldown(cand, seq, dec, s.cfg.Routing)
	}
	return dec
}

func (s *attemptSession) settleObservedOrEstimated(cand Candidate, u protocol.Usage) {
	s.actualTokens = max(usageTokens(u), s.estTokens)
	s.actualUSD = maxFloat(ComputeActualCostUSD(cand.ModelID, cand.Provider, u), s.estUSD)
}

func (s *attemptSession) finishFinalFailure(cand Candidate, outcome protocol.AttemptOutcome, dec FailureDecision, err error) {
	if obsTok := usageTokens(outcome.Result.Usage); obsTok > 0 {
		s.actualTokens, s.actualUSD = obsTok, ComputeActualCostUSD(cand.ModelID, cand.Provider, outcome.Result.Usage)
	}
	s.h.recordFailedUsage(s.caller, cand, s.in.Proto, outcome, dec, s.failoverCount)
	s.h.writeFinalFailure(s.w, cand, outcome, dec, err)
}

func (s *attemptSession) finishCommitted(cand Candidate, seq uint64, res protocol.Result, err error) {
	totalTokens := usageTokens(res.Usage)
	costUSD := ComputeActualCostUSD(cand.ModelID, cand.Provider, res.Usage)
	if err != nil {
		s.finishCommittedError(cand, seq, res, totalTokens, costUSD)
		return
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || res.InlineErrorSeen {
		s.finishCommittedNonOK(cand, seq, res, totalTokens, costUSD)
		return
	}
	if !s.isTokenCount {
		s.h.cooldown.RecordSuccess(cand.ProviderID, cand.KeyID, cand.ModelID, seq)
		s.h.stats.RecordObservation(cand.ID, totalTokens, effectiveLatency(res))
		s.h.affinity.Record(s.route.Scope, s.sessionID, cand.ID, s.route.Affinity, res.Usage, s.hadFailover, s.failoverQuota)
	}
	s.actualTokens, s.actualUSD = totalTokens, costUSD
	s.h.recordSuccessUsage(s.caller, cand, s.in.Proto, res, costUSD, s.failoverCount)
	if s.h.opts.OnResult != nil {
		s.h.opts.OnResult(cand.ProviderID, cand.ModelID, res)
	}
}

func (s *attemptSession) finishCommittedError(cand Candidate, seq uint64, res protocol.Result, totalTokens int64, costUSD float64) {
	// Prevent abort-before-[DONE] budget bypass: settle observed usage or conservative input estimate.
	s.actualTokens = max(totalTokens, s.estTokens)
	s.actualUSD = maxFloat(costUSD, s.estUSD)
	canceled := s.r.Context().Err() != nil
	reason := "stream_error"
	if res.InlineErrorSeen && !s.isTokenCount {
		dec := s.h.classifyInlineStreamFailure(res.InlineErrorBody, "inline_stream_error", s.cfg.Routing)
		s.h.recordCandidateCooldown(cand, seq, dec, s.cfg.Routing)
		reason = dec.Reason
	}
	if canceled {
		reason = "client_canceled"
	}
	s.h.recordFailedUsage(s.caller, cand, s.in.Proto, protocol.AttemptOutcome{Result: res}, FailureDecision{Reason: reason}, s.failoverCount)
	if !canceled {
		panic(http.ErrAbortHandler)
	}
}

func (s *attemptSession) finishCommittedNonOK(cand Candidate, seq uint64, res protocol.Result, totalTokens int64, costUSD float64) {
	s.actualTokens = totalTokens
	s.actualUSD = costUSD
	reason := "upstream_error"
	if res.InlineErrorSeen {
		dec := s.h.classifyInlineStreamFailure(res.InlineErrorBody, "inline_stream_error", s.cfg.Routing)
		reason = dec.Reason
		if !s.isTokenCount {
			s.h.recordCandidateCooldown(cand, seq, dec, s.cfg.Routing)
		}
	}
	s.h.recordFailedUsage(s.caller, cand, s.in.Proto, protocol.AttemptOutcome{Result: res}, FailureDecision{Reason: reason}, s.failoverCount)
}

func (h *Handler) recordCandidateCooldown(cand Candidate, seq uint64, dec FailureDecision, rc config.RoutingConfig) {
	h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, dec, rc, cand.DisableCooling)
	if !cand.DisableCooling && dec.ShouldCooldown() {
		h.events.Publish(TelemetryEvent{
			Type: "cooldown_change", Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID, Reason: dec.Reason,
		})
	}
}

func effectiveLatency(res protocol.Result) time.Duration {
	if res.TTFT > 0 {
		return res.TTFT
	}
	if !res.Streamed && res.Duration > 0 {
		return res.Duration
	}
	return 0
}

func (h *Handler) recordSuccessUsage(caller *CallerIdentity, cand Candidate, proto protocol.Protocol, res protocol.Result, costUSD float64, failovers int) {
	totalTokens := usageTokens(res.Usage)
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
	costUSD := ComputeActualCostUSD(cand.ModelID, cand.Provider, u)
	if h.opts.Store != nil {
		h.opts.Store.RecordUsageAsync(store.UsageRecord{
			Timestamp: h.nowFn().UTC().Unix(), ClientKeyID: caller.ID(),
			Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID, Protocol: string(proto),
			StatusCode: outcome.Result.StatusCode, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens,
			ReasoningTokens: u.ReasoningTokens, CostUSD: costUSD, DurationMs: outcome.Result.Duration.Milliseconds(),
			Streamed: outcome.Result.Streamed, FailoverCount: failovers, ErrorReason: dec.Reason,
		})
	}
	h.events.Publish(TelemetryEvent{
		Type: "request_done", Provider: cand.ProviderID, KeyID: cand.KeyID, Model: cand.ModelID,
		Protocol: string(proto), ClientKeyID: caller.ID(), StatusCode: outcome.Result.StatusCode,
		Tokens: usageTokens(u), CostUSD: costUSD, DurationMs: outcome.Result.Duration.Milliseconds(), Reason: dec.Reason,
	})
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
