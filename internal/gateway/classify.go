package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

type ErrorAction string

const (
	ActionStop                ErrorAction = "stop"
	ActionStopAndCooldown     ErrorAction = "stop_and_cooldown"
	ActionContinue            ErrorAction = "continue"
	ActionContinueAndCooldown ErrorAction = "continue_and_cooldown"
)

type CooldownScope string

const (
	ScopeNone  CooldownScope = ""
	ScopeModel CooldownScope = "model"
	ScopeKey   CooldownScope = "key"
)

type CooldownKind string

const (
	KindTransient     CooldownKind = "transient"
	KindOverload      CooldownKind = "overload"
	KindModelNotFound CooldownKind = "model_not_found"
	KindRateLimit     CooldownKind = "rate_limit"
	KindAuthBilling   CooldownKind = "auth_billing"
	KindDisabled      CooldownKind = "account_disabled"
)

const farRateLimitThreshold = 5 * time.Minute

// FailureDecision describes how the gateway should react to an upstream failure.
type FailureDecision struct {
	Action           ErrorAction
	Scope            CooldownScope
	Kind             CooldownKind
	RetryAfter       time.Duration
	Reason           string
	IsQuotaOrAuth    bool
	NoClientRetry    bool
	SkipSameProvider bool
}

func (d FailureDecision) ShouldContinue() bool { return d.Action == ActionContinue || d.Action == ActionContinueAndCooldown }
func (d FailureDecision) ShouldCooldown() bool { return (d.Action == ActionContinueAndCooldown || d.Action == ActionStopAndCooldown) && d.Scope != ScopeNone }

// ClassifyTransportError converts a pre-response network/timeout/empty-stream error
// into a retryable model-scoped transient failure decision.
func ClassifyTransportError(reason string) FailureDecision {
	return FailureDecision{
		Action: ActionContinueAndCooldown,
		Scope:  ScopeModel,
		Kind:   KindTransient,
		Reason: reason,
	}
}

// ClassifyHTTPFailure evaluates custom request_scoped_errors first, followed by
// built-in LLM error semantics (context overflow, account suspension/TOS, risk
// control, AUP refusals, Cloudflare WAF, auth/billing, rate-limit, overload/404,
// and transient 5xx).
func ClassifyHTTPFailure(
	status int,
	headers http.Header,
	body []byte,
	rules []config.ErrorActionRule,
	now time.Time,
) FailureDecision {
	lowerBody := strings.ToLower(string(body))
	retryAfter := ParseUpstreamRetryDelay(status, headers, body, now)

	dec := classifyHTTPFailureCore(status, headers, string(body), lowerBody, retryAfter, rules)
	if headers != nil && strings.EqualFold(strings.TrimSpace(headers.Get("X-Should-Retry")), "false") {
		dec.NoClientRetry = true
		dec.SkipSameProvider = true
	}
	return dec
}

func classifyHTTPFailureCore(
	status int,
	headers http.Header,
	rawBody, lowerBody string,
	retryAfter time.Duration,
	rules []config.ErrorActionRule,
) FailureDecision {
	if dec, matched := matchCustomRules(status, rawBody, lowerBody, retryAfter, rules); matched {
		return dec
	}
	if dec, ok := classifyEarlyTerminalErrors(status, lowerBody); ok {
		return dec
	}
	if dec, ok := classifyAccountOrRiskErrors(status, headers, rawBody, lowerBody, retryAfter); ok {
		return dec
	}
	if dec, ok := classifyAuthOrBilling(status, rawBody, lowerBody, retryAfter); ok {
		return dec
	}
	if status == http.StatusUnavailableForLegalReasons || isRefusalBody(lowerBody) {
		return FailureDecision{
			Action: ActionContinue, Scope: ScopeNone, Reason: "content_refusal",
			SkipSameProvider: true,
		}
	}
	return classifyRetryableStatus(status, rawBody, lowerBody, retryAfter)
}

func classifyEarlyTerminalErrors(status int, lowerBody string) (FailureDecision, bool) {
	if isContextOverflow(lowerBody) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "context_overflow"}, true
	}
	if status == http.StatusServiceUnavailable && isUpstreamTOSPoolPause(lowerBody) {
		return FailureDecision{
			Action: ActionContinue, Scope: ScopeNone, Reason: "upstream_tos_pause",
			IsQuotaOrAuth: true, NoClientRetry: true, SkipSameProvider: true,
		}, true
	}
	return FailureDecision{}, false
}

