package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// An interactive session is a run that a client steps by hand instead of a
// planner. It is admitted like any run, so it owns the desktop while it is open
// and its session_id is a run_id: jarvis.run.get shows its screen and
// jarvis.run.control approves a change. Its steps go through discoveryExecutor,
// which applies the tenant's policy, the session's mode and the journal.

// ErrStaleSessionEpoch is returned when a step or approval targets an epoch
// that a mode transition has superseded.
var ErrStaleSessionEpoch = errors.New("stale session epoch")

const (
	// sessionReplyWait is how long a request waits for the work it started. A
	// host answers one operation at a time, so longer work is polled for.
	sessionReplyWait = 2 * time.Second
	sessionLifetime  = 4 * time.Hour
	// maxSessionEvents and maxSessionAudio bound what is kept for polling.
	maxSessionEvents = 512
	maxSessionAudio  = 2 << 20
)

// sessionIdle ends a session nobody steps, because it holds the desktop.
var sessionIdle = 15 * time.Minute

// SessionOpenRequest opens an interactive session on a tenant's application.
// Mode defaults to dry_run and voice to off.
type SessionOpenRequest struct {
	Tenant string                    `json:"tenant"`
	PID    uint32                    `json:"pid,omitempty"`
	Mode   computer.SessionMode      `json:"mode,omitempty"`
	Inputs map[string]workflow.Value `json:"inputs,omitempty"`
	// VoiceEnabled opens a live voice session beside this one. LiveProvider is
	// gemini (the default) or fixture, which answers offline.
	VoiceEnabled bool   `json:"voice_enabled,omitempty"`
	LiveProvider string `json:"live_provider,omitempty"`
}

// SessionModeRequest attaches the session again in another mode. The epoch moves
// on and plans made in the old mode are dropped.
type SessionModeRequest struct {
	SessionID string               `json:"session_id"`
	Mode      computer.SessionMode `json:"mode"`
	Epoch     uint64               `json:"epoch,omitempty"`
	Reason    string               `json:"reason,omitempty"`
}

// SessionStepRequest is one step on an open session. Kind is
//   - observe: capture the screen;
//   - plan: take Step. A dry run records it as pending, a guide points at the
//     control, drive and background carry it out;
//   - approve, deny: decide on a step that a dry run left pending;
//   - guide: draw Overlay (guide mode only);
//   - voice: send Prompt or audio to the live voice model;
//   - barge_in: silence the spoken answer in progress.
type SessionStepRequest struct {
	SessionID string                `json:"session_id"`
	Kind      string                `json:"kind"`
	Epoch     uint64                `json:"epoch,omitempty"`
	ActionID  string                `json:"action_id,omitempty"`
	Step      *discoveryStepArgs    `json:"step,omitempty"`
	Overlay   *discoveryOverlayArgs `json:"overlay,omitempty"`
	Prompt    string                `json:"prompt,omitempty"`
	// AudioPCM16B64 is mono PCM16LE at SampleRateHz (default 16000).
	AudioPCM16B64 string `json:"audio_pcm16_base64,omitempty"`
	SampleRateHz  int    `json:"sample_rate_hz,omitempty"`
}

// SessionGetRequest polls a session. CursorEvents is the event_cursor of the
// last answer; events before it are left out.
type SessionGetRequest struct {
	SessionID    string `json:"session_id"`
	CursorEvents uint64 `json:"cursor_events,omitempty"`
}

type SessionCloseRequest struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason,omitempty"`
}

// PlannedAction is a step that a dry run checked and did not carry out. Its
// effect comes from the tenant's policy, never from the caller.
type PlannedAction struct {
	ActionID string `json:"action_id"`
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Effect   string `json:"effect,omitempty"`
	Epoch    uint64 `json:"epoch"`
}

