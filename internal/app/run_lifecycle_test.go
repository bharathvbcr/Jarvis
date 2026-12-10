package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestLaunchRunTeardownOrderRelativeToInnerDefers(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	origInputs := map[string]workflow.Value{
		"member_id": {Type: "string", Text: "M-1001"},
	}
	gate := make(chan struct{})
	var order []string
	var bodyErr = errors.New("workflow body failed")
	var deferErr = errors.New("inner defer failed")
	var gotInputs map[string]workflow.Value
	var runCtx context.Context
	var ctxErrInFinalize error
	var doneClosedInFinalize bool

	id, err := a.launchRun(
		runSpec{
			phase:             "admitted",
			programGeneration: 1,
			inputs:            origInputs,
		},
		func(e *runEntry, failure error) {
			order = append(order, "finalize")
			if runCtx != nil {
				ctxErrInFinalize = runCtx.Err()
			}
			select {
			case <-e.done:
				doneClosedInFinalize = true
			default:
			}
			if failure != nil {
				e.view.Error = failure.Error()
			}
			e.view.Finished = true
		},
		func(h *runHandle) (failure error) {
			<-gate
			runCtx = h.ctx
			gotInputs = h.inputs
			defer func() {
				if h.ctx.Err() != nil {
					t.Errorf("context already canceled during outer inner-defer: %v", h.ctx.Err())
				}
				select {
				case <-h.entry.done:
					t.Error("e.done closed before outer inner-defer")
				default:
				}
				order = append(order, "inner_defer_1")
				failure = errors.Join(failure, deferErr)
			}()
			defer func() {
				if h.ctx.Err() != nil {
					t.Errorf("context already canceled during innermost defer: %v", h.ctx.Err())
				}
				order = append(order, "inner_defer_2")
			}()
			return bodyErr
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Mutate caller's map after admission to verify launchRun cloned it.
	origInputs["member_id"] = workflow.Value{Type: "string", Text: "MUTATED"}
	close(gate)

	view, err := a.Wait(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Finished {
		t.Fatal("expected view.Finished == true")
	}
	if gotInputs["member_id"].Text != "M-1001" {
		t.Fatalf("launchRun did not isolate cloned inputs: %+v", gotInputs)
	}
	wantOrder := []string{"inner_defer_2", "inner_defer_1", "finalize"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("teardown order = %v, want %v", order, wantOrder)
	}
	if !errors.Is(ctxErrInFinalize, context.Canceled) {
		t.Fatalf("context error in finalize = %v, want context.Canceled", ctxErrInFinalize)
	}
	if doneClosedInFinalize {
		t.Fatal("e.done was closed before finalize ran")
	}
	if !strings.Contains(view.Error, bodyErr.Error()) || !strings.Contains(view.Error, deferErr.Error()) {
		t.Fatalf("view.Error = %q, want both %q and %q", view.Error, bodyErr, deferErr)
	}
	a.mu.Lock()
	active := a.active
	a.mu.Unlock()
	if active != "" {
		t.Fatalf("a.active = %q after finish, want empty", active)
	}
}

func TestUnifiedAdmissionErrorsAcrossStartAndDiscover(t *testing.T) {
	discoverReq := DiscoveryRequest{
		Tenant:   "north",
		Task:     "read the balance",
		Provider: DiscoveryProviderFixture,
		PID:      1,
	}

	t.Run("already_owned", func(t *testing.T) {
		a, startReq := diagnosticApp(t, "Diagnostic bank")
		a.mu.Lock()
		a.active = "owner-run-123"
		a.mu.Unlock()
		want := "interactive desktop already owned by run owner-run-123"

		if _, err := a.Start(startReq); err == nil || err.Error() != want {
			t.Fatalf("Start error = %v, want %q", err, want)
		}
		if _, err := a.Discover(discoverReq); err == nil || err.Error() != want {
			t.Fatalf("Discover error = %v, want %q", err, want)
		}
	})

	t.Run("run_limit_512", func(t *testing.T) {
		a, startReq := diagnosticApp(t, "Diagnostic bank")
		closed := make(chan struct{})
		close(closed)
		a.mu.Lock()
		for i := 0; i < 512; i++ {
			a.runs[fmt.Sprintf("run-%03d", i)] = &runEntry{done: closed, view: RunView{Finished: true}}
		}
		a.mu.Unlock()
		want := "512-run session limit reached; restart host after exporting evidence"

		if _, err := a.Start(startReq); err == nil || err.Error() != want {
			t.Fatalf("Start error = %v, want %q", err, want)
		}
		if _, err := a.Discover(discoverReq); err == nil || err.Error() != want {
			t.Fatalf("Discover error = %v, want %q", err, want)
		}
	})
}

func freshObserver(o computer.Observation) observerFunc {
	return observerFunc(func(_ context.Context, _ computer.Session) (computer.Observation, error) {
		now := uint64(time.Now().UnixMilli())
		o.CapturedAtMillis = now
		o.TreeAtMillis = now
		return o, nil
	})
}

func TestReconcileUnknownReplaySink(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })

		s, p, state, o := reconciliationFixture(t)
		r := testRecorder(t)
		t.Cleanup(func() { _ = r.file.Close() })
		if err := r.Record(computer.Record{Kind: "action_started", ActionID: "change"}); err != nil {
			t.Fatal(err)
		}
		e := &runEntry{view: RunView{RunID: state.RunID, Records: []computer.Record{}}}
		h := &runHandle{app: a, ctx: context.Background(), entry: e}
		sink := replayReconciliationSink{recorder: r, emit: a.replaySink(r, e)}

		if err := h.reconcileUnknown(context.Background(), freshObserver(o), s, p, state, sink, reconcileFailFast); err != nil {
			t.Fatalf("reconcileUnknown failed: %v", err)
		}
		if e.view.Reconciliation == nil || e.view.Reconciliation.Status != "observed" || e.view.Reconciliation.ActionID != "change" {
			t.Fatalf("unexpected view reconciliation: %+v", e.view.Reconciliation)
		}
		if len(e.view.Records) != 1 || e.view.Records[0].Stage != "outcome_reconciliation" {
			t.Fatalf("expected outcome_reconciliation record, got %+v", e.view.Records)
		}
		if _, err := os.Stat(filepath.Join(r.dir, "reconciliation.json")); err != nil {
			t.Fatalf("reconciliation.json not persisted: %v", err)
		}
	})

	t.Run("fail_fast_on_emit_error", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		r := testRecorder(t)
		t.Cleanup(func() { _ = r.file.Close() })
		if err := r.Record(computer.Record{Kind: "action_started", ActionID: "change"}); err != nil {
			t.Fatal(err)
		}
		e := &runEntry{view: RunView{RunID: state.RunID, Records: []computer.Record{}}}
		h := &runHandle{ctx: context.Background(), entry: e}
		emitErr := errors.New("emit failed")
		sink := replayReconciliationSink{
			recorder: r,
			emit:     func(computer.Record) error { return emitErr },
		}

		err := h.reconcileUnknown(context.Background(), freshObserver(o), s, p, state, sink, reconcileFailFast)
		if !errors.Is(err, emitErr) {
			t.Fatalf("err = %v, want %v", err, emitErr)
		}
		if e.view.Reconciliation != nil {
			t.Fatalf("fail-fast should not store view reconciliation on emit error: %+v", e.view.Reconciliation)
		}
		if _, statErr := os.Stat(filepath.Join(r.dir, "reconciliation.json")); !os.IsNotExist(statErr) {
			t.Fatalf("fail-fast should not persist reconciliation.json on emit error: %v", statErr)
		}
	})

	t.Run("fail_fast_on_save_error", func(t *testing.T) {
		s, p, state, o := reconciliationFixture(t)
		r := testRecorder(t)
		t.Cleanup(func() { _ = r.file.Close() })
		if err := r.Record(computer.Record{Kind: "action_started", ActionID: "change"}); err != nil {
			t.Fatal(err)
		}
		// Force RecordReconciliation identity mismatch.
		r.bundle.SessionID = "other-session"
		e := &runEntry{view: RunView{RunID: state.RunID, Records: []computer.Record{}}}
		h := &runHandle{ctx: context.Background(), entry: e}
		sink := replayReconciliationSink{
			recorder: r,
			emit:     func(computer.Record) error { return nil },
		}

		err := h.reconcileUnknown(context.Background(), freshObserver(o), s, p, state, sink, reconcileFailFast)
		if err == nil {
			t.Fatal("expected error from RecordReconciliation mismatch")
		}
		if e.view.Reconciliation != nil {
			t.Fatalf("fail-fast should not store view reconciliation on save error: %+v", e.view.Reconciliation)
		}
	})
}

