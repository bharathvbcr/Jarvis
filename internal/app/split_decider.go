package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/capture"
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
	Task      string              `json:"task"`
	Slot      string              `json:"slot"`
	Backend   string              `json:"backend,omitempty"`
	Reading   string              `json:"reading"`
	Value     string              `json:"value,omitempty"`
	Shadow    *DeciderSlotReading `json:"shadow,omitempty"`
	Fallback  bool                `json:"fallback"`
	LatencyMS int64               `json:"latency_ms"`
	Error     string              `json:"error,omitempty"`
}

type splitVerdict struct {
	Kind    decisionKind
	Decided bool
	Value   string
	Audit   splitDecisionAudit
}

func (v splitVerdict) is(value string) bool { return v.Decided && v.Value == value }

// splitDecider sends step_done questions to one DeciderRouter and every other
// question (risk, needs_replan, route_target) to another, all at once, and
// returns the answers in the order asked.
//
// Rule 7 invariant: callers supply the closed option set, already filtered
// through PolicyDocument for targets. Nothing a router returns authorizes an
// action, stands in for a human, or widens policy; a question without an answer
// leaves the caller on its ordinary path.
type splitDecider struct {
	done     *DeciderRouter
	risk     *DeciderRouter
	backends []DeciderBackend

	mu         sync.Mutex
	audits     []splitDecisionAudit
	usageTotal llm.Usage
}

