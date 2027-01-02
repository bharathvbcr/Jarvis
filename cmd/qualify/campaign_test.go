package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func makeTestPNG(t *testing.T, w, h int) ([]byte, string) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8((x * 7) % 255), G: uint8((y * 11) % 255), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestParseGuidedScenarios(t *testing.T) {
	got, err := parseGuidedScenarios("")
	if err != nil {
		t.Fatalf("parseGuidedScenarios default: %v", err)
	}
	want := []string{
		"creation",
		"session-expired",
		"visual-click",
		"commit-noop",
		"false-ack",
		"crash-after-commit",
		"uncertain-delivery",
		"gemini-assist",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("default scenarios = %v, want %v", got, want)
	}

	sub, err := parseGuidedScenarios("creation, visual-click, gemini-assist")
	if err != nil {
		t.Fatalf("parseGuidedScenarios subset: %v", err)
	}
	if !slices.Equal(sub, []string{"creation", "visual-click", "gemini-assist"}) {
		t.Fatalf("subset = %v", sub)
	}

	if _, err := parseGuidedScenarios("balance"); err == nil {
		t.Fatal("expected unsupported scenario error for balance")
	}
	if _, err := parseGuidedScenarios("creation,creation"); err == nil {
		t.Fatal("expected duplicate scenario error")
	}
}

func TestParseBudgetCapNanoUSD(t *testing.T) {
	if got, err := parseBudgetCapNanoUSD(0); err != nil || got != 0 {
		t.Fatalf("0 => (%d, %v), want (0, nil)", got, err)
	}
	if got, err := parseBudgetCapNanoUSD(2.0); err != nil || got != 2_000_000_000 {
		t.Fatalf("2.0 => (%d, %v), want (2000000000, nil)", got, err)
	}
	for _, bad := range []float64{-1, math.NaN(), math.Inf(1), 25.01, 1e-12} {
		if _, err := parseBudgetCapNanoUSD(bad); err == nil {
			t.Fatalf("expected error for budget cap %v", bad)
		}
	}
}

func TestBuildAnchorRegionsAndWriteVisualClickCapability(t *testing.T) {
	obs := computer.Observation{
		ID:    "obs-1",
		Epoch: 1,
		Surface: computer.OSWindowSurface(computer.Window{
			Title:  "North Bank",
			Bounds: computer.Bounds{X: 100, Y: 50, Width: 880, Height: 700},
			Scale:  2,
		}),
		Screenshot: &computer.Screenshot{Width: 1760, Height: 1400},
		Nodes: []computer.Node{
			{ID: "n1", Role: "button", Name: "Confirm creation", Bounds: &computer.Bounds{X: 300, Y: 450, Width: 140, Height: 36}},
		},
	}
	crop, search, click, err := buildAnchorRegions(obs, "Confirm creation")
	if err != nil {
		t.Fatalf("buildAnchorRegions: %v", err)
	}
	if crop != (workflow.PixelRect{X: 400, Y: 800, Width: 280, Height: 72}) {
		t.Fatalf("crop = %+v", crop)
	}
	if search.X > crop.X || search.Y > crop.Y || search.X+search.Width < crop.X+crop.Width || search.Y+search.Height < crop.Y+crop.Height {
		t.Fatalf("search %+v does not contain crop %+v", search, crop)
	}
	if click != (workflow.PixelPoint{X: 140, Y: 36}) {
		t.Fatalf("click = %+v", click)
	}

	// Duplicate button should be refused.
	obs.Nodes = append(obs.Nodes, computer.Node{ID: "n2", Role: "button", Name: "Confirm creation", Bounds: &computer.Bounds{X: 300, Y: 500, Width: 140, Height: 36}})
	if _, _, _, err := buildAnchorRegions(obs, "Confirm creation"); err == nil {
		t.Fatal("expected ambiguous button error")
	}

	// Write a non-placeholder anchor to an override file and verify requireCapturedAnchorAt admits it.
	pngBytes, digest := makeTestPNG(t, 28, 16)
	visual := workflow.VisualAnchor{
		PNGBase64:    base64.StdEncoding.EncodeToString(pngBytes),
		SHA256:       digest,
		Width:        28,
		Height:       16,
		FrameWidth:   1760,
		FrameHeight:  1400,
		WindowWidth:  880,
		WindowHeight: 700,
		Scale:        2,
		Search:       workflow.PixelRect{X: 380, Y: 780, Width: 320, Height: 100},
		Click:        workflow.PixelPoint{X: 14, Y: 8},
	}
	basePath := filepath.Join("..", "..", "examples", "visual-click.json")
	if err := requireCapturedAnchorAt(basePath); err == nil {
		t.Fatal("checked-in examples/visual-click.json should still be refused as placeholder")
	}
	outPath := filepath.Join(t.TempDir(), "visual-click-host.json")
	if err := writeVisualClickCapabilityWithAnchor(basePath, outPath, visual); err != nil {
		t.Fatalf("writeVisualClickCapabilityWithAnchor: %v", err)
	}
	if err := requireCapturedAnchorAt(outPath); err != nil {
		t.Fatalf("requireCapturedAnchorAt(%s): %v", outPath, err)
	}
}

