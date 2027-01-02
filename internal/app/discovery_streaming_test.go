package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeStreamingDesktop struct {
	mu            sync.Mutex
	obsSeq        int
	nodes         []computer.Node
	pngBase64     string
	actions       []computer.Action
	approvals     []computer.Action
	approveErr    error
	approveID     string
	axCh          chan computer.Observation
	onAct         func(a computer.Action)
	readback      func(a computer.Action) *computer.ActionReadback
	actErr        error
	observeMillis uint64
}

func newFakeStreamingDesktop(t *testing.T, withAXPush bool) *fakeStreamingDesktop {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 80))); err != nil {
		t.Fatal(err)
	}
	memberVal := ""
	balanceVal := "$0.00"
	statusVal := "Ready"
	at := func(y float64) *computer.Bounds { return &computer.Bounds{X: 0, Y: y, Width: 100, Height: 15} }
	d := &fakeStreamingDesktop{
		pngBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		approveID: "approval-human-1",
		nodes: []computer.Node{
			{ID: "n-member", Role: "text_field", Name: "Member ID", Value: &memberVal, Bounds: at(0), Enabled: true, Editable: true},
			{ID: "n-search", Role: "button", Name: "Search", Bounds: at(20), Enabled: true},
			{ID: "n-balance", Role: "text_field", Name: "Balance", Value: &balanceVal, Bounds: at(40), Enabled: true},
			{ID: "n-confirm", Role: "button", Name: "Confirm creation", Bounds: at(60), Enabled: true},
			{ID: "n-status", Role: "text_field", Name: "Status", Value: &statusVal, Enabled: true},
		},
	}
	if withAXPush {
		d.axCh = make(chan computer.Observation, 16)
	}
	return d
}

func (d *fakeStreamingDesktop) SubscribeAX(ctx context.Context) (<-chan computer.Observation, error) {
	if d.axCh == nil {
		return nil, errors.New("no ax push")
	}
	return d.axCh, nil
}

func (d *fakeStreamingDesktop) snapshotLocked(s computer.Session) computer.Observation {
	d.obsSeq++
	now := uint64(time.Now().UnixMilli())
	if d.observeMillis > 0 {
		now = d.observeMillis
	}
	nodes := make([]computer.Node, len(d.nodes))
	copy(nodes, d.nodes)
	return computer.Observation{
		ID:               fmt.Sprintf("obs-%d", d.obsSeq),
		Epoch:            s.Epoch,
		CapturedAtMillis: now,
		TreeAtMillis:     now,
		Surface:          s.EffectiveSurface(),
		Nodes:            nodes,
		Complete:         true,
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   d.pngBase64,
			Width:    100,
			Height:   80,
		},
	}
}

func (d *fakeStreamingDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotLocked(s), nil
}

func (d *fakeStreamingDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.nodes {
		if (sel.Name == "" || n.Name == sel.Name) && (sel.Role == "" || n.Role == sel.Role) {
			return n, nil
		}
	}
	return computer.Node{}, &computer.BrokerError{Code: "target_missing", Delivery: "not_sent", Message: fmt.Sprintf("node not found: %+v", sel)}
}

func (d *fakeStreamingDesktop) Act(_ context.Context, s computer.Session, a computer.Action) (computer.Receipt, error) {
	d.mu.Lock()
	d.actions = append(d.actions, a)
	if err := d.actErr; err != nil {
		d.mu.Unlock()
		return computer.Receipt{}, err
	}
	if a.TargetID == "n-search" {
		v := "$42.50"
		d.nodes[2].Value = &v
	}
	obs := d.snapshotLocked(s)
	axCh := d.axCh
	cb := d.onAct
	d.mu.Unlock()
	if cb != nil {
		cb(a)
	}
	if axCh != nil {
		axCh <- obs
	}
	receipt := computer.Receipt{
		ActionID:           a.ActionID,
		Delivery:           "sent",
		DispatchedAtMillis: uint64(time.Now().UnixMilli()),
		Verified:           true,
	}
	if d.readback != nil {
		receipt.Readback = d.readback(a)
	}
	return receipt, nil
}

