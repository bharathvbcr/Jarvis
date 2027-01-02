package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestTopLevelHelpListsAllCommandsAndExitsZero(t *testing.T) {
	allCommands := []string{
		"doctor", "discover", "budget", "compile", "replay", "run", "drift", "browser-check",
		"trace replay", "verify", "catalog", "catalog sign", "catalog promote", "catalog history", "codegen", "memory export-overlay",
		"serve", "mcp", "gusset-check", "ops", "call", "logs", "voice",
	}
	if len(commandRegistry) != len(allCommands) {
		t.Fatalf("commandRegistry has %d commands, want %d", len(commandRegistry), len(allCommands))
	}

	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runArgs(args, strings.NewReader(""), &stdout, &stderr)
			if exitCode(err) != 0 {
				t.Fatalf("args=%v: exit %d (%v), want 0", args, exitCode(err), err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("args=%v: expected empty stdout, got %q", args, stdout.String())
			}
			out := stderr.String()
			for _, cmd := range allCommands {
				if !strings.Contains(out, cmd) {
					t.Errorf("top-level help missing command %q:\n%s", cmd, out)
				}
			}
		})
	}
}

func TestEveryCommandHelpIsScopedAndExitsZero(t *testing.T) {
	expectedFlags := map[string][]string{
		"doctor":                {"root", "config", "broker", "verifier", "bank", "provider", "require-gemini", "require-provider"},
		"budget":                {"root", "config"},
		"discover":              {"root", "config", "broker", "verifier", "bank", "inputs", "tenant", "pid", "task", "provider", "model", "base-url", "fixture", "contract", "resume-session", "mode", "live", "guide", "events", "yolo", "timeout", "gate-timeout", "export"},
		"compile":               {"root", "config", "capability", "register"},
		"replay":                {"root", "config", "broker", "verifier", "bank", "capability", "contract", "inputs", "tenant", "pid", "fault", "variant", "mode", "assisted", "assist-provider", "assist-model", "assist-base-url", "assist-fixture", "unattended", "tier", "events", "yolo", "timeout", "gate-timeout", "export"},
		"run":                   {"root", "config", "broker", "verifier", "bank", "tenant", "pid", "task", "inputs", "contract", "capability", "tier", "allow-discovery", "capability-id", "fault", "variant", "assisted", "unattended", "provider", "model", "base-url", "fixture", "approval-token", "threshold", "mode", "live", "guide", "events", "yolo", "timeout", "gate-timeout", "export"},
		"drift":                 {"root", "config", "broker", "verifier", "bank", "capability", "tenant", "pid"},
		"browser-check":         {"root", "config", "application", "url", "chrome"},
		"trace replay":          {"root", "config", "capability", "inputs", "trace", "table"},
		"verify":                {"root", "config", "verifier", "contract", "bundle", "run-id", "session-id", "epoch", "contract-sha256", "capability-sha256", "verifier-sha256", "policy-sha256", "artifacts-root", "allow-unlocked"},
		"catalog":               {"root", "config"},
		"catalog sign":          {"root", "config", "capability", "key", "key-id", "ttl", "out"},
		"catalog promote":       {"root", "config", "id", "revision", "approval-token", "approvers"},
		"catalog history":       {"root", "config", "id"},
		"codegen":               {"root", "config", "capability", "out"},
		"memory export-overlay": {"root", "config", "capability", "tenant", "out"},
		"serve":                 {"root", "config", "broker", "verifier", "bank", "qualify-bridge", "listen", "idle-exit", "mcp-listen", "mcp-token-file"},
		"mcp":                   {"root", "config", "broker", "verifier", "bank", "socket", "idle-exit", "yolo", "http", "token-file"},
		"gusset-check":          nil,
		"ops":                   {"root", "config", "timeout", "yolo"},
		"call":                  {"root", "config", "timeout", "yolo", "params"},
		"logs":                  {"path", "tail", "json"},
		"voice":                 {"root", "config", "mode", "live-endpoint", "live-model", "resume-handle", "stt-url", "stt-model", "stt-worker", "audio-in", "sample-rate", "timeout"},
	}

	for _, spec := range commandRegistry {
		t.Run(spec.name, func(t *testing.T) {
			wantList, ok := expectedFlags[spec.name]
			if !ok {
				t.Fatalf("missing expectedFlags entry for %q", spec.name)
			}
			// Verify exact set of registered flags on the command's FlagSet.
			fs, _ := buildFlagSet(spec)
			gotSet := map[string]bool{}
			fs.VisitAll(func(f *flag.Flag) { gotSet[f.Name] = true })
			if len(gotSet) != len(wantList) {
				t.Fatalf("%s registers %d flags (%v), want %d (%v)", spec.name, len(gotSet), gotSet, len(wantList), wantList)
			}
			for _, name := range wantList {
				if !gotSet[name] {
					t.Errorf("%s missing expected flag %q", spec.name, name)
				}
			}

			// Verify -h, --help, and `help <cmd>` all print identical scoped help and exit 0.
			invocations := [][]string{
				append(append([]string{}, spec.tokens...), "-h"),
				append(append([]string{}, spec.tokens...), "--help"),
				append([]string{"help"}, spec.tokens...),
			}
			var baseline string
			for i, argv := range invocations {
				var stdout, stderr bytes.Buffer
				err := runArgs(argv, strings.NewReader(""), &stdout, &stderr)
				if exitCode(err) != 0 {
					t.Fatalf("argv=%v: exit %d (%v), want 0", argv, exitCode(err), err)
				}
				if stdout.Len() != 0 {
					t.Fatalf("argv=%v: stdout not empty: %q", argv, stdout.String())
				}
				got := stderr.String()
				if !strings.Contains(got, "jarvis "+spec.name+":") {
					t.Errorf("argv=%v: help header missing command name:\n%s", argv, got)
				}
				for _, name := range wantList {
					if !strings.Contains(got, "-"+name) {
						t.Errorf("argv=%v: help output missing flag -%s:\n%s", argv, name, got)
					}
				}
				if gotSet["tenant"] && strings.Contains(got, "north or south") {
					t.Errorf("argv=%v: --tenant help still hardcodes north or south:\n%s", argv, got)
				}
				if i == 0 {
					baseline = got
				} else if got != baseline {
					t.Errorf("argv=%v help differed from %v:\ngot:\n%s\nwant:\n%s", argv, invocations[0], got, baseline)
				}
			}
		})
	}
}

