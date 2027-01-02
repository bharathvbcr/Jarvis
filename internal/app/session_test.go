package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const sessionSecret = "synthetic-private-member"

func sessionRequest() SessionOpenRequest {
	return SessionOpenRequest{Tenant: "north", PID: 1, Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: sessionSecret}}}
}

func extractBalance() *discoveryStepArgs {
	return &discoveryStepArgs{Kind: "extract", Name: "Balance", Output: "balance", OutputType: "money", Rationale: "read it", Stability: "semantic", Strategies: []workflow.Selector{{Role: "text_field", Name: "Balance"}}}
}

func pressSearch() *discoveryStepArgs {
	return &discoveryStepArgs{Kind: "press", Name: "Search", Rationale: "look it up", Stability: "semantic", Strategies: []workflow.Selector{{Role: "button", Name: "Search"}}}
}

// settle polls until the session takes a step or is closed.
func settle(t *testing.T, a *App, id string) SessionStepResult {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		res, err := a.GetSession(SessionGetRequest{SessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		if res.Session.Busy == "" {
			return res
		}
	}
	t.Fatal("the session stayed busy")
	return SessionStepResult{}
}

func openTestSession(t *testing.T, a *App, req SessionOpenRequest) SessionView {
	t.Helper()
	res, err := a.OpenSession(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	view := settle(t, a, res.Session.SessionID).Session
	if view.Closed {
		t.Fatalf("the session closed: %s", view.LastError)
	}
	return view
}

func brokerOps(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(raw))
}

func TestSessionDefaultsToDryRunAndFencesModeChanges(t *testing.T) {
	log := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", log)
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	ctx := context.Background()
	view := openTestSession(t, a, sessionRequest())
	if view.Protocol != SessionProtocolVersion || view.Mode != computer.ModeDryRun || view.Epoch != 1 || view.VoiceEnabled || view.LiveProvider != "" {
		t.Fatalf("unsafe defaults: %+v", view)
	}
	id := view.SessionID
	if _, err := a.OpenSession(ctx, sessionRequest()); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("two sessions share the desktop: %v", err)
	}

	res, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "plan", Epoch: 1, Step: pressSearch()})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Session.PendingActions) != 1 || res.Session.PendingActions[0].Effect != "read" || res.Session.DispatchedCount != 0 {
		t.Fatalf("dry-run plan: %+v", res.Session)
	}
	planned := res.Session.PendingActions[0].ActionID
	if ops := brokerOps(t, log); slices.Contains(ops, "act") || slices.Contains(ops, "focus") {
		t.Fatalf("a dry run sent input: %v", ops)
	}
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "voice", Prompt: "hello"}); err == nil {
		t.Fatal("voice answered while it was off")
	}

	res, err = a.SwitchSessionMode(ctx, SessionModeRequest{SessionID: id, Mode: computer.ModeBackground, Epoch: 1, Reason: "for " + sessionSecret})
	if err != nil {
		t.Fatal(err)
	}
	view = settle(t, a, id).Session
	if view.Mode != computer.ModeBackground || view.Epoch != 2 || len(view.PendingActions) != 0 || view.DroppedActions != 1 || view.LastError != "" {
		t.Fatalf("mode change: %+v", view)
	}
	if ops := brokerOps(t, log); slices.Index(ops, "detach") < 0 || slices.Index(ops, "detach") > len(ops)-2 {
		t.Fatalf("the mode change did not attach again: %v", ops)
	}
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "approve", Epoch: 1, ActionID: planned}); !errors.Is(err, ErrStaleSessionEpoch) {
		t.Fatalf("an approval crossed a mode change: %v", err)
	}
	res, err = a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "approve", Epoch: 2, ActionID: planned})
	if err != nil || !strings.Contains(res.Session.LastError, "stale session epoch") {
		t.Fatalf("a dropped plan was approved: %+v %v", res.Session, err)
	}
	if _, err = a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "plan", Epoch: 2, Step: extractBalance()}); err != nil {
		t.Fatal(err)
	}
	if view = settle(t, a, id).Session; view.DispatchedCount != 1 || view.LastError != "" {
		t.Fatalf("background step: %+v", view)
	}
	if view.Operator != "" {
		t.Fatalf("operator = %q", view.Operator)
	}

	res, err = a.CloseSession(ctx, SessionCloseRequest{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if view = settle(t, a, id).Session; !view.Closed || view.LastError != "" {
		t.Fatalf("close: %+v", view)
	}
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "observe"}); err == nil {
		t.Fatal("a closed session took a step")
	}
	raw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.VerifyJournalBytes(raw); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"session_opened", "dry_run_step", "session_mode", "session_closed"} {
		if !strings.Contains(string(raw), `"kind":"`+want+`"`) {
			t.Errorf("journal misses %s", want)
		}
	}
	if strings.Contains(string(raw), sessionSecret) {
		t.Fatal("the journal holds a sensitive input")
	}
	// The desktop is free again.
	next := openTestSession(t, a, sessionRequest())
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: next.SessionID}); err != nil {
		t.Fatal(err)
	}
	if settle(t, a, next.SessionID); a.ActiveCount() != 0 {
		t.Fatal("a closed session still counts as active")
	}
	if _, err := os.Stat(filepath.Join(a.cfg.Root, "evidence", "private", next.SessionID, "mode.json")); err != nil {
		t.Fatalf("a session that sent nothing is not marked: %v", err)
	}
}