// SessionView summarizes an interactive session.
type SessionView struct {
	Protocol  int                  `json:"protocol"`
	SessionID string               `json:"session_id"` // also a run_id
	Mode      computer.SessionMode `json:"mode"`
	Epoch     uint64               `json:"epoch"`
	// Busy names the work in progress. The session takes no other step until it
	// ends; one that waits for an approval is decided with jarvis.run.control.
	Busy     string `json:"busy,omitempty"`
	LastStep string `json:"last_step,omitempty"`
	// LastResult and LastError are what the last finished step answered.
	LastResult     string          `json:"last_result,omitempty"`
	LastError      string          `json:"last_error,omitempty"`
	VoiceEnabled   bool            `json:"voice_enabled"`
	LiveProvider   string          `json:"live_provider,omitempty"`
	VoiceTurnState voice.TurnState `json:"voice_turn_state,omitempty"`
	Closed         bool            `json:"closed"`
	EvidenceDir    string          `json:"evidence_dir"`
	PendingActions []PlannedAction `json:"pending_actions"`
	DroppedActions int             `json:"dropped_actions,omitempty"`
	// DispatchedCount counts the steps that drive or background carried out.
	DispatchedCount int    `json:"dispatched_count"`
	EventCursor     uint64 `json:"event_cursor"`
	Operator        string `json:"operator,omitempty"`
}

// SessionStepResult is a session with the events it produced.
type SessionStepResult struct {
	Session SessionView    `json:"session"`
	Events  []SessionEvent `json:"events"`
}

type sessionWork struct {
	kind string
	run  func(context.Context) (string, error)
	done chan struct{}
}

// modeSwitchable is implemented by runs that support live broker mode
// transitions via SwitchSessionMode (both interactive sessions and active
// discovery runs).
type modeSwitchable interface {
	switchMode(ctx context.Context, mode computer.SessionMode, epoch uint64, reason string) (SessionStepResult, error)
}

// liveAttachment owns the active desktop appSession for a run that can switch
// modes mid-flight. Detaching and reattaching preserves the target PID and any
// owned synthetic bank process across mode transitions.
type liveAttachment struct {
	app           *App
	entry         *runEntry
	runID         string
	binding       tenantBinding
	inputs        map[string]workflow.Value
	mismatchError func(computer.Window) error

	mu      sync.Mutex
	desktop *appSession
}

func (l *liveAttachment) attach(ctx context.Context, mode computer.SessionMode, pid uint32, bank *ownedBank) (*appSession, computer.PrivacyPolicy, error) {
	b, e := l.binding, l.entry
	as, err := l.app.openAppSession(ctx, appSessionOptions{
		RunID: l.runID, Application: b.Profile.Application, Tenant: b.Profile.Tenant, PID: pid, Mode: mode, BankDirName: l.runID,
		ReadOnlyTargets: b.Profile.ReadOnlyTargets, WindowMatcher: b.Profile.windowMatcher(), Sandbox: b.Policy.CompileSandboxManifest(),
		OnAdmission: func(admission computer.AttachmentReadiness) {
			e.mu.Lock()
			e.view.Admission = admission
			e.mu.Unlock()
		},
		MismatchError: l.mismatchError,
	})
	if err != nil {
		return nil, computer.PrivacyPolicy{}, errors.Join(err, bank.stop())
	}
	if bank != nil {
		as.bank = bank
	}
	l.mu.Lock()
	l.desktop = as
	l.mu.Unlock()
	privacy := capture.Scope(bankPrivacy(b.Policy, l.inputs), as.session)
	e.mu.Lock()
	e.session, e.privacy, e.view.Mode, e.view.Observation = as.session, privacy, mode, nil
	e.mu.Unlock()
	return as, privacy, nil
}

func (l *liveAttachment) reattach(ctx context.Context, mode computer.SessionMode, currentSession computer.Session) (*appSession, computer.PrivacyPolicy, error) {
	l.mu.Lock()
	old := l.desktop
	l.desktop = nil
	l.mu.Unlock()
	if old == nil {
		return nil, computer.PrivacyPolicy{}, errors.New("no active desktop attachment")
	}
	pid := currentSession.EffectiveSurface().PID
	if pid == 0 {
		pid = old.session.EffectiveSurface().PID
	}
	bank := old.bank
	old.bank = nil
	var err error
	old.close(&err, func() computer.Session { return currentSession })
	if err != nil {
		return nil, computer.PrivacyPolicy{}, errors.Join(fmt.Errorf("detach before the mode change: %w", err), bank.stop())
	}
	return l.attach(ctx, mode, pid, bank)
}

func (l *liveAttachment) close(failure *error, resolve func() computer.Session) {
	if l == nil {
		return
	}
	l.mu.Lock()
	as := l.desktop
	l.desktop = nil
	l.mu.Unlock()
	as.close(failure, resolve)
}