func (d *fakeStreamingDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.approvals = append(d.approvals, a)
	if d.approveErr != nil {
		return "", d.approveErr
	}
	return d.approveID, nil
}

func (d *fakeStreamingDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (d *fakeStreamingDesktop) Focus(_ context.Context, s computer.Session) (computer.Session, error) {
	return s, nil
}

func (d *fakeStreamingDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (d *fakeStreamingDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}

func testBankSession() computer.Session {
	return computer.Session{
		ID:    "sess-1",
		RunID: "run-1",
		Epoch: 1,
		Window: computer.Window{
			PID:             4242,
			ID:              99,
			Title:           "Jarvis Bank — North Cooperative",
			ProcessIdentity: "bank-demo",
			Bounds:          computer.Bounds{Width: 100, Height: 80},
			Foreground:      true,
			Scale:           1,
		},
	}
}

// lineRun drives the real agent loop, planner wrapper and executor over a fake
// desktop. Steps go through computer.StartRun exactly as in a live discovery.
type lineRun struct {
	contract bool
	exec     *discoveryExecutor
	entry    *runEntry
	log      *session.Log
	records  []computer.Record
	run      func(ctx context.Context, task string) (agent.Outcome, fastPathOutcome, error)
}

func newLineRun(t *testing.T, desktop *fakeStreamingDesktop, provider llm.Provider, splitter *splitDecider) *lineRun {
	t.Helper()
	root := t.TempDir()
	evidenceDir := filepath.Join(root, "evidence")
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	const secret = "SECRET-MEMBER-999"
	s := testBankSession()
	privacy := computer.PrivacyPolicy{PID: s.Window.PID, WindowID: s.Window.ID, Watched: []string{secret}}
	clean := func(text string) string { return redactWatched(text, privacy.Watched) }
	r := &lineRun{log: session.NewLog(), entry: &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		session:   s,
		view:      RunView{RunID: s.RunID, EvidenceDir: evidenceDir, DiscoveryProgress: &DiscoveryProgress{}},
	}}
	r.log.SetSensitiveScrubber(clean)
	binding := testBankBinding(t)
	contract, err := defaultDiscoveryContract()
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := newDiscoveryRecorder(evidenceDir, binding, contract, s, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Finish(computer.RunResult{}, nil) })
	r.exec = &discoveryExecutor{
		desktop: desktop, session: s, privacy: privacy, binding: binding, task: "task",
		params: []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: secret}},
		clean:  clean, entry: r.entry, recorder: recorder,
		record: func(rec computer.Record) error {
			r.records = append(r.records, rec)
			return recorder.Record(rec)
		},
		publish: func(_ context.Context, c workflow.Capability, _ computer.RunResult) ([]byte, error) {
			raw, err := json.MarshalIndent(c, "", "  ")
			if err != nil {
				return nil, err
			}
			p, err := workflow.Compile(raw)
			if err != nil {
				return nil, err
			}
			entry, err := a.Catalog().Put(p)
			if err != nil {
				return nil, err
			}
			if err := writeAtomic(filepath.Join(evidenceDir, "discovered-capability.json"), p.Bytes()); err != nil {
				return nil, err
			}
			return json.Marshal(entry)
		},
		splitter: splitter, frameGate: newLumaFrameGate(), targets: map[string]workflow.Selector{},
	}
	r.run = func(ctx context.Context, task string) (agent.Outcome, fastPathOutcome, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		r.exec.cancel = cancel
		r.exec.startAXWakeup(ctx)
		b := bus.New()
		registry := tools.NewRegistry(b)
		registry.SetScrubber(clean)
		planner := newLinePlanner(provider, r.exec, clean)
		if err := registerDiscoveryTools(registry, r.exec, planner); err != nil {
			t.Fatal(err)
		}
		return runDiscoveryTask(ctx, discoveryTask{text: task, model: DiscoveryModel, exec: r.exec, planner: planner, contract: r.contract}, b, r.log, registry)
	}
	return r
}