func TestCommandFlagIsolationExitsUsage(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"doctor_bundle", []string{"doctor", "--bundle", "x"}},
		{"doctor_yolo", []string{"doctor", "--yolo"}},
		{"discover_unattended", []string{"discover", "--unattended"}},
		{"compile_tenant", []string{"compile", "--tenant", "north"}},
		{"replay_provider", []string{"replay", "--provider", "fixture"}},
		{"drift_fault", []string{"drift", "--fault", "none"}},
		{"trace_replay_bundle", []string{"trace", "replay", "--bundle", "x"}},
		{"verify_yolo", []string{"verify", "--yolo"}},
		{"catalog_yolo", []string{"catalog", "--yolo"}},
		{"catalog_sign_yolo", []string{"catalog", "sign", "--yolo"}},
		{"catalog_promote_yolo", []string{"catalog", "promote", "--yolo"}},
		{"catalog_history_yolo", []string{"catalog", "history", "--yolo"}},
		{"codegen_register", []string{"codegen", "--register"}},
		{"serve_yolo", []string{"serve", "--yolo"}},
		{"mcp_params", []string{"mcp", "--params", "{}"}},
		{"gusset_check_root", []string{"gusset-check", "--root", "."}},
		{"ops_params", []string{"ops", "--params", "{}"}},
		{"call_bundle", []string{"call", "--bundle", "x", "jarvis.catalog.list"}},
		{"call_after_op_bogus", []string{"call", "jarvis.catalog.list", "--bundle", "x"}},
		{"logs_root", []string{"logs", "--root", "."}},
		{"unknown_command", []string{"does-not-exist"}},
		{"unknown_help_topic", []string{"help", "does-not-exist"}},
		{"help_trace_without_replay", []string{"help", "trace"}},
		{"help_extra_topic", []string{"help", "catalog", "extra"}},
		{"replay_timeout_zero", []string{"replay", "--timeout", "0s"}},
		{"replay_timeout_zero_bare", []string{"replay", "--timeout", "0"}},
		{"replay_timeout_negative", []string{"replay", "--timeout", "-5s"}},
		{"discover_timeout_zero", []string{"discover", "--timeout", "0s"}},
		{"discover_timeout_negative", []string{"discover", "--timeout", "-1m"}},
		{"discover_live_and_guide", []string{"discover", "--live", "--guide"}},
		{"discover_mode_and_live", []string{"discover", "--mode", "dry_run", "--live"}},
		{"discover_unknown_mode", []string{"discover", "--mode", "live"}},
		{"run_live_and_guide", []string{"run", "--live", "--guide"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runArgs(tc.args, strings.NewReader(""), &stdout, &stderr)
			if exitCode(err) != exitUsage {
				t.Fatalf("args=%v: exit %d (%v), want %d", tc.args, exitCode(err), err, exitUsage)
			}
			if stdout.Len() != 0 {
				t.Fatalf("args=%v: expected empty stdout, got %q", tc.args, stdout.String())
			}
		})
	}
}