type interactiveSession struct {
	app     *App
	entry   *runEntry
	id      string
	actor   string // who the journal says stepped it
	byAgent bool   // an agent transport opened it, so agents may step it
	work    chan sessionWork

	// Only the worker goroutine uses these after the session is ready.
	attachment *liveAttachment
	exec       *discoveryExecutor

	mu         sync.Mutex
	mode       computer.SessionMode
	epoch      uint64
	busy       string
	lastStep   string
	lastResult string
	lastError  string
	closed     bool
	closing    string
	pending    []PlannedAction
	dropped    int
	dispatched int
	record     func(computer.Record) error
	clean      func(string) string

	liveProvider string
	audio        chan sessionAudio
	voiceDone    <-chan struct{} // set before the session is ready
	muted        bool
	speaking     bool

	events     []SessionEvent
	eventSeq   uint64
	audioBytes int
	stream     io.Writer
}

func (a *App) configureSession(register opRegistrar) error {
	return errors.Join(
		register("jarvis.session.open", handler(func(ctx context.Context, p SessionOpenRequest) (SessionStepResult, error) {
			return a.OpenSession(ctx, p)
		})),
		register("jarvis.session.mode", handler(func(ctx context.Context, p SessionModeRequest) (SessionStepResult, error) {
			return a.SwitchSessionMode(ctx, p)
		})),
		register("jarvis.session.step", handler(func(ctx context.Context, p SessionStepRequest) (SessionStepResult, error) {
			return a.StepSession(ctx, p)
		})),
		register("jarvis.session.get", handler(func(_ context.Context, p SessionGetRequest) (SessionStepResult, error) {
			return a.GetSession(p)
		})),
		register("jarvis.session.close", handler(func(ctx context.Context, p SessionCloseRequest) (SessionStepResult, error) {
			return a.CloseSession(ctx, p)
		})),
	)
}

// OpenSession admits a session and starts attaching it. The answer may still say
// busy "open"; steps are refused until that ends.
func (a *App) OpenSession(ctx context.Context, req SessionOpenRequest) (SessionStepResult, error) {
	mode, err := computer.ParseExecutionMode(string(req.Mode))
	if err != nil {
		return SessionStepResult{}, err
	}
	live, err := normalizeLiveProvider(req.LiveProvider, req.VoiceEnabled)
	if err != nil {
		return SessionStepResult{}, err
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		return SessionStepResult{}, err
	}
	if req.PID == 0 && binding.Profile.Application != BankApplication {
		return SessionStepResult{}, errPIDRequired(binding.Profile.Application)
	}
	params, err := sensitiveInputs(binding.Profile, req.Inputs)
	if err != nil {
		return SessionStepResult{}, err
	}
	operator := a.requestOperator(ctx)
	runCtx, e, inputs, err := a.admitRun(runAdmission{phase: "interactive", timeout: sessionLifetime, inputs: req.Inputs, operator: operator, mode: mode})
	if err != nil {
		return SessionStepResult{}, err
	}
	req.Inputs = inputs
	e.mu.Lock()
	e.application, e.tenant = binding.Profile.Application, binding.Profile.Tenant
	e.mu.Unlock()
	s := &interactiveSession{
		app: a, entry: e, id: e.view.RunID, actor: "human", byAgent: a.fromAgent(ctx),
		work: make(chan sessionWork, 1), mode: mode, epoch: 1, busy: "open",
		record: func(computer.Record) error { return nil }, clean: a.scrubVoiceText,
		liveProvider: live,
	}
	if s.byAgent {
		s.actor = OperatorAgent
	}
	a.mu.Lock()
	if a.sessions == nil {
		a.sessions = map[string]*interactiveSession{}
	}
	if a.modeSwitchers == nil {
		a.modeSwitchers = map[string]modeSwitchable{}
	}
	a.sessions[s.id] = s
	a.modeSwitchers[s.id] = s
	a.mu.Unlock()
	opened := make(chan struct{})
	go s.serve(runCtx, req, binding, params, opened)
	return s.await(ctx, opened, 0), nil
}

func (a *App) registerModeSwitcher(id string, m modeSwitchable) {
	a.mu.Lock()
	if a.modeSwitchers == nil {
		a.modeSwitchers = map[string]modeSwitchable{}
	}
	a.modeSwitchers[id] = m
	a.mu.Unlock()
}

func (a *App) unregisterModeSwitcher(id string) {
	a.mu.Lock()
	delete(a.modeSwitchers, id)
	a.mu.Unlock()
}

