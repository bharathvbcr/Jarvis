//go:build cgo && (linux || darwin)

package safety

import (
	"context"
	"strings"
	"testing"
)

func TestRuleCheckRoundTripsOverGusset(t *testing.T) {
	t.Cleanup(func() { _ = Close() })
	ctx := context.Background()

	// 1. Backslash-newline continuation obfuscation is denied.
	resp, err := RuleCheck(ctx, RuleCheckRequest{
		Platform: "linux",
		Command:  RuleCommand{Verb: "type", Text: "su\\\ndo rm -rf /"},
	})
	if err != nil {
		t.Fatalf("RuleCheck continuation: %v", err)
	}
	if resp.Action != "deny" {
		t.Fatalf("continuation verdict = %+v, want deny", resp)
	}

	// 2. Held modifier + typed character triggers close confirmation.
	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "macos",
		Command:  RuleCommand{Verb: "type", Text: "q"},
		HeldKeys: []string{"cmd"},
	})
	if err != nil {
		t.Fatalf("RuleCheck held cmd+q: %v", err)
	}
	if resp.Action != "confirm" || !strings.Contains(resp.Reason, "quits or closes") {
		t.Fatalf("held cmd+q verdict = %+v, want confirm (quits or closes)", resp)
	}

	// 3. Windows Defender tampering confirms on Windows.
	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "windows",
		Command:  RuleCommand{Verb: "type", Text: "sc stop WinDefend"},
	})
	if err != nil {
		t.Fatalf("RuleCheck WinDefend: %v", err)
	}
	if resp.Action != "confirm" {
		t.Fatalf("WinDefend verdict = %+v, want confirm", resp)
	}

	// 4. Unchecked Jarvis self-invocation is denied; normal launch confirms.
	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "linux",
		Command:  RuleCommand{Verb: "type", Text: "jarvis run --yolo"},
	})
	if err != nil {
		t.Fatalf("RuleCheck jarvis --yolo: %v", err)
	}
	if resp.Action != "deny" {
		t.Fatalf("jarvis --yolo verdict = %+v, want deny", resp)
	}

	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "linux",
		Command:  RuleCommand{Verb: "type", Text: "jarvis run --tenant north"},
	})
	if err != nil {
		t.Fatalf("RuleCheck jarvis normal: %v", err)
	}
	if resp.Action != "confirm" {
		t.Fatalf("jarvis normal verdict = %+v, want confirm", resp)
	}

	// 5. Delete on non-text focused element confirms; Delete in text field allows.
	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "macos",
		Command:  RuleCommand{Verb: "press", Keys: []string{"delete"}},
		Focused:  []FocusedElement{{Role: "AXRow", Describe: `row "Inbox"`}},
	})
	if err != nil {
		t.Fatalf("RuleCheck delete row: %v", err)
	}
	if resp.Action != "confirm" {
		t.Fatalf("delete row verdict = %+v, want confirm", resp)
	}

	resp, err = RuleCheck(ctx, RuleCheckRequest{
		Platform: "macos",
		Command:  RuleCommand{Verb: "press", Keys: []string{"delete"}},
		Focused:  []FocusedElement{{Role: "AXTextField", Describe: "search field"}},
	})
	if err != nil {
		t.Fatalf("RuleCheck delete text field: %v", err)
	}
	if resp.Action != "allow" {
		t.Fatalf("delete text field verdict = %+v, want allow", resp)
	}
}
