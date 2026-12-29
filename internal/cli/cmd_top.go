package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
)

const maxTopPayloadBytes = 4 << 20

type topStatusSnapshot struct {
	Status         string           `json:"status"`
	Version        string           `json:"version"`
	UptimeSeconds  int64            `json:"uptime_seconds"`
	Mode           string           `json:"mode"`
	SafeMode       bool             `json:"safe_mode"`
	ProvidersCount int              `json:"providers_count"`
	GroupsCount    int              `json:"groups_count"`
	Cooldowns      []topCooldown    `json:"cooldowns"`
	InFlight       []topInFlight    `json:"in_flight"`
	Usage24h       *topUsageSummary `json:"usage_24h,omitempty"`
}

type topCooldown struct {
	Provider         string    `json:"provider"`
	KeyID            string    `json:"key_id"`
	Model            string    `json:"model"`
	Reason           string    `json:"reason"`
	Until            time.Time `json:"until,omitempty"`
	RemainingSeconds int64     `json:"remaining_seconds,omitempty"`
}

type topInFlight struct {
	ID          string `json:"id"`
	ClientKeyID string `json:"client_key_id"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Protocol    string `json:"protocol"`
	ElapsedMs   int64  `json:"elapsed_ms"`
}

type topUsageSummary struct {
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

type topTelemetryEvent struct {
	Type       string `json:"type"`
	Timestamp  int64  `json:"ts"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	StatusCode int    `json:"status_code"`
	Reason     string `json:"reason"`
}

func runTop(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	once := fs.Bool("once", false, "render a single snapshot and exit")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	meta, err := daemon.ReadMeta(home)
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, "tea-ai daemon is not running (run `tea-ai daemon start` first)")
		}
		return err
	}
	ioCfg.Redactor.Add(meta.Token)
	client := foundation.DefaultOutboundHTTPClient(0)
	if *once || jsonMode {
		return runTopOnce(ctx, client, meta, jsonMode, ioCfg.Stdout)
	}
	return runTopLive(ctx, client, meta, ioCfg.Stdout)
}

func runTopOnce(ctx context.Context, client *http.Client, meta *daemon.Meta, jsonMode bool, out io.Writer) error {
	snap, err := fetchTopStatus(ctx, client, meta)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(out, snap)
	}
	return renderTopView(out, snap, nil, false)
}

func runTopLive(ctx context.Context, client *http.Client, meta *daemon.Meta, out io.Writer) error {
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	snap, err := fetchTopStatus(sigCtx, client, meta)
	if err != nil {
		return err
	}
	var events []string
	if err := renderTopView(out, snap, events, true); err != nil {
		return err
	}
	return streamTopEvents(sigCtx, client, meta, out, &snap, &events)
}

func fetchTopStatus(ctx context.Context, client *http.Client, meta *daemon.Meta) (topStatusSnapshot, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+meta.Addr+"/v1/tea-ai/status", nil)
	if err != nil {
		return topStatusSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	resp, err := client.Do(req)
	if err != nil {
		return topStatusSnapshot{}, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("query daemon status: %v", err)).WithCause(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return topStatusSnapshot{}, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("daemon status returned HTTP %d", resp.StatusCode))
	}
	var snap topStatusSnapshot
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTopPayloadBytes)).Decode(&snap); err != nil {
		return topStatusSnapshot{}, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("decode daemon status: %v", err)).WithCause(err)
	}
	for i := range snap.Cooldowns {
		snap.Cooldowns[i].RemainingSeconds = cooldownRemainingSeconds(snap.Cooldowns[i])
	}
	return snap, nil
}

func streamTopEvents(
	ctx context.Context,
	client *http.Client,
	meta *daemon.Meta,
	out io.Writer,
	snap *topStatusSnapshot,
	events *[]string,
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+meta.Addr+"/v1/tea-ai/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("connect telemetry stream: %v", err)).WithCause(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("telemetry stream returned HTTP %d", resp.StatusCode))
	}
	return readTopSSELoop(ctx, client, meta, resp.Body, out, snap, events)
}

