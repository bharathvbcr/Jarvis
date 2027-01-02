package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// defaultWindowsQualifyArgs returns the canonical 40-run balance qualification
// arguments when no explicit qualify flags were supplied to `dev qualify-windows`.
func defaultWindowsQualifyArgs(args []string) []string {
	if len(args) > 0 {
		return args
	}
	return []string{"--n", "20", "--tenants", "north,south", "--scenario", "balance"}
}

func resolveWindowsBrokerArg(root string, args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--broker" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(args[i], "--broker="); ok {
			return v
		}
	}
	return filepath.Join(root, "build", "manvi-desktop.exe")
}

type windowsProbeReport struct {
	Platform      string `json:"platform"`
	Accessibility struct {
		Backend string `json:"backend"`
		State   string `json:"state"`
	} `json:"accessibility"`
	ScreenCapture struct {
		Backend string `json:"backend"`
		State   string `json:"state"`
	} `json:"screen_capture"`
	ExternalInput struct {
		Implementation string `json:"implementation"`
		State          string `json:"state"`
		Continuous     bool   `json:"continuous"`
	} `json:"external_input"`
}

// validateWindowsProbeOutput checks that the Windows desktop broker probe
// reports an interactive Windows UIA + WGC/GDI + external-input environment
// before starting a qualification campaign.
func validateWindowsProbeOutput(raw []byte) (windowsProbeReport, error) {
	var probe windowsProbeReport
	if err := json.Unmarshal(raw, &probe); err != nil {
		return probe, fmt.Errorf("parse windows broker probe JSON: %w", err)
	}
	if probe.Platform != "windows" {
		return probe, fmt.Errorf("expected platform=windows from broker probe, got %q", probe.Platform)
	}
	if probe.Accessibility.Backend != "uia" || probe.Accessibility.State != "available" {
		return probe, fmt.Errorf(
			"Windows UI Automation unavailable (backend=%q state=%q)",
			probe.Accessibility.Backend,
			probe.Accessibility.State,
		)
	}
	if probe.ScreenCapture.Backend != "wgc_d3d11" && probe.ScreenCapture.Backend != "gdi_print_window" {
		return probe, fmt.Errorf("unexpected Windows capture backend %q", probe.ScreenCapture.Backend)
	}
	if probe.ExternalInput.State != "available" {
		return probe, fmt.Errorf(
			"Windows external-input guard unavailable (implementation=%q state=%q)",
			probe.ExternalInput.Implementation,
			probe.ExternalInput.State,
		)
	}
	return probe, nil
}

// runQualifyWindows validates the interactive Windows desktop session via the
// built `manvi-desktop.exe` broker probe and runs `cmd/qualify` across the
// requested balance or fault campaign (`denial`, `overlay`, `missing-control`,
// `duplicate-control`).
func runQualifyWindows(ctx context.Context, root string, qualifyArgs []string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("qualify-windows requires Windows (current OS: %s)", runtime.GOOS)
	}

	args := defaultWindowsQualifyArgs(qualifyArgs)
	brokerPath := resolveWindowsBrokerArg(root, args)
	info, err := os.Stat(brokerPath)
	if err != nil || info.IsDir() {
		return fmt.Errorf("windows desktop broker not found at %s (run `go run ./cmd/dev build --engine=false` first)", brokerPath)
	}

	probeCmd := exec.CommandContext(ctx, brokerPath, "probe")
	probeCmd.Dir = root
	probeOut, probeErr := probeCmd.CombinedOutput()
	fmt.Fprintf(os.Stderr, "qualify-windows probe: %s\n", strings.TrimSpace(string(probeOut)))
	if probeErr != nil {
		return fmt.Errorf("broker probe failed: %w", probeErr)
	}
	probe, err := validateWindowsProbeOutput(probeOut)
	if err != nil {
		return fmt.Errorf("interactive Windows desktop preflight failed: %w", err)
	}
	if !probe.ExternalInput.Continuous {
		fmt.Fprintf(
			os.Stderr,
			"qualify-windows warning: external_input guard running in fallback mode (%s); low-level hook not active\n",
			probe.ExternalInput.Implementation,
		)
	}

	runtimeDir, err := os.MkdirTemp("", "jarvis-windows-qualify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runtimeDir)

	// Built and run directly rather than through `go run` so an interrupt
	// reaches cmd/qualify directly and lets its bounded cleanup complete.
	qualify := filepath.Join(runtimeDir, "qualify.exe")
	build := newCommand(ctx, nil, root, "go", "build", "-o", qualify, "./cmd/qualify")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("build cmd/qualify: %w", err)
	}
	cmd := exec.CommandContext(ctx, qualify, args...)
	cmd.Dir = root
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return errors.New("qualify process not started")
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 20 * time.Second
	return cmd.Run()
}
