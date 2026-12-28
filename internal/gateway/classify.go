package gateway

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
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
	KindTransient   CooldownKind = "transient"
	KindRateLimit   CooldownKind = "rate_limit"
	KindAuthBilling CooldownKind = "auth_billing"
)

// FailureDecision describes how the gateway should react to an upstream failure.
type FailureDecision struct {
	Action        ErrorAction
	Scope         CooldownScope
	Kind          CooldownKind
	RetryAfter    time.Duration
	Reason        string
	IsQuotaOrAuth bool
	NoClientRetry bool
}

func (d FailureDecision) ShouldContinue() bool {
	return d.Action == ActionContinue || d.Action == ActionContinueAndCooldown
}

func (d FailureDecision) ShouldCooldown() bool {
	return (d.Action == ActionContinueAndCooldown || d.Action == ActionStopAndCooldown) && d.Scope != ScopeNone
}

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
// built-in LLM error semantics (context overflow, refusals, auth/billing,
// rate-limit, overload/404, and transient 5xx).
func ClassifyHTTPFailure(
	status int,
	headers http.Header,
	body []byte,
	rules []config.ErrorActionRule,
	now time.Time,
) FailureDecision {
	lowerBody := strings.ToLower(string(body))
	retryAfter := ParseRetryAfter(headers, now)

	if dec, matched := matchCustomRules(status, string(body), lowerBody, retryAfter, rules); matched {
		return dec
	}
	if dec, ok := classifySpecialClientErrors(status, lowerBody); ok {
		return dec
	}
	if dec, ok := classifyAuthOrBilling(status, lowerBody); ok {
		return dec
	}
	return classifyRetryableStatus(status, lowerBody, retryAfter)
}

func classifySpecialClientErrors(status int, lowerBody string) (FailureDecision, bool) {
	if isContextOverflow(lowerBody) {
		return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "context_overflow"}, true
	}
	if status == http.StatusUnavailableForLegalReasons || isRefusalBody(lowerBody) {
		return FailureDecision{Action: ActionContinue, Scope: ScopeNone, Reason: "content_refusal"}, true
	}
	return FailureDecision{}, false
}

func classifyRetryableStatus(status int, lowerBody string, retryAfter time.Duration) FailureDecision {
	if status == http.StatusTooManyRequests || isRateLimitBody(lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindRateLimit,
			RetryAfter: retryAfter, Reason: "rate_limited", IsQuotaOrAuth: true,
		}
	}
	if status == http.StatusNotFound || status == 529 || isModelOverloadBody(lowerBody) {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindTransient,
			RetryAfter: retryAfter, Reason: "model_unavailable",
		}
	}
	if status == http.StatusRequestTimeout || status >= 500 || status == 0 {
		return FailureDecision{
			Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindTransient,
			RetryAfter: retryAfter, Reason: "upstream_transient",
		}
	}
	return FailureDecision{Action: ActionStop, Scope: ScopeNone, Reason: "client_error"}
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

func customRuleMatches(rule config.ErrorActionRule, status int, rawBody, lowerBody string) bool {
	if rule.Status != 0 && rule.Status != status {
		return false
	}
	if sub := strings.TrimSpace(rule.BodyContains); sub != "" && !strings.Contains(lowerBody, strings.ToLower(sub)) {
		return false
	}
	if rx := strings.TrimSpace(rule.BodyRegex); rx != "" {
		re, err := regexp.Compile(rx)
		if err != nil || !re.MatchString(rawBody) {
			return false
		}
	}
	return true
}

func classifyAuthOrBilling(status int, lowerBody string) (FailureDecision, bool) {
	isBilling := containsAny(lowerBody,
		"insufficient_quota", "credit balance", "quota exceeded",
		"billing", "payment required", "account_deactivated",
	)
	isAuth := status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden ||
		containsAny(lowerBody, "invalid_api_key", "authentication_error", "api key not valid")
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
		Reason:        reason,
		IsQuotaOrAuth: true,
		NoClientRetry: true,
	}, true
}

func isContextOverflow(lower string) bool {
	return containsAny(lower,
		"context_length_exceeded",
		"maximum context length",
		"prompt is too long",
		"input is too long",
		"exceeds the maximum number of tokens",
		"request too large",
		"context window",
	)
}

func isRefusalBody(lower string) bool {
	return containsAny(lower, "content_policy_violation", "safety_filter", "blocked by safety")
}

func isRateLimitBody(lower string) bool {
	return containsAny(lower, "rate_limit_exceeded", "resource_exhausted", "too many requests", "rate limit")
}

func isModelOverloadBody(lower string) bool {
	return containsAny(lower, "overloaded_error", "overloaded", "model_not_found", "capacity_exceeded")
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date).
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// CapRetryAfterHeader caps long upstream Retry-After headers to maxSeconds so
// clients are never stalled for hours, and emits X-Should-Retry: false for
// billing/auth exhaustion or long-window backoff (> maxSeconds).
func CapRetryAfterHeader(h http.Header, now time.Time, maxSeconds int, noClientRetry bool) {
	if h == nil {
		return
	}
	longWindow := false
	if d := ParseRetryAfter(h, now); d > time.Duration(maxSeconds)*time.Second {
		h.Set("Retry-After", strconv.Itoa(maxSeconds))
		longWindow = true
	}
	if noClientRetry || longWindow {
		h.Set("X-Should-Retry", "false")
	}
}
