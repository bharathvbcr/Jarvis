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

func TestWatchRunDiscoveryHeartbeatOnPhaseGenAndInterval(t *testing.T) {
	v0 := view(workflow.Observing, 1, "", "o-0")
	v1 := view(workflow.Observing, 1, "", "o-0")
	v1.ProgramGeneration = 1
	v2 := view(workflow.Observing, 1, "", "o-0")
	v2.ProgramGeneration = 1 // unchanged: should only emit once 10s interval passes
	v3 := view(workflow.Observing, 1, "", "o-0")
	v3.ProgramGeneration = 1 // unchanged after 10s: triggers periodic heartbeat
	v4 := view(workflow.Acting, 1, "", "o-1")
	v4.ProgramGeneration = 2

	h := &fakeHost{
		finishAfter: 5,
		views:       []app.RunView{v0, v1, v2, v3, v4},
	}

	var mu sync.Mutex
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	// Timestamps returned by now():
	// call 0: startedAt (0s)
	// call 1: v0 (1s) -> first tick emits (phase=observing, actions=0/40)
	// call 2: v1 (2s) -> ProgramGeneration 0->1 emits (actions=1/40)
	// call 3: v2 (5s) -> unchanged & <10s since 2s -> suppressed
	// call 4: v3 (13s) -> unchanged & >=10s since 2s -> interval heartbeat emits
	// call 5: v4 (14s) -> phase & gen changed -> emits (phase=acting, actions=2/40)
	// call 6: finished (15s) -> phase changed to completed -> emits final line
	offsets := []time.Duration{
		0,
		1 * time.Second,
		2 * time.Second,
		5 * time.Second,
		13 * time.Second,
		14 * time.Second,
		15 * time.Second,
	}
	nowIdx := 0
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		if nowIdx >= len(offsets) {
			return base.Add(offsets[len(offsets)-1])
		}
		d := offsets[nowIdx]
		nowIdx++
		return base.Add(d)
	}

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := watchRun(ctx, h, "run-1", watchOptions{
		stdout:    &stdout,
		stderr:    &stderr,
		poll:      time.Millisecond,
		discovery: true,
		heartbeat: 10 * time.Second,
		now:       clock,
		budgetSnapshot: func(context.Context) (app.CampaignBudget, error) {
			return app.CampaignBudget{
				CommittedUSD: "$0.42",
				SoftCapUSD:   "$25.00",
				RemainingUSD: "$24.58",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("watchRun failed: %v", err)
	}

	// Stdout must remain strictly the final RunView JSON document.
	var finalView app.RunView
	if err := json.Unmarshal(stdout.Bytes(), &finalView); err != nil {
		t.Fatalf("stdout is not a single valid RunView JSON: %v\n%s", err, stdout.String())
	}
	if !finalView.Finished {
		t.Fatalf("expected finished RunView on stdout, got %+v", finalView)
	}

	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d stderr heartbeat lines, want 5:\n%s", len(lines), stderr.String())
	}
	wantSubstrings := []string{
		"elapsed=1s phase=observing actions=0/40 spend=$0.42/$25.00 remaining=$24.58",
		"elapsed=2s phase=observing actions=1/40 spend=$0.42/$25.00 remaining=$24.58",
		"elapsed=13s phase=observing actions=1/40 spend=$0.42/$25.00 remaining=$24.58",
		"elapsed=14s phase=acting actions=2/40 spend=$0.42/$25.00 remaining=$24.58",
		"elapsed=15s phase=completed actions=0/40 spend=$0.42/$25.00 remaining=$24.58",
	}
	for i, want := range wantSubstrings {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %q, want substring %q", i, lines[i], want)
		}
	}
}

func TestWatchRunDiscoveryHeartbeatEmitsOnFastFinish(t *testing.T) {
	done := view(workflow.Completed, 1, "", "o-1")
	done.Finished = true
	done.ProgramGeneration = 3
	h := &fakeHost{views: []app.RunView{done}}

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := watchRun(ctx, h, "run-1", watchOptions{
		stdout:    &stdout,
		stderr:    &stderr,
		poll:      time.Millisecond,
		discovery: true,
		budgetSnapshot: func(context.Context) (app.CampaignBudget, error) {
			return app.CampaignBudget{
				CommittedUSD: "$0.00",
				SoftCapUSD:   "$25.00",
				RemainingUSD: "$25.00",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("watchRun failed: %v", err)
	}
	out := stderr.String()
	if !strings.Contains(out, "discover:") || !strings.Contains(out, "actions=3/40") || !strings.Contains(out, "spend=$0.00/$25.00") {
		t.Fatalf("expected stderr heartbeat on fast finish, got %q", out)
	}
	var finalView app.RunView
	if err := json.Unmarshal(stdout.Bytes(), &finalView); err != nil || !finalView.Finished {
		t.Fatalf("stdout is not valid finished RunView JSON: err=%v out=%s", err, stdout.String())
	}
}

func TestWatchRunDiscoveryHeartbeatSurvivesBudgetError(t *testing.T) {
	done := view(workflow.Completed, 1, "", "o-1")
	done.Finished = true
	h := &fakeHost{views: []app.RunView{done}}

	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		stdout:    &stdout,
		stderr:    &stderr,
		poll:      time.Millisecond,
		discovery: true,
		budgetSnapshot: func(context.Context) (app.CampaignBudget, error) {
			return app.CampaignBudget{}, errors.New("lock busy")
		},
	})
	if err != nil {
		t.Fatalf("watchRun should not fail when budget read errors: %v", err)
	}
	if !strings.Contains(stderr.String(), "spend=unavailable") {
		t.Fatalf("expected fallback spend=unavailable on stderr, got %q", stderr.String())
	}
}
