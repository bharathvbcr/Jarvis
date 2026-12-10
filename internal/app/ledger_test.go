package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestOpenCampaignLedgerUnifiesAssistAndDiscovery(t *testing.T) {
	root := t.TempDir()
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if ledger.Limit() != campaignLedgerSoftCap || campaignLedgerSoftCap != 25_000_000_000 {
		t.Fatalf("soft cap drifted: limit=%d", ledger.Limit())
	}
	if campaignLedgerPrices.Input != 1500 || campaignLedgerPrices.Output != 7500 {
		t.Fatalf("prices=%+v", campaignLedgerPrices)
	}
	if err := campaignLedgerPrices.Validate(); err != nil {
		t.Fatalf("campaign prices cannot bound a charge: %v", err)
	}
	if campaignPriceRevision != "google-standard-2027-conservative-2026-09-09" {
		t.Fatalf("revision=%s", campaignPriceRevision)
	}
}

// The live campaign provider must be one budget.Provider will meter: it needs
// prices and the attempt gate, and a wrapper that hid either would make every
// live call fail closed.
func TestCampaignGeminiIsMeterable(t *testing.T) {
	var p llm.Provider = &campaignGemini{Adapter: gemini.New("", nil)}
	if pricer, ok := p.(budget.Pricer); !ok {
		t.Fatal("campaignGemini publishes no prices")
	} else if got, ok := pricer.PriceOf("any-model"); !ok || got != campaignLedgerPrices {
		t.Fatalf("PriceOf = %+v, %v", got, ok)
	}
	if gated, ok := p.(transport.AttemptGatedProvider); !ok || !gated.AttemptGateSupported() {
		t.Fatal("campaignGemini hides the attempt gate")
	}
	ledger, err := openCampaignLedger(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := (&budget.Provider{Inner: p, Ledger: ledger}).Estimate(llm.Request{Model: DiscoveryModel}); err != nil || n <= 0 {
		t.Fatalf("the campaign model cannot be metered: reserve=%d err=%v", n, err)
	}
}

// A caller that has already given up must not get a ledger handle: Manvi's
// Open checks ctx before it takes the file lock, so a cancelled discovery or
// assist run stops here instead of opening, and later reserving against, the
// shared cap.
func TestOpenCampaignLedgerStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ledger, err := openCampaignLedger(ctx, t.TempDir())
	if !errors.Is(err, context.Canceled) || ledger != nil {
		t.Fatalf("ledger=%v err=%v, want nil and context.Canceled", ledger, err)
	}
}

func TestBudgetSnapshotMissingLedgerReturnsFullCap(t *testing.T) {
	root := t.TempDir()
	got, err := BudgetSnapshot(t.Context(), root)
	if err != nil {
		t.Fatalf("BudgetSnapshot on missing ledger failed: %v", err)
	}
	if got.CommittedNanoUSD != 0 || got.InFlightNanoUSD != 0 {
		t.Fatalf("unexpected non-zero spend: %+v", got)
	}
	if got.SoftCapNanoUSD != campaignLedgerSoftCap || got.RemainingNanoUSD != campaignLedgerSoftCap {
		t.Fatalf("unexpected cap/remaining: %+v", got)
	}
	if got.CommittedUSD != "$0.00" || got.InFlightUSD != "$0.00" || got.SoftCapUSD != "$25.00" || got.RemainingUSD != "$25.00" {
		t.Fatalf("unexpected formatted USD: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BudgetSnapshot should not create .local when missing; stat err=%v", err)
	}
}

func TestBudgetSnapshotComputesCommittedInFlightAndRemaining(t *testing.T) {
	root := t.TempDir()
	localDir := filepath.Join(root, ".local")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	snap := budget.Snapshot{
		SchemaVersion:    2,
		SpentNanoUSD:     1_250_000_000, // $1.25
		RetainedNanoUSD:  500_000_000,   // $0.50
		Settled:          3,
		RetainedAttempts: 1,
		NextID:           5,
		InFlight: []budget.Attempt{
			{ID: 4, State: "reserved", Model: DiscoveryModel, ReservedNanoUSD: 250_000_000}, // $0.25
		},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "gemini-campaign.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := BudgetSnapshot(t.Context(), root)
	if err != nil {
		t.Fatalf("BudgetSnapshot failed: %v", err)
	}
	const wantCommitted = int64(2_000_000_000)
	const wantInFlight = int64(250_000_000)
	const wantRemaining = campaignLedgerSoftCap - wantCommitted
	if got.CommittedNanoUSD != wantCommitted || got.InFlightNanoUSD != wantInFlight || got.RemainingNanoUSD != wantRemaining {
		t.Fatalf("got %+v, want committed=%d in_flight=%d remaining=%d", got, wantCommitted, wantInFlight, wantRemaining)
	}
	if got.CommittedUSD != "$2.00" || got.InFlightUSD != "$0.25" || got.SoftCapUSD != "$25.00" || got.RemainingUSD != "$23.00" {
		t.Fatalf("unexpected USD strings: %+v", got)
	}
	if got.InFlightAttempts != 1 || got.Settled != 3 || got.RetainedAttempts != 1 {
		t.Fatalf("unexpected attempt counts: %+v", got)
	}
}

func TestBudgetSnapshotClampsRemainingAtZeroAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	localDir := filepath.Join(root, ".local")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	snap := budget.Snapshot{
		SchemaVersion: 2,
		SpentNanoUSD:  campaignLedgerSoftCap + 500_000_000,
		NextID:        2,
		InFlight:      []budget.Attempt{},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "gemini-campaign.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := BudgetSnapshot(t.Context(), root)
	if err != nil {
		t.Fatalf("BudgetSnapshot failed: %v", err)
	}
	if got.RemainingNanoUSD != 0 || got.RemainingUSD != "$0.00" {
		t.Fatalf("expected remaining clamped at 0, got %+v", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := BudgetSnapshot(ctx, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