// A request can arrive while the session's own goroutine is still opening or
// attaching. The race detector is what fails this one.
func TestSessionRequestsDuringAttachDoNotRace(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	ctx := context.Background()
	res, err := a.OpenSession(ctx, sessionRequest())
	if err != nil {
		t.Fatal(err)
	}
	id := res.Session.SessionID
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := a.SwitchSessionMode(ctx, SessionModeRequest{SessionID: id, Mode: computer.ModeGuide, Epoch: 99, Reason: sessionSecret}); err == nil {
				t.Error("a request from another epoch was accepted")
				return
			}
		}
	}()
	view := settle(t, a, id).Session
	if _, err := a.SwitchSessionMode(ctx, SessionModeRequest{SessionID: id, Mode: computer.ModeGuide, Epoch: view.Epoch, Reason: "saw " + sessionSecret}); err != nil {
		t.Error(err)
	}
	settle(t, a, id)
	close(stop)
	<-done
	res, err = a.CloseSession(ctx, SessionCloseRequest{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(res); err != nil || bytes.Contains(raw, []byte(sessionSecret)) {
		t.Fatalf("a watched value reached the events (%v): %s", err, raw)
	}
}

func TestSessionApprovalOfAPlanCarriesNothingOut(t *testing.T) {
	log := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", log)
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	view := openTestSession(t, a, sessionRequest())
	for _, kind := range []string{"approve", "deny"} {
		res, err := a.StepSession(context.Background(), SessionStepRequest{SessionID: view.SessionID, Kind: "plan", Step: pressSearch()})
		if err != nil {
			t.Fatal(err)
		}
		res, err = a.StepSession(context.Background(), SessionStepRequest{SessionID: view.SessionID, Kind: kind, ActionID: res.Session.PendingActions[0].ActionID})
		if err != nil || res.Session.LastError != "" || len(res.Session.PendingActions) != 0 {
			t.Fatalf("%s: %+v %v", kind, res.Session, err)
		}
	}
	if slices.Contains(brokerOps(t, log), "act") {
		t.Fatal("an approved plan was carried out")
	}
}

func TestSessionGuidePointsAndNeverActs(t *testing.T) {
	log := filepath.Join(t.TempDir(), "ops")
	overlays := filepath.Join(t.TempDir(), "overlays")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", log)
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlays)
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	req := sessionRequest()
	req.Mode = computer.ModeGuide
	view := openTestSession(t, a, req)
	res, err := a.StepSession(context.Background(), SessionStepRequest{SessionID: view.SessionID, Kind: "plan", Step: extractBalance()})
	if err != nil || res.Session.LastError != "" {
		t.Fatalf("point: %+v %v", res.Session, err)
	}
	res, err = a.StepSession(context.Background(), SessionStepRequest{SessionID: view.SessionID, Kind: "guide", Overlay: &discoveryOverlayArgs{
		Verb: computer.OverlayCallout, Bounds: &computer.Bounds{X: 1, Y: 2, Width: 3, Height: 4}, Label: "for " + sessionSecret,
	}})
	if err != nil || res.Session.LastError != "" || len(res.Events) != 1 || res.Events[0].Type != "guide_overlay" {
		t.Fatalf("guide: %+v %v", res, err)
	}
	if strings.Contains(res.Events[0].Overlay.Label, sessionSecret) {
		t.Fatal("an overlay event holds a sensitive input")
	}
	raw, err := os.ReadFile(overlays)
	if err != nil || strings.Count(string(raw), "\n") != 2 || strings.Contains(string(raw), sessionSecret) {
		t.Fatalf("overlays: %s %v", raw, err)
	}
	if slices.Contains(brokerOps(t, log), "act") {
		t.Fatal("guide mode sent input")
	}
}

