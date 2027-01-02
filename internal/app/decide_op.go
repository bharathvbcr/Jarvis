package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

const (
	decideJobTimeout   = 30 * time.Second
	maxDecideQuestions = 16
	defaultDecideTask  = "jarvis.decide"
)

var (
	defaultPredicateOptions = []string{"true", "false"}
	defaultScoreOptions     = []string{"1", "2", "3", "4", "5"}
)

// DecideQuestion is one typed bounded question in a jarvis.decide batch.
// Rule 7 invariant: Options are closed and caller-supplied (or closed defaults
// for predicate/score). Answers never authorize actions or bypass approvals.
type DecideQuestion struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options,omitempty"`
}

// DecideRequest asks jarvis.decide to evaluate one or more typed bounded
// questions against either a live/recorded run observation or a read-only
// standalone snapshot of a tenant window.
type DecideRequest struct {
	RunID         string           `json:"run_id,omitempty"`
	ObservationID string           `json:"observation_id,omitempty"`
	Tenant        string           `json:"tenant,omitempty"`
	PID           uint32           `json:"pid,omitempty"`
	Task          string           `json:"task,omitempty"`
	Questions     []DecideQuestion `json:"questions"`
	Provider      string           `json:"provider,omitempty"`
	Model         string           `json:"model,omitempty"`
	BaseURL       string           `json:"base_url,omitempty"`
	TimeoutMS     int64            `json:"timeout_ms,omitempty"`
}

// DecideSlotResult is the per-slot outcome of a jarvis.decide evaluation,
// including backend identifier, latency, cost, and optional Lappi or Jev
// calibration metadata from internal/decide/types.go.
type DecideSlotResult struct {
	Name           string                `json:"name"`
	Type           string                `json:"type"`
	Reading        decide.Reading        `json:"reading"`
	Value          string                `json:"value,omitempty"`
	Backend        string                `json:"backend,omitempty"`
	LatencyMS      int64                 `json:"latency_ms"`
	CostUSD        float64               `json:"cost_usd,omitzero"`
	Lappi          *decide.LappiCalib    `json:"lappi,omitzero"`
	Jev            *decide.JevCalib      `json:"jev,omitzero"`
	NotAskedReason decide.NotAskedReason `json:"not_asked_reason,omitempty"`
	Detail         string                `json:"detail,omitempty"`
}

// DecideResponse is the structured reply returned by jarvis.decide.
type DecideResponse struct {
	Task          string             `json:"task"`
	RunID         string             `json:"run_id,omitempty"`
	ObservationID string             `json:"observation_id,omitempty"`
	Tenant        string             `json:"tenant,omitempty"`
	Window        string             `json:"window,omitempty"`
	Backend       string             `json:"backend,omitempty"`
	TotalCostUSD  float64            `json:"total_cost_usd,omitzero"`
	LatencyMS     int64              `json:"latency_ms"`
	Slots         []DecideSlotResult `json:"slots"`
}

type normalizedDecideQuestion struct {
	name    string
	qtype   string
	prompt  string
	options []string
}

