package app

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type staleGussetClaim struct {
	name    string
	pattern *regexp.Regexp
	reason  string
}

var (
	staleGussetRules = []staleGussetClaim{
		{
			name:    "policy_engine_gusset",
			pattern: regexp.MustCompile(`(?i)\bpolicy\s+engine\s*\(\s*gusset\s*\)`),
			reason:  "Gusset is the Go-Rust FFI runtime hardening layer, not a policy engine",
		},
		{
			name:    "gusset_policy_engine",
			pattern: regexp.MustCompile(`(?i)\bgusset\s+policy\s+engine\b`),
			reason:  "Gusset is the Go-Rust FFI runtime hardening layer, not a policy engine",
		},
		{
			name:    "in_process_policy_engine",
			pattern: regexp.MustCompile(`(?i)\b(?:in-process|embedded)\s+(?:rust\s+)?policy\s+engine\b`),
			reason:  "live policy decisions run in pure Go fnmatch, not an in-process Rust policy engine",
		},
		{
			name:    "policy_decisions_on_gusset",
			pattern: regexp.MustCompile(`(?i)\bpolicy\s+(?:decisions|gates)[^\n.]*(?:run\s+on\s+it|decide\s+through\s+it|on\s+an\s+in-process\s+rust\s+engine)`),
			reason:  "live policy decisions run in pure Go fnmatch on every platform",
		},
		{
			name:    "engine_unavailable",
			pattern: regexp.MustCompile(`(?i)\b(?:path|command)\.engine_unavailable\b`),
			reason:  "production policy gates run in Go fnmatch and do not return path/command.engine_unavailable",
		},
		{
			name:    "policy_engine_status_or_label",
			pattern: regexp.MustCompile(`(?i)(?:"Policy Engine"|policy\s+engine\s+(?:status|self-test))`),
			reason:  "diagnostics and workbench rows should label Gusset as the FFI runtime, not a policy engine",
		},
	}

	// gussetGuardedFiles lists current docs and diagnostic/CLI/UI sources.
	// Historical records in CHANGELOG.md and specs/ are intentionally excluded.
	gussetGuardedFiles = []string{
		"README.md",
		"docs/architecture.md",
		"docs/development.md",
		"REPORT.md",
		"internal/app/doctor.go",
		"internal/app/app.go",
		"cmd/jarvis/commands.go",
		"cmd/dev/main.go",
		"desktop/crates/workbench/src/app.rs",
	}
)

func checkNoStaleGussetClaims(path, content string) []string {
	var findings []string
	for _, rule := range staleGussetRules {
		if loc := rule.pattern.FindString(content); loc != "" {
			findings = append(findings, path+": stale Gusset claim ("+rule.name+") matched "+loc+" — "+rule.reason)
		}
	}
	return findings
}

// TestDocsAndDiagnosticsContainNoStaleGussetPolicyClaims guards Jarvis docs,
// diagnostics, CLI help, dev build comments, and workbench UI sources against
// stale claims that Gusset is an in-process policy engine or runs live policy
// matching.
func TestDocsAndDiagnosticsContainNoStaleGussetPolicyClaims(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	for _, relPath := range gussetGuardedFiles {
		raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(relPath)))
		if err != nil {
			t.Fatalf("read %s: %v", relPath, err)
		}
		for _, finding := range checkNoStaleGussetClaims(relPath, string(raw)) {
			t.Error(finding)
		}
	}

	t.Run("catches_drifted_prose_and_diagnostics", func(t *testing.T) {
		drifted := strings.Join([]string{
			`Label: "Policy engine (gusset)"`,
			`Gusset Policy Engine in the approval path.`,
			`In-process policy engine self-test passed.`,
			`Manvi's policy gates make every pattern decision on an in-process Rust engine.`,
			`Deny under path.engine_unavailable when unavailable.`,
			`checklist_row(ui, "Policy Engine", &detail, badge, tone);`,
		}, "\n")
		got := checkNoStaleGussetClaims("synthetic.txt", drifted)
		joined := strings.Join(got, "\n")
		for _, want := range []string{
			"policy_engine_gusset",
			"gusset_policy_engine",
			"in_process_policy_engine",
			"policy_decisions_on_gusset",
			"engine_unavailable",
			"policy_engine_status_or_label",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("expected rule %q to fire on synthetic drifted input, got: %v", want, got)
			}
		}
	})
}