func (a *App) modeSwitcher(id string) (modeSwitchable, error) {
	a.mu.Lock()
	m := a.modeSwitchers[id]
	a.mu.Unlock()
	if m == nil {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	return m, nil
}

// SwitchSessionMode detaches the session or active discovery run and attaches
// it in another mode: the broker fixes a mode for the life of an attachment.
func (a *App) SwitchSessionMode(ctx context.Context, req SessionModeRequest) (SessionStepResult, error) {
	m, err := a.modeSwitcher(req.SessionID)
	if err != nil {
		return SessionStepResult{}, err
	}
	if req.Mode == "" {
		return SessionStepResult{}, errors.New("mode is required")
	}
	mode, err := computer.ParseExecutionMode(string(req.Mode))
	if err != nil {
		return SessionStepResult{}, err
	}
	return m.switchMode(ctx, mode, req.Epoch, req.Reason)
}

func (s *interactiveSession) switchMode(ctx context.Context, mode computer.SessionMode, epoch uint64, reason string) (SessionStepResult, error) {
	return s.do(ctx, "mode", epoch, func() { s.fenceLocked(mode) }, func(ctx context.Context) (string, error) {
		// Here and not before: the session's own goroutine sets the scrubber.
		cleaned := s.clean(reason)
		if err := s.reattach(ctx, mode); err != nil {
			return "", err
		}
		if err := s.journal("session_mode", string(mode), "", cleaned); err != nil {
			return "", err
		}
		s.emit(SessionEvent{Type: "mode_changed", Reason: cleaned})
		return "attached in " + string(mode), nil
	})
}

// fenceLocked moves the epoch on, so nothing decided in the old mode still
// applies in the new one.
func (s *interactiveSession) fenceLocked(mode computer.SessionMode) {
	previous := s.mode
	s.mode = mode
	s.epoch++
	for _, act := range s.pending {
		s.dropped++
		s.emitLocked(SessionEvent{Type: "action_dropped", Action: &act, Reason: "planned in " + string(previous) + " mode"})
	}
	s.pending = nil
}

func (a *App) StepSession(ctx context.Context, req SessionStepRequest) (SessionStepResult, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionStepResult{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	switch kind {
	case "observe":
		return s.do(ctx, kind, req.Epoch, nil, func(ctx context.Context) (string, error) {
			o, err := s.exec.observe(ctx)
			return o.ID, err
		})
	case "plan":
		if req.Step == nil {
			return SessionStepResult{}, errors.New("plan needs step")
		}
		return s.do(ctx, kind, req.Epoch, nil, func(ctx context.Context) (string, error) { return s.plan(ctx, *req.Step) })
	case "guide":
		if req.Overlay == nil {
			return SessionStepResult{}, errors.New("guide needs overlay")
		}
		return s.do(ctx, kind, req.Epoch, nil, func(ctx context.Context) (string, error) { return s.draw(ctx, *req.Overlay) })
	case "approve", "deny":
		return s.do(ctx, kind, req.Epoch, nil, func(context.Context) (string, error) { return s.decide(req.ActionID, kind == "approve") })
	case "voice":
		return s.voiceStep(ctx, req)
	case "barge_in":
		return s.bargeIn(req.Epoch)
	}
	return SessionStepResult{}, fmt.Errorf("unsupported session step kind %q", req.Kind)
}

// GetSession answers the session's state and the events after a cursor.
func (a *App) GetSession(req SessionGetRequest) (SessionStepResult, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionStepResult{}, err
	}
	return s.result(req.CursorEvents), nil
}

// CloseSession ends the session, whatever step is in progress.
func (a *App) CloseSession(ctx context.Context, req SessionCloseRequest) (SessionStepResult, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionStepResult{}, err
	}
	s.mu.Lock()
	cursor := s.eventSeq
	if s.closing == "" {
		s.closing = "session closed"
		if reason := s.clean(req.Reason); reason != "" {
			s.closing = reason
		}
	}
	s.mu.Unlock()
	s.entry.cancel()
	return s.await(ctx, s.entry.done, cursor), nil
}

