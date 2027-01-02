package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeModeDesktop struct {
	stubDesktop
	observeCalls     int
	observeModeCalls []computer.ObservationMode
	semanticObs      computer.Observation
	bracketedObs     computer.Observation
	forceSemantic    bool
}

func (d *fakeModeDesktop) Observe(_ context.Context, _ computer.Session) (computer.Observation, error) {
	d.observeCalls++
	return d.bracketedObs, nil
}

func (d *fakeModeDesktop) ObserveMode(_ context.Context, _ computer.Session, mode computer.ObservationMode) (computer.Observation, error) {
	d.observeModeCalls = append(d.observeModeCalls, mode)
	if d.forceSemantic || mode == computer.ObservationModeSemantic {
		return d.semanticObs, nil
	}
	return d.bracketedObs, nil
}

func discoveryModeFixture(t *testing.T) (computer.Session, computer.PrivacyPolicy, computer.Observation, computer.Observation) {
	t.Helper()
	window := computer.Window{PID: 7, ID: 9, Title: "Jarvis Bank", Bounds: computer.Bounds{Width: 100, Height: 80}}
	session := computer.Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: window, Surface: computer.OSWindowSurface(window)}
	privacy := bankPrivacy(PolicyDocument{
		SensitiveTargets: []PolicySelector{{Role: "text_field", Name: "Member ID"}},
	}, map[string]workflow.Value{"member_id": {Type: "string", Text: "secret-member-42"}})
	privacy.PID, privacy.WindowID = window.PID, window.ID

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 80))); err != nil {
		t.Fatal(err)
	}
	secret := "secret-member-42"
	nodes := []computer.Node{
		{ID: "n1", Role: "text_field", Name: "Member ID", Value: &secret, Bounds: &computer.Bounds{X: 10, Y: 10, Width: 20, Height: 10}},
		{ID: "n2", Role: "button", Name: "Search", Enabled: true, Bounds: &computer.Bounds{X: 40, Y: 10, Width: 30, Height: 12}},
	}
	semanticObs := computer.Observation{
		ID:       "obs-semantic",
		Epoch:    1,
		Complete: true,
		Mode:     computer.ObservationModeSemantic,
		Surface:  computer.OSWindowSurface(window),
		Nodes:    nodes,
	}
	bracketedObs := computer.Observation{
		ID:       "obs-bracketed",
		Epoch:    1,
		Complete: true,
		Mode:     computer.ObservationModeBracketed,
		Surface:  computer.OSWindowSurface(window),
		Nodes:    nodes,
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   base64.StdEncoding.EncodeToString(buf.Bytes()),
			Width:    100,
			Height:   80,
		},
	}
	return session, privacy, semanticObs, bracketedObs
}

func TestObserveWithAXWakeupSemanticAndBracketedModes(t *testing.T) {
	session, privacy, semanticObs, bracketedObs := discoveryModeFixture(t)

	t.Run("default_and_semantic_use_semantic_mode_and_sanitize", func(t *testing.T) {
		desktop := &fakeModeDesktop{semanticObs: semanticObs, bracketedObs: bracketedObs}
		got, err := observeWithAXWakeup(context.Background(), desktop, session, privacy, nil, "")
		if err != nil {
			t.Fatalf("observeWithAXWakeup semantic default failed: %v", err)
		}
		if desktop.observeCalls != 0 {
			t.Fatalf("legacy Observe called %d times, want 0", desktop.observeCalls)
		}
		if len(desktop.observeModeCalls) != 1 || desktop.observeModeCalls[0] != computer.ObservationModeSemantic {
			t.Fatalf("ObserveMode calls = %v, want [semantic]", desktop.observeModeCalls)
		}
		if got.Screenshot != nil || got.Mode != computer.ObservationModeSemantic {
			t.Fatalf("got semantic observation = mode %q screenshot=%v", got.Mode, got.Screenshot != nil)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "secret-member-42") {
			t.Fatal("sensitive value was not scrubbed by computer.Sanitize")
		}
	})

	t.Run("bracketed_mode_captures_pixels", func(t *testing.T) {
		desktop := &fakeModeDesktop{semanticObs: semanticObs, bracketedObs: bracketedObs}
		got, err := observeWithAXWakeup(context.Background(), desktop, session, privacy, nil, computer.ObservationModeBracketed)
		if err != nil {
			t.Fatalf("observeWithAXWakeup bracketed failed: %v", err)
		}
		if len(desktop.observeModeCalls) != 1 || desktop.observeModeCalls[0] != computer.ObservationModeBracketed {
			t.Fatalf("ObserveMode calls = %v, want [bracketed]", desktop.observeModeCalls)
		}
		if got.Screenshot == nil || got.Screenshot.Base64 == "" {
			t.Fatal("bracketed observation missing screenshot pixels")
		}
	})

	t.Run("bracketed_request_fails_closed_on_semantic_response", func(t *testing.T) {
		desktop := &fakeModeDesktop{semanticObs: semanticObs, bracketedObs: bracketedObs, forceSemantic: true}
		if _, err := observeWithAXWakeup(context.Background(), desktop, session, privacy, nil, computer.ObservationModeBracketed); err == nil {
			t.Fatal("accepted semantic observation for explicit bracketed request")
		}
	})

	t.Run("legacy_observer_falls_back_to_Observe", func(t *testing.T) {
		called := false
		legacy := observerFunc(func(_ context.Context, _ computer.Session) (computer.Observation, error) {
			called = true
			return bracketedObs, nil
		})
		got, err := observeWithAXWakeup(context.Background(), legacy, session, privacy, nil, computer.ObservationModeSemantic)
		if err != nil {
			t.Fatalf("legacy observer failed: %v", err)
		}
		if !called || got.ID != bracketedObs.ID {
			t.Fatalf("legacy fallback did not run: called=%v id=%q", called, got.ID)
		}
	})
}

