package main

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// runHost is the part of *app.App that replay and discover drive.
type runHost interface {
	Get(id string) (app.RunView, error)
	GetSince(id string, cursor int) (app.RunView, error)
	Control(ctx context.Context, id string, c computer.Control) error
	Assist(id string) error
	Takeover(ctx context.Context, id string) error
	Handback(ctx context.Context, id string) error
	ActHuman(ctx context.Context, id, spec string) error
	SwitchSessionMode(ctx context.Context, req app.SessionModeRequest) (app.SessionStepResult, error)
}

type watchOptions struct {
	// events writes one NDJSON event per line on stdout. Without answers, a
	// run that reaches a human gate is cancelled and the command exits
	// exitNeedsHuman: an unattended caller cannot answer the gate.
	events bool
	// answers are yolo-mode control lines from stdin (--events --yolo); the
	// channel closes at EOF. Nil means no caller answers gates.
	answers <-chan answer
	// lines are the operator's stdin lines in interactive mode; nil reads none.
	lines <-chan string
	// stdinTTY reports that stdin is a terminal.
	stdinTTY       bool
	stdout, stderr io.Writer
	poll           time.Duration
	// gateTimeout bounds how long a gate waits for an answer.
	gateTimeout time.Duration
	// cancelGrace bounds the wait for a cancelled run to reach Finished.
	cancelGrace time.Duration
	// abort, when closed or signalled after ctx is cancelled, aborts the
	// cancel drain immediately (e.g. on a second os.Interrupt).
	abort <-chan struct{}
}

// runEvent is one --events line.
type runEvent struct {
	Event         string `json:"event"`
	RunID         string `json:"run_id"`
	Phase         string `json:"phase,omitempty"`
	Epoch         uint64 `json:"epoch,omitempty"`
	ActionID      string `json:"action_id,omitempty"`
	ObservationID string `json:"observation_id,omitempty"`
	Controller    string `json:"controller,omitempty"`
	Reason        string `json:"reason,omitempty"`
	// Detail is what a step that waits for approval would do.
	Detail   []string               `json:"detail,omitempty"`
	Answer   string                 `json:"answer,omitempty"`
	Path     string                 `json:"path,omitempty"`
	Progress *app.DiscoveryProgress `json:"progress,omitempty"`
	Run      *app.RunView           `json:"run,omitempty"`
}

// controlEvent acknowledges one answer line. Sent means the control reached
// the run, not that the run applied it: a run that refuses it journals
// control_refused, which is surfaced as its own event.
type controlEvent struct {
	Event  string `json:"event"`
	RunID  string `json:"run_id"`
	Kind   string `json:"kind"`
	Sent   bool   `json:"sent"`
	Reason string `json:"reason,omitempty"`
}

// controlLine is one yolo answer on stdin. Decoding is strict: unknown or
// duplicate members and case-variant names are refused.
type controlLine struct {
	Kind          string  `json:"kind"`
	Epoch         *uint64 `json:"epoch,omitempty"`
	ActionID      string  `json:"action_id,omitempty"`
	ObservationID string  `json:"observation_id,omitempty"`
	Spec          string  `json:"spec,omitempty"`
	Mode          string  `json:"mode,omitempty"`
	Reason        string  `json:"reason,omitempty"`
}

type answer struct {
	line controlLine
	err  error
}

const maxAnswerLine = 64 << 10

