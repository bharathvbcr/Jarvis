package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeAssistRun struct {
	mu    sync.Mutex
	state workflow.State
	obs   *computer.Observation
	sent  []computer.Control
	err   error
}

func (f *fakeAssistRun) Snapshot() workflow.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeAssistRun) Observation() *computer.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.obs
}

func (f *fakeAssistRun) Send(_ context.Context, c computer.Control) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, c)
	return nil
}

type stubStream struct {
	resp llm.Response
}

func (s *stubStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *stubStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *stubStream) Close() error                    { return nil }

type stubProvider struct {
	streamFn func(ctx context.Context, req llm.Request) (llm.Stream, error)
}

func (p *stubProvider) Name() string { return "gemini" }
func (p *stubProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          "gemini",
		Model:             model,
		ContextWindow:     128000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
	}, true
}
func (p *stubProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return p.streamFn(ctx, req)
}

func newTestAssistApp(t *testing.T, run *fakeAssistRun) (*App, *runEntry) {
	t.Helper()
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	done := make(chan struct{})
	var closeOnce sync.Once
	cancel := func() { closeOnce.Do(func() { close(done) }) }
	t.Cleanup(cancel)
	e := &runEntry{
		assisted:  true,
		assistRun: run,
		done:      done,
		cancel:    cancel,
		view: RunView{
			RunID:       "run-assist",
			EvidenceDir: t.TempDir(),
		},
	}
	a.runs["run-assist"] = e
	return a, e
}

func freshAssistObservation(epoch uint64, nodes []computer.Node) *computer.Observation {
	return &computer.Observation{
		ID:       "obs-fresh",
		Epoch:    epoch,
		Complete: true,
		Nodes:    nodes,
		Screenshot: computer.Screenshot{
			MIMEType: "image/png",
			Base64:   base64.StdEncoding.EncodeToString([]byte("fake-png")),
			Width:    16,
			Height:   16,
		},
	}
}

func waitForAssistIdle(t *testing.T, a *App, id string) RunView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := a.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if !v.AssistanceRunning {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for assisted recovery to finish")
	return RunView{}
}

func TestAssistPreconditionGatingDoesNotBurnAttempt(t *testing.T) {
	cases := []struct {
		name    string
		obs     *computer.Observation
		wantErr string
	}{
		{
			name:    "nil observation",
			obs:     nil,
			wantErr: "fresh paused observation required",
		},
		{
			name: "stale observation epoch",
			obs: freshAssistObservation(2, []computer.Node{
				{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
			}),
			wantErr: "fresh paused observation required",
		},
		{
			name: "missing Back or Dismiss button",
			obs: freshAssistObservation(3, []computer.Node{
				{ID: "btn-submit", Role: "button", Name: "Submit", Enabled: true},
			}),
			wantErr: "unique enabled Back or Dismiss button",
		},
		{
			name: "ambiguous Back buttons",
			obs: freshAssistObservation(3, []computer.Node{
				{ID: "btn-back-1", Role: "button", Name: "Back", Enabled: true},
				{ID: "btn-back-2", Role: "button", Name: "Back", Enabled: true},
			}),
			wantErr: "unique enabled Back or Dismiss button",
		},
		{
			name: "disabled Back button",
			obs: freshAssistObservation(3, []computer.Node{
				{ID: "btn-back", Role: "button", Name: "Back", Enabled: false},
			}),
			wantErr: "unique enabled Back or Dismiss button",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeAssistRun{
				state: workflow.State{RunID: "run-assist", Epoch: 3, Phase: workflow.Paused},
				obs:   tc.obs,
			}
			a, _ := newTestAssistApp(t, run)
			err := a.Assist("run-assist")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Assist() error = %v, want substring %q", err, tc.wantErr)
			}
			v, err := a.Get("run-assist")
			if err != nil {
				t.Fatal(err)
			}
			if v.AssistanceUsed || v.AssistanceRunning {
				t.Fatalf("precondition error mutated attempt state: used=%v running=%v", v.AssistanceUsed, v.AssistanceRunning)
			}
		})
	}
}

