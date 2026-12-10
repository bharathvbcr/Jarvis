package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func execCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	err = executeCLI(context.Background(), cliIO{
		stdin:  strings.NewReader(""),
		stdout: &outBuf,
		stderr: &errBuf,
	}, args)
	return outBuf.String(), errBuf.String(), err
}

func TestHelpExitsZeroAndWritesOnlyToStderr(t *testing.T) {
	cases := [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"doctor", "--help"},
		{"discover", "--help"},
		{"compile", "--help"},
		{"replay", "--help"},
		{"drift", "--help"},
		{"trace", "--help"},
		{"trace", "replay", "--help"},
		{"verify", "--help"},
		{"catalog", "--help"},
		{"codegen", "--help"},
		{"serve", "--help"},
		{"gusset-check", "--help"},
		{"ops", "--help"},
		{"call", "--help"},
		{"logs", "--help"},
		{"logs", "-h"},
		{"help", "trace", "replay"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			stdout, stderr, err := execCLI(t, args...)
			if err != nil {
				t.Fatalf("args %v returned error: %v (stderr=%q)", args, err, stderr)
			}
			if stdout != "" {
				t.Fatalf("args %v leaked help to stdout: %q", args, stdout)
			}
			if !strings.Contains(stderr, "Usage:") {
				t.Fatalf("args %v did not print usage to stderr: %q", args, stderr)
			}
		})
	}
}

func TestTraceHelpAndTraceReplayFlagsAreScoped(t *testing.T) {
	stdout, stderr, err := execCLI(t, "trace", "--help")
	if err != nil || stdout != "" {
		t.Fatalf("trace --help: err=%v stdout=%q", err, stdout)
	}
	if !strings.Contains(stderr, "replay") {
		t.Fatalf("trace --help does not list replay:\n%s", stderr)
	}

	stdout, stderr, err = execCLI(t, "trace", "replay", "--help")
	if err != nil || stdout != "" {
		t.Fatalf("trace replay --help: err=%v stdout=%q", err, stdout)
	}
	for _, want := range []string{"--root", "--capability", "--trace", "--inputs"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("trace replay --help missing %s:\n%s", want, stderr)
		}
	}
	for _, unwanted := range []string{"--broker", "--verifier", "--bank", "--yolo", "--events", "--bundle", "--task", "--out", "--register", "--params", "--tail"} {
		if strings.Contains(stderr, unwanted) {
			t.Errorf("trace replay --help exposes unrelated flag %s:\n%s", unwanted, stderr)
		}
	}
}

func TestFlagIsolationRejectsUnrelatedFlagsWithExitUsage(t *testing.T) {
	cases := [][]string{
		{"catalog", "--yolo"},
		{"catalog", "--capability", "examples/balance.json"},
		{"ops", "--params", "{}"},
		{"trace", "replay", "--broker", "/bin/true"},
		{"verify", "--yolo"},
		{"compile", "--tenant", "north"},
		{"codegen", "--register"},
		{"logs", "--yolo"},
		{"serve", "--yolo"},
		{"doctor", "--events"},
		{"gusset-check", "--yolo"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			stdout, _, err := execCLI(t, args...)
			if exitCode(err) != exitUsage {
				t.Fatalf("args %v: exit=%d (%v), want %d", args, exitCode(err), err, exitUsage)
			}
			if stdout != "" {
				t.Fatalf("args %v wrote to stdout: %q", args, stdout)
			}
		})
	}
}

func TestCallSupportsInterspersedFlags(t *testing.T) {
	root := t.TempDir()
	cases := [][]string{
		{"call", "--root", root, "jarvis.catalog.list", "--params", "{}"},
		{"call", "jarvis.catalog.list", "--root", root, "--params", "{}"},
		{"call", "--params", "{}", "--root", root, "jarvis.catalog.list"},
	}
	for _, args := range cases {
		stdout, stderr, err := execCLI(t, args...)
		if err != nil {
			t.Fatalf("args %v failed: %v (stderr=%q)", args, err, stderr)
		}
		if r := envelopeOf(t, []byte(stdout)); !r.OK {
			t.Fatalf("args %v not ok: %q", args, stdout)
		}
	}
}

func TestShellCompletionGeneration(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			stdout, stderr, err := execCLI(t, "completion", shell)
			if err != nil {
				t.Fatalf("completion %s failed: %v", shell, err)
			}
			if stdout != "" {
				t.Fatalf("completion %s wrote to stdout when SetOut is stderr: %q", shell, stdout)
			}
			if !strings.Contains(stderr, "jarvis") {
				t.Fatalf("completion %s produced unexpected output: %q", shell, stderr)
			}
		})
	}
}