// readAnswers decodes stdin into answers and closes the channel at EOF or on
// a read error (reported first).
func readAnswers(ctx context.Context, r io.Reader) <-chan answer {
	out := make(chan answer)
	go func() {
		defer close(out)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 4096), maxAnswerLine)
		send := func(a answer) bool {
			select {
			case out <- a:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for scanner.Scan() {
			text := bytes.TrimSpace(scanner.Bytes())
			if len(text) == 0 {
				continue
			}
			var line controlLine
			err := jsonv2.Unmarshal(text, &line, jsonv2.RejectUnknownMembers(true))
			if !send(answer{line: line, err: err}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			send(answer{err: fmt.Errorf("stdin: %w", err)})
		}
	}()
	return out
}

func atHumanGate(phase workflow.Phase) bool {
	return phase == workflow.AwaitingApproval || phase == workflow.Paused
}

// watchRun follows run id to its end. Interactively it prompts on stderr at
// each human gate and forwards operator lines as controls. With events it
// streams NDJSON; a gate is answered from o.answers (yolo) or, with no one
// to answer, the run is cancelled and the command exits exitNeedsHuman.
func watchRun(ctx context.Context, h runHost, id string, o watchOptions) error {
	ticker := time.NewTicker(o.poll)
	defer ticker.Stop()
	var prompted, lastPhase string
	var haveProgress bool
	var lastProgress discoveryProgressKey
	var gate *runEvent
	var gateDeadline, cancelDeadline <-chan time.Time
	ctxDone := ctx.Done()
	answering, stdinClosed, cancelledAtGate := o.answers != nil, false, false
	interrupted := false
	var interruptErr error
	// linesClosed: the operator's stdin reached EOF in the default (non-events)
	// mode, so no answer can come and a gate is cancelled instead of waited on.
	linesClosed := false
	seen := 0
	emit := func(v any) error {
		if !o.events {
			return nil
		}
		return writeLine(o.stdout, v)
	}
	emitProgress := func(phase workflow.Phase, p *app.DiscoveryProgress) error {
		if p == nil {
			return nil
		}
		key := progressKey(*p)
		if haveProgress && key == lastProgress {
			return nil
		}
		haveProgress, lastProgress = true, key
		if o.events {
			return writeLine(o.stdout, runEvent{Event: "progress", RunID: id, Phase: string(phase), Progress: p})
		}
		_, err := fmt.Fprintln(o.stderr, formatDiscoveryProgress(*p))
		return err
	}
	cancelAtGate := func(epoch uint64) error {
		gateDeadline = nil
		if cancelledAtGate {
			return nil
		}
		cancelledAtGate = true
		if err := h.Control(ctx, id, computer.Control{Kind: "cancel", Epoch: epoch}); err != nil {
			return &exitError{code: exitNeedsHuman, err: fmt.Errorf("run %s reached a human gate and could not be cancelled: %w", id, err)}
		}
		if cancelDeadline == nil {
			cancelDeadline = time.After(o.cancelGrace)
		}
		return nil
	}
	sendInterruptCancel := func(v app.RunView) {
		if v.Finished {
			return
		}
		if err := h.Control(context.Background(), id, computer.Control{Kind: "cancel", Epoch: v.State.Epoch}); err != nil {
			if fresh, gerr := h.Get(id); gerr == nil && !fresh.Finished {
				_ = h.Control(context.Background(), id, computer.Control{Kind: "cancel", Epoch: fresh.State.Epoch})
			}
		}
	}
	for {
		select {
		case <-ctxDone:
			ctxDone = nil
			interrupted = true
			interruptErr = ctx.Err()
			gateDeadline = nil
			o.answers = nil
			o.lines = nil
			v, _ := h.Get(id)
			if err := emit(runEvent{Event: "cancelled", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, Reason: "interrupted"}); err != nil {
				return err
			}
			sendInterruptCancel(v)
			if cancelDeadline == nil {
				cancelDeadline = time.After(o.cancelGrace)
			}
		case <-o.abort:
			if interruptErr != nil {
				return interruptErr
			}
			return context.Canceled
		case <-cancelDeadline:
			if interrupted {
				return fmt.Errorf("run %s did not finish within %s of being cancelled: %w", id, o.cancelGrace, interruptErr)
			}
			return &exitError{code: exitNeedsHuman, err: fmt.Errorf("run %s stopped at %s and did not finish within %s of being cancelled", id, gate.Phase, o.cancelGrace)}
		case <-gateDeadline:
			if err := emit(runEvent{Event: "gate_timeout", RunID: id, Phase: gate.Phase, Reason: fmt.Sprintf("no answer within %s", o.gateTimeout)}); err != nil {
				return err
			}
			if err := cancelAtGate(gate.Epoch); err != nil {
				return err
			}
		case a, ok := <-o.answers:
			if !ok {
				o.answers, stdinClosed = nil, true
				if gateDeadline != nil {
					if err := cancelAtGate(gate.Epoch); err != nil {
						return err
					}
				}
				continue
			}
			kind, sent, reason := applyAnswer(ctx, h, id, a)
			if err := emit(controlEvent{Event: "control", RunID: id, Kind: kind, Sent: sent, Reason: reason}); err != nil {
				return err
			}
		case text, ok := <-o.lines:
			if !ok {
				o.lines, linesClosed = nil, true
				v, err := h.Get(id)
				if err != nil {
					return err
				}
				if atHumanGate(v.State.Phase) {
					gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID, Detail: v.PendingDetail}
					if err := cancelAtGate(v.State.Epoch); err != nil {
						return err
					}
				}
				continue
			}
			if err := operatorLine(ctx, h, id, text, o); err != nil {
				return err
			}
		case <-ticker.C:
			// The poll needs the state, not the history: ask only for the
			// records that arrived since the last tick.
			v, err := h.GetSince(id, seen)
			if err != nil {
				return err
			}
			seen = v.TotalRecords
			for _, r := range v.Records {
				if r.Kind == "control_refused" {
					if err := emit(runEvent{Event: "control_refused", RunID: id, Epoch: r.Epoch, Reason: r.Reason}); err != nil {
						return err
					}
				}
			}
			if v.Finished {
				if v, err = h.Get(id); err != nil {
					return err
				}
				if err := emitProgress(v.State.Phase, v.DiscoveryProgress); err != nil {
					return err
				}
				if v.TimedOut {
					reason := v.Error
					if reason == "" {
						reason = "run timed out"
					}
					if err := emit(runEvent{Event: "timeout", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, Reason: reason}); err != nil {
						return err
					}
				}
				if o.events {
					err = writeLine(o.stdout, runEvent{Event: "finished", RunID: id, Phase: string(v.State.Phase), Run: &v})
				} else {
					err = writeJSON(o.stdout, v)
				}
				if err != nil {
					return err
				}
				if v.TimedOut {
					msg := v.Error
					if msg == "" {
						msg = fmt.Sprintf("run %s timed out", id)
					}
					return &exitError{code: exitTimeout, err: errors.New(msg)}
				}
				if interrupted {
					return interruptErr
				}
				if cancelledAtGate {
					return &exitError{code: exitNeedsHuman, err: fmt.Errorf("run %s reached a human gate (%s, action %q) that no one answered and was cancelled; answer it on stdin with --events --yolo, at a terminal with jarvis replay, or in the workbench", id, gate.Phase, gate.ActionID)}
				}
				if v.Error != "" {
					return errors.New(v.Error)
				}
				if v.Report != nil && v.Report.Verdict != "passed" {
					return fmt.Errorf("independent verification: %s", v.Report.Verdict)
				}
				return nil
			}
			if string(v.State.Phase) != lastPhase {
				lastPhase = string(v.State.Phase)
				if err := emit(runEvent{Event: "phase", RunID: id, Phase: lastPhase, Epoch: v.State.Epoch, Controller: v.Controller, Reason: v.State.Reason}); err != nil {
					return err
				}
			}
			if err := emitProgress(v.State.Phase, v.DiscoveryProgress); err != nil {
				return err
			}
			if !atHumanGate(v.State.Phase) {
				// The gate was answered; its timer no longer applies.
				gateDeadline = nil
				continue
			}
			key := gateKey(v)
			if key == prompted {
				continue
			}
			prompted = key
			if interrupted || cancelledAtGate {
				continue
			}
			if !o.events {
				if linesClosed {
					gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID, Detail: v.PendingDetail}
					if err := cancelAtGate(v.State.Epoch); err != nil {
						return err
					}
					continue
				}
				fmt.Fprint(o.stderr, formatGatePrompt(v))
				continue
			}
			gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID, Controller: v.Controller, Reason: v.State.Reason, Detail: v.PendingDetail}
			if answering && !stdinClosed {
				gate.Answer = "stdin"
			}
			if err := writeLine(o.stdout, gate); err != nil {
				return err
			}
			if gate.Answer == "" {
				if err := cancelAtGate(v.State.Epoch); err != nil {
					return err
				}
				continue
			}
			gateDeadline = time.After(o.gateTimeout)
		}
	}
}

