package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestDesktopProfileLoadsCustomTenantAndStillRefusesInputs(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "policies"), 0700); err != nil {
		t.Fatal(err)
	}

	policy := PolicyDocument{
		SchemaVersion:      1,
		Application:        "custom-crm",
		Windows:            []string{"Custom CRM — West"},
		EditableFields:     []PolicySelector{{Role: "text_field", Name: "Account Code"}},
		ReadOnlyTargets:    []PolicySelector{{Role: "button", Name: "Lookup"}, {Role: "text_field", Name: "Account Code"}},
		PermittedStepKinds: []string{"press", "set_value", "extract", "conclude"},
		PermittedEffects:   []string{"read"},
		SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Account Code"}},
		UnattendedChange:   false,
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "custom-crm.json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}

	customProfile := Profile{
		SchemaVersion:   1,
		Tenant:          "west-custom",
		Application:     "custom-crm",
		Policy:          "custom-crm",
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "Custom CRM — West",
		ReadOnlyTargets: []computer.Selector{{Role: "button", Name: "Lookup"}},
		Parameters:      []workflow.Parameter{{Name: "account_code", Type: "string", Sensitive: true}},
	}
	profRaw, err := json.Marshal(customProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "west-custom.json"), profRaw, 0600); err != nil {
		t.Fatal(err)
	}

	inputsProfile := Profile{
		SchemaVersion: 1,
		Tenant:        "west-inputs",
		Application:   "vani",
		Kind:          ProfileKindInputs,
	}
	inputsRaw, err := json.Marshal(inputsProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "west-inputs.json"), inputsRaw, 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	binding, err := a.profile("west-custom")
	if err != nil {
		t.Fatalf("custom desktop profile failed to load: %v", err)
	}
	if binding.Profile.Application != "custom-crm" || binding.Profile.Tenant != "west-custom" {
		t.Fatalf("unexpected binding: %+v", binding.Profile)
	}
	if err := a.RequireDesktopProfile("west-custom"); err != nil {
		t.Fatalf("RequireDesktopProfile(west-custom) failed: %v", err)
	}
	if _, err := a.profile("west-inputs"); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("desktop loader on inputs profile = %v, want ErrDesktopRefusesInputs", err)
	}
	for _, bad := range []string{"", "../north", "a/b", "a\\b"} {
		if _, err := a.profile(bad); err == nil {
			t.Fatalf("expected invalid tenant %q to be refused", bad)
		}
	}
}