func TestDiscoveryExecutorCaptureSemanticDefaultAndVisualFallback(t *testing.T) {
	session, privacy, semanticObs, bracketedObs := discoveryModeFixture(t)
	desktop := &fakeModeDesktop{semanticObs: semanticObs, bracketedObs: bracketedObs}
	exec := &discoveryExecutor{
		desktop:   desktop,
		session:   session,
		privacy:   privacy,
		clocks:    &discoveryClocks{},
		clean:     privacy.Scrub,
		entry:     &runEntry{},
		record:    func(computer.Record) error { return nil },
		frameGate: newLumaFrameGate(),
		wakeup:    NewAXWakeup(),
	}

	// AX-only capture defaults to semantic mode with nil screenshot.
	axObs, err := exec.observe(context.Background())
	if err != nil {
		t.Fatalf("exec.observe failed: %v", err)
	}
	if axObs.Screenshot != nil || axObs.Mode != computer.ObservationModeSemantic {
		t.Fatalf("exec.observe = mode %q screenshot=%v, want semantic without screenshot", axObs.Mode, axObs.Screenshot != nil)
	}

	// desktop_observe without visual flag uses semantic mode and omits ImageBlock.
	semRes := exec.execute(context.Background(), "desktop_observe", json.RawMessage(`{}`))
	if semRes.IsError {
		t.Fatalf("semantic desktop_observe returned error: %s", semRes.Text)
	}
	hasImage := false
	for _, blk := range semRes.Content {
		if _, ok := blk.(llm.ImageBlock); ok {
			hasImage = true
		}
	}
	if hasImage {
		t.Fatal("semantic desktop_observe unexpectedly included an ImageBlock")
	}

	// desktop_observe with visual=true falls back to bracketed mode and returns ImageBlock pixels.
	visRes := exec.execute(context.Background(), "desktop_observe", json.RawMessage(`{"visual":true}`))
	if visRes.IsError {
		t.Fatalf("visual desktop_observe returned error: %s", visRes.Text)
	}
	hasImage = false
	for _, blk := range visRes.Content {
		if img, ok := blk.(llm.ImageBlock); ok && len(img.Data) > 0 {
			hasImage = true
		}
	}
	if !hasImage {
		t.Fatalf("visual desktop_observe missing ImageBlock: %+v", visRes.Content)
	}

	wantModes := []computer.ObservationMode{
		computer.ObservationModeSemantic,
		computer.ObservationModeSemantic,
		computer.ObservationModeBracketed,
	}
	if len(desktop.observeModeCalls) != len(wantModes) {
		t.Fatalf("ObserveMode calls = %v, want %v", desktop.observeModeCalls, wantModes)
	}
	for i, want := range wantModes {
		if desktop.observeModeCalls[i] != want {
			t.Fatalf("ObserveMode call %d = %q, want %q", i, desktop.observeModeCalls[i], want)
		}
	}
	if desktop.observeCalls != 0 {
		t.Fatalf("legacy Observe called %d times, want 0", desktop.observeCalls)
	}
}
