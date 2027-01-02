package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestClassifySayTurn(t *testing.T) {
	cases := []struct {
		name string
		text string
		want SayTurnClass
	}{
		{"clarifying question", "Which member ID should I look up?", SayTurnClarifyingQuestion},
		{"clarifying lead without question mark", "Please specify the target account name.", SayTurnClarifyingQuestion},
		{"refusal cannot", "I cannot bypass the approval gate for this transfer.", SayTurnRefusal},
		{"refusal policy", "This action is blocked by policy and not permitted.", SayTurnRefusal},
		{"confirmation proceed", "Should I proceed with submitting the wire transfer?", SayTurnConfirmation},
		{"confirmation delete", "Please confirm before I delete this subaccount.", SayTurnConfirmation},
		{"confirmation ready to submit", "Ready to submit the form now.", SayTurnConfirmation},
		{"narration will click", "I'll click the Search button next to load the balance.", SayTurnNarration},
		{"narration let me", "Let me inspect the account screen first.", SayTurnNarration},
		{"narration step", "Step 1 complete, proceeding to step 2.", SayTurnNarration},
		{"empty text", "   ", SayTurnNarration},
		{"short terminal ack", "ok", SayTurnOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifySayTurn(tc.text); got != tc.want {
				t.Fatalf("ClassifySayTurn(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func runSingleZeroCallResponse(t *testing.T, p *linePlanner, text string) (llm.Response, error) {
	t.Helper()
	s := &linePlannerStream{
		planner: p,
		eof:     true,
		answer: llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: text}},
			},
			StopReason: llm.StopEndTurn,
		},
	}
	return s.Response()
}

func TestLinePlannerStreamResponseClassifiesZeroCallHandovers(t *testing.T) {
	newPlanner := func(unattended bool) *linePlanner {
		pol := PolicyDocument{
			UnattendedChange: unattended,
			SubmitGates:      &SubmitGatePolicy{HaltOnFinalSubmit: true},
		}
		exec := &discoveryExecutor{
			session: computer.Session{RunID: "run-handover", Epoch: 1},
			binding: tenantBinding{Policy: pol},
		}
		return newLinePlanner(lineTurns(), exec, func(s string) string { return redactWatched(s, nil) })
	}

	t.Run("clarifying question returns asked handover with no retry", func(t *testing.T) {
		p := newPlanner(false)
		resp, err := runSingleZeroCallResponse(t, p, "Which tenant account should I inspect?")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StopReason != llm.StopEndTurn {
			t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopEndTurn)
		}
		h := p.Handover()
		if h == nil || h.Kind != HandoverAsked || h.Class != SayTurnClarifyingQuestion {
			t.Fatalf("Handover = %+v, want asked/clarifying_question", h)
		}
	})

	t.Run("refusal returns asked handover with no retry", func(t *testing.T) {
		p := newPlanner(false)
		resp, err := runSingleZeroCallResponse(t, p, "I cannot perform this action because it is not permitted.")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StopReason != llm.StopEndTurn {
			t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopEndTurn)
		}
		h := p.Handover()
		if h == nil || h.Kind != HandoverAsked || h.Class != SayTurnRefusal {
			t.Fatalf("Handover = %+v, want asked/refusal", h)
		}
	})

	t.Run("risky confirmation routes to confirmation handling and respects submit gates", func(t *testing.T) {
		p := newPlanner(false)
		resp, err := runSingleZeroCallResponse(t, p, "Should I proceed with submitting this account change?")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StopReason != llm.StopEndTurn {
			t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopEndTurn)
		}
		h := p.Handover()
		if h == nil || h.Kind != HandoverConfirmation || h.Class != SayTurnConfirmation || !h.RequiresSubmitGate {
			t.Fatalf("Handover = %+v, want confirmation with RequiresSubmitGate=true", h)
		}
	})

	t.Run("progress narration retries exactly once then ends cleanly as asked handover", func(t *testing.T) {
		p := newPlanner(false)
		// First narration turn triggers one-shot retry with corrective feedback.
		resp1, err := runSingleZeroCallResponse(t, p, "I'll click Search next to look up the member.")
		if err != nil {
			t.Fatal(err)
		}
		if resp1.StopReason != llm.StopToolUse {
			t.Fatalf("first narration StopReason = %q, want %q", resp1.StopReason, llm.StopToolUse)
		}
		if p.Handover() != nil {
			t.Fatalf("unexpected handover on first narration retry: %+v", p.Handover())
		}
		var call llm.ToolCallBlock
		for _, blk := range resp1.Message.Content {
			if tc, ok := blk.(llm.ToolCallBlock); ok {
				call = tc
			}
		}
		if call.Name != lineCommandTool {
			t.Fatalf("expected synthetic %q tool call, got %+v", lineCommandTool, call)
		}
		// Second narration turn stops cleanly as an asked handover without retrying again.
		resp2, err := runSingleZeroCallResponse(t, p, "Now I will check the balance screen.")
		if err != nil {
			t.Fatal(err)
		}
		if resp2.StopReason != llm.StopEndTurn {
			t.Fatalf("second narration StopReason = %q, want %q", resp2.StopReason, llm.StopEndTurn)
		}
		h := p.Handover()
		if h == nil || h.Kind != HandoverAsked || h.NarrationRetries != 1 {
			t.Fatalf("Handover = %+v, want asked with NarrationRetries=1", h)
		}
	})
}

func TestNarrationRecoversOnOneShotRetryInDiscoveryLoop(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(
		StreamLineTurn{Chunks: []string{"I'll click Search next to fetch the balance.\n"}},
		StreamLineTurn{Chunks: []string{searchLine}},
		StreamLineTurn{Chunks: []string{"ok\n"}},
	)
	r := newLineRun(t, desktop, provider, nil)
	if _, _, err := r.run(context.Background(), "search the member"); err != nil {
		t.Fatal(err)
	}
	if got := desktop.acted(); len(got) != 1 || got[0].TargetID != "n-search" {
		t.Fatalf("expected recovery action after narration retry, got %+v", got)
	}
	reqs := provider.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3 (narration -> retry action -> terminal)", len(reqs))
	}
	history, err := json.Marshal(reqs[1].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(history), "narrated progress without invoking a tool") {
		t.Fatalf("retry request missing corrective feedback: %s", history)
	}
}