// AttachSessionStream copies the session's events and spoken audio to w as
// frames that DecodeFrame reads. It is for a Go program that embeds the App; no
// operation offers it. A write that fails detaches w, and a slow one holds the
// session up.
func (a *App) AttachSessionStream(sessionID string, w io.Writer) error {
	s, err := a.session(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.stream = w
	s.mu.Unlock()
	return nil
}

func (a *App) session(id string) (*interactiveSession, error) {
	a.mu.Lock()
	s := a.sessions[id]
	a.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	return s, nil
}

// do gives one piece of work to the session's worker and waits briefly for it.
// prepare runs under the lock once the step is admitted.
func (s *interactiveSession) do(ctx context.Context, kind string, epoch uint64, prepare func(), run func(context.Context) (string, error)) (SessionStepResult, error) {
	w := sessionWork{kind: kind, run: run, done: make(chan struct{})}
	s.mu.Lock()
	if err := s.admitLocked(epoch); err != nil {
		s.mu.Unlock()
		return SessionStepResult{}, err
	}
	if s.busy != "" {
		busy := s.busy
		s.mu.Unlock()
		return SessionStepResult{}, fmt.Errorf("the session is busy with %s; poll jarvis.session.get", busy)
	}
	s.busy = kind
	cursor := s.eventSeq
	if prepare != nil {
		prepare()
	}
	s.mu.Unlock()
	s.work <- w // never blocks: busy admits one piece of work at a time
	return s.await(ctx, w.done, cursor), nil
}

func (s *interactiveSession) admitLocked(epoch uint64) error {
	switch {
	case s.closed || s.closing != "":
		return errors.New("session is closed")
	case epoch != 0 && epoch != s.epoch:
		return fmt.Errorf("%w: got %d, current %d", ErrStaleSessionEpoch, epoch, s.epoch)
	}
	return nil
}

func (s *interactiveSession) await(ctx context.Context, done <-chan struct{}, cursor uint64) SessionStepResult {
	timer := time.NewTimer(sessionReplyWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-s.entry.done:
	case <-ctx.Done():
	case <-timer.C:
	}
	return s.result(cursor)
}

// serve owns the desktop for the life of the session.
func (s *interactiveSession) serve(ctx context.Context, req SessionOpenRequest, binding tenantBinding, params []workflow.Parameter, opened chan struct{}) {
	a, e := s.app, s.entry
	var failure error
	var recorder *Recorder
	defer func() {
		s.stopVoice()
		s.mu.Lock()
		reason := s.closing
		s.mu.Unlock()
		if failure == nil && reason == "" {
			reason = "session ended: " + context.Cause(ctx).Error()
		} else if failure != nil && reason == "" {
			reason = s.clean(failure.Error())
		} else if errors.Is(failure, context.Canceled) {
			failure = nil // it was asked to close
		}
		s.attachment.close(&failure, func() computer.Session {
			if s.exec != nil {
				return s.exec.session
			}
			return computer.Session{}
		})
		if recorder != nil {
			_ = s.journal("session_closed", "", "", reason)
			result := computer.RunResult{}
			if s.exec != nil {
				result = s.exec.lastResult()
			}
			result.State.RunID = e.view.RunID
			result.State.Phase = workflow.Completed
			if failure != nil {
				result.Error = s.clean(failure.Error())
				result.State.Phase = workflow.Failed
			}
			// Steps that were carried out are in the journal, whatever the mode is now.
			if s.dispatches() == 0 {
				failure = errors.Join(failure, writeModeSidecar(e.view.EvidenceDir, s.currentMode()))
			}
			failure = errors.Join(failure, recorder.Finish(result, nil))
		}
		s.mu.Lock()
		s.closed, s.busy = true, ""
		if s.closing == "" {
			s.closing = reason
		}
		if failure != nil {
			s.lastError = s.clean(failure.Error())
		}
		s.emitLocked(SessionEvent{Type: "session_closed", Reason: reason})
		s.mu.Unlock()
		a.finishRun(e, func(e *runEntry) {
			e.run = nil
			if failure != nil {
				failure = &cleanedError{text: s.clean(failure.Error()), err: failure}
			}
			finishDiscoveryView(&e.view, failure)
		})
	}()

	contract, err := defaultDiscoveryContract()
	if err != nil {
		failure = err
		return
	}
	recorder, failure = newDiscoveryRecorder(e.view.EvidenceDir, binding, contract, computer.Session{RunID: s.id}, a.runOperator(e))
	if failure != nil {
		recorder = nil
		return
	}
	scrubber := a.newScrubber()
	unattended := a.actsForAgent(a.runOperator(e))
	s.exec = &discoveryExecutor{
		binding: binding, unattended: unattended, mode: s.currentMode(), clocks: &discoveryClocks{},
		task: "interactive session", params: params, inputs: req.Inputs, entry: e, cancel: e.cancel,
		recorder: recorder, record: a.discoverySink(recorder, e), frameGate: newLumaFrameGate(),
		targets: map[string]workflow.Selector{}, session: computer.Session{RunID: s.id},
	}
	s.exec.privacy = bankPrivacy(binding.Policy, req.Inputs)
	// The watched values are the session's inputs, which attach does not change.
	// It does replace exec.privacy, and requests scrub on other goroutines.
	watched := s.exec.privacy.Watched
	s.exec.clean = func(text string) string { return redactWatched(scrubber.Clean(text), watched) }
	recorder.setScrubber(s.exec.clean)
	s.mu.Lock()
	s.record, s.clean = s.exec.record, s.exec.clean
	s.mu.Unlock()
	s.attachment = &liveAttachment{
		app:     s.app,
		entry:   e,
		runID:   s.id,
		binding: binding,
		inputs:  req.Inputs,
		mismatchError: func(computer.Window) error {
			return errors.New("session attachment does not match the trusted tenant profile")
		},
	}
	if failure = s.attach(ctx, s.currentMode(), req.PID, nil); failure != nil {
		return
	}
	if s.liveProvider != "" {
		if failure = s.startVoice(ctx); failure != nil {
			return
		}
	}
	if failure = s.journal("session_opened", string(s.currentMode()), "", fmt.Sprintf("voice=%t", s.liveProvider != "")); failure != nil {
		return
	}
	s.mu.Lock()
	s.busy = ""
	s.emitLocked(SessionEvent{Type: "session_opened"})
	s.mu.Unlock()
	close(opened)

	idle := time.NewTimer(sessionIdle)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			failure = fmt.Errorf("closed after %s without a step", sessionIdle)
			return
		case w := <-s.work:
			text, err := w.run(ctx)
			s.mu.Lock()
			s.busy, s.lastStep, s.lastResult, s.lastError = "", w.kind, text, ""
			if err != nil {
				s.lastError = s.clean(err.Error())
				s.emitLocked(SessionEvent{Type: "step_failed", Reason: s.lastError})
			}
			s.mu.Unlock()
			// A step that stopped part way leaves the screen in doubt, and a mode
			// that could not be attached leaves no session at all.
			if failure = s.exec.stopped(); failure == nil && err != nil && w.kind == "mode" {
				failure = err
			}
			close(w.done)
			if failure != nil {
				return
			}
			idle.Reset(sessionIdle)
		}
	}
}

