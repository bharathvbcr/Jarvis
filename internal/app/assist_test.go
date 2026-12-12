package app

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeAssistRun struct {
	mu      sync.Mutex
	state   workflow.State
	obs     *computer.Observation
	sent    []computer.Control
	onSend  func(ctx context.Context, c computer.Control) error
	sendErr error
}

func (f *fakeAssistRun) Snapshot() workflow.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeAssistRun) Observation() *computer.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.obs == nil {
		return nil
	}
	cp := *f.obs
	cp.Nodes = append([]computer.Node(nil), f.obs.Nodes...)
	return &cp
}

func (f *fakeAssistRun) Controller() string                            { return "human" }
func (f *fakeAssistRun) Interventions() []computer.InterventionRequest { return nil }

func (f *fakeAssistRun) Send(ctx context.Context, c computer.Control) error {
	f.mu.Lock()
	hook := f.onSend
	err := f.sendErr
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, c); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	f.mu.Lock()
	f.sent = append(f.sent, c)
	f.mu.Unlock()
	return nil
}

func (f *fakeAssistRun) sentControls() []computer.Control {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]computer.Control(nil), f.sent...)
}

type fakeAssistProvider struct {
	streamFn func(ctx context.Context, req llm.Request) (llm.Stream, error)
}

func (p *fakeAssistProvider) Name() string { return "gemini" }

func (p *fakeAssistProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          "gemini",
		Model:             model,
		ContextWindow:     128000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
	}, true
}

func (p *fakeAssistProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return p.streamFn(ctx, req)
}

type staticStream struct {
	resp llm.Response
}

func (s *staticStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *staticStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *staticStream) Close() error                    { return nil }

func toolCallResponse(name string, args any) llm.Response {
	raw, _ := json.Marshal(args)
	return llm.Response{
		StopReason: llm.StopToolUse,
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{
					ID:        "call-1",
					Name:      name,
					Arguments: raw,
				},
			},
		},
	}
}

