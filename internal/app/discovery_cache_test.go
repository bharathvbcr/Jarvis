package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/axdiff"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type recordingProvider struct {
	mu       sync.Mutex
	requests []llm.Request
	turns    []llm.Response
}

func (p *recordingProvider) Name() string { return "gemini" }

func (p *recordingProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          "gemini",
		Model:             model,
		ContextWindow:     1_048_576,
		MaxOutputTokens:   65_536,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
	}, true
}

func (p *recordingProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	idx := len(p.requests)
	p.requests = append(p.requests, req)
	var resp llm.Response
	if idx < len(p.turns) {
		resp = p.turns[idx]
	} else {
		resp = llm.Response{
			StopReason: llm.StopEndTurn,
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
		}
	}
	p.mu.Unlock()
	return &staticStream{resp: resp}, nil
}

func TestDiscoveryPrefixStabilityAndAXDeltasAcrossTurns(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	if err := attachDiscoveryCacheHints(b, "north", "bank-demo", computer.ModeDrive); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(b)

	axEncoder := axdiff.NewEncoder()
	str := func(s string) *string { return &s }
	turnObs := []computer.Observation{
		{
			ID:               "obs-1",
			Epoch:            1,
			CapturedAtMillis: 1001,
			TreeAtMillis:     1002,
			Complete:         true,
			Surface:          computer.OSWindowSurface(computer.Window{Title: "North Bank", ProcessIdentity: "jarvis-bank"}),
			Nodes: []computer.Node{
				{ID: "n1", Role: "text_field", Name: "Member ID", Value: str(""), Enabled: true, Editable: true, Actions: []string{"set_value"}},
				{ID: "n2", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}},
				{ID: "n3", Role: "text_field", Name: "Status", Value: str("Ready"), Enabled: true},
				{ID: "n4", Role: "text_field", Name: "Balance", Value: str("$0.00"), Enabled: true},
				{ID: "n5", Role: "static_text", Name: "North Bank", Enabled: true},
				{ID: "n6", Role: "static_text", Name: "North Bank", Enabled: true},
			},
		},
		{
			ID:               "obs-2",
			Epoch:            2,
			CapturedAtMillis: 2001,
			TreeAtMillis:     2002,
			Complete:         true,
			Surface:          computer.OSWindowSurface(computer.Window{Title: "North Bank", ProcessIdentity: "jarvis-bank"}),
			Nodes: []computer.Node{
				{ID: "n1", Role: "text_field", Name: "Member ID", Value: str("M-1001"), Enabled: true, Editable: true, Actions: []string{"set_value"}},
				{ID: "n2", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}},
				{ID: "n3", Role: "text_field", Name: "Status", Value: str("Ready"), Enabled: true},
				{ID: "n4", Role: "text_field", Name: "Balance", Value: str("$0.00"), Enabled: true},
				{ID: "n5", Role: "static_text", Name: "North Bank", Enabled: true},
			},
		},
		{
			ID:               "obs-3",
			Epoch:            3,
			CapturedAtMillis: 3001,
			TreeAtMillis:     3002,
			Complete:         true,
			Surface:          computer.OSWindowSurface(computer.Window{Title: "North Bank", ProcessIdentity: "jarvis-bank"}),
			Nodes: []computer.Node{
				{ID: "n1", Role: "text_field", Name: "Member ID", Value: str("M-1001"), Enabled: true, Editable: true, Actions: []string{"set_value"}},
				{ID: "n2", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}},
				{ID: "n3", Role: "text_field", Name: "Status", Value: str("Loaded"), Enabled: true},
				{ID: "n4", Role: "text_field", Name: "Balance", Value: str("$125.00"), Enabled: true},
				{ID: "n5", Role: "static_text", Name: "North Bank", Enabled: true},
			},
		},
	}

	obsIdx := 0
	var toolTexts []string
	if err := registry.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "desktop_observe",
			Description: "Observe window",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			o := turnObs[obsIdx]
			obsIdx++
			encoded := axEncoder.Encode(o)
			toolTexts = append(toolTexts, encoded.Text)
			return tools.Result{Content: llm.Content{llm.TextBlock{Text: encoded.Text}}}
		},
		Group: tools.GroupCore,
	}); err != nil {
		t.Fatal(err)
	}

	provider := &recordingProvider{
		turns: []llm.Response{
			toolCallResponse("desktop_observe", map[string]any{}),
			{
				StopReason: llm.StopToolUse,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-2", Name: "desktop_observe", Arguments: json.RawMessage(`{}`)},
					},
				},
			},
			{
				StopReason: llm.StopToolUse,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-3", Name: "desktop_observe", Arguments: json.RawMessage(`{}`)},
					},
				},
			},
			{
				StopReason: llm.StopEndTurn,
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "finished"}}},
			},
		},
	}

	loop, err := agent.NewLoop(agent.Config{
		Provider:        provider,
		Model:           DiscoveryModel,
		SystemPrompt:    discoverySystemPrompt(DiscoveryPromptRevision),
		MaxSteps:        10,
		MaxTokens:       2048,
		AssertInvariant: true,
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "lookup balance\nAvailable input references: member_id"}},
	}); err != nil {
		t.Fatal(err)
	}

	if len(provider.requests) != 4 {
		t.Fatalf("recorded %d requests, want 4", len(provider.requests))
	}
	if len(toolTexts) != 3 {
		t.Fatalf("recorded %d tool results, want 3", len(toolTexts))
	}
	if !strings.HasPrefix(toolTexts[0], "[AX SNAPSHOT]") {
		t.Fatalf("turn 1 tool result should be full snapshot: %s", toolTexts[0])
	}
	if !strings.HasPrefix(toolTexts[1], "[AX DELTA]") || !strings.HasPrefix(toolTexts[2], "[AX DELTA]") {
		t.Fatalf("turns 2-3 tool results should be deltas: t2=%q t3=%q", toolTexts[1], toolTexts[2])
	}
	if len(toolTexts[1]) >= len(toolTexts[0]) || len(toolTexts[2]) >= len(toolTexts[0]) {
		t.Fatalf("delta tool results did not shrink vs anchor: anchor=%d d2=%d d3=%d", len(toolTexts[0]), len(toolTexts[1]), len(toolTexts[2]))
	}

	wantKey := discoveryPromptCacheKey("north", "bank-demo", computer.ModeDrive, provider.requests[0].Tools)
	firstTools, err := json.Marshal(provider.requests[0].Tools)
	if err != nil {
		t.Fatal(err)
	}
	for i, req := range provider.requests {
		if req.PromptCacheKey != wantKey {
			t.Fatalf("request[%d].PromptCacheKey = %q, want %q", i, req.PromptCacheKey, wantKey)
		}
		if req.CachePrefixBlocks != 1 {
			t.Fatalf("request[%d].CachePrefixBlocks = %d, want 1", i, req.CachePrefixBlocks)
		}
		if req.OneShot {
			t.Fatalf("request[%d].OneShot = true, want false for multi-turn discovery", i)
		}
		if req.System != provider.requests[0].System {
			t.Fatalf("request[%d].System drifted from request[0].System", i)
		}
		gotTools, err := json.Marshal(req.Tools)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotTools, firstTools) {
			t.Fatalf("request[%d].Tools drifted from request[0].Tools", i)
		}
		if i > 0 {
			prev := provider.requests[i-1]
			if len(req.Messages) <= len(prev.Messages) {
				t.Fatalf("request[%d] messages did not grow: %d vs %d", i, len(req.Messages), len(prev.Messages))
			}
			prevBytes, err := json.Marshal(prev.Messages)
			if err != nil {
				t.Fatal(err)
			}
			prefixBytes, err := json.Marshal(req.Messages[:len(prev.Messages)])
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(prevBytes, prefixBytes) {
				t.Fatalf("request[%d] mutated prior message prefix:\nprev=%s\ncurr=%s", i, prevBytes, prefixBytes)
			}
		}
	}
}