// applyAnswer checks one yolo answer against the run's current state and
// sends it. Approve and deny must name the pending gate exactly, and every
// control but assist must carry the current epoch, so an answer written for
// one gate cannot land on the next.
func applyAnswer(ctx context.Context, h runHost, id string, a answer) (kind string, sent bool, reason string) {
	if a.err != nil {
		return "", false, a.err.Error()
	}
	c := a.line
	kind = c.Kind
	v, err := h.Get(id)
	if err != nil {
		return kind, false, err.Error()
	}
	epoch := v.State.Epoch
	current := c.Epoch != nil && *c.Epoch == epoch
	stale := fmt.Sprintf("epoch must be the current epoch %d", epoch)
	switch kind {
	case "approve", "deny":
		if v.State.Phase != workflow.AwaitingApproval {
			return kind, false, "no approval is pending"
		}
		if !current || c.ActionID != v.PendingActionID || c.ObservationID != v.State.Observation.ID {
			return kind, false, fmt.Sprintf("does not match the pending gate: epoch %d, action_id %q, observation_id %q", epoch, v.PendingActionID, v.State.Observation.ID)
		}
		err = h.Control(ctx, id, computer.Control{Kind: kind, Epoch: epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID})
	case "cancel", "pause", "resume", "refresh", "focus":
		if !current {
			return kind, false, stale
		}
		err = h.Control(ctx, id, computer.Control{Kind: kind, Epoch: epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID})
	case "takeover", "handback", "act":
		if !current {
			return kind, false, stale
		}
		switch kind {
		case "takeover":
			err = h.Takeover(ctx, id)
		case "handback":
			err = h.Handback(ctx, id)
		default:
			if strings.TrimSpace(c.Spec) == "" {
				return kind, false, "act needs a spec, such as \"press Submit\""
			}
			err = h.ActHuman(ctx, id, strings.TrimSpace(c.Spec))
		}
	case "mode":
		if !current {
			return kind, false, stale
		}
		target := strings.TrimSpace(c.Mode)
		if target == "" {
			return kind, false, "mode needs a target mode: drive, background, dry_run or guide"
		}
		mode, parseErr := computer.ParseExecutionMode(target)
		if parseErr != nil {
			return kind, false, parseErr.Error()
		}
		_, err = h.SwitchSessionMode(ctx, app.SessionModeRequest{
			SessionID: id,
			Mode:      mode,
			Epoch:     epoch,
			Reason:    strings.TrimSpace(c.Reason),
		})
	case "assist":
		err = h.Assist(id)
	default:
		return kind, false, "unknown kind; use approve, deny, cancel, pause, resume, refresh, focus, takeover, handback, act, mode or assist"
	}
	if err != nil {
		return kind, false, err.Error()
	}
	return kind, true, ""
}

