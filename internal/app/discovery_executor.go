package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// discoverySettleWait bounds how long a step waits for a pushed accessibility
// change before it captures. Only a desktop that pushes updates waits at all.
const discoverySettleWait = 150 * time.Millisecond

// The programs discovery runs on its way to a capability. They are never
// published.
const (
	discoveryStepCapability  = "discovery_step"
	discoveryReuseCapability = "discovery_reuse"
)

func isDiscoveryProgram(id string) bool {
	return id == discoveryStepCapability || id == discoveryReuseCapability
}

// discoveryExecutor runs the discovery tools. Tool calls, plans, streamed line
// commands, reused capabilities, a routed capability and the no-model fast path
// all go through it, so every desktop action takes the same route: a compiled
// program that validateProgram accepts, recorded by the run's Recorder, under
// computer.StartRun, whose run controller holds a change step for a person.
type discoveryExecutor struct {
	desktop    computer.Desktop
	session    computer.Session
	privacy    computer.PrivacyPolicy
	binding    tenantBinding
	unattended bool
	// mode is the session's mode. A dry run plans its steps and a guide draws
	// for a person; neither carries a step out. Empty means drive.
	mode     computer.SessionMode
	clocks   *discoveryClocks
	task     string
	params   []workflow.Parameter
	inputs   map[string]workflow.Value
	clean    func(string) string
	entry    *runEntry
	cancel   context.CancelFunc
	recorder *Recorder
	record   func(computer.Record) error
	// publish verifies and freezes a capability; last is the result of the
	// latest program that ran.
	publish func(ctx context.Context, c workflow.Capability, last computer.RunResult) ([]byte, error)
	// hints are the approved capabilities this discovery may search, and find
	// looks one of them up again just before it runs.
	hints      []catalogRouteMatch
	find       func(id, revision string) (catalogRouteMatch, error)
	splitter   *splitDecider
	repeat     *instant.RepeatState // the App's, so "again" can name an earlier run's scroll
	frameGate  *lumaFrameGate
	wakeup     *AXWakeup
	axPushed   bool
	attachment *liveAttachment
	operator   string

	// mu serializes tool execution; it is held while a step waits for a human.
	mu            sync.Mutex
	epoch         uint64
	closed        bool
	dispatched    int
	dropped       int
	dryRunStepIDs map[string]bool
	modeNotice    string
	targets       map[string]workflow.Selector
	steps         []workflow.Step
	actions       int
	committed     int
	published     bool
	planned       bool // a dry run has written its plan
	overlays      int
	first         *computer.Observation // the screen before anything was done
	last          *computer.Observation
	readbacks     []ReadbackVerdict
	watch         *actionWatch          // what the latest program's records say
	shown         *computer.Observation // the latest capture given to the model
	result        computer.RunResult
	stopErr       error
}

// discoveryToolResult is one executed tool plus what a caller streaming several
// commands needs to know before it runs the next one.
type discoveryToolResult struct {
	tools.Result
	// Replan is set when the split decider reports that the remaining planned
	// commands no longer fit the screen. It is advice and never an approval.
	Replan bool
	// Note is what was said about a step beside the screen after it.
	Note string
	// lost are the steps that were sent and are not kept.
	lost []workflow.Step
}

// message is what a caller that does not read the screen has to know.
func (r discoveryToolResult) message() string { return cmp.Or(r.Note, r.Text) }

func toolError(format string, args ...any) discoveryToolResult {
	return discoveryToolResult{Result: tools.Result{Text: fmt.Sprintf(format, args...), IsError: true}}
}

// startAXWakeup subscribes to pushed accessibility updates when the desktop
// offers them. The pinned computer.Client does not, so production captures use
// the bounded retry wait.
func (x *discoveryExecutor) startAXWakeup(ctx context.Context) {
	x.wakeup = NewAXWakeup()
	x.axPushed = AttachAXSource(ctx, x.desktop, x.privacy, x.wakeup)
}

