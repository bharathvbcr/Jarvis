package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestDiscoveryTelemetryUpdatesRunViewAcrossFixtureLoop(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	provider, _, err := newDiscoveryLLMProvider(DiscoveryProviderFixture, "", nil, ledger)
	if err != nil {
		t.Fatal(err)
	}

	e := &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		view: RunView{
			RunID:   "disc-1",
			State:   workflow.State{Phase: "discovering"},
			Records: []computer.Record{},
			DiscoveryProgress: &DiscoveryProgress{
				MaxModelSteps: discoveryMaxModelSteps,
				MaxActions:    discoveryMaxActions,
				Budget:        discoveryBudgetSummary(budget.Snapshot{}),
			},
		},
	}
	close(e.done)
	a.mu.Lock()
	a.runs["disc-1"] = e
	a.mu.Unlock()

	b := bus.New()
	log := session.NewLog()
	if err := attachDiscoveryTelemetry(b, log, ledger, e); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(b)

	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	targets := map[string]workflow.Selector{}
	steps := []workflow.Step{}
	actions := 0
	seenActiveTools := map[string]bool{}
	seenSteps := 0

	register := func(name, schema string, fn tools.Handler) {
		t.Helper()
		if err := registry.Register(tools.Tool{Schema: llm.ToolSchema{Name: name, Description: name, InputSchema: json.RawMessage(schema)}, Handler: fn, Group: tools.GroupCore}); err != nil {
			t.Fatal(err)
		}
	}
	observeLive := func(expectedTool string) {
		v, err := a.Get("disc-1")
		if err != nil {
			t.Fatalf("Get during %s: %v", expectedTool, err)
		}
		if v.DiscoveryProgress == nil {
			t.Fatalf("DiscoveryProgress nil during %s", expectedTool)
		}
		if v.DiscoveryProgress.ActiveTool != expectedTool {
			t.Fatalf("ActiveTool = %q, want %q", v.DiscoveryProgress.ActiveTool, expectedTool)
		}
		if v.DiscoveryProgress.MaxModelSteps != 40 || v.DiscoveryProgress.MaxActions != 40 {
			t.Fatalf("unexpected caps: %+v", v.DiscoveryProgress)
		}
		if v.DiscoveryProgress.Budget.SoftCapNanoUSD != campaignLedgerSoftCap {
			t.Fatalf("soft cap = %d, want %d", v.DiscoveryProgress.Budget.SoftCapNanoUSD, campaignLedgerSoftCap)
		}
		if v.DiscoveryProgress.ModelSteps > seenSteps {
			seenSteps = v.DiscoveryProgress.ModelSteps
		}
		seenActiveTools[expectedTool] = true
	}

	register("desktop_observe", `{"type":"object","properties":{},"additionalProperties":false}`, func(context.Context, tools.Call) tools.Result {
		observeLive("desktop_observe")
		return tools.Result{Text: `{"fixture":"observe"}`}
	})
	register("desktop_step", desktopStepSchema, func(_ context.Context, call tools.Call) tools.Result {
		observeLive("desktop_step")
		var args discoveryStepArgs
		if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		actions++
		e.mu.Lock()
		e.view.DiscoveryProgress.DesktopActions = actions
		e.mu.Unlock()
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		id := "step_" + string(rune('0'+actions))
		target := "target_" + string(rune('0'+actions))
		step, err := discoveryStepFromArgs(id, target, args, inputs)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		targets[target] = ladder
		steps = append(steps, step)
		return tools.Result{Text: `{"fixture":"step"}`}
	})
	register("capability_publish", capabilityPublishSchema, func(_ context.Context, call tools.Call) tools.Result {
		observeLive("capability_publish")
		var args discoveryPublishArgs
		if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		if _, err := assemblePublishedCapability("jarvis-bank", args, params, targets, steps); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		return tools.Result{Text: `{"published":true}`}
	})

	loop, err := agent.NewLoop(agent.Config{
		Provider: provider, Model: DiscoveryModel, SystemPrompt: discoverySystemPrompt(DiscoveryPromptRevision),
		MaxSteps: discoveryMaxModelSteps, MaxTokens: 8192, AssertInvariant: true,
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := loop.Run(context.Background(), llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "publish balance\nAvailable input references: member_id"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, toolName := range []string{"desktop_observe", "desktop_step", "capability_publish"} {
		if !seenActiveTools[toolName] {
			t.Fatalf("never observed ActiveTool=%q during loop", toolName)
		}
	}
	if seenSteps < 2 {
		t.Fatalf("expected multiple model steps, saw %d", seenSteps)
	}

	v, err := a.Get("disc-1")
	if err != nil {
		t.Fatal(err)
	}
	p := v.DiscoveryProgress
	if p == nil {
		t.Fatal("DiscoveryProgress missing after loop")
	}
	if p.ModelSteps != outcome.Steps {
		t.Fatalf("ModelSteps = %d, want %d", p.ModelSteps, outcome.Steps)
	}
	if p.DesktopActions != actions || actions == 0 {
		t.Fatalf("DesktopActions = %d, want %d (>0)", p.DesktopActions, actions)
	}
	if p.ActiveTool != "" {
		t.Fatalf("ActiveTool = %q after loop, want empty", p.ActiveTool)
	}
	if p.LastTool != "capability_publish" || p.LastToolStatus != "ok" {
		t.Fatalf("LastTool=%q status=%q, want capability_publish/ok", p.LastTool, p.LastToolStatus)
	}
	if p.Usage != discoveryUsageFromLLM(outcome.Usage) {
		t.Fatalf("Usage = %+v, want %+v", p.Usage, discoveryUsageFromLLM(outcome.Usage))
	}
}

func TestDiscoveryTelemetryRecordsToolErrorStatus(t *testing.T) {
	b := bus.New()
	e := &runEntry{
		startedAt: time.Now().UTC(),
		view: RunView{
			DiscoveryProgress: &DiscoveryProgress{MaxModelSteps: discoveryMaxModelSteps, MaxActions: discoveryMaxActions},
		},
	}
	if err := attachDiscoveryTelemetry(b, nil, nil, e); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(b)
	if err := registry.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "failing_tool", Description: "fails", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "boom", IsError: true} },
		Group:   tools.GroupCore,
	}); err != nil {
		t.Fatal(err)
	}
	res := registry.Run(context.Background(), tools.Call{Name: "failing_tool", Arguments: json.RawMessage(`{}`)})
	if !res.IsError {
		t.Fatal("expected error result")
	}
	if e.view.DiscoveryProgress.LastTool != "failing_tool" || e.view.DiscoveryProgress.LastToolStatus != "error" {
		t.Fatalf("got LastTool=%q status=%q, want failing_tool/error", e.view.DiscoveryProgress.LastTool, e.view.DiscoveryProgress.LastToolStatus)
	}
}

