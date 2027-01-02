package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Price table names recorded in the evidence; llmrouter owns the tables.
const (
	campaignPriceRevision = llmrouter.GeminiPriceRevision
	catalogPriceRevision  = llmrouter.CatalogPriceRevision
	localPriceRevision    = llmrouter.LocalPriceRevision
)

// CampaignPriceRevision names the rate table a live Gemini run records.
const CampaignPriceRevision = campaignPriceRevision

// CampaignLedgerPrices returns the conservative rates of the default model.
func CampaignLedgerPrices() budget.Prices { return campaignLedgerPrices }

// campaignLedgerPrices are the default model's rates.
var campaignLedgerPrices = llmrouter.GeminiPrices

// Conservative Gemini Live multimodal token rates in nano-USD per token.
const (
	campaignLiveAudioInputRate  int64 = 3000  // $3.00 / 1M audio input tokens
	campaignLiveAudioOutputRate int64 = 12000 // $12.00 / 1M audio output tokens
	campaignLiveVideoInputRate  int64 = 3000  // $3.00 / 1M video/frame input tokens
)

// LiveMediaUsage holds per-modality token counts from a Gemini Live session
// turn for campaign budget metering.
type LiveMediaUsage struct {
	TextInputTokens   int `json:"text_input_tokens,omitempty"`
	TextOutputTokens  int `json:"text_output_tokens,omitempty"`
	AudioInputTokens  int `json:"audio_input_tokens,omitempty"`
	AudioOutputTokens int `json:"audio_output_tokens,omitempty"`
	VideoInputTokens  int `json:"video_input_tokens,omitempty"`
}

// ComputeLiveMediaChargeNanoUSD computes the conservative nano-USD charge for
// live text, audio, and video tokens.
func ComputeLiveMediaChargeNanoUSD(u LiveMediaUsage) (int64, error) {
	if u.TextInputTokens < 0 || u.TextOutputTokens < 0 ||
		u.AudioInputTokens < 0 || u.AudioOutputTokens < 0 ||
		u.VideoInputTokens < 0 {
		return 0, errors.New("live media token counts must be non-negative")
	}
	charge := int64(u.TextInputTokens)*campaignLedgerPrices.Input +
		int64(u.TextOutputTokens)*campaignLedgerPrices.Output +
		int64(u.AudioInputTokens)*campaignLiveAudioInputRate +
		int64(u.AudioOutputTokens)*campaignLiveAudioOutputRate +
		int64(u.VideoInputTokens)*campaignLiveVideoInputRate
	return charge, nil
}

// liveMediaUsage maps a server usage report onto priced modalities. Tokens the
// report counts but does not attribute to a modality are charged at the audio
// rate, the dearest one, so a partial breakdown cannot under-state a charge.
// Each report is charged as an increment; if the server's counts turn out to be
// cumulative within a session, that over-states and never under-states.
func liveMediaUsage(u voice.LiveUsage) LiveMediaUsage {
	out := LiveMediaUsage{
		TextInputTokens:   u.TextInputTokens,
		TextOutputTokens:  u.TextOutputTokens,
		AudioInputTokens:  u.AudioInputTokens,
		AudioOutputTokens: u.AudioOutputTokens,
		VideoInputTokens:  u.VideoInputTokens,
	}
	in := out.TextInputTokens + out.AudioInputTokens + out.VideoInputTokens
	out.AudioInputTokens += max(0, u.PromptTokens-in)
	produced := out.TextOutputTokens + out.AudioOutputTokens
	out.AudioOutputTokens += max(0, u.ResponseTokens-produced)
	// The total also counts reasoning, which neither side above includes.
	out.AudioOutputTokens += max(0, u.TotalTokens-max(u.PromptTokens, in)-max(u.ResponseTokens, produced))
	return out
}

// liveHoldNanoUSD is reserved before a live session connects and again after
// each charge. A live session reports what it used only afterwards, so the hold
// is what keeps the campaign cap enforced while tokens are still unreported.
const liveHoldNanoUSD int64 = 100_000_000

