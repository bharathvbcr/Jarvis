package app

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestCampaignBudgetCapTightening(t *testing.T) {
	root := t.TempDir()

	if _, err := New(context.Background(), Config{Root: root, CampaignBudgetCapNanoUSD: -1}); err == nil {
		t.Fatal("expected error for negative campaign budget cap")
	}
	if _, err := New(context.Background(), Config{Root: root, CampaignBudgetCapNanoUSD: CampaignLedgerSoftCap + 1}); err == nil {
		t.Fatal("expected error for campaign budget cap exceeding CampaignLedgerSoftCap")
	}

	const tightCap int64 = 1_500_000_000 // $1.50
	a, err := New(context.Background(), Config{Root: root, CampaignBudgetCapNanoUSD: tightCap})
	if err != nil {
		t.Fatalf("New with tightened cap: %v", err)
	}
	defer a.Close()

	report, err := a.CampaignBudget(context.Background())
	if err != nil {
		t.Fatalf("CampaignBudget: %v", err)
	}
	if report.SoftCapNanoUSD != tightCap || report.RemainingNanoUSD != tightCap {
		t.Fatalf("CampaignBudget = soft_cap:%d remaining:%d, want %d", report.SoftCapNanoUSD, report.RemainingNanoUSD, tightCap)
	}

	ledger, err := a.openCampaignLedger(context.Background())
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}
	if ledger.Limit() != tightCap {
		t.Fatalf("ledger.Limit() = %d, want %d", ledger.Limit(), tightCap)
	}
	if _, err := ledger.Reserve(context.Background(), budget.ReserveRequest{
		Provider:      "gemini",
		Model:         DiscoveryModel,
		AmountNanoUSD: tightCap + 1,
	}); err == nil {
		t.Fatal("expected reservation exceeding tightened campaign cap to be refused")
	}
}