func newAssistTestApp(t *testing.T, withKey bool, nodes []computer.Node) (*App, *runEntry, *fakeAssistRun, <-chan struct{}) {
	t.Helper()
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if withKey {
		a.credentials.Set("gemini", credentials.NewSecret("test-gemini-secret-key-123456", "test"))
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	fake := &fakeAssistRun{
		state: workflow.State{
			RunID:     "run-1",
			SessionID: "sess-1",
			Epoch:     3,
			Phase:     workflow.Paused,
		},
		obs: &computer.Observation{
			ID:       "obs-3",
			Epoch:    3,
			Complete: true,
			Nodes:    nodes,
		},
	}
	e := &runEntry{
		assisted:   true,
		liveSource: fake,
		cancel:     runCancel,
		done:       make(chan struct{}),
		view: RunView{
			RunID:       "run-1",
			EvidenceDir: t.TempDir(),
			Records:     []computer.Record{},
		},
	}
	t.Cleanup(func() {
		select {
		case <-e.done:
		default:
			close(e.done)
		}
		runCancel()
	})
	a.runs["run-1"] = e
	return a, e, fake, runCtx.Done()
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func containsReason(reasons []string, substr string) bool {
	for _, r := range reasons {
		if strings.Contains(r, substr) {
			return true
		}
	}
	return false
}

func TestAssistanceReadinessDiagnostics(t *testing.T) {
	backAndDismiss := []computer.Node{
		{ID: "n1", Role: "button", Name: "Back", Enabled: true},
		{ID: "n2", Role: "button", Name: "Dismiss", Enabled: true},
	}

	t.Run("missing gemini credential", func(t *testing.T) {
		a, _, _, _ := newAssistTestApp(t, false, backAndDismiss)
		view, err := a.GetSince("run-1", 0)
		if err != nil {
			t.Fatal(err)
		}
		r := view.AssistanceReadiness
		if r.Eligible {
			t.Fatalf("expected ineligible without credential, got %+v", r)
		}
		if !containsReason(r.BlockingReasons, "Gemini credential unavailable") {
			t.Fatalf("expected Gemini credential blocking reason, got %v", r.BlockingReasons)
		}
		if err := a.Assist("run-1"); err == nil || !strings.Contains(err.Error(), "Gemini credential") {
			t.Fatalf("expected synchronous Assist refusal, got %v", err)
		}
		after, _ := a.GetSince("run-1", 0)
		if after.AssistanceReadiness.Used {
			t.Fatal("failed preflight must not burn assistanceUsed")
		}
	})

	t.Run("stale observation epoch", func(t *testing.T) {
		a, _, fake, _ := newAssistTestApp(t, true, backAndDismiss)
		fake.obs.Epoch = 2
		view, err := a.GetSince("run-1", 0)
		if err != nil {
			t.Fatal(err)
		}
		r := view.AssistanceReadiness
		if r.Eligible {
			t.Fatalf("expected ineligible on stale epoch, got %+v", r)
		}
		if !containsReason(r.BlockingReasons, "fresh paused observation required") {
			t.Fatalf("expected stale observation blocking reason, got %v", r.BlockingReasons)
		}
		if err := a.Assist("run-1"); err == nil || !strings.Contains(err.Error(), "fresh paused observation") {
			t.Fatalf("expected synchronous Assist refusal, got %v", err)
		}
		after, _ := a.GetSince("run-1", 0)
		if after.AssistanceReadiness.Used {
			t.Fatal("stale observation refusal must not burn assistanceUsed")
		}
	})

	t.Run("missing or ambiguous Back/Dismiss buttons", func(t *testing.T) {
		ambiguous := []computer.Node{
			{ID: "n1", Role: "button", Name: "Back", Enabled: true},
			{ID: "n2", Role: "button", Name: "Back", Enabled: true},
			{ID: "n3", Role: "button", Name: "Dismiss", Enabled: false},
			{ID: "n4", Role: "button", Name: "Approve", Enabled: true},
		}
		a, _, _, _ := newAssistTestApp(t, true, ambiguous)
		view, err := a.GetSince("run-1", 0)
		if err != nil {
			t.Fatal(err)
		}
		r := view.AssistanceReadiness
		if r.Eligible || len(r.EligibleTargets) != 0 {
			t.Fatalf("expected no eligible targets, got %+v", r)
		}
		if !containsReason(r.BlockingReasons, "no unique enabled Back or Dismiss button") {
			t.Fatalf("expected allowlist blocking reason, got %v", r.BlockingReasons)
		}
	})

	t.Run("eligible with unique Back and Dismiss targets", func(t *testing.T) {
		a, _, _, _ := newAssistTestApp(t, true, backAndDismiss)
		view, err := a.GetSince("run-1", 0)
		if err != nil {
			t.Fatal(err)
		}
		r := view.AssistanceReadiness
		if !r.Eligible || r.Running || r.Used || len(r.BlockingReasons) != 0 {
			t.Fatalf("expected ready state, got %+v", r)
		}
		if !slices.Equal(r.EligibleTargets, []string{"Back", "Dismiss"}) {
			t.Fatalf("got eligible_targets %v, want [Back Dismiss]", r.EligibleTargets)
		}
	})
}

func TestCancelAssistAbortsSlowRecoveryAndPreservesAttempt(t *testing.T) {
	nodes := []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}}
	a, _, fake, runCanceled := newAssistTestApp(t, true, nodes)

	started := make(chan struct{})
	aborted := make(chan struct{})
	var attempt int
	var mu sync.Mutex
	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
				mu.Lock()
				attempt++
				n := attempt
				mu.Unlock()
				if n == 1 {
					close(started)
					<-ctx.Done()
					close(aborted)
					return nil, ctx.Err()
				}
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Back"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist failed: %v", err)
	}
	<-started

	mid, err := a.GetSince("run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !mid.AssistanceReadiness.Running || mid.AssistanceReadiness.Used || mid.AssistanceReadiness.Eligible {
		t.Fatalf("unexpected mid-run readiness: %+v", mid.AssistanceReadiness)
	}

	startCancel := time.Now()
	if err := a.CancelAssist("run-1"); err != nil {
		t.Fatalf("CancelAssist failed: %v", err)
	}
	select {
	case <-aborted:
	case <-time.After(time.Second):
		t.Fatal("CancelAssist did not abort active recovery within 1s")
	}
	if elapsed := time.Since(startCancel); elapsed > time.Second {
		t.Fatalf("CancelAssist took %v, want <1s", elapsed)
	}

	waitForCondition(t, time.Second, "assistanceRunning to clear", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})

	select {
	case <-runCanceled:
		t.Fatal("CancelAssist must not cancel the paused run")
	default:
	}

	afterCancel, err := a.GetSince("run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if afterCancel.State.Phase != workflow.Paused {
		t.Fatalf("expected paused phase, got %s", afterCancel.State.Phase)
	}
	if afterCancel.AssistanceReadiness.Used || !afterCancel.AssistanceReadiness.Eligible {
		t.Fatalf("expected preserved unused attempt after cancel, got %+v", afterCancel.AssistanceReadiness)
	}
	if len(fake.sentControls()) != 0 {
		t.Fatalf("expected no assisted_action sent after cancel, got %+v", fake.sentControls())
	}

	// Second attempt should now succeed and consume the single attempt.
	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("retry Assist after cancel failed: %v", err)
	}
	waitForCondition(t, 2*time.Second, "retry Assist to finish", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
	})
	if len(fake.sentControls()) != 1 || fake.sentControls()[0].Kind != "assisted_action" {
		t.Fatalf("expected 1 assisted_action on retry, got %+v", fake.sentControls())
	}
}