func (d *fakeStreamingDesktop) acted() []computer.Action {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]computer.Action(nil), d.actions...)
}

func lineTurns(turns ...StreamLineTurn) *StreamLineReplayProvider {
	return NewStreamLineReplayProvider(StreamLineFixture{Turns: turns})
}

const searchLine = `step {"kind":"press","name":"Search","rationale":"Search button","stability":"semantic"}` + "\n"

func TestStreamingDiscoveryDispatchesBeforeEOFAndPublishesCapability(t *testing.T) {
	provider, err := DecodeStreamLineFixture(defaultStreamingDiscoveryFixture, defaultStreamingDiscoveryFixtureName)
	if err != nil {
		t.Fatal(err)
	}
	desktop := newFakeStreamingDesktop(t, true)
	// The last chunk is held back until the first action, so an action that
	// waited for the end of the stream could never happen.
	acted := make(chan struct{})
	var once sync.Once
	desktop.onAct = func(computer.Action) { once.Do(func() { close(acted) }) }
	provider.OnChunkYielded = func(_, chunk int, _ string) {
		if chunk == 4 {
			select {
			case <-acted:
			case <-time.After(10 * time.Second):
				t.Error("no action was dispatched while the stream was open")
			}
		}
	}
	split := newSplitDecider(
		answerWith("done", map[decisionKind]string{decisionStepDone: "done"}),
		answerWith("risk", map[decisionKind]string{decisionRisk: "safe", decisionNeedsReplan: "continue"}),
	)
	r := newLineRun(t, desktop, provider, split)
	if _, _, err := r.run(context.Background(), "Look up member balance"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !r.exec.isPublished() || len(provider.Requests()) != 1 {
		t.Fatalf("published=%v requests=%d", r.exec.isPublished(), len(provider.Requests()))
	}
	// observe, step, plan, publish, desktop_guide_overlay and line_command; the
	// catalog tools only come with approved capabilities.
	if len(provider.Requests()[0].Tools) != 6 {
		t.Fatalf("planner was offered %d tools", len(provider.Requests()[0].Tools))
	}
	if got := desktop.acted(); len(got) != 2 || got[0].Kind != "set_value" || got[1].Kind != "press" {
		t.Fatalf("actions = %+v, want one set_value and one press", got)
	}
	raw, err := os.ReadFile(filepath.Join(r.entry.view.EvidenceDir, "discovered-capability.json"))
	if err != nil {
		t.Fatal(err)
	}
	program, err := workflow.Compile(raw)
	if err != nil || program.Capability().ID != "bank.balance" {
		t.Fatalf("published capability: %v", err)
	}
	events, err := json.Marshal(r.log.Events())
	if err != nil {
		t.Fatal(err)
	}
	records, err := json.Marshal(r.records)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"session log": string(events), "records": string(records)} {
		if strings.Contains(text, "SECRET-MEMBER-999") {
			t.Fatalf("sensitive input leaked into the %s", name)
		}
	}
	if !strings.Contains(string(events), "step_done=done") {
		t.Fatal("the decider's advice did not reach the planner")
	}
	if _, err := session.RestoreLog(r.log.Events()); err != nil {
		t.Fatalf("session.RestoreLog: %v", err)
	}
}

