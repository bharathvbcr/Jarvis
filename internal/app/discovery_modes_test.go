package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestDiscoveryRefusesAnUnknownMode(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	for _, mode := range []computer.SessionMode{"bogus", "live"} {
		if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", Provider: DiscoveryProviderFixture, Mode: mode}); err == nil || !strings.Contains(err.Error(), "unsupported execution mode") {
			t.Fatalf("mode %q: %v", mode, err)
		}
	}
	if err := (TaskRunRequest{Task: "x", Mode: "live"}).validate(); err == nil {
		t.Fatal("a task accepted an unknown mode")
	}
	if err := (TaskRunRequest{Task: "x", Mode: computer.ModeDryRun, ApprovalTokenPath: "t.json"}).validate(); err == nil {
		t.Fatal("a dry run accepted an approval token, which would promote the capability")
	}
}

func diagnosticDiscoveryApp(t *testing.T, title string) *App {
	t.Helper()
	a, _ := diagnosticApp(t, title)
	profilePath := filepath.Join(a.cfg.Root, "profiles", "north.json")
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	var profile Profile
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	profile.Parameters = []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	updated, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestDiscoverDefaultsToDryRunWithV2SixClockJournal(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	opLog := filepath.Join(t.TempDir(), "ops.log")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)

	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "north",
		Task:     "Look up the member balance and publish bank.balance.",
		Inputs:   map[string]workflow.Value{"member_id": {Type: "string", Text: "synthetic-private-member"}},
		PID:      1,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if v.Error != "" {
		t.Fatalf("dry-run discovery failed: %s", v.Error)
	}
	if v.DiscoveryProgress == nil {
		t.Fatal("DiscoveryProgress missing")
	}
	if v.DiscoveryProgress.Mode != computer.ModeDryRun {
		t.Fatalf("DiscoveryProgress.Mode = %q, want %q", v.DiscoveryProgress.Mode, computer.ModeDryRun)
	}
	if v.DiscoveryProgress.Clocks.Samples == 0 {
		t.Fatalf("expected six-clock samples > 0, got %+v", v.DiscoveryProgress.Clocks)
	}

	// Verify zero mutating broker ops were dispatched during default dry-run.
	opsRaw, err := os.ReadFile(opLog)
	if err != nil {
		t.Fatalf("read broker op log: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(opsRaw)), "\n") {
		if line == "act" || line == "human_act" || line == "approve" {
			t.Fatalf("dry-run discovery dispatched mutating broker op %q", line)
		}
	}

	// Verify events.jsonl has 0600 permissions, passes v2 journal verification,
	// replays into an aligned six-clock table, and leaks zero watched inputs.
	eventsPath := filepath.Join(v.EvidenceDir, "events.jsonl")
	t.Run("owner only", func(t *testing.T) { requireOwnerOnly(t, eventsPath) })
	ver, err := evidence.VerifyJournalFile(eventsPath)
	if err != nil {
		t.Fatalf("VerifyJournalFile failed: %v", err)
	}
	if ver.SchemaVersion != computer.RecordSchemaV2 || ver.TimingCount == 0 {
		t.Fatalf("unexpected journal verification: %+v", ver)
	}
	rawEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawEvents), "synthetic-private-member") {
		t.Fatal("watched input leaked into v2 events.jsonl")
	}
	replayed, err := trace.ReplayEventsJSONL(nil, rawEvents, nil)
	if err != nil {
		t.Fatalf("ReplayEventsJSONL failed: %v", err)
	}
	if len(replayed.Timings) == 0 || !strings.Contains(replayed.TimingTable, "OBS(ms)") || !strings.Contains(replayed.TimingTable, "dry_run") {
		t.Fatalf("expected aligned six-clock table for dry-run, got:\n%s", replayed.TimingTable)
	}
}

