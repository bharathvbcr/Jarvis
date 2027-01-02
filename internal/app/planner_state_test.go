package app

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestFilterPlannerStateHintsStripsConsentAndFocusMetadata(t *testing.T) {
	raw := map[string]any{
		"drive_consent":     true,
		"unattended":        true,
		"unattended_change": true,
		"ax_focus":          map[string]any{"pid": 123, "window": "Bank"},
		"focus_metadata":    "focused",
		"gate_focus":        true,
		"operator":          "agent",
		"yolo":              true,
		"locale":            "en-US",
		"nested": map[string]any{
			"Drive_Consent": true,
			"UNATTENDED":    true,
			"ax_focus":      "secret-focus",
			"safe_hint":     "compact-view",
		},
	}

	serialized := FormatPlannerStateHints(raw, func(s string) string { return redactWatched(s, nil) })
	for _, forbidden := range []string{
		"drive_consent",
		"Drive_Consent",
		"unattended",
		"UNATTENDED",
		"unattended_change",
		"ax_focus",
		"focus_metadata",
		"gate_focus",
		"operator",
		"yolo",
	} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("serialized planner state hints leaked %q: %s", forbidden, serialized)
		}
	}
	if !strings.Contains(serialized, `"locale":"en-US"`) {
		t.Fatalf("serialized planner state hints dropped benign locale: %s", serialized)
	}
	if !strings.Contains(serialized, `"safe_hint":"compact-view"`) {
		t.Fatalf("serialized planner state hints dropped benign nested hint: %s", serialized)
	}
}

func TestBuildDiscoveryPromptOmitsStrippedClientFlagsAndScrubsSecrets(t *testing.T) {
	prompt := buildDiscoveryPrompt(plannerPromptInput{
		Task:       "Check balance",
		ParamNames: []string{"member_id"},
		Mode:       computer.ModeDryRun,
		ClientState: map[string]any{
			"drive_consent": true,
			"unattended":    true,
			"ax_focus":      "hidden",
			"note":          "Authorization: Bearer supersecrettoken123456",
		},
		Clean: func(s string) string { return redactWatched(s, nil) },
	})
	for _, forbidden := range []string{"drive_consent", "unattended", "ax_focus", "supersecrettoken123456"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("discovery prompt leaked %q:\n%s", forbidden, prompt)
		}
	}
	if !strings.Contains(prompt, "[redacted]") {
		t.Fatalf("expected scrubbed secret in state hints:\n%s", prompt)
	}
	if !strings.Contains(prompt, "This is a dry run.") {
		t.Fatalf("expected mode prompt in discovery prompt:\n%s", prompt)
	}
}