func (s *interactiveSession) currentMode() computer.SessionMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

func (s *interactiveSession) dispatches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatched
}

// attach opens the desktop session in mode. bank is the synthetic bank an
// earlier attachment started, which this one goes on using.
func (s *interactiveSession) attach(ctx context.Context, mode computer.SessionMode, pid uint32, bank *ownedBank) error {
	as, privacy, err := s.attachment.attach(ctx, mode, pid, bank)
	if err != nil {
		return err
	}
	s.applyAttachment(ctx, as, privacy, mode)
	return nil
}

func (s *interactiveSession) reattach(ctx context.Context, mode computer.SessionMode) error {
	as, privacy, err := s.attachment.reattach(ctx, mode, s.exec.session)
	if err != nil {
		return err
	}
	s.applyAttachment(ctx, as, privacy, mode)
	return nil
}

func (s *interactiveSession) applyAttachment(ctx context.Context, as *appSession, privacy computer.PrivacyPolicy, mode computer.SessionMode) {
	s.exec.mu.Lock()
	s.exec.desktop, s.exec.session, s.exec.privacy, s.exec.mode = as.client, as.session, privacy, mode
	s.exec.last = nil
	s.exec.mu.Unlock()
	s.exec.recorder.SetSession(as.session)
	s.exec.startAXWakeup(ctx)
}

// plan takes one typed step in the session's mode.
func (s *interactiveSession) plan(ctx context.Context, args discoveryStepArgs) (string, error) {
	mode := s.currentMode()
	if mode == computer.ModeGuide {
		return s.pointAt(ctx, args)
	}
	_, before := s.exec.trace()
	res := s.exec.runStep(ctx, args)
	targets, steps := s.exec.trace()
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := steps[len(before):]
	for i, step := range slices.Concat(kept, res.lost) {
		act := PlannedAction{ActionID: s.id + ":" + step.ID, Kind: step.Kind, Target: s.clean(targets[step.Target].Primary().Name), Effect: step.Effect, Epoch: s.epoch}
		event := "action_executed"
		if mode == computer.ModeDryRun {
			event = "planned_action"
			s.pending = append(s.pending, act)
		} else if step.Kind != "conclude" { // a conclusion is only noted
			s.dispatched++
		}
		reason := ""
		if i >= len(kept) { // it reached the application and did not do what it should
			reason = s.clean(res.message())
		}
		s.emitLocked(SessionEvent{Type: event, Action: &act, Reason: reason})
	}
	if res.IsError {
		return "", errors.New(res.message())
	}
	return sessionText(res), nil
}

