package main

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/durablelog"
	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/spf13/cobra"
)

// The durable log covers `jarvis serve` only. serve runs under a host (the
// Rust workbench, an agent's stdio client) that discards or never reads its
// stderr; every other command runs in a terminal and keeps writing there.
// internal/app's `.local/inputs/serve.log` is a separate, project-local audit
// trail of inputs operations and is unchanged (docs/logs.md).
const (
	logAppDir       = "Jarvis"
	logStem         = "jarvis"
	logDirEnv       = "JARVIS_LOG_DIR"
	logDisableEnv   = "JARVIS_FILE_LOG"
	logLevelEnv     = "JARVIS_LOG_LEVEL"
	logFlushTimeout = 2 * time.Second
	// stderrDrainWait bounds how long restoring stderr waits for the copier;
	// a child that inherited the pipe's write end would otherwise hold it.
	stderrDrainWait = 2 * time.Second
)

// drainGussetLogs is what serve calls on exit to keep the engine's worker
// respawns and caught panics; a variable so a cgo-off test can stand in.
var drainGussetLogs = gussetcheck.DrainLogs

// durableLogOptions is Jarvis's configuration of the shared package. Only the
// long-lived serve mode prunes.
func durableLogOptions(mode string) durablelog.Options {
	// Captured now: serve swaps os.Stderr for the mirror pipe, and a failure
	// of the log must not be reported into the log.
	realStderr := os.Stderr
	o := durablelog.Options{
		AppDir:     logAppDir,
		Stem:       logStem,
		OwnedStems: []string{logStem},
		DirEnv:     logDirEnv, DisableEnv: logDisableEnv, LevelEnv: logLevelEnv,
		Product: "jarvis", Mode: mode, Version: buildVersion(),
		// The first write failure goes to the real stderr, not the log.
		OnError: func(err error) { fmt.Fprintf(realStderr, "jarvis %s: durable log: %v\n", mode, err) },
	}
	o.Prune = mode == "serve"
	return o
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

// openDurableLog never returns nil. A configuration error is said once on the
// real stderr and the returned logger is disabled.
func openDurableLog(mode string) *durablelog.Logger {
	lg, err := durablelog.Open(durableLogOptions(mode))
	if err != nil {
		fmt.Fprintf(os.Stderr, "jarvis %s: %v\n", mode, err)
	}
	return lg
}

// startServeLog opens the serve log and mirrors os.Stderr into it. The
// returned func ends the session: it records err (or a recovered panic) as the
// outcome, restores stderr and flushes, and returns err unchanged. It is called before flag
// parsing and app.New so a bad root or broker is logged too.
func startServeLog(args []string) func(error, any) error {
	lg := openDurableLog("serve")
	restore := mirrorStderr(lg.StderrWriter("stderr"))
	lg.Slog().Info("starting", "args", strings.Join(args, " "))
	return func(err error, panicked any) error {
		restore()
		if panicked != nil {
			lg.Slog().Error("serve panicked", "panic", fmt.Sprint(panicked), "stack", string(debug.Stack()))
			lg.SetOutcome("panic")
		} else if err != nil {
			code := exitFailed
			var exit *exitError
			if errors.As(err, &exit) {
				code = exit.code
			}
			if msg := err.Error(); msg != "" {
				lg.Slog().Error("serve failed", "err", msg)
			}
			lg.SetOutcome(fmt.Sprintf("exit %d", code))
		}
		ctx, cancel := context.WithTimeout(context.Background(), logFlushTimeout)
		defer cancel()
		lg.Close(ctx)
		return err
	}
}

// mirrorStderr copies everything written to os.Stderr into mirror as well as
// to the real stderr, until the returned func is called. os.Stderr is swapped
// for a pipe because the writers are not all Jarvis's: Manvi's serve loop
// prints its internal-defect report straight to os.Stderr. The real stderr is
// written first, so what a host sees is what it saw before, and a failing
// mirror changes nothing. Go runtime fatals and cgo code write to file
// descriptor 2 directly and are not captured.
func mirrorStderr(mirror io.Writer) (restore func()) {
	real := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return func() {}
	}
	os.Stderr = w
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				_, _ = real.Write(buf[:n])
				_, _ = mirror.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	return func() {
		os.Stderr = real
		_ = w.Close()
		select {
		case <-done:
		case <-time.After(stderrDrainWait):
		}
		_ = r.Close()
	}
}

const logsLong = `Inspect where jarvis serve writes its durable log. Only reads; never prunes.

Directory: JARVIS_LOG_DIR (absolute), else ~/Library/Logs/Jarvis on macOS,
%LOCALAPPDATA%\Jarvis\logs on Windows, else $XDG_STATE_HOME/jarvis/logs or
~/.local/state/jarvis/logs. JARVIS_FILE_LOG=0 turns the log off;
JARVIS_LOG_LEVEL=debug adds detail.`

type logsRetention struct {
	Days         int   `json:"days"`
	MaxDirBytes  int64 `json:"max_dir_bytes"`
	MaxFileBytes int64 `json:"max_file_bytes"`
}