func classifyAccountOrRiskErrors(status int, headers http.Header, rawBody, lowerBody string, retryAfter time.Duration) (FailureDecision, bool) {
	if isAccountDisabledBody(status, lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindDisabled,
			RetryAfter: retryAfter, Reason: "account_disabled",
			IsQuotaOrAuth: true, NoClientRetry: true,
		}, true
	}
	if isRiskControlRefusal(status, rawBody, lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindAuthBilling,
			RetryAfter: retryAfter, Reason: "risk_control_refusal",
			IsQuotaOrAuth: true, NoClientRetry: true, SkipSameProvider: true,
		}, true
	}
	if isCloudflareWAF(status, headers, lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindRateLimit,
			RetryAfter: maxDuration(retryAfter, 30*time.Second), Reason: "cloudflare_waf",
			IsQuotaOrAuth: true, NoClientRetry: true, SkipSameProvider: true,
		}, true
	}
	return FailureDecision{}, false
}

func isRateLimitFailure(status int, rawBody, lowerBody string) bool {
	return status == http.StatusTooManyRequests || isRateLimitBody(lowerBody) || isVendorRateLimitCode(rawBody)
}

func isModelNotFound(status int, lowerBody string) bool {
	return status == http.StatusNotFound || strings.Contains(lowerBody, "model_not_found")
}

func isRedirectStatus(status int) bool { return status >= 300 && status < 400 }

func classifyRetryableStatus(status int, rawBody, lowerBody string, retryAfter time.Duration) FailureDecision {
	if isRateLimitFailure(status, rawBody, lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindRateLimit,
			RetryAfter: retryAfter, Reason: "rate_limited",
			IsQuotaOrAuth: true, NoClientRetry: retryAfter >= farRateLimitThreshold,
		}
	}
	if status == 529 || isModelOverloadBody(lowerBody) {
		return FailureDecision{Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindOverload, RetryAfter: retryAfter, Reason: "model_overloaded"}
	}
	if isModelNotFound(status, lowerBody) {
		return FailureDecision{Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindModelNotFound, RetryAfter: retryAfter, Reason: "model_not_found"}
	}
	if isRedirectStatus(status) {
		return FailureDecision{Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindTransient, RetryAfter: retryAfter, Reason: "upstream_redirect"}
	}
	if status == 0 && isInlineClientError(rawBody, lowerBody) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "client_error"}
	}
	if isTransientUpstreamStatus(status) {
		return FailureDecision{Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindTransient, RetryAfter: retryAfter, Reason: "upstream_transient"}
	}
	return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "client_error"}
}

func isTransientUpstreamStatus(status int) bool {
	return status == http.StatusRequestTimeout || status >= 500 || status == 0
}

func matchCustomRules(status int, rawBody, lowerBody string, retryAfter time.Duration, rules []config.ErrorActionRule) (FailureDecision, bool) {
	for _, rule := range rules {
		if !customRuleMatches(rule, status, rawBody, lowerBody) {
			continue
		}
		act := ErrorAction(strings.ToLower(strings.TrimSpace(rule.Action)))
		scope := ScopeNone
		if act == ActionContinueAndCooldown || act == ActionStopAndCooldown {
			scope = ScopeModel
		}
		return FailureDecision{
			Action: act, Scope: scope, Kind: KindTransient,
			RetryAfter: retryAfter, Reason: "custom_rule",
		}, true
	}
	return FailureDecision{}, false
}

var customRuleRegexCache sync.Map // map[string]*regexp.Regexp

