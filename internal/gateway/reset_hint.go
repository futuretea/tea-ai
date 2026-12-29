package gateway

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxParsedResetDelay  = 7*24*time.Hour + time.Hour
	maxRawResetSeconds   = int64(maxParsedResetDelay / time.Second)
	maxRawResetMillis    = int64(maxParsedResetDelay / time.Millisecond)
	maxResetBodyScanSize = 64 * 1024
)

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date),
// clamping huge integer values before scaling to prevent int64 duration overflow.
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return clampedSecondsDuration(secs)
	}
	if t, err := http.ParseTime(raw); err == nil {
		return clampPositiveDuration(t.Sub(now))
	}
	return 0
}

// ParseUpstreamRetryDelay inspects standard Retry-After, Retry-After-Ms,
// rejected Anthropic unified rate-limit reset headers, exhausted
// X-Ratelimit-Reset-* headers, and JSON error reset fields.
func ParseUpstreamRetryDelay(status int, h http.Header, body []byte, now time.Time) time.Duration {
	best := ParseRetryAfter(h, now)
	if h != nil {
		best = maxDuration(best, parseRetryAfterMs(h))
		if hasRejectedAnthropicUnifiedHeader(h) {
			best = maxDuration(best, parseAnthropicUnifiedResets(h, now))
		}
		if status == http.StatusTooManyRequests {
			allowFallback := best == 0
			best = maxDuration(best, parseExhaustedBucketReset(h, "X-Ratelimit-Remaining-Requests", "X-Ratelimit-Reset-Requests", allowFallback, now))
			best = maxDuration(best, parseExhaustedBucketReset(h, "X-Ratelimit-Remaining-Tokens", "X-Ratelimit-Reset-Tokens", allowFallback, now))
		}
	}
	if status == 0 || status == http.StatusTooManyRequests || status == 529 {
		best = maxDuration(best, parseBodyResetDelay(body, now))
	}
	return clampPositiveDuration(best)
}

func clampedSecondsDuration(secs int64) time.Duration {
	if secs <= 0 {
		return 0
	}
	if secs >= maxRawResetSeconds {
		return maxParsedResetDelay
	}
	return time.Duration(secs) * time.Second
}

func clampPositiveDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d > maxParsedResetDelay {
		return maxParsedResetDelay
	}
	return d
}

func parseRetryAfterMs(h http.Header) time.Duration {
	raw := strings.TrimSpace(h.Get("Retry-After-Ms"))
	if raw == "" {
		return 0
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 {
		return 0
	}
	if ms >= maxRawResetMillis {
		return maxParsedResetDelay
	}
	return time.Duration(ms) * time.Millisecond
}

func hasRejectedAnthropicUnifiedHeader(h http.Header) bool {
	for _, key := range []string{
		"Anthropic-Ratelimit-Unified-Status",
		"Anthropic-Ratelimit-Unified-5h-Status",
		"Anthropic-Ratelimit-Unified-7d-Status",
	} {
		if strings.EqualFold(strings.TrimSpace(h.Get(key)), "rejected") {
			return true
		}
	}
	return false
}

func parseAnthropicUnifiedResets(h http.Header, now time.Time) time.Duration {
	if d := parseEpochSecondsDuration(h.Get("Anthropic-Ratelimit-Unified-Reset"), now); d > 0 {
		return d
	}
	var best time.Duration
	s5 := strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-5h-Status"))
	s7 := strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-7d-Status"))
	if strings.EqualFold(s5, "rejected") {
		best = maxDuration(best, parseEpochSecondsDuration(h.Get("Anthropic-Ratelimit-Unified-5h-Reset"), now))
	}
	if strings.EqualFold(s7, "rejected") {
		best = maxDuration(best, parseEpochSecondsDuration(h.Get("Anthropic-Ratelimit-Unified-7d-Reset"), now))
	}
	if best > 0 || s5 != "" || s7 != "" {
		return best
	}
	if d := parseEpochSecondsDuration(h.Get("Anthropic-Ratelimit-Unified-5h-Reset"), now); d > 0 {
		return d
	}
	return parseEpochSecondsDuration(h.Get("Anthropic-Ratelimit-Unified-7d-Reset"), now)
}

func parseExhaustedBucketReset(h http.Header, remainingKey, resetKey string, allowUnboundedFallback bool, now time.Time) time.Duration {
	remRaw := strings.TrimSpace(h.Get(remainingKey))
	if remRaw != "" {
		rem, err := strconv.ParseInt(remRaw, 10, 64)
		if err == nil && rem > 0 {
			return 0
		}
	} else if !allowUnboundedFallback {
		return 0
	}
	return parseHeaderDurationReset(h, resetKey, now)
}

func parseHeaderDurationReset(h http.Header, name string, now time.Time) time.Duration {
	raw := strings.TrimSpace(h.Get(name))
	if raw == "" {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return clampPositiveDuration(d)
	}
	return parseEpochSecondsDuration(raw, now)
}

func parseEpochSecondsDuration(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	epoch, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || epoch <= 0 {
		return 0
	}
	if epoch < 1_000_000_000 {
		return clampedSecondsDuration(epoch)
	}
	return clampPositiveDuration(time.Unix(epoch, 0).Sub(now))
}

func parseBodyResetDelay(body []byte, now time.Time) time.Duration {
	if len(body) == 0 || len(body) > maxResetBodyScanSize {
		return 0
	}
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || root == nil {
		return 0
	}
	return scanJSONResetDelay(root, now, 0)
}

func scanJSONResetDelay(node any, now time.Time, depth int) time.Duration {
	if depth > 5 {
		return 0
	}
	switch v := node.(type) {
	case map[string]any:
		return scanObjectResetDelay(v, now, depth)
	case []any:
		var best time.Duration
		for _, item := range v {
			best = maxDuration(best, scanJSONResetDelay(item, now, depth+1))
		}
		return best
	default:
		return 0
	}
}

func scanObjectResetDelay(m map[string]any, now time.Time, depth int) time.Duration {
	var best time.Duration
	best = maxDuration(best, parsePositiveSecondsAny(m["resets_in_seconds"]))
	best = maxDuration(best, parseResetTimestampAny(m["resets_at"], now))
	if rd, ok := m["retryDelay"].(string); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(rd)); err == nil && d > 0 {
			best = maxDuration(best, d)
		}
	}
	for _, child := range m {
		switch child.(type) {
		case map[string]any, []any:
			best = maxDuration(best, scanJSONResetDelay(child, now, depth+1))
		}
	}
	return best
}