func TestStreamingDiscoveryChangeEffectRequiresHumanApproval(t *testing.T) {
	for name, line := range map[string]string{
		"named":         `step {"kind":"press","name":"Confirm creation","rationale":"Create","stability":"semantic"}`,
		"by strategy":   `step {"kind":"press","name":"Next","strategies":[{"role":"button","name":"confirm creation"}],"rationale":"Next","stability":"semantic"}`,
		"by coordinate": "click 95 70",
	} {
		t.Run(name, func(t *testing.T) {
			desktop := newFakeStreamingDesktop(t, false)
			if name == "by strategy" {
				desktop.nodes[3].Name = "confirm creation"
			}
			r := newLineRun(t, desktop, lineTurns(StreamLineTurn{Chunks: []string{"observe\n"}}, StreamLineTurn{Chunks: []string{line + "\n"}}), nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished := make(chan error, 1)
			go func() { _, _, err := r.run(ctx, "create account"); finished <- err }()
			waitForCondition(t, 10*time.Second, "approval gate", func() bool {
				r.entry.mu.Lock()
				run := r.entry.run
				r.entry.mu.Unlock()
				return run != nil && run.Snapshot().Phase == workflow.AwaitingApproval
			})
			if got := desktop.acted(); len(got) != 0 {
				t.Fatalf("change ran without a human: %+v", got)
			}
			r.entry.mu.Lock()
			run, program := r.entry.run, r.entry.program
			r.entry.mu.Unlock()
			state := run.Snapshot()
			if err := run.Send(ctx, computer.Control{Kind: "deny", Epoch: state.Epoch, ActionID: state.ActionID(program), ObservationID: state.Observation.ID}); err != nil {
				t.Fatal(err)
			}
			if err := <-finished; err == nil {
				t.Fatal("denied change reported success")
			}
			if len(desktop.acted()) != 0 || len(desktop.approvals) != 0 {
				t.Fatalf("denied change reached the desktop: acts=%d grants=%d", len(desktop.actions), len(desktop.approvals))
			}
		})
	}
}

func TestStreamDropPreDispatchRetriesAutomatically(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(
		StreamLineTurn{Chunks: []string{"<think>planning...</think>\n", "observe\n", "x"}, DropAfterIdx: 2, DropErr: "tls: bad record mac"},
		StreamLineTurn{Chunks: []string{"observe\n", searchLine}},
		StreamLineTurn{Chunks: []string{"Finished.\n"}},
	)
	r := newLineRun(t, desktop, provider, nil)
	if _, _, err := r.run(context.Background(), "search the member"); err != nil {
		t.Fatalf("a drop before any step must be retried: %v", err)
	}
	if n := countStreamRetries(r.log.Events()); n != 1 {
		t.Fatalf("stream retries = %d, want 1", n)
	}
	if got := desktop.acted(); len(got) != 1 {
		t.Fatalf("actions = %+v, want one", got)
	}
}

func TestStreamDropPostAckNeverReplaysAndInvokesReconciliation(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(
		StreamLineTurn{Chunks: []string{"observe\n", searchLine, searchLine}, DropAfterIdx: 2, DropErr: "unexpected EOF"},
		StreamLineTurn{Chunks: []string{searchLine}},
	)
	r := newLineRun(t, desktop, provider, nil)
	_, _, err := r.run(context.Background(), "search the member")
	if err == nil || !strings.Contains(err.Error(), "not replayed") {
		t.Fatalf("err = %v", err)
	}
	if n := len(provider.Requests()); n != 1 {
		t.Fatalf("provider requests = %d, want 1", n)
	}
	if got := desktop.acted(); len(got) != 1 {
		t.Fatalf("actions = %+v, want one", got)
	}
	warned := 0
	for _, rec := range r.records {
		if rec.Kind == "warning" && rec.Stage == "stream_drop_post_ack" {
			warned++
		}
	}
	var reconciled Reconciliation
	if raw, err := os.ReadFile(filepath.Join(r.entry.view.EvidenceDir, "reconciliation.json")); err != nil || json.Unmarshal(raw, &reconciled) != nil {
		t.Fatalf("read reconciliation: %v", err)
	}
	if warned != 1 || reconciled.Status != "observed" || reconciled.Acceptance != "incomplete" {
		t.Fatalf("warnings=%d reconciliation=%+v", warned, reconciled)
	}
	if r.entry.view.State.Phase != workflow.Unknown {
		t.Fatalf("phase = %q, want unknown", r.entry.view.State.Phase)
	}
	if again := r.exec.execute(context.Background(), "desktop_step", json.RawMessage(strings.TrimPrefix(strings.TrimSpace(searchLine), "step "))); !again.IsError {
		t.Fatal("a step ran after the outcome became unknown")
	}
}

func TestStreamedLinesStopAfterAFailureOrReplan(t *testing.T) {
	t.Run("failure is fed back", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		provider := lineTurns(
			StreamLineTurn{Chunks: []string{"Observe the window first.\nobserve\ntype \"literal\"\n", searchLine}},
			StreamLineTurn{Chunks: []string{"All finished.\n"}},
		)
		r := newLineRun(t, desktop, provider, nil)
		if _, _, err := r.run(context.Background(), "search the member"); err != nil {
			t.Fatal(err)
		}
		if got := desktop.acted(); len(got) != 0 {
			t.Fatalf("a line after a failed one ran: %+v", got)
		}
		history, err := json.Marshal(provider.Requests()[1].Messages)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(history), "type is not available") || !strings.Contains(string(history), "not run: an earlier command") {
			t.Fatalf("the model was not told why: %s", history)
		}
	})
	t.Run("replan", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		split := newSplitDecider(nil, answerWith("risk", map[decisionKind]string{decisionRisk: "safe", decisionNeedsReplan: "replan"}))
		r := newLineRun(t, desktop, lineTurns(StreamLineTurn{Chunks: []string{searchLine, searchLine}}, StreamLineTurn{Chunks: []string{"ok\n"}}), split)
		if _, _, err := r.run(context.Background(), "search the member"); err != nil {
			t.Fatal(err)
		}
		if got := desktop.acted(); len(got) != 1 {
			t.Fatalf("actions = %d, want 1 before the replan", len(got))
		}
	})
	t.Run("risky step is not dispatched", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		split := newSplitDecider(nil, answerWith("risk", map[decisionKind]string{decisionRisk: "risky"}))
		r := newLineRun(t, desktop, lineTurns(StreamLineTurn{Chunks: []string{searchLine}}, StreamLineTurn{Chunks: []string{"ok\n"}}), split)
		if _, _, err := r.run(context.Background(), "search the member"); err != nil {
			t.Fatal(err)
		}
		if got := desktop.acted(); len(got) != 0 {
			t.Fatalf("flagged step ran: %+v", got)
		}
	})
}

