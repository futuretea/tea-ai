package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

func runServe(ctx context.Context, args []string, ioCfg IO) error {
	const usage = "tea-ai serve [--listen <host:port>]"
	const examples = "  tea-ai serve\n  tea-ai serve --listen 127.0.0.1:3435"
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override listen address")
	if shown, err := parseFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	return runServerLoop(ctx, home, cfgPath, *listenOverride, "", ioCfg, true)
}

func runDetachedDaemon(ctx context.Context, args []string, ioCfg IO) error {
	fs := flag.NewFlagSet("__daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	homeFlag := fs.String("home", "", "tea-ai home directory")
	cfgFlag := fs.String("config", "", "config.yaml path")
	listenFlag := fs.String("listen", "", "listen address")
	storeFlag := fs.String("credential-store", "", "credential store mode")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	frame, err := decodeBootstrapFrame(ioCfg.Stdin)
	if err != nil {
		return err
	}
	if frame.Passphrase != "" {
		ioCfg.Redactor.Add(frame.Passphrase)
	}
	ioCfg = withCredentialStoreMode(ioCfg, *storeFlag)
	home, cfgPath, err := resolveDetachedPaths(*homeFlag, *cfgFlag, ioCfg)
	if err != nil {
		return err
	}
	return runServerLoop(ctx, home, cfgPath, *listenFlag, frame.Passphrase, ioCfg, false)
}

func decodeBootstrapFrame(r io.Reader) (daemon.BootstrapFrame, error) {
	var frame daemon.BootstrapFrame
	if err := json.NewDecoder(io.LimitReader(r, 16*1024)).Decode(&frame); err != nil && !errors.Is(err, io.EOF) {
		return daemon.BootstrapFrame{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryDaemon, fmt.Sprintf("decode daemon bootstrap frame: %v", err)).WithCause(err)
	}
	return frame, nil
}

func withCredentialStoreMode(ioCfg IO, mode string) IO {
	if mode == "" {
		return ioCfg
	}
	origGetenv := ioCfg.Getenv
	ioCfg.Getenv = func(k string) string {
		if k == "TEA_AI_CREDENTIAL_STORE" {
			return mode
		}
		return origGetenv(k)
	}
	return ioCfg
}

func resolveDetachedPaths(homeFlag, cfgFlag string, ioCfg IO) (string, string, error) {
	if homeFlag != "" && cfgFlag != "" {
		return homeFlag, cfgFlag, nil
	}
	resHome, resCfg, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return "", "", err
	}
	if homeFlag != "" {
		resHome = homeFlag
	}
	if cfgFlag != "" {
		resCfg = cfgFlag
	}
	return resHome, resCfg, nil
}

func runServerLoop(ctx context.Context, home, cfgPath, listenOverride, explicitPass string, ioCfg IO, announce bool) (retErr error) {
	defer func() {
		if r := recover(); r != nil {
			msg := ioCfg.Redactor.Text(fmt.Sprintf("%v", r))
			writeOneShotDaemonLog(home, "ERROR", "daemon panic recovered", msg)
			retErr = foundation.NewError(foundation.ExitInternal, foundation.CategoryDaemon, "daemon panic: "+msg)
		}
	}()

	srv, err := daemon.StartManaged(ctx, daemon.ManagedOptions{
		HomeDir:            home,
		ConfigPath:         cfgPath,
		ListenAddr:         listenOverride,
		Version:            ioCfg.Version,
		ExplicitPassphrase: explicitPass,
		Getenv:             ioCfg.Getenv,
		Redactor:           ioCfg.Redactor,
	})
	if err != nil {
		if !errors.Is(err, daemon.ErrAlreadyRunning) {
			writeOneShotDaemonLog(home, "ERROR", "daemon startup failed", ioCfg.Redactor.Text(err.Error()))
		}
		return err
	}
	if announce {
		_, _ = fmt.Fprintf(ioCfg.Stdout, "tea-ai listening on http://%s\n", srv.ListenAddr())
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case <-sigCtx.Done():
		return srv.Shutdown(context.Background())
	case <-srv.Done():
		return srv.Shutdown(context.Background())
	}
}

func writeOneShotDaemonLog(home, level, msg, detail string) {
	if home == "" {
		return
	}
	line, err := json.Marshal(map[string]string{
		"time":  time.Now().UTC().Format(time.RFC3339Nano),
		"level": level,
		"msg":   msg,
		"error": detail,
	})
	if err != nil {
		return
	}
	_ = paths.AppendPrivateLogLine(paths.LogPath(home), line)
}