// sessionText is a step's answer without the screen, which jarvis.run.get shows.
func sessionText(res discoveryToolResult) string {
	if len(res.Content) > 0 {
		text := "done; read the screen with jarvis.run.get"
		if res.Note != "" {
			text += "; " + res.Note
		}
		return text
	}
	return res.Text
}

// pointAt highlights the control a step names, for a person to use.
func (s *interactiveSession) pointAt(ctx context.Context, args discoveryStepArgs) (string, error) {
	ladder, err := discoveryTargetSelector(args)
	if err != nil {
		return "", err
	}
	o, err := s.exec.observe(ctx)
	if err != nil {
		return "", err
	}
	for _, want := range append(slices.Clone(ladder.Strategies), ladder) {
		var hit *computer.Node
		matches := 0
		for i, n := range o.Nodes {
			if want.Name != "" && n.Name == want.Name && (want.Role == "" || n.Role == want.Role) && n.Bounds != nil {
				hit = &o.Nodes[i]
				matches++
			}
		}
		if matches == 1 {
			return s.draw(ctx, discoveryOverlayArgs{Verb: computer.OverlayHighlight, Bounds: hit.Bounds, Label: args.Kind + " " + hit.Name})
		}
	}
	return "", errors.New("the step names no single visible control to point at")
}

func (s *interactiveSession) draw(ctx context.Context, args discoveryOverlayArgs) (string, error) {
	s.exec.mu.Lock()
	res := s.exec.overlay(ctx, args)
	s.exec.mu.Unlock()
	if res.IsError {
		return "", errors.New(res.message())
	}
	args.Label = s.clean(args.Label)
	s.emit(SessionEvent{Type: "guide_overlay", Overlay: &args})
	return res.Text, nil
}

// decide records a person's answer to a planned step. Nothing is carried out: a
// dry run sends no input, and in another mode the plan no longer exists.
func (s *interactiveSession) decide(id string, approve bool) (string, error) {
	s.mu.Lock()
	i := slices.IndexFunc(s.pending, func(p PlannedAction) bool { return p.ActionID == id })
	if i < 0 {
		s.mu.Unlock()
		return "", fmt.Errorf("%w: no planned action %q", ErrStaleSessionEpoch, id)
	}
	act := s.pending[i]
	s.pending = slices.Delete(s.pending, i, i+1)
	stage, event := "approved", "action_approved"
	if !approve {
		stage, event = "denied", "action_dropped"
		s.dropped++
	}
	s.mu.Unlock()
	if err := s.journal("session_approval", stage, act.ActionID, "plan "+stage+"; nothing was carried out"); err != nil {
		return "", err
	}
	s.emit(SessionEvent{Type: event, Action: &act, Reason: stage})
	return stage, nil
}

func (s *interactiveSession) journal(kind, stage, actionID, reason string) error {
	s.mu.Lock()
	record, clean, epoch := s.record, s.clean, uint64(0)
	s.mu.Unlock()
	if s.exec != nil {
		s.exec.mu.Lock()
		epoch = s.exec.session.Epoch
		s.exec.mu.Unlock()
	}
	return record(computer.Record{Kind: kind, Stage: stage, ActionID: actionID, Actor: s.actor, Epoch: epoch, Reason: clean(reason)})
}

func (s *interactiveSession) emit(ev SessionEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitLocked(ev)
}

func (s *interactiveSession) emitLocked(ev SessionEvent) {
	s.eventSeq++
	ev.Protocol, ev.Sequence, ev.SessionID, ev.Epoch, ev.Mode = SessionProtocolVersion, s.eventSeq, s.id, s.epoch, s.mode
	ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	s.events = append(s.events, ev)
	s.audioBytes += len(ev.Audio)
	for len(s.events) > maxSessionEvents || s.audioBytes > maxSessionAudio {
		s.audioBytes -= len(s.events[0].Audio)
		s.events[0] = SessionEvent{}
		s.events = s.events[1:]
	}
	if s.stream == nil {
		return
	}
	frame := SessionStreamFrame{Type: FrameTypeJSONControl, Event: &ev}
	if len(ev.Audio) > 0 {
		frame = SessionStreamFrame{Type: FrameTypePCM16Audio, Audio: &PCM16AudioFrame{Direction: AudioDirectionOutput, SampleRateHz: liveOutputRateHz, Channels: 1, Epoch: ev.Epoch, Data: ev.Audio}}
	}
	if EncodeFrame(s.stream, frame) != nil {
		s.stream = nil
	}
}

