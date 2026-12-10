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
	gets           int
	finished       bool
	finalPhase     workflow.Phase
	controls       []computer.Control
	actSpecs       []string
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
	f.gets++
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
func (f *fakeHost) ActHuman(_ context.Context, _ string, spec string) error {
	f.mu.Lock()
	f.actSpecs = append(f.actSpecs, spec)
	f.mu.Unlock()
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

func TestFormatGatePromptIncludesWindowAndStepContext(t *testing.T) {
	v := view(workflow.AwaitingApproval, 5, "act-7", "obs-7")
	v.Controller = "agent"
	v.State.Reason = "needs human sign-off"
	v.State.StepIndex = 1
	v.Observation = &computer.Observation{
		Window: computer.Window{Title: "Acme Bank - Transfer"},
	}
	v.Capability = workflow.Capability{
		Steps: []workflow.Step{
			{ID: "s0", Kind: "type", Target: "Amount", Effect: "local"},
			{ID: "s1", Kind: "press", Target: "Submit", Effect: "side_effect"},
		},
	}
	got := formatGatePrompt(v)
	for _, want := range []string{
		"awaiting_approval: action=act-7 observation=obs-7 epoch=5 controller=agent reason=needs human sign-off",
		"window: Acme Bank - Transfer",
		"step: press -> Submit (effect: side_effect)",
		"assist",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("prompt missing %q:\n%s", want, got)
		}
	}
}

func TestFormatGatePromptOmitsMissingContext(t *testing.T) {
	cases := []struct {
		name string
		view func() app.RunView
	}{
		{
			name: "nil observation and empty steps",
			view: func() app.RunView {
				return view(workflow.AwaitingApproval, 1, "act-1", "obs-1")
			},
		},
		{
			name: "empty window title",
			view: func() app.RunView {
				v := view(workflow.AwaitingApproval, 1, "act-1", "obs-1")
				v.Observation = &computer.Observation{Window: computer.Window{Title: "   "}}
				return v
			},
		},
		{
			name: "negative step index",
			view: func() app.RunView {
				v := view(workflow.AwaitingApproval, 1, "act-1", "obs-1")
				v.State.StepIndex = -1
				v.Capability = workflow.Capability{Steps: []workflow.Step{{Kind: "press", Target: "Submit", Effect: "side_effect"}}}
				return v
			},
		},
		{
			name: "out of bounds step index",
			view: func() app.RunView {
				v := view(workflow.AwaitingApproval, 1, "act-1", "obs-1")
				v.State.StepIndex = 3
				v.Capability = workflow.Capability{Steps: []workflow.Step{{Kind: "press", Target: "Submit", Effect: "side_effect"}}}
				return v
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatGatePrompt(tc.view())
			if strings.Contains(got, "window:") {
				t.Fatalf("unexpected window line in fallback prompt:\n%s", got)
			}
			if strings.Contains(got, "step:") {
				t.Fatalf("unexpected step line in fallback prompt:\n%s", got)
			}
			if !strings.Contains(got, "assist") {
				t.Fatalf("fallback prompt missing assist command:\n%s", got)
			}
		})
	}
}

func TestInteractiveWatchDisplaysGateContext(t *testing.T) {
	v := view(workflow.AwaitingApproval, 3, "act-3", "obs-3")
	v.State.StepIndex = 0
	v.Observation = &computer.Observation{
		Window: computer.Window{Title: "Settings - Security"},
	}
	v.Capability = workflow.Capability{
		Steps: []workflow.Step{
			{ID: "s0", Kind: "click", Target: "Confirm", Effect: "external"},
		},
	}
	h := &fakeHost{finishOnCancel: true, views: []app.RunView{v}}
	input := make(chan string, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		input <- "cancel"
	}()
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := watchRun(ctx, h, "run-1", watchOptions{lines: input, stdinTTY: true, stdout: &stdout, stderr: &stderr, poll: time.Millisecond, cancelGrace: time.Second}); err != nil {
		t.Fatalf("watchRun: %v", err)
	}
	out := stderr.String()
	for _, want := range []string{
		"window: Settings - Security",
		"step: click -> Confirm (effect: external)",
		"assist",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stderr missing %q:\n%s", want, out)
		}
	}
}

func TestOperatorLineReportsInvalidCommand(t *testing.T) {
	h := &fakeHost{views: []app.RunView{view(workflow.AwaitingApproval, 4, "act-9", "o-9")}}
	var stderr bytes.Buffer
	err := operatorLine(context.Background(), h, "run-1", "aprove", watchOptions{stdinTTY: true, stderr: &stderr})
	if err != nil {
		t.Fatalf("operatorLine: %v", err)
	}
	if len(h.kinds()) != 0 {
		t.Fatalf("invalid command sent controls %v, want none", h.kinds())
	}
	out := stderr.String()
	for _, want := range []string{`"aprove"`, "assist", "approve"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stderr missing %q:\n%s", want, out)
		}
	}
}

func TestOperatorLineIgnoresBlankLines(t *testing.T) {
	h := &fakeHost{views: []app.RunView{view(workflow.AwaitingApproval, 4, "act-9", "o-9")}}
	var stderr bytes.Buffer
	for _, blank := range []string{"", "   ", "\t \r\n"} {
		if err := operatorLine(context.Background(), h, "run-1", blank, watchOptions{stdinTTY: true, stderr: &stderr}); err != nil {
			t.Fatalf("operatorLine(%q): %v", blank, err)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("blank lines wrote to stderr: %q", stderr.String())
	}
	if h.gets != 0 {
		t.Fatalf("blank lines called Get %d times, want 0", h.gets)
	}
	if len(h.kinds()) != 0 {
		t.Fatalf("blank lines sent controls %v, want none", h.kinds())
	}
}

func TestOperatorLineValidatesActSpec(t *testing.T) {
	h := &fakeHost{views: []app.RunView{view(workflow.AwaitingApproval, 4, "act-9", "o-9")}}
	var stderr bytes.Buffer
	for _, empty := range []string{"act", "act   ", "ACT\t "} {
		if err := operatorLine(context.Background(), h, "run-1", empty, watchOptions{stdinTTY: true, stderr: &stderr}); err != nil {
			t.Fatalf("operatorLine(%q): %v", empty, err)
		}
	}
	if len(h.kinds()) != 0 {
		t.Fatalf("empty act sent controls %v, want none", h.kinds())
	}
	if strings.Count(stderr.String(), "act needs a spec") != 3 {
		t.Fatalf("expected 3 empty-act errors on stderr, got:\n%s", stderr.String())
	}
	stderr.Reset()
	if err := operatorLine(context.Background(), h, "run-1", "act press Submit", watchOptions{stdinTTY: true, stderr: &stderr}); err != nil {
		t.Fatalf("operatorLine valid act: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("valid act wrote unexpected stderr: %q", stderr.String())
	}
	if got := strings.Join(h.kinds(), ","); got != "act" {
		t.Fatalf("controls %s, want act", got)
	}
	if len(h.actSpecs) != 1 || h.actSpecs[0] != "press Submit" {
		t.Fatalf("act specs %v, want [press Submit]", h.actSpecs)
	}
}
