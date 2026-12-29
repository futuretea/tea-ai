package gateway

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

const (
	defaultAffinityTTL     = 10 * time.Minute
	defaultAffinityFlush   = 60 * time.Second
	affinityHotCacheTokens = 1024
	affinityMaxEntries     = 8192
	affinityPruneTarget    = 4096
)

// AffinityEntry holds one session-to-candidate prompt-cache binding.
type AffinityEntry struct {
	Scope     string    `json:"scope"`
	SessionID string    `json:"session_id"`
	TargetID  string    `json:"target_id"`
	HotUntil  time.Time `json:"hot_until"`
	LastSeen  time.Time `json:"last_seen"`
	HotTokens int64     `json:"hot_tokens,omitempty"`
}

// AffinityStore manages cross-protocol prompt-cache session affinity in memory
// with 8192->4096 LRU pruning and 60s debounced atomic 0600 disk persistence.
type AffinityStore struct {
	mu        sync.Mutex
	path      string
	nowFn     func() time.Time
	entries   map[string]*AffinityEntry
	dirty     bool
	persister *debouncedJSONFile
}

func NewAffinityStore(path string, nowFn func() time.Time, flushInterval time.Duration) *AffinityStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	if flushInterval <= 0 {
		flushInterval = defaultAffinityFlush
	}
	s := &AffinityStore{
		path:    path,
		nowFn:   nowFn,
		entries: make(map[string]*AffinityEntry),
	}
	s.loadFromDisk()
	s.persister = newDebouncedJSONFile(path, flushInterval, s.marshalDirty, s.restoreDirty)
	return s
}

func (s *AffinityStore) loadFromDisk() {
	raw, ok := readPrivateJSONFile(s.path)
	if !ok {
		return
	}
	var list []AffinityEntry
	if err := json.Unmarshal(raw, &list); err != nil {
		// Corrupt affinity.json degrades cleanly to an empty store.
		return
	}
	now := s.nowFn()
	for i := range list {
		e := list[i]
		if e.Scope == "" || e.SessionID == "" || e.TargetID == "" || now.After(e.HotUntil) {
			continue
		}
		cp := e
		s.entries[affinityKey(e.Scope, e.SessionID)] = &cp
	}
}

// Close stops the background debounce goroutine and flushes pending changes.
func (s *AffinityStore) Close() error {
	if s == nil {
		return nil
	}
	return s.persister.Close()
}

// Flush atomically persists dirty affinity entries to disk with mode 0600.
func (s *AffinityStore) Flush() error { return s.persister.Flush() }

