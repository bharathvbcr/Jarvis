package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestDiscoveryTelemetryFixtureLoopRecordsOrderedTimelineAndJournal(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	root := t.TempDir()
	evidenceDir := filepath.Join(root, "evidence", "private", "disc-1")
	if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	provider, _, err := newDiscoveryLLMProvider(DiscoveryProviderFixture, "", nil, ledger)
	if err != nil {
		t.Fatal(err)
	}

	journal, err := openDesktopJournal(evidenceDir)
	if err != nil {
		t.Fatal(err)
	}
	timelineFile, err := openDiscoveryTimeline(evidenceDir)
	if err != nil {
		_ = journal.file.Close()
		t.Fatal(err)
	}
	writer := &discoveryWriter{journal: journal, timelineFile: timelineFile}

	a, err := New(t.Context(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	e := &runEntry{
		view: RunView{
			RunID:           "disc-1",
			EvidenceDir:     evidenceDir,
			Records:         []computer.Record{},
			DiscoveryEvents: []DiscoveryEvent{},
		},
	}
	a.runs["disc-1"] = e

	b := bus.New()
	log := session.NewLog()
	registry := tools.NewRegistry(b)
	var actionCount atomic.Int64
	telemetry, err := attachDiscoveryTelemetry(b, writer, e, ledger, func(s string) string { return s }, func() int {
		return int(actionCount.Load())
	})
	if err != nil {
		t.Fatal(err)
	}

	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	targets := map[string]workflow.Selector{}
	steps := []workflow.Step{}
	register := func(name, schema string, fn tools.Handler) {
		t.Helper()
		if err := registry.Register(tools.Tool{Schema: llm.ToolSchema{Name: name, Description: name, InputSchema: json.RawMessage(schema)}, Handler: fn, Group: tools.GroupCore}); err != nil {
			t.Fatal(err)
		}
	}
	register("desktop_observe", `{"type":"object","properties":{},"additionalProperties":false}`, func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: `{"fixture":"observe"}`}
	})
	register("desktop_step", desktopStepSchema, func(_ context.Context, call tools.Call) tools.Result {
		var args discoveryStepArgs
		if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		n := actionCount.Add(1)
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		id := fmt.Sprintf("step_%02d", n)
		target := fmt.Sprintf("target_%02d", n)
		step, err := discoveryStepFromArgs(id, target, args, inputs)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		targets[target] = ladder
		steps = append(steps, step)
		return tools.Result{Text: `{"fixture":"step"}`}
	})
	register("capability_publish", capabilityPublishSchema, func(_ context.Context, call tools.Call) tools.Result {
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
		Provider:        provider,
		Model:           DiscoveryModel,
		SystemPrompt:    discoverySystemPrompt(DiscoveryPromptRevision),
		MaxSteps:        DiscoveryMaxSteps,
		MaxTokens:       8192,
		AssertInvariant: true,
		Price: func(u llm.Usage) (int64, error) {
			return telemetry.priceStep(t.Context(), u)
		},
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loop.Run(t.Context(), llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "publish balance\nAvailable input references: member_id"}}}); err != nil {
		t.Fatal(err)
	}
	if err := writer.finish("disc-1"); err != nil {
		t.Fatal(err)
	}

	// Verify discovery-timeline.jsonl has ordered events matching RunView.
	f, err := os.Open(filepath.Join(evidenceDir, "discovery-timeline.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var persisted []DiscoveryEvent
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev DiscoveryEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad timeline JSONL line: %v", err)
		}
		persisted = append(persisted, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(persisted) < 10 {
		t.Fatalf("expected rich discovery timeline, got %d events", len(persisted))
	}
	kinds := map[string]int{}
	for i, ev := range persisted {
		if ev.Sequence != uint64(i+1) {
			t.Fatalf("event[%d].Sequence = %d, want %d", i, ev.Sequence, i+1)
		}
		if ev.Timestamp == "" {
			t.Fatalf("event[%d] missing timestamp", i)
		}
		kinds[ev.Kind]++
	}
	for _, want := range []string{"step_started", "tools_dispatching", "tool_started", "tool_finished", "budget"} {
		if kinds[want] == 0 {
			t.Fatalf("missing event kind %q in timeline (got %+v)", want, kinds)
		}
	}

	// Verify GetSinceCursors incremental polling & bounds.
	full, err := a.Get("disc-1")
	if err != nil {
		t.Fatal(err)
	}
	if full.TotalDiscoveryEvents != len(persisted) || len(full.DiscoveryEvents) != len(persisted) {
		t.Fatalf("Get returned %d/%d discovery events, want %d", len(full.DiscoveryEvents), full.TotalDiscoveryEvents, len(persisted))
	}
	half := len(persisted) / 2
	tail, err := a.GetSinceCursors("disc-1", 0, half)
	if err != nil {
		t.Fatal(err)
	}
	if tail.TotalDiscoveryEvents != len(persisted) || len(tail.DiscoveryEvents) != len(persisted)-half {
		t.Fatalf("GetSinceCursors(%d) returned %d events (total %d)", half, len(tail.DiscoveryEvents), tail.TotalDiscoveryEvents)
	}
	if tail.DiscoveryEvents[0].Sequence != uint64(half+1) {
		t.Fatalf("first tail sequence = %d, want %d", tail.DiscoveryEvents[0].Sequence, half+1)
	}
	for _, bad := range []int{-1, len(persisted) + 1} {
		if _, err := a.GetSinceCursors("disc-1", 0, bad); !errors.Is(err, errDiscoveryCursor) {
			t.Fatalf("GetSinceCursors(%d) err = %v, want errDiscoveryCursor", bad, err)
		}
	}

	// Verify jarvis.discovery.get over serve.Router honors cursor_discovery.
	resp := callServeOp(t, a, "jarvis.discovery.get", fmt.Sprintf(`{"run_id":"disc-1","cursor_discovery":%d}`, half))
	if !resp.OK {
		t.Fatalf("jarvis.discovery.get failed: %+v", resp.Error)
	}
	var servedView RunView
	if err := json.Unmarshal(resp.Result, &servedView); err != nil {
		t.Fatal(err)
	}
	if len(servedView.DiscoveryEvents) != len(persisted)-half || servedView.TotalDiscoveryEvents != len(persisted) {
		t.Fatalf("jarvis.discovery.get cursor_discovery=%d returned %d/%d events", half, len(servedView.DiscoveryEvents), servedView.TotalDiscoveryEvents)
	}

	// Verify desktop-artifacts.json only binds events.jsonl, not discovery-timeline.jsonl.
	manifestRaw, err := os.ReadFile(filepath.Join(evidenceDir, "desktop-artifacts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifestRaw), "discovery-timeline.jsonl") {
		t.Fatalf("desktop-artifacts.json must not include discovery-timeline.jsonl: %s", manifestRaw)
	}
}

func TestDiscoveryTelemetryScrubsSensitiveValues(t *testing.T) {
	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	timelineFile, err := openDiscoveryTimeline(dir)
	if err != nil {
		_ = journal.file.Close()
		t.Fatal(err)
	}
	writer := &discoveryWriter{journal: journal, timelineFile: timelineFile}
	e := &runEntry{view: RunView{RunID: "scrub-1", EvidenceDir: dir, DiscoveryEvents: []DiscoveryEvent{}}}
	b := bus.New()
	registry := tools.NewRegistry(b)

	secret := "AIza-SUPER-SECRET-KEY-99999"
	clean := func(s string) string {
		return strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	if _, err := attachDiscoveryTelemetry(b, writer, e, nil, clean, nil); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "desktop_step", Description: "step", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "failed with key " + secret, IsError: true}
		},
		Group: tools.GroupCore,
	}); err != nil {
		t.Fatal(err)
	}

	_ = registry.Run(t.Context(), tools.Call{
		ID:        "call-1",
		Name:      "desktop_step",
		Arguments: json.RawMessage(`{"kind":"set_value","name":"` + secret + `"}`),
	})
	if err := writer.finish("scrub-1"); err != nil {
		t.Fatal(err)
	}

	for _, ev := range e.view.DiscoveryEvents {
		if strings.Contains(ev.Detail, secret) || strings.Contains(ev.Tool, secret) {
			t.Fatalf("secret leaked into DiscoveryEvent: %+v", ev)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "discovery-timeline.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret leaked into discovery-timeline.jsonl: %s", raw)
	}
	if !strings.Contains(string(raw), "[REDACTED]") {
		t.Fatalf("expected scrubbed marker in discovery-timeline.jsonl: %s", raw)
	}
}

