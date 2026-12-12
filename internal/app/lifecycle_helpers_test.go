package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestStartAndDiscoverShareAdmissionErrors(t *testing.T) {
	t.Run("active desktop ownership", func(t *testing.T) {
		a, req := diagnosticApp(t, "Diagnostic bank")
		a.mu.Lock()
		a.active = "owner-run-42"
		a.mu.Unlock()
		t.Cleanup(func() {
			a.mu.Lock()
			a.active = ""
			a.mu.Unlock()
		})

		_, startErr := a.Start(req)
		_, discoverErr := a.Discover(DiscoveryRequest{
			Tenant:   "north",
			Task:     "read the balance",
			Provider: DiscoveryProviderFixture,
			PID:      1,
		})
		const want = "interactive desktop already owned by run owner-run-42"
		if startErr == nil || startErr.Error() != want {
			t.Fatalf("Start error = %v, want %q", startErr, want)
		}
		if discoverErr == nil || discoverErr.Error() != want {
			t.Fatalf("Discover error = %v, want %q", discoverErr, want)
		}
		if startErr.Error() != discoverErr.Error() {
			t.Fatalf("admission ownership errors diverged: Start=%q Discover=%q", startErr, discoverErr)
		}
	})

	t.Run("512-run session limit", func(t *testing.T) {
		a, req := diagnosticApp(t, "Diagnostic bank")
		closed := make(chan struct{})
		close(closed)
		a.mu.Lock()
		for i := 0; i < 512; i++ {
			a.runs[fmt.Sprintf("finished-%03d", i)] = &runEntry{
				done: closed,
				view: RunView{RunID: fmt.Sprintf("finished-%03d", i), Finished: true},
			}
		}
		a.mu.Unlock()

		_, startErr := a.Start(req)
		_, discoverErr := a.Discover(DiscoveryRequest{
			Tenant:   "north",
			Task:     "read the balance",
			Provider: DiscoveryProviderFixture,
			PID:      1,
		})
		const want = "512-run session limit reached; restart host after exporting evidence"
		if startErr == nil || startErr.Error() != want {
			t.Fatalf("Start error = %v, want %q", startErr, want)
		}
		if discoverErr == nil || discoverErr.Error() != want {
			t.Fatalf("Discover error = %v, want %q", discoverErr, want)
		}
		if startErr.Error() != discoverErr.Error() {
			t.Fatalf("admission limit errors diverged: Start=%q Discover=%q", startErr, discoverErr)
		}
	})
}

