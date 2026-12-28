package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
)

const ClientKeyPrefix = "tea_sk_"

// KeyLimits holds multi-window token and USD budget caps (0 = unlimited).
type KeyLimits struct {
	MaxConcurrency int     `json:"max_concurrency,omitempty"`
	DayTokens      int64   `json:"day_tokens,omitempty"`
	WeekTokens     int64   `json:"week_tokens,omitempty"`
	MonthTokens    int64   `json:"month_tokens,omitempty"`
	TotalTokens    int64   `json:"total_tokens,omitempty"`
	DayUSD         float64 `json:"day_usd,omitempty"`
	WeekUSD        float64 `json:"week_usd,omitempty"`
	MonthUSD       float64 `json:"month_usd,omitempty"`
	TotalUSD       float64 `json:"total_usd,omitempty"`
}

func (l KeyLimits) HasAnyBudget() bool {
	return l.DayTokens > 0 || l.WeekTokens > 0 || l.MonthTokens > 0 || l.TotalTokens > 0 ||
		l.DayUSD > 0 || l.WeekUSD > 0 || l.MonthUSD > 0 || l.TotalUSD > 0
}

// ClientKey represents a non-plaintext client API key record in SQLite.
type ClientKey struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	KeyPrefix     string            `json:"key_prefix"`
	Role          string            `json:"role"` // user | readonly | admin
	Enabled       bool              `json:"enabled"`
	AllowedModels []string          `json:"allowed_models,omitempty"`
	ModelAliases  map[string]string `json:"model_aliases,omitempty"`
	Limits        KeyLimits         `json:"limits"`
	CreatedAt     int64             `json:"created_at"`
	RevokedAt     int64             `json:"revoked_at,omitempty"`
}

// CreateKeyInput configures creation of a new client API key.
type CreateKeyInput struct {
	Name          string
	Role          string
	AllowedModels []string
	ModelAliases  map[string]string
	Limits        KeyLimits
}

// CreateClientKey mints a cryptographically random tea_sk_* key, stores ONLY
// its SHA-256 hash in SQLite, and returns (ClientKey, rawSecretOnce, err).
func (s *Store) CreateClientKey(in CreateKeyInput) (*ClientKey, string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "client key name must not be empty")
	}
	role := normalizeKeyRole(in.Role)
	if role == "" {
		return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unsupported key role %q (expected user, readonly, or admin)", in.Role))
	}
	if err := validateLimits(in.Limits); err != nil {
		return nil, "", err
	}
	idBytes := make([]byte, 8)
	secBytes := make([]byte, 24)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, "", err
	}
	if _, err := rand.Read(secBytes); err != nil {
		return nil, "", err
	}
	id := "key_" + hex.EncodeToString(idBytes)
	rawSecret := ClientKeyPrefix + hex.EncodeToString(secBytes)
	keyHash := hashClientSecret(rawSecret)
	prefix := rawSecret[:14] + "..."
	now := time.Now().UTC().Unix()

	allowedJSON, err := json.Marshal(nonNilSlice(in.AllowedModels))
	if err != nil {
		return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("marshal allowed_models: %v", err))
	}
	aliasesJSON, err := json.Marshal(nonNilMap(in.ModelAliases))
	if err != nil {
		return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("marshal model_aliases: %v", err))
	}

	_, err = s.db.Exec(`INSERT INTO client_keys(
		id, name, key_hash, key_prefix, role, enabled, allowed_models, model_aliases,
		max_concurrency, day_tokens, week_tokens, month_tokens, total_tokens,
		day_usd, week_usd, month_usd, total_usd, created_at, revoked_at
	) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		id, name, keyHash, prefix, role, string(allowedJSON), string(aliasesJSON),
		in.Limits.MaxConcurrency, in.Limits.DayTokens, in.Limits.WeekTokens, in.Limits.MonthTokens, in.Limits.TotalTokens,
		in.Limits.DayUSD, in.Limits.WeekUSD, in.Limits.MonthUSD, in.Limits.TotalUSD, now,
	)
	if err != nil {
		return nil, "", foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, fmt.Sprintf("insert client key: %v", err)).WithCause(err)
	}
	ck := &ClientKey{
		ID: id, Name: name, KeyPrefix: prefix, Role: role, Enabled: true,
		AllowedModels: in.AllowedModels, ModelAliases: in.ModelAliases,
		Limits: in.Limits, CreatedAt: now,
	}
	return ck, rawSecret, nil
}

// LookupClientKeyBySecret hashes rawSecret with SHA-256 and looks up an active key.
func (s *Store) LookupClientKeyBySecret(rawSecret string) (*ClientKey, error) {
	if s == nil || !strings.HasPrefix(rawSecret, ClientKeyPrefix) {
		return nil, nil
	}
	row := s.db.QueryRow(selectClientKeySQL+` WHERE key_hash = ? AND enabled = 1 AND revoked_at = 0`, hashClientSecret(rawSecret))
	ck, err := scanClientKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return ck, err
}

// GetClientKeyByID retrieves a single client key record by ID.
func (s *Store) GetClientKeyByID(id string) (*ClientKey, error) {
	row := s.db.QueryRow(selectClientKeySQL+` WHERE id = ?`, id)
	ck, err := scanClientKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("client key %q not found", id))
	}
	return ck, err
}

// ListClientKeys returns all client keys (hashes are never exposed).
func (s *Store) ListClientKeys() ([]ClientKey, error) {
	rows, err := s.db.Query(selectClientKeySQL + ` ORDER BY created_at DESC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]ClientKey, 0)
	for rows.Next() {
		ck, err := scanClientKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ck)
	}
	return out, rows.Err()
}