func TestReconcileUnknownDiscoverySink(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })

		dir := t.TempDir()
		journal, err := openDesktopJournal(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = journal.file.Close() })

		w := &discoveryWriter{journal: journal}
		s, p, state, o := reconciliationFixture(t)
		e := &runEntry{view: RunView{RunID: state.RunID, EvidenceDir: dir, Records: []computer.Record{}}}
		if err := w.record(e, computer.Record{Kind: "action_started", ActionID: "change"}); err != nil {
			t.Fatal(err)
		}
		h := &runHandle{app: a, ctx: context.Background(), entry: e}
		sink := discoveryReconciliationSink{writer: w, emit: a.discoverySink(w, e)}

		if err := h.reconcileUnknown(context.Background(), freshObserver(o), s, p, state, sink, reconcileJoinErrors); err != nil {
			t.Fatalf("reconcileUnknown failed: %v", err)
		}
		if e.view.Reconciliation == nil || e.view.Reconciliation.Status != "observed" || e.view.Reconciliation.ActionID != "change" {
			t.Fatalf("unexpected view reconciliation: %+v", e.view.Reconciliation)
		}
		if len(e.view.Records) != 2 || e.view.Records[1].Stage != "outcome_reconciliation" {
			t.Fatalf("expected outcome_reconciliation record, got %+v", e.view.Records)
		}
		if _, err := os.Stat(filepath.Join(dir, "reconciliation.json")); err != nil {
			t.Fatalf("reconciliation.json not persisted: %v", err)
		}
	})

	t.Run("join_errors_continues_to_persist_and_store_view", func(t *testing.T) {
		dir := t.TempDir()
		journal, err := openDesktopJournal(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = journal.file.Close() })

		w := &discoveryWriter{journal: journal}
		s, p, state, o := reconciliationFixture(t)
		e := &runEntry{view: RunView{RunID: state.RunID, EvidenceDir: dir, Records: []computer.Record{}}}
		if err := w.record(e, computer.Record{Kind: "action_started", ActionID: "change"}); err != nil {
			t.Fatal(err)
		}
		h := &runHandle{ctx: context.Background(), entry: e}
		emitErr := errors.New("discovery emit failed")
		sink := discoveryReconciliationSink{
			writer: w,
			emit:   func(computer.Record) error { return emitErr },
		}

		err = h.reconcileUnknown(context.Background(), freshObserver(o), s, p, state, sink, reconcileJoinErrors)
		if !errors.Is(err, emitErr) {
			t.Fatalf("err = %v, want joined %v", err, emitErr)
		}
		if e.view.Reconciliation == nil || e.view.Reconciliation.Status != "observed" {
			t.Fatalf("join-errors mode should still store view reconciliation: %+v", e.view.Reconciliation)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "reconciliation.json")); statErr != nil {
			t.Fatalf("join-errors mode should still persist reconciliation.json: %v", statErr)
		}
	})
}
