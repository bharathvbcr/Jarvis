package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const guideOverlaySchema = `{"type":"object","properties":{"verb":{"type":"string","enum":["highlight","pointer","callout","clear"]},"bounds":{"type":"object","properties":{"x":{"type":"number"},"y":{"type":"number"},"width":{"type":"number"},"height":{"type":"number"}},"required":["x","y","width","height"],"additionalProperties":false},"x":{"type":"number"},"y":{"type":"number"},"label":{"type":"string"},"color":{"type":"string"},"duration_ms":{"type":"integer","minimum":0}},"required":["verb"],"additionalProperties":false}`

type discoveryOverlayArgs struct {
	Verb       string           `json:"verb"`
	Bounds     *computer.Bounds `json:"bounds,omitempty"`
	X          *float64         `json:"x,omitempty"`
	Y          *float64         `json:"y,omitempty"`
	Label      string           `json:"label,omitempty"`
	Color      string           `json:"color,omitempty"`
	DurationMS uint64           `json:"duration_ms,omitempty"`
}

const guideOverlayTool = "desktop_guide_overlay"

// maxGuideOverlays bounds what one discovery may draw.
const maxGuideOverlays = 200

// discoveryModePrompt tells the planner what its steps do in this mode.
func discoveryModePrompt(mode computer.SessionMode) string {
	switch mode {
	case computer.ModeDryRun:
		return "\nThis is a dry run. Steps are checked and recorded as a plan, and none is carried out, so the screen does not change and an extract returns no value. Plan every step of the task, then publish the plan once."
	case computer.ModeGuide:
		return "\nThis is guide mode. A person operates the application. Observe, then point at the next control with desktop_guide_overlay. Steps that act are refused and nothing can be published."
	case computer.ModeBackground:
		return "\nThis is background mode. The window is never focused, so only actions that the accessibility interface carries out are available."
	}
	return ""
}

// discoveryModeChangeNotice tells the planner loop that the operator switched
// the run's execution mode mid-flight.
func discoveryModeChangeNotice(previous, next computer.SessionMode, epoch uint64, dropped int, reason string) string {
	msg := fmt.Sprintf("Session mode changed from %s to %s (epoch %d).", previous, next, epoch)
	if dropped > 0 {
		msg += fmt.Sprintf(" %d unexecuted dry-run step(s) were dropped.", dropped)
	}
	if reason != "" {
		msg += " Reason: " + reason + "."
	}
	if prompt := discoveryModePrompt(next); prompt != "" {
		msg += prompt
	} else {
		msg += "\nThis is drive mode. Steps are carried out live on the desktop. Observe freshly before acting and publish once confirmed."
	}
	return msg
}

// holdForMode answers a compiled part of the discovery that this mode does not
// carry out. A dry run records it as a plan and a guide refuses it. ok is false
// when the program should run.
func (x *discoveryExecutor) holdForMode(compiled compiledDiscoveryPlan) (discoveryToolResult, bool) {
	switch x.mode {
	case computer.ModeDryRun:
		// What a live run would refuse is refused here too.
		if err := validateProgram(compiled.Program, x.binding.Profile, x.binding.Policy, x.unattended); err != nil {
			return toolError("%s", x.clean(err.Error())), true
		}
		ids := make([]string, 0, len(compiled.Steps))
		for _, step := range compiled.Steps {
			if err := x.recordStep("dry_run_step", "dry_run", step, compiled, x.clocks.take(), nil, ""); err != nil {
				return toolError("%s", x.clean(err.Error())), true
			}
			ids = append(ids, step.ID)
		}
		x.keep(compiled)
		if x.dryRunStepIDs == nil {
			x.dryRunStepIDs = map[string]bool{}
		}
		for _, step := range compiled.Steps {
			x.dryRunStepIDs[step.ID] = true
		}
		x.committed++
		raw, err := json.Marshal(struct {
			Mode       computer.SessionMode `json:"mode"`
			Steps      []string             `json:"step_ids"`
			Dispatched bool                 `json:"dispatched"`
		}{x.mode, ids, false})
		if err != nil {
			return toolError("%s", x.clean(err.Error())), true
		}
		return discoveryToolResult{Result: tools.Result{Text: string(raw)}}, true
	case computer.ModeGuide:
		for _, step := range compiled.Steps {
			if computer.IsGuideVerb(step.Kind) || observingStep(step.Kind) {
				continue
			}
			reason := fmt.Sprintf("guide mode blocks mutating verb %q; point the person at the control with desktop_guide_overlay", step.Kind)
			if err := x.recordStep("guide_verb_blocked", "guide_guard", step, compiled, x.clocks.take(), nil, reason); err != nil {
				return toolError("%s", x.clean(err.Error())), true
			}
			return toolError("%s", reason), true
		}
	}
	return discoveryToolResult{}, false
}

