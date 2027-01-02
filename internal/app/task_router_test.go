package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func setupRouterWorkspace(t *testing.T) (string, *App) {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		"policies/jarvis-bank.json",
		"profiles/north.json",
		"profiles/south.json",
		"overlays/south-balance.json",
		"overlays/south-subaccount.json",
		"examples/balance.json",
		"examples/create-subaccount.json",
		"scenarios/balance-m1001.contract.json",
		"scenarios/subaccount.contract.json",
	} {
		src := filepath.Join("..", "..", rel)
		raw, err := os.ReadFile(src)
		if err != nil {
			// Overlays might be optional; skip if absent.
			if strings.HasPrefix(rel, "overlays/") && errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read %s: %v", src, err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return root, a
}

func registerExampleCapability(t *testing.T, a *App, root, rel string, approve bool, st *catalog.Stability) catalog.Entry {
	t.Helper()
	p, err := a.Compile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("compile %s: %v", rel, err)
	}
	e, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatalf("put %s: %v", rel, err)
	}
	if approve {
		if _, err := a.PromoteCatalogInteractive(e.ID, e.Revision); err != nil {
			t.Fatalf("approve %s: %v", rel, err)
		}
		if st != nil {
			if err := a.Catalog().SetStability(e.ID, e.Revision, e.SHA256, *st); err != nil {
				t.Fatalf("set stability %s: %v", rel, err)
			}
		}
	}
	got, err := a.Catalog().Get(e.ID, e.Revision)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestTaskRouterExactAndParaphrasedReadOnlyZeroLLMCalls(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, "get member balance"),
		TaskDescriptions: []string{"get member balance", prog.Capability().Description},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       prog.Capability().Parameters,
		ReadOnly:         true,
		Stability:        st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	replayCalls := 0
	discoveryCalls := 0
	a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
		replayCalls++
		return RunView{
			RunID:    "replay-run-1",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}
	a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
		discoveryCalls++
		return RunView{RunID: "disc-unexpected"}, errors.New("discovery should not be called on cache hit")
	}

	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	// Stage 1: Exact match.
	resExact, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       "get member balance",
		Inputs:     inputs,
		Unattended: true,
	})
	if err != nil {
		t.Fatalf("exact RunTask failed: %v", err)
	}
	if resExact.Route != RouteReplayExact || resExact.LLMCalls != 0 || resExact.CapabilityID != "bank.balance" {
		t.Fatalf("unexpected exact result: %+v", resExact)
	}

	// Stage 2: Paraphrased repeat request routes via semantic cache with zero LLM calls.
	resSem, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       "check checking account balance",
		Inputs:     inputs,
		Unattended: true,
	})
	if err != nil {
		t.Fatalf("paraphrased RunTask failed: %v", err)
	}
	if resSem.Route != RouteReplaySemantic || resSem.LLMCalls != 0 || resSem.CapabilityID != "bank.balance" {
		t.Fatalf("unexpected semantic result: %+v", resSem)
	}
	if resSem.Similarity < DefaultSemanticThreshold {
		t.Fatalf("expected similarity >= %v, got %v", DefaultSemanticThreshold, resSem.Similarity)
	}
	if replayCalls != 2 || discoveryCalls != 0 {
		t.Fatalf("expected 2 replays and 0 discoveries, got replay=%d discovery=%d", replayCalls, discoveryCalls)
	}
}