func compileCachedRegex(pattern string) (*regexp.Regexp, error) {
	if cached, ok := customRuleRegexCache.Load(pattern); ok {
		return cached.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	actual, _ := customRuleRegexCache.LoadOrStore(pattern, re)
	return actual.(*regexp.Regexp), nil
}

func customRuleMatches(rule config.ErrorActionRule, status int, rawBody, lowerBody string) bool {
	if rule.Status != 0 && rule.Status != status {
		return false
	}
	if sub := strings.TrimSpace(rule.BodyContains); sub != "" && !strings.Contains(lowerBody, strings.ToLower(sub)) {
		return false
	}
	if rx := strings.TrimSpace(rule.BodyRegex); rx != "" {
		re, err := compileCachedRegex(rx)
		if err != nil || !re.MatchString(rawBody) {
			return false
		}
	}
	return true
}

func classifyAuthOrBilling(status int, rawBody, lowerBody string, retryAfter time.Duration) (FailureDecision, bool) {
	isBilling := isBillingExhausted(status, rawBody, lowerBody)
	isAuth := isAuthStatusOrBody(status, lowerBody)
	if !isBilling && !isAuth {
		return FailureDecision{}, false
	}
	reason := "auth_error"
	if isBilling || status == http.StatusPaymentRequired {
		reason = "billing_exhausted"
	}
	return FailureDecision{
		Action:        ActionContinueAndCooldown,
		Scope:         ScopeKey,
		Kind:          KindAuthBilling,
		RetryAfter:    retryAfter,
		Reason:        reason,
		IsQuotaOrAuth: true,
		NoClientRetry: true,
	}, true
}

func isBillingExhausted(status int, rawBody, lowerBody string) bool {
	if isVendorBillingCode(rawBody) || containsAny(lowerBody,
		"insufficient_quota", "billing_hard_limit_reached", "exceeded_current_quota_error",
		"credit balance", "balance is insufficient", "payment required",
	) {
		return true
	}
	// Real Gemini 429 RESOURCE_EXHAUSTED bodies include "please check your plan and billing details".
	// Rate-limit 429 / per-minute quota errors must stay model-scoped rate_limit instead of key-wide billing.
	isRateQuota := ((status == http.StatusTooManyRequests || status == 0) && (isRateLimitBody(lowerBody) || isVendorRateLimitCode(rawBody))) ||
		containsAny(lowerBody, "per minute", "requests per minute", "tokens per minute", "rate_limit_exceeded")
	if isRateQuota {
		return false
	}
	return containsAny(lowerBody, "quota exceeded", "billing")
}

func isAuthStatusOrBody(status int, lowerBody string) bool {
	if status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden {
		return true
	}
	return containsAny(lowerBody, "invalid_api_key", "authentication_error", "api key not valid")
}

func isContextOverflow(lower string) bool {
	return containsAny(lower,
		"context_length_exceeded", "maximum context length", "prompt is too long", "input is too long",
		"exceeds the maximum number of tokens", "request too large", "context window",
	)
}

func isRefusalBody(lower string) bool {
	return containsAny(lower,
		"content_policy_violation", "safety_filter", "blocked by safety",
		"usage policy", "usage_policy", "acceptable use policy", "violates our usage",
	)
}

func isRateLimitBody(lower string) bool {
	return containsAny(lower,
		"rate_limit_exceeded", "rate_limit_error", "resource_exhausted",
		"too many requests", "too_many_concurrent_requests", "reached_max_concurrency",
		"concurrency limit", "rpm limit", "tpm limit", "requests_per_minute", "tokens_per_minute",
		"rate limit", "usage_limit_reached",
	)
}

func isModelOverloadBody(lower string) bool {
	return containsAny(lower, "overloaded_error", "engine_overloaded_error", "server_is_overloaded", "overloaded", "capacity_exceeded", "model_at_capacity")
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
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
		errBody := outcome.HeldResponse.ErrorBody
		if len(errBody) == 0 {
			errBody = outcome.HeldResponse.Body
		}
		if outcome.InlineError && status == http.StatusOK {
			status = 0
			errBody = extractInlineErrorPayload(errBody)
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

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, protocol.ErrBootstrapTimeout) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (h *Handler) classifyWSSpecError(cand Candidate, seq uint64, rc config.RoutingConfig, err error) FailureDecision {
	if errors.Is(err, protocol.ErrInvalidRequest) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "invalid_request"}
	}
	dec := FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindAuthBilling,
		Reason: "key_resolve_error", IsQuotaOrAuth: true, NoClientRetry: true,
	}
	h.recordCandidateCooldown(cand, seq, dec, rc)
	return dec
}

func (h *Handler) classifyWSDialError(hs *protocol.WSHandshakeResponse, rc config.RoutingConfig, err error) FailureDecision {
	if hs != nil {
		return ClassifyHTTPFailure(hs.StatusCode, hs.Header, hs.Body, rc.RequestScopedErrors, h.nowFn())
	}
	if isTimeoutError(err) {
		return ClassifyTransportError("upstream_timeout")
	}
	return ClassifyTransportError("transport_error")
}
