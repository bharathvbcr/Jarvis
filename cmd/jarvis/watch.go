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
	"github.com/bharathvbcr/Manvi/manvi/llm"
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
}

type discoveryCursorHost interface {
	GetSinceCursors(id string, cursorRecords, cursorDiscovery int) (app.RunView, error)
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
	// cancelGrace bounds the wait for a run cancelled at a human gate.
	cancelGrace time.Duration
}

// runEvent is one --events line.
type runEvent struct {
	Event         string       `json:"event"`
	RunID         string       `json:"run_id"`
	Phase         string       `json:"phase,omitempty"`
	Epoch         uint64       `json:"epoch,omitempty"`
	ActionID      string       `json:"action_id,omitempty"`
	ObservationID string       `json:"observation_id,omitempty"`
	Controller    string       `json:"controller,omitempty"`
	Reason        string       `json:"reason,omitempty"`
	Answer        string       `json:"answer,omitempty"`
	Path          string       `json:"path,omitempty"`
	Run           *app.RunView `json:"run,omitempty"`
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

// discoveryRunEvent is one --events NDJSON line for discovery telemetry.
type discoveryRunEvent struct {
	Event      string             `json:"event"`
	RunID      string             `json:"run_id"`
	Sequence   uint64             `json:"sequence,omitempty"`
	Timestamp  string             `json:"timestamp,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Step       int                `json:"step,omitempty"`
	MaxSteps   int                `json:"max_steps,omitempty"`
	Action     int                `json:"action,omitempty"`
	MaxActions int                `json:"max_actions,omitempty"`
	Calls      int                `json:"calls,omitempty"`
	CallID     string             `json:"call_id,omitempty"`
	Tool       string             `json:"tool,omitempty"`
	Detail     string             `json:"detail,omitempty"`
	DurationMs int64              `json:"duration_ms,omitempty"`
	IsError    bool               `json:"is_error,omitempty"`
	Usage      *llm.Usage         `json:"usage,omitempty"`
	Budget     *app.BudgetSummary `json:"budget,omitempty"`
}

func pollSince(h runHost, id string, seenRecords, seenDiscovery int) (app.RunView, error) {
	if dh, ok := h.(discoveryCursorHost); ok {
		return dh.GetSinceCursors(id, seenRecords, seenDiscovery)
	}
	v, err := h.GetSince(id, seenRecords)
	if err != nil {
		return v, err
	}
	if seenDiscovery > 0 {
		if seenDiscovery >= len(v.DiscoveryEvents) {
			v.DiscoveryEvents = nil
		} else {
			v.DiscoveryEvents = v.DiscoveryEvents[seenDiscovery:]
		}
	}
	return v, nil
}

func discoveryNDJSONEventName(kind string) string {
	switch kind {
	case "tool_started", "tool_finished":
		return "discovery_tool"
	case "budget", "usage":
		return "discovery_budget"
	default:
		return "discovery_step"
	}
}

func emitDiscoveryEvent(o watchOptions, runID string, ev app.DiscoveryEvent) error {
	if o.events {
		return writeLine(o.stdout, discoveryRunEvent{
			Event:      discoveryNDJSONEventName(ev.Kind),
			RunID:      runID,
			Sequence:   ev.Sequence,
			Timestamp:  ev.Timestamp,
			Kind:       ev.Kind,
			Step:       ev.Step,
			MaxSteps:   ev.MaxSteps,
			Action:     ev.Action,
			MaxActions: ev.MaxActions,
			Calls:      ev.Calls,
			CallID:     ev.CallID,
			Tool:       ev.Tool,
			Detail:     ev.Detail,
			DurationMs: ev.DurationMs,
			IsError:    ev.IsError,
			Usage:      ev.Usage,
			Budget:     ev.Budget,
		})
	}
	if o.stderr == nil {
		return nil
	}
	maxSteps := ev.MaxSteps
	if maxSteps == 0 {
		maxSteps = app.DiscoveryMaxSteps
	}
	maxActions := ev.MaxActions
	if maxActions == 0 {
		maxActions = app.DiscoveryMaxActions
	}
	switch ev.Kind {
	case "step_started":
		_, err := fmt.Fprintf(o.stderr, "discovery step %d/%d (actions %d/%d)\n", ev.Step, maxSteps, ev.Action, maxActions)
		return err
	case "tools_dispatching":
		if ev.Budget != nil {
			_, err := fmt.Fprintf(o.stderr, "discovery step %d/%d: dispatching %d tool call(s) [remaining %s]\n", ev.Step, maxSteps, ev.Calls, ev.Budget.RemainingUSD)
			return err
		}
		_, err := fmt.Fprintf(o.stderr, "discovery step %d/%d: dispatching %d tool call(s)\n", ev.Step, maxSteps, ev.Calls)
		return err
	case "tool_started":
		if ev.Detail != "" {
			_, err := fmt.Fprintf(o.stderr, "discovery tool start %s (%s)\n", ev.Tool, ev.Detail)
			return err
		}
		_, err := fmt.Fprintf(o.stderr, "discovery tool start %s\n", ev.Tool)
		return err
	case "tool_finished":
		status := "ok"
		if ev.IsError {
			status = "error"
		}
		if ev.Detail != "" {
			_, err := fmt.Fprintf(o.stderr, "discovery tool done %s (%dms, %s: %s)\n", ev.Tool, ev.DurationMs, status, ev.Detail)
			return err
		}
		_, err := fmt.Fprintf(o.stderr, "discovery tool done %s (%dms, %s)\n", ev.Tool, ev.DurationMs, status)
		return err
	case "budget", "usage":
		parts := []string{}
		if ev.Budget != nil {
			parts = append(parts, fmt.Sprintf("committed=%s in_flight=%s remaining=%s", ev.Budget.CommittedUSD, ev.Budget.InFlightUSD, ev.Budget.RemainingUSD))
		}
		if ev.Usage != nil {
			parts = append(parts, fmt.Sprintf("tokens in=%d out=%d", ev.Usage.InputTokens, ev.Usage.OutputTokens))
		}
		if len(parts) > 0 {
			_, err := fmt.Fprintf(o.stderr, "discovery budget: %s\n", strings.Join(parts, " "))
			return err
		}
	}
	return nil
}

// controlLine is one yolo answer on stdin. Decoding is strict: unknown or
// duplicate members and case-variant names are refused.
type controlLine struct {
	Kind          string  `json:"kind"`
	Epoch         *uint64 `json:"epoch,omitempty"`
	ActionID      string  `json:"action_id,omitempty"`
	ObservationID string  `json:"observation_id,omitempty"`
	Spec          string  `json:"spec,omitempty"`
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
	var gate *runEvent
	var gateDeadline, cancelDeadline <-chan time.Time
	answering, stdinClosed, cancelledAtGate := o.answers != nil, false, false
	// linesClosed: the operator's stdin reached EOF in the default (non-events)
	// mode, so no answer can come and a gate is cancelled instead of waited on.
	linesClosed := false
	seen := 0
	seenDiscovery := 0
	emit := func(v any) error {
		if !o.events {
			return nil
		}
		return writeLine(o.stdout, v)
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
		cancelDeadline = time.After(o.cancelGrace)
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			v, _ := h.Get(id)
			_ = h.Control(context.Background(), id, computer.Control{Kind: "cancel", Epoch: v.State.Epoch})
			return ctx.Err()
		case <-cancelDeadline:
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
					gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID}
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
			// records and discovery events that arrived since the last tick.
			v, err := pollSince(h, id, seen, seenDiscovery)
			if err != nil {
				return err
			}
			seen = v.TotalRecords
			if v.TotalDiscoveryEvents > seenDiscovery {
				seenDiscovery = v.TotalDiscoveryEvents
			} else if len(v.DiscoveryEvents) > 0 {
				seenDiscovery += len(v.DiscoveryEvents)
			}
			for _, ev := range v.DiscoveryEvents {
				if err := emitDiscoveryEvent(o, id, ev); err != nil {
					return err
				}
			}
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
				if len(v.DiscoveryEvents) > seenDiscovery {
					for _, ev := range v.DiscoveryEvents[seenDiscovery:] {
						if err := emitDiscoveryEvent(o, id, ev); err != nil {
							return err
						}
					}
					seenDiscovery = len(v.DiscoveryEvents)
				}
				if o.events {
					err = writeLine(o.stdout, runEvent{Event: "finished", RunID: id, Phase: string(v.State.Phase), Run: &v})
				} else {
					err = writeJSON(o.stdout, v)
				}
				if err != nil {
					return err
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
			if !o.events {
				if linesClosed {
					gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID}
					if err := cancelAtGate(v.State.Epoch); err != nil {
						return err
					}
					continue
				}
				fmt.Fprintf(o.stderr, "%s: action=%s observation=%s epoch=%d controller=%s reason=%s\nType approve, deny, cancel, pause, takeover, act <kind name>, handback, refresh, focus, or resume.\n", v.State.Phase, v.PendingActionID, v.State.Observation.ID, v.State.Epoch, v.Controller, v.State.Reason)
				continue
			}
			if cancelledAtGate {
				continue
			}
			gate = &runEvent{Event: "needs_human", RunID: id, Phase: string(v.State.Phase), Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID, Controller: v.Controller, Reason: v.State.Reason}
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
	case "assist":
		err = h.Assist(id)
	default:
		return kind, false, "unknown kind; use approve, deny, cancel, pause, resume, refresh, focus, takeover, handback, act or assist"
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
	return strings.HasPrefix(kind, "act ")
}

// operatorLine forwards one stdin line as a control. Failures are reported
// and the run goes on, as they always have been.
func operatorLine(ctx context.Context, h runHost, id, text string, o watchOptions) error {
	v, err := h.Get(id)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(text)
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
	case strings.HasPrefix(kind, "act "):
		err = h.ActHuman(ctx, id, strings.TrimSpace(line[3:]))
	case kind == "approve" || kind == "deny" || kind == "cancel" || kind == "pause" || kind == "resume" || kind == "refresh" || kind == "focus":
		err = h.Control(ctx, id, computer.Control{Kind: kind, Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID})
	}
	if err != nil {
		fmt.Fprintln(o.stderr, err)
	}
	return nil
}

// gateKey names one human gate: its phase, pending action, observation and
// epoch. The parts are joined with a separator no part can contain, so two
// different gates cannot run together into one key (action "a1" with no
// observation and action "a" with observation "1" were the same string), which
// would leave the second gate unprompted and without a deadline.
func gateKey(v app.RunView) string {
	return strings.Join([]string{string(v.State.Phase), v.PendingActionID, v.State.Observation.ID, strconv.FormatUint(v.State.Epoch, 10)}, "\x00")
}