func TestGuideModeBlocksMutatingVerbsAndScrubsOverlayLabels(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	opLog := filepath.Join(t.TempDir(), "ops.log")
	overlayLog := filepath.Join(t.TempDir(), "overlays.log")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlayLog)

	// Verify privacy scrubbing on v2 journal timing records and overlay commands directly.
	scrubber := credentials.NewScrubber()
	secretKey := "AIzaSySecretDemoKey1234567890abcdef"
	watched := []string{"synthetic-private-member", secretKey}
	clean := func(text string) string {
		return redactWatched(scrubber.Clean(text), watched)
	}

	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	journal.setScrubber(clean)
	timing := &computer.ActionTiming{
		ObservationMS: 10, TransportMS: 1, InferenceMS: 20, DispatchMS: 2,
		AppResponseMS: 0, FeedbackMS: 1, LineMS: 34, TotalMS: 35,
		Action: "overlay_callout", Mode: string(computer.ModeGuide),
		Label: "Enter synthetic-private-member using " + secretKey,
	}
	if _, _, err := journal.append(computer.Record{
		Kind:     "guide_overlay",
		Stage:    "guide_overlay",
		ActionID: "run:overlay_01",
		Actor:    "discovery",
		Epoch:    1,
		Timing:   timing,
	}, 1); err != nil {
		t.Fatal(err)
	}
	if err := journal.file.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "synthetic-private-member") || strings.Contains(string(raw), secretKey) {
		t.Fatalf("privacy leak in v2 journal timing record: %s", raw)
	}
	if _, err := evidence.VerifyJournalBytes(raw); err != nil {
		t.Fatalf("scrubbed v2 journal failed verification: %v", err)
	}

	// Verify guide mode discovery blocks mutating steps from fixture transcript
	// and never dispatches mutating broker ops.
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "north",
		Task:     "Guide the operator to check balance.",
		Inputs:   map[string]workflow.Value{"member_id": {Type: "string", Text: "synthetic-private-member"}},
		PID:      1,
		Provider: DiscoveryProviderFixture,
		Mode:     computer.ModeGuide,
	})
	if err != nil {
		t.Fatalf("Discover --guide failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if v.DiscoveryProgress == nil || v.DiscoveryProgress.Mode != computer.ModeGuide {
		t.Fatalf("expected guide mode in DiscoveryProgress, got %+v", v.DiscoveryProgress)
	}
	foundBlocked := false
	for _, rec := range v.Records {
		if rec.Kind == "guide_verb_blocked" {
			foundBlocked = true
			break
		}
	}
	if !foundBlocked {
		t.Fatal("expected guide_verb_blocked record when mutating step was attempted in guide mode")
	}
	opsRaw, err := os.ReadFile(opLog)
	if err != nil {
		t.Fatalf("read broker op log: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(opsRaw)), "\n") {
		if line == "act" || line == "human_act" || line == "approve" {
			t.Fatalf("guide mode dispatched mutating broker op %q", line)
		}
	}

	// Verify ShowOverlay sends scrubbed label and receives click_through + focus_preserved.
	client, err := a.broker()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := client.AttachGuide(ctx, "guide-overlay-test", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := computer.OverlayCommand{
		ActionID: "guide:1",
		Verb:     computer.OverlayCallout,
		Bounds:   &computer.Bounds{X: 10, Y: 10, Width: 30, Height: 10},
		Label:    "Fill synthetic-private-member with " + secretKey,
	}.Scrub(clean)
	receipt, err := client.ShowOverlay(ctx, sess, cmd)
	if err != nil {
		t.Fatalf("ShowOverlay failed: %v", err)
	}
	if !receipt.Rendered || !receipt.ClickThrough || !receipt.FocusPreserved {
		t.Fatalf("unexpected overlay receipt: %+v", receipt)
	}
	ovRaw, err := os.ReadFile(overlayLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ovRaw), "synthetic-private-member") || strings.Contains(string(ovRaw), secretKey) {
		t.Fatalf("privacy leak in overlay payload sent to broker: %s", ovRaw)
	}
	var decoded computer.OverlayCommand
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(ovRaw))), &decoded); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded.Label, "[redacted]") {
		t.Fatalf("expected redacted label in overlay payload, got %q", decoded.Label)
	}
}