// execute runs one named tool. Unknown names are refused.
func (x *discoveryExecutor) execute(ctx context.Context, name string, arguments json.RawMessage) discoveryToolResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.clocks.noteAnswer(time.Now())
	switch name {
	case "desktop_observe":
		o, err := x.capture(ctx)
		if err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		res := x.show(o)
		return discoveryToolResult{Result: res}
	case "desktop_step":
		var args discoveryStepArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.plan(ctx, []discoveryStepArgs{args})
	case "desktop_plan_execute":
		var args discoveryPlanArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.plan(ctx, args.Steps)
	case guideOverlayTool:
		var args discoveryOverlayArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.overlay(ctx, args)
	case "catalog_search":
		var args catalogSearchArgs
		if len(arguments) > 0 {
			if err := workflow.DecodeStrict(arguments, &args); err != nil {
				return toolError("%s", x.clean(err.Error()))
			}
		}
		return x.searchCatalog(args)
	case "capability_invoke":
		var args capabilityInvokeArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.invoke(ctx, args)
	case "capability_publish":
		var args discoveryPublishArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.publishCapability(ctx, args)
	default:
		return toolError("unsupported discovery tool %q", name)
	}
}

func (x *discoveryExecutor) runStep(ctx context.Context, args discoveryStepArgs) discoveryToolResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.plan(ctx, []discoveryStepArgs{args})
}

// runApproved runs a whole approved capability that the catalog router matched
// to the task, in place of a discovery. Nothing of it is kept for publishing.
func (x *discoveryExecutor) runApproved(ctx context.Context, program *workflow.Program) (computer.RunResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	capability := program.Capability()
	x.spend(len(capability.Steps))
	o, err := x.runProgram(ctx, program, capability)
	if err != nil {
		return x.result, err
	}
	x.last = o
	if _, err := x.checkReadbacks(capability.Steps, capability.Targets); err != nil {
		return x.result, err
	}
	return x.result, x.proveDone(ctx, capability.Steps, capability.Targets)
}

// checkReadbacks journals what the broker read back after the latest program's
// steps. The first step it does not confirm is the error, and unproven says which
// steps ran with nothing to show for it.
func (x *discoveryExecutor) checkReadbacks(steps []workflow.Step, targets map[string]workflow.Selector) (unproven []string, failed error) {
	for _, v := range evaluateReadbacks(x.session.RunID, steps, targets, x.inputs, x.params, x.privacy, x.result.Receipts, x.watch) {
		x.readbacks = append(x.readbacks, v)
		reason := v.Status
		if v.Reason != "" {
			reason += ": " + v.Reason
		}
		if err := x.record(computer.Record{Kind: "readback", Stage: "discovery_readback", StepKind: v.ActionKind, ActionID: x.session.RunID + ":" + v.StepID, Actor: "coordinator", Epoch: x.session.Epoch, Reason: x.clean(reason)}); err != nil {
			return nil, err
		}
		if failed == nil && !v.Passed {
			failed = &readbackError{verdict: v}
		}
		if v.Status == readbackUnverified && v.Reason != nothingReadBack {
			unproven = append(unproven, v.StepID+": "+v.Reason)
		}
	}
	return unproven, failed
}

type readbackError struct{ verdict ReadbackVerdict }

func (e *readbackError) Error() string { return e.verdict.StepID + ": " + e.verdict.Reason }

// lastResult is the result of the latest program that ran.
func (x *discoveryExecutor) lastResult() computer.RunResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.result
}

// commits counts the steps started and the capability published. A model
// response that changed it must never be requested again.
func (x *discoveryExecutor) commits() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.committed
}

func (x *discoveryExecutor) isPublished() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.published
}

// isSettled reports that the discovery froze a capability, or in a dry run its
// plan, so there is nothing left to ask the model.
func (x *discoveryExecutor) isSettled() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.published || x.planned
}

// stopped is the failure of an executed step that ended the discovery.
func (x *discoveryExecutor) stopped() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stopErr
}

func (x *discoveryExecutor) currentMode() computer.SessionMode {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.mode
}

func (x *discoveryExecutor) currentEpoch() uint64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.epoch
}

func (x *discoveryExecutor) currentSession() computer.Session {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.session
}

func (x *discoveryExecutor) dispatches() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.dispatched
}

func (x *discoveryExecutor) takeModeNotice() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	notice := x.modeNotice
	x.modeNotice = ""
	return notice
}

