package app

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// Reconciliation reports a fresh observation after the input fence. It cannot
// decide whether an uncertain account change committed, authorize recovery, or
// overwrite the terminal workflow state.
type Reconciliation struct {
	Status        string                     `json:"status"`
	RunID         string                     `json:"run_id"`
	SessionID     string                     `json:"session_id"`
	Epoch         uint64                     `json:"epoch"`
	ActionID      string                     `json:"action_id"`
	ObservationID string                     `json:"observation_id,omitempty"`
	Reason        string                     `json:"reason"`
	ObservedFacts map[string]json.RawMessage `json:"observed_facts"`
	Acceptance    string                     `json:"acceptance"`
}

type reconciliationObserver interface {
	Observe(context.Context, computer.Session) (computer.Observation, error)
}

// observeWithMode requests an explicit observation mode when observer
// implements computer.ModeObserver, falling back to Observe for legacy
// observers or test doubles. A bracketed request never accepts a semantic
// observation.
func observeWithMode(ctx context.Context, observer reconciliationObserver, session computer.Session, mode computer.ObservationMode) (computer.Observation, error) {
	if mo, ok := observer.(computer.ModeObserver); ok {
		obs, err := mo.ObserveMode(ctx, session, mode)
		if err != nil {
			return obs, err
		}
		if mode == computer.ObservationModeBracketed && obs.Mode == computer.ObservationModeSemantic {
			return computer.Observation{}, errors.New("broker returned semantic observation for bracketed request")
		}
		return obs, nil
	}
	return observer.Observe(ctx, session)
}

func observeUnknown(ctx context.Context, observer reconciliationObserver, session computer.Session, privacy computer.PrivacyPolicy, state workflow.State, actionID string) (Reconciliation, *computer.Observation) {
	report := Reconciliation{Status: "unavailable", RunID: state.RunID, SessionID: state.SessionID, Epoch: state.Epoch, ActionID: actionID, Acceptance: "incomplete", ObservedFacts: map[string]json.RawMessage{}}
	if state.Phase != workflow.Unknown || actionID == "" || session.RunID != state.RunID || session.ID != state.SessionID || session.Epoch != state.Epoch {
		report.Reason = "reconciliation requires the exact fenced unknown run and session"
		return report, nil
	}
	// Run cancellation fences input first. A separate two-second cleanup budget
	// permits only observation of that same owned session, never another action.
	captureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	started := uint64(time.Now().UnixMilli())
	raw, err := observeWithMode(captureCtx, observer, session, computer.ObservationModeSemantic)
	if err == nil {
		err = captureCtx.Err()
	}
	if err != nil {
		report.Reason = privacy.Scrub(err.Error())
		return report, nil
	}
	if raw.ID == "" || raw.ID == state.Observation.ID {
		report.Reason = "reconciliation requires a new observation identity"
		return report, nil
	}
	if raw.Epoch != state.Epoch || raw.CapturedAtMillis < started || raw.TreeAtMillis < started {
		report.Reason = "reconciliation capture has a stale epoch or predates the request"
		return report, nil
	}
	safe, err := computer.Sanitize(raw, privacy)
	if err != nil {
		report.Reason = privacy.Scrub(err.Error())
		return report, nil
	}
	report.Status = "observed"
	report.ObservationID = safe.ID
	report.Reason = "fresh UI evidence retained; input delivery and durable account outcome remain unknown"
	report.ObservedFacts = factsFromObservation(safe)
	return report, &safe
}

type reconciliationRequest struct {
	observer reconciliationObserver
	session  computer.Session
	privacy  computer.PrivacyPolicy
	state    workflow.State
	actionID string
	onRecord func(computer.Record) error
	persist  func(Reconciliation) error
	entry    *runEntry
	failFast bool
}

func reconcileUnknownOutcome(ctx context.Context, req reconciliationRequest) error {
	reconciliation, observation := observeUnknown(ctx, req.observer, req.session, req.privacy, req.state, req.actionID)
	var err error
	if observation != nil {
		if recordErr := req.onRecord(computer.Record{
			Kind:        "observation",
			Stage:       "outcome_reconciliation",
			ActionID:    reconciliation.ActionID,
			Actor:       "coordinator",
			Epoch:       req.session.Epoch,
			Observation: observation,
		}); recordErr != nil {
			if req.failFast {
				return recordErr
			}
			err = errors.Join(err, recordErr)
		}
	}
	if reportErr := req.persist(reconciliation); reportErr != nil {
		if req.failFast {
			return reportErr
		}
		err = errors.Join(err, reportErr)
	}
	req.entry.mu.Lock()
	req.entry.view.Reconciliation = &reconciliation
	req.entry.mu.Unlock()
	return err
}

func (r *Recorder) RecordReconciliation(report Reconciliation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if report.RunID != r.bundle.RunID || report.SessionID != r.bundle.SessionID || report.Acceptance != "incomplete" {
		return errors.New("reconciliation identity or acceptance mismatch")
	}
	artifact, err := storeReconciliation(r.dir, report)
	if err != nil {
		return err
	}
	r.bundle.Artifacts = append(r.bundle.Artifacts, artifact)
	return nil
}
func storeReconciliation(dir string, report Reconciliation) (evidence.Artifact, error) {
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return evidence.Artifact{}, err
	}
	if len(raw) > 1<<20 {
		return evidence.Artifact{}, errors.New("reconciliation report exceeds one MiB")
	}
	const name = "reconciliation.json"
	if err = writeAtomic(filepath.Join(dir, name), raw); err != nil {
		return evidence.Artifact{}, err
	}
	return evidence.Artifact{ID: "outcome-reconciliation", Path: name, SHA256: digest(raw), SizeBytes: uint64(len(raw))}, nil
}
