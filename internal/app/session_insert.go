package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// SessionInsertInputArgs names a reviewed inputs catalog entry and destination
// target for blind session-scoped injection. It never accepts raw secret text.
type SessionInsertInputArgs struct {
	Application string              `json:"application"`
	Key         string              `json:"key"`
	Target      SessionInsertTarget `json:"target"`
}

// SessionInsertTarget identifies either a native desktop control or a browser
// DOM element inside an active interactive session.
type SessionInsertTarget struct {
	Role           string   `json:"role,omitempty"`
	Name           string   `json:"name,omitempty"`
	Identifier     string   `json:"identifier,omitempty"`
	Window         string   `json:"window,omitempty"`
	ExpectedOrigin string   `json:"expected_origin,omitempty"`
	CSSSelector    string   `json:"css_selector,omitempty"`
	ShadowPath     []string `json:"shadow_path,omitempty"`
	FrameOrigin    string   `json:"frame_origin,omitempty"`
}

const sessionInsertInputSchema = `{"type":"object","properties":{"application":{"type":"string","description":"Reviewed inputs application name (for example vani)."},"key":{"type":"string","description":"Reviewed sensitive parameter key name (for example email or work_history)."},"target":{"type":"object","properties":{"role":{"type":"string"},"name":{"type":"string"},"identifier":{"type":"string"},"window":{"type":"string","description":"Optional exact window title requirement for desktop targets."},"expected_origin":{"type":"string","description":"Expected canonical browser origin (for example https://vani.local)."},"css_selector":{"type":"string","description":"Reviewed browser DOM CSS selector."},"shadow_path":{"type":"array","items":{"type":"string"},"description":"Optional composed Shadow DOM host selector path."},"frame_origin":{"type":"string","description":"Optional reviewed iframe origin."}},"additionalProperties":false}},"required":["application","key","target"],"additionalProperties":false}`

func (t SessionInsertTarget) isBrowser() bool {
	return strings.TrimSpace(t.CSSSelector) != "" ||
		strings.TrimSpace(t.ExpectedOrigin) != "" ||
		len(t.ShadowPath) > 0 ||
		strings.TrimSpace(t.FrameOrigin) != ""
}

func (t SessionInsertTarget) label() string {
	switch {
	case strings.TrimSpace(t.Name) != "":
		return t.Name
	case strings.TrimSpace(t.CSSSelector) != "":
		return t.CSSSelector
	case strings.TrimSpace(t.Identifier) != "":
		return t.Identifier
	default:
		return t.Role
	}
}

func (t SessionInsertTarget) isPasswordSelector() bool {
	if strings.EqualFold(strings.TrimSpace(t.Role), "password") {
		return true
	}
	css := strings.ToLower(strings.ReplaceAll(t.CSSSelector, " ", ""))
	return strings.Contains(css, `type=password`) ||
		strings.Contains(css, `type="password"`) ||
		strings.Contains(css, `type='password'`)
}

// SetBrowserAdapter configures a BrowserDOMAdapter used by browser-enabled
// interactive sessions (policies with allowed_origins).
func (a *App) SetBrowserAdapter(adapter BrowserDOMAdapter) {
	a.mu.Lock()
	a.browserAdapter = adapter
	a.mu.Unlock()
}