func TestServeHelpDoesNotCreateOrPruneDurableLogs(t *testing.T) {
	dir := logEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "jarvis.2026-01-01T000000Z.log")
	if err := os.WriteFile(stale, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * 24 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	for _, argv := range [][]string{{"serve", "--help"}, {"serve", "-h"}, {"help", "serve"}} {
		var stdout, stderr bytes.Buffer
		err := runArgs(argv, strings.NewReader(""), &stdout, &stderr)
		if exitCode(err) != 0 {
			t.Fatalf("argv=%v: exit %d (%v), want 0", argv, exitCode(err), err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("argv=%v: stdout not empty: %q", argv, stdout.String())
		}
		if !strings.Contains(stderr.String(), "jarvis serve:") {
			t.Fatalf("argv=%v: missing serve help:\n%s", argv, stderr.String())
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "jarvis.log")); !os.IsNotExist(err) {
		t.Fatalf("serve --help created live log file: %v", err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("serve --help pruned expired archive: %v", err)
	}
}

func TestCallPreservesFlagOrderingAndHelpAfterOp(t *testing.T) {
	root := t.TempDir()

	for name, args := range map[string][]string{
		"flags_after_op":  {"call", "jarvis.catalog.list", "--params", "{}", "--root", root},
		"flags_before_op": {"call", "--root", root, "jarvis.catalog.list", "--params", "{}"},
		"single_dash":     {"call", "-root", root, "jarvis.catalog.list", "-params", "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runArgs(args, strings.NewReader(""), &stdout, &stderr)
			if exitCode(err) != 0 {
				t.Fatalf("args=%v: exit %d (%v), stderr=%q", args, exitCode(err), err, stderr.String())
			}
			if r := envelopeOf(t, stdout.Bytes()); !r.OK {
				t.Fatalf("args=%v: call failed: %s", args, stdout.String())
			}
		})
	}

	// Help after positional OP also exits 0 with scoped help on stderr.
	var stdout, stderr bytes.Buffer
	err := runArgs([]string{"call", "jarvis.catalog.list", "--help"}, strings.NewReader(""), &stdout, &stderr)
	if exitCode(err) != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "-params") {
		t.Fatalf("call OP --help: exit=%d err=%v stdout=%q stderr=%q", exitCode(err), err, stdout.String(), stderr.String())
	}
}

func TestMemoryExportOverlayCommand(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmpRoot := t.TempDir()
	for _, rel := range []string{
		"policies/jarvis-bank.json",
		"profiles/north.json",
		"examples/balance.json",
	} {
		src, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tmpRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, src, 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := app.NewHintStore(tmpRoot)
	capRaw, err := os.ReadFile(filepath.Join(tmpRoot, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(capRaw)
	if err != nil {
		t.Fatal(err)
	}
	c := prog.Capability()
	key := app.HintKey{Application: c.Application, Tenant: "north", CapabilityID: c.ID, Revision: c.Revision, CapabilitySHA256: prog.Digest()}
	if _, err := store.Record(key, prog, app.PolicyDocument{}, app.HintUpdate{Verified: true, Rungs: map[string]int{"search": 0}, NativePaths: map[string][]uint32{"search": {0, 1}}}); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(tmpRoot, "exported-overlay.json")
	var stdout, stderr bytes.Buffer
	err = runArgs([]string{"memory", "export-overlay", "--root", tmpRoot, "--capability", "examples/balance.json", "--tenant", "north", "--out", outPath}, strings.NewReader(""), &stdout, &stderr)
	if exitCode(err) != 0 {
		t.Fatalf("memory export-overlay failed: exit=%d err=%v stderr=%s", exitCode(err), err, stderr.String())
	}
	exported, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.CompileWithOverlay(capRaw, exported); err != nil {
		t.Fatalf("CLI exported overlay failed CompileWithOverlay: %v", err)
	}
}