func TestAssistTransientFailuresPreserveSingleAttemptForRetry(t *testing.T) {
	run := &fakeAssistRun{
		state: workflow.State{RunID: "run-assist", Epoch: 3, Phase: workflow.Paused},
		obs: freshAssistObservation(3, []computer.Node{
			{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
		}),
	}
	a, _ := newTestAssistApp(t, run)

	// 1. Ledger open failure must not consume the attempt.
	a.assistLedger = func(context.Context, string) (*budget.Ledger, error) {
		return nil, errors.New("ledger locked")
	}
	if err := a.Assist("run-assist"); err != nil {
		t.Fatalf("Assist (ledger error) unexpected sync err: %v", err)
	}
	v := waitForAssistIdle(t, a, "run-assist")
	if v.AssistanceUsed || v.AssistanceRunning {
		t.Fatalf("ledger failure mutated attempt state: used=%v running=%v", v.AssistanceUsed, v.AssistanceRunning)
	}
	if !strings.Contains(v.Assistance, "ledger locked") {
		t.Fatalf("Assistance = %q, want ledger error", v.Assistance)
	}

	// 2. Simulated Gemini timeout must not consume the attempt.
	a.assistLedger = func(context.Context, string) (*budget.Ledger, error) { return nil, nil }
	a.assistProvider = func(*budget.Ledger) llm.Provider {
		return &stubProvider{streamFn: func(context.Context, llm.Request) (llm.Stream, error) {
			return nil, context.DeadlineExceeded
		}}
	}
	if err := a.Assist("run-assist"); err != nil {
		t.Fatalf("Assist (timeout) unexpected sync err: %v", err)
	}
	v = waitForAssistIdle(t, a, "run-assist")
	if v.AssistanceUsed || v.AssistanceRunning {
		t.Fatalf("timeout mutated attempt state: used=%v running=%v", v.AssistanceUsed, v.AssistanceRunning)
	}
	if !strings.Contains(v.Assistance, "failed:") {
		t.Fatalf("Assistance = %q, want failure status", v.Assistance)
	}

	// 3. Model refusal (no safe_recovery tool call) must not consume the attempt.
	a.assistProvider = func(*budget.Ledger) llm.Provider {
		return &stubProvider{streamFn: func(context.Context, llm.Request) (llm.Stream, error) {
			return &stubStream{resp: llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "declining recovery"}}},
				StopReason: llm.StopEndTurn,
			}}, nil
		}}
	}
	if err := a.Assist("run-assist"); err != nil {
		t.Fatalf("Assist (refusal) unexpected sync err: %v", err)
	}
	v = waitForAssistIdle(t, a, "run-assist")
	if v.AssistanceUsed || v.AssistanceRunning {
		t.Fatalf("refusal mutated attempt state: used=%v running=%v", v.AssistanceUsed, v.AssistanceRunning)
	}
	if !strings.Contains(v.Assistance, "model did not admit") {
		t.Fatalf("Assistance = %q, want model refusal", v.Assistance)
	}

	// 4. Retry succeeds and admits safe_recovery; AssistanceUsed becomes true.
	a.assistProvider = func(*budget.Ledger) llm.Provider {
		return &stubProvider{streamFn: func(context.Context, llm.Request) (llm.Stream, error) {
			return &stubStream{resp: llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.ToolCallBlock{
						ID:        "call-1",
						Name:      "safe_recovery",
						Arguments: json.RawMessage(`{"name":"Back"}`),
					}},
				},
				StopReason: llm.StopToolUse,
			}}, nil
		}}
	}
	if err := a.Assist("run-assist"); err != nil {
		t.Fatalf("Assist (retry success) unexpected sync err: %v", err)
	}
	v = waitForAssistIdle(t, a, "run-assist")
	if !v.AssistanceUsed || v.AssistanceRunning {
		t.Fatalf("after admission: used=%v running=%v, want used=true running=false", v.AssistanceUsed, v.AssistanceRunning)
	}
	if !strings.Contains(v.Assistance, "safe recovery admitted") {
		t.Fatalf("Assistance = %q, want admitted message", v.Assistance)
	}
	if len(run.sent) != 1 || run.sent[0].Kind != "assisted_action" || run.sent[0].Action.TargetID != "btn-back" {
		t.Fatalf("unexpected sent controls: %+v", run.sent)
	}

	// 5. Subsequent Assist call fails with the single-attempt limit error.
	err := a.Assist("run-assist")
	if err == nil || err.Error() != "one assisted attempt per run is permitted" {
		t.Fatalf("second Assist() error = %v, want %q", err, "one assisted attempt per run is permitted")
	}
}

func TestAssistCancelTerminatesInFlightRecovery(t *testing.T) {
	run := &fakeAssistRun{
		state: workflow.State{RunID: "run-assist", Epoch: 3, Phase: workflow.Paused},
		obs: freshAssistObservation(3, []computer.Node{
			{ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true},
		}),
	}
	a, _ := newTestAssistApp(t, run)
	started := make(chan struct{})
	canceled := make(chan struct{})
	a.assistLedger = func(context.Context, string) (*budget.Ledger, error) { return nil, nil }
	a.assistProvider = func(*budget.Ledger) llm.Provider {
		return &stubProvider{streamFn: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		}}
	}

	if err := a.Assist("run-assist"); err != nil {
		t.Fatalf("Assist() unexpected err: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provider call to start")
	}

	v, err := a.Get("run-assist")
	if err != nil {
		t.Fatal(err)
	}
	if !v.AssistanceRunning || v.AssistanceUsed {
		t.Fatalf("while running: running=%v used=%v, want running=true used=false", v.AssistanceRunning, v.AssistanceUsed)
	}

	if err := a.Control(context.Background(), "run-assist", computer.Control{Kind: "cancel", Epoch: 3}); err != nil {
		t.Fatalf("Control(cancel) err = %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not terminate in-flight Gemini recovery call")
	}

	v = waitForAssistIdle(t, a, "run-assist")
	if v.AssistanceRunning || v.AssistanceUsed {
		t.Fatalf("after cancel: running=%v used=%v, want both false", v.AssistanceRunning, v.AssistanceUsed)
	}
}