type logsTail struct {
	Stem  string   `json:"stem"`
	Lines []string `json:"lines"`
}

// logsReport is the `jarvis logs --json` object.
type logsReport struct {
	Dir       string                `json:"dir"`
	Enabled   bool                  `json:"enabled"`
	Retention logsRetention         `json:"retention"`
	Files     []durablelog.FileInfo `json:"files"`
	Tail      *logsTail             `json:"tail,omitempty"`
}

func defaultRetention() logsRetention {
	return logsRetention{Days: durablelog.DefaultRetentionDays, MaxDirBytes: durablelog.DefaultMaxDirBytes, MaxFileBytes: durablelog.DefaultMaxFileBytes}
}

// newLogsCmd builds the `jarvis logs` Cobra command. It only reads: it never prunes.
func newLogsCmd(streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		pathOnly bool
		asJSON   bool
		tail     int
	)
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Inspect where jarvis serve writes its durable log",
		Long:  logsLong,
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			if tail < 0 {
				return &exitError{code: exitUsage, err: fmt.Errorf("logs: --tail must be >= 0 (got %d)", tail)}
			}
			return runLogs(pathOnly, asJSON, tail, streams.stdout)
		}),
	}
	cmd.Flags().BoolVar(&pathOnly, "path", false, "print only the log directory")
	cmd.Flags().IntVar(&tail, "tail", 0, "print the last N lines (newest archive + live file)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "one JSON object on stdout")
	return cmd
}

// logsCommand runs `jarvis logs` through the Cobra command tree; kept as a
// helper for unit tests.
func logsCommand(args []string, stdout, stderr io.Writer) error {
	return executeCLI(context.Background(), cliIO{stdin: strings.NewReader(""), stdout: stdout, stderr: stderr}, append([]string{"logs"}, args...))
}

func runLogs(pathOnly, asJSON bool, tail int, stdout io.Writer) error {
	opts := durableLogOptions("serve")
	dir, err := durablelog.ResolveDir(opts)
	if err != nil {
		return fmt.Errorf("logs: %w", err)
	}
	if pathOnly {
		if asJSON {
			return emitLogsJSON(stdout, struct {
				Dir string `json:"dir"`
			}{dir})
		}
		_, err = fmt.Fprintln(stdout, dir)
		return err
	}
	all, err := durablelog.List(dir)
	if err != nil {
		return fmt.Errorf("logs: %w", err)
	}
	rep := logsReport{Dir: dir, Enabled: !durablelog.Disabled(opts), Files: []durablelog.FileInfo{}, Retention: defaultRetention()}
	for _, f := range all {
		if f.Stem == logStem {
			rep.Files = append(rep.Files, f)
		}
	}
	if tail > 0 {
		lines, err := durablelog.Tail(dir, logStem, tail)
		if err != nil {
			return fmt.Errorf("logs: %w", err)
		}
		if lines == nil {
			lines = []string{}
		}
		rep.Tail = &logsTail{Stem: logStem, Lines: lines}
	}
	if asJSON {
		return emitLogsJSON(stdout, rep)
	}
	fmt.Fprintf(stdout, "dir: %s\n", dir)
	if !rep.Enabled {
		fmt.Fprintf(stdout, "file logging is off (%s)\n", logDisableEnv)
	}
	fmt.Fprintf(stdout, "retention: %d days, %d MiB per directory, rotate at %d MiB or at the UTC day change\n",
		rep.Retention.Days, rep.Retention.MaxDirBytes>>20, rep.Retention.MaxFileBytes>>20)
	if len(rep.Files) == 0 {
		fmt.Fprintln(stdout, "files: none")
	}
	for _, f := range rep.Files {
		fmt.Fprintf(stdout, "%10d  %s  %s\n", f.Bytes, f.Modified.Format(time.RFC3339), f.Name)
	}
	if rep.Tail != nil {
		for _, l := range rep.Tail.Lines {
			fmt.Fprintln(stdout, l)
		}
	}
	return nil
}

func emitLogsJSON(w io.Writer, v any) error {
	b, err := jsonv2.Marshal(v, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("logs: %w", err)
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// logStatus is what `jarvis doctor` reports about the serve log.
type logStatus struct {
	Dir           string `json:"dir"`
	Enabled       bool   `json:"enabled"`
	RetentionDays int    `json:"retention_days"`
	MaxDirBytes   int64  `json:"max_dir_bytes"`
	Error         string `json:"error,omitempty"`
}

func currentLogStatus() logStatus {
	opts := durableLogOptions("serve")
	s := logStatus{Enabled: !durablelog.Disabled(opts), RetentionDays: durablelog.DefaultRetentionDays, MaxDirBytes: durablelog.DefaultMaxDirBytes}
	dir, err := durablelog.ResolveDir(opts)
	if err != nil {
		s.Enabled = false
		s.Error = err.Error()
		return s
	}
	s.Dir = dir
	return s
}

// doctorReport is `jarvis doctor`'s output: the app's Diagnostic, which the
// jarvis.doctor operation also returns and so is left unchanged, plus the log.
type doctorReport struct {
	app.Diagnostic
	Log logStatus `json:"log"`
}
