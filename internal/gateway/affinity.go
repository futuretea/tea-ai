package gateway

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/paths"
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
	mu            sync.Mutex
	flushMu       sync.Mutex
	path          string
	nowFn         func() time.Time
	flushInterval time.Duration
	entries       map[string]*AffinityEntry
	dirty         bool
	closed        bool
	dirtyCh       chan struct{}
	stopCh        chan struct{}
	doneCh        chan struct{}
}

func NewAffinityStore(path string, nowFn func() time.Time, flushInterval time.Duration) *AffinityStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	if flushInterval <= 0 {
		flushInterval = defaultAffinityFlush
	}
	s := &AffinityStore{
		path:          path,
		nowFn:         nowFn,
		flushInterval: flushInterval,
		entries:       make(map[string]*AffinityEntry),
		dirtyCh:       make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	s.loadFromDisk()
	if s.path != "" {
		go s.flushLoop()
	} else {
		close(s.doneCh)
	}
	return s
}

func (s *AffinityStore) loadFromDisk() {
	if s.path == "" {
		return
	}
	if err := paths.RefuseSymlink(s.path); err != nil {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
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

func (s *AffinityStore) flushLoop() {
	defer close(s.doneCh)
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-s.stopCh:
			_ = s.Flush()
			return
		case <-s.dirtyCh:
			if timer == nil {
				timer = time.NewTimer(s.flushInterval)
				timerC = timer.C
			}
		case <-timerC:
			timer = nil
			timerC = nil
			_ = s.Flush()
		}
	}
}

// Close stops the background debounce goroutine and flushes pending changes.
func (s *AffinityStore) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stopCh)
	s.mu.Unlock()
	<-s.doneCh
	return nil
}

// Flush atomically persists dirty affinity entries to disk with mode 0600.
func (s *AffinityStore) Flush() error {
	if s.path == "" {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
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
	if err == nil {
		err = paths.AtomicWriteFile(s.path, append(raw, '\n'), 0o600)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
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
	e := s.entries[affinityKey(scope, sessionID)]
	if e == nil {
		return "", false
	}
	now := s.nowFn()
	if now.After(e.HotUntil) {
		delete(s.entries, affinityKey(scope, sessionID))
		return "", false
	}
	if mode == "auto" && !withinTurn && e.HotTokens < affinityHotCacheTokens {
		return "", false
	}
	e.LastSeen = now
	return e.TargetID, true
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
	if sessionID == "" || targetID == "" {
		return
	}
	mode := normalizeAffinityMode(cfg.Mode)
	if mode == "off" {
		return
	}
	now := s.nowFn()
	ttl := resolveAffinityTTL(cfg.TTLSeconds)
	cacheTokens := usage.CacheReadTokens + usage.CacheWriteTokens

	s.mu.Lock()
	defer s.mu.Unlock()

	k := affinityKey(scope, sessionID)
	existing := s.entries[k]
	if existing != nil && now.Before(existing.HotUntil) {
		if existing.TargetID != targetID {
			if !shouldRebind(cfg.RebindOn, failoverOccurred, failoverQuotaOrAuth) {
				return
			}
		} else if existing.HotTokens > cacheTokens {
			cacheTokens = existing.HotTokens
		}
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

func resolveAffinityTTL(seconds int) time.Duration {
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultAffinityTTL
}

func (s *AffinityStore) markDirtyLocked() {
	s.dirty = true
	if s.closed || s.path == "" {
		return
	}
	select {
	case s.dirtyCh <- struct{}{}:
	default:
	}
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
