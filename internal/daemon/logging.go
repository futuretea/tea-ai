package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/store"
)

const defaultPruneInterval = 24 * time.Hour

type managedLogger struct {
	file   *paths.RollingLogFile
	logger *slog.Logger
	level  *slog.LevelVar
}

func openManagedLogger(homeDir string, level slog.Level, redactor *redact.Registry) (*managedLogger, error) {
	f, err := paths.OpenRollingLogFile(paths.LogPath(homeDir), paths.DefaultLogMaxBytes, paths.DefaultLogMaxBackups)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryDaemon, err.Error()).WithCause(err)
	}
	redactFn := func(s string) string { return redact.Text(s) }
	if redactor != nil {
		redactFn = redactor.Text
	}
	logger, lv := foundation.NewRedactedLogger(f, level, redactFn)
	return &managedLogger{file: f, logger: logger, level: lv}, nil
}

func (m *managedLogger) SetLevel(lvl slog.Level) {
	if m != nil && m.level != nil {
		m.level.Set(lvl)
	}
}

func (m *managedLogger) Close() error {
	if m == nil || m.file == nil {
		return nil
	}
	return m.file.Close()
}

func (m *managedLogger) LogGatewayEvent(ev gateway.TelemetryEvent) {
	if m == nil || m.logger == nil {
		return
	}
	attrs := []any{
		"event", ev.Type,
		"request_id", ev.RequestID,
		"provider", ev.Provider,
		"key_id", ev.KeyID,
		"model", ev.Model,
		"protocol", ev.Protocol,
		"client_key_id", ev.ClientKeyID,
	}
	switch ev.Type {
	case "request_start":
		m.logger.Debug("gateway request started", attrs...)
	case "request_done":
		attrs = append(attrs,
			"status_code", ev.StatusCode,
			"tokens", ev.Tokens,
			"cost_usd", ev.CostUSD,
			"duration_ms", ev.DurationMs,
			"reason", ev.Reason,
		)
		if ev.StatusCode >= 500 || (ev.Reason != "" && ev.StatusCode >= 400) {
			m.logger.Warn("gateway request completed with error", attrs...)
			return
		}
		m.logger.Info("gateway request completed", attrs...)
	case "cooldown_change":
		attrs = append(attrs, "reason", ev.Reason)
		m.logger.Warn("upstream cooldown updated", attrs...)
	case "config_reloaded":
		m.logger.Info("gateway config reloaded", "event", ev.Type)
	default:
		m.logger.Debug("gateway telemetry event", attrs...)
	}
}

func (m *managedLogger) LogGatewayReject(ev gateway.AuthRejectEvent) {
	if m == nil || m.logger == nil {
		return
	}
	m.logger.Warn("gateway request rejected",
		"request_id", ev.RequestID,
		"method", ev.Method,
		"path", ev.Path,
		"status_code", ev.StatusCode,
		"reason", ev.Reason,
		"client_key_id", ev.ClientKeyID,
	)
}

// requestIDMiddleware assigns a server-generated X-Request-Id header and
// context value WITHOUT wrapping http.ResponseWriter so SSE Flusher and
// WebSocket Hijacker remain natively intact.
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := foundation.NewRequestID()
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(foundation.WithRequestID(r.Context(), id)))
	})
}

type retentionPruner struct {
	store         *store.Store
	retentionDays atomic.Int64
	logger        *slog.Logger
	interval      time.Duration
	stopOnce      sync.Once
	stopCh        chan struct{}
	doneCh        chan struct{}
}

func startRetentionPruner(st *store.Store, retentionDays int, logger *slog.Logger) *retentionPruner {
	p := &retentionPruner{
		store:    st,
		logger:   logger,
		interval: defaultPruneInterval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	p.retentionDays.Store(int64(retentionDays))
	go p.loop()
	return p
}

func (p *retentionPruner) SetRetentionDays(days int) {
	if p != nil {
		p.retentionDays.Store(int64(days))
	}
}

func (p *retentionPruner) StopAsync() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() { close(p.stopCh) })
}

func (p *retentionPruner) Wait() {
	if p == nil {
		return
	}
	p.StopAsync()
	<-p.doneCh
}

func (p *retentionPruner) loop() {
	defer close(p.doneCh)
	p.runOnce()

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.runOnce()
		}
	}
}

func (p *retentionPruner) runOnce() {
	days := int(p.retentionDays.Load())
	if days <= 0 || p.store == nil {
		return
	}
	select {
	case <-p.stopCh:
		return
	default:
	}
	res, err := p.store.PruneUsage(store.PruneOptions{RetentionDays: days})
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("usage retention prune failed", "retention_days", days, "error", err)
		}
		return
	}
	if res.DeletedRows > 0 && p.logger != nil {
		p.logger.Info("usage retention prune completed",
			"retention_days", days,
			"deleted_rows", res.DeletedRows,
			"archived_keys", res.ArchivedKeys,
			"archived_tokens", res.ArchivedTokens,
			"archived_usd", res.ArchivedUSD,
		)
	}
}

func latestStartupLogHint(homeDir string, since time.Time) string {
	lines, exists, err := paths.ReadLogTail(paths.LogPath(homeDir), 20, 64<<10)
	if err != nil || !exists || len(lines) == 0 {
		return ""
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if hint := parseStartupErrorLine(lines[i], since); hint != "" {
			return hint
		}
	}
	return ""
}

func parseStartupErrorLine(line string, since time.Time) string {
	var entry struct {
		Time  string `json:"time"`
		Level string `json:"level"`
		Msg   string `json:"msg"`
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(line), &entry) != nil {
		return ""
	}
	if !isWithinStartupWindow(entry.Time, since) {
		return ""
	}
	lvl := strings.ToUpper(strings.TrimSpace(entry.Level))
	if lvl != "ERROR" && lvl != "WARN" {
		return ""
	}
	if entry.Error != "" {
		return entry.Msg + ": " + entry.Error
	}
	return entry.Msg
}

func isWithinStartupWindow(rawTime string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	ts, err := time.Parse(time.RFC3339Nano, rawTime)
	return err == nil && !ts.Before(since.Add(-1*time.Second))
}