// liveMeter charges one Gemini Live session to the campaign ledger. It always
// carries one open reservation; when the ledger refuses the next one, charge
// returns the error and the session has to stop.
type liveMeter struct {
	ledger *budget.Ledger
	model  string

	mu         sync.Mutex
	id         uint64
	held       bool
	unreported bool // something billable happened since the last report
}

func newLiveMeter(ctx context.Context, ledger *budget.Ledger, model string) (*liveMeter, error) {
	if ledger == nil {
		return nil, errors.New("campaign ledger is required")
	}
	m := &liveMeter{ledger: ledger, model: model}
	return m, m.hold(ctx)
}

func (m *liveMeter) hold(ctx context.Context) error {
	id, err := m.ledger.Reserve(ctx, budget.ReserveRequest{Provider: "gemini", Model: m.model, AmountNanoUSD: liveHoldNanoUSD})
	if err != nil {
		return fmt.Errorf("reserve live voice budget: %w", err)
	}
	m.id, m.held = id, true
	return nil
}

// touch records that the session sent or received something not yet reported.
func (m *liveMeter) touch() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.unreported = true
	m.mu.Unlock()
}

// charge settles u against the open hold, then opens the next hold. The charge
// it returns was recorded even when err reports that the next hold was refused.
func (m *liveMeter) charge(ctx context.Context, u LiveMediaUsage) (int64, error) {
	charge, err := ComputeLiveMediaChargeNanoUSD(u)
	if err != nil {
		return 0, err
	}
	if charge == 0 {
		return 0, nil
	}
	if m == nil { // an offline session reported usage: refuse, never ignore it
		return 0, errors.New("live voice usage has no meter")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.held {
		if err := m.hold(ctx); err != nil {
			return 0, err
		}
	}
	if err := m.ledger.TransportResult(ctx, m.id, transport.AttemptResult{State: transport.AttemptAccepted, Status: 101}, false); err != nil {
		return 0, err
	}
	m.held = false
	if _, err := m.ledger.Settle(ctx, budget.SettleRequest{
		AttemptID: m.id, Provider: "gemini", Model: m.model, ChargeNanoUSD: charge,
		Usage: llm.Usage{
			InputTokens:  u.TextInputTokens + u.AudioInputTokens + u.VideoInputTokens,
			OutputTokens: u.TextOutputTokens + u.AudioOutputTokens,
		},
	}); err != nil {
		return 0, err
	}
	m.unreported = false
	return charge, m.hold(ctx)
}

// close resolves the last hold: released when everything was reported, kept as
// spent when the session ended with usage the server never reported.
func (m *liveMeter) close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.held {
		return nil
	}
	m.held = false
	state := transport.AttemptNotSent
	if m.unreported {
		state = transport.AttemptUnknown
	}
	return m.ledger.TransportResult(ctx, m.id, transport.AttemptResult{State: state}, false)
}

// campaignLedgerSoftCap bounds everything Jarvis has ever spent on models, for
// both roles, every provider and live voice together.
const campaignLedgerSoftCap = CampaignLedgerSoftCap

// CampaignLedgerSoftCap is the lifetime cap in nano-USD.
const CampaignLedgerSoftCap = 25_000_000_000

const (
	nanoUSDPerUSD  = 1_000_000_000
	maxDailyCapUSD = 1_000_000
)

func campaignLedgerPath(root string) string {
	return filepath.Join(root, ".local", "gemini-campaign.json")
}

func sanitizeLedgerKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "default"
	}
	return out
}

func effectiveCampaignCapNanoUSD(capNanoUSD int64) int64 {
	if capNanoUSD > 0 && capNanoUSD < campaignLedgerSoftCap {
		return capNanoUSD
	}
	return campaignLedgerSoftCap
}

// openCampaignLedger opens the campaign ledger, waiting for its file lock no
// longer than ctx allows. llmrouter prices each target it opens itself; the
// ledger's own policy prices any provider that reaches it another way, so none
// can be charged at an adapter's lower list price.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return openCampaignLedgerWithCap(ctx, root, campaignLedgerSoftCap)
}

func openCampaignLedgerWithCap(ctx context.Context, root string, capNanoUSD int64) (*budget.Ledger, error) {
	return budget.OpenWithLimits(ctx, campaignLedgerPath(root), budget.Limits{
		LifetimeNanoUSD: effectiveCampaignCapNanoUSD(capNanoUSD),
		PricePolicy:     llmrouter.LedgerPricePolicy(),
	})
}

