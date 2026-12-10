package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	// DiscoveryMaxSteps is the step ceiling configured on the discovery agent loop.
	DiscoveryMaxSteps = 40
	// DiscoveryMaxActions is the action ceiling enforced by desktop_step.
	DiscoveryMaxActions = 40
	// maxDiscoveryEvents bounds the in-memory telemetry slice on RunView.
	maxDiscoveryEvents = 1024
)

// DiscoveryEvent is one append-only telemetry record for a discovery run.
// Every field is exported and free of hidden reference types so ownedCopy can
// deep-copy RunView without aliasing live run state.
type DiscoveryEvent struct {
	Sequence   uint64         `json:"sequence"`
	Timestamp  string         `json:"timestamp"`
	Kind       string         `json:"kind"`
	Step       int            `json:"step,omitempty"`
	MaxSteps   int            `json:"max_steps,omitempty"`
	Action     int            `json:"action,omitempty"`
	MaxActions int            `json:"max_actions,omitempty"`
	Calls      int            `json:"calls,omitempty"`
	CallID     string         `json:"call_id,omitempty"`
	Tool       string         `json:"tool,omitempty"`
	Detail     string         `json:"detail,omitempty"`
	DurationMs int64          `json:"duration_ms,omitempty"`
	IsError    bool           `json:"is_error,omitempty"`
	Usage      *llm.Usage     `json:"usage,omitempty"`
	Budget     *BudgetSummary `json:"budget,omitempty"`
}

// BudgetSummary reports campaign spend and remaining soft-cap headroom.
type BudgetSummary struct {
	LimitNanoUSD     int64  `json:"limit_nano_usd"`
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	InFlightNanoUSD  int64  `json:"in_flight_nano_usd"`
	RemainingNanoUSD int64  `json:"remaining_nano_usd"`
	LimitUSD         string `json:"limit_usd"`
	CommittedUSD     string `json:"committed_usd"`
	InFlightUSD      string `json:"in_flight_usd"`
	RemainingUSD     string `json:"remaining_usd"`
}

func budgetSummaryFromSnapshot(snap budget.Snapshot, limit int64) BudgetSummary {
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := limit - committed
	if remaining < 0 {
		remaining = 0
	}
	return BudgetSummary{
		LimitNanoUSD:     limit,
		CommittedNanoUSD: committed,
		InFlightNanoUSD:  inFlight,
		RemainingNanoUSD: remaining,
		LimitUSD:         budget.USD(limit),
		CommittedUSD:     budget.USD(committed),
		InFlightUSD:      budget.USD(inFlight),
		RemainingUSD:     budget.USD(remaining),
	}
}

// discoveryTelemetry attaches to a discovery agent loop's bus and records every
// step, tool invocation, token usage delta, and budget snapshot in order.
type discoveryTelemetry struct {
	mu           sync.Mutex
	writer       *discoveryWriter
	entry        *runEntry
	ledger       *budget.Ledger
	clean        func(string) string
	actionCount  func() int
	currentStep  int
	toolStarts   map[string]time.Time
	totalUsage   llm.Usage
}

func attachDiscoveryTelemetry(
	b *bus.Bus,
	writer *discoveryWriter,
	entry *runEntry,
	ledger *budget.Ledger,
	clean func(string) string,
	actionCount func() int,
) (*discoveryTelemetry, error) {
	if clean == nil {
		clean = func(s string) string { return s }
	}
	if actionCount == nil {
		actionCount = func() int { return 0 }
	}
	t := &discoveryTelemetry{
		writer:      writer,
		entry:       entry,
		ledger:      ledger,
		clean:       clean,
		actionCount: actionCount,
		toolStarts:  map[string]time.Time{},
	}

	if _, err := bus.OnWaterfall(b, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
		t.mu.Lock()
		t.currentStep = e.Step
		t.mu.Unlock()
		t.emit(DiscoveryEvent{
			Kind:       "step_started",
			Step:       e.Step,
			MaxSteps:   DiscoveryMaxSteps,
			Action:     t.actionCount(),
			MaxActions: DiscoveryMaxActions,
		})
		return next(e)
	}); err != nil {
		return nil, err
	}

	if _, err := bus.OnSerial(b, func(ctx context.Context, e *agent.ToolsDispatching) error {
		if e == nil {
			return nil
		}
		t.mu.Lock()
		t.currentStep = e.Step
		t.mu.Unlock()
		ev := DiscoveryEvent{
			Kind:       "tools_dispatching",
			Step:       e.Step,
			MaxSteps:   DiscoveryMaxSteps,
			Action:     t.actionCount(),
			MaxActions: DiscoveryMaxActions,
			Calls:      e.Calls,
		}
		if summary := t.snapshotBudget(ctx); summary != nil {
			ev.Budget = summary
		}
		t.emit(ev)
		return nil
	}); err != nil {
		return nil, err
	}

	if _, err := bus.OnWaterfall(b, func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		callID := string(e.Call.ID)
		t.mu.Lock()
		step := t.currentStep
		t.toolStarts[callID] = time.Now()
		t.mu.Unlock()
		t.emit(DiscoveryEvent{
			Kind:       "tool_started",
			Step:       step,
			MaxSteps:   DiscoveryMaxSteps,
			Action:     t.actionCount(),
			MaxActions: DiscoveryMaxActions,
			CallID:     t.clean(callID),
			Tool:       t.clean(e.Call.Name),
			Detail:     t.scrubDetail(summarizeToolCall(e.Call)),
		})
		return next(e)
	}); err != nil {
		return nil, err
	}

	if _, err := bus.OnWaterfall(b, func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
		out := next(e)
		callID := string(out.Call.ID)
		t.mu.Lock()
		step := t.currentStep
		started, ok := t.toolStarts[callID]
		delete(t.toolStarts, callID)
		t.mu.Unlock()
		var durationMs int64
		if ok {
			durationMs = time.Since(started).Milliseconds()
		}
		detail := ""
		if out.Result.IsError {
			detail = t.scrubDetail(out.Result.Text)
		}
		t.emit(DiscoveryEvent{
			Kind:       "tool_finished",
			Step:       step,
			MaxSteps:   DiscoveryMaxSteps,
			Action:     t.actionCount(),
			MaxActions: DiscoveryMaxActions,
			CallID:     t.clean(callID),
			Tool:       t.clean(out.Call.Name),
			Detail:     detail,
			DurationMs: durationMs,
			IsError:    out.Result.IsError,
		})
		return out
	}); err != nil {
		return nil, err
	}

	return t, nil
}

