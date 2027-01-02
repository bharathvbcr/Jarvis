package voice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	// LiveProviderGemini selects Google's Gemini Multimodal Live API.
	LiveProviderGemini = "gemini"
	// LiveProviderOpenAI selects OpenAI's Realtime WebSocket API.
	LiveProviderOpenAI = "openai"
	// LiveProviderQwen selects Alibaba DashScope Qwen Omni Realtime WebSocket API.
	LiveProviderQwen = "qwen"
	// LiveProviderFixture selects an offline local fixture session.
	LiveProviderFixture = "fixture"
)

// LiveSessionConfig configures a LiveSession across all remote providers.
// It aliases GeminiLiveConfig so existing callers remain source-compatible.
type LiveSessionConfig = GeminiLiveConfig

// LiveProviderSpec describes one registered live voice provider.
type LiveProviderSpec struct {
	Name            string
	DefaultEndpoint string
	DefaultModel    string
	AllowedHosts    []string
	InputSampleRate int
	ValidateModel   func(string) error
	NewSession      func(LiveSessionConfig) LiveSession
}

var (
	plainLiveModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	geminiModelName    = regexp.MustCompile(`^(models/)?[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

func validateGeminiModel(model string) error {
	if !geminiModelName.MatchString(model) {
		return errors.New("live model must be a Gemini model id such as " + DefaultGeminiLiveModel)
	}
	return nil
}

func validateOpenAIModel(model string) error {
	if !plainLiveModelName.MatchString(model) {
		return errors.New("live model must be an OpenAI Realtime model id such as " + DefaultOpenAIRealtimeModel)
	}
	return nil
}

func validateQwenModel(model string) error {
	if !plainLiveModelName.MatchString(model) {
		return errors.New("live model must be a Qwen Omni model id such as " + DefaultQwenOmniModel)
	}
	return nil
}

func validateFixtureModel(model string) error {
	if model == "" {
		return nil
	}
	if !plainLiveModelName.MatchString(model) {
		return errors.New("fixture live model must be a plain identifier")
	}
	return nil
}

var liveProviderRegistry = map[string]LiveProviderSpec{
	LiveProviderGemini: {
		Name:            LiveProviderGemini,
		DefaultEndpoint: DefaultGeminiLiveEndpoint,
		DefaultModel:    DefaultGeminiLiveModel,
		AllowedHosts:    []string{liveAPIHost},
		InputSampleRate: TargetSampleRate,
		ValidateModel:   validateGeminiModel,
		NewSession: func(cfg LiveSessionConfig) LiveSession {
			return NewGeminiLiveSession(cfg)
		},
	},
	LiveProviderOpenAI: {
		Name:            LiveProviderOpenAI,
		DefaultEndpoint: DefaultOpenAIRealtimeEndpoint,
		DefaultModel:    DefaultOpenAIRealtimeModel,
		AllowedHosts:    []string{openAIRealtimeHost},
		InputSampleRate: OpenAIRealtimeSampleRate,
		ValidateModel:   validateOpenAIModel,
		NewSession: func(cfg LiveSessionConfig) LiveSession {
			return NewOpenAIRealtimeSession(cfg)
		},
	},
	LiveProviderQwen: {
		Name:            LiveProviderQwen,
		DefaultEndpoint: DefaultQwenOmniEndpoint,
		DefaultModel:    DefaultQwenOmniModel,
		AllowedHosts:    []string{qwenOmniIntlHost, qwenOmniCNHost},
		InputSampleRate: QwenOmniSampleRate,
		ValidateModel:   validateQwenModel,
		NewSession: func(cfg LiveSessionConfig) LiveSession {
			return NewQwenOmniSession(cfg)
		},
	},
	LiveProviderFixture: {
		Name:            LiveProviderFixture,
		DefaultEndpoint: "",
		DefaultModel:    "fixture",
		AllowedHosts:    nil,
		InputSampleRate: TargetSampleRate,
		ValidateModel:   validateFixtureModel,
		NewSession: func(cfg LiveSessionConfig) LiveSession {
			return NewFixtureLiveSession(cfg)
		},
	},
}

// LiveProviders returns every registered live provider name in a stable order.
func LiveProviders() []string {
	return []string{LiveProviderGemini, LiveProviderOpenAI, LiveProviderQwen, LiveProviderFixture}
}

// LookupLiveProvider looks up a live provider specification by name.
func LookupLiveProvider(name string) (LiveProviderSpec, bool) {
	spec, ok := liveProviderRegistry[strings.ToLower(strings.TrimSpace(name))]
	return spec, ok
}

// ValidateLiveEndpointForProvider validates rawURL against provider's allowlisted
// remote TLS hosts or strict literal loopback addresses (127.0.0.1, ::1).
func ValidateLiveEndpointForProvider(provider, rawURL string) error {
	spec, ok := LookupLiveProvider(provider)
	if !ok {
		return fmt.Errorf("unknown live provider %q", provider)
	}
	if spec.Name == LiveProviderFixture {
		if strings.TrimSpace(rawURL) != "" {
			return errors.New("fixture live provider does not accept a remote endpoint")
		}
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("invalid live endpoint URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("live endpoint must not carry credentials, a query, or a fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return errors.New("live endpoint scheme must be ws or wss")
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && isStrictLoopbackAddr(addr) {
		return nil
	}
	if scheme == "wss" && (u.Port() == "" || u.Port() == "443") {
		host := strings.ToLower(u.Hostname())
		if slices.ContainsFunc(spec.AllowedHosts, func(allowed string) bool {
			return strings.EqualFold(host, allowed)
		}) {
			return nil
		}
	}
	return fmt.Errorf("live endpoint for %s must be wss://%s or a literal loopback address; the API key and audio are sent nowhere else",
		spec.Name, strings.Join(spec.AllowedHosts, " / wss://"))
}

// ValidateLiveModelForProvider validates model against provider's naming rules.
func ValidateLiveModelForProvider(provider, model string) error {
	spec, ok := LookupLiveProvider(provider)
	if !ok {
		return fmt.Errorf("unknown live provider %q", provider)
	}
	return spec.ValidateModel(model)
}

// NewLiveSession constructs an unconnected LiveSession for the named provider.
func NewLiveSession(provider string, cfg LiveSessionConfig) (LiveSession, error) {
	spec, ok := LookupLiveProvider(provider)
	if !ok {
		return nil, fmt.Errorf("unknown live provider %q", provider)
	}
	return spec.NewSession(cfg), nil
}

// FixtureLiveSession is an offline LiveSession that requires no network or key.
type FixtureLiveSession struct {
	events chan LiveEvent
	closed chan struct{}
	once   sync.Once
}

// NewFixtureLiveSession constructs an offline fixture LiveSession.
func NewFixtureLiveSession(_ LiveSessionConfig) *FixtureLiveSession {
	return &FixtureLiveSession{
		events: make(chan LiveEvent, 16),
		closed: make(chan struct{}),
	}
}

func (f *FixtureLiveSession) Connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case f.events <- LiveEvent{Kind: EventSetupComplete}:
	case <-f.closed:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (f *FixtureLiveSession) SendAudio(ctx context.Context, _ []byte, _ int) error {
	return ctx.Err()
}

func (f *FixtureLiveSession) SendFrame(ctx context.Context, _ []byte, _ string) error {
	return ctx.Err()
}

func (f *FixtureLiveSession) SendText(ctx context.Context, text string, endOfTurn bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !endOfTurn {
		return nil
	}
	reply := strings.TrimSpace(text)
	if reply == "" {
		reply = "Fixture ready."
	}
	for _, ev := range []LiveEvent{
		{Kind: EventOutputTranscript, Text: reply},
		{Kind: EventTurnComplete},
	} {
		select {
		case f.events <- ev:
		case <-f.closed:
			return io.ErrClosedPipe
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *FixtureLiveSession) SendToolResponse(ctx context.Context, _ []ToolResponse) error {
	return ctx.Err()
}

func (f *FixtureLiveSession) Events() <-chan LiveEvent { return f.events }
func (f *FixtureLiveSession) ResumptionHandle() string { return "" }

func (f *FixtureLiveSession) Close() error {
	f.once.Do(func() {
		close(f.closed)
		close(f.events)
	})
	return nil
}
