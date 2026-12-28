package redact

import (
	"regexp"
	"sort"
	"strings"
	"sync"
)

const placeholder = "[REDACTED]"

var (
	pemRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

	headerAuthRe = regexp.MustCompile(`(?i)\b(authorization\s*:\s*bearer\s+|bearer\s+)([^\s"',;]+)`)
	headerKeyRe   = regexp.MustCompile(`(?i)\b(x-api-key|x-goog-api-key|api-key)(\s*[:=]\s*)([^\s"',;]+)`)
	queryKeyRe    = regexp.MustCompile(`(?i)([?&]key=)([^&\s"'#]+)`)
	urlUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)([^:@/\s]+:[^@/\s]+)@`)

	jsonSecretRe = regexp.MustCompile(`(?i)("(?:api[_-]?key|token|secret|password|passphrase|access[_-]?token|refresh[_-]?token)"\s*:\s*")([^"]+)(")`)
	vendorKeyRe   = regexp.MustCompile(`\b(?:sk-(?:ant-[A-Za-z0-9_-]{8,}|proj-[A-Za-z0-9_-]{8,}|[A-Za-z0-9_-]{16,})|tea_sk_[A-Za-z0-9_-]{16,}|AIza[0-9A-Za-z_-]{12,}|gsk_[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})\b`)
)

// SecretString wraps sensitive text so fmt verbs never print raw values.
type SecretString string

func (s SecretString) String() string   { return placeholder }
func (s SecretString) GoString() string { return placeholder }
func (s SecretString) Value() string    { return string(s) }

// Text masks known secret patterns plus any explicit extraSecrets literals (>= 6 bytes).
func Text(s string, extraSecrets ...string) string {
	if s == "" {
		return ""
	}
	out := redactLiterals(s, extraSecrets)
	out = pemRe.ReplaceAllString(out, placeholder)
	out = headerAuthRe.ReplaceAllString(out, "${1}"+placeholder)
	out = headerKeyRe.ReplaceAllString(out, "${1}${2}"+placeholder)
	out = queryKeyRe.ReplaceAllString(out, "${1}"+placeholder)
	out = urlUserinfoRe.ReplaceAllString(out, "${1}"+placeholder+"@")
	out = jsonSecretRe.ReplaceAllString(out, "${1}"+placeholder+"${3}")
	out = vendorKeyRe.ReplaceAllString(out, placeholder)
	return out
}

func redactLiterals(s string, literals []string) string {
	if len(literals) == 0 {
		return s
	}
	candidates := make([]string, 0, len(literals))
	for _, raw := range literals {
		if len(raw) < 6 {
			continue
		}
		candidates = append(candidates, raw)
	}
	if len(candidates) == 0 {
		return s
	}
	sort.Slice(candidates, func(i, j int) bool {
		return len(candidates[i]) > len(candidates[j])
	})
	out := s
	for _, lit := range candidates {
		out = strings.ReplaceAll(out, lit, placeholder)
	}
	return out
}

// Registry maintains a concurrency-safe set of runtime secrets for redaction.
type Registry struct {
	mu      sync.RWMutex
	secrets map[string]struct{}
	sorted  []string
}

func NewRegistry() *Registry {
	return &Registry{
		secrets: make(map[string]struct{}),
	}
}

// Add registers secret (ignored when shorter than 6 bytes).
func (r *Registry) Add(secret string) {
	if r == nil || len(secret) < 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.secrets[secret]; exists {
		return
	}
	r.secrets[secret] = struct{}{}
	r.sorted = append(r.sorted, secret)
	sort.Slice(r.sorted, func(i, j int) bool {
		return len(r.sorted[i]) > len(r.sorted[j])
	})
}

// Text redacts both built-in patterns and all secrets registered in r.
func (r *Registry) Text(s string) string {
	if r == nil {
		return Text(s)
	}
	r.mu.RLock()
	snapshot := make([]string, len(r.sorted))
	copy(snapshot, r.sorted)
	r.mu.RUnlock()
	return Text(s, snapshot...)
}