// AttachSessionBrowser attaches a policy-gated BrowserDOMAdapter to an existing
// interactive session after validating the transport against the session policy.
func (a *App) AttachSessionBrowser(sessionID string, adapter BrowserDOMAdapter) error {
	s, err := a.session(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	closed := s.closed || s.closing != ""
	s.mu.Unlock()
	if closed {
		return errors.New("session is closed")
	}
	bridge, err := NewPolicyGatedBrowserBridge(s.exec.binding.Policy, adapter)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.browser = bridge
	s.mu.Unlock()
	return nil
}

func (s *interactiveSession) watchedSnapshot() []string {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	return slices.Clone(s.watched)
}

func (s *interactiveSession) addWatched(values ...string) {
	s.watchMu.Lock()
	for _, v := range values {
		if v != "" && !slices.Contains(s.watched, v) {
			s.watched = append(s.watched, v)
		}
	}
	snapshot := slices.Clone(s.watched)
	s.watchMu.Unlock()

	if s.exec != nil {
		s.exec.mu.Lock()
		s.exec.privacy.Watched = mergeWatched(s.exec.privacy.Watched, snapshot)
		s.exec.mu.Unlock()
	}
	if s.entry != nil {
		s.entry.mu.Lock()
		s.entry.privacy.Watched = mergeWatched(s.entry.privacy.Watched, snapshot)
		s.entry.mu.Unlock()
	}
}

func mergeWatched(base, extra []string) []string {
	out := slices.Clone(base)
	for _, v := range extra {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// sessionApprovalGate pauses a session-scoped insert_input step inside Jarvis's
// standard run intervention and jarvis.run.control lifecycle.
type sessionApprovalGate struct {
	mu           sync.Mutex
	runID        string
	actionID     string
	epoch        uint64
	detail       []string
	intervention computer.InterventionRequest
	obs          *computer.Observation
	decided      bool
	ch           chan bool
}

func (g *sessionApprovalGate) Snapshot() workflow.State {
	g.mu.Lock()
	defer g.mu.Unlock()
	return workflow.State{
		RunID: g.runID,
		Epoch: g.epoch,
		Phase: workflow.AwaitingApproval,
	}
}

func (g *sessionApprovalGate) Observation() *computer.Observation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.obs
}

func (g *sessionApprovalGate) Controller() string {
	return "human"
}

func (g *sessionApprovalGate) Interventions() []computer.InterventionRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return []computer.InterventionRequest{g.intervention}
}

func (g *sessionApprovalGate) PendingApproval() (string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.actionID, slices.Clone(g.detail)
}

func (g *sessionApprovalGate) control(_ context.Context, c computer.Control) error {
	kind := strings.ToLower(strings.TrimSpace(c.Kind))
	if kind != "approve" && kind != "deny" {
		return fmt.Errorf("control kind %q is not valid while awaiting insert_input approval (use approve, deny, or cancel)", c.Kind)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c.Epoch != 0 && c.Epoch != g.epoch {
		return errors.New("stale control epoch")
	}
	if c.ActionID != g.actionID {
		return fmt.Errorf("control action_id %q does not match pending action %q", c.ActionID, g.actionID)
	}
	if g.decided {
		return errors.New("approval has already been decided")
	}
	g.decided = true
	if kind == "approve" {
		g.intervention.Status = "approved"
	} else {
		g.intervention.Status = "denied"
	}
	g.ch <- (kind == "approve")
	return nil
}

func policyAllowsSensitiveDOMSelector(policy PolicyDocument, sel DOMSelector) bool {
	want := PolicySelector{
		Role:        sel.Role,
		Name:        sel.Name,
		Identifier:  sel.Identifier,
		CSSSelector: sel.CSSSelector,
		ShadowPath:  sel.ShadowPath,
		FrameOrigin: sel.FrameOrigin,
	}
	return policy.containsSelector(policy.SensitiveTargets, want)
}

func (s *interactiveSession) insertInput(ctx context.Context, req SessionInsertInputArgs, paused chan<- struct{}) (string, error) {
	mode := s.currentMode()
	if !mode.AllowsInput() {
		return "", fmt.Errorf("insert_input requires background or drive mode (current mode: %s)", mode)
	}
	inputsBinding, err := s.app.inputsProfile(req.Application)
	if err != nil {
		return "", err
	}
	param, ok := parameterByName(inputsBinding.Profile.Parameters, req.Key)
	if !ok {
		return "", errors.New("unknown inputs parameter")
	}
	if param.Type == "file" {
		return "", errors.New("session insert_input does not support file parameters")
	}
	if req.Target.isPasswordSelector() {
		return "", errors.New("insert-input refuses password targets")
	}

	binding := s.exec.binding
	bound, ok := parameterByName(binding.Profile.Parameters, param.Name)
	if s.app.inputsCatalogOf(binding.Profile) != req.Application || !ok || bound != param {
		return "", fmt.Errorf("session profile %q does not draw on inputs application %q", binding.Profile.Tenant, req.Application)
	}

	isBrowser := req.Target.isBrowser()
	var (
		bridge         *PolicyGatedBrowserBridge
		expectedOrigin string
		domSel         DOMSelector
		desktopTarget  InsertTarget
	)
	if isBrowser {
		s.mu.Lock()
		bridge = s.browser
		s.mu.Unlock()
		if bridge == nil {
			return "", errors.New("browser bridge is not attached to this session")
		}
		expectedOrigin = strings.TrimSpace(req.Target.ExpectedOrigin)
		if expectedOrigin == "" {
			origin, err := bridge.Adapter.CurrentOrigin(ctx)
			if err != nil {
				return "", fmt.Errorf("resolve browser origin: %w", err)
			}
			expectedOrigin = origin
		}
		if !binding.Policy.AllowsOrigin(expectedOrigin) {
			return "", fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, expectedOrigin)
		}
		domSel = DOMSelector{
			CSSSelector: req.Target.CSSSelector,
			ShadowPath:  req.Target.ShadowPath,
			FrameOrigin: req.Target.FrameOrigin,
			Role:        req.Target.Role,
			Name:        req.Target.Name,
			Identifier:  req.Target.Identifier,
		}
		if !binding.Policy.AllowsDOMSelector(domSel, true) {
			return "", fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, domSel.CSSSelector)
		}
		if !policyAllowsSensitiveDOMSelector(binding.Policy, domSel) {
			return "", errors.New("target control is not in the policy's sensitive_targets")
		}
	} else {
		if s.desktop == nil || s.exec.desktop == nil {
			return "", errors.New("desktop broker is not attached to this session")
		}
		desktopTarget = InsertTarget{
			Role:       req.Target.Role,
			Name:       req.Target.Name,
			Identifier: req.Target.Identifier,
			Window:     req.Target.Window,
			PID:        s.exec.session.EffectiveSurface().PID,
			Tenant:     binding.Profile.Tenant,
		}
		if err := desktopTarget.validate(); err != nil {
			return "", err
		}
		inj := brokerInputInjector{app: s.app, application: req.Application, param: param}
		if err := inj.validateBinding(binding, desktopTarget); err != nil {
			return "", err
		}
	}

	targetLabel := s.clean(req.Target.label())
	s.mu.Lock()
	s.insertSeq++
	seq := s.insertSeq
	epoch := s.epoch
	actionID := fmt.Sprintf("%s:insert_input:%02d", s.id, seq)
	act := PlannedAction{
		ActionID: actionID,
		Kind:     "insert_input",
		Target:   targetLabel,
		Effect:   "change",
		Epoch:    epoch,
	}
	s.mu.Unlock()

	yolo := s.app.actsForAgent(s.app.runOperator(s.entry))
	if !yolo {
		detail := fmt.Sprintf("insert_input %s.%s -> %s", req.Application, req.Key, targetLabel)
		var lastObs *computer.Observation
		s.entry.mu.Lock()
		lastObs = s.entry.view.Observation
		s.entry.mu.Unlock()
		gate := &sessionApprovalGate{
			runID:    s.id,
			actionID: actionID,
			epoch:    epoch,
			detail:   []string{detail},
			obs:      lastObs,
			intervention: computer.InterventionRequest{
				ID:         actionID,
				Run:        s.id,
				Capability: "session_insert_input",
				Step:       actionID,
				ReasonCode: "approval_required",
				Controller: "human",
				Status:     "pending",
				Reason:     detail,
				Sequence:   seq,
			},
			ch: make(chan bool, 1),
		}

		s.mu.Lock()
		s.pending = append(s.pending, act)
		s.emitLocked(SessionEvent{Type: "approval_required", Action: &act, Reason: detail})
		s.mu.Unlock()

		s.entry.mu.Lock()
		s.entry.liveSource = gate
		s.entry.controlHook = gate.control
		s.entry.mu.Unlock()
		defer func() {
			s.entry.mu.Lock()
			if s.entry.liveSource == gate {
				s.entry.liveSource = nil
			}
			s.entry.controlHook = nil
			s.entry.mu.Unlock()
		}()

		if err := s.journal("session_insert_input", "approval_required", actionID, detail); err != nil {
			return "", err
		}
		if paused != nil {
			close(paused)
		}

		var approved bool
		select {
		case approved = <-gate.ch:
		case <-ctx.Done():
			s.dropPendingAction(actionID)
			return "", ctx.Err()
		}
		s.dropPendingAction(actionID)
		if !approved {
			if err := s.recordControlEvent("deny", actionID, epoch, "insert_input denied"); err != nil {
				return "", err
			}
			if err := s.journal("session_insert_input", "denied", actionID, "denied "+detail); err != nil {
				return "", err
			}
			s.mu.Lock()
			s.dropped++
			s.emitLocked(SessionEvent{Type: "action_dropped", Action: &act, Reason: "denied"})
			s.mu.Unlock()
			return "denied", nil
		}
		if err := s.recordControlEvent("approve", actionID, epoch, "insert_input approved"); err != nil {
			return "", err
		}
	}

	// Secret resolution happens ONLY after human approval (or in --yolo mode).
	s.app.inputsMu.Lock()
	if err := ctx.Err(); err != nil {
		s.app.inputsMu.Unlock()
		return "", err
	}
	value, blob, err := s.app.resolveStoredInputLocked(req.Application, req.Key, inputsBinding)
	s.app.inputsMu.Unlock()
	if err != nil {
		return "", err
	}

	var secretText string
	switch value.Type {
	case "string":
		secretText = value.Text
	case "object", "array":
		secretText = string(value.JSON)
	default:
		return "", errors.New("unsupported inputs value type for session insert_input")
	}

	// Register the resolved secret in the session scrubber and privacy policy
	// before any logging, injection, or observation capture occurs.
	s.addWatched(secretText)

	auditActor := "person"
	if yolo {
		auditActor = OperatorAgent
	}
	// Logged before the value leaves the host: a failed injection may still have typed it.
	s.app.inputsMu.Lock()
	err = s.app.appendInputsLog(inputsLogLine("insert-input", req.Application, req.Key, auditActor))
	s.app.inputsMu.Unlock()
	if err != nil {
		return "", err
	}

	if isBrowser {
		err = s.injectBrowserValue(ctx, bridge, expectedOrigin, domSel, secretText)
	} else {
		err = s.injectDesktopValue(ctx, actionID, req.Application, param, desktopTarget, secretText)
	}
	if err != nil {
		scrubbed := scrubInsertError(err, value.Display(), blob)
		return "", errors.New(s.clean(scrubbed.Error()))
	}

	summary := fmt.Sprintf("injected %s.%s into %s", req.Application, req.Key, targetLabel)
	if err := s.journal("session_insert_input", "injected", actionID, summary); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.dispatched++
	s.emitLocked(SessionEvent{Type: "action_executed", Action: &act})
	s.mu.Unlock()
	return summary, nil
}

