package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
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
	sessionID, withinTurn := ExtractSessionSignal(r, body, proto)
	affTarget, _ := h.affinity.Lookup(route.Scope, sessionID, route.Affinity, withinTurn)
	ordered := h.router.Order(route.Scope, route.Strategy, route.Candidates, h.cooldown, h.stats, affTarget)
	if len(ordered) == 0 {
		writeJSONError(w, http.StatusServiceUnavailable, "routing_error", "no available upstream candidates")
		return
	}

	var hadFailover, failoverQuota bool
	for idx, cand := range ordered {
		hasNext := idx < len(ordered)-1
		done, decision, outcome, err := h.tryCandidate(w, r, cfg, proto, body, suffix, rawQuery, rewriteBody, route, cand, hasNext, sessionID, hadFailover, failoverQuota)
		if done {
			return
		}
		hadFailover = true
		failoverQuota = failoverQuota || decision.IsQuotaOrAuth
		if !decision.ShouldContinue() || !hasNext {
			h.writeFinalFailure(w, outcome, decision, err)
			return
		}
	}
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
	hold := protocol.HoldOptions{Enabled: hasNext, BootstrapTimeout: route.BootstrapTimeout}
	outcome, err := protocol.ForwardAttempt(r.Context(), w, r, body, spec, client, hold)
	if outcome.Committed {
		h.finishCommittedAttempt(r, cfg, cand, seq, route, sessionID, hadFailover, failoverQuota, outcome.Result, err)
		return true, FailureDecision{}, outcome, nil
	}
	if ctxErr := r.Context().Err(); ctxErr != nil {
		return true, FailureDecision{}, outcome, ctxErr
	}
	dec := h.classifyOutcome(outcome, err, cfg.Routing)
	h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, dec, cfg.Routing, cand.DisableCooling)
	return false, dec, outcome, err
}

func (h *Handler) finishCommittedAttempt(
	r *http.Request,
	cfg *config.Config,
	cand Candidate,
	seq uint64,
	route resolvedRoute,
	sessionID string,
	hadFailover bool,
	failoverQuota bool,
	res protocol.Result,
	err error,
) {
	if err != nil {
		if r.Context().Err() == nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || res.InlineErrorSeen {
		if res.InlineErrorSeen {
			h.cooldown.RecordFailure(cand.ProviderID, cand.KeyID, cand.ModelID, seq, ClassifyTransportError("inline_stream_error"), cfg.Routing, cand.DisableCooling)
		}
		return
	}
	h.cooldown.RecordSuccess(cand.ProviderID, cand.KeyID, cand.ModelID, seq)
	totalTokens := res.Usage.InputTokens + res.Usage.OutputTokens + res.Usage.CacheReadTokens + res.Usage.CacheWriteTokens
	h.stats.RecordObservation(cand.ID, totalTokens, res.TTFT)
	h.affinity.Record(route.Scope, sessionID, cand.ID, route.Affinity, res.Usage, hadFailover, failoverQuota)
	if h.opts.OnResult != nil {
		h.opts.OnResult(cand.ProviderID, cand.ModelID, res)
	}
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

func (h *Handler) writeFinalFailure(w http.ResponseWriter, outcome protocol.AttemptOutcome, dec FailureDecision, err error) {
	if outcome.HeldResponse != nil {
		hr := *outcome.HeldResponse
		if hr.Headers != nil {
			hr.Headers = hr.Headers.Clone()
		} else {
			hr.Headers = http.Header{}
		}
		CapRetryAfterHeader(hr.Headers, h.nowFn(), maxClientRetryAfterSeconds, dec.NoClientRetry)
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
