package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	decideTaskPrefix    = "jarvis.discovery."
	splitDeciderTimeout = 2 * time.Second
	// maxDeciderNodes keeps a decider's question small on a large window.
	maxDeciderNodes = 200
)

// decisionKind names one question the split decider answers.
type decisionKind string

const (
	decisionStepDone    decisionKind = "step_done"
	decisionRisk        decisionKind = "risk"
	decisionNeedsReplan decisionKind = "needs_replan"
	decisionRouteTarget decisionKind = "route_target"
)

// options are the only answers a kind of question can have.
func (k decisionKind) options() []string {
	switch k {
	case decisionStepDone:
		return []string{"done", "continue"}
	case decisionRisk:
		return []string{"safe", "risky"}
	case decisionNeedsReplan:
		return []string{"continue", "replan"}
	default:
		return nil
	}
}

type splitQuestion struct {
	Kind        decisionKind
	Prompt      string
	Observation *computer.Observation
	// Options replaces the kind's options; target routing supplies them.
	Options []string
}

// splitDecisionAudit records one split-decider answer for discovery.json.
type splitDecisionAudit struct {
	Task      string `json:"task"`
	Slot      string `json:"slot"`
	Backend   string `json:"backend,omitempty"`
	Reading   string `json:"reading"`
	Value     string `json:"value,omitempty"`
	Fallback  bool   `json:"fallback"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type splitVerdict struct {
	Kind    decisionKind
	Decided bool
	Value   string
	Audit   splitDecisionAudit
}

func (v splitVerdict) is(value string) bool { return v.Decided && v.Value == value }

// splitDecider sends step_done questions to one decide.Router and every other
// question (risk, needs_replan, route_target) to another, all at once, and
// returns the answers in the order asked.
//
// Rule 7 invariant: callers supply the closed option set, already filtered
// through PolicyDocument for targets. Nothing a router returns authorizes an
// action, stands in for a human, or widens policy; a question without an answer
// leaves the caller on its ordinary path.
type splitDecider struct {
	done *decide.Router
	risk *decide.Router

	mu     sync.Mutex
	audits []splitDecisionAudit
}

// newSplitDecider returns nil, which asks nothing, when neither router is set.
// A single router serves both roles.
func newSplitDecider(done, risk *decide.Router) *splitDecider {
	if done == nil && risk == nil {
		return nil
	}
	if done == nil {
		done = risk
	}
	if risk == nil {
		risk = done
	}
	return &splitDecider{done: done, risk: risk}
}

// splitDeciderModels are the decider backends the split decider asks, in order,
// for each of its two routers, along with shared shadow and timeout policy.
// They belong to the profile's decider role.
type splitDeciderModels struct {
	Done, Risk    []DeciderBackendConfig
	Shadow        *DeciderBackendConfig
	TimeoutMS     int64
	ShadowGraceMS int64
}

func (m splitDeciderModels) configFor(backends []DeciderBackendConfig) DeciderConfig {
	return DeciderConfig{
		Backends:      backends,
		Shadow:        m.Shadow,
		TimeoutMS:     m.TimeoutMS,
		ShadowGraceMS: m.ShadowGraceMS,
	}
}

// splitDeciderFor resolves the decider backends of one discovery. All configured
// backend kinds (lappi, jev, llm) and router settings (Shadow, TimeoutMS,
// ShadowGraceMS) are preserved. DoneModel and RiskModel replace the chat model
// of the decider. A request that names its own planner provider or endpoint
// keeps the deciders there too and drops any shadow, so the screen goes to no
// host the caller did not choose. It refuses a model that cannot be run or
// priced, before a run is admitted.
func (a *App) splitDeciderFor(req DiscoveryRequest, planner PlannerConfig) (splitDeciderModels, error) {
	if llmrouter.IsFixture(planner.Provider) {
		if req.DoneModel != "" || req.RiskModel != "" {
			return splitDeciderModels{}, errors.New("done_model and risk_model apply to a live planner only")
		}
		return splitDeciderModels{}, nil
	}
	deciderCfg := a.ModelProfile().Decider
	chain := deciderCfg.EffectiveBackends()
	shadow := deciderCfg.Shadow
	if strings.TrimSpace(req.Provider) != "" || strings.TrimSpace(req.BaseURL) != "" {
		base := DeciderBackendConfig{}
		for _, b := range chain {
			if b.Kind == DeciderKindLLM {
				base = b
				break
			}
		}
		followed, err := replaceDeciderTarget(base, planner.target())
		if err != nil {
			return splitDeciderModels{}, fmt.Errorf("discovery decider: %w", err)
		}
		chain = []DeciderBackendConfig{followed}
		// Host isolation: do not send observations to a shadow on another host.
		shadow = nil
	}
	choose := func(field, model string) ([]DeciderBackendConfig, error) {
		if strings.TrimSpace(model) == "" {
			return chain, nil
		}
		var base DeciderBackendConfig
		foundLLM := false
		for _, b := range chain {
			if b.Kind == DeciderKindLLM {
				base = b
				foundLLM = true
				break
			}
		}
		if !foundLLM {
			return nil, fmt.Errorf("%s needs a chat model decider in the model profile", field)
		}
		target, err := overrideTarget(base.target(), "", model, "")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if target, err = target.Normalize(); err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		chosen, err := replaceDeciderTarget(base, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		return []DeciderBackendConfig{chosen}, nil
	}
	models := splitDeciderModels{
		Shadow:        shadow,
		TimeoutMS:     deciderCfg.TimeoutMS,
		ShadowGraceMS: deciderCfg.ShadowGraceMS,
	}
	var err error
	if models.Done, err = choose("done_model", req.DoneModel); err != nil {
		return splitDeciderModels{}, err
	}
	models.Risk, err = choose("risk_model", req.RiskModel)
	return models, err
}

// openDiscoverySplitDecider opens the Done and Risk decide.Routers via the
// shared App.openDecideRouter factory. The answers are advisory, so backends
// without a credential or with a rejected key are skipped and a run with none
// proceeds without asking.
func (a *App) openDiscoverySplitDecider(ctx context.Context, models splitDeciderModels, ledger *budget.Ledger, clean func(string) string) (*splitDecider, error) {
	opts := decideRouterOptions{
		Ledger:      ledger,
		Clean:       clean,
		SkipUnready: true,
		Cache:       map[DeciderBackendConfig]decide.Backend{},
	}
	done, err := a.openDecideRouter(ctx, models.configFor(models.Done), opts)
	if err != nil {
		return nil, err
	}
	risk, err := a.openDecideRouter(ctx, models.configFor(models.Risk), opts)
	if err != nil {
		return nil, err
	}
	return newSplitDecider(done.Router, risk.Router), nil
}

// describeDeciders names the backends of one router for discovery.json.
func describeDeciders(configs []DeciderBackendConfig) string {
	names := make([]string, len(configs))
	for i, c := range configs {
		names[i] = c.Provider + ":" + c.Model
	}
	return strings.Join(names, ", ")
}

func (s *splitDecider) hasBackends() bool {
	if s == nil {
		return false
	}
	return (s.done != nil && len(s.done.Backends()) > 0) || (s.risk != nil && len(s.risk.Backends()) > 0)
}

// usage is what the model backends reported; the campaign ledger already
// charged for it.
func (s *splitDecider) usage() llm.Usage {
	var total llm.Usage
	if s == nil {
		return total
	}
	seen := map[decideTelemetry]bool{}
	collect := func(r *decide.Router) {
		if r == nil {
			return
		}
		for _, b := range r.PrimaryBackends() {
			t, ok := b.(decideTelemetry)
			if !ok || seen[t] {
				continue
			}
			seen[t] = true
			addUsage(&total, t.Telemetry().Usage)
		}
	}
	collect(s.done)
	collect(s.risk)
	return total
}

func (s *splitDecider) snapshot() []splitDecisionAudit {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]splitDecisionAudit(nil), s.audits...)
}

// ask answers every question concurrently within splitDeciderTimeout. One
// question's failure does not affect the others.
func (s *splitDecider) ask(ctx context.Context, task string, questions []splitQuestion) []splitVerdict {
	out := make([]splitVerdict, len(questions))
	if s == nil {
		for i, q := range questions {
			out[i] = splitVerdict{Kind: q.Kind, Audit: splitDecisionAudit{Task: decideTaskPrefix + string(q.Kind), Slot: string(q.Kind), Reading: string(decide.NotAsked), Fallback: true}}
		}
		return out
	}
	timeout := splitDeciderTimeout
	if s.done != nil && s.done.Timeout > 0 {
		timeout = s.done.Timeout
	} else if s.risk != nil && s.risk.Timeout > 0 {
		timeout = s.risk.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var wg sync.WaitGroup
	for i, q := range questions {
		wg.Go(func() { out[i] = s.askOne(ctx, task, q) })
	}
	wg.Wait()
	s.mu.Lock()
	for _, v := range out {
		s.audits = append(s.audits, v.Audit)
	}
	s.mu.Unlock()
	return out
}

func (s *splitDecider) askOne(ctx context.Context, task string, q splitQuestion) splitVerdict {
	slot := string(q.Kind)
	audit := splitDecisionAudit{Task: decideTaskPrefix + slot, Slot: slot, Reading: string(decide.NotAsked), Fallback: true}
	router := s.risk
	if q.Kind == decisionStepDone {
		router = s.done
	}
	options := q.Options
	if options == nil {
		options = q.Kind.options()
	}
	question := decide.Question{
		Task:    audit.Task,
		Prompt:  q.Prompt,
		Context: summarizeSanitizedContext(task, q.Observation),
		Slots:   []decide.Slot{{Name: slot, Options: options}},
	}
	if q.Observation != nil {
		question.Facts = map[string]string{"window": q.Observation.Surface.Title}
	}
	start := time.Now()
	answer, err := router.Route(ctx, question)
	audit.LatencyMS = max(time.Since(start).Milliseconds(), 0)
	if err != nil {
		audit.Reading = string(decide.Unavailable)
		audit.Error = err.Error()
		return splitVerdict{Kind: q.Kind, Audit: audit}
	}
	reading := answer.Slots[slot]
	audit.Backend = answer.SlotBackend[slot]
	audit.Reading = string(reading.Reading)
	audit.Value = reading.Value
	// The router has already refused a value outside options.
	if reading.Reading != decide.Answered {
		return splitVerdict{Kind: q.Kind, Audit: audit}
	}
	audit.Fallback = false
	return splitVerdict{Kind: q.Kind, Decided: true, Value: reading.Value, Audit: audit}
}

// routeTarget ranks the policy-approved controls on the screen for a command
// that named none of them. The answer is a hint for the planner; it selects no
// action.
func (s *splitDecider) routeTarget(ctx context.Context, task string, obs computer.Observation, policy PolicyDocument) (string, bool, splitDecisionAudit) {
	audit := splitDecisionAudit{Task: decideTaskPrefix + string(decisionRouteTarget), Slot: string(decisionRouteTarget), Reading: string(decide.NotAsked), Fallback: true}
	if s == nil {
		return "", false, audit
	}
	options := policyAllowedTargets(obs, policy)
	switch {
	case !policy.AllowsWindow(obs.Surface.Title):
		audit.Error = "policy_window_denied"
	case len(options) < 2 || len(options) > decide.MaxOptions:
		audit.Error = "candidate_count_out_of_bounds"
	}
	if audit.Error != "" {
		s.mu.Lock()
		s.audits = append(s.audits, audit)
		s.mu.Unlock()
		return "", false, audit
	}
	v := s.ask(ctx, task, []splitQuestion{{
		Kind:        decisionRouteTarget,
		Prompt:      "Which control on the screen does the task mean?",
		Observation: &obs,
		Options:     options,
	}})[0]
	return v.Value, v.Decided, v.Audit
}

func policyAllowedTargets(obs computer.Observation, policy PolicyDocument) []string {
	seen := map[string]bool{}
	var options []string
	for _, n := range obs.Nodes {
		if !n.Enabled || n.Name == "" || seen[n.Name] {
			continue
		}
		ro := computer.Selector{Role: n.Role, Name: n.Name}
		ed := workflow.Selector{Role: n.Role, Name: n.Name}
		if policy.AllowsReadOnly(ro) || (n.Editable && policy.AllowsEditable(ed)) {
			seen[n.Name] = true
			options = append(options, n.Name)
		}
	}
	return options
}

// summarizeSanitizedContext encodes the task and the screen's controls within
// decide.MaxContextBytes, dropping controls rather than cutting the JSON.
func summarizeSanitizedContext(task string, obs *computer.Observation) []byte {
	type nodeSummary struct {
		Role    string `json:"role"`
		Name    string `json:"name"`
		Value   string `json:"value,omitempty"`
		Enabled bool   `json:"enabled"`
	}
	summary := struct {
		Task      string        `json:"task"`
		Window    string        `json:"window,omitempty"`
		Nodes     []nodeSummary `json:"nodes"`
		Truncated bool          `json:"truncated,omitempty"`
	}{Task: task, Nodes: []nodeSummary{}}
	if obs != nil {
		summary.Window = obs.Surface.Title
		for _, n := range obs.Nodes {
			if len(summary.Nodes) == maxDeciderNodes {
				summary.Truncated = true
				break
			}
			node := nodeSummary{Role: n.Role, Name: n.Name, Enabled: n.Enabled}
			if n.Value != nil {
				node.Value = *n.Value
			}
			summary.Nodes = append(summary.Nodes, node)
		}
	}
	for {
		raw, err := json.Marshal(summary)
		if err != nil {
			return nil
		}
		if len(raw) <= decide.MaxContextBytes || len(summary.Nodes) == 0 {
			// A task is at most 8 KiB, so without controls this fits.
			return raw[:min(len(raw), decide.MaxContextBytes)]
		}
		summary.Nodes = summary.Nodes[:len(summary.Nodes)/2]
		summary.Truncated = true
	}
}