func TestSessionRefusesBadRequests(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	for name, change := range map[string]func(*SessionOpenRequest){
		"mode":            func(r *SessionOpenRequest) { r.Mode = "live" },
		"tenant":          func(r *SessionOpenRequest) { r.Tenant = "../north" },
		"provider only":   func(r *SessionOpenRequest) { r.LiveProvider = "gemini" },
		"unknown voice":   func(r *SessionOpenRequest) { r.VoiceEnabled, r.LiveProvider = true, "other" },
		"undeclared data": func(r *SessionOpenRequest) { r.Inputs["x"] = workflow.Value{Type: "string", Text: "y"} },
	} {
		req := sessionRequest()
		change(&req)
		if _, err := a.OpenSession(context.Background(), req); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if a.ActiveCount() != 0 {
		t.Fatal("a refused session holds the desktop")
	}
	if _, err := a.GetSession(SessionGetRequest{SessionID: "nope"}); err == nil {
		t.Fatal("found an unknown session")
	}
}

func TestSessionClosesWhenIdle(t *testing.T) {
	old := sessionIdle
	sessionIdle = 20 * time.Millisecond
	defer func() { sessionIdle = old }()
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	res, err := a.OpenSession(context.Background(), sessionRequest())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.sessions[res.Session.SessionID].entry.done:
	case <-time.After(20 * time.Second):
		t.Fatal("an idle session kept the desktop")
	}
}

// talkingLive records what it is told and answers when the test sends events.
type talkingLive struct {
	*fakeLive
	mu    sync.Mutex
	texts []string
	audio int
}

func (l *talkingLive) SendText(_ context.Context, text string, _ bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.texts = append(l.texts, text)
	return nil
}

func (l *talkingLive) SendAudio(_ context.Context, pcm []byte, _ int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.audio += len(pcm)
	return nil
}

func voiceEvents(t *testing.T, a *App, id, want string, cursor uint64) []SessionEvent {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		res, err := a.GetSession(SessionGetRequest{SessionID: id, CursorEvents: cursor})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(res.Events, func(ev SessionEvent) bool { return ev.Type == want }) {
			return res.Events
		}
	}
	t.Fatalf("no %s event", want)
	return nil
}