// humanOnlyLine reports an operator line that approves, resumes, acts or
// changes who controls the desktop. Those are accepted only from a terminal,
// so a caller piping stdin (an agent, a script) cannot answer a human gate.
// A pseudo-terminal still passes: this stops accidents, not a determined
// same-user process. Agents answer gates through --events --yolo instead.
func humanOnlyLine(kind string) bool {
	switch kind {
	case "approve", "resume", "assist", "takeover", "handback":
		return true
	}
	if strings.HasPrefix(kind, "act ") {
		return true
	}
	if fields := strings.Fields(kind); len(fields) >= 2 && fields[0] == "mode" && fields[1] == string(computer.ModeDrive) {
		return true
	}
	return false
}

// operatorLine forwards one stdin line as a control. Failures are reported
// and the run goes on, as they always have been.
func operatorLine(ctx context.Context, h runHost, id, text string, o watchOptions) error {
	line := strings.TrimSpace(text)
	if line == "" {
		return nil
	}
	v, err := h.Get(id)
	if err != nil {
		return err
	}
	kind := strings.ToLower(line)
	if humanOnlyLine(kind) && !o.stdinTTY {
		fmt.Fprintf(o.stderr, "refused %q: it needs a person at a terminal, and stdin is not one. Piped stdin may send deny, cancel, pause, refresh or focus; agents answer gates with --events --yolo.\n", line)
		return nil
	}
	switch {
	case kind == "assist":
		err = h.Assist(id)
	case kind == "takeover":
		err = h.Takeover(ctx, id)
	case kind == "handback":
		err = h.Handback(ctx, id)
	case kind == "act" || strings.HasPrefix(kind, "act "):
		spec := ""
		if len(line) > 3 {
			spec = strings.TrimSpace(line[3:])
		}
		if spec == "" {
			fmt.Fprintln(o.stderr, `act needs a spec, such as "act press Submit"`)
			return nil
		}
		err = h.ActHuman(ctx, id, spec)
	case kind == "mode" || strings.HasPrefix(kind, "mode "):
		fields := strings.Fields(line)
		if len(fields) < 2 {
			fmt.Fprintln(o.stderr, `mode needs a target mode, such as "mode drive", "mode background", "mode dry_run", or "mode guide"`)
			return nil
		}
		mode, parseErr := computer.ParseExecutionMode(fields[1])
		if parseErr != nil {
			fmt.Fprintln(o.stderr, parseErr)
			return nil
		}
		reason := ""
		if len(fields) > 2 {
			reason = strings.Join(fields[2:], " ")
		}
		_, err = h.SwitchSessionMode(ctx, app.SessionModeRequest{
			SessionID: id,
			Mode:      mode,
			Epoch:     v.State.Epoch,
			Reason:    reason,
		})
	case kind == "approve" || kind == "deny" || kind == "cancel" || kind == "pause" || kind == "resume" || kind == "refresh" || kind == "focus":
		err = h.Control(ctx, id, computer.Control{Kind: kind, Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID})
	default:
		fmt.Fprintf(o.stderr, "unknown command %q; use approve, deny, cancel, pause, resume, refresh, focus, takeover, handback, act, mode or assist\n", line)
		return nil
	}
	if err != nil {
		fmt.Fprintln(o.stderr, err)
	}
	return nil
}