func (s *AffinityStore) marshalDirty() ([]byte, bool, error) {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil, false, nil
	}
	now := s.nowFn()
	list := make([]AffinityEntry, 0, len(s.entries))
	for k, e := range s.entries {
		if now.After(e.HotUntil) {
			delete(s.entries, k)
			continue
		}
		list = append(list, *e)
	}
	s.dirty = false
	s.mu.Unlock()

	sort.Slice(list, func(i, j int) bool {
		if list[i].Scope != list[j].Scope {
			return list[i].Scope < list[j].Scope
		}
		return list[i].SessionID < list[j].SessionID
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	return raw, true, err
}

func (s *AffinityStore) restoreDirty() {
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
}

// Lookup resolves a bound target ID for (scope, sessionID) respecting mode.
func (s *AffinityStore) Lookup(scope, sessionID string, cfg config.AffinityConfig, withinTurn bool) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	mode := normalizeAffinityMode(cfg.Mode)
	if mode == "off" || (mode == "turn" && !withinTurn) {
		return "", false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	k := affinityKey(scope, sessionID)
	e := s.entries[k]
	if e == nil {
		return "", false
	}
	now := s.nowFn()
	if now.After(e.HotUntil) {
		delete(s.entries, k)
		return "", false
	}
	if !isAutoAffinityHit(mode, sessionID, withinTurn, e.HotTokens) {
		return "", false
	}
	e.LastSeen = now
	return e.TargetID, true
}

func isAutoAffinityHit(mode, sessionID string, withinTurn bool, hotTokens int64) bool {
	if mode != "auto" || withinTurn || isExplicitSessionID(sessionID) {
		return true
	}
	return hotTokens >= affinityHotCacheTokens
}

// Record updates affinity state after a successful upstream call, honoring
// rebind_on (quota|any|never) and hot-cache thresholds.
func (s *AffinityStore) Record(
	scope, sessionID, targetID string,
	cfg config.AffinityConfig,
	usage protocol.Usage,
	failoverOccurred bool,
	failoverQuotaOrAuth bool,
) {
	if sessionID == "" || targetID == "" || normalizeAffinityMode(cfg.Mode) == "off" {
		return
	}
	now := s.nowFn()
	ttl := resolveAffinityTTL(cfg.TTLSeconds)
	cacheTokens := effectiveAffinityTokens(usage)

	s.mu.Lock()
	defer s.mu.Unlock()

	k := affinityKey(scope, sessionID)
	var ok bool
	cacheTokens, ok = resolveAffinityUpdate(s.entries[k], targetID, cacheTokens, now, cfg.RebindOn, failoverOccurred, failoverQuotaOrAuth)
	if !ok {
		return
	}
	s.entries[k] = &AffinityEntry{
		Scope:     scope,
		SessionID: sessionID,
		TargetID:  targetID,
		HotUntil:  now.Add(ttl),
		LastSeen:  now,
		HotTokens: cacheTokens,
	}
	if len(s.entries) > affinityMaxEntries {
		pruneLRU(s.entries, affinityPruneTarget)
	}
	s.markDirtyLocked()
}

func effectiveAffinityTokens(usage protocol.Usage) int64 {
	cacheTokens := usage.CacheReadTokens + usage.CacheWriteTokens
	if usage.InputTokens >= affinityHotCacheTokens && usage.InputTokens > cacheTokens {
		// Implicit prefix-caching vendors (OpenAI, Codex, Gemini, DeepSeek, Coding Plans)
		// may report 0 cache_write_tokens on turn 1 or small partial cache reads; promote
		// >=1024 input tokens so turn 2 sticks to the same account and hits prefix cache.
		return usage.InputTokens
	}
	return cacheTokens
}

func resolveAffinityUpdate(
	existing *AffinityEntry,
	targetID string,
	cacheTokens int64,
	now time.Time,
	rebindOn string,
	failoverOccurred, failoverQuotaOrAuth bool,
) (int64, bool) {
	if existing == nil || !now.Before(existing.HotUntil) {
		return cacheTokens, true
	}
	if existing.TargetID != targetID {
		return cacheTokens, shouldRebind(rebindOn, failoverOccurred, failoverQuotaOrAuth)
	}
	if existing.HotTokens > cacheTokens {
		return existing.HotTokens, true
	}
	return cacheTokens, true
}

func resolveAffinityTTL(seconds int) time.Duration {
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultAffinityTTL
}

func (s *AffinityStore) markDirtyLocked() {
	s.dirty = true
	s.persister.markDirty()
}

func shouldRebind(rebindOn string, failoverOccurred, failoverQuotaOrAuth bool) bool {
	switch strings.ToLower(strings.TrimSpace(rebindOn)) {
	case "never":
		return false
	case "any":
		return true
	default: // "quota"
		return failoverOccurred && failoverQuotaOrAuth
	}
}

func normalizeAffinityMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "off", "turn", "session", "auto":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "auto"
	}
}

func affinityKey(scope, sessionID string) string {
	return scope + "\x00" + sessionID
}

func isExplicitSessionID(sessionID string) bool {
	return strings.HasPrefix(sessionID, "sess:") ||
		strings.HasPrefix(sessionID, "hdr:") ||
		strings.HasPrefix(sessionID, "body:")
}

func pruneLRU(m map[string]*AffinityEntry, target int) {
	type kv struct {
		key      string
		lastSeen time.Time
	}
	items := make([]kv, 0, len(m))
	for k, v := range m {
		items = append(items, kv{key: k, lastSeen: v.LastSeen})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].lastSeen.Before(items[j].lastSeen) })
	remove := len(items) - target
	for i := 0; i < remove && i < len(items); i++ {
		delete(m, items[i].key)
	}
}
