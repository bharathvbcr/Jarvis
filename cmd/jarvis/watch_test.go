package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// fakeHost plays a scripted run: GetSince steps through views and holds the
// last; a cancel control ends the run when finishOnCancel is set.
type fakeHost struct {
	mu             sync.Mutex
	views          []app.RunView
	i              int
	finishOnCancel bool
	finishOn       string // a control kind that completes the run
	finishAfter    int    // complete after this many polls; 0 never
	polls          int
	finished       bool
	finalPhase     workflow.Phase
	controls       []computer.Control
}

func view(phase workflow.Phase, epoch uint64, action, observation string) app.RunView {
	v := app.RunView{RunID: "run-1", PendingActionID: action}
	v.State.Phase, v.State.Epoch, v.State.Observation.ID = phase, epoch, observation
	return v
}

func (f *fakeHost) current() app.RunView {
	if f.finished {
		phase := f.finalPhase
		if phase == "" {
			phase = workflow.Cancelled
		}
		v := view(phase, f.views[f.i].State.Epoch, "", "")
		v.Finished = true
		return v
	}
	return f.views[f.i]
}
func (f *fakeHost) Get(string) (app.RunView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current(), nil
}
func (f *fakeHost) GetSince(string, int) (app.RunView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	if f.finishAfter > 0 && f.polls > f.finishAfter && !f.finished {
		f.finished, f.finalPhase = true, workflow.Completed
	}
	v := f.current()
	if f.i < len(f.views)-1 {
		f.i++
	}
	return v, nil
}
func (f *fakeHost) record(c computer.Control) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.controls = append(f.controls, c)
	if c.Kind == "cancel" && f.finishOnCancel {
		f.finished = true
	}
	if f.finishOn != "" && c.Kind == f.finishOn {
		f.finished, f.finalPhase = true, workflow.Completed
	}
}
func (f *fakeHost) Control(_ context.Context, _ string, c computer.Control) error {
	f.record(c)
	return nil
}
func (f *fakeHost) Assist(string) error { f.record(computer.Control{Kind: "assist"}); return nil }
func (f *fakeHost) Takeover(context.Context, string) error {
	f.record(computer.Control{Kind: "takeover"})
	return nil
}
func (f *fakeHost) Handback(context.Context, string) error {
	f.record(computer.Control{Kind: "handback"})
	return nil
}
func (f *fakeHost) ActHuman(context.Context, string, string) error {
	f.record(computer.Control{Kind: "act"})
	return nil
}
func (f *fakeHost) kinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.controls {
		out = append(out, c.Kind)
	}
	return out
}

func exitCode(err error) int {
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	if err != nil {
		return exitFailed
	}
	return 0
}

func TestEventsModeCancelsAtApprovalAndExitsNeedsHuman(t *testing.T) {
	h := &fakeHost{finishOnCancel: true, views: []app.RunView{
		view(workflow.Observing, 1, "", "o-0"),
		view(workflow.AwaitingApproval, 3, "act-1", "o-1"),
	}}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{events: true, stdout: &stdout, stderr: &stderr, poll: time.Millisecond, cancelGrace: 5 * time.Second})
	if exitCode(err) != exitNeedsHuman {
		t.Fatalf("exit %d (%v), want %d", exitCode(err), err, exitNeedsHuman)
	}
	if len(h.controls) != 1 || h.controls[0].Kind != "cancel" || h.controls[0].Epoch != 3 {
		t.Fatalf("controls %+v, want one cancel at epoch 3", h.controls)
	}
	var events []runEvent
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var e runEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("stdout line is not one JSON event: %q", line)
		}
		events = append(events, e)
	}
	var names []string
	for _, e := range events {
		names = append(names, e.Event+":"+e.Phase)
	}
	want := "phase:observing phase:awaiting_approval needs_human:awaiting_approval finished:cancelled"
	if strings.Join(names, " ") != want {
		t.Fatalf("events %v, want %s", names, want)
	}
	if gate := events[2]; gate.ActionID != "act-1" || gate.ObservationID != "o-1" || gate.Epoch != 3 {
		t.Fatalf("needs_human event %+v does not name the gate", gate)
	}
	if events[3].Run == nil || !events[3].Run.Finished {
		t.Fatal("finished event does not carry the final run view")
	}
}