// keep adds steps to what the discovery may publish or plan.
func (x *discoveryExecutor) keep(compiled compiledDiscoveryPlan) {
	for _, step := range compiled.Steps {
		if selector, ok := compiled.Targets[step.Target]; ok {
			x.targets[step.Target] = selector
		}
	}
	x.steps = append(x.steps, compiled.Steps...)
}

// recordStep journals the six clocks of one planned step. w is what the program
// that carried it out recorded, or nil for a step that did not run.
func (x *discoveryExecutor) recordStep(kind, stage string, step workflow.Step, compiled compiledDiscoveryPlan, marks clockMarks, w *actionWatch, reason string) error {
	var start, end, answered time.Time
	if w != nil {
		start, end, answered = w.dispatch()
	}
	timing := x.noteClock(marks.finalize(x.mode, step.ID, compiled.Targets[step.Target].Primary().Name, start, end, answered), marks.billed)
	return x.record(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: kind, Stage: stage, StepKind: step.Kind, ActionID: x.session.RunID + ":" + step.ID, Actor: "discovery", Epoch: x.session.Epoch, Timing: &timing, Reason: x.clean(reason)})
}

// noteClock adds a timing to the run's totals. billed says that its capture is in
// them already, as an observation of its own.
func (x *discoveryExecutor) noteClock(t computer.ActionTiming, billed bool) computer.ActionTiming {
	t = t.Scrub(x.clean)
	x.progress(func(p *DiscoveryProgress) {
		p.Clocks.add(t)
		if billed {
			p.Clocks.ObservationMS -= t.ObservationMS
			p.Clocks.TotalMS -= t.ObservationMS
		}
	})
	return t
}

// overlay draws one click-through guide overlay. The broker draws it only on a
// session it attached in guide mode.
func (x *discoveryExecutor) overlay(ctx context.Context, args discoveryOverlayArgs) discoveryToolResult {
	if x.mode != computer.ModeGuide {
		return toolError("desktop_guide_overlay is available in guide mode only")
	}
	drawer, ok := x.desktop.(computer.Overlayer)
	if !ok {
		return toolError("this desktop cannot draw guide overlays")
	}
	if x.overlays >= maxGuideOverlays {
		return toolError("%d overlay limit reached", maxGuideOverlays)
	}
	x.overlays++
	cmd := computer.OverlayCommand{
		ActionID: fmt.Sprintf("%s:overlay_%02d", x.session.RunID, x.overlays),
		Verb:     args.Verb, Bounds: args.Bounds, X: args.X, Y: args.Y,
		Label: args.Label, Color: args.Color, DurationMS: args.DurationMS,
	}.Scrub(x.clean)
	if x.last != nil {
		cmd.ObservationID = x.last.ID
	}
	if err := cmd.Validate(); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	marks, start := x.clocks.take(), time.Now()
	receipt, err := drawer.ShowOverlay(ctx, x.session, cmd)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	timing := x.noteClock(marks.finalize(x.mode, "overlay_"+args.Verb, cmd.Label, start, time.Now(), time.Time{}), marks.billed)
	if err = x.record(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: "guide_overlay", Stage: "guide_overlay", StepKind: args.Verb, ActionID: cmd.ActionID, Actor: "discovery", Epoch: x.session.Epoch, Timing: &timing}); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	return discoveryToolResult{Result: tools.Result{Text: string(raw)}}
}