// priceStep is passed as agent.Config.Price so every model response records its
// token usage and updated campaign ledger snapshot in the telemetry stream.
func (t *discoveryTelemetry) priceStep(ctx context.Context, u llm.Usage) (int64, error) {
	charge, err := campaignLedgerPrices.Charge(u)
	t.mu.Lock()
	step := t.currentStep
	t.totalUsage.InputTokens += u.InputTokens
	t.totalUsage.OutputTokens += u.OutputTokens
	t.totalUsage.CacheReadTokens += u.CacheReadTokens
	t.totalUsage.CacheWriteTokens += u.CacheWriteTokens
	t.totalUsage.ReasoningTokens += u.ReasoningTokens
	t.totalUsage.WebSearchRequests += u.WebSearchRequests
	usageCopy := u
	t.mu.Unlock()

	ev := DiscoveryEvent{
		Kind:       "budget",
		Step:       step,
		MaxSteps:   DiscoveryMaxSteps,
		Action:     t.actionCount(),
		MaxActions: DiscoveryMaxActions,
		Usage:      &usageCopy,
		Budget:     t.snapshotBudget(ctx),
	}
	t.emit(ev)
	return charge, err
}

func (t *discoveryTelemetry) snapshotBudget(ctx context.Context) *BudgetSummary {
	if t.ledger == nil {
		return nil
	}
	snapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	snap, err := t.ledger.Snapshot(snapCtx)
	if err != nil {
		return nil
	}
	summary := budgetSummaryFromSnapshot(snap, t.ledger.Limit())
	return &summary
}

func (t *discoveryTelemetry) emit(ev DiscoveryEvent) {
	ev.Tool = t.clean(ev.Tool)
	ev.CallID = t.clean(ev.CallID)
	ev.Detail = t.scrubDetail(ev.Detail)
	if t.writer != nil {
		_ = t.writer.recordDiscovery(t.entry, ev)
		return
	}
	if t.entry != nil {
		if ev.Timestamp == "" {
			ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
		}
		t.entry.appendDiscoveryEvent(ev)
	}
}

func (t *discoveryTelemetry) scrubDetail(s string) string {
	s = strings.TrimSpace(t.clean(s))
	const maxLen = 240
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return s
}

func summarizeToolCall(call tools.Call) string {
	if len(call.Arguments) == 0 {
		return ""
	}
	switch call.Name {
	case "desktop_step":
		var a struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Role      string `json:"role"`
			Parameter string `json:"parameter"`
			Outcome   string `json:"outcome"`
		}
		if json.Unmarshal(call.Arguments, &a) == nil {
			parts := []string{}
			if a.Kind != "" {
				parts = append(parts, a.Kind)
			}
			if a.Name != "" {
				parts = append(parts, fmt.Sprintf("%q", a.Name))
			} else if a.Role != "" {
				parts = append(parts, a.Role)
			}
			if a.Parameter != "" {
				parts = append(parts, "param="+a.Parameter)
			}
			if a.Outcome != "" {
				parts = append(parts, "outcome="+a.Outcome)
			}
			return strings.Join(parts, " ")
		}
	case "capability_publish":
		var a struct {
			ID       string `json:"id"`
			Revision string `json:"revision"`
		}
		if json.Unmarshal(call.Arguments, &a) == nil && a.ID != "" {
			if a.Revision != "" {
				return a.ID + "@" + a.Revision
			}
			return a.ID
		}
	}
	return ""
}