func (x *discoveryExecutor) close() {
	x.mu.Lock()
	x.closed = true
	x.mu.Unlock()
}

// switchMode fences the epoch, reattaches the broker in mode, drops any
// unexecuted dry-run steps, updates the run view and progress, journals the
// transition, and queues a notice for the planner loop.
func (x *discoveryExecutor) switchMode(ctx context.Context, mode computer.SessionMode, epoch uint64, reason string) (SessionStepResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return SessionStepResult{}, errors.New("session is closed")
	}
	if x.stopErr != nil {
		return SessionStepResult{}, x.stopErr
	}
	if x.epoch == 0 {
		x.epoch = 1
	}
	if epoch != 0 && epoch != x.epoch {
		return SessionStepResult{}, fmt.Errorf("%w: got %d, current %d", ErrStaleSessionEpoch, epoch, x.epoch)
	}
	if x.attachment == nil {
		return SessionStepResult{}, errors.New("discovery run has no live attachment")
	}
	previous := x.mode
	x.epoch++
	as, privacy, err := x.attachment.reattach(ctx, mode, x.session)
	if err != nil {
		x.stopErr = errors.New(x.clean(err.Error()))
		if x.cancel != nil {
			x.cancel()
		}
		return SessionStepResult{}, err
	}
	x.desktop = as.client
	x.session = as.session
	x.privacy = privacy
	x.mode = mode
	x.last = nil
	x.shown = nil
	if x.frameGate != nil {
		x.frameGate.reset()
	}
	if x.recorder != nil {
		x.recorder.SetSession(as.session)
	}
	x.startAXWakeup(ctx)

	droppedNow := x.dropDryRunStepsLocked()
	x.dropped += droppedNow

	cleaned := reason
	if x.clean != nil {
		cleaned = x.clean(reason)
	}
	x.modeNotice = discoveryModeChangeNotice(previous, mode, x.epoch, droppedNow, cleaned)

	if x.entry != nil {
		x.entry.mu.Lock()
		x.entry.view.Mode = mode
		x.entry.view.State.Epoch = x.epoch
		if p := x.entry.view.DiscoveryProgress; p != nil {
			p.Mode = mode
			p.ElapsedMS = max(time.Since(x.entry.startedAt).Milliseconds(), 0)
		}
		x.entry.mu.Unlock()
	}

	actor := "human"
	if x.unattended {
		actor = OperatorAgent
	}
	if x.record != nil {
		if err := x.record(computer.Record{
			Kind:   "session_mode",
			Stage:  string(mode),
			Actor:  actor,
			Epoch:  x.session.Epoch,
			Reason: cleaned,
		}); err != nil {
			return SessionStepResult{}, err
		}
	}

	runID, evidenceDir := x.session.RunID, ""
	if x.entry != nil {
		x.entry.mu.Lock()
		runID, evidenceDir = x.entry.view.RunID, x.entry.view.EvidenceDir
		x.entry.mu.Unlock()
	}
	ev := SessionEvent{
		Protocol:  SessionProtocolVersion,
		Sequence:  x.epoch,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Type:      "mode_changed",
		SessionID: runID,
		Epoch:     x.epoch,
		Mode:      mode,
		Reason:    cleaned,
	}
	return SessionStepResult{
		Session: SessionView{
			Protocol:        SessionProtocolVersion,
			SessionID:       runID,
			Mode:            mode,
			Epoch:           x.epoch,
			LastStep:        "mode",
			LastResult:      "attached in " + string(mode),
			EvidenceDir:     evidenceDir,
			PendingActions:  []PlannedAction{},
			DroppedActions:  x.dropped,
			DispatchedCount: x.dispatched,
			EventCursor:     ev.Sequence,
			Operator:        x.operator,
		},
		Events: []SessionEvent{ev},
	}, nil
}

// dropDryRunStepsLocked removes any unexecuted dry-run steps so they cannot be
// published after switching to an acting mode. Caller holds x.mu.
func (x *discoveryExecutor) dropDryRunStepsLocked() int {
	if len(x.dryRunStepIDs) == 0 && !x.planned {
		return 0
	}
	kept := x.steps[:0]
	usedTargets := make(map[string]bool, len(x.targets))
	dropped := 0
	for _, step := range x.steps {
		if x.dryRunStepIDs[step.ID] {
			dropped++
			continue
		}
		kept = append(kept, step)
		if step.Target != "" {
			usedTargets[step.Target] = true
		}
	}
	x.steps = kept
	for name := range x.targets {
		if !usedTargets[name] {
			delete(x.targets, name)
		}
	}
	x.dryRunStepIDs = nil
	x.planned = false
	return dropped
}