func TestEventsModeBoundsTheWaitAfterCancelling(t *testing.T) {
	h := &fakeHost{views: []app.RunView{view(workflow.Paused, 2, "", "o-1")}}
	var stdout bytes.Buffer
	start := time.Now()
	err := watchRun(context.Background(), h, "run-1", watchOptions{events: true, stdout: &stdout, stderr: &stdout, poll: time.Millisecond, cancelGrace: 50 * time.Millisecond})
	if exitCode(err) != exitNeedsHuman || time.Since(start) > 5*time.Second {
		t.Fatalf("exit %d after %s (%v), want %d promptly", exitCode(err), time.Since(start), err, exitNeedsHuman)
	}
}

func operatorRun(t *testing.T, tty bool, lines ...string) (*fakeHost, string) {
	t.Helper()
	h := &fakeHost{finishOnCancel: true, views: []app.RunView{view(workflow.AwaitingApproval, 4, "act-9", "o-9")}}
	input := make(chan string, len(lines))
	for _, line := range lines {
		input <- line
	}
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A long poll lets every queued line reach the run before the first tick.
	if err := watchRun(ctx, h, "run-1", watchOptions{lines: input, stdinTTY: tty, stdout: &stdout, stderr: &stderr, poll: 200 * time.Millisecond, cancelGrace: time.Second}); err != nil {
		t.Fatalf("run: %v", err)
	}
	return h, stderr.String()
}

func TestPipedStdinCannotApproveOrAct(t *testing.T) {
	h, stderr := operatorRun(t, false, "approve", "APPROVE", "resume", "takeover", "handback", "assist", "act click Confirm", "cancel")
	if got := strings.Join(h.kinds(), ","); got != "cancel" {
		t.Fatalf("piped stdin sent controls %s, want only cancel", got)
	}
	if strings.Count(stderr, "refused") != 7 {
		t.Fatalf("each human-only line should be refused on stderr; got:\n%s", stderr)
	}
}

func TestTerminalStdinStillApproves(t *testing.T) {
	h, _ := operatorRun(t, true, "approve", "cancel")
	if got := strings.Join(h.kinds(), ","); got != "approve,cancel" {
		t.Fatalf("terminal stdin sent %s, want approve,cancel", got)
	}
	if c := h.controls[0]; c.ActionID != "act-9" || c.ObservationID != "o-9" || c.Epoch != 4 {
		t.Fatalf("approve %+v is not bound to the pending action", c)
	}
}

// Piped stdin that reaches EOF in the default mode can never answer, so a gate
// is cancelled rather than waited on until the run's own timeout.
func TestDefaultModeCancelsAtAGateOnceStdinEnds(t *testing.T) {
	h := &fakeHost{finishOnCancel: true, views: []app.RunView{view(workflow.AwaitingApproval, 6, "act-2", "o-2")}}
	input := make(chan string)
	close(input)
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := watchRun(ctx, h, "run-1", watchOptions{lines: input, stdout: &stdout, stderr: &stderr, poll: time.Millisecond, cancelGrace: time.Second})
	if ctx.Err() != nil || exitCode(err) != exitNeedsHuman {
		t.Fatalf("exit %d (%v): want a prompt cancel with exit %d, not a wait at the gate", exitCode(err), err, exitNeedsHuman)
	}
	if got := strings.Join(h.kinds(), ","); got != "cancel" || h.controls[0].Epoch != 6 {
		t.Fatalf("controls %+v, want one cancel at epoch 6", h.controls)
	}
}

func TestGateKeysOfDifferentGatesDiffer(t *testing.T) {
	a := view(workflow.AwaitingApproval, 2, "a1", "")
	b := view(workflow.AwaitingApproval, 2, "a", "1")
	if gateKey(a) == gateKey(b) {
		t.Fatalf("two gates share the key %q", gateKey(a))
	}
}

func discoveryProgressView(step, actions int, activeTool, lastTool, lastStatus string, committed, remaining, elapsed int64, finished bool) app.RunView {
	phase := workflow.Phase("discovering")
	if finished {
		phase = workflow.Completed
	}
	return app.RunView{
		RunID:    "disc-1",
		Finished: finished,
		State:    workflow.State{Phase: phase, Epoch: 1},
		DiscoveryProgress: &app.DiscoveryProgress{
			ModelSteps:     step,
			MaxModelSteps:  40,
			DesktopActions: actions,
			MaxActions:     40,
			ActiveTool:     activeTool,
			LastTool:       lastTool,
			LastToolStatus: lastStatus,
			Usage:          app.DiscoveryUsage{InputTokens: step * 100, OutputTokens: step * 25},
			ElapsedMS:      elapsed,
			Budget: app.DiscoveryBudgetSummary{
				CommittedNanoUSD: committed,
				SoftCapNanoUSD:   25_000_000_000,
				RemainingNanoUSD: remaining,
			},
		},
	}
}