func parsePositiveSecondsAny(raw any) time.Duration {
	f, ok := raw.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f >= float64(maxRawResetSeconds) {
		return maxParsedResetDelay
	}
	return time.Duration(f * float64(time.Second))
}

func parseResetTimestampAny(raw any, now time.Time) time.Duration {
	switch v := raw.(type) {
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 1_000_000_000 && v < 1e12 {
			return clampPositiveDuration(time.Unix(int64(v), 0).Sub(now))
		}
	case string:
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(v)); err == nil {
			return clampPositiveDuration(t.Sub(now))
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

func maxDuration(a, b time.Duration) time.Duration {
	if b > a {
		return b
	}
	return a
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// cryptoPositiveJitter adds +0..20% cryptographically random jitter to prevent
// synchronized thundering-herd retries on recovering rate-limited/overloaded keys.
func cryptoPositiveJitter(base time.Duration) time.Duration {
	span := base / 5
	if span <= 0 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0
	}
	return time.Duration(binary.LittleEndian.Uint64(buf[:]) % uint64(span+1))
}

func isAccountDisabledBody(status int, lowerBody string) bool {
	if status != 0 && status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusBadRequest {
		return false
	}
	return containsAny(lowerBody,
		"tos_violation",
		"violation of terms of service",
		"account_suspended",
		"user_suspended",
		"service_suspended",
		"consumer_suspended",
		"account_disabled",
		"account_deactivated",
		"account_on_hold",
		"account_banned",
		"account_locked",
		"access_terminated",
		"claude.ai/restricted",
		"organization has been disabled",
		"organization_disabled",
		"temporarily_suspended",
		"account has been banned",
		"blocked:suspended",
		"security_policy_violated",
		"quota_policy_violated",
		"ineligible_account",
		"subscription_sharing_user_not_eligible",
		"token_revoked",
		"refresh_token_reused",
		"resource not accessible by integration",
		"invalid_grant",
	)
}

func isUpstreamTOSPoolPause(lowerBody string) bool {
	return containsAny(lowerBody, "tos_violation", "tos pause", "tos-pause")
}

func isRiskControlRefusal(status int, rawBody, lowerBody string) bool {
	if status != 0 && status != http.StatusForbidden && status != http.StatusMethodNotAllowed {
		return false
	}
	if containsAny(lowerBody,
		"unusual activity",
		"unusual user activity",
		"blocked due to unusual",
		"account flagged",
		"suspicious activity",
		"automated abuse",
		"abuse detected",
	) {
		return true
	}
	code := extractJSONErrorCode(rawBody)
	return (status == http.StatusMethodNotAllowed && code == "3012") ||
		(status == http.StatusForbidden && code == "11140")
}

func isVendorRateLimitCode(rawBody string) bool {
	switch extractJSONErrorCode(rawBody) {
	case "1302", "1303", "1305":
		return true
	default:
		return false
	}
}

func isVendorBillingCode(rawBody string) bool {
	return extractJSONErrorCode(rawBody) == "1113"
}

func extractJSONErrorCode(rawBody string) string {
	if len(rawBody) == 0 || len(rawBody) > maxResetBodyScanSize {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal([]byte(rawBody), &obj) != nil {
		return ""
	}
	if code := formatCodeScalar(obj["code"]); code != "" {
		return code
	}
	if inner, ok := obj["error"].(map[string]any); ok {
		return formatCodeScalar(inner["code"])
	}
	return ""
}

func formatCodeScalar(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return strconv.FormatInt(int64(x), 10)
		}
	}
	return ""
}

func isCloudflareWAF(status int, headers http.Header, lowerBody string) bool {
	if headers != nil && strings.EqualFold(strings.TrimSpace(headers.Get("Cf-Mitigated")), "challenge") {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	return containsAny(lowerBody, "challenge-platform", "cf-mitigated") ||
		(strings.Contains(lowerBody, "just a moment") && strings.Contains(lowerBody, "cloudflare"))
}