// show makes the tool result that gives a capture to the model.
func (x *discoveryExecutor) show(o computer.Observation) tools.Result {
	res, _ := formatDiscoveryObservationResult(o, x.frameGate)
	if !res.IsError {
		x.shown = &o
	}
	return res
}

func (x *discoveryExecutor) shownObservation() *computer.Observation {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.shown
}

// undeliver takes back the captures shown since the given one: their results
// never reached the model, so the next one has to carry its image again.
func (x *discoveryExecutor) undeliver(shown *computer.Observation) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.shown != shown {
		x.shown = shown
		x.frameGate.reset()
	}
}

func (x *discoveryExecutor) observe(ctx context.Context) (computer.Observation, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.capture(ctx)
}

func (x *discoveryExecutor) capture(ctx context.Context) (computer.Observation, error) {
	start := time.Now()
	o, err := observeWithAXWakeup(ctx, x.desktop, x.session, x.privacy, x.wakeup)
	if err != nil {
		return computer.Observation{}, err
	}
	end := time.Now()
	x.clocks.noteCapture(start, end, true)
	clock := computer.NewActionClock("desktop_observe", string(x.mode))
	clock.SetStageTimes(start, end, end, end, end, end, end, end)
	timing := x.noteClock(clock.Build(), false)
	x.last = &o
	if x.first == nil && x.actions == 0 {
		x.first = &o
	}
	x.noteScreen(o)
	x.entry.mu.Lock()
	x.entry.view.Observation = &o
	x.entry.mu.Unlock()
	if err := x.record(computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: x.session.Epoch, Actor: "discovery", ActionID: x.lastAction(), Observation: &o, Timing: &timing}); err != nil {
		return computer.Observation{}, err
	}
	return o, nil
}

// noteScreen reports how fresh the latest screen is.
func (x *discoveryExecutor) noteScreen(o computer.Observation) {
	x.progress(func(p *DiscoveryProgress) {
		p.LastVerifiedAtMS = max(o.VerifiedAtMillis, o.CapturedAtMillis)
		p.LastChangedRect = nil
		if o.ChangedRect != nil {
			p.LastChangedRect = slices.Clone(*o.ChangedRect)
		}
	})
}

func (x *discoveryExecutor) progress(fn func(*DiscoveryProgress)) {
	x.entry.mu.Lock()
	if p := x.entry.view.DiscoveryProgress; p != nil {
		fn(p)
		p.ElapsedMS = max(time.Since(x.entry.startedAt).Milliseconds(), 0)
	}
	x.entry.mu.Unlock()
}

// lastAction names the latest recorded action.
func (x *discoveryExecutor) lastAction() string {
	if x.recorder == nil {
		return ""
	}
	return x.recorder.lastActionID()
}

func (x *discoveryExecutor) spend(actions int) {
	x.actions += actions
	x.progress(func(p *DiscoveryProgress) { p.DesktopActions = x.actions })
}

// runProgram runs one compiled program. The step's failure ends the discovery,
// so stopErr is set; a program refused before it started leaves it unset.
func (x *discoveryExecutor) runProgram(ctx context.Context, program *workflow.Program, capability workflow.Capability) (*computer.Observation, error) {
	watch := newActionWatch(x.session.RunID)
	x.watch = watch
	record := x.record
	obs, result, err := executeDiscoveryProgram(ctx, planRunEnv{
		Binding:    x.binding,
		Unattended: x.unattended,
		Mode:       x.mode,
		Desktop:    x.desktop,
		Session:    &x.session,
		Privacy:    x.privacy,
		Inputs:     x.inputs,
		OnRecord: func(r computer.Record) error {
			watch.note(r)
			return record(r)
		},
		Recorder: x.recorder,
		Entry:    x.entry,
		Cancel:   x.cancel,
		Gen:      uint64(x.actions),
	}, program, capability)
	started := result.State.Phase != ""
	if started {
		x.committed++
		if x.mode == "" || x.mode.AllowsInput() {
			x.dispatched++
		}
		x.result = result
		if result.State.Epoch > x.epoch {
			x.epoch = result.State.Epoch
		}
		if x.entry != nil {
			x.entry.mu.Lock()
			if x.entry.view.State.Epoch < x.epoch {
				x.entry.view.State.Epoch = x.epoch
			}
			x.entry.mu.Unlock()
		}
	}
	if err != nil {
		if started {
			x.stopErr = errors.New(x.clean(err.Error()))
			return nil, x.stopErr
		}
		return nil, errors.New(x.clean(err.Error()))
	}
	return obs, nil
}