// newSplitDecider returns nil, which asks nothing, when neither router is set.
// A single router serves both roles.
func newSplitDecider(done, risk *DeciderRouter) *splitDecider {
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
// for each of its two routers, plus optional shadow and timeout settings from
// the profile's decider role.
type splitDeciderModels struct {
	Done, Risk    []DeciderBackendConfig
	Shadow        *DeciderBackendConfig
	TimeoutMS     int64
	ShadowGraceMS int64
}

// splitDeciderFor resolves the decider backends of one discovery. DoneModel and
// RiskModel replace the chat model backend. A request that names its own
// planner provider or endpoint keeps remote deciders there too, so the screen
// goes to no host the caller did not choose, while preserving local Unix-socket
// Lappi backends. It refuses a model that cannot be run or priced, before a run
// is admitted.
func (a *App) splitDeciderFor(req DiscoveryRequest, planner PlannerConfig) (splitDeciderModels, error) {
	if llmrouter.IsFixture(planner.Provider) {
		if req.DoneModel != "" || req.RiskModel != "" {
			return splitDeciderModels{}, errors.New("done_model and risk_model apply to a live planner only")
		}
		return splitDeciderModels{}, nil
	}
	decider := a.ModelProfile().Decider
	chain := decider.EffectiveBackends()
	shadow := decider.Shadow
	if strings.TrimSpace(req.Provider) != "" || strings.TrimSpace(req.BaseURL) != "" {
		var local []DeciderBackendConfig
		var llmBase DeciderBackendConfig
		hasLLM := false
		for _, b := range chain {
			switch b.Kind {
			case DeciderKindLappi:
				local = append(local, b)
			case DeciderKindLLM:
				if !hasLLM {
					llmBase = b
					hasLLM = true
				}
			}
		}
		followed, err := replaceDeciderTarget(llmBase, planner.target())
		if err != nil {
			return splitDeciderModels{}, fmt.Errorf("discovery decider: %w", err)
		}
		chain = append(local, followed)
		if shadow != nil && shadow.Kind != DeciderKindLappi {
			shadow = nil
		}
	}
	choose := func(field, model string) ([]DeciderBackendConfig, error) {
		if strings.TrimSpace(model) == "" {
			return chain, nil
		}
		var llmBase DeciderBackendConfig
		hasLLM := false
		for _, b := range chain {
			if b.Kind == DeciderKindLLM {
				llmBase = b
				hasLLM = true
				break
			}
		}
		if !hasLLM {
			return nil, fmt.Errorf("%s needs a chat model decider in the model profile", field)
		}
		target, err := overrideTarget(llmBase.target(), "", model, "")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if target, err = target.Normalize(); err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		chosen, err := replaceDeciderTarget(llmBase, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		return []DeciderBackendConfig{chosen}, nil
	}
	models := splitDeciderModels{
		Shadow:        shadow,
		TimeoutMS:     decider.TimeoutMS,
		ShadowGraceMS: decider.ShadowGraceMS,
	}
	var err error
	if models.Done, err = choose("done_model", req.DoneModel); err != nil {
		return splitDeciderModels{}, err
	}
	models.Risk, err = choose("risk_model", req.RiskModel)
	return models, err
}

// openSplitDecider opens the backends that can be asked now. The answers are
// advice, so one without a key, or whose key was rejected, is left out and a
// run with none goes on without asking.
func (a *App) openSplitDecider(ctx context.Context, models splitDeciderModels, ledger *budget.Ledger, clean func(string) string) (*splitDecider, error) {
	opts := deciderBackendOptions{clean: clean, ledger: ledger, jsonMode: true}
	opened := map[DeciderBackendConfig]DeciderBackend{}
	var used []DeciderBackend
	openBackend := func(cfg DeciderBackendConfig) (DeciderBackend, bool, error) {
		if b := opened[cfg]; b != nil {
			return b, true, nil
		}
		if cfg.Kind != DeciderKindLappi {
			key := authKey(cfg.Name, cfg.Provider, cfg.Model)
			if a.rejectedKeys.has(key) {
				return nil, false, nil
			}
			if _, err := llmrouter.Credential(a.credentials, cfg.target()); err != nil {
				return nil, false, nil
			}
		}
		b, err := a.buildDeciderBackendWith(ctx, cfg, opts)
		if err != nil {
			return nil, false, fmt.Errorf("discovery decider %q: %w", cfg.Name, err)
		}
		opened[cfg] = b
		used = append(used, b)
		return b, true, nil
	}
	buildRouter := func(configs []DeciderBackendConfig) (*DeciderRouter, error) {
		var backends []DeciderBackend
		for _, cfg := range configs {
			b, ok, err := openBackend(cfg)
			if err != nil {
				return nil, err
			}
			if ok {
				backends = append(backends, b)
			}
		}
		if len(backends) == 0 {
			return nil, nil
		}
		router := NewDeciderRouter(backends...)
		router.rejected = &a.rejectedKeys
		router.Timeout = time.Duration(models.TimeoutMS) * time.Millisecond
		router.ShadowGrace = time.Duration(models.ShadowGraceMS) * time.Millisecond
		return router, nil
	}
	done, err := buildRouter(models.Done)
	if err != nil {
		return nil, err
	}
	risk, err := buildRouter(models.Risk)
	if err != nil {
		return nil, err
	}
	s := newSplitDecider(done, risk)
	if s == nil {
		return nil, nil
	}
	if models.Shadow != nil {
		var shadow DeciderBackend
		if models.Shadow.Kind != DeciderKindLappi {
			if _, credErr := llmrouter.Credential(a.credentials, models.Shadow.target()); credErr != nil {
				shadow = &failedDeciderBackend{cfg: *models.Shadow, err: credErr}
			}
		}
		if shadow == nil {
			var shadowErr error
			shadow, shadowErr = a.buildDeciderBackendWith(ctx, *models.Shadow, opts)
			if shadowErr != nil {
				// A shadow cannot stop the primary; its absence is recorded instead.
				shadow = &failedDeciderBackend{cfg: *models.Shadow, err: shadowErr}
			}
		}
		if done != nil {
			done.Shadow = shadow
		}
		if risk != nil && risk != done {
			risk.Shadow = shadow
		}
	}
	s.backends = used
	return s, nil
}

// describeDeciders names the backends of one router for discovery.json.
func describeDeciders(configs []DeciderBackendConfig) string {
	names := make([]string, len(configs))
	for i, c := range configs {
		names[i] = c.Provider + ":" + c.Model
	}
	return strings.Join(names, ", ")
}

// usage is what the model backends reported; the campaign ledger already
// charged for it.
func (s *splitDecider) usage() llm.Usage {
	if s == nil {
		return llm.Usage{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageTotal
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
			out[i] = splitVerdict{Kind: q.Kind, Audit: splitDecisionAudit{Task: decideTaskPrefix + string(q.Kind), Slot: string(q.Kind), Reading: string(DeciderNotAsked), Fallback: true}}
		}
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, splitDeciderTimeout)
	defer cancel()
	usages := make([]llm.Usage, len(questions))
	var wg sync.WaitGroup
	for i, q := range questions {
		wg.Go(func() { out[i], usages[i] = s.askOne(ctx, task, q) })
	}
	wg.Wait()
	s.mu.Lock()
	for i, v := range out {
		s.audits = append(s.audits, v.Audit)
		addUsage(&s.usageTotal, usages[i])
	}
	s.mu.Unlock()
	return out
}

func (s *splitDecider) askOne(ctx context.Context, task string, q splitQuestion) (splitVerdict, llm.Usage) {
	slot := string(q.Kind)
	audit := splitDecisionAudit{Task: decideTaskPrefix + slot, Slot: slot, Reading: string(DeciderNotAsked), Fallback: true}
	router := s.risk
	if q.Kind == decisionStepDone {
		router = s.done
	}
	options := q.Options
	if options == nil {
		options = q.Kind.options()
	}
	var imagePNG []byte
	if q.Observation != nil {
		if pngBytes, err := capture.PNG(*q.Observation); err == nil {
			imagePNG = pngBytes
		}
	}
	question := DeciderQuestion{
		Task:        audit.Task,
		Slot:        slot,
		Prompt:      q.Prompt,
		ContextText: string(summarizeSanitizedContext(task, q.Observation)),
		ImagePNG:    imagePNG,
		Options:     options,
		Observation: q.Observation,
	}
	start := time.Now()
	answer, err := router.Route(ctx, question)
	audit.LatencyMS = max(time.Since(start).Milliseconds(), 0)
	if err != nil {
		audit.Reading = string(DeciderUnavailable)
		audit.Error = err.Error()
		return splitVerdict{Kind: q.Kind, Audit: audit}, answer.Usage
	}
	reading := answer.Primary
	audit.Backend = reading.Backend
	audit.Reading = string(reading.Reading)
	audit.Value = reading.Value
	audit.Shadow = answer.Shadow
	// The router has already refused a value outside options.
	if reading.Reading != DeciderAnswered {
		if reading.Detail != "" && (reading.Reading == DeciderUnavailable || reading.Reading == DeciderFailed) {
			audit.Error = reading.Detail
		}
		return splitVerdict{Kind: q.Kind, Audit: audit}, answer.Usage
	}
	audit.Fallback = false
	return splitVerdict{Kind: q.Kind, Decided: true, Value: reading.Value, Audit: audit}, answer.Usage
}

// routeTarget ranks the policy-approved controls on the screen for a command
// that named none of them. The answer is a hint for the planner; it selects no
// action.
func (s *splitDecider) routeTarget(ctx context.Context, task string, obs computer.Observation, policy PolicyDocument) (string, bool, splitDecisionAudit) {
	audit := splitDecisionAudit{Task: decideTaskPrefix + string(decisionRouteTarget), Slot: string(decisionRouteTarget), Reading: string(DeciderNotAsked), Fallback: true}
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