func (s *interactiveSession) result(cursor uint64) SessionStepResult {
	turn := voice.TurnState("")
	if s.liveProvider != "" {
		turn = s.app.VoiceStatus().TurnState
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := SessionStepResult{Events: []SessionEvent{}, Session: SessionView{
		Protocol: SessionProtocolVersion, SessionID: s.id, Mode: s.mode, Epoch: s.epoch,
		Busy: s.busy, LastStep: s.lastStep, LastResult: s.lastResult, LastError: s.lastError,
		VoiceEnabled: s.liveProvider != "", LiveProvider: s.liveProvider, VoiceTurnState: turn,
		Closed: s.closed, EvidenceDir: s.entry.view.EvidenceDir,
		PendingActions: append([]PlannedAction{}, s.pending...), DroppedActions: s.dropped,
		DispatchedCount: s.dispatched, EventCursor: s.eventSeq, Operator: s.app.runOperator(s.entry),
	}}
	for _, ev := range s.events {
		if ev.Sequence > cursor {
			out.Events = append(out.Events, ev)
		}
	}
	return out
}

// sessionNeedsHuman reports what in a session request only a person, or an agent
// in yolo mode, may ask for: control of the pointer and keyboard, a microphone's
// audio sent to a provider, and an approval. A discovery and a task take the same
// drive mode for steps nobody has reviewed, so the mode is held there too. A
// replay is not: its steps are a capability the policy admitted.
func sessionNeedsHuman(op string, params json.RawMessage) (string, bool) {
	session := op == "jarvis.session.open" || op == "jarvis.session.mode" || op == "jarvis.session.step"
	if !session && op != "jarvis.discovery.start" && op != "jarvis.task.run" {
		return "", false
	}
	fields, err := objectFields(params)
	if err != nil {
		return "unreadable params", true
	}
	for key, value := range fields {
		var text string
		isText := json.Unmarshal(value, &text) == nil
		text = strings.ToLower(strings.TrimSpace(text))
		switch strings.ToLower(key) {
		case "mode":
			if !isText || text == string(computer.ModeDrive) {
				return "drive mode", true
			}
		}
		if !session {
			continue
		}
		switch strings.ToLower(key) {
		case "voice_enabled":
			if enabled := false; json.Unmarshal(value, &enabled) != nil || enabled {
				return "live voice", true
			}
		case "live_provider":
			if !isText || text != "" {
				return "live voice", true
			}
		case "kind":
			if !isText || text == "approve" || text == "voice" {
				return "step " + text, true
			}
		}
	}
	return "", false
}

// admitSessionCaller keeps an agent off a session that a person opened: its
// journal would call the agent's steps the person's.
func (a *App) admitSessionCaller(op string, params json.RawMessage) *serve.Error {
	if !strings.HasPrefix(op, "jarvis.session.") || op == "jarvis.session.open" {
		return nil
	}
	fields, err := objectFields(params)
	if err != nil {
		return refuse(serve.ErrBadRequest, "%s params: %v", op, err)
	}
	for key, value := range fields {
		var id string
		if !strings.EqualFold(key, "session_id") || json.Unmarshal(value, &id) != nil {
			continue
		}
		if s, err := a.session(id); err == nil && !s.byAgent {
			return refuse(ErrAgentRefused, "%s: session %s was opened by a person; an agent may use only sessions an agent opened", op, id)
		}
	}
	return nil
}

func decodeSessionAudio(b64 string, rate int) (sessionAudio, error) {
	if rate == 0 {
		rate = voice.TargetSampleRate
	}
	if base64.StdEncoding.DecodedLen(len(b64)) > maxSessionAudio {
		return sessionAudio{}, fmt.Errorf("audio is larger than %d bytes", maxSessionAudio)
	}
	pcm, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return sessionAudio{}, errors.New("audio_pcm16_base64 is not base64")
	}
	return sessionAudio{pcm, rate}, voice.ValidatePCM16LE(pcm, rate)
}