func TestMemoryIngestionAndPrivacyBoundary(t *testing.T) {
	a, req := diagnosticApp(t, "Diagnostic bank")
	const secretKey = "AIza-FAKE-TEST-KEY-9876543210abcdef"
	const secretInput = "SYNTHETIC-SECRET-MEMBER-8842"
	a.credentials.Set("gemini", credentials.NewSecret(secretKey, "test-memory"))

	spec := workflow.Capability{
		SchemaVersion: 1,
		ID:            "probe.balance",
		Revision:      "1",
		Application:   BankApplication,
		Parameters:    []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}},
		Targets:       map[string]workflow.Selector{"balance": {Name: "Balance", Role: "text_field"}},
		Limits:        workflow.DefaultLimits(),
		Steps:         []workflow.Step{{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.cfg.Root, "capability.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	req.Inputs = map[string]workflow.Value{"member_id": {Type: "string", Text: secretInput}}
	id, err := a.Start(req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}

	// Verify evidence/private/<run_id>/ artifacts remain intact.
	for _, name := range []string{"bundle.json", "events.jsonl"} {
		if _, err := os.Stat(filepath.Join(view.EvidenceDir, name)); err != nil {
			t.Fatalf("expected evidence artifact %s intact: %v", name, err)
		}
	}

	// Query via host-plane RPC ops.
	a.background.wait(10 * time.Second)
	resps := invokeServeRequests(t, a, []serve.Request{
		{ID: "runs", Op: "jarvis.memory.runs", Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north"}`)},
		{ID: "query", Op: "jarvis.memory.query", Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north"}`)},
		{ID: "selectors", Op: "jarvis.memory.selectors", Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north"}`)},
	})
	if len(resps) != 3 {
		t.Fatalf("got %d responses, want 3", len(resps))
	}
	for _, r := range resps {
		if !r.OK {
			t.Fatalf("op %s failed: %+v", r.ID, r.Error)
		}
	}
	var runList memory.RunListResult
	if err := json.Unmarshal(resps[0].Result, &runList); err != nil {
		t.Fatal(err)
	}
	if runList.TotalRuns != 1 || len(runList.Runs) != 1 || runList.Runs[0].RunID != id {
		t.Fatalf("unexpected persisted runs: %+v", runList)
	}
	var qRes memory.ContextResult
	if err := json.Unmarshal(resps[1].Result, &qRes); err != nil {
		t.Fatal(err)
	}
	if len(qRes.UIPaths) == 0 {
		t.Fatalf("expected ingested structural UI paths, got none: %+v", qRes)
	}

	// Checkpoint and scan raw SQLite + WAL + SHM bytes for zero secret/screenshot leakage.
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(context.Background()); err != nil {
		t.Fatal(err)
	}
	dbPath := memory.DBPath(a.cfg.Root)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(dbPath + suffix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatal(err)
		}
		for _, forbidden := range [][]byte{
			[]byte(secretInput),
			[]byte("synthetic-private-member"),
			[]byte(secretKey),
			[]byte("\x89PNG\r\n\x1a\n"),
			[]byte("iVBORw0KGgo"),
		} {
			if bytes.Contains(data, forbidden) {
				t.Fatalf("SQLite file %s leaked forbidden payload %q", dbPath+suffix, string(forbidden))
			}
		}
	}
}

func TestMemoryPersistsAcrossHostRestartBeyond512Runs(t *testing.T) {
	root := t.TempDir()
	a1, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	store, err := a1.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 520; i++ {
		if err := store.IngestRun(ctx, memory.RunIngestion{
			Run: memory.RunRecord{
				RunID:       fmt.Sprintf("hist-%04d", i),
				Application: BankApplication,
				Tenant:      "north",
				Kind:        "replay",
				Phase:       "completed",
				Finished:    true,
				StartedAt:   base.Add(time.Duration(i) * time.Second),
				FinishedAt:  base.Add(time.Duration(i)*time.Second + time.Second),
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a1.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate host restart with a brand new App instance.
	a2, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()

	// In-memory map stays empty on restart, so the 512-run live session map limit is not consumed.
	if got := a2.ListRuns().TotalRuns; got != 0 {
		t.Fatalf("expected fresh in-memory ListRuns to be 0, got %d", got)
	}
	resps := invokeServeRequests(t, a2, []serve.Request{
		{ID: "runs", Op: "jarvis.memory.runs", Params: json.RawMessage(`{"application":"jarvis-bank","limit":5}`)},
	})
	if len(resps) != 1 || !resps[0].OK {
		t.Fatalf("jarvis.memory.runs failed after restart: %+v", resps)
	}
	var runList memory.RunListResult
	if err := json.Unmarshal(resps[0].Result, &runList); err != nil {
		t.Fatal(err)
	}
	if runList.TotalRuns != 520 || len(runList.Runs) != 5 {
		t.Fatalf("after restart got TotalRuns=%d len=%d, want 520 and 5", runList.TotalRuns, len(runList.Runs))
	}
}

func TestMemoryPromptInjectionInAssistAndDiscovery(t *testing.T) {
	nodes := []computer.Node{
		{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
		{ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true},
	}
	a, entry, _, _ := newAssistTestApp(t, true, nodes)
	entry.mu.Lock()
	entry.application = BankApplication
	entry.tenant = "north"
	entry.mu.Unlock()

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertQuirk(context.Background(), memory.QuirkRecord{
		Application: BankApplication,
		Tenant:      "north",
		Kind:        "quirk",
		Cue:         "session notice Dismiss",
		Description: "Press Dismiss on transient session notice before resuming.",
		Confidence:  0.9,
		SourceRunID: "prior-run-1",
	}, memory.WriteGuard{}); err != nil {
		t.Fatal(err)
	}

	// Verify discovery prompt helper produces bounded fenced block and scrubs secrets.
	discBlock := a.memoryPromptContext(context.Background(), BankApplication, "north", "Dismiss session notice", func(s string) string { return s })
	if !strings.Contains(discBlock, `<memory_context untrusted_reference="true">`) ||
		!strings.Contains(discBlock, "Press Dismiss on transient session notice before resuming.") ||
		!strings.Contains(discBlock, `</memory_context>`) {
		t.Fatalf("discovery memory block malformed: %q", discBlock)
	}

	// Verify App.Assist injects the fenced memory context into the LLM request
	// and records the assisted recovery outcome into app_quirks.
	var capturedPrompt string
	done := make(chan struct{})
	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, req llm.Request) (llm.Stream, error) {
				for _, m := range req.Messages {
					for _, blk := range m.Content {
						if tb, ok := blk.(llm.TextBlock); ok {
							capturedPrompt += tb.Text
						}
					}
				}
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Dismiss"})}, nil
			},
		}
	}
	if err := a.Assist(entry.view.RunID); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entry.mu.Lock()
		running := entry.assistanceRunning
		entry.mu.Unlock()
		if !running {
			close(done)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
	default:
		t.Fatal("Assist did not finish within timeout")
	}
	if !strings.Contains(capturedPrompt, `<memory_context untrusted_reference="true">`) ||
		!strings.Contains(capturedPrompt, "Press Dismiss on transient session notice before resuming.") {
		t.Fatalf("Assist LLM request missing fenced memory context: %q", capturedPrompt)
	}

	// Wait briefly for deferred quirk recording and verify it was persisted.
	var foundRecovery bool
	for i := 0; i < 20; i++ {
		res, err := store.QueryContext(context.Background(), memory.QueryOptions{
			Application: BankApplication,
			Tenant:      "north",
			Query:       "Dismiss",
		})
		if err == nil {
			for _, q := range res.Quirks {
				if q.Kind == "recovery" && q.SourceRunID == entry.view.RunID {
					foundRecovery = true
					break
				}
			}
		}
		if foundRecovery {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !foundRecovery {
		t.Fatal("expected App.Assist recovery outcome to be recorded in app_quirks")
	}
}

func TestMemoryOpsAgentGateAndMaintenance(t *testing.T) {
	a, root := agentApp(t)

	// Read-only memory ops are admitted for agents with inline params.
	for _, op := range []string{"jarvis.memory.query", "jarvis.memory.runs", "jarvis.memory.selectors"} {
		wantCode(t, a.AdmitAgent(op, json.RawMessage(`{"application":"jarvis-bank"}`), true, AgentModeDefault), "")
	}
	// Maintenance ops are refused in default mode and admitted in yolo mode.
	for _, op := range []string{"jarvis.memory.quirk.put", "jarvis.memory.purge", "jarvis.memory.export-lessons"} {
		wantCode(t, a.AdmitAgent(op, json.RawMessage(`{}`), false, AgentModeDefault), ErrAgentRefused)
		wantCode(t, a.AdmitAgent(op, json.RawMessage(`{}`), false, AgentModeYolo), "")
	}
	// quirk.put forbids inline params even in yolo mode.
	wantCode(t, a.AdmitAgent("jarvis.memory.quirk.put", json.RawMessage(`{}`), true, AgentModeYolo), ErrAgentRefused)

	// Exercise put -> export-lessons -> purge over serve.Server.
	resps := invokeServeRequests(t, a, []serve.Request{
		{
			ID:     "put",
			Op:     "jarvis.memory.quirk.put",
			Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north","cue":"slow render","description":"Wait for Balance field after Search.","confidence":0.88}`),
		},
		{
			ID:     "export",
			Op:     "jarvis.memory.export-lessons",
			Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north"}`),
		},
		{
			ID:     "purge",
			Op:     "jarvis.memory.purge",
			Params: json.RawMessage(`{"application":"jarvis-bank","tenant":"north"}`),
		},
	})
	for _, r := range resps {
		if !r.OK {
			t.Fatalf("maintenance op %s failed: %+v", r.ID, r.Error)
		}
	}
	var exp memory.ExportResult
	if err := json.Unmarshal(resps[1].Result, &exp); err != nil {
		t.Fatal(err)
	}
	if exp.QuirkCount != 1 {
		t.Fatalf("exported QuirkCount = %d, want 1", exp.QuirkCount)
	}
	if !strings.HasPrefix(exp.Path, filepath.Join(root, ".devcouncil", "artifacts", "lessons")) {
		t.Fatalf("unexpected export path: %q", exp.Path)
	}
	if _, err := os.Stat(filepath.Join(root, ".devcouncil", "state.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state.sqlite must not be touched by Jarvis memory export: %v", err)
	}
	var purged memory.PurgeResult
	if err := json.Unmarshal(resps[2].Result, &purged); err != nil {
		t.Fatal(err)
	}
	if purged.QuirksDeleted != 1 {
		t.Fatalf("Purge QuirksDeleted = %d, want 1", purged.QuirksDeleted)
	}
}

func TestMemoryRemembersFailedRunsAndStaysClosed(t *testing.T) {
	root := t.TempDir()
	installBankProfile(t, root, "north")
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	const secret = "sk-watched-value"
	e := &runEntry{done: make(chan struct{}), startedAt: time.Now(), view: RunView{RunID: "run-failed"}, privacy: computer.PrivacyPolicy{Watched: []string{secret, "run"}}}
	a.rememberRun(context.Background(), e, binding, "replay", nil, fmt.Errorf("attach refused %s: %w", secret, context.DeadlineExceeded))
	if a.background.wait(20 * time.Millisecond) {
		t.Fatal("the run was recorded before it was reported finished")
	}
	close(e.done)
	if !a.background.wait(10 * time.Second) {
		t.Fatal("the run was not recorded")
	}
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	list, err := store.ListRuns(context.Background(), memory.RunFilter{})
	if err != nil || len(list.Runs) != 1 {
		t.Fatalf("runs = %+v, %v", list, err)
	}
	got := list.Runs[0]
	if got.Phase != string(workflow.Failed) || !got.TimedOut || !strings.Contains(got.ErrorText, "attach refused") || strings.Contains(got.ErrorText, secret) {
		t.Fatalf("failed run recorded as %+v", got)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = a.MemoryStore(); err == nil {
		t.Fatal("memory store reopened after Close")
	}
}

func TestMemoryRecordsNoteRecoveryAndAssistBlockingModalQuirks(t *testing.T) {
	// 1. noteRecovery + ingestFinishedRun persists blocking notice and clearing control.
	root := t.TempDir()
	installBankProfile(t, root, "north")
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}

	modalID := "modal-1"
	obs := &computer.Observation{
		ID:      "obs-modal",
		Surface: computer.OSWindowSurface(computer.Window{Title: "Jarvis Bank"}),
		Nodes: []computer.Node{
			{ID: modalID, Role: "dialog", Name: "Session Notice", Enabled: true},
			{ID: "btn-ok", Role: "button", Name: "Dismiss", Parent: &modalID, Enabled: true},
		},
	}
	e := &runEntry{
		done:        make(chan struct{}),
		startedAt:   time.Now().UTC(),
		application: BankApplication,
		tenant:      "north",
		view:        RunView{RunID: "run-note-recovery", Operator: "human"},
	}
	a.noteRecovery(e, "human", "press", PolicySelector{Role: "button", Name: "Dismiss"}, obs)
	a.rememberRun(context.Background(), e, binding, "replay", nil, nil)
	close(e.done)
	if !a.background.wait(10 * time.Second) {
		t.Fatal("run was not ingested")
	}

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: BankApplication,
		Tenant:      "north",
		Query:       "Session Notice",
	})
	if err != nil {
		t.Fatal(err)
	}
	foundNote := false
	for _, q := range res.Quirks {
		if q.Kind == "recovery" && q.SourceRunID == "run-note-recovery" &&
			strings.Contains(q.Description, "Session Notice") && strings.Contains(q.Description, "Dismiss") {
			foundNote = true
			break
		}
	}
	if !foundNote {
		t.Fatalf("expected noteRecovery quirk with blocking notice and clearing control, got %+v", res.Quirks)
	}

	// 2. App.Assist on a blocking modal records blocking notice context in app_quirks.
	assistModalID := "assist-modal-1"
	assistNodes := []computer.Node{
		{ID: assistModalID, Role: "dialog", Name: "Maintenance Notice", Enabled: true},
		{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
		{ID: "btn-dismiss", Role: "button", Name: "Dismiss", Parent: &assistModalID, Enabled: true},
	}
	assistApp, entry, _, _ := newAssistTestApp(t, true, assistNodes)
	entry.mu.Lock()
	entry.application = BankApplication
	entry.tenant = "north"
	entry.mu.Unlock()
	assistApp.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, _ llm.Request) (llm.Stream, error) {
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Dismiss"})}, nil
			},
		}
	}
	if err := assistApp.Assist(entry.view.RunID); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entry.mu.Lock()
		running := entry.assistanceRunning
		entry.mu.Unlock()
		if !running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	assistStore, err := assistApp.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	var foundAssist bool
	for i := 0; i < 20; i++ {
		qRes, qErr := assistStore.QueryContext(context.Background(), memory.QueryOptions{
			Application: BankApplication,
			Tenant:      "north",
			Query:       "Maintenance Notice",
		})
		if qErr == nil {
			for _, q := range qRes.Quirks {
				if q.Kind == "recovery" && q.SourceRunID == entry.view.RunID &&
					strings.Contains(q.Description, "Maintenance Notice") && strings.Contains(q.Description, "Dismiss") {
					foundAssist = true
					break
				}
			}
		}
		if foundAssist {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !foundAssist {
		t.Fatal("expected App.Assist quirk to include blocking notice name and clearing control")
	}
}

func TestMemoryIngestsEarlierTiersAndRepeatableFailureQuirks(t *testing.T) {
	root := t.TempDir()
	installBankProfile(t, root, "north")
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}

	writeFrame := func(dir, prefix string, obs computer.Observation) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(obs)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, prefix+".json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}

	tier1Dir := filepath.Join(t.TempDir(), "tier1")
	tier2Dir := filepath.Join(t.TempDir(), "tier2")
	surface := computer.OSWindowSurface(computer.Window{
		PID:    1,
		ID:     2,
		Title:  "Jarvis Bank",
		Bounds: computer.Bounds{Width: 800, Height: 600},
		Scale:  1,
	})
	writeFrame(tier1Dir, "frame-000001", computer.Observation{
		ID:       "obs-tier-1",
		Complete: true,
		Surface:  surface,
		Nodes: []computer.Node{
			{ID: "n-t1", Role: "button", Name: "TierOneControl", Enabled: true, Bounds: &computer.Bounds{X: 1, Y: 1, Width: 40, Height: 20}, Handle: computer.OSPathHandle(1, 0)},
		},
	})
	writeFrame(tier2Dir, "frame-000001", computer.Observation{
		ID:       "obs-tier-2",
		Complete: true,
		Surface:  surface,
		Nodes: []computer.Node{
			{ID: "n-t2", Role: "button", Name: "TierTwoControl", Enabled: true, Bounds: &computer.Bounds{X: 1, Y: 30, Width: 40, Height: 20}, Handle: computer.OSPathHandle(2, 0)},
		},
	})

	e := &runEntry{
		done:         make(chan struct{}),
		startedAt:    time.Now().UTC(),
		application:  BankApplication,
		tenant:       "north",
		earlierTiers: []*runEntry{{view: RunView{RunID: "run-multitier", EvidenceDir: tier1Dir}}},
		view: RunView{
			RunID:       "run-multitier",
			EvidenceDir: tier2Dir,
			Capability:  workflow.Capability{ID: "bank.balance", Application: BankApplication},
		},
	}
	a.rememberRun(context.Background(), e, binding, "replay", nil, errors.New("selector not found for Balance"))
	close(e.done)
	if !a.background.wait(10 * time.Second) {
		t.Fatal("multi-tier run was not ingested")
	}

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: BankApplication,
		Tenant:      "north",
		MaxPaths:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	seenControls := map[string]bool{}
	for _, p := range res.UIPaths {
		seenControls[p.Name] = true
	}
	if !seenControls["TierOneControl"] || !seenControls["TierTwoControl"] {
		t.Fatalf("expected frames from both earlierTiers and final tier, got %+v", res.UIPaths)
	}

	// Verify repeatable failure quirk was emitted.
	failRes, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: BankApplication,
		Tenant:      "north",
		Query:       "selector_missing bank.balance",
	})
	if err != nil {
		t.Fatal(err)
	}
	foundFailureQuirk := false
	for _, q := range failRes.Quirks {
		if q.Kind == "quirk" && q.Cue == "failure:replay:bank.balance:selector_missing" {
			foundFailureQuirk = true
			break
		}
	}
	if !foundFailureQuirk {
		t.Fatalf("expected structured replay failure quirk, got %+v", failRes.Quirks)
	}

	// Verify canceled runs do not emit failure quirks.
	canceledEntry := &runEntry{
		done:        make(chan struct{}),
		startedAt:   time.Now().UTC(),
		application: BankApplication,
		tenant:      "north",
		view:        RunView{RunID: "run-canceled", Capability: workflow.Capability{ID: "bank.cancel", Application: BankApplication}},
	}
	a.rememberRun(context.Background(), canceledEntry, binding, "discovery", nil, context.Canceled)
	close(canceledEntry.done)
	if !a.background.wait(10 * time.Second) {
		t.Fatal("canceled run was not ingested")
	}
	cancelRes, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: BankApplication,
		Tenant:      "north",
		Query:       "bank.cancel",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range cancelRes.Quirks {
		if q.SourceRunID == "run-canceled" {
			t.Fatalf("canceled run must not emit failure quirk: %+v", q)
		}
	}
}