func TestRefreshDiscoveryBudgetBoundsWaitOnCancelledContext(t *testing.T) {
	root := t.TempDir()
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	if _, ok := refreshDiscoveryBudget(ctx, ledger); ok {
		t.Fatal("cancelled context returned ok=true")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("refreshDiscoveryBudget took %s on cancelled context", time.Since(start))
	}
}

func TestInspectCampaignBudgetHandlesMissingAndPopulatedLedgers(t *testing.T) {
	// 1. Missing .local directory returns zeroed snapshot with $25 soft cap and does not create .local.
	freshRoot := t.TempDir()
	report, err := InspectCampaignBudget(t.Context(), freshRoot)
	if err != nil {
		t.Fatalf("InspectCampaignBudget on fresh root: %v", err)
	}
	if report.Exists {
		t.Fatal("expected Exists=false when ledger file is absent")
	}
	if report.SoftCapNanoUSD != 25_000_000_000 || report.RemainingNanoUSD != 25_000_000_000 {
		t.Fatalf("unexpected cap/remaining: %+v", report)
	}
	if report.CommittedNanoUSD != 0 || report.InFlightNanoUSD != 0 {
		t.Fatalf("expected zero spend on fresh root: %+v", report)
	}
	if report.SoftCapUSD != "$25.00" || report.RemainingUSD != "$25.00" || report.CommittedUSD != "$0.00" {
		t.Fatalf("unexpected formatted USD totals: %+v", report)
	}
	if report.PriceRevision != campaignPriceRevision {
		t.Fatalf("PriceRevision = %q, want %q", report.PriceRevision, campaignPriceRevision)
	}
	if _, err := os.Stat(filepath.Join(freshRoot, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("InspectCampaignBudget created .local directory: stat err=%v", err)
	}

	// 2. Populated ledger reports spent, retained, in-flight, committed, and remaining accurately.
	populatedRoot := t.TempDir()
	ledgerPath := campaignLedgerPath(populatedRoot)
	if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	snap := budget.Snapshot{
		SchemaVersion:    2,
		SpentNanoUSD:     1_500_000_000, // $1.50
		RetainedNanoUSD:  500_000_000,   // $0.50
		Settled:          3,
		RetainedAttempts: 1,
		RefusedAttempts:  2,
		Overruns:         0,
		NextID:           10,
		InFlight: []budget.Attempt{
			{ID: 9, Model: DiscoveryModel, State: "reserved", ReservedNanoUSD: 250_000_000, PID: 12345, StartedUnix: 1700000000},
		},
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledgerPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = InspectCampaignBudget(t.Context(), populatedRoot)
	if err != nil {
		t.Fatalf("InspectCampaignBudget on populated ledger: %v", err)
	}
	if !report.Exists {
		t.Fatal("expected Exists=true for populated ledger")
	}
	wantCommitted := int64(2_250_000_000)
	wantRemaining := int64(campaignLedgerSoftCap - wantCommitted)
	if report.CommittedNanoUSD != wantCommitted || report.InFlightNanoUSD != 250_000_000 || report.RemainingNanoUSD != wantRemaining {
		t.Fatalf("unexpected totals: %+v", report)
	}
	if report.CommittedUSD != "$2.25" || report.InFlightUSD != "$0.25" || report.RemainingUSD != "$22.75" {
		t.Fatalf("unexpected formatted USD: %+v", report)
	}
	if report.SettledAttempts != 3 || report.RetainedAttempts != 1 || report.RefusedAttempts != 2 || report.InFlightAttempts != 1 {
		t.Fatalf("unexpected attempt counts: %+v", report)
	}

	// 3. Cancelled context fails cleanly.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InspectCampaignBudget(cancelled, freshRoot); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestBudgetGetHostOpIsAdmittedAndServed(t *testing.T) {
	a, _ := agentApp(t)
	wantCode(t, a.AdmitAgent("jarvis.budget.get", json.RawMessage(`{}`), true, AgentModeDefault), "")

	var in, out bytes.Buffer
	for _, req := range []serve.Request{
		{ID: "hello", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1}`)},
		{ID: "budget", Op: "jarvis.budget.get", Params: json.RawMessage(`{}`)},
	} {
		if err := json.NewEncoder(&in).Encode(req); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a}}).Serve(ctx, &in); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var got CampaignBudget
	helloOK := false
	found := false
	for {
		var resp serve.Response
		if err := dec.Decode(&resp); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if resp.ID == "hello" {
			if !resp.OK {
				t.Fatalf("hello failed: %+v", resp.Error)
			}
			helloOK = true
			continue
		}
		if resp.ID != "budget" {
			continue
		}
		if !resp.OK {
			t.Fatalf("jarvis.budget.get failed: %+v", resp.Error)
		}
		if err := json.Unmarshal(resp.Result, &got); err != nil {
			t.Fatal(err)
		}
		found = true
	}
	if !helloOK {
		t.Fatal("missing response for hello")
	}
	if !found {
		t.Fatal("missing response for jarvis.budget.get")
	}
	if got.SoftCapNanoUSD != 25_000_000_000 || got.RemainingNanoUSD != 25_000_000_000 || got.PriceRevision != campaignPriceRevision {
		t.Fatalf("unexpected budget response: %+v", got)
	}
}