func TestTaskRouterRanksByStability(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	raw, err := os.ReadFile(filepath.Join(root, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c1, c2 workflow.Capability
	if err := json.Unmarshal(raw, &c1); err != nil {
		t.Fatal(err)
	}
	c2 = c1
	c2.Revision = "2"
	c2.Description = c1.Description + " (v2)"

	b1, _ := json.Marshal(c1)
	b2, _ := json.Marshal(c2)
	p1, err := workflow.Compile(b1)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := workflow.Compile(b2)
	if err != nil {
		t.Fatal(err)
	}
	e1, err := a.Catalog().Put(p1)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := a.Catalog().Put(p2)
	if err != nil {
		t.Fatal(err)
	}

	lowSt := &catalog.Stability{SuccessRate: 0.50, FirstAttemptRate: 0.40, Runs: 4, Source: "live_replay"}
	highSt := &catalog.Stability{SuccessRate: 1.00, FirstAttemptRate: 1.00, Runs: 20, Source: "qualify"}
	for _, item := range []struct {
		e  catalog.Entry
		st *catalog.Stability
	}{
		{e1, lowSt},
		{e2, highSt},
	} {
		if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
			Tenant:           "north",
			Application:      BankApplication,
			IntentHash:       IntentHash("north", BankApplication, "get member balance"),
			TaskDescriptions: []string{"get member balance"},
			CapabilityID:     item.e.ID,
			Revision:         item.e.Revision,
			CapabilitySHA256: item.e.SHA256,
			CapabilityPath:   item.e.Path,
			Parameters:       c1.Parameters,
			ReadOnly:         true,
			Stability:        item.st,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}

	match, err := a.MatchTask(TaskRunRequest{
		Tenant: "north",
		Task:   "get member balance",
		Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if match == nil || match.Revision != "2" {
		t.Fatalf("expected highest-stability rev 2, got %+v", match)
	}
}

func TestTaskRouterDriftFallbackUpdatesStabilityAndDistillsRevision(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 4, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	qualifyScheduled := make(chan catalog.Entry, 1)
	a.onQualificationNeeded = func(e catalog.Entry) {
		select {
		case qualifyScheduled <- e:
		default:
		}
	}

	a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
		return driftedView("replay-drift-1", prog.Capability()), errors.New("context canceled")
	}
	a.routerDiscoveryHook = func(_ context.Context, req DiscoveryRequest) (RunView, error) {
		updated := prog.Capability()
		updated.Description = "Look up a member balance (updated after control rename)"
		return RunView{
			RunID:      "disc-fallback-1",
			Finished:   true,
			State:      workflow.State{Phase: workflow.Completed},
			Capability: updated,
			DiscoveryProgress: &DiscoveryProgress{
				ModelSteps: 3,
			},
		}, nil
	}

	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant: "north",
		Task:   "check checking account balance",
		Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
	})
	if err != nil {
		t.Fatalf("fallback RunTask failed: %v", err)
	}
	if res.Route != RouteDiscoveryFallback || res.FallbackFrom != "replay-drift-1" || res.LLMCalls != 3 {
		t.Fatalf("unexpected fallback result: %+v", res)
	}
	if res.Stability == nil || res.Stability.Runs != 5 || res.Stability.SuccessRate >= 1.0 {
		t.Fatalf("expected degraded stability after drift failure, got %+v", res.Stability)
	}

	if err := a.WaitDistillations(); err != nil {
		t.Fatal(err)
	}

	// Verify a new immutable revision "2" was published alongside revision "1".
	rows, err := a.Catalog().List()
	if err != nil {
		t.Fatal(err)
	}
	revs := map[string]bool{}
	for _, r := range rows {
		if r.ID == "bank.balance" {
			revs[r.Revision] = true
		}
	}
	if !revs["1"] || !revs["2"] {
		t.Fatalf("expected both rev 1 and distilled rev 2 in catalog, got %v", revs)
	}
	select {
	case qe := <-qualifyScheduled:
		if qe.Revision != "2" {
			t.Fatalf("expected qualification scheduled for rev 2, got %+v", qe)
		}
	default:
		t.Fatal("expected qualification check to be scheduled for new distilled revision")
	}
	// The next run uses the new revision instead of drifting again.
	match, err := a.MatchTask(TaskRunRequest{Tenant: "north", Task: "check checking account balance", Inputs: balanceInputs()}, nil)
	if err != nil || match == nil || match.Revision != "2" {
		t.Fatalf("after drift matched %+v, err %v; want revision 2", match, err)
	}
}

func balanceInputs() map[string]workflow.Value {
	return map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
}

// driftedView is what a replay looks like after the engine paused it on a
// control it could not find and the router cancelled it.
func driftedView(id string, c workflow.Capability) RunView {
	view := RunView{RunID: id, Finished: true, Capability: c, State: workflow.State{Phase: workflow.Cancelled}, Error: "context canceled"}
	for range c.Limits.ObservationAttempts {
		view.Records = append(view.Records, computer.Record{Kind: "event", Event: &workflow.Event{Kind: "observed", ActionID: "a1", Observation: workflow.Observation{ID: "o", Complete: true}}})
	}
	view.Records = append(view.Records, computer.Record{Kind: "event", Event: &workflow.Event{Kind: "pause"}})
	return view
}

// TestTaskRouterDiscoversOnlyAfterReadOnlyDrift: any other failed replay is
// returned, because discovery would repeat work whose outcome is not known.
func TestTaskRouterDiscoversOnlyAfterReadOnlyDrift(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1, FirstAttemptRate: 1, Runs: 4, Source: "qualify"}
	balance := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	create := registerExampleCapability(t, a, root, "examples/create-subaccount.json", true, nil)
	discovered := 0
	a.routerDiscoveryHook = func(context.Context, DiscoveryRequest) (RunView, error) {
		discovered++
		return RunView{}, nil
	}
	drifted := func(id string) RunView {
		entry := map[string]catalog.Entry{"bank.balance": balance, "bank.create-subaccount": create}[id]
		p, err := a.Compile(entry.Path)
		if err != nil {
			t.Fatal(err)
		}
		return driftedView("r", p.Capability())
	}
	oneMiss := drifted("bank.balance")
	oneMiss.Records = oneMiss.Records[:1]
	afterInput := drifted("bank.balance")
	afterInput.Records = append(afterInput.Records, computer.Record{Kind: "event", Event: &workflow.Event{Kind: "receipt", Delivery: "unknown"}})
	subaccount := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}, "subaccount_name": {Type: "string", Text: "Trip"}}
	for _, tc := range []struct {
		name     string
		id       string
		view     RunView
		err      error
		req      TaskRunRequest
		discover bool
	}{
		{name: "drift", id: "bank.balance", view: drifted("bank.balance"), discover: true},
		{name: "unattended drift", id: "bank.balance", view: drifted("bank.balance"), req: TaskRunRequest{Unattended: true}},
		{name: "drift under a seeded fault", id: "bank.balance", view: drifted("bank.balance"), req: TaskRunRequest{Fault: "missing-control"}},
		{name: "drift of a change", id: "bank.create-subaccount", view: drifted("bank.create-subaccount"), req: TaskRunRequest{Inputs: subaccount}},
		{name: "cancelled early", id: "bank.balance", view: oneMiss},
		{name: "input after the misses", id: "bank.balance", view: afterInput},
		{name: "unknown outcome", id: "bank.balance", view: RunView{RunID: "r", State: workflow.State{Phase: workflow.Unknown}}},
		{name: "not started", id: "bank.balance", err: errors.New("another run is active")},
		{name: "verification failed", id: "bank.balance", view: RunView{RunID: "r", State: workflow.State{Phase: workflow.Completed}, Report: &evidence.Report{Verdict: "failed"}}},
		{name: "never verified", id: "bank.balance", view: RunView{RunID: "r", State: workflow.State{Phase: workflow.Completed}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discovered = 0
			a.routerReplayHook = func(context.Context, StartRequest) (RunView, error) { return tc.view, tc.err }
			req := tc.req
			req.Tenant, req.Task, req.CapabilityID = "north", "do the task", tc.id
			if req.Inputs == nil {
				req.Inputs = balanceInputs()
			}
			res, err := a.RunTask(context.Background(), req)
			if (discovered == 1) != tc.discover {
				t.Fatalf("discovered %d times, want discovery %v (res %+v err %v)", discovered, tc.discover, res, err)
			}
			if !tc.discover && err == nil {
				t.Fatal("a failed replay was reported as a success")
			}
		})
	}
}