func TestCancelRunImmediatelyAbortsActiveRecovery(t *testing.T) {
	nodes := []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}}
	a, _, _, runCanceled := newAssistTestApp(t, true, nodes)

	started := make(chan struct{})
	aborted := make(chan struct{})
	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
				close(started)
				<-ctx.Done()
				close(aborted)
				return nil, ctx.Err()
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist failed: %v", err)
	}
	<-started

	if err := a.Control(context.Background(), "run-1", computer.Control{Kind: "cancel", Epoch: 3}); err != nil {
		t.Fatalf("Cancel run failed: %v", err)
	}

	select {
	case <-runCanceled:
	case <-time.After(time.Second):
		t.Fatal("Cancel run did not cancel run context")
	}
	select {
	case <-aborted:
	case <-time.After(time.Second):
		t.Fatal("Cancel run did not abort active recovery goroutine within 1s")
	}
	// The recovery goroutine still writes assistance.json into the evidence
	// directory after the provider aborts; the test must not return (and let
	// t.TempDir cleanup run) until that goroutine has fully finished.
	waitForCondition(t, 2*time.Second, "assisted recovery goroutine to finish", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})
}

func TestSafeRecoveryAdmittedBeforeCancelMarksUsedAndBlocksSecondAttempt(t *testing.T) {
	nodes := []computer.Node{{ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true}}
	a, _, fake, _ := newAssistTestApp(t, true, nodes)

	sendEntered := make(chan struct{})
	releaseSend := make(chan struct{})
	fake.onSend = func(_ context.Context, _ computer.Control) error {
		close(sendEntered)
		<-releaseSend
		return nil
	}

	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, _ llm.Request) (llm.Stream, error) {
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Dismiss"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist failed: %v", err)
	}
	<-sendEntered

	// Cancel arrives while the admitted action is completing.
	if err := a.CancelAssist("run-1"); err != nil {
		t.Fatalf("CancelAssist failed: %v", err)
	}
	close(releaseSend)

	waitForCondition(t, 2*time.Second, "assist to finish after admission", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})

	view, err := a.GetSince("run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !view.AssistanceReadiness.Used || view.AssistanceReadiness.Eligible {
		t.Fatalf("expected used=true and eligible=false after admitted action, got %+v", view.AssistanceReadiness)
	}
	if err := a.Assist("run-1"); err == nil || !strings.Contains(err.Error(), "one assisted attempt per run is permitted") {
		t.Fatalf("expected second Assist refusal, got %v", err)
	}
}

func TestSafeRecoveryCanceledBeforeSendPreventsLateAction(t *testing.T) {
	nodes := []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}}
	a, _, fake, _ := newAssistTestApp(t, true, nodes)

	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
				// Cancel recovery right as the model returns a tool call, before safe_recovery sends.
				_ = a.CancelAssist("run-1")
				<-ctx.Done()
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Back"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist failed: %v", err)
	}
	waitForCondition(t, 2*time.Second, "canceled assist to finish", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})

	if len(fake.sentControls()) != 0 {
		t.Fatalf("expected no late assisted_action after CancelAssist, got %+v", fake.sentControls())
	}
	view, err := a.GetSince("run-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if view.AssistanceReadiness.Used {
		t.Fatalf("expected used=false when canceled before send, got %+v", view.AssistanceReadiness)
	}
}