// RevokeClientKey disables and timestamps a client key by ID.
func (s *Store) RevokeClientKey(id string) error {
	res, err := s.db.Exec(`UPDATE client_keys SET enabled = 0, revoked_at = ? WHERE id = ? AND revoked_at = 0`, time.Now().UTC().Unix(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("active client key %q not found", id))
	}
	return nil
}

// UpdateClientKeyLimits updates rate/budget caps on an existing key.
func (s *Store) UpdateClientKeyLimits(id string, limits KeyLimits) error {
	if err := validateLimits(limits); err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE client_keys SET
		max_concurrency = ?, day_tokens = ?, week_tokens = ?, month_tokens = ?, total_tokens = ?,
		day_usd = ?, week_usd = ?, month_usd = ?, total_usd = ?
		WHERE id = ?`,
		limits.MaxConcurrency, limits.DayTokens, limits.WeekTokens, limits.MonthTokens, limits.TotalTokens,
		limits.DayUSD, limits.WeekUSD, limits.MonthUSD, limits.TotalUSD, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("client key %q not found", id))
	}
	return nil
}

// CountActiveClientKeys returns the number of enabled non-revoked client keys.
func (s *Store) CountActiveClientKeys() (int, error) {
	if s == nil {
		return 0, nil
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM client_keys WHERE enabled = 1 AND revoked_at = 0`).Scan(&n)
	return n, err
}

const selectClientKeySQL = `SELECT id, name, key_prefix, role, enabled, allowed_models, model_aliases,
	max_concurrency, day_tokens, week_tokens, month_tokens, total_tokens,
	day_usd, week_usd, month_usd, total_usd, created_at, revoked_at
	FROM client_keys`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanClientKey(sc rowScanner) (*ClientKey, error) {
	var ck ClientKey
	var enabled int
	var allowedRaw, aliasesRaw string
	err := sc.Scan(
		&ck.ID, &ck.Name, &ck.KeyPrefix, &ck.Role, &enabled, &allowedRaw, &aliasesRaw,
		&ck.Limits.MaxConcurrency, &ck.Limits.DayTokens, &ck.Limits.WeekTokens, &ck.Limits.MonthTokens, &ck.Limits.TotalTokens,
		&ck.Limits.DayUSD, &ck.Limits.WeekUSD, &ck.Limits.MonthUSD, &ck.Limits.TotalUSD, &ck.CreatedAt, &ck.RevokedAt,
	)
	if err != nil {
		return nil, err
	}
	ck.Enabled = enabled == 1
	if err := json.Unmarshal([]byte(allowedRaw), &ck.AllowedModels); err != nil {
		return nil, fmt.Errorf("corrupt allowed_models for key %s: %w", ck.ID, err)
	}
	if err := json.Unmarshal([]byte(aliasesRaw), &ck.ModelAliases); err != nil {
		return nil, fmt.Errorf("corrupt model_aliases for key %s: %w", ck.ID, err)
	}
	return &ck, nil
}

func hashClientSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func normalizeKeyRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", "user":
		return "user"
	case "readonly", "admin":
		return strings.ToLower(strings.TrimSpace(role))
	default:
		return ""
	}
}

func validateLimits(l KeyLimits) error {
	if l.MaxConcurrency < 0 || l.DayTokens < 0 || l.WeekTokens < 0 || l.MonthTokens < 0 || l.TotalTokens < 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "client key token/concurrency limits must be non-negative")
	}
	for _, v := range []float64{l.DayUSD, l.WeekUSD, l.MonthUSD, l.TotalUSD} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "client key USD limits must be finite non-negative numbers")
		}
	}
	return nil
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