func (a *App) openCampaignLedger(ctx context.Context) (*budget.Ledger, error) {
	return openCampaignLedgerWithCap(ctx, a.cfg.Root, a.cfg.CampaignBudgetCapNanoUSD)
}

func dailyLedgerPath(root string, role ModelRole, backend string) string {
	return filepath.Join(root, ".local", "spend", fmt.Sprintf("%s-%s.json", sanitizeLedgerKey(string(role)), sanitizeLedgerKey(backend)))
}

// roleAuthorizer is what one model role spends through. Every charge lands in
// the campaign ledger; a daily cap adds a second ledger that must also agree, so
// it can only tighten the campaign cap and never replace it.
func roleAuthorizer(ctx context.Context, root string, role ModelRole, backend string, dailyCapUSD float64, campaign *budget.Ledger) (budget.Authorizer, error) {
	if dailyCapUSD <= 0 {
		return campaign, nil
	}
	daily, err := budget.OpenWithLimits(ctx, dailyLedgerPath(root, role, backend), budget.Limits{
		DailyNanoUSD: max(int64(math.Floor(dailyCapUSD*nanoUSDPerUSD)), 1),
	})
	if err != nil {
		return nil, err
	}
	return budget.Stack(campaign, daily), nil
}

func discoveryBudgetSummary(snap budget.Snapshot) DiscoveryBudgetSummary {
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(campaignLedgerSoftCap-committed, 0)
	return DiscoveryBudgetSummary{
		CommittedNanoUSD: committed,
		InFlightNanoUSD:  inFlight,
		SoftCapNanoUSD:   campaignLedgerSoftCap,
		RemainingNanoUSD: remaining,
		CommittedUSD:     budget.USD(committed),
		RemainingUSD:     budget.USD(remaining),
	}
}

// BackendBudgetSummary reports one UTC day of one role and backend that has a
// daily cap. Its amounts are already part of the campaign total.
type BackendBudgetSummary struct {
	Day              string `json:"day"`
	Role             string `json:"role"`
	Backend          string `json:"backend"`
	LedgerPath       string `json:"ledger_path"`
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	CommittedUSD     string `json:"committed_usd"`
	SettledAttempts  int64  `json:"settled_attempts"`
	RetainedAttempts int64  `json:"retained_attempts"`
}

// CampaignBudget reports current campaign ledger spend against the soft cap,
// plus the daily-cap ledgers under .local/spend/.
type CampaignBudget struct {
	LedgerPath       string                 `json:"ledger_path"`
	Exists           bool                   `json:"exists"`
	PriceRevision    string                 `json:"price_revision"`
	SoftCapNanoUSD   int64                  `json:"soft_cap_nano_usd"`
	SoftCapUSD       string                 `json:"soft_cap_usd"`
	SpentNanoUSD     int64                  `json:"spent_nano_usd"`
	RetainedNanoUSD  int64                  `json:"retained_nano_usd"`
	InFlightNanoUSD  int64                  `json:"in_flight_nano_usd"`
	CommittedNanoUSD int64                  `json:"committed_nano_usd"`
	RemainingNanoUSD int64                  `json:"remaining_nano_usd"`
	CommittedUSD     string                 `json:"committed_usd"`
	InFlightUSD      string                 `json:"in_flight_usd"`
	RemainingUSD     string                 `json:"remaining_usd"`
	SettledAttempts  int64                  `json:"settled_attempts"`
	RetainedAttempts int64                  `json:"retained_attempts"`
	RefusedAttempts  int64                  `json:"refused_attempts"`
	InFlightAttempts int                    `json:"in_flight_attempts"`
	Overruns         int64                  `json:"overruns"`
	InFlight         []budget.Attempt       `json:"in_flight"`
	Backends         []BackendBudgetSummary `json:"backends,omitempty"`
}

// InspectCampaignBudget reads the campaign ledger without enforcing a limit or
// creating missing files. When .local/gemini-campaign.json does not yet exist,
// it returns a zeroed report with the campaign soft cap.
func InspectCampaignBudget(ctx context.Context, root string) (CampaignBudget, error) {
	return InspectCampaignBudgetWithCap(ctx, root, campaignLedgerSoftCap)
}