func TestSessionVoiceIsMeteredRedactedAndInterruptible(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	a.credentials.Set("gemini", credentials.NewSecret("synthetic-gemini-secret-value-987654321", "test"))
	live := &talkingLive{fakeLive: newFakeLive()}
	a.voice.newSession = func(voice.GeminiLiveConfig) voice.LiveSession { return live }
	req := sessionRequest()
	req.Mode, req.VoiceEnabled = computer.ModeGuide, true
	view := openTestSession(t, a, req)
	id := view.SessionID
	var wire bytes.Buffer
	if err := a.AttachSessionStream(id, &wire); err != nil {
		t.Fatal(err)
	}
	clip := make([]byte, 7000)
	res, err := a.StepSession(context.Background(), SessionStepRequest{SessionID: id, Kind: "voice", Prompt: "help " + sessionSecret, AudioPCM16B64: base64.StdEncoding.EncodeToString(clip)})
	if err != nil || res.Session.LastError != "" {
		t.Fatalf("voice: %+v %v", res.Session, err)
	}
	live.mu.Lock()
	sent := strings.Join(live.texts, "\n")
	live.mu.Unlock()
	if strings.Contains(sent, sessionSecret) || !strings.Contains(sent, "text_field: Balance") || strings.Contains(sent, "$1.00") {
		t.Fatalf("sent to the model: %q", sent)
	}

	// The model asks for an operation, speaks, and is interrupted.
	live.events <- voice.LiveEvent{Kind: voice.EventToolCall, ToolCalls: []voice.ToolCall{{ID: "1", Name: "jarvis.session.mode", Args: json.RawMessage(`{"mode":"drive"}`)}}}
	live.events <- voice.LiveEvent{Kind: voice.EventUsageMetadata, Usage: &voice.LiveUsage{PromptTokens: 100, ResponseTokens: 10, TotalTokens: 110, AudioInputTokens: 40}}
	live.events <- voice.LiveEvent{Kind: voice.EventOutputTranscript, Text: "Ask " + sessionSecret}
	live.events <- voice.LiveEvent{Kind: voice.EventAudioChunk, Audio: []byte{1, 0, 2, 0}}
	voiceEvents(t, a, id, "voice_audio", 0)
	res, err = a.StepSession(context.Background(), SessionStepRequest{SessionID: id, Kind: "barge_in", Epoch: 1})
	if err != nil || len(res.Events) != 1 || !strings.Contains(res.Events[0].Reason, "silenced") {
		t.Fatalf("barge-in: %+v %v", res, err)
	}
	live.events <- voice.LiveEvent{Kind: voice.EventAudioChunk, Audio: []byte{3, 0}}
	live.events <- voice.LiveEvent{Kind: voice.EventTurnComplete}
	events := voiceEvents(t, a, id, "voice_transcript", 0)
	refused := false
	for _, ev := range events {
		if ev.Type == "voice_audio" {
			t.Fatal("audio of a silenced answer was delivered")
		}
		if strings.Contains(ev.Transcript, sessionSecret) {
			t.Fatalf("a transcript holds a sensitive input: %q", ev.Transcript)
		}
		refused = refused || ev.Type == "voice_command_refused"
	}
	if after, _ := a.GetSession(SessionGetRequest{SessionID: id}); !refused || after.Session.Mode != computer.ModeGuide {
		t.Fatalf("the model changed the mode: %+v", after.Session)
	}
	if committed(t, a) <= 0 {
		t.Fatal("voice was not charged to the campaign ledger")
	}
	if _, err := a.CloseSession(context.Background(), SessionCloseRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	view = settle(t, a, id).Session
	if !view.Closed || a.VoiceStatus().Active {
		t.Fatal("closing the session left its voice open")
	}
	raw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "events.jsonl"))
	if err != nil || strings.Contains(string(raw), sessionSecret) || !strings.Contains(string(raw), `"kind":"voice_turn"`) {
		t.Fatalf("journal: %v", err)
	}

	seen := map[string]bool{}
	for r := bytes.NewReader(wire.Bytes()); ; {
		frame, err := DecodeFrame(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if frame.Audio != nil {
			seen[map[AudioDirection]string{AudioDirectionInput: "in", AudioDirectionOutput: "out"}[frame.Audio.Direction]] = true
			continue
		}
		seen[frame.Event.Type] = true
	}
	for _, want := range []string{"in", "out", "voice_transcript", "barge_in", "session_closed"} {
		if !seen[want] {
			t.Errorf("the stream misses %s: %v", want, seen)
		}
	}
}