type fakeAnchorHost struct {
	root       string
	view       app.RunView
	visual     workflow.VisualAnchor
	cancelled  bool
	anchorReqs []app.AnchorRequest
}

func (f *fakeAnchorHost) Root() string { return f.root }
func (f *fakeAnchorHost) Start(app.StartRequest) (string, error) {
	return "run-anchor-1", nil
}
func (f *fakeAnchorHost) Get(string) (app.RunView, error) { return f.view, nil }
func (f *fakeAnchorHost) Control(_ context.Context, _ string, c computer.Control) error {
	if c.Kind == "cancel" {
		f.cancelled = true
		f.view.Finished = true
		f.view.State.Phase = workflow.Cancelled
	}
	return nil
}
func (f *fakeAnchorHost) Wait(context.Context, string) (app.RunView, error) { return f.view, nil }
func (f *fakeAnchorHost) CreateAnchor(_ context.Context, req app.AnchorRequest) (app.AnchorResponse, error) {
	f.anchorReqs = append(f.anchorReqs, req)
	return app.AnchorResponse{Visual: f.visual}, nil
}

func TestCaptureHostVisualAnchorCancelsWithoutMutating(t *testing.T) {
	pngBytes, digest := makeTestPNG(t, 28, 16)
	visual := workflow.VisualAnchor{
		PNGBase64:    base64.StdEncoding.EncodeToString(pngBytes),
		SHA256:       digest,
		Width:        28,
		Height:       16,
		FrameWidth:   880,
		FrameHeight:  700,
		WindowWidth:  880,
		WindowHeight: 700,
		Scale:        1,
		Search:       workflow.PixelRect{X: 100, Y: 200, Width: 100, Height: 60},
		Click:        workflow.PixelPoint{X: 14, Y: 8},
	}
	host := &fakeAnchorHost{
		root: t.TempDir(),
		view: app.RunView{
			RunID: "run-anchor-1",
			State: workflow.State{Phase: workflow.AwaitingApproval, Epoch: 3},
			Observation: &computer.Observation{
				ID:    "obs-review",
				Epoch: 3,
				Surface: computer.OSWindowSurface(computer.Window{
					Title:  "North Bank",
					Bounds: computer.Bounds{X: 0, Y: 0, Width: 880, Height: 700},
					Scale:  1,
				}),
				Screenshot: &computer.Screenshot{Width: 880, Height: 700},
				Nodes: []computer.Node{
					{ID: "confirm", Role: "button", Name: "Confirm creation", Bounds: &computer.Bounds{X: 120, Y: 210, Width: 60, Height: 28}},
				},
			},
		},
		visual: visual,
	}
	basePath := filepath.Join("..", "..", "examples", "visual-click.json")
	outPath := filepath.Join(host.root, ".local", "qualify", "visual-click-host.json")
	rec, err := captureHostVisualAnchor(context.Background(), host, "north", basePath, outPath, 5*time.Second)
	if err != nil {
		t.Fatalf("captureHostVisualAnchor: %v", err)
	}
	if !host.cancelled {
		t.Fatal("expected anchor-capture run to be cancelled without approving mutation")
	}
	if rec.SHA256 != digest || rec.SHA256 == placeholderAnchorSHA256 {
		t.Fatalf("unexpected captured sha256: %q", rec.SHA256)
	}
	if err := requireCapturedAnchorAt(rec.CapabilityPath); err != nil {
		t.Fatalf("captured capability not admitted: %v", err)
	}
}