func (s *interactiveSession) dropPendingAction(actionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.IndexFunc(s.pending, func(p PlannedAction) bool { return p.ActionID == actionID }); i >= 0 {
		s.pending = slices.Delete(s.pending, i, i+1)
	}
}

func (s *interactiveSession) recordControlEvent(kind, actionID string, epoch uint64, reason string) error {
	s.mu.Lock()
	record, clean := s.record, s.clean
	s.mu.Unlock()
	return record(computer.Record{
		Kind:     "event",
		Stage:    "session_insert_input",
		ActionID: actionID,
		Actor:    "human",
		Epoch:    epoch,
		Reason:   clean(reason),
		Event:    &workflow.Event{Kind: kind, ActionID: actionID},
	})
}

func (s *interactiveSession) injectDesktopValue(ctx context.Context, actionID, application string, param workflow.Parameter, target InsertTarget, secretText string) error {
	obs, err := s.exec.desktop.Observe(ctx, s.exec.session)
	if err != nil {
		return err
	}
	inj := brokerInputInjector{app: s.app, application: application, param: param}
	node, err := inj.matchNode(obs, target)
	if err != nil {
		return err
	}
	receipt, err := s.exec.desktop.Act(ctx, s.exec.session, computer.Action{
		ActionID:      actionID,
		ObservationID: obs.ID,
		TargetID:      node.ID,
		Kind:          "set_value",
		Effect:        "read",
		Text:          &secretText,
		Sensitive:     true,
	})
	if err != nil {
		return err
	}
	if receipt.Delivery != "sent" {
		return fmt.Errorf("insert-input was not confirmed (delivery %q)", receipt.Delivery)
	}
	// Capture a fresh post-injection observation under the session's privacy policy
	// (masking sensitive_targets and redacting watched values) for the journal.
	if _, err := s.exec.observe(ctx); err != nil {
		return err
	}
	return nil
}

func (s *interactiveSession) injectBrowserValue(ctx context.Context, bridge *PolicyGatedBrowserBridge, expectedOrigin string, sel DOMSelector, secretText string) error {
	qRes, err := bridge.QueryDOM(ctx, DOMQueryRequest{
		ExpectedOrigin: expectedOrigin,
		Selector:       sel,
	})
	if err != nil {
		return err
	}
	if len(qRes.Nodes) != 1 {
		return fmt.Errorf("browser target verification matched %d controls, want 1", len(qRes.Nodes))
	}
	node := qRes.Nodes[0]
	if strings.EqualFold(node.Role, "password") {
		return errors.New("insert-input refuses password controls")
	}
	if !node.Editable || node.Disabled {
		return errors.New("target control is not enabled and editable")
	}
	_, err = bridge.WriteDOM(ctx, DOMWriteRequest{
		ExpectedOrigin: expectedOrigin,
		Selector:       sel,
		Value:          secretText,
		VerifyReadback: true,
	})
	return err
}