func TestTaskRouterRefusals(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/create-subaccount.json", false, nil)
	registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	ran := 0
	a.routerReplayHook = func(context.Context, StartRequest) (RunView, error) { ran++; return RunView{}, nil }
	a.routerDiscoveryHook = func(context.Context, DiscoveryRequest) (RunView, error) { ran++; return RunView{}, nil }
	p, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	subaccount := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}, "subaccount_name": {Type: "string", Text: "Trip"}}
	other := balanceInputs()
	other["member_id"] = workflow.Value{Type: "string", Text: "M-4242"}
	for name, tc := range map[string]struct {
		req  TaskRunRequest
		want string
	}{
		// The exact words are not the confirmation; the capability ID is.
		"attended change by exact phrase": {TaskRunRequest{Task: p.Capability().Description, Inputs: subaccount}, "exact capability_id"},
		"unattended miss":                 {TaskRunRequest{Task: "water the plants", Inputs: balanceInputs(), Unattended: true}, "not discovered"},
		"unknown capability":              {TaskRunRequest{Task: "x y", CapabilityID: "bank.nope", Inputs: balanceInputs()}, "no registered revision"},
		"no contract for this member":     {TaskRunRequest{Task: "x y", CapabilityID: "bank.balance", Inputs: other}, "no acceptance contract"},
		"threshold above one":             {TaskRunRequest{Task: "x y", SemanticThreshold: 1.5}, "semantic_threshold"},
		"threshold not a number":          {TaskRunRequest{Task: "x y", SemanticThreshold: math.NaN()}, "semantic_threshold"},
		"unknown provider":                {TaskRunRequest{Task: "x y", Provider: "nope"}, "provider"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.req.Tenant = "north"
			if _, err := a.RunTask(context.Background(), tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if ran != 0 {
		t.Fatalf("%d runs started", ran)
	}
}

// A capability file that no longer matches its catalog entry must not run on
// the strength of a task-memory record.
func TestTaskRouterIgnoresUnregisteredAndRevokedMemory(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, nil)
	index := func(sha, revision string) {
		t.Helper()
		if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{Tenant: "north", Application: BankApplication, TaskDescriptions: []string{"get member balance"}, CapabilityID: entry.ID, Revision: revision, CapabilitySHA256: sha, CapabilityPath: entry.Path}, nil); err != nil {
			t.Fatal(err)
		}
	}
	match := func() *TaskMatch {
		t.Helper()
		m, err := a.MatchTask(TaskRunRequest{Tenant: "north", Task: "get member balance", Inputs: balanceInputs()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	index(entry.SHA256, "7")
	index("0000", entry.Revision)
	if m := match(); m != nil {
		t.Fatalf("matched an entry the catalog does not have: %+v", m)
	}
	index(entry.SHA256, entry.Revision)
	if match() == nil {
		t.Fatal("registered capability not matched")
	}
	if err := a.Catalog().Revoke(entry.ID, entry.Revision, entry.SHA256); err != nil {
		t.Fatal(err)
	}
	if m := match(); m != nil {
		t.Fatalf("matched a revoked capability: %+v", m)
	}
}

func TestTaskMemoryScrubsUndeclaredInputsAndTraceLiterals(t *testing.T) {
	_, a := setupRouterWorkspace(t)
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	const secret = "078-05-1120"
	inputs := map[string]workflow.Value{"ssn": {Type: "string", Text: secret}}
	if got := extractNonSensitiveStrings(binding.Profile, inputs); got != nil {
		t.Fatalf("undeclared input kept: %v", got)
	}
	labels := []string{"text:" + secret}
	if err := a.taskMemory.AppendTrajectory(TrajectoryRecord{
		RunID: "r", Tenant: "north", Task: "look up " + secret,
		Steps:             []workflow.Step{{ID: "s", Kind: "wait", Predicate: workflow.Predicate{Op: "contains", Expected: workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: "for " + secret}}}}},
		Targets:           map[string]workflow.Selector{"t": {Role: "text", Name: secret}},
		WindowFingerprint: UIFingerprint{ControlLabels: labels},
	}, a.buildTaskScrubber(binding.Profile, inputs)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(a.TaskMemoryPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "for [redacted]") {
		t.Fatalf("trace not scrubbed:\n%s", raw)
	}
	if labels[0] != "text:"+secret {
		t.Fatal("the caller's slice was changed")
	}
	t.Run("owner only", func(t *testing.T) { requireOwnerOnly(t, a.TaskMemoryPath()) })
	if err := os.WriteFile(a.TaskMemoryPath(), []byte(`{"schema_version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{}, nil); err == nil {
		t.Fatal("a newer store was overwritten")
	}
}

// The host answers module operations one at a time, so jarvis.task.run must not
// wait for the run, and its caller may not bring its own approval.
func TestTaskRunOperationIsBackgroundAndTakesNoApproval(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	for _, field := range []string{"approval_token", "approvers", "ApprovalTokenPath", "ApproversPath"} {
		if err := workflow.DecodeStrict([]byte(`{"tenant":"north","task":"x","`+field+`":"/tmp/x"}`), &TaskRunRequest{}); err == nil {
			t.Fatalf("jarvis.task.run accepts %s", field)
		}
	}
	started := make(chan struct{})
	a.routerReplayHook = func(ctx context.Context, _ StartRequest) (RunView, error) {
		close(started)
		<-ctx.Done()
		return RunView{RunID: "r", State: workflow.State{Phase: workflow.Cancelled}}, ctx.Err()
	}
	req := TaskRunRequest{Tenant: "north", Task: "x y", CapabilityID: "bank.balance", Inputs: balanceInputs()}
	task, err := a.StartTask(req)
	if err != nil || task.Status != "running" {
		t.Fatalf("task %+v err %v", task, err)
	}
	<-started
	if _, err := a.StartTask(req); err == nil {
		t.Fatal("a second task was admitted")
	}
	if _, err := a.tasks.cancel(task.TaskID); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 10*time.Second, "cancelled task", func() bool {
		v, err := a.tasks.get(task.TaskID)
		return err == nil && v.Status == "cancelled" && v.Result != nil && v.Error != ""
	})
}

// awaitTaskRun must end a run the engine paused on a missing control; nothing
// else would, because the pause waits for a person.
func TestAwaitTaskRunStopsAPausedRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait routerWait
		stop bool
	}{
		{"drift", routerWait{stopOnDrift: true}, true},
		{"nobody to ask", routerWait{stopOnPause: true}, true},
		{"watcher failed", routerWait{watch: func(context.Context, string) error { return errors.New("watcher failed") }}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desktop := newFakeStreamingDesktop(t, false)
			for i := range desktop.nodes {
				if desktop.nodes[i].Name == "Search" {
					desktop.nodes[i].Name = "Find"
				}
			}
			_, a := setupRouterWorkspace(t)
			p := pressProgram(t, "Search")
			ctx, cancel := context.WithCancel(a.ctx)
			defer cancel()
			e := &runEntry{done: make(chan struct{}), cancel: cancel, view: RunView{RunID: "run", Capability: p.Capability()}}
			a.mu.Lock()
			a.runs["run"] = e
			a.mu.Unlock()
			s := testBankSession()
			run, err := computer.StartRun(ctx, computer.RunOptions{Program: p, Desktop: desktop, Session: s, Privacy: computer.PrivacyPolicy{PID: s.Window.PID, WindowID: s.Window.ID}, OnRecord: func(r computer.Record) error {
				e.mu.Lock()
				defer e.mu.Unlock()
				e.view.Records = append(e.view.Records, r)
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			e.run = run
			go func() {
				result, err := run.Wait(context.Background())
				a.finishRun(e, func(e *runEntry) {
					e.view.State = result.State
					if err != nil {
						e.view.Error = err.Error()
					}
				})
			}()
			waitCtx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			view, _ := a.awaitTaskRun(waitCtx, "run", tc.wait)
			if waitCtx.Err() != nil || view.State.Phase != workflow.Cancelled {
				t.Fatalf("phase %s, ctx %v, error %q", view.State.Phase, waitCtx.Err(), view.Error)
			}
			if tc.name == "drift" && !replayDrifted(view) {
				t.Fatalf("a real drift was not recognised: %+v", view.Records)
			}
			if len(desktop.acted()) != 0 {
				t.Fatal("something was pressed")
			}
		})
	}
}

func pressProgram(t *testing.T, name string) *workflow.Program {
	t.Helper()
	raw, err := json.Marshal(workflow.Capability{SchemaVersion: 1, ID: "press", Revision: "1", Application: BankApplication, Description: "press", Targets: map[string]workflow.Selector{"b": {Role: "button", Name: name}, "s": {Role: "text_field", Name: "Status"}}, Steps: []workflow.Step{{ID: "p", Kind: "press", Target: "b", Effect: "read"}, {ID: "e", Kind: "extract", Target: "s", Effect: "read", Output: "o", OutputType: "string"}}, Limits: workflow.DefaultLimits()})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTaskDistillerGeneralizesNonSensitiveInputsAndScrubsSecrets(t *testing.T) {
	_, a := setupRouterWorkspace(t)
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}

	secretMemberID := "SECRET-MEMBER-9999"
	clean := a.buildTaskScrubber(binding.Profile, map[string]workflow.Value{
		"member_id": {Type: "string", Text: secretMemberID},
	})

	// Record two runs with varying non-sensitive parameter "account_filter"
	// and a sensitive member_id that must NEVER leak to disk.
	for i, filterVal := range []string{"checking", "savings"} {
		if err := a.taskMemory.AppendTrajectory(TrajectoryRecord{
			RunID:            "run-" + filterVal,
			Tenant:           "north",
			Application:      BankApplication,
			Task:             "Look up balance for " + secretMemberID,
			Mode:             "discovery",
			Succeeded:        true,
			CapabilityID:     "bank.filtered-balance",
			NonSensitiveVals: map[string]string{"account_filter": filterVal},
			RecordedAt:       time.Now().UTC().Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
		}, clean); err != nil {
			t.Fatal(err)
		}
	}

	targets := map[string]workflow.Selector{
		"member":  {Strategies: []workflow.Selector{{Role: "text_field", Name: "Member ID"}}, Rationale: "member field", Stability: "semantic"},
		"search":  {Strategies: []workflow.Selector{{Role: "button", Name: "Search"}}, Rationale: "search button", Stability: "semantic"},
		"balance": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Balance"}}, Rationale: "balance output", Stability: "semantic"},
	}
	steps := []workflow.Step{
		{ID: "s1", Kind: "set_value", Target: "member", Effect: "read", Input: workflow.Ref{Source: "input", Key: "member_id"}},
		{ID: "s2", Kind: "press", Target: "search", Effect: "read"},
		{ID: "s3", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
	}

	entry, dedup, err := a.DistillNow(DistillInput{
		RunID:            "run-distill",
		Tenant:           "north",
		Application:      BankApplication,
		Task:             "Look up balance for " + secretMemberID,
		CapabilityID:     "bank.filtered-balance",
		Parameters:       []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		Targets:          targets,
		Steps:            steps,
		NonSensitiveVals: map[string]string{"account_filter": "checking"},
		Scrubber:         clean,
	})
	if err != nil {
		t.Fatalf("DistillNow failed: %v", err)
	}
	if dedup {
		t.Fatal("first distillation should not be deduplicated")
	}

	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]workflow.Parameter{}
	for _, p := range prog.Capability().Parameters {
		params[p.Name] = p
	}
	if mp, ok := params["member_id"]; !ok || !mp.Sensitive {
		t.Fatalf("member_id must remain Sensitive:true, got %+v", params)
	}
	if fp, ok := params["account_filter"]; !ok || fp.Sensitive {
		t.Fatalf("account_filter should be generalized as Sensitive:false, got %+v", params)
	}

	// Audit raw on-disk task-memory file: secretMemberID must NEVER appear.
	rawMem, err := os.ReadFile(a.TaskMemoryPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawMem), secretMemberID) {
		t.Fatalf("sensitive input value leaked into task-memory store:\n%s", string(rawMem))
	}
	if !strings.Contains(string(rawMem), "[redacted]") {
		t.Fatalf("expected [redacted] marker in scrubbed task memory")
	}
}

func TestTaskRouterBlocksMutatingWithoutApprovalAndAllowsWithPromotionToken(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	// Register create-subaccount (contains effect:"change" step) as draft.
	entry := registerExampleCapability(t, a, root, "examples/create-subaccount.json", false, nil)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	// Even with high stability in task memory, mutating capabilities MUST NOT auto-route unattended.
	highSt := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 20, Source: "qualify"}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, "create a subaccount"),
		TaskDescriptions: []string{"create a subaccount", prog.Capability().Description},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       prog.Capability().Parameters,
		ReadOnly:         false,
		Stability:        highSt,
	}, nil); err != nil {
		t.Fatal(err)
	}

	replayRan := false
	a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
		replayRan = true
		return RunView{RunID: "subaccount-run-1", Finished: true, State: workflow.State{Phase: workflow.Completed}, Report: &evidence.Report{Verdict: "passed"}}, nil
	}

	inputs := map[string]workflow.Value{
		"member_id":       {Type: "string", Text: "M-1001"},
		"subaccount_name": {Type: "string", Text: "Emergency"},
	}

	// 1. Paraphrased semantic match without exact CapabilityID must be blocked.
	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       "open new subaccount",
		Inputs:     inputs,
		Unattended: true,
	})
	if err == nil || res.Route != RouteBlockedApproval || replayRan {
		t.Fatalf("expected semantic mutating route to be blocked, res=%+v err=%v replayRan=%v", res, err, replayRan)
	}

	// 2. Exact CapabilityID unattended without human promotion / token must still be blocked.
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         "create a subaccount",
		CapabilityID: entry.ID,
		Inputs:       inputs,
		Unattended:   true,
	})
	if err == nil || res.Route != RouteBlockedApproval || replayRan {
		t.Fatalf("expected unpromoted mutating capability to be blocked unattended, res=%+v err=%v replayRan=%v", res, err, replayRan)
	}

	// 3. Sign a valid Ed25519 PromotionToken and pass it with exact CapabilityID -> allowed!
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := DefaultKeyID(pub)
	approversPath := filepath.Join(root, ".local", "approvers.json")
	trustDoc := ApproverTrustStore{
		SchemaVersion: ApproverStoreSchemaVersion,
		Keys:          map[string]string{keyID: base64.StdEncoding.EncodeToString(pub)},
	}
	if err := writeJSON(approversPath, trustDoc); err != nil {
		t.Fatal(err)
	}
	tok, err := SignPromotionToken(entry.ID, entry.Revision, entry.SHA256, keyID, priv, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tokPath := filepath.Join(t.TempDir(), "approval-token.json")
	if _, err := WritePromotionToken(tokPath, tok); err != nil {
		t.Fatal(err)
	}

	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:            "north",
		Task:              "create a subaccount",
		CapabilityID:      entry.ID,
		Inputs:            inputs,
		Unattended:        true,
		ApprovalTokenPath: tokPath,
	})
	if err != nil || !replayRan || res.Route != RouteReplayExact {
		t.Fatalf("expected token-approved mutating capability to run, res=%+v err=%v replayRan=%v", res, err, replayRan)
	}
}

func TestTaskRouterRejectsPolicyViolatingCandidate(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	// Capability pressing a target not in policies/jarvis-bank.json read_only_targets.
	badCap := workflow.Capability{
		SchemaVersion: 1,
		ID:            "bank.illegal",
		Revision:      "1",
		Application:   BankApplication,
		Description:   "get member balance via unauthorized control",
		Parameters:    []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		Targets: map[string]workflow.Selector{
			"evil":    {Strategies: []workflow.Selector{{Role: "button", Name: "Delete Everything"}}, Rationale: "bad", Stability: "semantic"},
			"balance": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Balance"}}, Rationale: "balance", Stability: "semantic"},
		},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "press", Target: "evil", Effect: "read"},
			{ID: "s2", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
		},
		Limits: workflow.DefaultLimits(),
	}
	raw, _ := json.Marshal(badCap)
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	e, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = root
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, "get member balance"),
		TaskDescriptions: []string{"get member balance"},
		CapabilityID:     e.ID,
		Revision:         e.Revision,
		CapabilitySHA256: e.SHA256,
		CapabilityPath:   e.Path,
		Parameters:       badCap.Parameters,
		ReadOnly:         true,
	}, nil); err != nil {
		t.Fatal(err)
	}

	match, err := a.MatchTask(TaskRunRequest{
		Tenant: "north",
		Task:   "get member balance",
		Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if match != nil {
		t.Fatalf("expected policy-violating candidate to be rejected, got %+v", match)
	}
}

// A named artifact runs without matching, leaves no trace for later tasks, and
// is discovered again only when the caller allowed it and nothing was changed.
func TestRunTaskNamedCapability(t *testing.T) {
	balance, err := filepath.Abs(filepath.Join("..", "..", "examples", "balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		phase workflow.Phase
		allow bool
		route string
		found bool
	}{
		{"failed, allowed", workflow.Failed, true, RouteDiscoveryFallback, true},
		{"failed, not allowed", workflow.Failed, false, RouteReplayNamed, false},
		{"unknown, allowed", workflow.Unknown, true, RouteReplayNamed, false},
		{"cancelled, allowed", workflow.Cancelled, true, RouteReplayNamed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a := setupRouterWorkspace(t)
			discovered := false
			a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
				if req.CapabilityPath != balance || req.Tier != "" {
					t.Errorf("request = %+v", req)
				}
				return RunView{RunID: "r1", ExecutionTier: "ui", State: workflow.State{Phase: tc.phase}}, nil
			}
			a.routerDiscoveryHook = func(context.Context, DiscoveryRequest) (RunView, error) {
				discovered = true
				return RunView{RunID: "r2", State: workflow.State{Phase: workflow.Completed}}, nil
			}
			req := TaskRunRequest{Tenant: "north", CapabilityPath: balance, Inputs: balanceInputs(), AllowDiscovery: tc.allow}
			if tc.allow {
				req.Task, req.Provider = "look up the balance", DiscoveryProviderFixture
			}
			res, _ := a.RunTask(context.Background(), req)
			if res.Route != tc.route || discovered != tc.found {
				t.Fatalf("route = %s, discovered = %v, want %s, %v", res.Route, discovered, tc.route, tc.found)
			}
			entries, err := a.taskMemory.Entries()
			if err != nil || len(entries) != 0 {
				t.Fatalf("a named artifact was indexed: %+v, %v", entries, err)
			}
		})
	}
	_, a := setupRouterWorkspace(t)
	for name, req := range map[string]TaskRunRequest{
		"two names":                   {CapabilityPath: balance, CapabilityID: "bank.balance"},
		"discovery without a task":    {CapabilityPath: balance, AllowDiscovery: true},
		"discovery without a path":    {Task: "x y", AllowDiscovery: true},
		"unattended with discovery":   {CapabilityPath: balance, Task: "x y", AllowDiscovery: true, Unattended: true},
		"a tier of nothing named":     {Task: "x y", Tier: "api"},
		"a draft artifact, unwatched": {CapabilityPath: balance, Unattended: true},
	} {
		req.Tenant, req.Inputs = "north", balanceInputs()
		if _, err := a.RunTask(context.Background(), req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func makeRouterObs(pid uint32, title string, nodes ...computer.Node) *computer.Observation {
	return &computer.Observation{
		ID:      "obs-live-1",
		Surface: computer.Surface{PID: pid, Title: title},
		Nodes:   nodes,
	}
}

func registerClonedBalanceCapability(t *testing.T, a *App, root, id, desc string) (catalog.Entry, workflow.Capability) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var capSpec workflow.Capability
	if err := json.Unmarshal(raw, &capSpec); err != nil {
		t.Fatal(err)
	}
	capSpec.ID = id
	capSpec.Description = desc
	b, err := json.Marshal(capSpec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(b)
	if err != nil {
		t.Fatalf("compile %s: %v", id, err)
	}
	e, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatalf("put %s: %v", id, err)
	}
	if _, err := a.PromoteCatalogInteractive(e.ID, e.Revision); err != nil {
		t.Fatalf("promote %s: %v", id, err)
	}
	got, err := a.Catalog().Get(e.ID, e.Revision)
	if err != nil {
		t.Fatal(err)
	}
	return got, capSpec
}

func TestTaskRouterLazyObservationExactAndUnambiguousBypass(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, "get member balance"),
		TaskDescriptions: []string{"get member balance", prog.Capability().Description},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       prog.Capability().Parameters,
		ReadOnly:         true,
		Stability:        st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		return makeRouterObs(4242, "North Bank"), nil
	}
	a.routerReplayHook = func(_ context.Context, _ StartRequest) (RunView, error) {
		return RunView{
			RunID:    "replay-bypass",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}
	a.routerDiscoveryHook = func(_ context.Context, _ DiscoveryRequest) (RunView, error) {
		return RunView{
			RunID:    "disc-miss",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
		}, nil
	}

	inputs := balanceInputs()

	// 1. Stage-1 exact match bypasses observation.
	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       "get member balance",
		Inputs:     inputs,
		PID:        4242,
		Unattended: true,
	})
	if err != nil || res.Route != RouteReplayExact {
		t.Fatalf("exact match: res=%+v err=%v", res, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 observe calls on exact hit, got %d", observeCalls)
	}

	// 2. Explicit capability_id bypasses observation.
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         "completely different phrasing",
		CapabilityID: entry.ID,
		Inputs:       inputs,
		PID:          4242,
		Unattended:   true,
	})
	if err != nil || res.Route != RouteReplayExact {
		t.Fatalf("capability_id match: res=%+v err=%v", res, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 observe calls on capability_id hit, got %d", observeCalls)
	}

	// 3. Unambiguous Stage-2 semantic match bypasses observation.
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       "check checking account balance",
		Inputs:     inputs,
		PID:        4242,
		Unattended: true,
	})
	if err != nil || res.Route != RouteReplaySemantic {
		t.Fatalf("unambiguous semantic match: res=%+v err=%v", res, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 observe calls on unambiguous semantic hit, got %d", observeCalls)
	}

	// 4. Clear miss (< threshold - 0.10) bypasses observation.
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:   "north",
		Task:     "export annual tax statements pdf",
		Inputs:   inputs,
		PID:      4242,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil || res.Route != RouteDiscoveryMiss {
		t.Fatalf("clear miss: res=%+v err=%v", res, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 observe calls on clear miss, got %d", observeCalls)
	}
}

func TestTaskRouterLazyObservationBorderlinePromotion(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	liveObs := makeRouterObs(4242, "North Bank — Account Overview",
		computer.Node{Role: "text_field", Name: "Member ID"},
		computer.Node{Role: "button", Name: "Lookup"},
		computer.Node{Role: "text_field", Name: "Balance"},
	)
	storedFP := FingerprintFromObservation(liveObs, nil)

	desc := "get account balance details"
	query := "get balance summary"
	textOnly := bestSemanticSimilarity(query, []string{desc}, UIFingerprint{}, storedFP)
	if textOnly < DefaultSemanticThreshold-maxFingerprintBonus || textOnly >= DefaultSemanticThreshold {
		t.Fatalf("test fixture must have text-only similarity in [%.2f, %.2f), got %.4f", DefaultSemanticThreshold-maxFingerprintBonus, DefaultSemanticThreshold, textOnly)
	}

	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:            "north",
		Application:       BankApplication,
		IntentHash:        IntentHash("north", BankApplication, desc),
		TaskDescriptions:  []string{desc},
		CapabilityID:      entry.ID,
		Revision:          entry.Revision,
		CapabilitySHA256:  entry.SHA256,
		CapabilityPath:    entry.Path,
		Parameters:        prog.Capability().Parameters,
		ReadOnly:          true,
		WindowFingerprint: storedFP,
		Stability:         st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Direct MatchTask(req, nil) still misses on text alone; direct MatchTask(req, liveObs) matches.
	req := TaskRunRequest{
		Tenant:     "north",
		Task:       query,
		Inputs:     balanceInputs(),
		PID:        4242,
		Unattended: true,
	}
	if m, err := a.MatchTask(req, nil); err != nil || m != nil {
		t.Fatalf("expected text-only MatchTask(req, nil) to miss, got match=%+v err=%v", m, err)
	}
	if m, err := a.MatchTask(req, liveObs); err != nil || m == nil || m.Stage != "semantic" || m.Similarity < DefaultSemanticThreshold {
		t.Fatalf("expected direct MatchTask(req, liveObs) to match, got match=%+v err=%v", m, err)
	}

	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, gotReq TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		if gotReq.PID != 4242 {
			t.Errorf("expected PID 4242 in observe hook, got %d", gotReq.PID)
		}
		return liveObs, nil
	}
	a.routerReplayHook = func(_ context.Context, _ StartRequest) (RunView, error) {
		return RunView{
			RunID:    "replay-promoted",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	res, err := a.RunTask(context.Background(), req)
	if err != nil {
		t.Fatalf("borderline RunTask failed: %v", err)
	}
	if res.Route != RouteReplaySemantic || res.CapabilityID != entry.ID || res.Similarity < DefaultSemanticThreshold {
		t.Fatalf("expected semantic promotion past %.2f, got %+v", DefaultSemanticThreshold, res)
	}
	if observeCalls != 1 {
		t.Fatalf("expected 1 observe call for borderline promotion, got %d", observeCalls)
	}
}

func TestTaskRouterLazyObservationCrossWindowDisambiguation(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	eA, capA := registerClonedBalanceCapability(t, a, root, "bank.balance.checking", "get account balance details")
	eB, capB := registerClonedBalanceCapability(t, a, root, "bank.balance.treasury", "get account balance details")

	obsA := makeRouterObs(4242, "North Bank — Checking Desk",
		computer.Node{Role: "button", Name: "Checking Lookup"},
		computer.Node{Role: "text_field", Name: "Balance"},
	)
	obsB := makeRouterObs(4242, "North Bank — Treasury Desk",
		computer.Node{Role: "button", Name: "Treasury Lookup"},
		computer.Node{Role: "text_field", Name: "Treasury Balance"},
	)

	for _, item := range []struct {
		entry catalog.Entry
		cap   workflow.Capability
		obs   *computer.Observation
	}{
		{eA, capA, obsA},
		{eB, capB, obsB},
	} {
		if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
			Tenant:            "north",
			Application:       BankApplication,
			IntentHash:        IntentHash("north", BankApplication, "get account balance details "+item.entry.ID),
			TaskDescriptions:  []string{"get account balance details"},
			CapabilityID:      item.entry.ID,
			Revision:          item.entry.Revision,
			CapabilitySHA256:  item.entry.SHA256,
			CapabilityPath:    item.entry.Path,
			Parameters:        item.cap.Parameters,
			ReadOnly:          true,
			WindowFingerprint: FingerprintFromObservation(item.obs, nil),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}

	var currentObs *computer.Observation
	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		return currentObs, nil
	}
	a.routerReplayHook = func(_ context.Context, _ StartRequest) (RunView, error) {
		return RunView{
			RunID:    "replay-disambig",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	contractPath := "scenarios/balance-m1001.contract.json"

	// When Treasury window is visible, bank.balance.treasury wins.
	currentObs = obsB
	resB, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         "check account balance summary",
		Inputs:       balanceInputs(),
		ContractPath: contractPath,
		PID:          4242,
		Unattended:   true,
	})
	if err != nil {
		t.Fatalf("treasury disambiguation failed: %v", err)
	}
	if resB.Route != RouteReplaySemantic || resB.CapabilityID != "bank.balance.treasury" {
		t.Fatalf("expected bank.balance.treasury, got %+v", resB)
	}

	// When Checking window is visible, bank.balance.checking wins.
	currentObs = obsA
	resA, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         "check account balance summary",
		Inputs:       balanceInputs(),
		ContractPath: contractPath,
		PID:          4242,
		Unattended:   true,
	})
	if err != nil {
		t.Fatalf("checking disambiguation failed: %v", err)
	}
	if resA.Route != RouteReplaySemantic || resA.CapabilityID != "bank.balance.checking" {
		t.Fatalf("expected bank.balance.checking, got %+v", resA)
	}
	if observeCalls != 2 {
		t.Fatalf("expected 2 observe calls across both disambiguations, got %d", observeCalls)
	}
}

func TestTaskRouterLazyObservationReusesActiveSession(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	sessionObs := makeRouterObs(5150, "North Bank — Active Session",
		computer.Node{Role: "button", Name: "Lookup"},
		computer.Node{Role: "text_field", Name: "Balance"},
	)
	desc := "get account balance details"
	query := "get balance summary"

	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:            "north",
		Application:       BankApplication,
		IntentHash:        IntentHash("north", BankApplication, desc),
		TaskDescriptions:  []string{desc},
		CapabilityID:      entry.ID,
		Revision:          entry.Revision,
		CapabilitySHA256:  entry.SHA256,
		CapabilityPath:    entry.Path,
		Parameters:        prog.Capability().Parameters,
		ReadOnly:          true,
		WindowFingerprint: FingerprintFromObservation(sessionObs, nil),
		Stability:         st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	activeEntry := &runEntry{
		startedAt:   time.Now(),
		tenant:      "north",
		application: BankApplication,
		session:     computer.Session{ID: "sess-1", Window: computer.Window{PID: 5150}},
		view:        RunView{RunID: "sess-1", Observation: sessionObs},
	}
	a.mu.Lock()
	a.sessions = map[string]*interactiveSession{
		"sess-1": {id: "sess-1", entry: activeEntry},
	}
	a.mu.Unlock()

	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		return nil, errors.New("broker probe must not run when active session observation exists")
	}
	a.routerReplayHook = func(_ context.Context, _ StartRequest) (RunView, error) {
		return RunView{
			RunID:    "replay-session-obs",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	// Matching PID reuses the active session observation without calling routerObserveHook.
	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       query,
		Inputs:     balanceInputs(),
		PID:        5150,
		Unattended: true,
	})
	if err != nil || res.Route != RouteReplaySemantic || res.CapabilityID != entry.ID {
		t.Fatalf("expected active session reuse for PID 5150, res=%+v err=%v", res, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 broker observe calls when active session matches, got %d", observeCalls)
	}

	// PID == 0 also reuses the active session observation for the tenant.
	resZero, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:     "north",
		Task:       query,
		Inputs:     balanceInputs(),
		PID:        0,
		Unattended: true,
	})
	if err != nil || resZero.Route != RouteReplaySemantic || resZero.CapabilityID != entry.ID {
		t.Fatalf("expected active session reuse for PID 0, res=%+v err=%v", resZero, err)
	}
	if observeCalls != 0 {
		t.Fatalf("expected 0 broker observe calls for PID 0 with active session, got %d", observeCalls)
	}
}

func TestTaskRouterLazyObservationPrivacyScrubbing(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-9999"}}
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	clean := a.buildTaskScrubber(binding.Profile, inputs)

	// Raw observation embeds the sensitive member_id in window title and control name,
	// plus a sensitive field value in Node.Value.
	secretVal := "SECRET-SSN-123-45-6789"
	rawObs := makeRouterObs(4242, "North Bank — Member M-9999",
		computer.Node{Role: "text_field", Name: "Account M-9999", Value: &secretVal},
		computer.Node{Role: "button", Name: "Lookup"},
	)

	scrubbedFP := FingerprintFromObservation(rawObs, clean)
	if strings.Contains(scrubbedFP.WindowTitle, "M-9999") {
		t.Fatalf("sensitive member_id leaked into WindowTitle: %q", scrubbedFP.WindowTitle)
	}
	for _, lbl := range scrubbedFP.ControlLabels {
		if strings.Contains(lbl, "M-9999") || strings.Contains(lbl, "SECRET-SSN") {
			t.Fatalf("sensitive value leaked into ControlLabels: %q", lbl)
		}
	}

	desc := "get account balance details"
	query := "get balance summary"
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:            "north",
		Application:       BankApplication,
		IntentHash:        IntentHash("north", BankApplication, desc),
		TaskDescriptions:  []string{desc},
		CapabilityID:      entry.ID,
		Revision:          entry.Revision,
		CapabilitySHA256:  entry.SHA256,
		CapabilityPath:    entry.Path,
		Parameters:        prog.Capability().Parameters,
		ReadOnly:          true,
		WindowFingerprint: scrubbedFP,
		Stability:         st,
	}, clean); err != nil {
		t.Fatal(err)
	}

	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		return rawObs, nil
	}
	a.routerReplayHook = func(_ context.Context, _ StartRequest) (RunView, error) {
		return RunView{
			RunID:    "replay-scrubbed",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         query,
		Inputs:       inputs,
		ContractPath: "scenarios/balance-m1001.contract.json",
		PID:          4242,
		Unattended:   true,
	})
	if err != nil || res.Route != RouteReplaySemantic || res.CapabilityID != entry.ID {
		t.Fatalf("expected scrubbed live observation to match stored scrubbed fingerprint, res=%+v err=%v", res, err)
	}
}

func TestTaskRouterLazyObservationProbeFailureAndTimeoutFallback(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	desc := "get account balance details"
	query := "get balance summary"
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, desc),
		TaskDescriptions: []string{desc},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       prog.Capability().Parameters,
		ReadOnly:         true,
		Stability:        st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	discoveryCalls := 0
	a.routerDiscoveryHook = func(_ context.Context, _ DiscoveryRequest) (RunView, error) {
		discoveryCalls++
		return RunView{
			RunID:    "disc-fallback",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
		}, nil
	}

	// 1. Probe returns an error -> degrades cleanly to text-only miss (discovery) without error.
	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		return nil, errors.New("broker unavailable")
	}
	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:   "north",
		Task:     query,
		Inputs:   balanceInputs(),
		PID:      4242,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil || res.Route != RouteDiscoveryMiss {
		t.Fatalf("expected clean fallback on probe error, res=%+v err=%v", res, err)
	}
	if observeCalls != 1 || discoveryCalls != 1 {
		t.Fatalf("expected observe=1 discovery=1, got observe=%d discovery=%d", observeCalls, discoveryCalls)
	}

	// 2. Probe times out -> routingObserveTimeout cancels obsCtx and falls back cleanly.
	origTimeout := routingObserveTimeout
	routingObserveTimeout = 40 * time.Millisecond
	t.Cleanup(func() { routingObserveTimeout = origTimeout })

	var hookCtxErr error
	a.routerObserveHook = func(ctx context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		<-ctx.Done()
		hookCtxErr = ctx.Err()
		return nil, ctx.Err()
	}
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:   "north",
		Task:     query,
		Inputs:   balanceInputs(),
		PID:      4242,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil || res.Route != RouteDiscoveryMiss {
		t.Fatalf("expected clean fallback on probe timeout, res=%+v err=%v", res, err)
	}
	if !errors.Is(hookCtxErr, context.DeadlineExceeded) {
		t.Fatalf("expected hook context to expire with DeadlineExceeded, got %v", hookCtxErr)
	}
	if observeCalls != 2 || discoveryCalls != 2 {
		t.Fatalf("expected observe=2 discovery=2, got observe=%d discovery=%d", observeCalls, discoveryCalls)
	}
}

func TestTaskRouterLazyObservationPIDZeroNoSyntheticBank(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	st := &catalog.Stability{SuccessRate: 1.0, FirstAttemptRate: 1.0, Runs: 10, Source: "qualify"}
	entry := registerExampleCapability(t, a, root, "examples/balance.json", true, st)
	prog, err := a.Compile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}

	desc := "get account balance details"
	query := "get balance summary"
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		IntentHash:       IntentHash("north", BankApplication, desc),
		TaskDescriptions: []string{desc},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       prog.Capability().Parameters,
		ReadOnly:         true,
		Stability:        st,
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Point Bank to a marker script that records if startOwnedBank is ever invoked.
	marker := filepath.Join(t.TempDir(), "bank-spawned")
	fakeBank := filepath.Join(t.TempDir(), "fake-bank.sh")
	if err := os.WriteFile(fakeBank, []byte("#!/bin/sh\necho spawned > "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.cfg.Bank = fakeBank

	discoveryCalls := 0
	a.routerDiscoveryHook = func(_ context.Context, _ DiscoveryRequest) (RunView, error) {
		discoveryCalls++
		return RunView{
			RunID:    "disc-pid-zero",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
		}, nil
	}

	// Without routerObserveHook and with PID == 0 (no active session), no bank is spawned.
	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:   "north",
		Task:     query,
		Inputs:   balanceInputs(),
		PID:      0,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil || res.Route != RouteDiscoveryMiss || discoveryCalls != 1 {
		t.Fatalf("expected clean fallback with PID 0, res=%+v err=%v discoveryCalls=%d", res, err, discoveryCalls)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("synthetic bank must not be spawned during routing when PID == 0 (stat err=%v)", statErr)
	}

	// Even when routerObserveHook is set, PID == 0 with no active session skips the broker probe.
	observeCalls := 0
	a.routerObserveHook = func(_ context.Context, _ TaskRunRequest) (*computer.Observation, error) {
		observeCalls++
		return makeRouterObs(0, "unexpected"), nil
	}
	res, err = a.RunTask(context.Background(), TaskRunRequest{
		Tenant:   "north",
		Task:     query,
		Inputs:   balanceInputs(),
		PID:      0,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil || res.Route != RouteDiscoveryMiss || observeCalls != 0 {
		t.Fatalf("expected 0 observe calls for PID 0 with no active session, res=%+v err=%v observeCalls=%d", res, err, observeCalls)
	}
}