// A dry run of every path leaves its plan beside the evidence, and nothing in
// the catalog, the task memory or the broker's action log.
func TestDryRunDiscoveryWritesAPlanAndPublishesNothing(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	for name, tc := range map[string]struct {
		task  string
		calls []scriptedCall
		id    string
	}{
		"plan":              {"Find the balance", []scriptedCall{{"desktop_plan_execute", `{"steps":[` + readBalanceStep + `]}`}, {"capability_publish", publishBalance}}, "browser.found"},
		"reused capability": {"Find the balance", []scriptedCall{{"capability_invoke", `{"id":"browser.known"}`}, {"capability_publish", publishBalance}}, "browser.found"},
		"catalog route":     {"run browser.known", nil, "browser.known"},
	} {
		t.Run(name, func(t *testing.T) {
			opLog := filepath.Join(t.TempDir(), "ops.log")
			t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)
			a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
			approvedBalance(t, a)
			req := TaskRunRequest{Tenant: "browser-portal", Task: tc.task, PID: 1, SemanticThreshold: 1}
			var res TaskRunResult
			var err error
			if tc.calls != nil {
				req.Provider, req.Fixture = DiscoveryProviderFixture, writeTranscript(t, root, tc.calls...)
				res, err = a.RunTask(context.Background(), req)
			} else {
				res.RunID, err = a.Discover(DiscoveryRequest{Tenant: req.Tenant, Task: req.Task, PID: 1})
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			view, err := a.Wait(ctx, res.RunID)
			if err != nil || view.Error != "" || view.Mode != computer.ModeDryRun || view.Report != nil {
				t.Fatalf("view mode=%q error=%q report=%+v (%v)", view.Mode, view.Error, view.Report, err)
			}
			if tc.calls != nil && res.Mode != computer.ModeDryRun {
				t.Fatalf("the task result hides that nothing ran: %+v", res)
			}
			planned, err := a.Compile(filepath.Join(view.EvidenceDir, plannedCapabilityFile))
			if err != nil || planned.Capability().ID != tc.id {
				t.Fatalf("plan: %v", err)
			}
			entries, err := a.Catalog().List()
			if err != nil || len(entries) != 1 {
				t.Fatalf("catalog holds %d entries (%v)", len(entries), err)
			}
			if mem, err := a.taskMemory.Entries(); err != nil || len(mem) != 0 {
				t.Fatalf("a dry run was remembered: %+v (%v)", mem, err)
			}
			var meta struct {
				Mode      string `json:"mode"`
				Live      bool   `json:"live"`
				Published bool   `json:"published"`
			}
			raw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "discovery.json"))
			if err != nil || json.Unmarshal(raw, &meta) != nil || meta.Mode != "dry_run" || meta.Live || meta.Published {
				t.Fatalf("discovery.json = %s (%v)", raw, err)
			}
			ops, err := os.ReadFile(opLog)
			if err != nil || strings.Contains(string(ops), "act\n") || strings.Contains(string(ops), "approve") {
				t.Fatalf("broker ops: %s (%v)", ops, err)
			}
		})
	}
}

