package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func makeTestPNG(t *testing.T, w, h int, c color.RGBA, patch *image.Rectangle, patchColor color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	if patch != nil {
		for y := patch.Min.Y; y < patch.Max.Y; y++ {
			for x := patch.Min.X; x < patch.Max.X; x++ {
				img.SetRGBA(x, y, patchColor)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestLumaGateDiscoveryObserveSkipsUnchangedPNGAndDetectsExcursion(t *testing.T) {
	gate := newLumaFrameGate()
	base64Frame1 := makeTestPNG(t, 256, 160, color.RGBA{100, 100, 100, 255}, nil, color.RGBA{})
	obs1 := computer.Observation{
		ID:       "obs-1",
		Epoch:    1,
		Complete: true,
		Surface:  computer.OSWindowSurface(computer.Window{Title: "Jarvis Bank — North Cooperative"}),
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   base64Frame1,
			Width:    256,
			Height:   160,
		},
	}

	// First observation must attach the full PNG image block.
	res1, diff1 := formatDiscoveryObservationResult(obs1, gate)
	if res1.IsError || !diff1.Changed {
		t.Fatalf("first capture unexpected: isErr=%v diff=%+v", res1.IsError, diff1)
	}
	if len(res1.Content) != 2 {
		t.Fatalf("first capture content blocks = %d, want 2 (text + image)", len(res1.Content))
	}
	if _, ok := res1.Content[1].(llm.ImageBlock); !ok {
		t.Fatalf("second block = %T, want llm.ImageBlock", res1.Content[1])
	}

	// Second identical observation must omit the PNG block and report unchanged status.
	obs2 := obs1
	obs2.ID = "obs-2"
	res2, diff2 := formatDiscoveryObservationResult(obs2, gate)
	if res2.IsError || diff2.Changed || diff2.DirtyCells != 0 {
		t.Fatalf("unchanged capture unexpected: isErr=%v diff=%+v", res2.IsError, diff2)
	}
	if len(res2.Content) != 1 {
		t.Fatalf("unchanged capture content blocks = %d, want 1 (text only, no PNG)", len(res2.Content))
	}
	txt, ok := res2.Content[0].(llm.TextBlock)
	if !ok || !strings.Contains(txt.Text, "frame_status=unchanged") || !strings.Contains(txt.Text, "dirty_cells=0") {
		t.Fatalf("unchanged payload missing status: %+v", res2.Content[0])
	}
	if gate.skipCount() != 1 {
		t.Fatalf("skipCount = %d, want 1", gate.skipCount())
	}

	// Pixel excursion > 6 triggers a fresh full PNG attachment with non-empty dirty bounds.
	patch := image.Rect(40, 20, 80, 50)
	obs3 := obs1
	obs3.ID = "obs-3"
	obs3.Screenshot.Base64 = makeTestPNG(t, 256, 160, color.RGBA{100, 100, 100, 255}, &patch, color.RGBA{140, 140, 140, 255})
	res3, diff3 := formatDiscoveryObservationResult(obs3, gate)
	if res3.IsError || !diff3.Changed || diff3.DirtyCells == 0 || diff3.DirtyBounds == nil {
		t.Fatalf("changed capture unexpected: isErr=%v diff=%+v", res3.IsError, diff3)
	}
	if len(res3.Content) != 2 {
		t.Fatalf("changed capture content blocks = %d, want 2 (text + image)", len(res3.Content))
	}
}

func TestAssistDeterministicFastPathZeroModelCallsAndAuditTrail(t *testing.T) {
	for _, targetName := range []string{"Back", "Dismiss"} {
		t.Run("unique_"+targetName, func(t *testing.T) {
			nodes := []computer.Node{
				{ID: "btn-1", Role: "button", Name: targetName, Enabled: true, Actions: []string{"press"}},
			}
			// Works even without Gemini credentials because no model call is needed!
			a, e, fake, _ := newAssistTestApp(t, false, nodes)
			var modelCalls atomic.Int32
			a.assistProvider = func() llm.Provider {
				modelCalls.Add(1)
				return &fakeAssistProvider{
					streamFn: func(_ context.Context, _ llm.Request) (llm.Stream, error) {
						modelCalls.Add(1)
						return nil, errors.New("model must not be called on deterministic fast path")
					},
				}
			}

			view, err := a.GetSince("run-1", 0)
			if err != nil {
				t.Fatal(err)
			}
			if !view.AssistanceReadiness.Eligible {
				t.Fatalf("expected fast-path eligible without Gemini key, got %+v", view.AssistanceReadiness)
			}

			start := time.Now()
			if err := a.Assist("run-1"); err != nil {
				t.Fatalf("Assist failed: %v", err)
			}
			waitForCondition(t, time.Second, "fast-path assist completion", func() bool {
				v, err := a.GetSince("run-1", 0)
				return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
			})
			elapsed := time.Since(start)
			if elapsed > 500*time.Millisecond {
				t.Fatalf("fast-path assist took %v, expected milliseconds", elapsed)
			}
			if modelCalls.Load() != 0 {
				t.Fatalf("modelCalls = %d, want 0", modelCalls.Load())
			}
			sent := fake.sentControls()
			if len(sent) != 1 || sent[0].Kind != "assisted_action" || sent[0].Action.TargetID != "btn-1" || sent[0].Action.Kind != "press" || sent[0].Action.Effect != "read" {
				t.Fatalf("unexpected sent controls: %+v", sent)
			}

			// Verify assistance.json records fast-path audit trail.
			raw, err := os.ReadFile(filepath.Join(e.view.EvidenceDir, "assistance.json"))
			if err != nil {
				t.Fatalf("read assistance.json: %v", err)
			}
			var ev AssistanceEvidence
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Fatalf("unmarshal assistance.json: %v", err)
			}
			if !ev.FastPath || ev.FastPathTarget != targetName || ev.ModelCalls != 0 || !ev.Admitted {
				t.Fatalf("unexpected assistance.json evidence: %+v", ev)
			}
		})
	}
}

func testBankPolicy() PolicyDocument {
	return PolicyDocument{
		SchemaVersion: 1,
		Application:   "jarvis-bank",
		Windows:       []string{"Jarvis Bank — North Cooperative"},
		EditableFields: []PolicySelector{
			{Role: "text_field", Name: "Member ID"},
		},
		ReadOnlyTargets: []PolicySelector{
			{Role: "button", Name: "Search"},
			{Role: "button", Name: "Back"},
			{Role: "button", Name: "Dismiss"},
			{Role: "button", Name: "Continue"},
			{Role: "text_field", Name: "Member ID"},
		},
		PermittedStepKinds: []string{"press", "click", "set_value", "type_text", "scroll", "extract", "wait", "branch", "conclude"},
		PermittedEffects:   []string{"read", "change"},
		UnattendedChange:   false,
	}
}

func TestInstantCommandMatcherPolicyEnforcementAndEscalation(t *testing.T) {
	policy, profile := testBankPolicy(), testBankBinding(t).Profile
	obs := &computer.Observation{
		Surface: computer.OSWindowSurface(computer.Window{Title: "Jarvis Bank — North Cooperative"}),
		Nodes: []computer.Node{
			{ID: "n1", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press", "click"}},
			{ID: "n2", Role: "button", Name: "Back", Enabled: true, Actions: []string{"press"}},
			{ID: "n3", Role: "button", Name: "Confirm creation", Enabled: true, Actions: []string{"press"}},
			{ID: "n4", Role: "button", Name: "Delete account", Enabled: true, Actions: []string{"press"}},
			{ID: "n5", Role: "text_field", Name: "Member ID", Enabled: true, Editable: true, Actions: []string{"set_value"}},
		},
	}
	inputs := map[string]workflow.Value{
		"member_id": {Type: "string", Text: "M-1001"},
	}

	// Allowed deterministic commands execute without LLM.
	allowed := []struct {
		cmd      string
		wantKind string
		wantName string
	}{
		{"press Search", "press", "Search"},
		{"click button Search", "click", "Search"},
		{"Back", "press", "Back"},
		{"type member_id into Member ID", "set_value", "Member ID"},
		{"fill Member ID with member_id", "set_value", "Member ID"},
		{"scroll down 4 in Search", "scroll", "Search"},
		{"scroll up in search", "scroll", "Search"},
	}
	for _, tc := range allowed {
		match, audit, ok := matchInstantCommand(tc.cmd, obs, profile, policy, inputs)
		if !ok || !audit.Matched {
			t.Fatalf("command %q declined (%s), want match", tc.cmd, audit.DeclineReason)
		}
		if match.StepArgs.Kind != tc.wantKind || match.Target != tc.wantName {
			t.Fatalf("command %q -> kind=%q target=%q, want kind=%q target=%q", tc.cmd, match.StepArgs.Kind, match.Target, tc.wantKind, tc.wantName)
		}
	}

	// Policy guardrails: disallowed target, unattended change, unknown parameter,
	// disallowed window, and multi-step commands MUST decline and escalate.
	declined := []struct {
		name   string
		cmd    string
		obs    *computer.Observation
		reason string
	}{
		{"scroll without a control", "scroll down 4", obs, "scroll_requires_target"},
		{"scroll in a disallowed control", "scroll up in Delete account", obs, "policy_unattended_change_denied"},
		// Any control that is not reviewed as read-only is a change.
		{"disallowed button", "press Delete account", obs, "policy_unattended_change_denied"},
		{"unattended change forbidden", "press Confirm creation", obs, "policy_unattended_change_denied"},
		{"unknown parameter literal", "type secret123 into Member ID", obs, "unknown_input_parameter"},
		{"multi-step instruction", "press Search then press Back", obs, "multi_step_command"},
		{"unmatched complex task", "Look up member balance and publish capability", obs, "grammar_no_match"},
		{
			"disallowed window",
			"press Search",
			&computer.Observation{Surface: computer.OSWindowSurface(computer.Window{Title: "Untrusted Window"}), Nodes: obs.Nodes},
			"policy_window_denied",
		},
		{
			"ambiguous duplicate button",
			"press Search",
			&computer.Observation{
				Surface: obs.Surface,
				Nodes: []computer.Node{
					{ID: "a", Role: "button", Name: "Search", Enabled: true},
					{ID: "b", Role: "button", Name: "Search", Enabled: true},
				},
			},
			"target_ambiguous:Search",
		},
	}
	for _, tc := range declined {
		t.Run(tc.name, func(t *testing.T) {
			_, audit, ok := matchInstantCommand(tc.cmd, tc.obs, profile, policy, inputs)
			if ok {
				t.Fatalf("command %q unexpectedly matched; audit=%+v", tc.cmd, audit)
			}
			if audit.DeclineReason != tc.reason {
				t.Fatalf("command %q decline_reason = %q, want %q", tc.cmd, audit.DeclineReason, tc.reason)
			}
		})
	}
}

type mockDecideBackend struct {
	name    string
	reading DeciderReading
	value   string
	err     error
}

func (m mockDecideBackend) Name() string          { return m.name }
func (m mockDecideBackend) Provider() string      { return m.name }
func (m mockDecideBackend) Model() string         { return m.name }
func (m mockDecideBackend) PriceRevision() string { return localPriceRevision }
func (m mockDecideBackend) Decide(_ context.Context, _ DeciderQuestion) (DeciderBackendResult, error) {
	if m.err != nil {
		return DeciderBackendResult{}, m.err
	}
	return DeciderBackendResult{Reading: DeciderSlotReading{Reading: m.reading, Value: m.value}}, nil
}

func TestSplitDeciderRoutesStepDoneAndTargetWithFallbackAndRule7(t *testing.T) {
	policy := testBankPolicy()
	obs := computer.Observation{
		Surface: computer.OSWindowSurface(computer.Window{Title: "Jarvis Bank — North Cooperative"}),
		Nodes: []computer.Node{
			{ID: "n1", Role: "button", Name: "Search", Enabled: true},
			{ID: "n2", Role: "button", Name: "Back", Enabled: true},
			// Disallowed by policy — must NEVER appear in the decide option set (Rule 7).
			{ID: "n3", Role: "button", Name: "Confirm creation", Enabled: true},
		},
	}

	// 1. Fast backend answers step_done cleanly.
	rFast := NewDeciderRouter(mockDecideBackend{name: "lappi", reading: DeciderAnswered, value: "done"})
	sd := newSplitDecider(rFast, nil)
	out := sd.ask(context.Background(), "Search member", []splitQuestion{{Kind: decisionStepDone, Prompt: "Done?", Observation: &obs}})[0]
	if !out.is("done") || out.Audit.Fallback || out.Audit.Backend != "lappi" {
		t.Fatalf("unexpected step_done outcome: %+v", out)
	}

	// 2. Multiple-choice target routing selects from policy-approved options only.
	rRoute := NewDeciderRouter(mockDecideBackend{name: "jev", reading: DeciderAnswered, value: "Search"})
	sdRoute := newSplitDecider(rRoute, nil)
	target, decided, audit := sdRoute.routeTarget(context.Background(), "Search member", obs, policy)
	if !decided || target != "Search" || audit.Fallback || audit.Backend != "jev" {
		t.Fatalf("unexpected routeTarget: target=%q decided=%v audit=%+v", target, decided, audit)
	}

	// 3. Rule 7: if a backend tries to return a policy-excluded target ("Confirm creation"),
	// Router sanitizes it to Failed and SplitDecider falls back to gemini-3.8-flash.
	rRogue := NewDeciderRouter(mockDecideBackend{name: "rogue", reading: DeciderAnswered, value: "Confirm creation"})
	sdRogue := newSplitDecider(rRogue, nil)
	target, decided, audit = sdRogue.routeTarget(context.Background(), "Confirm", obs, policy)
	if decided || target != "" || !audit.Fallback || audit.Reading != string(DeciderFailed) {
		t.Fatalf("Rule 7 violation not caught: target=%q decided=%v audit=%+v", target, decided, audit)
	}

	// 4. Abstained, Refused, Failed, and Unavailable all trigger automatic fallback.
	for _, tc := range []struct {
		name    string
		backend mockDecideBackend
	}{
		{"abstained", mockDecideBackend{name: "lappi", reading: DeciderAbstained}},
		{"refused", mockDecideBackend{name: "lappi", reading: DeciderRefused}},
		{"failed", mockDecideBackend{name: "lappi", reading: DeciderFailed}},
		{"unavailable", mockDecideBackend{name: "lappi", err: errors.New("socket timeout")}},
	} {
		t.Run("fallback_"+tc.name, func(t *testing.T) {
			s := newSplitDecider(NewDeciderRouter(tc.backend), nil)
			res := s.ask(context.Background(), "Search member", []splitQuestion{{Kind: decisionStepDone, Prompt: "Done?", Observation: &obs}})[0]
			if res.Decided || !res.Audit.Fallback {
				t.Fatalf("expected fallback for %s, got %+v", tc.name, res)
			}
		})
	}
}