// ready refuses an action that the discovery can no longer take.
func (x *discoveryExecutor) ready() error {
	if x.published {
		return errors.New("capability already frozen")
	}
	if x.planned {
		return errors.New("the dry run already wrote its plan")
	}
	return x.stopErr
}

// plan compiles planned steps into one program and runs it. A single
// desktop_step is a plan of one.
func (x *discoveryExecutor) plan(ctx context.Context, planned []discoveryStepArgs) discoveryToolResult {
	if err := x.ready(); err != nil {
		return toolError("%s", err)
	}
	compiled, err := compileDiscoveryPlan(x.binding, x.params, planned, x.inputs, x.actions)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if compiled.ConcludeOnly {
		if open, label := observationHasOpenMenu(x.last); open && (x.mode == "" || x.mode.AllowsInput()) {
			return toolError("%s", x.clean(fmt.Sprintf("cannot conclude while the menu %q is open", label)))
		}
		x.spend(compiled.ActionCount)
		x.steps = append(x.steps, compiled.Steps...)
		x.committed++
		return discoveryToolResult{Result: tools.Result{Text: "recorded conclude " + planned[0].Outcome}}
	}
	if held, ok := x.holdForMode(compiled); ok {
		if !held.IsError {
			x.spend(compiled.ActionCount)
		}
		return held
	}
	if x.checkRisk(ctx, compiled) {
		return toolError("a risk check flagged this step, so it was not dispatched; observe again and choose another control")
	}
	x.spend(compiled.ActionCount)
	return x.runCompiled(ctx, compiled)
}

// runCompiled runs a compiled part of the discovery and keeps its steps.
func (x *discoveryExecutor) runCompiled(ctx context.Context, compiled compiledDiscoveryPlan) discoveryToolResult {
	before := ""
	if x.last != nil {
		before = AXElementFingerprint(x.last.Nodes)
	}
	ran, marks := compiled.Steps, x.clocks.take()
	o, err := x.runProgram(ctx, compiled.Program, compiled.Capability)
	if err != nil {
		out := toolError("%s", err)
		out.lost = x.sentSteps(ran)
		return out
	}
	start, end := x.watch.capture()
	x.clocks.noteCapture(start, end, false)
	last := compiled.Steps[len(compiled.Steps)-1]
	unproven, unconfirmed := x.checkReadbacks(compiled.Steps, compiled.Targets)
	var lost []workflow.Step
	var readback *readbackError
	if errors.As(unconfirmed, &readback) {
		// The steps before it did what they should.
		i := slices.IndexFunc(compiled.Steps, func(s workflow.Step) bool { return s.ID == readback.verdict.StepID })
		compiled.Steps = compiled.Steps[:i]
		lost = x.sentSteps(ran[i:])
	} else if unconfirmed != nil {
		return toolError("%s", x.clean(unconfirmed.Error()))
	}
	x.keep(compiled)
	if x.axPushed {
		waitCtx, stop := context.WithTimeout(ctx, discoverySettleWait)
		_, changed, _ := x.wakeup.WaitForChange(waitCtx, before, nil)
		stop()
		if changed {
			o = nil // the screen moved on after the program's own last capture
		}
	}
	if o == nil {
		// The capture is a new one; a program that ran is never run again for it.
		fresh, err := x.capture(ctx)
		if err != nil {
			out := toolError("%s", x.clean(errors.Join(unconfirmed, err).Error()))
			out.lost = lost
			return out
		}
		o = &fresh
	}
	x.last = o
	x.noteScreen(*o)
	if err := x.recordStep("action_timing", "desktop_step", last, compiled, marks, x.watch, ""); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	res := x.show(*o)
	out := discoveryToolResult{Result: res}
	if readback != nil {
		out.IsError = true
		out.lost = lost
		out.note(x.clean("not confirmed, and not kept from this step on: " + readback.Error()))
		return out
	}
	if len(unproven) > 0 {
		out.note(x.clean("sent, but nothing shows that it took effect: " + strings.Join(unproven, "; ")))
	}
	x.verifySteps(ctx, compiled, o, &out)
	return out
}