func TestStreamedClickResolvesToTheNamedControl(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(StreamLineTurn{Chunks: []string{"click 5 5\n"}}, StreamLineTurn{Chunks: []string{"observe\nclick 5 5\n"}}, StreamLineTurn{Chunks: []string{"click 5 25\n"}}, StreamLineTurn{Chunks: []string{"ok\n"}})
	r := newLineRun(t, desktop, provider, nil)
	if _, _, err := r.run(context.Background(), "search the member"); err != nil {
		t.Fatal(err)
	}
	// The first two clicks point at a screen the model has not been shown: the
	// second one's capture was taken while its answer was being written.
	if got := desktop.acted(); len(got) != 1 || got[0].TargetID != "n-search" || got[0].Kind != "press" || got[0].X != nil {
		t.Fatalf("actions = %+v", got)
	}
}

func TestDiscoveryFastPathRunsOneCommandWithoutAModel(t *testing.T) {
	t.Run("executed", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		provider := lineTurns()
		r := newLineRun(t, desktop, provider, nil)
		_, fast, err := r.run(context.Background(), "press Search")
		if err != nil || !fast.completed || fast.hits != 1 || len(provider.Requests()) != 0 {
			t.Fatalf("fast=%+v err=%v requests=%d", fast, err, len(provider.Requests()))
		}
		if got := desktop.acted(); len(got) != 1 || got[0].TargetID != "n-search" {
			t.Fatalf("actions = %+v", got)
		}
	})
	t.Run("scroll", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		r := newLineRun(t, desktop, lineTurns(), nil)
		if _, fast, err := r.run(context.Background(), "scroll down 4 in Search"); err != nil || !fast.completed {
			t.Fatalf("fast=%+v err=%v", fast, err)
		}
		if got := desktop.acted(); len(got) != 1 || got[0].Kind != "scroll" || got[0].ScrollY == nil || *got[0].ScrollY != 4 {
			t.Fatalf("actions = %+v", got)
		}
	})
	t.Run("a failed action keeps its cause and is not retried", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		desktop.actErr = errors.New("broker refused the press")
		provider := lineTurns(StreamLineTurn{Chunks: []string{searchLine}})
		r := newLineRun(t, desktop, provider, nil)
		_, fast, err := r.run(context.Background(), "press Search")
		if err == nil || !strings.Contains(err.Error(), "discovery stopped after executed step") || fast.completed {
			t.Fatalf("fast=%+v err=%v", fast, err)
		}
		if len(provider.Requests()) != 0 {
			t.Fatal("the planner ran after a failed action")
		}
	})
	t.Run("a target hint reaches the planner", func(t *testing.T) {
		desktop := newFakeStreamingDesktop(t, false)
		provider := lineTurns(StreamLineTurn{Chunks: []string{"ok\n"}})
		split := newSplitDecider(nil, answerWith("risk", map[decisionKind]string{decisionRouteTarget: "Search"}))
		r := newLineRun(t, desktop, provider, split)
		if _, fast, err := r.run(context.Background(), "press the lookup button"); err != nil || fast.completed {
			t.Fatalf("fast=%+v err=%v", fast, err)
		}
		if text := provider.Requests()[0].Messages[0].Text(); !strings.Contains(text, `Advisory: the task may mean the control "Search"`) {
			t.Fatalf("no hint in %q", text)
		}
		if len(desktop.acted()) != 0 {
			t.Fatal("a routed target acted by itself")
		}
	})
}