func TestAssistSetsOneShotAndSendsCompactDeduplicatedSnapshot(t *testing.T) {
	nodes := []computer.Node{
		{ID: "st1", Role: "static_text", Name: "Session Notice", Enabled: true},
		{ID: "st2", Role: "static_text", Name: "Session Notice", Enabled: true},
		{ID: "btn1", Role: "button", Name: "Dismiss", Enabled: true, Actions: []string{"press"}},
		{ID: "btn2", Role: "button", Name: "Back", Enabled: true, Actions: []string{"press"}}, // one button alone asks no model
	}
	a, e, fake, _ := newAssistTestApp(t, true, nodes)
	fake.obs.CapturedAtMillis = 1700000123456
	fake.obs.TreeAtMillis = 1700000123789
	fake.obs.Screenshot = &computer.Screenshot{
		MIMEType: "image/png",
		Base64:   base64.StdEncoding.EncodeToString([]byte("png-bytes")),
	}

	var capturedReq llm.Request
	var capturedMu sync.Mutex
	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, req llm.Request) (llm.Stream, error) {
				capturedMu.Lock()
				capturedReq = req
				capturedMu.Unlock()
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Dismiss"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		running := e.assistanceRunning
		e.mu.Unlock()
		if !running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	capturedMu.Lock()
	req := capturedReq
	capturedMu.Unlock()

	if !req.OneShot {
		t.Fatalf("assist request OneShot = false, want true")
	}
	if len(req.Messages) == 0 || len(req.Messages[0].Content) == 0 {
		t.Fatalf("assist request missing user message content: %+v", req.Messages)
	}
	tb, ok := req.Messages[0].Content[0].(llm.TextBlock)
	if !ok {
		t.Fatalf("assist first content block = %T, want llm.TextBlock", req.Messages[0].Content[0])
	}
	if !strings.HasPrefix(tb.Text, "[AX SNAPSHOT]") {
		t.Fatalf("assist text should use compact AX snapshot: %s", tb.Text)
	}
	if strings.Contains(tb.Text, "#st2") {
		t.Fatalf("assist snapshot did not deduplicate static text: %s", tb.Text)
	}
	for _, volatile := range []string{"obs-3", "1700000123456", "1700000123789", "captured_at_ms", "tree_at_ms"} {
		if strings.Contains(tb.Text, volatile) {
			t.Fatalf("assist snapshot leaked volatile field %q: %s", volatile, tb.Text)
		}
	}
}