// InspectCampaignBudgetWithCap reads the campaign ledger and evaluates
// remaining budget against an optional tightened cap (at most CampaignLedgerSoftCap).
func InspectCampaignBudgetWithCap(ctx context.Context, root string, capNanoUSD int64) (CampaignBudget, error) {
	if err := ctx.Err(); err != nil {
		return CampaignBudget{}, err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return CampaignBudget{}, err
	}
	effectiveCap := effectiveCampaignCapNanoUSD(capNanoUSD)
	path := campaignLedgerPath(absRoot)
	var snap budget.Snapshot
	exists := false
	if _, statErr := os.Stat(path); statErr == nil {
		exists = true
		snap, err = budget.Inspect(ctx, path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				exists = false
				snap = budget.Snapshot{InFlight: []budget.Attempt{}}
			} else {
				return CampaignBudget{}, err
			}
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		snap = budget.Snapshot{InFlight: []budget.Attempt{}}
	} else {
		return CampaignBudget{}, statErr
	}
	if snap.InFlight == nil {
		snap.InFlight = []budget.Attempt{}
	}
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(effectiveCap-committed, 0)
	backends, err := inspectDailyLedgers(ctx, absRoot)
	if err != nil {
		return CampaignBudget{}, err
	}
	return CampaignBudget{
		LedgerPath:       path,
		Exists:           exists,
		PriceRevision:    campaignPriceRevision,
		SoftCapNanoUSD:   effectiveCap,
		SoftCapUSD:       budget.USD(effectiveCap),
		SpentNanoUSD:     snap.SpentNanoUSD,
		RetainedNanoUSD:  snap.RetainedNanoUSD,
		InFlightNanoUSD:  inFlight,
		CommittedNanoUSD: committed,
		RemainingNanoUSD: remaining,
		CommittedUSD:     budget.USD(committed),
		InFlightUSD:      budget.USD(inFlight),
		RemainingUSD:     budget.USD(remaining),
		SettledAttempts:  snap.Settled,
		RetainedAttempts: snap.RetainedAttempts,
		RefusedAttempts:  snap.RefusedAttempts,
		InFlightAttempts: len(snap.InFlight),
		Overruns:         snap.Overruns,
		InFlight:         snap.InFlight,
		Backends:         backends,
	}, nil
}

func inspectDailyLedgers(ctx context.Context, absRoot string) ([]BackendBudgetSummary, error) {
	dir := filepath.Join(absRoot, ".local", "spend")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []BackendBudgetSummary
	for _, f := range files {
		role, backend, named := strings.Cut(strings.TrimSuffix(f.Name(), ".json"), "-")
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") || !named {
			continue
		}
		path := filepath.Join(dir, f.Name())
		snap, err := budget.Inspect(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("daily ledger %s: %w", f.Name(), err)
		}
		days := map[string]bool{}
		for day := range snap.Daily {
			days[day] = true
		}
		for _, a := range snap.InFlight {
			days[a.Day] = true
		}
		for day := range days {
			committed := snap.DayCommittedNanoUSD(day)
			out = append(out, BackendBudgetSummary{
				Day: day, Role: role, Backend: backend, LedgerPath: path,
				CommittedNanoUSD: committed, CommittedUSD: budget.USD(committed),
				SettledAttempts: snap.Daily[day].Settled, RetainedAttempts: snap.Daily[day].RetainedAttempts,
			})
		}
	}
	slices.SortFunc(out, func(a, b BackendBudgetSummary) int {
		if a.Day != b.Day {
			return strings.Compare(b.Day, a.Day)
		}
		if a.Role != b.Role {
			return strings.Compare(a.Role, b.Role)
		}
		return strings.Compare(a.Backend, b.Backend)
	})
	return out, nil
}

// CampaignBudget inspects the campaign ledger under the app root.
func (a *App) CampaignBudget(ctx context.Context) (CampaignBudget, error) {
	return InspectCampaignBudgetWithCap(ctx, a.cfg.Root, a.cfg.CampaignBudgetCapNanoUSD)
}