// formatGatePrompt renders the interactive prompt shown on stderr at a human
// gate, enriching the raw gate header with the pending step, what it will do,
// its target selector, and selector match diagnostics whenever available on the
// RunView.
func formatGatePrompt(v app.RunView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: action=%s observation=%s epoch=%d controller=%s reason=%s\n", v.State.Phase, v.PendingActionID, v.State.Observation.ID, v.State.Epoch, v.Controller, v.State.Reason)

	if v.State.StepIndex >= 0 && v.State.StepIndex < len(v.Capability.Steps) {
		step := v.Capability.Steps[v.State.StepIndex]
		var stepParts []string
		if step.ID != "" {
			stepParts = append(stepParts, "id="+step.ID)
		}
		if step.Kind != "" {
			stepParts = append(stepParts, "kind="+step.Kind)
		}
		if step.Effect != "" {
			stepParts = append(stepParts, "effect="+step.Effect)
		}
		if step.Target != "" {
			stepParts = append(stepParts, "target="+step.Target)
		}
		if len(stepParts) > 0 {
			fmt.Fprintf(&b, "  step: %s\n", strings.Join(stepParts, " "))
		}
		for _, line := range app.StepDetail(step) {
			fmt.Fprintf(&b, "  %s\n", line)
		}

		if step.Target != "" {
			if sel, ok := v.Capability.Targets[step.Target]; ok {
				primary := sel.Primary()
				var targetParts []string
				if primary.Role != "" {
					targetParts = append(targetParts, "role="+primary.Role)
				}
				if primary.Name != "" {
					targetParts = append(targetParts, fmt.Sprintf("name=%q", primary.Name))
				}
				if primary.Identifier != "" {
					targetParts = append(targetParts, "identifier="+primary.Identifier)
				}
				if len(targetParts) > 0 {
					fmt.Fprintf(&b, "  target: %s\n", strings.Join(targetParts, " "))
				}
			}
		}
	}

	if v.Matching != nil {
		var matchParts []string
		if v.Matching.Confidence != "" {
			matchParts = append(matchParts, "confidence="+v.Matching.Confidence)
		}
		matchParts = append(matchParts, fmt.Sprintf("exact=%d", v.Matching.ExactMatches))
		matchParts = append(matchParts, fmt.Sprintf("candidates=%d", v.Matching.TotalCandidates))
		if len(v.Matching.Candidates) > 0 {
			top := v.Matching.Candidates[0]
			if top.Role != "" {
				matchParts = append(matchParts, "top_role="+top.Role)
			}
			if top.Name != "" {
				matchParts = append(matchParts, fmt.Sprintf("top_name=%q", top.Name))
			}
		}
		fmt.Fprintf(&b, "  match: %s\n", strings.Join(matchParts, " "))
	}

	b.WriteString("Type approve, deny, cancel, pause, takeover, act <kind name>, handback, refresh, focus, or resume.\n")
	return b.String()
}

