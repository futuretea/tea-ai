package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

type daemonLogsOptions struct {
	lines  int
	follow bool
}

func parseDaemonLogsFlags(args []string, jsonMode bool, out io.Writer) (daemonLogsOptions, bool, error) {
	const usage = "tea-ai daemon logs [--lines N] [--follow] [--json]"
	const examples = "  tea-ai daemon logs --lines 50\n  tea-ai daemon logs --follow"
	fs := flag.NewFlagSet("daemon logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	linesFlag := fs.Int("lines", 50, "number of trailing lines to show (1..2000)")
	follow := fs.Bool("follow", false, "stream newly appended log lines")
	if shown, err := parseFlagSet(fs, args, usage, examples, out); err != nil || shown {
		return daemonLogsOptions{}, shown, err
	}
	if fs.NArg() > 0 {
		return daemonLogsOptions{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	if *linesFlag <= 0 || *linesFlag > paths.MaxLogTailLines {
		return daemonLogsOptions{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("--lines must be between 1 and %d", paths.MaxLogTailLines))
	}
	if *follow && jsonMode {
		return daemonLogsOptions{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "cannot combine --follow with --json (JSON mode emits a single snapshot; omit --json to stream JSONL lines)")
	}
	return daemonLogsOptions{lines: *linesFlag, follow: *follow}, false, nil
}

func runDaemonLogs(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	opts, shown, err := parseDaemonLogsFlags(args, jsonMode, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	logPath := paths.LogPath(home)
	lines, exists, err := readDaemonLogTail(logPath, opts.lines)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"path": logPath, "exists": exists, "lines": lines})
	}
	if err := writeDaemonLogLines(ioCfg.Stdout, logPath, lines, exists, opts.follow); err != nil {
		return err
	}
	if !opts.follow {
		return nil
	}
	return followDaemonLog(ctx, logPath, ioCfg.Stdout)
}

func readDaemonLogTail(logPath string, maxLines int) ([]string, bool, error) {
	lines, exists, err := paths.ReadLogTail(logPath, maxLines, paths.DefaultLogTailMaxBytes)
	if err != nil {
		if errors.Is(err, paths.ErrSymlink) {
			return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
		}
		return nil, false, foundation.NewError(foundation.ExitInternal, foundation.CategoryDaemon, err.Error()).WithCause(err)
	}
	if lines == nil {
		lines = []string{}
	}
	return lines, exists, nil
}

func writeDaemonLogLines(out io.Writer, logPath string, lines []string, exists, follow bool) error {
	if !exists && !follow {
		_, err := fmt.Fprintf(out, "No daemon log found at %s\n", logPath)
		return err
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(out, sanitizeTerm(line)); err != nil {
			return err
		}
	}
	return nil
}

type logFollower struct {
	path    string
	file    *os.File
	info    os.FileInfo
	offset  int64
	pending string
}

func followDaemonLog(ctx context.Context, logPath string, out io.Writer) error {
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fl := &logFollower{path: logPath}
	if err := fl.openAtEnd(); err != nil {
		return err
	}
	defer fl.close()

	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-sigCtx.Done():
			return nil
		case <-ticker.C:
			if err := fl.poll(out); err != nil {
				return err
			}
		}
	}
}

func (fl *logFollower) close() {
	if fl.file != nil {
		_ = fl.file.Close()
		fl.file = nil
	}
}

func (fl *logFollower) openAtEnd() error {
	if err := paths.RefuseSymlink(fl.path); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	f, err := os.Open(fl.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if info.IsDir() {
		_ = f.Close()
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("log path is a directory: %s", fl.path))
	}
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		_ = f.Close()
		return err
	}
	fl.file, fl.info, fl.offset = f, info, off
	return nil
}

func (fl *logFollower) poll(out io.Writer) error {
	statInfo, ok, err := fl.statCurrent()
	if err != nil || !ok {
		return err
	}
	if err := fl.reopenIfRotated(statInfo); err != nil {
		return err
	}
	if fl.file == nil || statInfo.Size() <= fl.offset {
		return nil
	}
	return fl.drainNewLines(out)
}

func (fl *logFollower) statCurrent() (os.FileInfo, bool, error) {
	if err := paths.RefuseSymlink(fl.path); err != nil {
		return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	info, err := os.Lstat(fl.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return info, true, nil
}

func (fl *logFollower) reopenIfRotated(statInfo os.FileInfo) error {
	if fl.file != nil && fl.info != nil && os.SameFile(fl.info, statInfo) && statInfo.Size() >= fl.offset {
		return nil
	}
	fl.close()
	nf, nfInfo, err := openFollowRegularFile(fl.path)
	if err != nil || nf == nil {
		return err
	}
	fl.file, fl.info, fl.offset, fl.pending = nf, nfInfo, 0, ""
	return nil
}

func openFollowRegularFile(path string) (*os.File, os.FileInfo, error) {
	nf, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	info, err := nf.Stat()
	if err != nil {
		_ = nf.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = nf.Close()
		return nil, nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("log path is a directory: %s", path))
	}
	return nf, info, nil
}

func (fl *logFollower) drainNewLines(out io.Writer) error {
	r := bufio.NewReader(fl.file)
	for {
		chunk, readErr := r.ReadString('\n')
		if err := fl.emitChunk(out, chunk); err != nil {
			return err
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func (fl *logFollower) emitChunk(out io.Writer, chunk string) error {
	if len(chunk) == 0 {
		return nil
	}
	fl.offset += int64(len(chunk))
	fl.pending += chunk
	if !strings.HasSuffix(fl.pending, "\n") {
		return nil
	}
	line := sanitizeTerm(strings.TrimRight(fl.pending, "\r\n"))
	fl.pending = ""
	_, err := fmt.Fprintln(out, line)
	return err
}
