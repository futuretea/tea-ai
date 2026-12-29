package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func (s *Service) fetchUpstreamModels(ctx context.Context, id string, p config.ProviderConfig, resolveKey KeyResolver) ([]upstreamModel, error) {
	req, err := buildModelsRequest(ctx, id, p, resolveKey)
	if err != nil {
		return nil, err
	}
	client, err := s.clientFor(effectiveCatalogProxyURL(p))
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream /models returned HTTP %d", resp.StatusCode)
	}
	body, err := readBoundedBody(resp.Body, maxCatalogBodyBytes)
	if err != nil {
		return nil, err
	}
	return parseUpstreamModelsBody(body)
}

func buildModelsRequest(ctx context.Context, id string, p config.ProviderConfig, resolveKey KeyResolver) (*http.Request, error) {
	if err := ValidateEffectiveProvider(id, p); err != nil {
		return nil, err
	}
	endpoint, proto := selectModelsFetchURL(p.Endpoints)
	if endpoint == "" {
		return nil, errors.New("no list endpoint configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	applyCatalogBaseHeaders(req, proto, p)
	if resolveKey != nil {
		key, keyErr := resolveKey(id, p)
		if keyErr != nil {
			return nil, keyErr
		}
		if key != "" {
			applyCatalogAuthHeader(req, proto, p.AuthHeader, key)
		}
	}
	return req, nil
}

func applyCatalogBaseHeaders(req *http.Request, proto string, p config.ProviderConfig) {
	req.Header.Set("Accept", "application/json")
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	if _, hasUA := req.Header["User-Agent"]; !hasUA {
		req.Header["User-Agent"] = []string{""}
	}
	if proto == "anthropic" && req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errors.New("upstream /models response exceeded byte limit")
	}
	return body, nil
}

func selectModelsFetchURL(ep config.EndpointsConfig) (string, string) {
	if u := strings.TrimRight(strings.TrimSpace(ep.Chat), "/"); u != "" {
		return u + "/models", "chat"
	}
	if u := strings.TrimRight(strings.TrimSpace(ep.Responses), "/"); u != "" {
		return u + "/models", "responses"
	}
	if u := strings.TrimRight(strings.TrimSpace(ep.Anthropic), "/"); u != "" {
		if strings.HasSuffix(u, "/v1") {
			return u + "/models", "anthropic"
		}
		return u + "/v1/models", "anthropic"
	}
	if u := strings.TrimRight(strings.TrimSpace(ep.Gemini), "/"); u != "" {
		return u + "/models", "gemini"
	}
	return "", ""
}

func applyCatalogAuthHeader(req *http.Request, proto, authMode, key string) {
	mode := strings.ToLower(strings.TrimSpace(authMode))
	isDefault := mode == "" || mode == "auto"
	switch {
	case mode == "x-api-key" || (isDefault && proto == "anthropic"):
		req.Header.Set("x-api-key", key)
	case mode == "x-goog-api-key" || (isDefault && proto == "gemini"):
		req.Header.Set("x-goog-api-key", key)
	default:
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

func parseUpstreamModelsBody(body []byte) ([]upstreamModel, error) {
	var payload struct {
		Data   []upstreamModel `json:"data"`
		Models []geminiModel   `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if len(payload.Data) > 0 {
		return payload.Data, nil
	}
	if len(payload.Models) == 0 {
		return nil, errors.New("empty upstream model list")
	}
	return convertGeminiModels(payload.Models), nil
}

type geminiModel struct {
	Name             string `json:"name"`
	DisplayName      string `json:"displayName"`
	InputTokenLimit  int    `json:"inputTokenLimit"`
	OutputTokenLimit int    `json:"outputTokenLimit"`
	ID               string `json:"id"`
	ContextLength    int    `json:"context_length"`
	MaxOutputTokens  int    `json:"max_output_tokens"`
}

func convertGeminiModels(models []geminiModel) []upstreamModel {
	out := make([]upstreamModel, 0, len(models))
	for _, m := range models {
		id := firstNonEmpty(m.ID, strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"))
		if id == "" {
			continue
		}
		out = append(out, upstreamModel{
			ID:              id,
			DisplayName:     m.DisplayName,
			ContextLength:   firstPositive(m.ContextLength, m.InputTokenLimit),
			MaxOutputTokens: firstPositive(m.MaxOutputTokens, m.OutputTokenLimit),
		})
	}
	return out
}

func effectiveCatalogProxyURL(p config.ProviderConfig) string {
	// Match config.ResolveProviderKey (first enabled key slot) so /models uses
	// the exact same proxy_url (including per-key "direct" override) as the key.
	if keys := p.EffectiveKeys(); len(keys) > 0 {
		return strings.TrimSpace(keys[0].ProxyURL)
	}
	return strings.TrimSpace(p.ProxyURL)
}

func (s *Service) clientFor(proxyURL string) (*http.Client, error) {
	key := foundation.NormalizeProxyKey(proxyURL)
	if key == "" {
		return s.httpClient, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.proxyClients[key]; ok {
		return c, nil
	}
	var baseTr http.RoundTripper
	timeout := defaultFetchTimeout
	if s.httpClient != nil {
		baseTr = s.httpClient.Transport
		if s.httpClient.Timeout > 0 {
			timeout = s.httpClient.Timeout
		}
	}
	c, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		Timeout:       timeout,
		ProxyURL:      key,
		BaseTransport: baseTr,
	})
	if err != nil {
		return nil, err
	}
	s.proxyClients[key] = c
	return c, nil
}

// CloseIdleConnections releases idle upstream sockets across default and proxy clients.
func (s *Service) CloseIdleConnections() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.proxyClients {
		c.CloseIdleConnections()
	}
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
}

func extractUpstreamReasoningLevels(raw upstreamModel) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(v string) {
		norm := strings.ToLower(strings.TrimSpace(v))
		if norm == "" {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, lvl := range raw.ReasoningLevels {
		add(lvl)
	}
	for _, eff := range raw.SupportedReasoningLevels {
		add(eff.Effort)
	}
	return out
}