func TestWatchRunDefaultModePrintsDiscoveryProgressToStderrAndKeepsStdoutJSON(t *testing.T) {
	h := &fakeHost{views: []app.RunView{
		discoveryProgressView(1, 0, "desktop_observe", "", "", 100_000_000, 24_900_000_000, 150, false),
		// Only ElapsedMS changed: should be deduplicated.
		discoveryProgressView(1, 0, "desktop_observe", "", "", 100_000_000, 24_900_000_000, 300, false),
		discoveryProgressView(2, 1, "desktop_step", "desktop_observe", "ok", 250_000_000, 24_750_000_000, 450, false),
		discoveryProgressView(3, 1, "", "capability_publish", "ok", 400_000_000, 24_600_000_000, 600, true),
	}}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "disc-1", watchOptions{stdout: &stdout, stderr: &stderr, poll: time.Millisecond, cancelGrace: time.Second})
	if err != nil {
		t.Fatalf("watchRun failed: %v", err)
	}
	// Stdout must remain strictly the final RunView JSON document.
	var final app.RunView
	if err := json.Unmarshal(stdout.Bytes(), &final); err != nil {
		t.Fatalf("stdout is not a single valid RunView JSON document: %v\n%s", err, stdout.String())
	}
	if !final.Finished || final.DiscoveryProgress == nil || final.DiscoveryProgress.ModelSteps != 3 {
		t.Fatalf("unexpected final RunView: %+v", final)
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d progress lines on stderr, want 3 (deduplicating idle tick):\n%s", len(lines), stderr.String())
	}
	if !strings.Contains(lines[0], "step 1/40") || !strings.Contains(lines[0], "tool=desktop_observe") || !strings.Contains(lines[0], "$24.90 left") {
		t.Fatalf("unexpected first stderr progress line: %q", lines[0])
	}
	if !strings.Contains(lines[1], "step 2/40") || !strings.Contains(lines[1], "actions 1/40") || !strings.Contains(lines[1], "tool=desktop_step") {
		t.Fatalf("unexpected second stderr progress line: %q", lines[1])
	}
	if !strings.Contains(lines[2], "step 3/40") || !strings.Contains(lines[2], "last=capability_publish(ok)") {
		t.Fatalf("unexpected third stderr progress line: %q", lines[2])
	}
}

func TestWatchRunEventsModeEmitsProgressBeforeFinished(t *testing.T) {
	h := &fakeHost{views: []app.RunView{
		discoveryProgressView(1, 0, "desktop_observe", "", "", 100_000_000, 24_900_000_000, 150, false),
		// Only ElapsedMS changed: should not emit duplicate progress event.
		discoveryProgressView(1, 0, "desktop_observe", "", "", 100_000_000, 24_900_000_000, 300, false),
		discoveryProgressView(2, 1, "", "capability_publish", "ok", 250_000_000, 24_750_000_000, 450, true),
	}}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "disc-1", watchOptions{events: true, stdout: &stdout, stderr: &stderr, poll: time.Millisecond, cancelGrace: time.Second})
	if err != nil {
		t.Fatalf("watchRun --events failed: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected no stderr progress lines in --events mode, got:\n%s", stderr.String())
	}
	var events []runEvent
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var e runEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		events = append(events, e)
	}
	var progressEvents []runEvent
	finishedIdx := -1
	for i, e := range events {
		if e.Event == "progress" {
			if finishedIdx != -1 {
				t.Fatal("progress event emitted after finished")
			}
			progressEvents = append(progressEvents, e)
		}
		if e.Event == "finished" {
			finishedIdx = i
		}
	}
	if finishedIdx == -1 {
		t.Fatal("missing finished event")
	}
	if len(progressEvents) != 2 {
		t.Fatalf("got %d progress events, want 2: %+v", len(progressEvents), progressEvents)
	}
	if progressEvents[0].Progress == nil || progressEvents[0].Progress.ActiveTool != "desktop_observe" || progressEvents[0].Progress.Budget.SoftCapNanoUSD != 25_000_000_000 {
		t.Fatalf("unexpected first progress event: %+v", progressEvents[0])
	}
	if progressEvents[1].Progress == nil || progressEvents[1].Progress.LastTool != "capability_publish" || progressEvents[1].Progress.ModelSteps != 2 {
		t.Fatalf("unexpected second progress event: %+v", progressEvents[1])
	}
}
