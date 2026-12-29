package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runModels(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	forceRefresh := len(args) > 0 && args[0] == "refresh"
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if _, meta, probeErr := daemon.Probe(ctx, home); probeErr == nil && meta != nil {
		if models, err := fetchModelsFromDaemon(ctx, meta, forceRefresh); err == nil {
			return renderModels(ioCfg.Stdout, jsonMode, models)
		}
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	if err := catalog.ValidateEffectiveProviders(cfg); err != nil {
		return err
	}
	vaultGet, err := buildLazyVaultGetter(ctx, home, cfg, "", ioCfg)
	if err != nil {
		return err
	}
	svc := catalog.NewService(home, nil)
	models := svc.ListModels(ctx, cfg, func(_ string, p config.ProviderConfig) (string, error) {
		return resolveAndRedactProviderKey(p, ioCfg, vaultGet)
	}, forceRefresh)
	return renderModels(ioCfg.Stdout, jsonMode, models)
}

func fetchModelsFromDaemon(ctx context.Context, meta *daemon.Meta, refresh bool) ([]catalog.ModelEntry, error) {
	url := fmt.Sprintf("http://%s/v1/models", meta.Addr)
	if refresh {
		url += "?refresh=1"
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	client := foundation.DefaultOutboundHTTPClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon /v1/models HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Data []catalog.ModelEntry `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

func renderModels(w interface{ Write([]byte) (int, error) }, jsonMode bool, models []catalog.ModelEntry) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"object": "list", "data": models})
	}
	if len(models) == 0 {
		_, err := fmt.Fprintln(w, "No models available.")
		return err
	}
	for _, m := range models {
		_, err := fmt.Fprintf(w, "%-36s ctx=%-7d native=%s\n", m.ID, m.ContextLength, strings.Join(m.NativeEndpoints, ","))
		if err != nil {
			return err
		}
	}
	return nil
}
