package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

// campaignPriceRevision names the rate table below in the discovery record.
const campaignPriceRevision = "google-standard-2027-conservative-2026-09-09"

// campaignLedgerPrices are the conservative Gemini standard rates used for
// assisted recovery and discovery campaign accounting, in nano-USD per token.
// Cached input is charged at the full input rate and reasoning is added on top
// of output, so a charge can only be over-stated.
var campaignLedgerPrices = budget.Prices{Rates: budget.Rates{
	Input:      1500,
	Output:     7500,
	CacheWrite: 1500,
	CacheRead:  1500,
}}

const campaignLedgerSoftCap = 25_000_000_000

// campaignGemini is the Gemini adapter with the campaign's price table. Manvi's
// budget.Provider takes prices from the provider it meters, and the adapter
// publishes none.
type campaignGemini struct{ *gemini.Adapter }

// PriceOf answers budget.Pricer for every model the campaign may use.
func (*campaignGemini) PriceOf(string) (budget.Prices, bool) { return campaignLedgerPrices, true }

// openCampaignLedger opens the campaign ledger, waiting for its file lock no
// longer than ctx allows.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return budget.Open(ctx, filepath.Join(root, ".local", "gemini-campaign.json"), campaignLedgerSoftCap)
}

// CampaignBudget summarizes the shared campaign spend ledger against its soft cap.
type CampaignBudget struct {
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	CommittedUSD     string `json:"committed_usd"`
	InFlightNanoUSD  int64  `json:"in_flight_nano_usd"`
	InFlightUSD      string `json:"in_flight_usd"`
	SoftCapNanoUSD   int64  `json:"soft_cap_nano_usd"`
	SoftCapUSD       string `json:"soft_cap_usd"`
	RemainingNanoUSD int64  `json:"remaining_nano_usd"`
	RemainingUSD     string `json:"remaining_usd"`
	SpentNanoUSD     int64  `json:"spent_nano_usd"`
	RetainedNanoUSD  int64  `json:"retained_nano_usd"`
	Settled          int64  `json:"settled"`
	RetainedAttempts int64  `json:"retained_attempts"`
	InFlightAttempts int    `json:"in_flight_attempts"`
}

// BudgetSnapshot inspects the shared campaign ledger under root without
// enforcing a limit or creating missing files, and computes committed spend,
// in-flight spend, soft cap, and remaining budget.
func BudgetSnapshot(ctx context.Context, root string) (CampaignBudget, error) {
	if err := ctx.Err(); err != nil {
		return CampaignBudget{}, err
	}
	path := filepath.Join(root, ".local", "gemini-campaign.json")
	snap, err := budget.Inspect(ctx, path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return CampaignBudget{}, err
		}
		snap = budget.Snapshot{}
	}
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(campaignLedgerSoftCap-committed, 0)
	return CampaignBudget{
		CommittedNanoUSD: committed,
		CommittedUSD:     budget.USD(committed),
		InFlightNanoUSD:  inFlight,
		InFlightUSD:      budget.USD(inFlight),
		SoftCapNanoUSD:   campaignLedgerSoftCap,
		SoftCapUSD:       budget.USD(campaignLedgerSoftCap),
		RemainingNanoUSD: remaining,
		RemainingUSD:     budget.USD(remaining),
		SpentNanoUSD:     snap.SpentNanoUSD,
		RetainedNanoUSD:  snap.RetainedNanoUSD,
		Settled:          snap.Settled,
		RetainedAttempts: snap.RetainedAttempts,
		InFlightAttempts: len(snap.InFlight),
	}, nil
}

// BudgetSnapshot returns the campaign budget summary for this App's root.
func (a *App) BudgetSnapshot(ctx context.Context) (CampaignBudget, error) {
	return BudgetSnapshot(ctx, a.cfg.Root)
}
