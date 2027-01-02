//go:build !windows

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func putApprovedReadOnlyTieredCapability(t *testing.T, a *App, serverURL string) (catalog.Entry, *workflow.Program) {
	t.Helper()
	apiSteps := []map[string]any{
		{"id": "fetch", "kind": "http_request", "effect": "read", "http": map[string]any{"method": "GET", "url": serverURL + "/balance"}, "output": "balance", "output_type": "string"},
		concludeOK(),
	}
	uiSteps := []map[string]any{
		{"id": "read_ui", "kind": "extract", "target": "balance", "effect": "read", "output": "balance", "output_type": "string"},
		concludeOK(),
	}
	doc, err := json.Marshal(map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.read_balance",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Read member balance across tiers",
		"targets": map[string]any{
			"balance": map[string]any{
				"strategies": []map[string]any{{"role": "text_field", "name": "Balance"}},
				"rationale":  "Balance field",
				"stability":  "semantic",
			},
		},
		"outputs":  []map[string]any{{"name": "balance", "type": "string", "description": "Balance"}},
		"outcomes": successOutcomes(),
		"limits":   v2Limits(),
		"steps":    uiSteps,
		"tiers": []map[string]any{
			{"name": "api", "kind": "off_desktop", "steps": apiSteps},
			{"name": "ui", "kind": "ui", "steps": uiSteps},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(doc)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PromoteCatalogInteractive(entry.ID, entry.Revision); err != nil {
		t.Fatal(err)
	}
	return entry, p
}

func TestDiscoverExactReplayMultiTierOffDesktopAndFallback(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var failAPI atomic.Bool
	var apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiHits.Add(1)
		if failAPI.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"balance":"425000"}`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	root, _ := setupV2TestRoot(t, []string{u.Hostname()}, nil, nil)
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	useVerifier(t, a, passingVerifier(t))

	entry, prog := putApprovedReadOnlyTieredCapability(t, a, srv.URL)

	// 1. Happy path: off_desktop tier runs without launching desktop UI.
	var uiCalls atomic.Int32
	a.uiReplayHook = func(e *runEntry, p *workflow.Program) error {
		uiCalls.Add(1)
		e.mu.Lock()
		e.view.State = workflow.State{RunID: e.view.RunID, Phase: workflow.Concluded, Outcome: "ok"}
		e.view.Report = &evidence.Report{SchemaVersion: 1, OK: true, Verdict: "passed"}
		e.mu.Unlock()
		return nil
	}

	id, err := a.Discover(DiscoveryRequest{
		Tenant: "north",
		Task:   "run " + entry.ID,
		Mode:   computer.ModeDrive,
	})
	if err != nil {
		t.Fatalf("Discover off_desktop: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if view.Error != "" || view.ExecutionTier != "api" || view.Report == nil || !view.Report.OK {
		t.Fatalf("off_desktop view: error=%q tier=%q report=%+v", view.Error, view.ExecutionTier, view.Report)
	}
	if apiHits.Load() != 1 || uiCalls.Load() != 0 {
		t.Fatalf("expected api=1 ui=0, got api=%d ui=%d", apiHits.Load(), uiCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "discovered-capability.json")); err != nil {
		t.Fatalf("missing discovered-capability.json: %v", err)
	}
	rawMeta, err := os.ReadFile(filepath.Join(view.EvidenceDir, "discovery.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		CatalogRouted       bool   `json:"catalog_routed"`
		CatalogCapabilityID string `json:"catalog_capability_id"`
		OutcomeBasis        string `json:"outcome_basis"`
		Published           bool   `json:"published"`
	}
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatal(err)
	}
	if !meta.CatalogRouted || meta.CatalogCapabilityID != entry.ID || meta.OutcomeBasis != "observed" || !meta.Published {
		t.Fatalf("unexpected discovery.json: %+v", meta)
	}
	health, err := a.taskMemory.TierHealth("north", prog.Digest())
	if err != nil {
		t.Fatal(err)
	}
	if h := health["api"]; h.Attempts != 1 || h.Successes != 1 {
		t.Fatalf("expected api TierHealth 1/1, got %+v", h)
	}
	if st := a.storedStability(entry.ID, entry.Revision, prog.Digest()); st == nil || st.Runs != 1 || st.SuccessRate != 1 {
		t.Fatalf("expected TaskStability 1 run 1.0, got %+v", st)
	}

	// 2. Fallback path: off_desktop fails safely, falls back to ui tier.
	failAPI.Store(true)
	id2, err := a.Discover(DiscoveryRequest{
		Tenant: "north",
		Task:   "run " + entry.ID,
		Mode:   computer.ModeDrive,
	})
	if err != nil {
		t.Fatalf("Discover fallback: %v", err)
	}
	view2, err := a.Wait(ctx, id2)
	if err != nil {
		t.Fatal(err)
	}
	if view2.Error != "" || view2.ExecutionTier != "ui" || view2.FallbackReason == "" {
		t.Fatalf("fallback view: error=%q tier=%q fallback=%q", view2.Error, view2.ExecutionTier, view2.FallbackReason)
	}
	if uiCalls.Load() != 1 {
		t.Fatalf("expected ui fallback call=1, got %d", uiCalls.Load())
	}
	health2, err := a.taskMemory.TierHealth("north", prog.Digest())
	if err != nil {
		t.Fatal(err)
	}
	if h := health2["api"]; h.Attempts != 2 || h.ConsecutiveFailures != 1 {
		t.Fatalf("expected api TierHealth 2 attempts / 1 consecutive failure, got %+v", h)
	}
	if h := health2["ui"]; h.Attempts != 1 || h.Successes != 1 {
		t.Fatalf("expected ui TierHealth 1/1, got %+v", h)
	}
	if st := a.storedStability(entry.ID, entry.Revision, prog.Digest()); st == nil || st.Runs != 2 {
		t.Fatalf("expected TaskStability 2 runs, got %+v", st)
	}
}

func TestDiscoverExactReplayDesktopHintsAllowlistAndDrift(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	useVerifier(t, a, passingVerifier(t))

	// Register and approve a desktop-only capability with a 2-rung ladder where rung 1 matches.
	raw, err := json.Marshal(workflow.Capability{
		SchemaVersion: 1,
		ID:            "browser.hinted",
		Revision:      "1",
		Application:   "acme-browser",
		Description:   "Read hinted balance",
		Targets: map[string]workflow.Selector{
			"balance": {
				Strategies: []workflow.Selector{
					{Role: "text_field", Name: "Old Balance"},
					{Role: "text_field", Name: "Balance"},
				},
				Rationale: "fallback ladder",
				Stability: "semantic",
			},
		},
		Outputs:  []workflow.OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Balance"}},
		Outcomes: []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Read", Outputs: []string{"balance"}}},
		Steps: []workflow.Step{
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD", Next: "done"},
			{ID: "done", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := a.Catalog().Put(prog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PromoteCatalogInteractive(entry.ID, entry.Revision); err != nil {
		t.Fatal(err)
	}

	binding, err := a.profile("browser-portal")
	if err != nil {
		t.Fatal(err)
	}
	key := hintKeyFor(prog, binding.Profile.Tenant)
	if _, err := a.hints.Record(key, prog, binding.Policy, HintUpdate{
		Verified: true,
		Rungs:    map[string]int{"balance": 1},
	}); err != nil {
		t.Fatal(err)
	}

	id, err := a.Discover(DiscoveryRequest{
		Tenant: "browser-portal",
		Task:   "run browser.hinted",
		PID:    1,
		Mode:   computer.ModeDrive,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if view.Error != "" || view.Report == nil || !view.Report.OK {
		t.Fatalf("hinted exact replay failed: error=%q report=%+v", view.Error, view.Report)
	}

	// Verify run-hints.json was sealed into bundle.json.
	bundleRaw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bundle evidence.Bundle
	if err := json.Unmarshal(bundleRaw, &bundle); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(bundle.Artifacts, func(a evidence.Artifact) bool { return a.Path == "run-hints.json" }) {
		t.Fatalf("bundle missing run-hints.json artifact: %+v", bundle.Artifacts)
	}

	// Verify HintStore and TaskStability were updated.
	hintEntry, _, exists, err := a.hints.Load(key)
	if err != nil || !exists {
		t.Fatalf("hints.Load: exists=%v err=%v", exists, err)
	}
	if got := hintEntry.Targets["balance"].RungSuccesses[1]; got < 2 {
		t.Fatalf("expected balance rung 1 successes >= 2, got %d", got)
	}
	if st := a.storedStability(entry.ID, entry.Revision, prog.Digest()); st == nil || st.Runs != 1 {
		t.Fatalf("expected TaskStability 1 run, got %+v", st)
	}

	// Verify drift detection triggers stopOnDrift + rememberDrift.
	t.Run("drift", func(t *testing.T) {
		t.Setenv("JARVIS_DIAGNOSTIC_NO_TARGET", "1")
		da, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
		useVerifier(t, da, passingVerifier(t))
		driftLimits := workflow.DefaultLimits()
		driftLimits.ObservationAttempts = 1
		driftRaw, err := json.Marshal(workflow.Capability{
			SchemaVersion: 1,
			ID:            "browser.drifted",
			Revision:      "1",
			Application:   "acme-browser",
			Description:   "Read missing control",
			Targets: map[string]workflow.Selector{
				"missing": {
					Strategies: []workflow.Selector{{Role: "text_field", Name: "Does Not Exist"}},
					Rationale:  "missing field",
					Stability:  "semantic",
				},
			},
			Outputs:  []workflow.OutputDecl{{Name: "balance", Type: "string", Description: "Missing"}},
			Outcomes: []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Read", Outputs: []string{"balance"}}},
			Steps: []workflow.Step{
				{ID: "read_missing", Kind: "extract", Target: "missing", Effect: "read", Output: "balance", OutputType: "string", Next: "done"},
				{ID: "done", Kind: "conclude", Outcome: "success"},
			},
			Limits: driftLimits,
		})
		if err != nil {
			t.Fatal(err)
		}
		driftProg, err := workflow.Compile(driftRaw)
		if err != nil {
			t.Fatal(err)
		}
		driftEntry, err := da.Catalog().Put(driftProg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := da.PromoteCatalogInteractive(driftEntry.ID, driftEntry.Revision); err != nil {
			t.Fatal(err)
		}
		driftID, err := da.Discover(DiscoveryRequest{
			Tenant: "browser-portal",
			Task:   "run browser.drifted",
			PID:    1,
			Mode:   computer.ModeDrive,
		})
		if err != nil {
			t.Fatal(err)
		}
		driftView, err := da.Wait(ctx, driftID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(driftView.Error, "next discovery of this task asks the planner") {
			t.Fatalf("expected drift message, got error=%q phase=%s reason=%q records=%d", driftView.Error, driftView.State.Phase, driftView.State.Reason, len(driftView.Records))
		}
		if drifted, err := da.taskMemory.Drifted("browser-portal", driftEntry); err != nil || !drifted {
			t.Fatalf("expected taskMemory.Drifted=true, got %v (err=%v)", drifted, err)
		}
	})
}

func TestDiscoverUnattendedFailsClosedOnCorruptedHints(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	t.Run("exact_route", func(t *testing.T) {
		a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
		useVerifier(t, a, passingVerifier(t))
		entry := approvedBalance(t, a)
		prog, err := a.Compile(entry.Path)
		if err != nil {
			t.Fatal(err)
		}
		key := hintKeyFor(prog, "browser-portal")
		if err := writeAtomic(a.hints.pathFor(key), []byte(`{"corrupted": true`)); err != nil {
			t.Fatal(err)
		}

		id, err := a.DiscoverWithOperator(DiscoveryRequest{
			Tenant: "browser-portal",
			Task:   "run browser.known",
			PID:    1,
			Mode:   computer.ModeDrive,
		}, OperatorAgent)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		view, err := a.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Error == "" || !strings.Contains(view.Error, ErrHintsCorrupted.Error()) {
			t.Fatalf("expected corrupted hints error in unattended discovery, got %q", view.Error)
		}
	})

	t.Run("capability_invoke", func(t *testing.T) {
		root := t.TempDir()
		store := NewHintStore(root)
		prog := testHintProgram(t)
		key := hintKeyFor(prog, "north")
		if err := writeAtomic(store.pathFor(key), []byte(`not json`)); err != nil {
			t.Fatal(err)
		}
		a, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		binding := tenantBinding{
			Profile: Profile{Tenant: "north", Application: "jarvis-bank"},
			Policy:  hintBankPolicy(),
		}
		cancelled := false
		exec := &discoveryExecutor{
			binding:    binding,
			unattended: true,
			mode:       computer.ModeDrive,
			clean:      func(s string) string { return s },
			cancel:     func() { cancelled = true },
			entry:      &runEntry{operator: OperatorAgent},
			targets:    map[string]workflow.Selector{},
			find: func(id, revision string) (catalogRouteMatch, error) {
				return catalogRouteMatch{
					admittedCapability: admittedCapability{
						Entry:   catalog.Entry{ID: "mem-balance", Revision: "1"},
						Program: prog,
						Binding: binding,
					},
				}, nil
			},
			loadHints: func(matched catalogRouteMatch) (*computer.RuntimeHints, error) {
				return a.runHints(&runEntry{operator: OperatorAgent}, hintKeyFor(matched.Program, matched.Binding.Profile.Tenant), matched.Program, matched.Binding.Policy, false, StartRequest{PID: 1})
			},
		}
		res := exec.invoke(context.Background(), capabilityInvokeArgs{ID: "mem-balance"})
		if !res.IsError || !strings.Contains(res.Text, ErrHintsCorrupted.Error()) {
			t.Fatalf("expected corrupted hints error, got %+v", res)
		}
		if !cancelled || exec.stopErr == nil {
			t.Fatalf("expected fail-closed stopErr and cancel, got cancelled=%v stopErr=%v", cancelled, exec.stopErr)
		}
	})
}

func TestCapabilityInvokeLoadsRemappedHintsPassesAllowlistAndRecordsBack(t *testing.T) {
	root := t.TempDir()
	store := NewHintStore(root)
	prog := testHintProgram(t)
	policy := hintBankPolicy()
	binding := tenantBinding{
		Profile: Profile{Tenant: "north", Application: "jarvis-bank"},
		Policy:  policy,
	}
	key := hintKeyFor(prog, "north")

	// Seed hints for rung 1 and a learned recovery so BuildHints produces both TargetOrder and AutoRecoveries.
	if _, err := store.Record(key, prog, policy, HintUpdate{
		Verified:     true,
		SettleMillis: 400,
		Rungs:        map[string]int{"balance_field": 1},
		Recoveries: []RecoveryCandidate{{
			Source:       "human",
			BlockingName: "Maintenance Notice",
			BlockingRole: "dialog",
			ActionKind:   "press",
			Target:       PolicySelector{Role: "button", Name: "Dismiss"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	val := "$1250.00"
	win := testHintWindow()
	obs := computer.Observation{
		ID:         "obs-1",
		Epoch:      1,
		Complete:   true,
		Surface:    computer.OSWindowSurface(win),
		Screenshot: testHintScreenshot(t),
		Nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Live Balance", Value: &val, Enabled: true, Handle: computer.OSPathHandle(0, 2, 1)},
		},
	}
	desktop := &hintTestDesktop{
		observeFn: func(_ int) (computer.Observation, error) { return obs, nil },
	}

	var recorded []computer.Record
	entry := &runEntry{
		startedAt: time.Now(),
		view: RunView{
			RunID:             "run-invoke",
			DiscoveryProgress: &DiscoveryProgress{},
		},
	}
	exec := &discoveryExecutor{
		desktop: desktop,
		session: computer.Session{ID: "sess-1", RunID: "run-invoke", Epoch: 1, Window: win},
		privacy: computer.PrivacyPolicy{},
		binding: binding,
		mode:    computer.ModeDrive,
		clocks:  &discoveryClocks{},
		clean:   func(s string) string { return s },
		entry:   entry,
		cancel:  func() {},
		record: func(r computer.Record) error {
			recorded = append(recorded, r)
			return nil
		},
		frameGate: newLumaFrameGate(),
		targets:   map[string]workflow.Selector{},
		actions:   2, // reuse prefix will be reuse_03_
		find: func(id, revision string) (catalogRouteMatch, error) {
			return catalogRouteMatch{
				admittedCapability: admittedCapability{
					Entry:   catalog.Entry{ID: "mem-balance", Revision: "1"},
					Program: prog,
					Binding: binding,
				},
			}, nil
		},
		loadHints: func(matched catalogRouteMatch) (*computer.RuntimeHints, error) {
			e, d, _, err := store.Load(hintKeyFor(matched.Program, matched.Binding.Profile.Tenant))
			if err != nil {
				return nil, err
			}
			e.Settle = SettleStats{}
			return BuildHints(e, d, matched.Program, matched.Binding.Policy), nil
		},
		recordHints: func(matched catalogRouteMatch, update HintUpdate) {
			_, _ = store.Record(hintKeyFor(matched.Program, matched.Binding.Profile.Tenant), matched.Program, matched.Binding.Policy, update)
		},
	}

	res := exec.invoke(context.Background(), capabilityInvokeArgs{ID: "mem-balance"})
	if res.IsError {
		t.Fatalf("capability_invoke failed: %+v", res)
	}

	// Verify the remapped hint order [1, 0] was applied by computer.StartRun on target reuse_03_balance_field.
	sawReordered := false
	for _, r := range recorded {
		if r.Kind == "observation" && r.Target == "reuse_03_balance_field" && slices.Equal(r.LadderOrder, []int{1, 0}) {
			sawReordered = true
		}
	}
	if !sawReordered {
		t.Fatalf("expected computer.StartRun to receive remapped TargetOrder [1, 0] for reuse_03_balance_field; records=%+v", recorded)
	}

	// Verify learned rung and native path were stripped and recorded under the original target key,
	// without adding a new settle sample (SettleMillis: 0).
	updated, _, exists, err := store.Load(key)
	if err != nil || !exists {
		t.Fatalf("store.Load: exists=%v err=%v", exists, err)
	}
	if _, leaked := updated.Targets["reuse_03_balance_field"]; leaked {
		t.Fatalf("prefixed target leaked into HintStore: %+v", updated.Targets)
	}
	th := updated.Targets["balance_field"]
	if th.RungSuccesses[1] != 2 {
		t.Fatalf("expected balance_field rung 1 successes=2, got %+v", th.RungSuccesses)
	}
	if !slices.Equal(th.NativePaths[1], []uint32{0, 2, 1}) {
		t.Fatalf("expected NativePaths[1]=[0 2 1], got %+v", th.NativePaths)
	}
	if len(updated.Settle.SamplesMillis) != 1 || updated.Settle.SamplesMillis[0] != 400 {
		t.Fatalf("expected SettleMillis: 0 to leave settle samples unchanged, got %+v", updated.Settle.SamplesMillis)
	}

	// Dry-run capability_invoke must not mutate HintStore.
	exec.mode = computer.ModeDryRun
	exec.entry.view.EvidenceDir = t.TempDir()
	dryRes := exec.invoke(context.Background(), capabilityInvokeArgs{ID: "mem-balance"})
	if dryRes.IsError {
		t.Fatalf("dry-run capability_invoke failed: %+v", dryRes)
	}
	afterDry, _, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if afterDry.Targets["balance_field"].RungSuccesses[1] != 2 {
		t.Fatalf("dry-run mutated HintStore: %+v", afterDry.Targets["balance_field"])
	}
}
