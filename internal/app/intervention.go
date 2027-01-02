package app

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ListInterventions returns typed intervention requests for a run.
func (a *App) ListInterventions(runID string) ([]computer.InterventionRequest, error) {
	e, err := a.entry(runID)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	run := e.run
	live := e.liveSource
	e.mu.Unlock()
	if run != nil {
		return run.Interventions(), nil
	}
	if live != nil {
		return live.Interventions(), nil
	}
	return []computer.InterventionRequest{}, nil
}

// Takeover transfers controller to the human on a live paused/pausable run.
func (a *App) Takeover(ctx context.Context, runID string) error {
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("takeover requires a live run")
	}
	return run.Send(ctx, computer.Control{Kind: "takeover", Epoch: run.Snapshot().Epoch})
}

// Handback returns controller to automation after a human intervention.
func (a *App) Handback(ctx context.Context, runID string) error {
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("handback requires a live run")
	}
	s := run.Snapshot()
	return run.Send(ctx, computer.Control{Kind: "handback", Epoch: s.Epoch})
}

// ActHuman performs one human action against a named control while paused.
// Spec is "set_value Passcode BRANCH-7741", or a press or click of the instant
// grammar, such as "press Dismiss" or "press the Approve tab".
func (a *App) ActHuman(ctx context.Context, runID, spec string) error {
	act, err := parseHumanAct(spec)
	if err != nil {
		return err
	}
	if act.Text != nil {
		if err := CheckInputSafety(ctx, *act.Text); err != nil {
			return err
		}
	}
	e, err := a.entry(runID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done || run == nil {
		return errors.New("act requires a live run")
	}
	s := run.Snapshot()
	if s.Phase != workflow.Paused {
		return errors.New("act requires a paused run")
	}
	o := run.Observation()
	if o == nil || o.Epoch != s.Epoch {
		return errors.New("fresh paused observation required; refresh first")
	}
	if !o.Complete {
		return errors.New("the observation is incomplete; refresh first")
	}
	target, err := act.target(o.Nodes)
	if err != nil {
		return err
	}
	if !slices.Contains(target.Actions, act.Kind) {
		return fmt.Errorf("control %q does not take a %s from here; do it in the application, then refresh", target.Name, act.Kind)
	}
	action := computer.Action{
		// Numbered, so that the same control can be used twice.
		ActionID:      fmt.Sprintf("%s:human:%s:%d", s.RunID, act.Kind, a.humanActs.Add(1)),
		ObservationID: o.ID,
		TargetID:      target.ID,
		Kind:          act.Kind,
		Effect:        "read",
		Text:          act.Text,
	}
	if err := run.Send(ctx, computer.Control{
		Kind:          "human_act",
		Epoch:         s.Epoch,
		ActionID:      action.ActionID,
		ObservationID: o.ID,
		Action:        action,
	}); err != nil {
		return err
	}
	a.noteRecovery(e, "human", act.Kind, PolicySelector{Role: target.Role, Name: target.Name}, o)
	return nil
}

type humanAct struct {
	Kind     string
	Name     string // exactly as it was given
	Bare     string // without the role word at its end
	RoleWord string
	Text     *string
}

// parseHumanAct reads a human act. Entering text names its control and value;
// everything else is the instant grammar.
func parseHumanAct(spec string) (humanAct, error) {
	cmd, ok := instant.Parse(spec, runtime.GOOS)
	verb, rest, _ := strings.Cut(strings.TrimSpace(spec), " ")
	verb = strings.ToLower(verb)
	if verb == "press" || verb == "click" || verb == "tap" || verb == "hit" {
		// A control on the screen may have the name of a key, so what follows the
		// verb is always looked for there first.
		if verb == "tap" || verb == "hit" {
			spec = map[string]string{"tap": "click ", "hit": "press "}[verb] + rest
		}
		kind, name, _, err := parseActSpec(spec)
		if err != nil {
			return humanAct{}, err
		}
		act := humanAct{Kind: kind, Name: name}
		if ok && cmd.Kind == instant.KindNamedPress {
			act.Bare, act.RoleWord = cmd.TargetName, cmd.TargetRole
		}
		return act, nil
	}
	if ok {
		switch cmd.Kind {
		case instant.KindKeyChord, instant.KindScroll, instant.KindRepeat:
			// The run controller takes named controls from a person and nothing
			// else; it would refuse this without telling them.
			return humanAct{}, errors.New("act takes a press, click or text entry on a named control; use the keyboard or scroll in the application itself, then refresh")
		}
	}
	kind, name, text, err := parseActSpec(spec)
	return humanAct{Kind: kind, Name: name, Text: text}, err
}

// target finds the one control an act is for.
func (act humanAct) target(nodes []computer.Node) (computer.Node, error) {
	found := instant.FindControls(nodes, act.Name, "")
	if len(found) == 0 && act.Bare != "" {
		found = instant.FindControls(nodes, act.Bare, act.RoleWord)
	}
	enabled := slices.DeleteFunc(slices.Clone(found), func(n computer.Node) bool { return !n.Enabled })
	switch {
	case len(found) == 0:
		return computer.Node{}, fmt.Errorf("no control named %q in the current observation", act.Name)
	case len(enabled) == 0:
		return computer.Node{}, fmt.Errorf("control %q is disabled", act.Name)
	}
	if act.Text != nil {
		// A label often has the name of its field.
		if fields := slices.DeleteFunc(slices.Clone(enabled), func(n computer.Node) bool { return !n.Editable }); len(fields) > 0 {
			enabled = fields
		}
	} else if able := slices.DeleteFunc(slices.Clone(enabled), func(n computer.Node) bool { return !slices.Contains(n.Actions, act.Kind) }); len(able) > 0 {
		enabled = able
	}
	if len(enabled) > 1 {
		return computer.Node{}, fmt.Errorf("%d controls are named %q; add a role, as in \"press the %s button\"", len(enabled), act.Name, act.Name)
	}
	return enabled[0], nil
}

func parseActSpec(spec string) (kind, name string, text *string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", nil, errors.New("act requires kind and control name")
	}
	parts := strings.SplitN(spec, " ", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return "", "", nil, errors.New("act requires kind and control name, e.g. press Dismiss")
	}
	kind = strings.ToLower(strings.TrimSpace(parts[0]))
	rest := strings.TrimSpace(parts[1])
	switch kind {
	case "press", "click":
		if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `'`) {
			parsed, trailing, err := parseQuotedToken(rest)
			if err != nil {
				return "", "", nil, err
			}
			if strings.TrimSpace(trailing) != "" {
				return "", "", nil, fmt.Errorf("%s accepts only a control name", kind)
			}
			if parsed == "" {
				return "", "", nil, errors.New("control name must not be empty")
			}
			return kind, parsed, nil, nil
		}
		return kind, rest, nil, nil
	case "set_value", "type_text":
		var ctrlName, valueRaw string
		if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `'`) {
			parsed, trailing, err := parseQuotedToken(rest)
			if err != nil {
				return "", "", nil, err
			}
			if parsed == "" {
				return "", "", nil, errors.New("control name must not be empty")
			}
			if trailing == "" || (trailing[0] != ' ' && trailing[0] != '\t') {
				return "", "", nil, errors.New("set_value requires whitespace between control name and text")
			}
			ctrlName = parsed
			valueRaw = strings.TrimSpace(trailing)
		} else {
			nameAndValue := strings.SplitN(rest, " ", 2)
			if len(nameAndValue) != 2 || strings.TrimSpace(nameAndValue[1]) == "" {
				return "", "", nil, errors.New("set_value requires control name and text, e.g. set_value Passcode BRANCH-7741")
			}
			ctrlName = strings.TrimSpace(nameAndValue[0])
			valueRaw = strings.TrimSpace(nameAndValue[1])
		}
		if valueRaw == "" {
			return "", "", nil, errors.New("set_value requires control name and text, e.g. set_value Passcode BRANCH-7741")
		}
		value := valueRaw
		if strings.HasPrefix(valueRaw, `"`) || strings.HasPrefix(valueRaw, `'`) {
			parsedVal, trailing, err := parseQuotedToken(valueRaw)
			if err != nil {
				return "", "", nil, err
			}
			if strings.TrimSpace(trailing) != "" {
				return "", "", nil, errors.New("unexpected trailing text after quoted value")
			}
			if parsedVal == "" {
				return "", "", nil, errors.New("set_value text must not be empty")
			}
			value = parsedVal
		}
		return kind, ctrlName, &value, nil
	default:
		return "", "", nil, fmt.Errorf("unsupported act kind %q", kind)
	}
}

func parseQuotedToken(s string) (token, rest string, err error) {
	if len(s) == 0 || (s[0] != '"' && s[0] != '\'') {
		return "", s, errors.New("expected quoted token")
	}
	quote := s[0]
	var b strings.Builder
	escaped := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			continue
		}
		if quote == '"' && c == '\\' {
			escaped = true
			continue
		}
		if c == quote {
			return b.String(), s[i+1:], nil
		}
		b.WriteByte(c)
	}
	return "", "", errors.New("unterminated quote in act spec")
}