func TestGuideDiscoveryDrawsOverlaysAndPublishesNothing(t *testing.T) {
	overlayLog := filepath.Join(t.TempDir(), "overlays.log")
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlayLog)
	a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
	id, err := a.Discover(DiscoveryRequest{Tenant: "browser-portal", Task: "Show me the balance", PID: 1, Mode: computer.ModeGuide, Provider: DiscoveryProviderFixture, Fixture: writeTranscript(t, root,
		scriptedCall{"desktop_guide_overlay", `{"verb":"highlight","bounds":{"x":1,"y":1,"width":5,"height":5},"label":"here"}`},
		scriptedCall{"desktop_step", readBalanceStep},
		scriptedCall{"capability_publish", publishBalance})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil || view.Error != "" {
		t.Fatalf("error=%q (%v)", view.Error, err)
	}
	if raw, err := os.ReadFile(overlayLog); err != nil || !strings.Contains(string(raw), `"highlight"`) {
		t.Fatalf("overlay log = %s (%v)", raw, err)
	}
	if entries, err := a.Catalog().List(); err != nil || len(entries) != 0 {
		t.Fatalf("guide mode published %+v (%v)", entries, err)
	}
	kinds := map[string]bool{}
	for _, r := range view.Records {
		kinds[r.Kind] = true
	}
	if !kinds["guide_overlay"] || !kinds["action_timing"] || view.DiscoveryProgress.Clocks.Samples == 0 {
		t.Fatalf("records %v, clocks %+v", kinds, view.DiscoveryProgress.Clocks)
	}
}

func writeSSEToolCalls(w http.ResponseWriter, turn int, calls ...scriptedCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	type fn struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type tc struct {
		Index int    `json:"index"`
		ID    string `json:"id"`
		Type  string `json:"type"`
		Func  fn     `json:"function"`
	}
	for i, c := range calls {
		chunk := map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"tool_calls": []tc{{
						Index: i,
						ID:    fmt.Sprintf("call_%d_%d", turn, i+1),
						Type:  "function",
						Func:  fn{Name: c.name, Arguments: c.arguments},
					}},
				},
			}},
		}
		raw, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", raw)
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func writeSSEText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := map[string]any{
		"choices": []map[string]any{{
			"delta":         map[string]any{"content": text},
			"finish_reason": "stop",
		}},
	}
	raw, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func TestDiscoveryModeSwitchDryRunToDriveDropsDryRunStepsAndPublishes(t *testing.T) {
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	useVerifier(t, a, passingVerifier(t))
	a.credentials.Set("ollama", credentials.NewSecret("local", "test"))

	var mu sync.Mutex
	turn := 0
	var turn2Body, turn3Body, turn5Body string
	turn2Arrived := make(chan struct{})
	releaseTurn2 := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "Answer a multiple-choice question") {
			writeSSEText(w, "{}")
			return
		}
		mu.Lock()
		turn++
		cur := turn
		switch cur {
		case 2:
			turn2Body = string(body)
		case 3:
			turn3Body = string(body)
		case 5:
			turn5Body = string(body)
		}
		mu.Unlock()
		switch cur {
		case 1:
			writeSSEToolCalls(w, cur,
				scriptedCall{"desktop_step", readBalanceStep},
				scriptedCall{"desktop_guide_overlay", `{"verb":"highlight","bounds":{"x":1,"y":1,"width":5,"height":5},"label":"ignored"}`},
			)
		case 2:
			close(turn2Arrived)
			<-releaseTurn2
			writeSSEToolCalls(w, cur, scriptedCall{"desktop_observe", `{}`})
		case 3:
			writeSSEToolCalls(w, cur, scriptedCall{"desktop_step", readBalanceStep})
		case 4:
			writeSSEToolCalls(w, cur, scriptedCall{"capability_publish", publishBalance})
		default:
			writeSSEText(w, "done")
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "browser-portal",
		Task:     "Find the balance",
		PID:      1,
		Mode:     computer.ModeDryRun,
		Provider: "ollama:qwen2.5-vl:7b",
		BaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}

	select {
	case <-turn2Arrived:
	case <-ctx.Done():
		t.Fatal("timed out waiting for turn 2")
	}

	// Non-mode session RPCs must still reject discovery run IDs cleanly.
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "observe"}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("StepSession on discovery run: got %v, want unknown session", err)
	}
	if _, err := a.GetSession(SessionGetRequest{SessionID: id}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("GetSession on discovery run: got %v, want unknown session", err)
	}
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: id}); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("CloseSession on discovery run: got %v, want unknown session", err)
	}

	// Non-yolo agent must still be refused drive mode via jarvis.session.mode.
	agentClient := sessionClient(t, a.AgentModule(AgentModeDefault))
	if resp := agentClient("jarvis.session.mode", SessionModeRequest{SessionID: id, Mode: computer.ModeDrive, Epoch: 1}); resp.OK || resp.Error.Code != ErrAgentRefused {
		t.Fatalf("non-yolo agent switched discovery to drive: %+v", resp)
	}

	// Stale epoch must be rejected with ErrStaleSessionEpoch.
	if _, err := a.SwitchSessionMode(ctx, SessionModeRequest{SessionID: id, Mode: computer.ModeDrive, Epoch: 99}); !errors.Is(err, ErrStaleSessionEpoch) {
		t.Fatalf("stale epoch: got %v, want ErrStaleSessionEpoch", err)
	}

	// Switch discovery run from dry_run -> drive through the unified jarvis.session.mode RPC.
	personClient := sessionClient(t, a)
	resp := personClient("jarvis.session.mode", SessionModeRequest{
		SessionID: id,
		Mode:      computer.ModeDrive,
		Epoch:     1,
		Reason:    "escalate to live",
	})
	if !resp.OK {
		t.Fatalf("jarvis.session.mode failed: %+v", resp.Error)
	}
	var modeRes SessionStepResult
	if err := json.Unmarshal(resp.Result, &modeRes); err != nil {
		t.Fatalf("unmarshal mode result: %v", err)
	}
	if modeRes.Session.SessionID != id || modeRes.Session.Mode != computer.ModeDrive || modeRes.Session.Epoch != 2 || modeRes.Session.DroppedActions != 1 || modeRes.Session.LastStep != "mode" {
		t.Fatalf("unexpected mode result: %+v", modeRes.Session)
	}
	if len(modeRes.Events) != 1 || modeRes.Events[0].Type != "mode_changed" || modeRes.Events[0].Epoch != 2 || modeRes.Events[0].Mode != computer.ModeDrive {
		t.Fatalf("unexpected mode events: %+v", modeRes.Events)
	}

	midView, err := a.Get(id)
	if err != nil {
		t.Fatalf("Get mid-run failed: %v", err)
	}
	if midView.Mode != computer.ModeDrive || midView.State.Epoch != 2 || midView.DiscoveryProgress == nil || midView.DiscoveryProgress.Mode != computer.ModeDrive {
		t.Fatalf("mid-run view not updated: mode=%q epoch=%d progress=%+v", midView.Mode, midView.State.Epoch, midView.DiscoveryProgress)
	}

	close(releaseTurn2)

	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if view.Error != "" {
		mu.Lock()
		t5 := turn5Body
		mu.Unlock()
		t.Fatalf("discovery failed: %s (turn5=%s)", view.Error, t5)
	}
	if view.Mode != computer.ModeDrive || view.DiscoveryProgress == nil || view.DiscoveryProgress.Mode != computer.ModeDrive {
		t.Fatalf("final view mode=%q progress=%+v, want drive", view.Mode, view.DiscoveryProgress)
	}

	mu.Lock()
	gotTurn2, gotTurn3 := turn2Body, turn3Body
	mu.Unlock()
	if !strings.Contains(gotTurn2, "desktop_guide_overlay is available in guide mode only") {
		t.Fatalf("turn 2 did not receive guide-only error for desktop_guide_overlay: %s", gotTurn2)
	}
	if !strings.Contains(gotTurn3, "Session mode changed from dry_run to drive (epoch 2)") || !strings.Contains(gotTurn3, "1 unexecuted dry-run step(s) were dropped") {
		t.Fatalf("turn 3 did not receive mode-change planner notice: %s", gotTurn3)
	}

	// Verify session_mode transition was journaled and passes hash verification.
	eventsPath := filepath.Join(view.EvidenceDir, "events.jsonl")
	rawEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.VerifyJournalBytes(rawEvents); err != nil {
		t.Fatalf("journal verification failed: %v", err)
	}
	if !strings.Contains(string(rawEvents), `"kind":"session_mode"`) || !strings.Contains(string(rawEvents), `"stage":"drive"`) {
		t.Fatalf("events.jsonl missing session_mode record: %s", rawEvents)
	}

	// Mixed-mode run that acted in drive must write discovery.json with mode=drive and NO mode.json sidecar.
	var meta struct {
		Mode      string `json:"mode"`
		Live      bool   `json:"live"`
		Published bool   `json:"published"`
	}
	metaRaw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "discovery.json"))
	if err != nil || json.Unmarshal(metaRaw, &meta) != nil || meta.Mode != "drive" || !meta.Live || !meta.Published {
		t.Fatalf("discovery.json = %s (%v)", metaRaw, err)
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "mode.json")); !os.IsNotExist(err) {
		t.Fatalf("mode.json should not be written for a discovery run that acted in drive mode: %v", err)
	}

	// Published capability must contain only the live-executed step, not the dropped dry-run step.
	entries, err := a.Catalog().List()
	if err != nil || len(entries) != 1 || entries[0].ID != "browser.found" {
		t.Fatalf("catalog entries = %+v (%v)", entries, err)
	}
	compiled, err := a.Compile(entries[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	// 1 extract step + 1 auto-appended conclude step = 2 steps (not 3).
	if len(compiled.Capability().Steps) != 2 {
		t.Fatalf("published capability has %d steps (expected 2 after dropping dry-run step): %+v", len(compiled.Capability().Steps), compiled.Capability().Steps)
	}
}

func TestDiscoveryModeSwitchDryRunToGuideEnablesOverlayAndWritesSidecar(t *testing.T) {
	overlayLog := filepath.Join(t.TempDir(), "overlays.log")
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlayLog)
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	a.credentials.Set("ollama", credentials.NewSecret("local", "test"))

	var mu sync.Mutex
	turn := 0
	turn2Arrived := make(chan struct{})
	releaseTurn2 := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		turn++
		cur := turn
		mu.Unlock()
		switch cur {
		case 1:
			writeSSEToolCalls(w, cur, scriptedCall{"desktop_observe", `{}`})
		case 2:
			close(turn2Arrived)
			<-releaseTurn2
			writeSSEToolCalls(w, cur, scriptedCall{"desktop_guide_overlay", `{"verb":"highlight","bounds":{"x":1,"y":1,"width":5,"height":5},"label":"point here"}`})
		default:
			writeSSEText(w, "done")
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "browser-portal",
		Task:     "Guide me to balance",
		PID:      1,
		Mode:     computer.ModeDryRun,
		Provider: "ollama:qwen2.5-vl:7b",
		BaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}

	select {
	case <-turn2Arrived:
	case <-ctx.Done():
		t.Fatal("timed out waiting for turn 2")
	}

	modeRes, err := a.SwitchSessionMode(ctx, SessionModeRequest{
		SessionID: id,
		Mode:      computer.ModeGuide,
		Epoch:     1,
		Reason:    "switch to guide",
	})
	if err != nil {
		t.Fatalf("SwitchSessionMode to guide failed: %v", err)
	}
	if modeRes.Session.Mode != computer.ModeGuide || modeRes.Session.Epoch != 2 {
		t.Fatalf("unexpected mode result: %+v", modeRes.Session)
	}

	close(releaseTurn2)

	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if view.Error != "" {
		t.Fatalf("discovery failed: %s", view.Error)
	}
	if view.Mode != computer.ModeGuide || view.DiscoveryProgress == nil || view.DiscoveryProgress.Mode != computer.ModeGuide {
		t.Fatalf("final view mode=%q progress=%+v, want guide", view.Mode, view.DiscoveryProgress)
	}
	if raw, err := os.ReadFile(overlayLog); err != nil || !strings.Contains(string(raw), `"highlight"`) {
		t.Fatalf("overlay log = %s (%v)", raw, err)
	}
	var meta struct {
		Mode      string `json:"mode"`
		Live      bool   `json:"live"`
		Published bool   `json:"published"`
	}
	metaRaw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "discovery.json"))
	if err != nil || json.Unmarshal(metaRaw, &meta) != nil || meta.Mode != "guide" || meta.Live || meta.Published {
		t.Fatalf("discovery.json = %s (%v)", metaRaw, err)
	}
	sidecar, err := os.ReadFile(filepath.Join(view.EvidenceDir, "mode.json"))
	if err != nil || !strings.Contains(string(sidecar), `"guide"`) || !strings.Contains(string(sidecar), `"sends_input": false`) {
		t.Fatalf("mode.json = %s (%v)", sidecar, err)
	}
}