// gateKey names one human gate: its phase, pending action, observation and
// epoch. The parts are joined with a separator no part can contain, so two
// different gates cannot run together into one key (action "a1" with no
// observation and action "a" with observation "1" were the same string), which
// would leave the second gate unprompted and without a deadline.
func gateKey(v app.RunView) string {
	return strings.Join([]string{string(v.State.Phase), v.PendingActionID, v.State.Observation.ID, strconv.FormatUint(v.State.Epoch, 10)}, "\x00")
}

type discoveryProgressKey struct {
	mode           computer.SessionMode
	modelSteps     int
	desktopActions int
	activeTool     string
	lastTool       string
	lastToolStatus string
	usage          app.DiscoveryUsage
	budget         app.DiscoveryBudgetSummary
}

func progressKey(p app.DiscoveryProgress) discoveryProgressKey {
	return discoveryProgressKey{
		mode:           p.Mode,
		modelSteps:     p.ModelSteps,
		desktopActions: p.DesktopActions,
		activeTool:     p.ActiveTool,
		lastTool:       p.LastTool,
		lastToolStatus: p.LastToolStatus,
		usage:          p.Usage,
		budget:         p.Budget,
	}
}

func formatDiscoveryProgress(p app.DiscoveryProgress) string {
	tool := ""
	switch {
	case p.ActiveTool != "":
		tool = " tool=" + p.ActiveTool
	case p.LastTool != "":
		if p.LastToolStatus != "" {
			tool = fmt.Sprintf(" last=%s(%s)", p.LastTool, p.LastToolStatus)
		} else {
			tool = " last=" + p.LastTool
		}
	}
	return fmt.Sprintf(
		"discovery: step %d/%d actions %d/%d%s tokens=%din/%dout budget=%s/%s (%s left)",
		p.ModelSteps,
		p.MaxModelSteps,
		p.DesktopActions,
		p.MaxActions,
		tool,
		p.Usage.InputTokens,
		p.Usage.OutputTokens,
		budget.USD(p.Budget.CommittedNanoUSD),
		budget.USD(p.Budget.SoftCapNanoUSD),
		budget.USD(p.Budget.RemainingNanoUSD),
	)
}