func TestVerifySanitizedArtifactsEnforcesLeakGuards(t *testing.T) {
	root := t.TempDir()
	artDir := filepath.Join(root, "evidence", "discovery", "run-1")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cleanFile := filepath.Join(artDir, "discovery.json")
	if err := os.WriteFile(cleanFile, []byte(`{"live":true,"evidence_class":"live"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secretVal := "test-live-secret-987654321"
	getenv := func(k string) string {
		if k == "GEMINI_API_KEY" {
			return secretVal
		}
		return ""
	}
	if err := verifySanitizedArtifacts(root, []string{"evidence/discovery"}, []string{"M-1001", "Alex Morgan"}, getenv); err != nil {
		t.Fatalf("expected clean artifacts to pass: %v", err)
	}

	// Each forbidden continuation token must fail.
	for _, tok := range forbiddenSanitizedTokens {
		if err := os.WriteFile(cleanFile, []byte(`{"leak":"`+tok+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifySanitizedArtifacts(root, []string{"evidence/discovery"}, []string{"M-1001"}, getenv); err == nil {
			t.Fatalf("expected forbidden token %q to fail", tok)
		}
	}

	// Active secret in artifact must fail.
	if err := os.WriteFile(cleanFile, []byte(`{"key":"`+secretVal+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifySanitizedArtifacts(root, []string{"evidence/discovery"}, []string{"M-1001"}, getenv); err == nil {
		t.Fatal("expected leaked active secret to fail")
	}

	// Private session.json must fail.
	if err := os.WriteFile(cleanFile, []byte(`{"live":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(artDir, "session.json")
	if err := os.WriteFile(sessionFile, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifySanitizedArtifacts(root, []string{"evidence/discovery"}, []string{"M-1001"}, getenv); err == nil {
		t.Fatal("expected private session.json to fail")
	}
}

func TestExportSanitizedScenarioBundle(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "exported")
	if err := os.WriteFile(filepath.Join(src, "bundle.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "reconciliation.json"), []byte(`{"acceptance":"incomplete"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Private files that must be excluded.
	if err := os.WriteFile(filepath.Join(src, "session.json"), []byte(`{"thought_signature":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "raw-frame.png"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := exportSanitizedScenarioBundle(src, dst, []string{"M-1001"}, nil)
	if err != nil {
		t.Fatalf("exportSanitizedScenarioBundle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "bundle.json")); err != nil {
		t.Fatalf("expected bundle.json copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "session.json")); err == nil {
		t.Fatal("private session.json must not be exported")
	}
	if _, err := os.Stat(filepath.Join(out, "raw-frame.png")); err == nil {
		t.Fatal("raw-frame.png must not be exported")
	}

	// Leaked watched value in public file must abort export.
	if err := os.WriteFile(filepath.Join(src, "bundle.json"), []byte(`{"member":"M-1001"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := exportSanitizedScenarioBundle(src, filepath.Join(t.TempDir(), "exported2"), []string{"M-1001"}, nil); err == nil {
		t.Fatal("expected watched value leak to fail export")
	}
}

func TestGuidedCampaignRefusesNonInteractiveAndAgentMode(t *testing.T) {
	err := runGuidedCampaign(context.Background(), guidedCampaignOptions{
		Root:        t.TempDir(),
		Tenant:      "north",
		Scenarios:   guidedCampaignScenarios,
		OutPath:     filepath.Join(t.TempDir(), "manifest.json"),
		Interactive: false,
	})
	if err == nil || !strings.Contains(err.Error(), "--interactive") {
		t.Fatalf("expected --interactive refusal, got %v", err)
	}

	t.Setenv("JARVIS_AGENT_MODE", "yolo")
	err = runGuidedCampaign(context.Background(), guidedCampaignOptions{
		Root:        t.TempDir(),
		Tenant:      "north",
		Scenarios:   guidedCampaignScenarios,
		OutPath:     filepath.Join(t.TempDir(), "manifest.json"),
		Interactive: true,
	})
	if err == nil || !strings.Contains(err.Error(), "JARVIS_AGENT_MODE") {
		t.Fatalf("expected JARVIS_AGENT_MODE refusal, got %v", err)
	}
}

func TestSummarizeCampaignManifestAndPromptCacheUsage(t *testing.T) {
	var cache promptCacheUsage
	cache.add("jarvis:discovery:jarvis-desktop-v3:run-1", llm.Usage{InputTokens: 1000, CacheReadTokens: 400, CacheWriteTokens: 200})
	cache.add("jarvis:discovery:jarvis-desktop-v3:run-2", llm.Usage{InputTokens: 1000, CacheReadTokens: 600})
	if len(cache.Keys) != 2 || cache.CacheReadTokens != 1000 || cache.CacheHitRate != 0.5 {
		t.Fatalf("unexpected promptCacheUsage: %+v", cache)
	}

	before := app.CampaignBudget{PriceRevision: app.CampaignPriceRevision, SoftCapNanoUSD: 2_000_000_000, SoftCapUSD: "$2.00"}
	after := app.CampaignBudget{PriceRevision: app.CampaignPriceRevision, SoftCapNanoUSD: 2_000_000_000, SoftCapUSD: "$2.00", SpentNanoUSD: 500_000, CommittedNanoUSD: 500_000, SettledAttempts: 2}
	m := campaignManifest{
		SchemaVersion:    1,
		BudgetSettlement: summarizeBudgetSettlement(before, after),
		PromptCache:      &cache,
		Scenarios: []guidedScenarioRecord{
			{Scenario: "creation", Status: "passed", ExpectedBehaviorVerified: true, OracleVerified: true},
			{Scenario: "crash-after-commit", Status: "passed", Phase: workflow.Unknown, ReconciliationVerified: true, ExpectedBehaviorVerified: true, OracleVerified: true},
		},
	}
	summarizeCampaignManifest(&m)
	if !m.AllExpectedBehaviorsVerified || m.PassedScenarios != 2 {
		t.Fatalf("unexpected manifest summary: %+v", m)
	}
	if m.BudgetSettlement.DeltaSpentNanoUSD != 500_000 || m.BudgetSettlement.PricePolicyInputNanoUSD <= 0 {
		t.Fatalf("unexpected budget settlement: %+v", m.BudgetSettlement)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if !strings.Contains(string(raw), `"prompt_cache"`) || !strings.Contains(string(raw), `"budget_settlement"`) {
		t.Fatalf("manifest JSON missing expected fields: %s", raw)
	}
}

func TestWorkflowQualifyGeminiLiveGuardrails(t *testing.T) {
	wfPath := filepath.Join("..", "..", ".github", "workflows", "qualify-gemini-live.yml")
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		t.Fatalf("read workflow %s: %v", wfPath, err)
	}
	text := string(raw)
	if !strings.Contains(text, "workflow_dispatch:") {
		t.Fatal("workflow must define workflow_dispatch trigger")
	}
	if strings.Contains(text, "\n  pull_request:") || strings.Contains(text, "\n  push:") {
		t.Fatal("qualify-gemini-live.yml must never trigger on pull_request or push")
	}
	for _, want := range []string{
		"secrets.GEMINI_API_KEY",
		"budget_cap_usd",
		"--budget-cap-usd",
		"go run ./cmd/dev qualify-linux",
		"--scenario gemini-live",
		"--check-sanitized",
		"evidence/discovery/",
		"steps.leak-check.outcome == 'success'",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("workflow missing required guardrail %q", want)
		}
	}
}