func TestSessionVoiceNeedsBudget(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	a.credentials.Set("gemini", credentials.NewSecret("synthetic-gemini-secret-value-987654321", "test"))
	a.voice.newSession = func(voice.GeminiLiveConfig) voice.LiveSession {
		t.Error("connected with no budget left")
		return newFakeLive()
	}
	ledger, err := openCampaignLedger(context.Background(), a.cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Reserve(context.Background(), budget.ReserveRequest{Provider: "gemini", Model: voice.DefaultGeminiLiveModel, AmountNanoUSD: campaignLedgerSoftCap}); err != nil {
		t.Fatal(err)
	}
	req := sessionRequest()
	req.VoiceEnabled = true
	res, err := a.OpenSession(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, res.Session.SessionID).Session; !view.Closed || !strings.Contains(view.LastError, "budget") {
		t.Fatalf("voice opened without budget: %+v", view)
	}
}

func TestSessionFixtureVoiceAnswersOffline(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	req := sessionRequest()
	req.VoiceEnabled, req.LiveProvider = true, "fixture"
	view := openTestSession(t, a, req)
	res, err := a.StepSession(context.Background(), SessionStepRequest{SessionID: view.SessionID, Kind: "voice", Prompt: "where now?"})
	if err != nil || res.Session.LastError != "" {
		t.Fatalf("%+v %v", res.Session, err)
	}
	events := voiceEvents(t, a, view.SessionID, "voice_transcript", 0)
	if last := events[len(events)-1]; !strings.Contains(last.Transcript, "text_field: Member ID") {
		t.Fatalf("answer: %+v", last)
	}
	if committed(t, a) != 0 {
		t.Fatal("the offline voice spent budget")
	}
}

func TestSessionAgentGate(t *testing.T) {
	a, _ := agentApp(t)
	for _, tc := range []struct{ op, params, want string }{
		{"jarvis.session.open", ``, ErrProcessScoped},
		{"jarvis.session.step", ``, ErrProcessScoped},
		{"jarvis.session.close", ``, ErrProcessScoped},
		{"jarvis.session.mode", `{"session_id":"s1","mode":"background"}`, ErrProcessScoped},
		{"jarvis.session.mode", `{"session_id":"s1","mode":"guide"}`, ErrProcessScoped},
		{"jarvis.session.step", `{"session_id":"s1","kind":"plan"}`, ErrProcessScoped},
		{"jarvis.session.mode", `{"session_id":"s1","mode":"drive"}`, ErrAgentRefused},
		{"jarvis.session.mode", `{"session_id":"s1","MODE":" DRIVE "}`, ErrAgentRefused},
		{"jarvis.session.mode", `{"session_id":"s1","mode":7}`, ErrAgentRefused},
		{"jarvis.session.open", `{"tenant":"north","mode":"drive"}`, ErrAgentRefused},
		{"jarvis.session.open", `{"tenant":"north","Voice_Enabled":true}`, ErrAgentRefused},
		{"jarvis.session.step", `{"session_id":"s1","kind":" Approve"}`, ErrAgentRefused},
		{"jarvis.session.step", `{"session_id":"s1","kind":"voice"}`, ErrAgentRefused},
		{"jarvis.session.step", `[]`, ErrAgentRefused},
	} {
		wantCode(t, a.AdmitAgent(tc.op, json.RawMessage(tc.params), false, AgentModeDefault), tc.want)
	}
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"drive"}`), false, AgentModeYolo), ErrProcessScoped)
	wantCode(t, a.AdmitAgentLive("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"drive"}`), AgentModeYolo), "")
}

// sessionClient calls operations on a served App as one transport.
func sessionClient(t *testing.T, module serve.Module) func(op string, params any) serve.Response {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	input, send := io.Pipe()
	output, receive := io.Pipe()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{module}})
	go func() { _ = server.Serve(ctx, input); _ = receive.Close() }()
	t.Cleanup(func() { cancel(); _ = send.Close(); _ = output.Close() })
	dec, enc := json.NewDecoder(output), json.NewEncoder(send)
	call := func(op string, params any) serve.Response {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: op, Op: op, Params: raw}); err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := call(serve.OpHello, map[string]any{"protocol": 1}); !resp.OK {
		t.Fatalf("hello: %+v", resp.Error)
	}
	return call
}

func TestSessionOverTheHostKeepsAgentsToTheirOwn(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	person := sessionClient(t, a)
	agent := sessionClient(t, a.AgentModule(AgentModeDefault))
	open := func(call func(string, any) serve.Response) SessionView {
		t.Helper()
		resp := call("jarvis.session.open", sessionRequest())
		if !resp.OK {
			t.Fatalf("open: %+v", resp.Error)
		}
		var res SessionStepResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatal(err)
		}
		return settle(t, a, res.Session.SessionID).Session
	}
	mine := open(person)
	for _, op := range []string{"jarvis.session.get", "jarvis.session.close"} {
		if resp := agent(op, map[string]any{"session_id": mine.SessionID}); resp.OK || resp.Error.Code != ErrAgentRefused {
			t.Fatalf("%s reached a person's session: %+v", op, resp)
		}
	}
	if resp := person("jarvis.session.mode", SessionModeRequest{SessionID: mine.SessionID, Mode: computer.ModeDrive, Epoch: 1}); !resp.OK {
		t.Fatalf("a person could not take drive mode: %+v", resp.Error)
	}
	if view := settle(t, a, mine.SessionID).Session; view.Mode != computer.ModeDrive || view.Epoch != 2 {
		t.Fatalf("drive: %+v", view)
	}
	if resp := person("jarvis.session.close", SessionCloseRequest{SessionID: mine.SessionID}); !resp.OK {
		t.Fatalf("close: %+v", resp.Error)
	}
	settle(t, a, mine.SessionID)
	<-a.sessions[mine.SessionID].entry.done

	theirs := open(agent)
	if resp := agent("jarvis.session.step", map[string]any{"session_id": theirs.SessionID, "kind": "observe"}); !resp.OK {
		t.Fatalf("an agent cannot use its own session: %+v", resp.Error)
	}
	if resp := agent("jarvis.session.mode", map[string]any{"session_id": theirs.SessionID, "mode": "drive"}); resp.OK {
		t.Fatal("an agent took drive mode")
	}
}