func readTopSSELoop(
	ctx context.Context,
	client *http.Client,
	meta *daemon.Meta,
	body io.Reader,
	out io.Writer,
	snap *topStatusSnapshot,
	events *[]string,
) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxTopPayloadBytes)
	var evType string
	var dataLines []string
	var dataBytes int
	var frameOversized bool
	var lastStatusFetch time.Time
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line := scanner.Text()
		if line == "" {
			if !frameOversized {
				applyTopSSEFrame(ctx, client, meta, evType, strings.Join(dataLines, "\n"), out, snap, events, &lastStatusFetch)
			}
			evType = ""
			dataLines = dataLines[:0]
			dataBytes = 0
			frameOversized = false
			continue
		}
		if after, ok := strings.CutPrefix(line, "event:"); ok {
			evType = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "data:"); ok && !frameOversized {
			chunk := strings.TrimSpace(after)
			if dataBytes+len(chunk)+1 > maxTopPayloadBytes {
				frameOversized = true
				dataLines = nil
				dataBytes = 0
				continue
			}
			dataLines = append(dataLines, chunk)
			dataBytes += len(chunk) + 1
		}
	}
	select {
	case <-ctx.Done():
		return nil
	default:
		return scanner.Err()
	}
}

func applyTopSSEFrame(
	ctx context.Context,
	client *http.Client,
	meta *daemon.Meta,
	evType, payload string,
	out io.Writer,
	snap *topStatusSnapshot,
	events *[]string,
	lastStatusFetch *time.Time,
) {
	if payload == "" {
		return
	}
	if evType == "snapshot" {
		var next topStatusSnapshot
		if json.Unmarshal([]byte(payload), &next) == nil {
			*snap = next
			*lastStatusFetch = time.Now()
			_ = renderTopView(out, *snap, *events, true)
		}
		return
	}
	var ev topTelemetryEvent
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return
	}
	if time.Since(*lastStatusFetch) >= time.Second {
		if fresh, err := fetchTopStatus(ctx, client, meta); err == nil {
			*snap = fresh
			*lastStatusFetch = time.Now()
		}
	}
	ts := time.Now().Format("15:04:05")
	if ev.Timestamp > 0 {
		ts = time.Unix(ev.Timestamp, 0).Format("15:04:05")
	}
	entry := fmt.Sprintf("[%s] %-15s %s/%s status=%d %s", ts, sanitizeTerm(evType), sanitizeTerm(ev.Provider), sanitizeTerm(ev.Model), ev.StatusCode, sanitizeTerm(ev.Reason))
	*events = append(*events, strings.TrimSpace(entry))
	if len(*events) > 10 {
		*events = (*events)[len(*events)-10:]
	}
	_ = renderTopView(out, *snap, *events, true)
}

func renderTopView(out io.Writer, snap topStatusSnapshot, events []string, clearScreen bool) error {
	var b strings.Builder
	if clearScreen {
		b.WriteString("\x1b[H\x1b[2J")
	}
	safeTag := ""
	if snap.SafeMode {
		safeTag = " [safe_mode]"
	}
	fmt.Fprintf(&b, "tea-ai %s | mode=%s%s | uptime=%ds | providers=%d groups=%d\n",
		sanitizeTerm(snap.Version), sanitizeTerm(snap.Mode), safeTag, snap.UptimeSeconds, snap.ProvidersCount, snap.GroupsCount)
	if snap.Usage24h != nil {
		fmt.Fprintf(&b, "24h usage: %d req | in=%d out=%d | cost=$%.4f\n",
			snap.Usage24h.Requests, snap.Usage24h.InputTokens, snap.Usage24h.OutputTokens, snap.Usage24h.CostUSD)
	}
	fmt.Fprintf(&b, "in-flight: %d | cooldowns: %d\n", len(snap.InFlight), len(snap.Cooldowns))
	writeTopCooldowns(&b, snap.Cooldowns)
	writeTopEvents(&b, events)
	_, err := io.WriteString(out, b.String())
	return err
}

func cooldownRemainingSeconds(c topCooldown) int64 {
	if !c.Until.IsZero() {
		if d := time.Until(c.Until); d > 0 {
			return int64(math.Ceil(d.Seconds()))
		}
		return 0
	}
	return max(c.RemainingSeconds, 0)
}

func writeTopCooldowns(b *strings.Builder, items []topCooldown) {
	if len(items) == 0 {
		return
	}
	b.WriteString("\nActive cooldowns:\n")
	for _, c := range items {
		fmt.Fprintf(b, "  - %s/%s/%s (%s, %ds remaining)\n",
			sanitizeTerm(c.Provider), sanitizeTerm(c.KeyID), sanitizeTerm(c.Model), sanitizeTerm(c.Reason), cooldownRemainingSeconds(c))
	}
}

func writeTopEvents(b *strings.Builder, events []string) {
	if len(events) == 0 {
		return
	}
	b.WriteString("\nRecent events:\n")
	for _, line := range events {
		b.WriteString("  " + line + "\n")
	}
}

func sanitizeTerm(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