func (x *discoveryExecutor) searchCatalog(args catalogSearchArgs) discoveryToolResult {
	found := filterCatalogHints(x.hints, args.Query)
	raw, err := json.Marshal(struct {
		Matches []catalogHint `json:"matches"`
		Total   int           `json:"total"`
	}{found[:min(len(found), maxCatalogHints)], len(found)})
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	return discoveryToolResult{Result: tools.Result{Text: string(raw)}}
}

// invoke runs an approved capability as part of this discovery.
func (x *discoveryExecutor) invoke(ctx context.Context, args capabilityInvokeArgs) discoveryToolResult {
	if err := x.ready(); err != nil {
		return toolError("%s", err)
	}
	if x.find == nil {
		return toolError("no approved capabilities are available")
	}
	matched, err := x.find(args.ID, args.Revision)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if err := matched.Program.ValidateInputs(x.inputs); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	// Checked before anything runs: steps that could not be frozen afterwards
	// must not touch the application.
	reused, err := reuseCatalogSteps(matched.Program.Capability(), x.actions)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if held, ok := x.holdForMode(reused); ok {
		if !held.IsError {
			x.spend(reused.ActionCount)
		}
		return held
	}
	x.spend(reused.ActionCount)
	return x.runCompiled(ctx, reused)
}

func (x *discoveryExecutor) reconcile(ctx context.Context, state workflow.State) error {
	persist := func(Reconciliation) error { return nil }
	if x.recorder != nil {
		persist = x.recorder.RecordReconciliation
	}
	return reconcileUnknownOutcome(ctx, reconciliationRequest{
		observer: x.desktop,
		session:  x.session,
		privacy:  x.privacy,
		state:    state,
		actionID: x.lastAction(),
		onRecord: x.record,
		persist:  persist,
		entry:    x.entry,
		failFast: false,
	})
}

// checkRisk asks the split decider about the steps that would act without a
// person. It can only refuse: a safe, missing or failed answer leaves them to
// the compiled policy, the broker and, for a change, the run controller.
func (x *discoveryExecutor) checkRisk(ctx context.Context, compiled compiledDiscoveryPlan) bool {
	if x.splitter == nil {
		return false
	}
	var questions []splitQuestion
	for _, step := range compiled.Steps {
		if step.Effect == "change" {
			continue
		}
		switch step.Kind {
		case "press", "click", "set_value", "type_text":
			questions = append(questions, splitQuestion{
				Kind:        decisionRisk,
				Prompt:      fmt.Sprintf("Is this planned %s of %.128q risky or destructive for the task?", step.Kind, x.stepName(compiled, step)),
				Observation: x.last,
			})
		}
	}
	if len(questions) == 0 {
		return false
	}
	return slices.ContainsFunc(x.splitter.ask(ctx, x.clean(x.task), questions), func(v splitVerdict) bool { return v.is("risky") })
}

func (x *discoveryExecutor) stepName(compiled compiledDiscoveryPlan, step workflow.Step) string {
	return x.clean(compiled.Targets[step.Target].Primary().Name)
}