func TestSessionYoloAgentIsRecordedAsTheOperator(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	agent := sessionClient(t, a.AgentModule(AgentModeYolo))
	req := sessionRequest()
	req.Mode = computer.ModeDrive
	resp := agent("jarvis.session.open", req)
	if !resp.OK {
		t.Fatalf("open: %+v", resp.Error)
	}
	var res SessionStepResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	view := settle(t, a, res.Session.SessionID).Session
	if view.Closed || view.Mode != computer.ModeDrive || view.Operator != OperatorAgent {
		t.Fatalf("yolo session: %+v", view)
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "operator.json")); err != nil {
		t.Fatal(err)
	}
}

func TestSessionTransportFrameValidation(t *testing.T) {
	var buf bytes.Buffer
	if err := EncodeFrame(&buf, SessionStreamFrame{Type: FrameTypePCM16Audio, Audio: &PCM16AudioFrame{Direction: AudioDirectionInput, Data: []byte{1, 2, 3}}}); err == nil {
		t.Fatal("odd-length PCM16 was accepted")
	}
	if err := EncodeFrame(&buf, SessionStreamFrame{Type: FrameTypeJSONControl, Event: &SessionEvent{Protocol: 99, Type: "mode_changed", SessionID: "s1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeFrame(&buf); err == nil {
		t.Fatal("protocol version 99 was accepted")
	}
	for name, raw := range map[string][]byte{
		"length":    {byte(FrameTypeJSONControl), 0xff, 0xff, 0xff, 0xff},
		"type":      {0x09, 0, 0, 0, 0},
		"header":    {byte(FrameTypePCM16Audio), 0, 0, 0, 1, 1},
		"truncated": {byte(FrameTypeJSONControl), 0, 0, 0, 9, '{'},
	} {
		if _, err := DecodeFrame(bytes.NewReader(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func assertNoSQLiteSecrets(t *testing.T, a *App, forbidden ...[]byte) {
	t.Helper()
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(context.Background()); err != nil {
		t.Fatal(err)
	}
	dbPath := memory.DBPath(a.cfg.Root)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(dbPath + suffix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatal(err)
		}
		for _, payload := range forbidden {
			if bytes.Contains(data, payload) {
				t.Fatalf("SQLite file %s leaked forbidden payload %q", dbPath+suffix, string(payload))
			}
		}
	}
}

func TestSessionIngestsMemoryOnClose(t *testing.T) {
	const secretKey = "AIza-FAKE-TEST-KEY-9876543210abcdef"
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	a.credentials.Set("gemini", credentials.NewSecret(secretKey, "test-session-memory"))
	ctx := context.Background()

	// 1. A session opened directly in drive mode persists interactive memory on close.
	driveReq := sessionRequest()
	driveReq.Mode = computer.ModeDrive
	driveView := openTestSession(t, a, driveReq)
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: driveView.SessionID, Kind: "plan", Epoch: 1, Step: extractBalance()}); err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, driveView.SessionID).Session; view.DispatchedCount != 1 || view.LastError != "" {
		t.Fatalf("drive step: %+v", view)
	}
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: driveView.SessionID, Reason: "done " + sessionSecret}); err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, driveView.SessionID).Session; !view.Closed || view.LastError != "" {
		t.Fatalf("drive close: %+v", view)
	}
	a.background.wait(10 * time.Second)

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.ListRuns(ctx, memory.RunFilter{Application: BankApplication, Tenant: "north"})
	if err != nil {
		t.Fatal(err)
	}
	if runs.TotalRuns != 1 || len(runs.Runs) != 1 {
		t.Fatalf("expected 1 persisted run after drive session, got %+v", runs)
	}
	if r := runs.Runs[0]; r.RunID != driveView.SessionID || r.Kind != "interactive" || r.Phase != string(workflow.Completed) || !r.Finished || r.ErrorText != "" {
		t.Fatalf("unexpected drive run record: %+v", r)
	}
	qRes, err := store.QueryContext(ctx, memory.QueryOptions{Application: BankApplication, Tenant: "north"})
	if err != nil {
		t.Fatal(err)
	}
	if len(qRes.UIPaths) == 0 {
		t.Fatalf("expected ingested structural UI paths from drive session, got none: %+v", qRes)
	}
	selectors, err := store.ListSelectors(ctx, memory.SelectorFilter{Application: BankApplication, Tenant: "north"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selectors) == 0 {
		t.Fatalf("expected ingested locator hits from drive session, got none")
	}

	// 2. A dry_run session switched into an input-allowing mode via SwitchSessionMode also ingests on close.
	switchedView := openTestSession(t, a, sessionRequest())
	if switchedView.Mode != computer.ModeDryRun {
		t.Fatalf("expected dry_run default, got %s", switchedView.Mode)
	}
	if _, err := a.SwitchSessionMode(ctx, SessionModeRequest{SessionID: switchedView.SessionID, Mode: computer.ModeBackground, Epoch: 1, Reason: "switch " + sessionSecret}); err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, switchedView.SessionID).Session; view.Mode != computer.ModeBackground || view.LastError != "" {
		t.Fatalf("switch mode: %+v", view)
	}
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: switchedView.SessionID, Kind: "plan", Epoch: 2, Step: extractBalance()}); err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, switchedView.SessionID).Session; view.DispatchedCount != 1 || view.LastError != "" {
		t.Fatalf("switched step: %+v", view)
	}
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: switchedView.SessionID}); err != nil {
		t.Fatal(err)
	}
	if view := settle(t, a, switchedView.SessionID).Session; !view.Closed || view.LastError != "" {
		t.Fatalf("switched close: %+v", view)
	}
	a.background.wait(10 * time.Second)

	runs, err = store.ListRuns(ctx, memory.RunFilter{Application: BankApplication, Tenant: "north"})
	if err != nil {
		t.Fatal(err)
	}
	if runs.TotalRuns != 2 || len(runs.Runs) != 2 {
		t.Fatalf("expected 2 persisted runs after switched session, got %+v", runs)
	}
	foundSwitched := false
	for _, r := range runs.Runs {
		if r.Kind != "interactive" || r.Phase != string(workflow.Completed) || !r.Finished {
			t.Fatalf("unexpected persisted interactive run: %+v", r)
		}
		if r.RunID == switchedView.SessionID {
			foundSwitched = true
		}
	}
	if !foundSwitched {
		t.Fatalf("switched session %s missing from persisted runs: %+v", switchedView.SessionID, runs.Runs)
	}

	assertNoSQLiteSecrets(t, a,
		[]byte(sessionSecret),
		[]byte(secretKey),
		[]byte("\x89PNG\r\n\x1a\n"),
		[]byte("iVBORw0KGgo"),
	)
}

func TestSessionDryRunSkipsMemoryIngestion(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	ctx := context.Background()
	view := openTestSession(t, a, sessionRequest())
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: view.SessionID, Kind: "observe", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	settle(t, a, view.SessionID)
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: view.SessionID, Kind: "plan", Epoch: 1, Step: pressSearch()}); err != nil {
		t.Fatal(err)
	}
	settle(t, a, view.SessionID)
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: view.SessionID}); err != nil {
		t.Fatal(err)
	}
	if closed := settle(t, a, view.SessionID).Session; !closed.Closed || closed.LastError != "" {
		t.Fatalf("dry_run close: %+v", closed)
	}
	a.background.wait(10 * time.Second)

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.ListRuns(ctx, memory.RunFilter{Application: BankApplication, Tenant: "north"})
	if err != nil {
		t.Fatal(err)
	}
	if runs.TotalRuns != 0 || len(runs.Runs) != 0 {
		t.Fatalf("pure dry_run session should skip memory ingestion, got %+v", runs)
	}
}