// planOnly writes the capability a dry run planned. Nothing of it ran, so it is
// kept beside the evidence and never enters the catalog.
func (x *discoveryExecutor) planOnly(capability workflow.Capability) error {
	raw, err := json.MarshalIndent(capability, "", "  ")
	if err != nil {
		return err
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return err
	}
	if err = validateProgram(program, x.binding.Profile, x.binding.Policy, x.unattended); err != nil {
		return err
	}
	if x.recorder == nil {
		return errors.New("a dry run needs an evidence directory for its plan")
	}
	return writeAtomic(filepath.Join(x.recorder.dir, plannedCapabilityFile), program.Bytes())
}

// planCommand writes the plan of a dry run whose task was one plain command.
func (x *discoveryExecutor) planCommand(task string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	outcomes := []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "The command was carried out"}}
	steps, err := finalizeDiscoverySteps(x.steps, outcomes)
	if err != nil {
		return err
	}
	if err = x.planOnly(workflow.Capability{
		SchemaVersion: workflow.SchemaVersion, ID: discoveryCommandCapability, Revision: "1", Application: x.binding.Profile.Application,
		Description: x.clean(task), Parameters: x.params, Targets: x.targets, Outcomes: outcomes, Steps: steps, Limits: workflow.DefaultLimits(),
	}); err != nil {
		return err
	}
	x.planned = true
	return nil
}

// discoveryCommandCapability is the plan of a task that was one plain command.
const discoveryCommandCapability = "instant.command"

const plannedCapabilityFile = "planned-capability.json"

// discoveryClocks remembers when the last capture and the last model answer
// happened, so an action's timing covers the whole path from pixels to input.
type discoveryClocks struct {
	mu    sync.Mutex
	marks clockMarks
}

type clockMarks struct {
	captureStart, captureEnd time.Time
	requestSent, inferenceAt time.Time
	// billed says that the capture has a timing of its own.
	billed bool
}

func (c *discoveryClocks) noteCapture(start, end time.Time, billed bool) {
	if c == nil || end.IsZero() {
		return
	}
	c.mu.Lock()
	c.marks.captureStart, c.marks.captureEnd, c.marks.billed = start, end, billed
	c.mu.Unlock()
}

func (c *discoveryClocks) noteRequest(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.marks.requestSent, c.marks.inferenceAt = at, time.Time{}
	c.mu.Unlock()
}

// noteAnswer marks the first command the model gave for the latest request.
func (c *discoveryClocks) noteAnswer(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.marks.requestSent.IsZero() && c.marks.inferenceAt.IsZero() {
		c.marks.inferenceAt = at
	}
	c.mu.Unlock()
}

// take hands the marks to one step. The next step of the same answer starts from
// here, so a capture and an answer are counted once however many steps they led to.
func (c *discoveryClocks) take() clockMarks {
	if c == nil {
		return clockMarks{}
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	marks := c.marks
	c.marks = clockMarks{captureStart: now, captureEnd: now}
	return marks
}

// finalize makes the timing of one step. answered is when the screen after it was
// first captured, if that is known.
func (m clockMarks) finalize(mode computer.SessionMode, action, label string, dispatchStart, dispatchEnd, answered time.Time) computer.ActionTiming {
	now := time.Now()
	if answered.IsZero() && !dispatchEnd.IsZero() {
		answered = now // the caller has seen the application's answer
	}
	clock := computer.NewActionClock(action, string(mode))
	clock.SetLabel(label)
	capStart, capEnd, sent, inferred := m.captureStart, m.captureEnd, m.requestSent, m.inferenceAt
	if capStart.IsZero() {
		capStart, capEnd = sent, sent
		if capStart.IsZero() {
			capStart, capEnd = now, now
			if !dispatchStart.IsZero() {
				capStart, capEnd = dispatchStart, dispatchStart
			}
		}
	}
	if sent.IsZero() || sent.Before(capEnd) {
		sent = capEnd // this capture was not sent to a model
	}
	if inferred.Before(sent) {
		inferred = sent
	}
	clock.SetStageTimes(capStart, capEnd, sent, inferred, dispatchStart, dispatchEnd, answered, now)
	return clock.Build()
}