func (r DecideRequest) validate() (string, []normalizedDecideQuestion, time.Duration, error) {
	hasRun := strings.TrimSpace(r.RunID) != ""
	hasTenant := strings.TrimSpace(r.Tenant) != ""
	switch {
	case hasRun && hasTenant:
		return "", nil, 0, errors.New("specify either run_id or tenant, not both")
	case !hasRun && !hasTenant:
		return "", nil, 0, errors.New("specify either run_id or tenant")
	case !hasRun && strings.TrimSpace(r.ObservationID) != "":
		return "", nil, 0, errors.New("observation_id requires run_id")
	}
	task := strings.TrimSpace(r.Task)
	if task == "" {
		task = defaultDecideTask
	}
	if len(task) > decide.MaxTaskBytes {
		return "", nil, 0, fmt.Errorf("task is %d bytes, max %d", len(task), decide.MaxTaskBytes)
	}
	if len(r.Questions) == 0 {
		return "", nil, 0, errors.New("at least one question is required")
	}
	if len(r.Questions) > maxDecideQuestions {
		return "", nil, 0, fmt.Errorf("too many questions (%d, max %d)", len(r.Questions), maxDecideQuestions)
	}
	seen := make(map[string]bool, len(r.Questions))
	norm := make([]normalizedDecideQuestion, 0, len(r.Questions))
	for i, q := range r.Questions {
		name := strings.TrimSpace(q.Name)
		if name == "" {
			return "", nil, 0, fmt.Errorf("questions[%d]: name is required", i)
		}
		if seen[name] {
			return "", nil, 0, fmt.Errorf("questions[%d]: duplicate question name %q", i, name)
		}
		seen[name] = true
		prompt := strings.TrimSpace(q.Prompt)
		if prompt == "" {
			return "", nil, 0, fmt.Errorf("questions[%d] (%s): prompt is required", i, name)
		}
		qtype := strings.ToLower(strings.TrimSpace(q.Type))
		var opts []string
		switch qtype {
		case "predicate":
			if len(q.Options) == 0 {
				opts = append([]string(nil), defaultPredicateOptions...)
			} else {
				if len(q.Options) != 2 {
					return "", nil, 0, fmt.Errorf("questions[%d] (%s): predicate options must have exactly 2 values", i, name)
				}
				opts = append([]string(nil), q.Options...)
			}
		case "choice":
			if len(q.Options) < 2 || len(q.Options) > decide.MaxOptions {
				return "", nil, 0, fmt.Errorf("questions[%d] (%s): choice requires 2..%d options", i, name, decide.MaxOptions)
			}
			opts = append([]string(nil), q.Options...)
		case "score":
			if len(q.Options) == 0 {
				opts = append([]string(nil), defaultScoreOptions...)
			} else {
				if len(q.Options) < 2 || len(q.Options) > decide.MaxOptions {
					return "", nil, 0, fmt.Errorf("questions[%d] (%s): score requires 2..%d options", i, name, decide.MaxOptions)
				}
				opts = append([]string(nil), q.Options...)
			}
		default:
			return "", nil, 0, fmt.Errorf("questions[%d] (%s): unsupported question type %q (want predicate, choice, or score)", i, name, q.Type)
		}
		probe := decide.Question{
			Task:   task,
			Prompt: prompt,
			Slots:  []decide.Slot{{Name: name, Options: opts}},
		}
		if err := decide.ValidateQuestion(probe); err != nil {
			return "", nil, 0, fmt.Errorf("questions[%d] (%s): %w", i, name, err)
		}
		norm = append(norm, normalizedDecideQuestion{
			name:    name,
			qtype:   qtype,
			prompt:  prompt,
			options: opts,
		})
	}
	timeout := decideJobTimeout
	if r.TimeoutMS < 0 {
		return "", nil, 0, errors.New("timeout_ms must be non-negative")
	}
	if r.TimeoutMS > 0 {
		timeout = min(time.Duration(r.TimeoutMS)*time.Millisecond, decideJobTimeout)
	}
	return task, norm, timeout, nil
}