func TestAXWakeupTriggersImmediatelyWithout100msSleep(t *testing.T) {
	wakeup := NewAXWakeup()
	initialVal := "$0.00"
	updatedVal := "$125.00"
	sameScreenshot := &computer.Screenshot{MIMEType: "image/png", Base64: "identical-pixels", Width: 100, Height: 80}

	obs1 := computer.Observation{
		ID:         "obs-1",
		Nodes:      []computer.Node{{ID: "bal", Role: "text_field", Name: "Balance", Value: &initialVal, Enabled: true}},
		Screenshot: sameScreenshot,
	}
	wakeup.Notify(obs1)
	prevFP := AXElementFingerprint(obs1.Nodes)

	start := time.Now()
	go func() {
		time.Sleep(5 * time.Millisecond)
		// Same screenshot bytes (no pixel diff), only ax.elements changed.
		wakeup.Notify(computer.Observation{
			ID:         "obs-2",
			Nodes:      []computer.Node{{ID: "bal", Role: "text_field", Name: "Balance", Value: &updatedVal, Enabled: true}},
			Screenshot: sameScreenshot,
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	got, changed, err := wakeup.WaitForChange(ctx, prevFP, nil)
	elapsed := time.Since(start)
	if err != nil || !changed || got.ID != "obs-2" {
		t.Fatalf("WaitForChange = (%+v, %t, %v)", got, changed, err)
	}
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("AX wakeup took %s, expected immediate wake well below 100ms polling sleep", elapsed)
	}
}

func BenchmarkAXWakeupNotification(b *testing.B) {
	wakeup := NewAXWakeup()
	v1 := "0"
	wakeup.Notify(computer.Observation{ID: "init", Nodes: []computer.Node{{ID: "n1", Role: "text_field", Name: "Status", Value: &v1}}})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, prevFP, _ := wakeup.Latest()
		val := fmt.Sprintf("%d", i+1)
		go wakeup.Notify(computer.Observation{
			ID:    val,
			Nodes: []computer.Node{{ID: "n1", Role: "text_field", Name: "Status", Value: &val}},
		})
		if _, _, err := wakeup.WaitForChange(context.Background(), prevFP, nil); err != nil {
			b.Fatal(err)
		}
	}
}
