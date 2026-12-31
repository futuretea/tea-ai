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
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
)

const maxTopPayloadBytes = 4 << 20

func runTop(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai top [--once] [--json]"
	const examples = "  tea-ai top\n  tea-ai top --once --json"
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	once := fs.Bool("once", false, "render a single snapshot and exit")
	if shown, err := parseFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	client, err := daemon.NewClientFromHome(home, ioCfg.Redactor)
	if err != nil {
		if errors.Is(err, daemon.ErrNotRunning) {
			return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, "tea-ai daemon is not running (run `tea-ai daemon start` first)")
		}
		return err
	}
	if *once || jsonMode {
		return runTopOnce(ctx, client, jsonMode, ioCfg.Stdout)
	}
	return runTopLive(ctx, client, ioCfg.Stdout)
}

func runTopOnce(ctx context.Context, client *daemon.Client, jsonMode bool, out io.Writer) error {
	snap, err := client.FetchStatus(ctx)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(out, snap)
	}
	return renderTopView(out, *snap, nil, false)
}

func runTopLive(ctx context.Context, client *daemon.Client, out io.Writer) error {
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	snap, err := client.FetchStatus(sigCtx)
	if err != nil {
		return err
	}
	var events []string
	if err := renderTopView(out, *snap, events, true); err != nil {
		return err
	}
	resp, err := client.OpenEvents(sigCtx, "")
	if err != nil {
		if sigCtx.Err() != nil {
			return nil
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return readTopSSELoop(sigCtx, client, resp.Body, out, snap, &events)
}

func readTopSSELoop(
	ctx context.Context,
	client *daemon.Client,
	body io.Reader,
	out io.Writer,
	snap *gateway.StatusSnapshot,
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
				applyTopSSEFrame(ctx, client, evType, strings.Join(dataLines, "\n"), out, snap, events, &lastStatusFetch)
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
	client *daemon.Client,
	evType, payload string,
	out io.Writer,
	snap *gateway.StatusSnapshot,
	events *[]string,
	lastStatusFetch *time.Time,
) {
	if payload == "" {
		return
	}
	if evType == "snapshot" {
		var next gateway.StatusSnapshot
		if json.Unmarshal([]byte(payload), &next) == nil {
			*snap = next
			*lastStatusFetch = time.Now()
			_ = renderTopView(out, *snap, *events, true)
		}
		return
	}
	var ev gateway.TelemetryEvent
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return
	}
	if time.Since(*lastStatusFetch) >= time.Second {
		if fresh, err := client.FetchStatus(ctx); err == nil {
			*snap = *fresh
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

func renderTopView(out io.Writer, snap gateway.StatusSnapshot, events []string, clearScreen bool) error {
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

func cooldownRemainingSeconds(c gateway.StatusCooldown) int64 {
	if !c.Until.IsZero() {
		if d := time.Until(c.Until); d > 0 {
			return int64(math.Ceil(d.Seconds()))
		}
		return 0
	}
	return max(c.RemainingSeconds, 0)
}

func writeTopCooldowns(b *strings.Builder, items []gateway.StatusCooldown) {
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