// Decide evaluates a batch of bounded predicate, choice, or score questions
// against a run observation or standalone read-only tenant snapshot using
// decide.Router. It is strictly read-only and never authorizes actions.
func (a *App) Decide(ctx context.Context, req DecideRequest) (DecideResponse, error) {
	task, questions, timeout, err := req.validate()
	if err != nil {
		return DecideResponse{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	totalStart := time.Now()
	obs, err := a.resolveDecideObservation(runCtx, req)
	if err != nil {
		return DecideResponse{}, err
	}

	router, err := a.openStandaloneDecideRouter(runCtx, req)
	if err != nil {
		return DecideResponse{}, err
	}

	scrubber := a.newScrubber()
	rawContext := summarizeSanitizedContext(task, &obs)
	if scrubber != nil {
		rawContext = []byte(scrubber.Clean(string(rawContext)))
	}
	if len(rawContext) > decide.MaxContextBytes {
		rawContext = rawContext[:decide.MaxContextBytes]
	}

	facts := map[string]string{}
	if obs.Surface.Title != "" {
		facts["window"] = obs.Surface.Title
	}
	if req.Tenant != "" {
		facts["tenant"] = req.Tenant
	}

	slots := make([]DecideSlotResult, len(questions))
	var wg sync.WaitGroup
	for i, q := range questions {
		wg.Go(func() {
			slotStart := time.Now()
			dq := decide.Question{
				Task:    task,
				Prompt:  q.prompt,
				Context: rawContext,
				Slots:   []decide.Slot{{Name: q.name, Options: q.options}},
				Facts:   facts,
			}
			ans, routeErr := router.Route(runCtx, dq)
			latencyMS := max(time.Since(slotStart).Milliseconds(), 0)
			if routeErr != nil {
				slots[i] = DecideSlotResult{
					Name:      q.name,
					Type:      q.qtype,
					Reading:   decide.Unavailable,
					LatencyMS: latencyMS,
					Detail:    routeErr.Error(),
				}
				return
			}
			rd := ans.Slots[q.name]
			slots[i] = DecideSlotResult{
				Name:           q.name,
				Type:           q.qtype,
				Reading:        rd.Reading,
				Value:          rd.Value,
				Backend:        ans.SlotBackend[q.name],
				LatencyMS:      latencyMS,
				CostUSD:        ans.CostUSD,
				Lappi:          rd.Lappi,
				Jev:            rd.Jev,
				NotAskedReason: rd.NotAskedReason,
				Detail:         rd.Detail,
			}
		})
	}
	wg.Wait()

	var totalCost float64
	var backends []string
	for _, s := range slots {
		totalCost += s.CostUSD
		if s.Backend != "" && !slices.Contains(backends, s.Backend) {
			backends = append(backends, s.Backend)
		}
	}

	return DecideResponse{
		Task:          task,
		RunID:         strings.TrimSpace(req.RunID),
		ObservationID: obs.ID,
		Tenant:        strings.TrimSpace(req.Tenant),
		Window:        obs.Surface.Title,
		Backend:       strings.Join(backends, "+"),
		TotalCostUSD:  totalCost,
		LatencyMS:     max(time.Since(totalStart).Milliseconds(), 0),
		Slots:         slots,
	}, nil
}

func (a *App) resolveDecideObservation(ctx context.Context, req DecideRequest) (computer.Observation, error) {
	if runID := strings.TrimSpace(req.RunID); runID != "" {
		e, err := a.entry(runID)
		if err != nil {
			return computer.Observation{}, err
		}
		obsID := strings.TrimSpace(req.ObservationID)
		e.mu.Lock()
		var liveObs *computer.Observation
		if e.view.Observation != nil {
			cp := *e.view.Observation
			liveObs = &cp
		}
		e.mu.Unlock()
		if obsID == "" {
			if liveObs == nil {
				return computer.Observation{}, fmt.Errorf("run %s has no observation yet", runID)
			}
			return *liveObs, nil
		}
		if liveObs != nil && liveObs.ID == obsID {
			return *liveObs, nil
		}
		return a.frame(ctx, runID, obsID)
	}

	tenant := strings.TrimSpace(req.Tenant)
	if a.decideObserveHook != nil {
		return a.decideObserveHook(ctx, tenant, req.PID)
	}
	binding, err := a.profile(tenant)
	if err != nil {
		return computer.Observation{}, err
	}
	snapshotID, err := identifier()
	if err != nil {
		return computer.Observation{}, err
	}
	as, err := a.openAppSession(ctx, appSessionOptions{
		RunID:               "decide-" + snapshotID,
		Application:         binding.Profile.Application,
		Tenant:              tenant,
		PID:                 req.PID,
		Mode:                computer.ModeDryRun,
		ReadOnlyTargets:     binding.Profile.ReadOnlyTargets,
		WindowMatcher:       binding.Profile.windowMatcher(),
		Sandbox:             binding.Policy.CompileSandboxManifest(),
		IgnoreCleanupErrors: true,
	})
	if err != nil {
		return computer.Observation{}, err
	}
	defer as.close(nil, nil)
	return as.client.Observe(ctx, as.session)
}

func (a *App) openStandaloneDecideRouter(ctx context.Context, req DecideRequest) (*decide.Router, error) {
	if a.decideRouterHook != nil {
		r, err := a.decideRouterHook(ctx, req)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, errors.New("no decide router available")
		}
		return r, nil
	}

	configs, err := a.resolveDecideBackendConfigs(req)
	if err != nil {
		return nil, err
	}
	scrubber := a.newScrubber()
	clean := scrubber.Clean
	var ledger *budget.Ledger
	var backends []decide.Backend

	for _, cfg := range configs {
		switch cfg.Kind {
		case DeciderKindLappi:
			b, err := newLappiDeciderBackend(cfg)
			if err != nil {
				return nil, err
			}
			backends = append(backends, &deciderBackendAdapter{backend: b})
		case DeciderKindJev:
			key := authKey(cfg.Name, cfg.Provider, cfg.Model)
			if a.rejectedKeys.has(key) {
				continue
			}
			if _, err := llmrouter.Credential(a.credentials, cfg.target()); err != nil {
				continue
			}
			var auth budget.Authorizer
			if !llmrouter.PriceOf(cfg.target()).ZeroCost {
				if ledger == nil {
					ledger, err = openCampaignLedger(ctx, a.cfg.Root)
					if err != nil {
						return nil, err
					}
				}
				auth, err = roleAuthorizer(ctx, a.cfg.Root, RoleDecider, cfg.Name, cfg.DailyCapUSD, ledger)
				if err != nil {
					return nil, err
				}
			}
			b, err := newJevDeciderBackend(cfg, a.credentials, auth)
			if err != nil {
				return nil, err
			}
			backends = append(backends, &deciderBackendAdapter{
				backend:  b,
				rejected: func() { a.rejectedKeys.set(key) },
			})
		case DeciderKindLLM:
			key := authKey(cfg.Name, cfg.Provider, cfg.Model)
			if a.rejectedKeys.has(key) {
				continue
			}
			if _, err := llmrouter.Credential(a.credentials, cfg.target()); err != nil {
				continue
			}
			var auth budget.Authorizer
			if !llmrouter.PriceOf(cfg.target()).ZeroCost {
				if ledger == nil {
					ledger, err = openCampaignLedger(ctx, a.cfg.Root)
					if err != nil {
						return nil, err
					}
				}
				auth, err = roleAuthorizer(ctx, a.cfg.Root, RoleDecider, cfg.Name, cfg.DailyCapUSD, ledger)
				if err != nil {
					return nil, err
				}
			}
			opened, err := llmrouter.Open(cfg.target(), a.credentials, auth, clean)
			if err != nil {
				return nil, fmt.Errorf("decider %q: %w", cfg.Name, err)
			}
			backends = append(backends, &llmDecideBackend{
				name:     cfg.Name,
				provider: opened.Provider,
				model:    opened.Target.Model,
				clean:    clean,
				rejected: func() { a.rejectedKeys.set(key) },
			})
		}
	}
	return decide.NewRouter(backends...), nil
}

func (a *App) resolveDecideBackendConfigs(req DecideRequest) ([]DeciderBackendConfig, error) {
	hasOverride := strings.TrimSpace(req.Provider) != "" || strings.TrimSpace(req.Model) != "" || strings.TrimSpace(req.BaseURL) != ""
	if !hasOverride {
		return a.ModelProfile().Decider.EffectiveBackends(), nil
	}
	if llmrouter.IsFixture(strings.TrimSpace(req.Provider)) {
		return nil, errors.New("jarvis.decide does not support fixture provider")
	}
	chain := a.ModelProfile().Decider.EffectiveBackends()
	base := DeciderBackendConfig{Kind: DeciderKindLLM}
	for _, b := range chain {
		if b.Kind == DeciderKindLLM {
			base = b
			break
		}
	}
	target, err := overrideTarget(base.target(), req.Provider, req.Model, req.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("decide override: %w", err)
	}
	target, err = target.Normalize()
	if err != nil {
		return nil, fmt.Errorf("decide override: %w", err)
	}
	chosen, err := replaceDeciderTarget(base, target)
	if err != nil {
		return nil, fmt.Errorf("decide override: %w", err)
	}
	return []DeciderBackendConfig{chosen}, nil
}

// deciderBackendAdapter adapts a single-slot DeciderBackend (Lappi or Jev)
// into a decide.Backend so jarvis.decide can route through decide.Router
// while preserving LappiCalib and JevCalib metadata.
type deciderBackendAdapter struct {
	backend  DeciderBackend
	rejected func()
}

var _ decide.Backend = (*deciderBackendAdapter)(nil)

func (d *deciderBackendAdapter) Name() string {
	return cmp.Or(d.backend.Name(), d.backend.Provider())
}

func (d *deciderBackendAdapter) Serves(string) bool { return d.backend != nil }

func (d *deciderBackendAdapter) Decide(ctx context.Context, q decide.Question) (decide.Answer, error) {
	slots := make(map[string]decide.SlotReading, len(q.Slots))
	var totalCost float64
	for _, s := range q.Slots {
		res, err := d.backend.Decide(ctx, DeciderQuestion{
			Task:        q.Task,
			Prompt:      q.Prompt,
			ContextText: string(q.Context),
			Options:     s.Options,
			RecordID:    q.RecordID,
		})
		totalCost += cleanDeciderCost(res.CostUSD)
		if err != nil {
			if errors.Is(err, ErrDeciderAuth) {
				if d.rejected != nil {
					d.rejected()
				}
				return decide.Answer{Backend: d.Name(), CostUSD: totalCost}, fmt.Errorf("%w: %w", decide.ErrAuth, err)
			}
			return decide.Answer{Backend: d.Name(), CostUSD: totalCost}, err
		}
		slots[s.Name] = convertDeciderSlotReading(res.Reading)
	}
	return decide.Answer{
		Backend: d.Name(),
		Slots:   slots,
		CostUSD: totalCost,
	}, nil
}

func convertDeciderSlotReading(rd DeciderSlotReading) decide.SlotReading {
	out := decide.SlotReading{
		Reading: decide.Reading(rd.Reading),
		Value:   rd.Value,
		Detail:  rd.Detail,
	}
	if out.Reading == decide.Answered {
		if rd.Score != nil {
			out.Lappi = &decide.LappiCalib{
				Score:        *rd.Score,
				ConformalSet: append([]string(nil), rd.ConformalSet...),
			}
		} else if rd.Probability != nil {
			out.Jev = &decide.JevCalib{
				Probability: *rd.Probability,
			}
		}
	}
	return out
}

func (a *App) configureDecide(register opRegistrar) error {
	return register("jarvis.decide", asyncHandler(a, "jarvis.decide", decideJobTimeout, a.Decide))
}