// verifySteps attaches the split decider's readings of the screen after a
// program's last step.
func (x *discoveryExecutor) verifySteps(ctx context.Context, compiled compiledDiscoveryPlan, o *computer.Observation, out *discoveryToolResult) {
	if x.splitter == nil || out.IsError || len(compiled.Steps) == 0 {
		return
	}
	step := compiled.Steps[len(compiled.Steps)-1]
	if step.Kind == "conclude" && len(compiled.Steps) > 1 {
		step = compiled.Steps[len(compiled.Steps)-2]
	}
	name := x.stepName(compiled, step)
	verdicts := x.splitter.ask(ctx, x.clean(x.task), []splitQuestion{
		{Kind: decisionStepDone, Prompt: fmt.Sprintf("Did the %s of %.128q take effect on the screen?", step.Kind, name), Observation: o},
		{Kind: decisionNeedsReplan, Prompt: fmt.Sprintf("After the %s of %.128q, does an unexpected dialog or error require a new plan?", step.Kind, name), Observation: o},
	})
	var advice []string
	if verdicts[0].Decided {
		advice = append(advice, "step_done="+verdicts[0].Value)
	}
	if verdicts[1].Decided {
		advice = append(advice, "needs_replan="+verdicts[1].Value)
	}
	out.Replan = verdicts[1].is("replan")
	if len(advice) > 0 {
		out.appendText("Advisory check, not evidence: " + strings.Join(advice, ", "))
	}
}

func (x *discoveryExecutor) publishCapability(ctx context.Context, args discoveryPublishArgs) discoveryToolResult {
	if err := x.ready(); err != nil {
		return toolError("%s", err)
	}
	if x.mode == computer.ModeGuide {
		return toolError("guide mode publishes nothing: a person did the steps; run the discovery live to publish a capability")
	}
	capability, err := assemblePublishedCapability(x.binding.Profile.Application, args, x.params, x.targets, x.steps)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if x.mode == computer.ModeDryRun {
		if err := x.planOnly(capability); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		x.planned = true
		x.committed++
		return discoveryToolResult{Result: tools.Result{Text: fmt.Sprintf(`{"mode":%q,"published":false,"plan":%q,"note":"no step was carried out; run the discovery live to publish"}`, x.mode, plannedCapabilityFile)}}
	}
	if err := x.proveDone(ctx, x.steps, x.targets); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	data, err := x.publish(ctx, capability, x.result)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	x.published = true
	x.committed++
	x.entry.mu.Lock()
	x.entry.view.Capability = capability
	x.entry.mu.Unlock()
	return discoveryToolResult{Result: tools.Result{Text: string(data)}}
}

// dropAfterCommit ends a discovery whose model stream failed after one of its
// commands had run. The rest of that response is lost and asking again could
// repeat the commands, so the outcome is unknown and only observed.
func (x *discoveryExecutor) dropAfterCommit(ctx context.Context, reason string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	observationID := ""
	if x.last != nil {
		observationID = x.last.ID
	}
	state := workflow.State{
		RunID:       x.session.RunID,
		SessionID:   x.session.ID,
		Epoch:       x.session.Epoch,
		Phase:       workflow.Unknown,
		Reason:      reason,
		Observation: workflow.Observation{ID: observationID},
	}
	x.entry.mu.Lock()
	x.entry.view.State = state
	x.entry.mu.Unlock()
	x.stopErr = errors.New(reason)
	x.result.State = state
	recErr := x.record(computer.Record{Kind: "warning", Stage: "stream_drop_post_ack", ActionID: x.lastAction(), Actor: "discovery", Epoch: x.session.Epoch, Reason: reason})
	return errors.Join(recErr, x.reconcile(ctx, state))
}

// trace is a private copy of the steps that ran and the controls they used.
func (x *discoveryExecutor) trace() (map[string]workflow.Selector, []workflow.Step) {
	x.mu.Lock()
	defer x.mu.Unlock()
	targets := make(map[string]workflow.Selector, len(x.targets))
	for name, selector := range x.targets {
		targets[name] = selector.Clone()
	}
	return targets, append([]workflow.Step(nil), x.steps...)
}

// sentSteps are those of a program's steps that reached the application.
func (x *discoveryExecutor) sentSteps(steps []workflow.Step) []workflow.Step {
	var sent []workflow.Step
	for _, step := range steps {
		if _, ok := x.watch.wasSent(step.ID); ok {
			sent = append(sent, step)
		}
	}
	return sent
}

func (r *discoveryToolResult) note(text string) {
	r.Note = text
	r.appendText(text)
}

func (r *discoveryToolResult) appendText(text string) {
	if len(r.Content) > 0 {
		r.Content = append(r.Content, llm.TextBlock{Text: text})
		return
	}
	r.Text += "\n" + text
}
