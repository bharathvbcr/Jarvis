package app

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ModelProfileSchemaVersion is the current schema version for workspace model profiles.
const ModelProfileSchemaVersion = 1

// ModelRole identifies whether a model configuration serves discovery planning
// or bounded recovery/verification decisions.
type ModelRole string

const (
	RolePlanner ModelRole = "planner"
	RoleDecider ModelRole = "decider"
)

// Provider names, from the one provider layer.
const (
	ProviderGemini       = llmrouter.Gemini
	ProviderAnthropic    = llmrouter.Anthropic
	ProviderBedrock      = llmrouter.Bedrock
	ProviderXAI          = llmrouter.XAI
	ProviderLocal        = llmrouter.Local
	ProviderOpenAICompat = llmrouter.OpenAICompat
	ProviderOpenRouter   = llmrouter.OpenRouter
	ProviderFixture      = llmrouter.Fixture

	DeciderKindLLM   = "llm"
	DeciderKindJev   = "jev"
	DeciderKindLappi = "lappi"
	DeciderKindLocal = "local"

	DeciderWireSystemOne = ""
	DeciderWireGemini    = "gemini"

	defaultOpenRouterDecisionsEndpoint = "https://openrouter.ai/api/alpha/decisions"
	defaultOpenRouterDecisionsModel    = "typesafe/jev-1.13"
)

// ModelProfile separates Jarvis's model layer into independent planner
// (multi-step workflow discovery) and decider (bounded recovery/verification)
// roles. When no custom profile is configured, both roles default to
// gemini / gemini-3.8-flash.
type ModelProfile struct {
	SchemaVersion int           `json:"schema_version"`
	Planner       PlannerConfig `json:"planner"`
	Decider       DeciderConfig `json:"decider"`
}