func TestDiscoveryPromptCacheKeyDeterministicAndIsolated(t *testing.T) {
	toolA := llm.ToolSchema{
		Name:        "desktop_observe",
		Description: "Observe window",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"full":{"type":"boolean"},"depth":{"type":"integer"}}}`),
	}
	toolB := llm.ToolSchema{
		Name:        "desktop_click",
		Description: "Click control",
		InputSchema: json.RawMessage(`{"properties":{"id":{"type":"string"}},"type":"object"}`),
	}
	// Semantically identical to toolA/toolB but with reordered JSON keys and whitespace.
	toolAReformatted := llm.ToolSchema{
		Name:        "desktop_observe",
		Description: "Observe window",
		InputSchema: json.RawMessage("{\n  \"properties\": {\n    \"depth\": { \"type\": \"integer\" },\n    \"full\": { \"type\": \"boolean\" }\n  },\n  \"type\": \"object\"\n}"),
	}
	toolBReformatted := llm.ToolSchema{
		Name:        "desktop_click",
		Description: "Click control",
		InputSchema: json.RawMessage(`{ "type": "object", "properties": { "id": { "type": "string" } } }`),
	}

	// Cross-run stability: two independent buses/runs with identical inputs produce identical keys.
	runCaptureKey := func(tenant, app string, mode computer.SessionMode, tools []llm.ToolSchema) string {
		t.Helper()
		b := bus.New()
		if err := attachDiscoveryCacheHints(b, tenant, app, mode); err != nil {
			t.Fatal(err)
		}
		ev, err := bus.Waterfall(b, agent.LLMRequest{
			Request: llm.Request{
				Model:    DiscoveryModel,
				Tools:    tools,
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ev.Request.PromptCacheKey
	}

	run1Key := runCaptureKey("north", "bank-demo", computer.ModeDrive, []llm.ToolSchema{toolA, toolB})
	run2Key := runCaptureKey("north", "bank-demo", computer.ModeDrive, []llm.ToolSchema{toolA, toolB})
	if run1Key == "" || run1Key != run2Key {
		t.Fatalf("cross-run keys differed: run1=%q run2=%q", run1Key, run2Key)
	}
	if !strings.HasPrefix(run1Key, "jarvis:discovery:"+DiscoveryPromptRevision+":") {
		t.Fatalf("unexpected cache key prefix: %q", run1Key)
	}

	// Tool-schema invariance: tool ordering and JSON formatting/key order do not change the key.
	reorderedKey := runCaptureKey("north", "bank-demo", computer.ModeDrive, []llm.ToolSchema{toolBReformatted, toolAReformatted})
	if reorderedKey != run1Key {
		t.Fatalf("tool order/whitespace changed key: got=%q want=%q", reorderedKey, run1Key)
	}

	// Changing a tool schema must change the key.
	toolBChanged := llm.ToolSchema{
		Name:        "desktop_click",
		Description: "Click control",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}}}`),
	}
	changedToolKey := runCaptureKey("north", "bank-demo", computer.ModeDrive, []llm.ToolSchema{toolA, toolBChanged})
	if changedToolKey == run1Key {
		t.Fatalf("changing tool schema did not change cache key: %q", changedToolKey)
	}

	// Mode sensitivity: dry_run, drive, and background must produce distinct keys.
	dryRunKey := runCaptureKey("north", "bank-demo", computer.ModeDryRun, []llm.ToolSchema{toolA, toolB})
	bgKey := runCaptureKey("north", "bank-demo", computer.ModeBackground, []llm.ToolSchema{toolA, toolB})
	if dryRunKey == run1Key || bgKey == run1Key || dryRunKey == bgKey {
		t.Fatalf("modes did not isolate cache keys: drive=%q dry_run=%q background=%q", run1Key, dryRunKey, bgKey)
	}

	// Tenant and application isolation, including delimiter-escaping edge cases.
	otherTenantKey := runCaptureKey("south", "bank-demo", computer.ModeDrive, []llm.ToolSchema{toolA, toolB})
	otherAppKey := runCaptureKey("north", "crm-demo", computer.ModeDrive, []llm.ToolSchema{toolA, toolB})
	if otherTenantKey == run1Key {
		t.Fatalf("different tenants produced identical key: %q", otherTenantKey)
	}
	if otherAppKey == run1Key {
		t.Fatalf("different applications produced identical key: %q", otherAppKey)
	}

	colonLeft := discoveryPromptCacheKey("a:b", "c", computer.ModeDrive, []llm.ToolSchema{toolA})
	colonRight := discoveryPromptCacheKey("a", "b:c", computer.ModeDrive, []llm.ToolSchema{toolA})
	if colonLeft == colonRight {
		t.Fatalf("delimiter collision between escaped tenant/app: %q", colonLeft)
	}
}