func TestAdmitRunContextTimeoutInputCloningAndGateLocking(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	gateRan := false
	previous := admitGate
	admitGate = func() {
		gateRan = true
		if !a.mu.TryLock() {
			t.Error("admitGate ran while a.mu was held")
			return
		}
		a.mu.Unlock()
	}
	t.Cleanup(func() { admitGate = previous })

	callerInputs := map[string]workflow.Value{
		"member_id": {Type: "string", Text: "M-1001"},
	}
	ctx, entry, cloned, err := a.admitRun(runAdmission{
		phase:             "admitted",
		programGeneration: 1,
		inputs:            callerInputs,
	})
	if err != nil {
		t.Fatalf("admitRun without timeout: %v", err)
	}
	if !gateRan {
		t.Fatal("admitGate was not invoked")
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		t.Fatal("replay admission unexpectedly set a context deadline")
	}
	callerInputs["member_id"] = workflow.Value{Type: "string", Text: "MUTATED"}
	if cloned["member_id"].Text != "M-1001" {
		t.Fatalf("cloned inputs mutated by caller: %+v", cloned)
	}
	a.finishRun(entry, nil)

	ctxWithTimeout, entry2, _, err := a.admitRun(runAdmission{
		phase:   "discovering",
		timeout: 15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("admitRun with timeout: %v", err)
	}
	deadline, hasDeadline := ctxWithTimeout.Deadline()
	if !hasDeadline {
		t.Fatal("discovery admission did not set a context deadline")
	}
	remaining := time.Until(deadline)
	if remaining <= 14*time.Minute || remaining > 15*time.Minute+time.Second {
		t.Fatalf("unexpected discovery deadline remaining: %s", remaining)
	}
	a.finishRun(entry2, nil)
}

func TestFinishRunTeardownOrderingAndNonNestedLocks(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	ctx, entry, _, err := a.admitRun(runAdmission{phase: "admitted"})
	if err != nil {
		t.Fatal(err)
	}

	observedFinished := make(chan bool, 1)
	go func() {
		<-entry.done
		entry.mu.Lock()
		observedFinished <- entry.view.Finished
		entry.mu.Unlock()
	}()

	var events []string
	a.finishRun(entry, func(e *runEntry) {
		if ctx.Err() != context.Canceled {
			t.Errorf("expected context cancelled before finalizer, got %v", ctx.Err())
		} else {
			events = append(events, "cancelled")
		}
		if !a.mu.TryLock() {
			t.Error("a.mu must not be held while e.mu is held during teardown")
		} else {
			if a.active != "" {
				t.Errorf("a.active = %q, want empty before finalizer", a.active)
			} else {
				events = append(events, "active_cleared")
			}
			a.mu.Unlock()
		}
		if e.mu.TryLock() {
			e.mu.Unlock()
			t.Error("e.mu must be held during finalizer")
		} else {
			events = append(events, "entry_locked")
		}
		select {
		case <-e.done:
			t.Error("e.done closed before finalizer completed")
		default:
			events = append(events, "done_open")
		}
		e.view.Error = "boom"
	})

	if !<-observedFinished {
		t.Fatal("waiter on e.done observed Finished == false")
	}
	if len(events) != 4 {
		t.Fatalf("unexpected teardown ordering events: %v", events)
	}
	if entry.view.Error != "boom" {
		t.Fatalf("finalizer mutation lost: %+v", entry.view)
	}

	// Verify finishRun does not clear a.active when owned by another run.
	other := &runEntry{
		cancel: func() {},
		done:   make(chan struct{}),
		view:   RunView{RunID: "other-run"},
	}
	a.mu.Lock()
	a.active = "different-owner"
	a.mu.Unlock()
	t.Cleanup(func() {
		a.mu.Lock()
		a.active = ""
		a.mu.Unlock()
	})
	a.finishRun(other, nil)
	a.mu.Lock()
	active := a.active
	a.mu.Unlock()
	if active != "different-owner" {
		t.Fatalf("finishRun cleared unrelated active owner: got %q", active)
	}
}

func TestReconcileUnknownOutcomeErrorModes(t *testing.T) {
	freshObserver := func(o computer.Observation) reconciliationObserver {
		return observerFunc(func(context.Context, computer.Session) (computer.Observation, error) {
			o.CapturedAtMillis = uint64(time.Now().UnixMilli())
			o.TreeAtMillis = o.CapturedAtMillis
			return o, nil
		})
	}

	t.Run("success records observation persists report and updates view", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		entry := &runEntry{}
		var gotRecord computer.Record
		recorded := false
		persisted := false
		err := reconcileUnknownOutcome(context.Background(), reconciliationRequest{
			observer: freshObserver(o),
			session:  s,
			privacy:  p,
			state:    state,
			actionID: "act-1",
			onRecord: func(r computer.Record) error {
				recorded = true
				gotRecord = r
				return nil
			},
			persist: func(rep Reconciliation) error {
				persisted = true
				return nil
			},
			entry:    entry,
			failFast: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !recorded || !persisted {
			t.Fatalf("recorded=%v persisted=%v, want both true", recorded, persisted)
		}
		if gotRecord.Kind != "observation" || gotRecord.Stage != "outcome_reconciliation" || gotRecord.Actor != "coordinator" || gotRecord.ActionID != "act-1" || gotRecord.Epoch != s.Epoch {
			t.Fatalf("unexpected reconciliation record: %+v", gotRecord)
		}
		if entry.view.Reconciliation == nil || entry.view.Reconciliation.Status != "observed" {
			t.Fatalf("view reconciliation not updated: %+v", entry.view.Reconciliation)
		}
	})

	t.Run("failFast stops on record error without persisting or updating view", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		entry := &runEntry{}
		recordErr := errors.New("record failed")
		persisted := false
		err := reconcileUnknownOutcome(context.Background(), reconciliationRequest{
			observer: freshObserver(o),
			session:  s,
			privacy:  p,
			state:    state,
			actionID: "act-1",
			onRecord: func(computer.Record) error { return recordErr },
			persist: func(Reconciliation) error {
				persisted = true
				return nil
			},
			entry:    entry,
			failFast: true,
		})
		if !errors.Is(err, recordErr) {
			t.Fatalf("err = %v, want %v", err, recordErr)
		}
		if persisted {
			t.Fatal("failFast persisted reconciliation after onRecord failure")
		}
		if entry.view.Reconciliation != nil {
			t.Fatalf("failFast updated view reconciliation after onRecord failure: %+v", entry.view.Reconciliation)
		}
	})

	t.Run("failFast stops on persist error without updating view", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		entry := &runEntry{}
		persistErr := errors.New("persist failed")
		err := reconcileUnknownOutcome(context.Background(), reconciliationRequest{
			observer: freshObserver(o),
			session:  s,
			privacy:  p,
			state:    state,
			actionID: "act-1",
			onRecord: func(computer.Record) error { return nil },
			persist:  func(Reconciliation) error { return persistErr },
			entry:    entry,
			failFast: true,
		})
		if !errors.Is(err, persistErr) {
			t.Fatalf("err = %v, want %v", err, persistErr)
		}
		if entry.view.Reconciliation != nil {
			t.Fatalf("failFast updated view reconciliation after persist failure: %+v", entry.view.Reconciliation)
		}
	})

	t.Run("non-failFast joins record and persist errors and still updates view", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		entry := &runEntry{}
		recordErr := errors.New("record failed")
		persistErr := errors.New("persist failed")
		persisted := false
		err := reconcileUnknownOutcome(context.Background(), reconciliationRequest{
			observer: freshObserver(o),
			session:  s,
			privacy:  p,
			state:    state,
			actionID: "act-1",
			onRecord: func(computer.Record) error { return recordErr },
			persist: func(Reconciliation) error {
				persisted = true
				return persistErr
			},
			entry:    entry,
			failFast: false,
		})
		if !errors.Is(err, recordErr) || !errors.Is(err, persistErr) {
			t.Fatalf("err = %v, want joined %v and %v", err, recordErr, persistErr)
		}
		if !persisted {
			t.Fatal("non-failFast skipped persist after onRecord failure")
		}
		if entry.view.Reconciliation == nil || entry.view.Reconciliation.Status != "observed" {
			t.Fatalf("non-failFast failed to update view reconciliation: %+v", entry.view.Reconciliation)
		}
	})

	t.Run("unavailable observation skips onRecord and still persists and updates view", func(t *testing.T) {
		s, p, state, _ := reconciliationFixture(t)
		entry := &runEntry{}
		recorded := false
		persisted := false
		err := reconcileUnknownOutcome(context.Background(), reconciliationRequest{
			observer: observerFunc(func(context.Context, computer.Session) (computer.Observation, error) {
				return computer.Observation{}, errors.New("capture failed")
			}),
			session:  s,
			privacy:  p,
			state:    state,
			actionID: "act-1",
			onRecord: func(computer.Record) error {
				recorded = true
				return nil
			},
			persist: func(rep Reconciliation) error {
				persisted = true
				if rep.Status != "unavailable" {
					t.Errorf("persisted status = %q, want unavailable", rep.Status)
				}
				return nil
			},
			entry:    entry,
			failFast: false,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if recorded {
			t.Fatal("onRecord was called when observation was nil")
		}
		if !persisted {
			t.Fatal("persist was not called for unavailable reconciliation")
		}
		if entry.view.Reconciliation == nil || entry.view.Reconciliation.Status != "unavailable" {
			t.Fatalf("view reconciliation = %+v, want unavailable", entry.view.Reconciliation)
		}
	})
}