func TestBudgetReportAndServeOp(t *testing.T) {
	root := t.TempDir()
	a, err := New(t.Context(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Fresh workspace with no ledger file yet reports $0 spent and full $25 cap.
	report, err := a.Budget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if report.LimitNanoUSD != campaignLedgerSoftCap || report.CommittedNanoUSD != 0 || report.InFlightNanoUSD != 0 || report.RemainingNanoUSD != campaignLedgerSoftCap {
		t.Fatalf("fresh budget report = %+v", report)
	}
	if report.LimitUSD != budget.USD(campaignLedgerSoftCap) || report.RemainingUSD != budget.USD(campaignLedgerSoftCap) {
		t.Fatalf("fresh budget USD strings = %+v", report)
	}

	// Write a populated campaign ledger snapshot and verify jarvis.budget.get.
	ledgerPath := campaignLedgerPath(root)
	if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	snap := budget.Snapshot{
		SchemaVersion:   2,
		SpentNanoUSD:    1_500_000_000, // $1.50
		RetainedNanoUSD: 500_000_000,   // $0.50
		Settled:         3,
		NextID:          5,
		InFlight: []budget.Attempt{
			{ID: 4, Model: DiscoveryModel, State: "reserved", ReservedNanoUSD: 250_000_000}, // $0.25
		},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledgerPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	resp := callServeOp(t, a, "jarvis.budget.get", `{}`)
	if !resp.OK {
		t.Fatalf("jarvis.budget.get failed: %+v", resp.Error)
	}
	var got BudgetReport
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	wantCommitted := int64(2_250_000_000)
	wantInFlight := int64(250_000_000)
	wantRemaining := int64(campaignLedgerSoftCap) - wantCommitted
	if got.CommittedNanoUSD != wantCommitted || got.InFlightNanoUSD != wantInFlight || got.RemainingNanoUSD != wantRemaining {
		t.Fatalf("budget report = %+v, want committed=%d in_flight=%d remaining=%d", got, wantCommitted, wantInFlight, wantRemaining)
	}
	if got.CommittedUSD != budget.USD(wantCommitted) || got.InFlightUSD != budget.USD(wantInFlight) || got.RemainingUSD != budget.USD(wantRemaining) {
		t.Fatalf("budget USD formatting mismatch: %+v", got)
	}
}

func callServeOp(t *testing.T, a *App, op, paramsJSON string) serve.Response {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer send.Close()
	defer output.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	go func() { _ = server.Serve(ctx, input); _ = receive.Close() }()
	go func() {
		enc := json.NewEncoder(send)
		_ = enc.Encode(serve.Request{ID: "h", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1}`)})
		_ = enc.Encode(serve.Request{ID: "q", Op: op, Params: json.RawMessage(paramsJSON)})
	}()
	replies := make(chan serve.Response, 2)
	go func() {
		dec := json.NewDecoder(output)
		for i := 0; i < 2; i++ {
			var r serve.Response
			if dec.Decode(&r) != nil {
				return
			}
			replies <- r
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case r := <-replies:
			if r.ID == "q" {
				return r
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s response", op)
		}
	}
	t.Fatalf("no response for %s", op)
	return serve.Response{}
}
