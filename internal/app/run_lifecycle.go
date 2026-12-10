package app

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type runSpec struct {
	phase             workflow.Phase
	timeout           time.Duration
	program           *workflow.Program
	programGeneration uint64
	assisted          bool
	inputs            map[string]workflow.Value
}

type runHandle struct {
	app    *App
	ctx    context.Context
	entry  *runEntry
	inputs map[string]workflow.Value
}

func (a *App) launchRun(spec runSpec, finalize func(*runEntry, error), body func(*runHandle) error) (string, error) {
	id, err := identifier()
	if err != nil {
		return "", err
	}
	inputs := make(map[string]workflow.Value, len(spec.inputs))
	for k, v := range spec.inputs {
		inputs[k] = v
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if spec.timeout > 0 {
		ctx, cancel = context.WithTimeout(a.ctx, spec.timeout)
	} else {
		ctx, cancel = context.WithCancel(a.ctx)
	}
	view := RunView{
		RunID:             id,
		State:             workflow.State{Phase: spec.phase},
		ProgramGeneration: spec.programGeneration,
		EvidenceDir:       filepath.Join(a.cfg.Root, "evidence", "private", id),
		Records:           []computer.Record{},
		Operator:          a.cfg.Operator,
	}
	if spec.program != nil {
		view.Capability = spec.program.Capability()
	}
	entry := &runEntry{
		startedAt: time.Now().UTC(),
		program:   spec.program,
		cancel:    cancel,
		done:      make(chan struct{}),
		assisted:  spec.assisted,
		view:      view,
	}
	if admitGate != nil {
		admitGate()
	}
	a.mu.Lock()
	if err := a.ctx.Err(); err != nil {
		a.mu.Unlock()
		cancel()
		return "", err
	}
	if a.active != "" {
		owner := a.active
		a.mu.Unlock()
		cancel()
		return "", errors.New("interactive desktop already owned by run " + owner)
	}
	if len(a.runs) >= 512 {
		a.mu.Unlock()
		cancel()
		return "", errors.New("512-run session limit reached; restart host after exporting evidence")
	}
	a.active = id
	a.runs[id] = entry
	a.mu.Unlock()

	handle := &runHandle{
		app:    a,
		ctx:    ctx,
		entry:  entry,
		inputs: inputs,
	}
	go func() {
		var failure error
		defer func() {
			handle.finish(failure, finalize)
		}()
		if body != nil {
			failure = body(handle)
		}
	}()
	return id, nil
}

func (h *runHandle) finish(failure error, finalize func(*runEntry, error)) {
	e := h.entry
	if e.cancel != nil {
		e.cancel()
	}
	h.app.mu.Lock()
	if h.app.active == e.view.RunID {
		h.app.active = ""
	}
	h.app.mu.Unlock()
	e.mu.Lock()
	if finalize != nil {
		finalize(e, failure)
	} else {
		if failure != nil {
			e.view.Error = failure.Error()
		}
		e.view.Finished = true
	}
	e.mu.Unlock()
	close(e.done)
}

type reconciliationSink interface {
	lastActionID() string
	emitRecord(computer.Record) error
	saveReconciliation(Reconciliation) error
}

type reconciliationErrorMode int

const (
	reconcileFailFast reconciliationErrorMode = iota
	reconcileJoinErrors
)

func (h *runHandle) reconcileUnknown(
	ctx context.Context,
	observer reconciliationObserver,
	session computer.Session,
	privacy computer.PrivacyPolicy,
	state workflow.State,
	sink reconciliationSink,
	mode reconciliationErrorMode,
) error {
	reconciliation, observation := observeUnknown(ctx, observer, session, privacy, state, sink.lastActionID())
	var errs error
	if observation != nil {
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "outcome_reconciliation",
			ActionID:    reconciliation.ActionID,
			Actor:       "coordinator",
			Epoch:       session.Epoch,
			Observation: observation,
		}
		if err := sink.emitRecord(rec); err != nil {
			if mode == reconcileFailFast {
				return err
			}
			errs = errors.Join(errs, err)
		}
	}
	if err := sink.saveReconciliation(reconciliation); err != nil {
		if mode == reconcileFailFast {
			return err
		}
		errs = errors.Join(errs, err)
	}
	h.entry.mu.Lock()
	h.entry.view.Reconciliation = &reconciliation
	h.entry.mu.Unlock()
	return errs
}

type replayReconciliationSink struct {
	recorder *Recorder
	emit     func(computer.Record) error
}

func (s replayReconciliationSink) lastActionID() string {
	return s.recorder.lastActionID()
}

func (s replayReconciliationSink) emitRecord(record computer.Record) error {
	return s.emit(record)
}

func (s replayReconciliationSink) saveReconciliation(report Reconciliation) error {
	return s.recorder.RecordReconciliation(report)
}

type discoveryReconciliationSink struct {
	writer *discoveryWriter
	emit   func(computer.Record) error
}

func (s discoveryReconciliationSink) lastActionID() string {
	return s.writer.lastActionID()
}

func (s discoveryReconciliationSink) emitRecord(record computer.Record) error {
	return s.emit(record)
}

func (s discoveryReconciliationSink) saveReconciliation(report Reconciliation) error {
	return s.writer.reconciliation(report)
}