// PlannerConfig configures the multimodal planner used by App.Discover.
type PlannerConfig struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	Endpoint         string  `json:"endpoint,omitempty"`
	Region           string  `json:"region,omitempty"`
	KeyEnv           string  `json:"key_env,omitempty"`
	DailyCapUSD      float64 `json:"daily_cap_usd,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
	ContextWindow    int     `json:"context_window,omitempty"`
	MaxOutputTokens  int     `json:"max_output_tokens,omitempty"`
}

// DeciderBackendConfig configures one bounded multiple-choice decider backend
// (an LLM provider adapter, a Vani-style HTTP Decisions API backend, or a Lappi
// Unix-socket backend).
type DeciderBackendConfig struct {
	Name             string  `json:"name,omitempty"`
	Kind             string  `json:"kind,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	Model            string  `json:"model,omitempty"`
	Endpoint         string  `json:"endpoint,omitempty"`
	Socket           string  `json:"socket,omitempty"`
	Wire             string  `json:"wire,omitempty"`
	Region           string  `json:"region,omitempty"`
	KeyEnv           string  `json:"key_env,omitempty"`
	DailyCapUSD      float64 `json:"daily_cap_usd,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
	ContextWindow    int     `json:"context_window,omitempty"`
	MaxOutputTokens  int     `json:"max_output_tokens,omitempty"`
	TimeoutMS        int64   `json:"timeout_ms,omitempty"`
}

// DeciderConfig configures the decider router used by App.Assist and bounded
// verification choices. Operators may configure either a single inline backend
// or an ordered Backends fallback chain, plus an optional non-acting Shadow
// backend.
type DeciderConfig struct {
	DeciderBackendConfig
	Backends      []DeciderBackendConfig `json:"backends,omitempty"`
	Shadow        *DeciderBackendConfig  `json:"shadow,omitempty"`
	TimeoutMS     int64                  `json:"timeout_ms,omitempty"`
	ShadowGraceMS int64                  `json:"shadow_grace_ms,omitempty"`
}

// ModelProfileSummary is a safe, credential-free summary exposed by jarvis doctor.
type ModelProfileSummary struct {
	PlannerProvider string   `json:"planner_provider"`
	PlannerModel    string   `json:"planner_model"`
	DeciderBackends []string `json:"decider_backends"`
	ShadowBackend   string   `json:"shadow_backend,omitempty"`
}

// DefaultModelProfile returns the backward-compatible default workspace profile
// (gemini / gemini-3.8-flash for both planner and decider).
func DefaultModelProfile() ModelProfile {
	return ModelProfile{
		SchemaVersion: ModelProfileSchemaVersion,
		Planner: PlannerConfig{
			Provider: ProviderGemini,
			Model:    DiscoveryModel,
		},
		Decider: DeciderConfig{
			DeciderBackendConfig: DeciderBackendConfig{
				Name:     "gemini",
				Kind:     DeciderKindLLM,
				Provider: ProviderGemini,
				Model:    DiscoveryModel,
			},
		},
	}
}

// keyEnvs names the variables the profile takes keys from.
func (p ModelProfile) keyEnvs() []string {
	names := []string{p.Planner.KeyEnv, p.Decider.KeyEnv}
	for _, b := range p.Decider.Backends {
		names = append(names, b.KeyEnv)
	}
	if p.Decider.Shadow != nil {
		names = append(names, p.Decider.Shadow.KeyEnv)
	}
	return names
}

// newScrubber removes every credential this App can hold: the resolver's, and
// those the profile names in key_env, which no resolver slot has.
func (a *App) newScrubber() *credentials.Scrubber {
	s := credentials.NewScrubber()
	s.WatchAll(a.credentials)
	for _, name := range a.ModelProfile().keyEnvs() {
		llmrouter.WatchKeyEnv(s, name)
	}
	return s
}

func modelProfilePath(root string) string {
	return filepath.Join(root, ".local", "model-profile.json")
}

// LoadModelProfile loads <root>/.local/model-profile.json if present, or
// returns DefaultModelProfile() when the file does not exist.
func LoadModelProfile(root string) (ModelProfile, error) {
	path := modelProfilePath(root)
	raw, err := readBounded(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultModelProfile(), nil
	}
	if err != nil {
		return ModelProfile{}, err
	}
	var p ModelProfile
	if err := workflow.DecodeStrict(raw, &p); err != nil {
		return ModelProfile{}, fmt.Errorf("model profile %s: %w", path, err)
	}
	p, err = p.NormalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("model profile %s: %w", path, err)
	}
	return p, nil
}

// SaveModelProfile validates and atomically persists p to <root>/.local/model-profile.json.
func SaveModelProfile(root string, p ModelProfile) (ModelProfile, error) {
	normalized, err := p.NormalizeAndValidate()
	if err != nil {
		return ModelProfile{}, err
	}
	if err := writeJSON(modelProfilePath(root), normalized); err != nil {
		return ModelProfile{}, err
	}
	return normalized, nil
}

func (c PlannerConfig) target() llmrouter.Target {
	return llmrouter.Target{
		Provider: c.Provider, Model: c.Model, Endpoint: c.Endpoint, Region: c.Region, KeyEnv: c.KeyEnv,
		InputUSDPerMTok: c.InputUSDPerMTok, OutputUSDPerMTok: c.OutputUSDPerMTok,
		ContextWindow: c.ContextWindow, MaxOutputTokens: c.MaxOutputTokens,
	}
}

func (c PlannerConfig) withTarget(t llmrouter.Target) PlannerConfig {
	return PlannerConfig{
		Provider: t.Provider, Model: t.Model, Endpoint: t.Endpoint, Region: t.Region, KeyEnv: t.KeyEnv,
		InputUSDPerMTok: t.InputUSDPerMTok, OutputUSDPerMTok: t.OutputUSDPerMTok,
		ContextWindow: t.ContextWindow, MaxOutputTokens: t.MaxOutputTokens,
		DailyCapUSD: c.DailyCapUSD,
	}
}

func (b DeciderBackendConfig) target() llmrouter.Target {
	return llmrouter.Target{
		Provider: b.Provider, Model: b.Model, Endpoint: b.Endpoint, Region: b.Region, KeyEnv: b.KeyEnv,
		InputUSDPerMTok: b.InputUSDPerMTok, OutputUSDPerMTok: b.OutputUSDPerMTok,
		ContextWindow: b.ContextWindow, MaxOutputTokens: b.MaxOutputTokens,
	}
}

func (b DeciderBackendConfig) withTarget(t llmrouter.Target) DeciderBackendConfig {
	b.Provider, b.Model, b.Endpoint, b.Region, b.KeyEnv = t.Provider, t.Model, t.Endpoint, t.Region, t.KeyEnv
	b.InputUSDPerMTok, b.OutputUSDPerMTok = t.InputUSDPerMTok, t.OutputUSDPerMTok
	b.ContextWindow, b.MaxOutputTokens = t.ContextWindow, t.MaxOutputTokens
	return b
}

// overrideTarget applies one request's provider, model and endpoint to a
// configured target. Settings that described what was replaced go with it: rates
// belong to a model on a host, and key_env to a host.
func overrideTarget(base llmrouter.Target, provider, model, endpoint string) (llmrouter.Target, error) {
	p, m, err := llmrouter.ParseProvider(provider)
	if err != nil {
		return llmrouter.Target{}, err
	}
	if explicit := strings.TrimSpace(model); explicit != "" {
		m = explicit
	}
	if p != "" && p != base.Provider {
		base = llmrouter.Target{Provider: p}
	}
	if m != "" && m != base.Model {
		base.Model = m
		base.InputUSDPerMTok, base.OutputUSDPerMTok, base.ContextWindow, base.MaxOutputTokens = 0, 0, 0, 0
	}
	if ep := strings.TrimSpace(endpoint); ep != "" && strings.TrimRight(ep, "/") != base.Endpoint {
		base.Endpoint, base.KeyEnv = ep, ""
		base.InputUSDPerMTok, base.OutputUSDPerMTok, base.ContextWindow, base.MaxOutputTokens = 0, 0, 0, 0
	}
	return base, nil
}

// NormalizeAndValidate applies defaults and validates every planner and decider
// setting, including loopback-only plain HTTP and strict host-to-key constraints.
func (p ModelProfile) NormalizeAndValidate() (ModelProfile, error) {
	if p.SchemaVersion == 0 {
		p.SchemaVersion = ModelProfileSchemaVersion
	}
	if p.SchemaVersion != ModelProfileSchemaVersion {
		return ModelProfile{}, fmt.Errorf("model profile schema_version %d, want %d", p.SchemaVersion, ModelProfileSchemaVersion)
	}
	planner, err := p.Planner.normalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("planner: %w", err)
	}
	decider, err := p.Decider.normalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("decider: %w", err)
	}
	return ModelProfile{
		SchemaVersion: p.SchemaVersion,
		Planner:       planner,
		Decider:       decider,
	}, nil
}

func (c PlannerConfig) normalizeAndValidate() (PlannerConfig, error) {
	provider, model, err := llmrouter.ParseProvider(c.Provider)
	if err != nil {
		return PlannerConfig{}, err
	}
	if llmrouter.IsFixture(provider) {
		if strings.TrimSpace(c.Model) == "" {
			c.Model = model
		}
		if c.Model == "" {
			c.Model = DiscoveryModel
		}
		return PlannerConfig{Provider: provider, Model: c.Model}, nil
	}
	t, err := c.target().Normalize()
	if err != nil {
		return PlannerConfig{}, err
	}
	c = c.withTarget(t)
	if err := validateDailyCap(c.DailyCapUSD, llmrouter.PriceOf(t).ZeroCost); err != nil {
		return PlannerConfig{}, err
	}
	return c, nil
}

func (c DeciderConfig) normalizeAndValidate() (DeciderConfig, error) {
	if c.TimeoutMS < 0 || c.TimeoutMS > maxDeciderTimeoutMS || c.ShadowGraceMS < 0 || c.ShadowGraceMS > maxDeciderTimeoutMS {
		return DeciderConfig{}, fmt.Errorf("timeout_ms and shadow_grace_ms must be within [0, %d]", maxDeciderTimeoutMS)
	}
	if len(c.Backends) > 0 {
		if c.DeciderBackendConfig != (DeciderBackendConfig{}) {
			return DeciderConfig{}, errors.New("set either backends or one inline backend, not both")
		}
		out := make([]DeciderBackendConfig, len(c.Backends))
		seen := map[string]bool{}
		for i, b := range c.Backends {
			nb, err := b.normalizeAndValidate(fmt.Sprintf("backend-%d", i+1))
			if err != nil {
				return DeciderConfig{}, fmt.Errorf("backends[%d]: %w", i, err)
			}
			if seen[nb.Name] {
				return DeciderConfig{}, fmt.Errorf("duplicate decider backend name %q", nb.Name)
			}
			seen[nb.Name] = true
			out[i] = nb
		}
		c.Backends = out
	} else {
		// Single inline backend shorthand; empty means gemini / gemini-3.8-flash.
		nb, err := c.DeciderBackendConfig.normalizeAndValidate("primary")
		if err != nil {
			return DeciderConfig{}, err
		}
		c.DeciderBackendConfig = nb
	}
	if c.Shadow != nil {
		ns, err := c.Shadow.normalizeAndValidate("shadow")
		if err != nil {
			return DeciderConfig{}, fmt.Errorf("shadow: %w", err)
		}
		c.Shadow = &ns
	}
	return c, nil
}

func (b DeciderBackendConfig) normalizeAndValidate(defaultName string) (DeciderBackendConfig, error) {
	b.Kind = strings.ToLower(strings.TrimSpace(b.Kind))
	b.Wire = strings.ToLower(strings.TrimSpace(b.Wire))
	b.Socket = strings.TrimSpace(b.Socket)
	if b.Kind == "" {
		switch name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(b.Provider)), ":"); {
		case b.Socket != "":
			b.Kind = DeciderKindLappi
		case name == ProviderOpenRouter:
			b.Kind = DeciderKindJev
		default:
			b.Kind = DeciderKindLLM
		}
	}
	if b.Kind != DeciderKindLappi && b.Socket != "" {
		return DeciderBackendConfig{}, errors.New("socket is only valid for a lappi decider")
	}
	if b.Kind != DeciderKindJev && b.Wire != "" {
		return DeciderBackendConfig{}, errors.New("wire is only valid for a jev decider")
	}
	zeroCost := false
	switch b.Kind {
	case DeciderKindLLM:
		t, err := b.target().Normalize()
		if err != nil {
			return DeciderBackendConfig{}, err
		}
		b = b.withTarget(t)
		zeroCost = llmrouter.PriceOf(t).ZeroCost
	case DeciderKindJev:
		t, err := b.normalizeJev()
		if err != nil {
			return DeciderBackendConfig{}, err
		}
		if b.Wire == "systemone" {
			b.Wire = DeciderWireSystemOne
		}
		b = b.withTarget(t)
		zeroCost = llmrouter.PriceOf(t).ZeroCost
	case DeciderKindLappi:
		if !filepath.IsAbs(b.Socket) {
			return DeciderBackendConfig{}, errors.New("lappi decider requires an absolute Unix socket path")
		}
		if b.Endpoint != "" || b.KeyEnv != "" || b.Region != "" {
			return DeciderBackendConfig{}, errors.New("a lappi decider talks to its socket only; remove endpoint, key_env and region")
		}
		b.Provider = DeciderKindLappi
		if b.Model == "" {
			b.Model = "lappi"
		}
		zeroCost = true
	case DeciderKindLocal:
		if b.Endpoint != "" || b.KeyEnv != "" || b.Region != "" {
			return DeciderBackendConfig{}, errors.New("a local decider runs offline; remove endpoint, key_env and region")
		}
		b.Provider = DeciderKindLocal
		if b.Model == "" {
			b.Model = DeciderKindLocal
		}
		zeroCost = true
	default:
		return DeciderBackendConfig{}, fmt.Errorf("unsupported decider kind %q (must be llm, jev, lappi, or local)", b.Kind)
	}
	if b.TimeoutMS < 0 || b.TimeoutMS > maxDeciderTimeoutMS {
		return DeciderBackendConfig{}, fmt.Errorf("timeout_ms must be within [0, %d]", maxDeciderTimeoutMS)
	}
	if err := validateDailyCap(b.DailyCapUSD, zeroCost); err != nil {
		return DeciderBackendConfig{}, err
	}
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" {
		b.Name = b.Provider
	}
	if b.Name == "" {
		b.Name = defaultName
	}
	return b, nil
}

// normalizeJev fills and checks a decisions-API target. Its endpoint is the full
// URL of the decisions call, not an OpenAI-style base, and its models are in no
// catalogue, so it takes the shared URL, key and rate checks one at a time.
func (b DeciderBackendConfig) normalizeJev() (llmrouter.Target, error) {
	if b.Wire != DeciderWireSystemOne && b.Wire != "systemone" && b.Wire != DeciderWireGemini {
		return llmrouter.Target{}, fmt.Errorf("unsupported jev wire %q", b.Wire)
	}
	provider, model, err := llmrouter.ParseProvider(b.Provider)
	if err != nil {
		return llmrouter.Target{}, err
	}
	if strings.TrimSpace(b.Model) != "" {
		model = strings.TrimSpace(b.Model)
	}
	if model == "" {
		model = defaultOpenRouterDecisionsModel
	}
	endpoint := b.Endpoint
	if endpoint == "" {
		if provider != "" && provider != ProviderOpenRouter {
			return llmrouter.Target{}, fmt.Errorf("endpoint is required for a jev decider on provider %q", provider)
		}
		endpoint = defaultOpenRouterDecisionsEndpoint
	}
	u, err := llmrouter.ParseEndpoint(endpoint)
	if err != nil {
		return llmrouter.Target{}, err
	}
	if provider == "" {
		switch {
		case b.Wire == DeciderWireGemini:
			provider = ProviderGemini
		case strings.EqualFold(u.Hostname(), "openrouter.ai"):
			provider = ProviderOpenRouter
		case llmrouter.IsLoopbackHost(u.Hostname()):
			provider = ProviderLocal
		default:
			provider = ProviderOpenAICompat
		}
	}
	if llmrouter.IsFixture(provider) || provider == ProviderBedrock {
		return llmrouter.Target{}, fmt.Errorf("provider %q has no decisions API", provider)
	}
	// Normalize as a generic endpoint: that applies the URL, key and rate rules
	// without looking the model up in a catalogue.
	generic := b.target()
	generic.Provider, generic.Model, generic.Endpoint, generic.KeyEnv = ProviderOpenAICompat, model, endpoint, ""
	t, err := generic.Normalize()
	if err != nil {
		return llmrouter.Target{}, err
	}
	if llmrouter.IsLocal(provider) && !llmrouter.IsLoopbackEndpoint(t.Endpoint) {
		return llmrouter.Target{}, fmt.Errorf("provider %q only serves loopback endpoints; use %s for a remote server", provider, ProviderOpenAICompat)
	}
	if err := llmrouter.ValidateKeyEnv(b.KeyEnv, provider, t.Endpoint); err != nil {
		return llmrouter.Target{}, err
	}
	t.Provider, t.KeyEnv = provider, b.KeyEnv
	return t, nil
}

// maxDeciderTimeoutMS is the whole assisted-recovery deadline.
const maxDeciderTimeoutMS = int64(assistTimeout / time.Millisecond)

// validateDailyCap refuses a cap that could not be enforced: a local server
// without rates costs nothing, so a cap on it would never fire.
func validateDailyCap(capUSD float64, zeroCost bool) error {
	if math.IsNaN(capUSD) || capUSD < 0 || capUSD > maxDailyCapUSD {
		return fmt.Errorf("daily_cap_usd must be within [0, %d]", maxDailyCapUSD)
	}
	if capUSD > 0 && zeroCost {
		return errors.New("daily_cap_usd needs input_usd_per_mtok and output_usd_per_mtok on a server that is otherwise free")
	}
	return nil
}

// EffectiveBackends returns the ordered primary+fallback decider chain.
func (c DeciderConfig) EffectiveBackends() []DeciderBackendConfig {
	if len(c.Backends) > 0 {
		return append([]DeciderBackendConfig(nil), c.Backends...)
	}
	return []DeciderBackendConfig{c.DeciderBackendConfig}
}

// Summary returns a credential-free summary for jarvis doctor.
func (p ModelProfile) Summary() ModelProfileSummary {
	backends := p.Decider.EffectiveBackends()
	names := make([]string, len(backends))
	for i, b := range backends {
		names[i] = fmt.Sprintf("%s:%s", b.Provider, b.Model)
	}
	out := ModelProfileSummary{
		PlannerProvider: p.Planner.Provider,
		PlannerModel:    p.Planner.Model,
		DeciderBackends: names,
	}
	if p.Decider.Shadow != nil {
		out.ShadowBackend = fmt.Sprintf("%s:%s", p.Decider.Shadow.Provider, p.Decider.Shadow.Model)
	}
	return out
}

// ReferencedProviders returns the sorted deduplicated list of providers
// referenced across planner, decider primary/fallback chain, and shadow.
func (p ModelProfile) ReferencedProviders() []string {
	set := map[string]bool{}
	add := func(provider string) {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if provider != "" && !llmrouter.IsFixture(provider) {
			set[provider] = true
		}
	}
	add(p.Planner.Provider)
	for _, b := range p.Decider.EffectiveBackends() {
		add(b.Provider)
	}
	if p.Decider.Shadow != nil {
		add(p.Decider.Shadow.Provider)
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
