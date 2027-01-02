package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	geminiLiveStage2Task = "Observe the bank, find the member using the member_id parameter reference, search, extract Balance as USD money, declare outcomes outputs and ladder rationale, and publish bank.balance at revision 1."
	geminiLiveStage3Task = "Continue from a fresh scoped observation. Look up the same member again and publish bank.balance_continued at revision 1 after extracting the balance."
)

// googleAPIKeyPattern is deliberately loose, for arguments and evidence.
// googleAPIKeyLiteral is the exact shape, for a repository whose tests carry
// shorter synthetic keys.
var (
	googleAPIKeyPattern = regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`)
	googleAPIKeyLiteral = regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`)
)

var forbiddenSanitizedTokens = []string{
	"thought_signature",
	"thoughtSignature",
	"previous_interaction_id",
	"encrypted_content",
}

func isGeminiScenario(scenario string) bool {
	return scenario == "gemini-live" || scenario == "gemini-assist"
}

func activeGeminiSecrets(getenv func(string) string) []string {
	var out []string
	for _, key := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if v := strings.TrimSpace(getenv(key)); len(v) >= 8 {
			out = append(out, v)
		}
	}
	return out
}

// refuseExposedCredentials refuses to run live Gemini qualification if
// credentials appear in command arguments or tracked/unignored repository files.
func refuseExposedCredentials(args []string, root string, getenv func(string) string) error {
	secrets := activeGeminiSecrets(getenv)
	for _, arg := range args {
		if strings.Contains(arg, "GEMINI_API_KEY") || strings.Contains(arg, "GOOGLE_API_KEY") || googleAPIKeyPattern.MatchString(arg) {
			return errors.New("qualification refuses to run: Gemini credential or API key pattern appeared in command arguments")
		}
		for _, secret := range secrets {
			if strings.Contains(arg, secret) {
				return errors.New("qualification refuses to run: active Gemini credential value appeared in command arguments")
			}
		}
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	skipDirs := map[string]bool{
		".git":         true,
		".local":       true,
		"build":        true,
		"target":       true,
		"node_modules": true,
	}
	return filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) && path != absRoot {
			return nil // removed while walking
		}
		if walkErr != nil {
			return fmt.Errorf("scan for exposed credentials: %w", walkErr)
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] || rel == filepath.Join("evidence", "private") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() == 0 || info.Size() > 1<<20 {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("scan for exposed credentials: %w", err)
		}
		text := string(raw)
		if googleAPIKeyLiteral.MatchString(text) {
			return fmt.Errorf("qualification refuses to run: Google API key literal found in repository file %s", rel)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				return fmt.Errorf("qualification refuses to run: active Gemini credential found in repository file %s", rel)
			}
		}
		return nil
	})
}

type stageOutcome struct {
	Stage            string `json:"stage"`
	Status           string `json:"status"` // "passed", "failed", "incomplete"
	RunID            string `json:"run_id,omitempty"`
	EvidenceDir      string `json:"evidence_dir,omitempty"`
	SanitizedDir     string `json:"sanitized_dir,omitempty"`
	Error            string `json:"error,omitempty"`
	IncompleteReason string `json:"incomplete_reason,omitempty"`
}

type campaignBudgetSettlement struct {
	PriceRevision               string `json:"price_revision"`
	SoftCapNanoUSD              int64  `json:"soft_cap_nano_usd"`
	SoftCapUSD                  string `json:"soft_cap_usd"`
	BeforeSpentNanoUSD          int64  `json:"before_spent_nano_usd"`
	AfterSpentNanoUSD           int64  `json:"after_spent_nano_usd"`
	DeltaSpentNanoUSD           int64  `json:"delta_spent_nano_usd"`
	BeforeCommittedNanoUSD      int64  `json:"before_committed_nano_usd"`
	AfterCommittedNanoUSD       int64  `json:"after_committed_nano_usd"`
	DeltaCommittedNanoUSD       int64  `json:"delta_committed_nano_usd"`
	BeforeSettledAttempts       int64  `json:"before_settled_attempts"`
	AfterSettledAttempts        int64  `json:"after_settled_attempts"`
	BeforeRetainedAttempts      int64  `json:"before_retained_attempts"`
	AfterRetainedAttempts       int64  `json:"after_retained_attempts"`
	PricePolicyInputNanoUSD     int64  `json:"price_policy_input_nano_usd"`
	PricePolicyOutputNanoUSD    int64  `json:"price_policy_output_nano_usd"`
	PricePolicyCacheReadNanoUSD int64  `json:"price_policy_cache_read_nano_usd"`
}

func summarizeBudgetSettlement(before, after app.CampaignBudget) *campaignBudgetSettlement {
	prices := app.CampaignLedgerPrices()
	priceRev := after.PriceRevision
	if priceRev == "" {
		priceRev = before.PriceRevision
	}
	if priceRev == "" {
		priceRev = app.CampaignPriceRevision
	}
	softCap := after.SoftCapNanoUSD
	softCapUSD := after.SoftCapUSD
	if softCap == 0 {
		softCap = before.SoftCapNanoUSD
		softCapUSD = before.SoftCapUSD
	}
	return &campaignBudgetSettlement{
		PriceRevision:               priceRev,
		SoftCapNanoUSD:              softCap,
		SoftCapUSD:                  softCapUSD,
		BeforeSpentNanoUSD:          before.SpentNanoUSD,
		AfterSpentNanoUSD:           after.SpentNanoUSD,
		DeltaSpentNanoUSD:           max(after.SpentNanoUSD-before.SpentNanoUSD, 0),
		BeforeCommittedNanoUSD:      before.CommittedNanoUSD,
		AfterCommittedNanoUSD:       after.CommittedNanoUSD,
		DeltaCommittedNanoUSD:       max(after.CommittedNanoUSD-before.CommittedNanoUSD, 0),
		BeforeSettledAttempts:       before.SettledAttempts,
		AfterSettledAttempts:        after.SettledAttempts,
		BeforeRetainedAttempts:      before.RetainedAttempts,
		AfterRetainedAttempts:       after.RetainedAttempts,
		PricePolicyInputNanoUSD:     prices.Input,
		PricePolicyOutputNanoUSD:    prices.Output,
		PricePolicyCacheReadNanoUSD: prices.CacheRead,
	}
}

type promptCacheUsage struct {
	Keys             []string `json:"keys,omitempty"`
	InputTokens      int      `json:"input_tokens,omitempty"`
	CacheReadTokens  int      `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int      `json:"cache_write_tokens,omitempty"`
	CacheHitRate     float64  `json:"cache_hit_rate,omitempty"`
}

func (u *promptCacheUsage) add(key string, usage llm.Usage) {
	if key != "" && !slices.Contains(u.Keys, key) {
		u.Keys = append(u.Keys, key)
	}
	u.InputTokens += usage.InputTokens
	u.CacheReadTokens += usage.CacheReadTokens
	u.CacheWriteTokens += usage.CacheWriteTokens
	if u.InputTokens > 0 && u.CacheReadTokens > 0 {
		u.CacheHitRate = min(1.0, float64(u.CacheReadTokens)/float64(u.InputTokens))
	}
}

type geminiLiveReport struct {
	Tenant           string                    `json:"tenant"`
	Status           string                    `json:"status"` // "qualified", "incomplete", "failed"
	Qualified        bool                      `json:"qualified"`
	IncompleteReason string                    `json:"incomplete_reason,omitempty"`
	ModelRequests    int                       `json:"model_requests"`
	CostNanoUSD      int64                     `json:"cost_nano_usd"`
	SanitizedDir     string                    `json:"sanitized_dir,omitempty"`
	BudgetSettlement *campaignBudgetSettlement `json:"budget_settlement,omitempty"`
	PromptCache      *promptCacheUsage         `json:"prompt_cache,omitempty"`
	Stages           []stageOutcome            `json:"stages"`
}

type geminiAssistReport struct {
	Tenant           string                    `json:"tenant"`
	Status           string                    `json:"status"` // "qualified", "incomplete", "failed"
	Qualified        bool                      `json:"qualified"`
	IncompleteReason string                    `json:"incomplete_reason,omitempty"`
	RunID            string                    `json:"run_id,omitempty"`
	EvidenceDir      string                    `json:"evidence_dir,omitempty"`
	ModelRequests    int                       `json:"model_requests"`
	CostNanoUSD      int64                     `json:"cost_nano_usd"`
	BudgetSettlement *campaignBudgetSettlement `json:"budget_settlement,omitempty"`
	Stages           []stageOutcome            `json:"stages"`
}

type discoveryMetadata struct {
	Model          string          `json:"model"`
	PromptRevision string          `json:"prompt_revision"`
	Provider       string          `json:"provider"`
	Fixture        string          `json:"fixture,omitempty"`
	Live           bool            `json:"live"`
	EvidenceClass  string          `json:"evidence_class"`
	Published      bool            `json:"published"`
	Steps          int             `json:"model_steps"`
	ToolCalls      int             `json:"tool_calls"`
	Usage          llm.Usage       `json:"usage"`
	Budget         budget.Snapshot `json:"budget"`
	PriceRevision  string          `json:"price_revision"`
	PromptCacheKey string          `json:"prompt_cache_key,omitempty"`
}

type geminiHost interface {
	Root() string
	Doctor(ctx context.Context) app.Diagnostic
	CampaignBudget(ctx context.Context) (app.CampaignBudget, error)
	Discover(req app.DiscoveryRequest) (string, error)
	Start(req app.StartRequest) (string, error)
	Assist(id string) error
	Get(id string) (app.RunView, error)
	Control(ctx context.Context, id string, c computer.Control) error
	Wait(ctx context.Context, id string) (app.RunView, error)
	CompileAndRegister(path string) (string, error)
	VerifyBundle(ctx context.Context, req evidence.Request, lock evidence.HeldOutLock) (evidence.Report, error)
}

type appGeminiHost struct {
	app      *app.App
	verifier string
}

func (h *appGeminiHost) Root() string                              { return h.app.Root() }
func (h *appGeminiHost) Doctor(ctx context.Context) app.Diagnostic { return h.app.Doctor(ctx) }
func (h *appGeminiHost) CampaignBudget(ctx context.Context) (app.CampaignBudget, error) {
	return h.app.CampaignBudget(ctx)
}
func (h *appGeminiHost) Discover(req app.DiscoveryRequest) (string, error) {
	return h.app.Discover(req)
}
func (h *appGeminiHost) Start(req app.StartRequest) (string, error) { return h.app.Start(req) }
func (h *appGeminiHost) Assist(id string) error {
	// The overlay offers one button, which recovery normally presses without a
	// model. This scenario is about the model, so it is asked anyway, and it is
	// the campaign's model whatever the profile names.
	return h.app.AssistWithOptions(id, app.AssistOptions{Provider: app.DiscoveryProviderGemini, Model: app.DiscoveryModel, AskModel: true})
}
func (h *appGeminiHost) Get(id string) (app.RunView, error) { return h.app.Get(id) }
func (h *appGeminiHost) Control(ctx context.Context, id string, c computer.Control) error {
	return h.app.Control(ctx, id, c)
}
func (h *appGeminiHost) Wait(ctx context.Context, id string) (app.RunView, error) {
	return h.app.Wait(ctx, id)
}
func (h *appGeminiHost) CompileAndRegister(path string) (string, error) {
	p, err := h.app.Compile(path)
	if err != nil {
		return "", err
	}
	if _, err := h.app.Catalog().Put(p); err != nil {
		return "", err
	}
	return p.Digest(), nil
}
func (h *appGeminiHost) VerifyBundle(ctx context.Context, req evidence.Request, lock evidence.HeldOutLock) (evidence.Report, error) {
	if req.Binary == "" {
		if h.verifier != "" {
			req.Binary = h.verifier
		} else {
			req.Binary = filepath.Join(h.app.Root(), "build", "dcverify")
		}
	}
	if lock.VerifierSHA256 != "" || lock.PolicySHA256 != "" {
		return evidence.VerifyAgainstHeldOutLock(ctx, req, lock)
	}
	return evidence.Verify(ctx, req)
}

type geminiLiveOptions struct {
	Tenant     string
	Timeout    time.Duration
	Provenance provenance
	Secrets    []string
	// SkipOracle allows fixture-backed tests without a real bank state file to
	// isolate bundle/orchestrator grading.
	SkipOracle bool
}

type geminiAssistOptions struct {
	Tenant     string
	Timeout    time.Duration
	Approver   approver
	Bridge     *qualifybridge.Server
	Provenance provenance
	Secrets    []string
}

func isBudgetOrRateLimitError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"budget exhausted",
		"rate limit",
		"resource_exhausted",
		"status 429",
		"http 429",
		"quota",
		"soft cap",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func checkCampaignBudgetPreflight(ctx context.Context, host geminiHost) (app.CampaignBudget, error) {
	b, err := host.CampaignBudget(ctx)
	if err != nil {
		return app.CampaignBudget{}, err
	}
	if b.SoftCapNanoUSD > 0 && b.RemainingNanoUSD <= 0 {
		return b, fmt.Errorf("campaign budget exhausted: committed %s of %s soft cap", b.CommittedUSD, b.SoftCapUSD)
	}
	return b, nil
}

func (r *geminiLiveReport) meter(ctx context.Context, host geminiHost, before app.CampaignBudget) {
	r.BudgetSettlement = meterCampaign(ctx, host, before, &r.ModelRequests, &r.CostNanoUSD, r.Stages)
}

func (r *geminiAssistReport) meter(ctx context.Context, host geminiHost, before app.CampaignBudget) {
	r.BudgetSettlement = meterCampaign(ctx, host, before, &r.ModelRequests, &r.CostNanoUSD, r.Stages)
}

// meterCampaign fills in what a campaign cost, however it ended: a failed one was
// paid for too. The cost is what the ledger committed, which counts an attempt
// whose charge is not settled. requests is left as it is when the evidence
// already gave it.
func meterCampaign(ctx context.Context, host geminiHost, before app.CampaignBudget, requests *int, cost *int64, stages []stageOutcome) *campaignBudgetSettlement {
	after, err := host.CampaignBudget(context.WithoutCancel(ctx))
	if err != nil {
		last := &stages[len(stages)-1]
		last.Error = strings.TrimPrefix(last.Error+"; the cost is not known: "+err.Error(), "; ")
		return nil
	}
	*cost = max(after.CommittedNanoUSD-before.CommittedNanoUSD, 0)
	if *requests == 0 {
		attempts := func(b app.CampaignBudget) int64 {
			return b.SettledAttempts + b.RetainedAttempts + int64(b.InFlightAttempts)
		}
		*requests = int(max(attempts(after)-attempts(before), 0))
	}
	return summarizeBudgetSettlement(before, after)
}

func runGeminiLiveQualification(ctx context.Context, host geminiHost, opts geminiLiveOptions) (rep geminiLiveReport) {
	if opts.Tenant == "" {
		opts.Tenant = "north"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 2 * time.Minute
	}
	rep = geminiLiveReport{Tenant: opts.Tenant, Status: "failed"}
	watched := []string{"M-1001", "Alex Morgan"}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	recordIncomplete := func(stage, runID, dir, reason string) geminiLiveReport {
		rep.Stages = append(rep.Stages, stageOutcome{
			Stage:            stage,
			Status:           "incomplete",
			RunID:            runID,
			EvidenceDir:      dir,
			IncompleteReason: reason,
		})
		rep.Status = "incomplete"
		rep.IncompleteReason = reason
		rep.Qualified = false
		return rep
	}
	recordFail := func(stage, runID, dir string, err error) geminiLiveReport {
		msg := err.Error()
		if isBudgetOrRateLimitError(msg) {
			return recordIncomplete(stage, runID, dir, msg)
		}
		rep.Stages = append(rep.Stages, stageOutcome{
			Stage:       stage,
			Status:      "failed",
			RunID:       runID,
			EvidenceDir: dir,
			Error:       msg,
		})
		rep.Status = "failed"
		rep.Qualified = false
		return rep
	}

	// Stage 0 — Doctor & budget preflight.
	diag := host.Doctor(ctx)
	if err := hostReady(diag); err != nil {
		return recordIncomplete("stage0_doctor", "", "", "doctor reported host not ready for native discovery: "+err.Error())
	}
	if !diag.GeminiConfigured {
		return recordIncomplete("stage0_doctor", "", "", "Gemini credential unavailable in launch environment")
	}
	beforeBudget, err := checkCampaignBudgetPreflight(ctx, host)
	if err != nil {
		return recordIncomplete("stage0_doctor", "", "", err.Error())
	}
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "stage0_doctor", Status: "passed"})
	defer func() { rep.meter(ctx, host, beforeBudget) }()

	// Stage 2 — Live Gemini discovery.
	stage2ID, err := host.Discover(app.DiscoveryRequest{
		Tenant:   opts.Tenant,
		Task:     geminiLiveStage2Task,
		Inputs:   inputs,
		Provider: app.DiscoveryProviderGemini,
		Model:    app.DiscoveryModel,
		Mode:     computer.ModeDrive, // a discovery only plans unless told to act
	})
	if err != nil {
		return recordFail("stage2_discovery", "", "", err)
	}
	stage2Ctx, stage2Cancel := context.WithTimeout(ctx, opts.Timeout)
	stage2View, waitErr := host.Wait(stage2Ctx, stage2ID)
	stage2Cancel()
	if waitErr != nil {
		return recordFail("stage2_discovery", stage2ID, stage2View.EvidenceDir, waitErr)
	}
	if stage2View.Error != "" {
		return recordFail("stage2_discovery", stage2ID, stage2View.EvidenceDir, errors.New(stage2View.Error))
	}
	stage2Meta, err := verifyDiscoveryBundle(stage2View.EvidenceDir, watched, opts.Secrets, true)
	if err != nil {
		return recordFail("stage2_discovery", stage2ID, stage2View.EvidenceDir, err)
	}
	rep.Stages = append(rep.Stages, stageOutcome{
		Stage:       "stage2_discovery",
		Status:      "passed",
		RunID:       stage2ID,
		EvidenceDir: stage2View.EvidenceDir,
	})

	// Stage 3 — Live continuation from private saved session.
	if _, err := checkCampaignBudgetPreflight(ctx, host); err != nil {
		return recordIncomplete("stage3_continuation", "", "", err.Error())
	}
	resumePath := filepath.Join(host.Root(), ".local", "discovery", stage2ID, "session.json")
	if _, err := os.Stat(resumePath); err != nil {
		return recordFail("stage3_continuation", "", "", fmt.Errorf("missing private continuation session %s: %w", resumePath, err))
	}
	stage3ID, err := host.Discover(app.DiscoveryRequest{
		Tenant:        opts.Tenant,
		Task:          geminiLiveStage3Task,
		Inputs:        inputs,
		Provider:      app.DiscoveryProviderGemini,
		Model:         app.DiscoveryModel,
		ResumeSession: resumePath,
		Mode:          computer.ModeDrive,
	})
	if err != nil {
		return recordFail("stage3_continuation", "", "", err)
	}
	stage3Ctx, stage3Cancel := context.WithTimeout(ctx, opts.Timeout)
	stage3View, waitErr := host.Wait(stage3Ctx, stage3ID)
	stage3Cancel()
	if waitErr != nil {
		return recordFail("stage3_continuation", stage3ID, stage3View.EvidenceDir, waitErr)
	}
	if stage3View.Error != "" {
		return recordFail("stage3_continuation", stage3ID, stage3View.EvidenceDir, errors.New(stage3View.Error))
	}
	stage3Meta, err := verifyContinuationBundle(stage2Meta, stage3View.EvidenceDir, watched, opts.Secrets, true)
	if err != nil {
		return recordFail("stage3_continuation", stage3ID, stage3View.EvidenceDir, err)
	}
	rep.Stages = append(rep.Stages, stageOutcome{
		Stage:       "stage3_continuation",
		Status:      "passed",
		RunID:       stage3ID,
		EvidenceDir: stage3View.EvidenceDir,
	})

	// Stage 4 — Register discovered capability and run independent zero-model replay.
	discoveredCapPath := filepath.Join(stage2View.EvidenceDir, "discovered-capability.json")
	capDigest, err := host.CompileAndRegister(discoveredCapPath)
	if err != nil {
		return recordFail("stage4_replay", "", stage2View.EvidenceDir, err)
	}
	beforeReplayBudget, err := host.CampaignBudget(ctx)
	if err != nil {
		return recordFail("stage4_replay", "", "", err)
	}
	replayID, err := host.Start(app.StartRequest{
		CapabilityPath: discoveredCapPath,
		ContractPath:   "scenarios/balance-m1001.contract.json",
		Tenant:         opts.Tenant,
		Inputs:         inputs,
		Fault:          "none",
	})
	if err != nil {
		return recordFail("stage4_replay", "", "", err)
	}
	replayCtx, replayCancel := context.WithTimeout(ctx, opts.Timeout)
	replayView, waitErr := host.Wait(replayCtx, replayID)
	replayCancel()
	if waitErr != nil {
		return recordFail("stage4_replay", replayID, replayView.EvidenceDir, waitErr)
	}
	if replayView.Error != "" || replayView.State.Phase != workflow.Completed {
		return recordFail("stage4_replay", replayID, replayView.EvidenceDir, fmt.Errorf("replay did not complete: phase=%s err=%s", replayView.State.Phase, replayView.Error))
	}
	afterReplayBudget, err := host.CampaignBudget(ctx)
	if err != nil {
		return recordFail("stage4_replay", replayID, replayView.EvidenceDir, err)
	}
	if afterReplayBudget.SettledAttempts != beforeReplayBudget.SettledAttempts ||
		afterReplayBudget.RetainedAttempts != beforeReplayBudget.RetainedAttempts ||
		afterReplayBudget.CommittedNanoUSD != beforeReplayBudget.CommittedNanoUSD {
		return recordFail("stage4_replay", replayID, replayView.EvidenceDir, fmt.Errorf("replay triggered model activity: budget moved from settled=%d committed=%d to settled=%d committed=%d",
			beforeReplayBudget.SettledAttempts, beforeReplayBudget.CommittedNanoUSD,
			afterReplayBudget.SettledAttempts, afterReplayBudget.CommittedNanoUSD))
	}
	if !opts.SkipOracle {
		statePath := filepath.Join(host.Root(), ".local", "bank", replayID, "state.json")
		if oracleErr, taskErr := scenarioOracles(statePath, opts.Tenant, "balance", false); oracleErr != nil || taskErr != nil {
			return recordFail("stage4_replay", replayID, replayView.EvidenceDir, errors.Join(oracleErr, taskErr))
		}
	}
	rep.Stages = append(rep.Stages, stageOutcome{
		Stage:       "stage4_replay",
		Status:      "passed",
		RunID:       replayID,
		EvidenceDir: replayView.EvidenceDir,
	})

	// Stage 5 — Independent out-of-band verifier check.
	contractPath := filepath.Join(host.Root(), "scenarios", "balance-m1001.contract.json")
	contractDigest, err := sha256File(contractPath)
	if err != nil {
		return recordFail("stage5_verify", replayID, replayView.EvidenceDir, err)
	}
	verifyReq := evidence.Request{
		ContractPath:     contractPath,
		BundlePath:       filepath.Join(replayView.EvidenceDir, "bundle.json"),
		ArtifactsRoot:    replayView.EvidenceDir,
		ContractSHA256:   contractDigest,
		CapabilitySHA256: capDigest,
		RunID:            replayView.State.RunID,
		SessionID:        replayView.State.SessionID,
		Epoch:            1,
	}
	if verifyReq.RunID == "" {
		verifyReq.RunID = replayID
	}
	var lock evidence.HeldOutLock
	if vb, ok := opts.Provenance.Files["verifier"]; ok && vb.SHA256 != "" {
		lock.VerifierSHA256 = vb.SHA256
		lock.ContractSHA256 = contractDigest
		lock.CapabilitySHA256 = capDigest
	}
	if policyRaw, err := os.ReadFile(filepath.Join(replayView.EvidenceDir, "policy.sha256")); err == nil {
		lock.PolicySHA256 = strings.TrimSpace(string(policyRaw))
	}
	verifyReport, err := host.VerifyBundle(ctx, verifyReq, lock)
	if err != nil {
		return recordFail("stage5_verify", replayID, replayView.EvidenceDir, err)
	}
	if verifyReport.Verdict != "passed" {
		return recordFail("stage5_verify", replayID, replayView.EvidenceDir, fmt.Errorf("independent verifier verdict = %q, want passed", verifyReport.Verdict))
	}
	rep.Stages = append(rep.Stages, stageOutcome{
		Stage:       "stage5_verify",
		Status:      "passed",
		RunID:       replayID,
		EvidenceDir: replayView.EvidenceDir,
	})

	// Stage 6 — Sanitize public artifacts into evidence/discovery/<RUN_ID>/ and validate.
	sanitizedDir, err := sanitizeDiscoveryEvidence(host.Root(), stage2ID, stage2View.EvidenceDir, watched, opts.Secrets)
	if err != nil {
		return recordFail("stage6_sanitize", stage2ID, stage2View.EvidenceDir, err)
	}
	rep.SanitizedDir = sanitizedDir
	rep.Stages = append(rep.Stages, stageOutcome{
		Stage:        "stage6_sanitize",
		Status:       "passed",
		RunID:        stage2ID,
		EvidenceDir:  stage2View.EvidenceDir,
		SanitizedDir: sanitizedDir,
	})

	rep.ModelRequests = stage2Meta.Steps + stage3Meta.Steps
	cacheUsage := &promptCacheUsage{}
	cacheUsage.add(stage2Meta.PromptCacheKey, stage2Meta.Usage)
	cacheUsage.add(stage3Meta.PromptCacheKey, stage3Meta.Usage)
	if len(cacheUsage.Keys) > 0 || cacheUsage.InputTokens > 0 || cacheUsage.CacheReadTokens > 0 || cacheUsage.CacheWriteTokens > 0 {
		rep.PromptCache = cacheUsage
	}
	rep.Status = "qualified"
	rep.Qualified = true
	return rep
}

func runGeminiAssistQualification(ctx context.Context, host geminiHost, opts geminiAssistOptions) (rep geminiAssistReport) {
	if opts.Tenant == "" {
		opts.Tenant = "north"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 2 * time.Minute
	}
	rep = geminiAssistReport{Tenant: opts.Tenant, Status: "failed"}
	watched := []string{"M-1001", "Alex Morgan", "Qualification"}
	inputs := map[string]workflow.Value{
		"member_id":       {Type: "string", Text: "M-1001"},
		"subaccount_name": {Type: "string", Text: "Qualification"},
	}

	recordIncomplete := func(stage, runID, dir, reason string) geminiAssistReport {
		rep.Stages = append(rep.Stages, stageOutcome{
			Stage:            stage,
			Status:           "incomplete",
			RunID:            runID,
			EvidenceDir:      dir,
			IncompleteReason: reason,
		})
		rep.Status = "incomplete"
		rep.IncompleteReason = reason
		rep.Qualified = false
		return rep
	}
	recordFail := func(stage, runID, dir string, err error) geminiAssistReport {
		msg := err.Error()
		if isBudgetOrRateLimitError(msg) {
			return recordIncomplete(stage, runID, dir, msg)
		}
		rep.Stages = append(rep.Stages, stageOutcome{
			Stage:       stage,
			Status:      "failed",
			RunID:       runID,
			EvidenceDir: dir,
			Error:       msg,
		})
		rep.Status = "failed"
		rep.Qualified = false
		return rep
	}

	// Preflight: doctor and campaign budget soft cap.
	diag := host.Doctor(ctx)
	if err := hostReady(diag); err != nil {
		return recordIncomplete("assist_preflight", "", "", "doctor reported host not ready for assisted recovery: "+err.Error())
	}
	if !diag.GeminiConfigured {
		return recordIncomplete("assist_preflight", "", "", "Gemini credential unavailable in launch environment")
	}
	beforeBudget, err := checkCampaignBudgetPreflight(ctx, host)
	if err != nil {
		return recordIncomplete("assist_preflight", "", "", err.Error())
	}
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "assist_preflight", Status: "passed"})
	defer func() { rep.meter(ctx, host, beforeBudget) }()

	// Start overlay-paused assisted run.
	runID, err := host.Start(app.StartRequest{
		CapabilityPath: "examples/create-subaccount.json",
		ContractPath:   "scenarios/subaccount.contract.json",
		Tenant:         opts.Tenant,
		Inputs:         inputs,
		Fault:          "overlay",
		Assisted:       true,
	})
	if err != nil {
		return recordFail("assist_pause", "", "", err)
	}
	rep.RunID = runID

	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	// Wait for the run to pause on the overlay with assistance eligible.
	var pausedView app.RunView
	for {
		v, err := host.Get(runID)
		if err != nil {
			return recordFail("assist_pause", runID, "", err)
		}
		pausedView = v
		if v.Finished {
			return recordFail("assist_pause", runID, v.EvidenceDir, fmt.Errorf("run finished before pausing on overlay: phase=%s err=%s", v.State.Phase, v.Error))
		}
		if v.State.Phase == workflow.Paused && v.AssistanceReadiness.Eligible {
			break
		}
		select {
		case <-runCtx.Done():
			_, _ = cancelTrial(host, runID, pausedView, runCtx.Err())
			return recordFail("assist_pause", runID, pausedView.EvidenceDir, runCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	rep.EvidenceDir = pausedView.EvidenceDir
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "assist_pause", Status: "passed", RunID: runID, EvidenceDir: pausedView.EvidenceDir})

	// Invoke live assisted recovery.
	if err := host.Assist(runID); err != nil {
		_, _ = cancelTrial(host, runID, pausedView, err)
		return recordFail("assist_recovery", runID, pausedView.EvidenceDir, err)
	}
	var afterAssistView app.RunView
	for {
		v, err := host.Get(runID)
		if err != nil {
			return recordFail("assist_recovery", runID, pausedView.EvidenceDir, err)
		}
		afterAssistView = v
		if !v.AssistanceReadiness.Running {
			break
		}
		select {
		case <-runCtx.Done():
			_, _ = cancelTrial(host, runID, v, runCtx.Err())
			return recordFail("assist_recovery", runID, v.EvidenceDir, runCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	if strings.HasPrefix(afterAssistView.Assistance, "failed:") {
		_, _ = cancelTrial(host, runID, afterAssistView, errors.New(afterAssistView.Assistance))
		return recordFail("assist_recovery", runID, afterAssistView.EvidenceDir, errors.New(afterAssistView.Assistance))
	}
	if !afterAssistView.AssistanceReadiness.Used {
		_, _ = cancelTrial(host, runID, afterAssistView, errors.New("assisted recovery did not admit a safe action"))
		return recordFail("assist_recovery", runID, afterAssistView.EvidenceDir, errors.New("assisted recovery did not admit a safe action"))
	}
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "assist_recovery", Status: "passed", RunID: runID, EvidenceDir: afterAssistView.EvidenceDir})

	// Safe canonical resume past the dismissed overlay.
	if err := host.Control(runCtx, runID, computer.Control{Kind: "resume", Epoch: afterAssistView.State.Epoch}); err != nil {
		_, _ = cancelTrial(host, runID, afterAssistView, err)
		return recordFail("assist_resume", runID, afterAssistView.EvidenceDir, err)
	}
	expected := expectedForm{Tenant: opts.Tenant, MemberID: "M-1001", SubaccountName: "Qualification"}
	if opts.Bridge != nil {
		opts.Bridge.SetTrial(runID, expected)
	}
	finalView, _, waitErr := waitTrialWithBridge(runCtx, host, runID, opts.Approver, opts.Bridge, expected)
	if waitErr != nil {
		return recordFail("assist_resume", runID, finalView.EvidenceDir, waitErr)
	}
	if !finalView.Finished {
		return recordFail("assist_resume", runID, finalView.EvidenceDir, errors.New("run did not finish after canonical resume"))
	}
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "assist_resume", Status: "passed", RunID: runID, EvidenceDir: finalView.EvidenceDir})

	// Verify assistance.json metadata, campaign pricing settlement, and watched-input scrubbing.
	afterBudget, err := host.CampaignBudget(ctx)
	if err != nil {
		return recordFail("assist_verify", runID, finalView.EvidenceDir, err)
	}
	rec, err := verifyAssistBundle(finalView.EvidenceDir, beforeBudget, afterBudget, finalView.Records, watched, opts.Secrets, true)
	if err != nil {
		return recordFail("assist_verify", runID, finalView.EvidenceDir, err)
	}
	rep.Stages = append(rep.Stages, stageOutcome{Stage: "assist_verify", Status: "passed", RunID: runID, EvidenceDir: finalView.EvidenceDir})

	rep.ModelRequests = rec.Steps
	rep.Status = "qualified"
	rep.Qualified = true
	return rep
}

func verifyDiscoveryBundle(evidenceDir string, watched, secrets []string, requireLive bool) (discoveryMetadata, error) {
	discPath := filepath.Join(evidenceDir, "discovery.json")
	rawMeta, err := os.ReadFile(discPath)
	if err != nil {
		return discoveryMetadata{}, fmt.Errorf("read discovery.json: %w", err)
	}
	if err := scanForLeaks("discovery.json", rawMeta, watched, secrets); err != nil {
		return discoveryMetadata{}, err
	}
	var meta discoveryMetadata
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return discoveryMetadata{}, fmt.Errorf("decode discovery.json: %w", err)
	}
	if meta.Model != app.DiscoveryModel {
		return discoveryMetadata{}, fmt.Errorf("discovery model = %q, want %q", meta.Model, app.DiscoveryModel)
	}
	if meta.PromptRevision != app.DiscoveryPromptRevision {
		return discoveryMetadata{}, fmt.Errorf("discovery prompt_revision = %q, want %q", meta.PromptRevision, app.DiscoveryPromptRevision)
	}
	if meta.PriceRevision != app.CampaignPriceRevision {
		return discoveryMetadata{}, fmt.Errorf("discovery price_revision = %q, want %q", meta.PriceRevision, app.CampaignPriceRevision)
	}
	if !meta.Published {
		return discoveryMetadata{}, errors.New("discovery did not publish a compiled capability")
	}
	if meta.Live {
		if meta.Provider != app.DiscoveryProviderGemini || meta.EvidenceClass != app.DiscoveryEvidenceLive || meta.Fixture != "" || meta.Budget.Settled <= 0 {
			return discoveryMetadata{}, fmt.Errorf("non-live evidence claims live: true (provider=%q evidence_class=%q fixture=%q settled=%d)",
				meta.Provider, meta.EvidenceClass, meta.Fixture, meta.Budget.Settled)
		}
	} else if requireLive {
		return discoveryMetadata{}, fmt.Errorf("discovery evidence is not live (provider=%q evidence_class=%q)", meta.Provider, meta.EvidenceClass)
	}

	sessionPath := filepath.Join(evidenceDir, "model-session.json")
	rawSession, err := os.ReadFile(sessionPath)
	if err != nil {
		return discoveryMetadata{}, fmt.Errorf("read model-session.json: %w", err)
	}
	if err := scanForLeaks("model-session.json", rawSession, watched, secrets); err != nil {
		return discoveryMetadata{}, err
	}
	var modelSession struct {
		Provider string          `json:"provider"`
		Model    string          `json:"model"`
		Events   []session.Event `json:"events"`
	}
	if err := json.Unmarshal(rawSession, &modelSession); err != nil {
		return discoveryMetadata{}, fmt.Errorf("decode model-session.json: %w", err)
	}
	if modelSession.Provider != meta.Provider || modelSession.Model != meta.Model {
		return discoveryMetadata{}, fmt.Errorf("model-session.json names %s/%s but discovery.json names %s/%s", modelSession.Provider, modelSession.Model, meta.Provider, meta.Model)
	}
	if err := verifyDiscoverySessionOrder(modelSession.Events); err != nil {
		return discoveryMetadata{}, err
	}

	journalPath := filepath.Join(evidenceDir, "events.jsonl")
	rawJournal, err := os.ReadFile(journalPath)
	if err != nil {
		return discoveryMetadata{}, fmt.Errorf("read events.jsonl: %w", err)
	}
	if err := verifyDiscoveryJournal(rawJournal); err != nil {
		return discoveryMetadata{}, err
	}

	capPath := filepath.Join(evidenceDir, "discovered-capability.json")
	rawCap, err := os.ReadFile(capPath)
	if err != nil {
		return discoveryMetadata{}, fmt.Errorf("read discovered-capability.json: %w", err)
	}
	if err := scanForLeaks("discovered-capability.json", rawCap, watched, secrets); err != nil {
		return discoveryMetadata{}, err
	}
	if err := verifyPublishedCapabilityBytes(rawCap); err != nil {
		return discoveryMetadata{}, err
	}
	return meta, nil
}

// discoveryAction is one tool call as the discovery executor sees it: a command
// the model wrote as a text line is the tool that line runs.
type discoveryAction struct {
	tool     string
	conclude bool
}

func discoveryActionOf(tc session.ToolCallData) discoveryAction {
	name, arguments := tc.Name, []byte(tc.Arguments)
	if name == "line_command" {
		var line struct {
			Line string `json:"line"`
		}
		if json.Unmarshal(arguments, &line) != nil {
			return discoveryAction{}
		}
		verb, rest, _ := strings.Cut(strings.TrimSpace(line.Line), " ")
		arguments = []byte(rest)
		switch strings.ToLower(verb) {
		case "observe", "wait":
			name = "desktop_observe"
		case "step", "click":
			name = "desktop_step"
		case "publish":
			name = "capability_publish"
		default:
			return discoveryAction{}
		}
	}
	var step struct {
		Kind  string `json:"kind"`
		Steps []struct {
			Kind string `json:"kind"`
		} `json:"steps"`
	}
	_ = json.Unmarshal(arguments, &step)
	switch name {
	case "desktop_plan_execute":
		return discoveryAction{tool: "desktop_step", conclude: len(step.Steps) == 1 && step.Steps[0].Kind == "conclude"}
	default:
		return discoveryAction{tool: name, conclude: step.Kind == "conclude"}
	}
}

func verifyDiscoverySessionOrder(events []session.Event) error {
	callByID := map[llm.CallID]discoveryAction{}
	seenInitialScreenshot := false
	seenDesktopStep := false
	seenPublish := false
	lastObsID := ""

	for _, ev := range events {
		switch ev.Type {
		case session.ToolCall:
			var tc session.ToolCallData
			if err := json.Unmarshal(ev.Data, &tc); err != nil {
				return fmt.Errorf("decode tool/call: %w", err)
			}
			action := discoveryActionOf(tc)
			callByID[tc.ID] = action
			switch action.tool {
			case "desktop_step":
				if !seenInitialScreenshot {
					return errors.New("out-of-order screenshot: desktop_step called before desktop_observe returned a scoped screenshot")
				}
				seenDesktopStep = true
			case "capability_publish":
				seenPublish = true
			}
		case session.ToolResult:
			var tr session.ToolResultData
			if err := json.Unmarshal(ev.Data, &tr); err != nil {
				return fmt.Errorf("decode tool/result: %w", err)
			}
			tc, ok := callByID[tr.ToolCallID]
			if !ok || tr.IsError {
				continue
			}
			switch tc.tool {
			case "desktop_observe":
				obsID, hasImage := extractScreenshotFromToolResult(tr, lastObsID)
				if !hasImage {
					return errors.New("desktop_observe tool result did not return a scoped screenshot image")
				}
				seenInitialScreenshot = true
				if obsID != "" {
					lastObsID = obsID
				}
			case "desktop_step":
				if tc.conclude {
					continue
				}
				obsID, hasImage := extractScreenshotFromToolResult(tr, lastObsID)
				if !hasImage {
					return errors.New("desktop_step did not return a fresh post-action screenshot image")
				}
				if obsID != "" && lastObsID != "" && obsID == lastObsID {
					return fmt.Errorf("desktop_step returned stale screenshot observation %q instead of a fresh post-action screenshot", obsID)
				}
				if obsID != "" {
					lastObsID = obsID
				}
			}
		}
	}
	if !seenInitialScreenshot {
		return errors.New("discovery session missing initial scoped screenshot via desktop_observe")
	}
	if !seenDesktopStep {
		return errors.New("discovery session missing desktop_step tool decisions")
	}
	if !seenPublish {
		return errors.New("discovery session missing capability_publish tool call")
	}
	return nil
}

// extractScreenshotFromToolResult reads which capture a result carries. A frame
// identical to the one already sent is reported "unchanged" in place of its
// image; that counts only as a new capture after an earlier one.
func extractScreenshotFromToolResult(tr session.ToolResultData, lastObsID string) (obsID string, hasImage bool) {
	unchanged := false
	for _, block := range tr.Content {
		switch b := block.(type) {
		case llm.ImageBlock:
			if len(b.Data) > 0 {
				hasImage = true
			}
		case llm.TextBlock:
			// The screen's own text is quoted onto one line each, so only the
			// executor can start a line with [META].
			for line := range strings.Lines(b.Text) {
				fields := strings.Fields(line)
				if len(fields) == 0 || fields[0] != "[META]" {
					continue
				}
				for _, field := range fields[1:] {
					switch key, value, _ := strings.Cut(field, "="); key {
					case "observation_id":
						obsID = value
					case "frame_status":
						unchanged = value == "unchanged"
					}
				}
			}
		}
	}
	return obsID, hasImage || unchanged && obsID != "" && lastObsID != "" && obsID != lastObsID
}

func verifyDiscoveryJournal(raw []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	seenObsBeforeDispatch := false
	seenDispatched := false
	seenObsAfterDispatch := false
	lastObsID := ""
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec computer.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return fmt.Errorf("decode desktop journal record: %w", err)
		}
		if rec.Kind == "observation" && rec.Observation != nil && rec.Observation.Complete {
			if !seenDispatched {
				seenObsBeforeDispatch = true
			} else if rec.Observation.ID != "" && rec.Observation.ID != lastObsID {
				seenObsAfterDispatch = true
			}
			lastObsID = rec.Observation.ID
		}
		if rec.Event != nil && rec.Event.Kind == "receipt" && rec.Event.Delivery == "sent" {
			if !seenObsBeforeDispatch {
				return errors.New("desktop journal dispatched native action before initial scoped observation")
			}
			seenDispatched = true
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if !seenObsBeforeDispatch || !seenDispatched || !seenObsAfterDispatch {
		return fmt.Errorf("desktop journal incomplete: obs_before=%v dispatched=%v obs_after=%v",
			seenObsBeforeDispatch, seenDispatched, seenObsAfterDispatch)
	}
	return nil
}

func verifyContinuationBundle(stage2Meta discoveryMetadata, stage3Dir string, watched, secrets []string, requireLive bool) (discoveryMetadata, error) {
	stage3Meta, err := verifyDiscoveryBundle(stage3Dir, watched, secrets, requireLive)
	if err != nil {
		return discoveryMetadata{}, err
	}
	if stage3Meta.Steps <= 0 || stage3Meta.Usage.InputTokens <= 0 {
		return discoveryMetadata{}, errors.New("continuation did not execute a new live model request after session restore")
	}
	if requireLive && stage3Meta.Budget.Settled <= stage2Meta.Budget.Settled {
		return discoveryMetadata{}, fmt.Errorf("continuation settled count %d did not advance beyond stage 2 settled count %d",
			stage3Meta.Budget.Settled, stage2Meta.Budget.Settled)
	}
	return stage3Meta, nil
}

func verifyPublishedCapabilityBytes(raw []byte) error {
	p, err := workflow.Compile(raw)
	if err != nil {
		return fmt.Errorf("compile published capability: %w", err)
	}
	c := p.Capability()
	if c.SchemaVersion != 1 {
		return fmt.Errorf("published capability schema_version = %d, want 1", c.SchemaVersion)
	}
	if len(c.Outputs) == 0 || len(c.Outcomes) == 0 {
		return errors.New("published capability must declare outputs and outcomes")
	}
	for name, sel := range c.Targets {
		if len(sel.Strategies) == 0 || sel.Rationale == "" || sel.Stability == "" {
			return fmt.Errorf("published capability target %q missing strategies/rationale/stability", name)
		}
	}
	return nil
}

func sanitizeDiscoveryEvidence(root, runID, privateDir string, watched, secrets []string) (string, error) {
	destDir := filepath.Join(root, "evidence", "discovery", runID)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", err
	}
	copies := []struct {
		src string
		dst string
	}{
		{"discovered-capability.json", "capability.json"},
		{"discovery.json", "discovery.json"},
		{"model-session.json", "model-session.json"},
		{"bundle.json", "bundle.json"},
	}
	for _, item := range copies {
		raw, err := os.ReadFile(filepath.Join(privateDir, item.src))
		if err != nil {
			return "", fmt.Errorf("sanitize read %s: %w", item.src, err)
		}
		if err := scanForLeaks(item.dst, raw, watched, secrets); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(destDir, item.dst), raw, 0o600); err != nil {
			return "", fmt.Errorf("sanitize write %s: %w", item.dst, err)
		}
	}
	if _, err := os.Stat(filepath.Join(destDir, "session.json")); err == nil {
		return "", errors.New("private continuation session.json must never be copied into published evidence")
	}
	capRaw, err := os.ReadFile(filepath.Join(destDir, "capability.json"))
	if err != nil {
		return "", err
	}
	if err := verifyPublishedCapabilityBytes(capRaw); err != nil {
		return "", err
	}
	discRaw, err := os.ReadFile(filepath.Join(destDir, "discovery.json"))
	if err != nil {
		return "", err
	}
	var meta discoveryMetadata
	if err := json.Unmarshal(discRaw, &meta); err != nil {
		return "", err
	}
	if !meta.Live || meta.EvidenceClass != app.DiscoveryEvidenceLive {
		return "", fmt.Errorf("sanitized discovery.json lost live evidence class: live=%v evidence_class=%q", meta.Live, meta.EvidenceClass)
	}
	return destDir, nil
}

func verifyAssistBundle(evidenceDir string, beforeBudget, afterBudget app.CampaignBudget, records []computer.Record, watched, secrets []string, requireLive bool) (app.AssistanceEvidence, error) {
	assistPath := filepath.Join(evidenceDir, "assistance.json")
	raw, err := os.ReadFile(assistPath)
	if err != nil {
		return app.AssistanceEvidence{}, fmt.Errorf("read assistance.json: %w", err)
	}
	if err := scanForLeaks("assistance.json", raw, watched, secrets); err != nil {
		return app.AssistanceEvidence{}, err
	}
	var rec app.AssistanceEvidence
	if err := json.Unmarshal(raw, &rec); err != nil {
		return app.AssistanceEvidence{}, fmt.Errorf("decode assistance.json: %w", err)
	}
	if rec.Model != app.DiscoveryModel {
		return app.AssistanceEvidence{}, fmt.Errorf("assistance model = %q, want %q", rec.Model, app.DiscoveryModel)
	}
	if rec.PriceRevision != app.CampaignPriceRevision {
		return app.AssistanceEvidence{}, fmt.Errorf("assistance price_revision = %q, want %q", rec.PriceRevision, app.CampaignPriceRevision)
	}
	if !rec.Admitted {
		return app.AssistanceEvidence{}, errors.New("assistance record reports safe recovery was not admitted")
	}
	if rec.Live {
		if rec.Provider != app.DiscoveryProviderGemini || rec.EvidenceClass != app.DiscoveryEvidenceLive || rec.Fixture != "" || rec.Budget.Settled <= 0 {
			return app.AssistanceEvidence{}, fmt.Errorf("non-live assistance evidence claims live: true (provider=%q evidence_class=%q fixture=%q settled=%d)",
				rec.Provider, rec.EvidenceClass, rec.Fixture, rec.Budget.Settled)
		}
	} else if requireLive {
		return app.AssistanceEvidence{}, fmt.Errorf("assistance evidence is not live (provider=%q evidence_class=%q)", rec.Provider, rec.EvidenceClass)
	}

	if requireLive {
		if afterBudget.SettledAttempts <= beforeBudget.SettledAttempts {
			return app.AssistanceEvidence{}, fmt.Errorf("campaign ledger settled count did not increase during assisted recovery (%d -> %d)",
				beforeBudget.SettledAttempts, afterBudget.SettledAttempts)
		}
		expectedCharge, err := app.CampaignLedgerPrices().Charge(rec.Usage)
		if err != nil {
			return app.AssistanceEvidence{}, fmt.Errorf("price assistance usage: %w", err)
		}
		deltaSpent := afterBudget.SpentNanoUSD - beforeBudget.SpentNanoUSD
		if deltaSpent < expectedCharge {
			return app.AssistanceEvidence{}, fmt.Errorf("assisted recovery under-metered: spent delta %d nano-USD < conservative campaign charge %d nano-USD",
				deltaSpent, expectedCharge)
		}
	}

	if !faultReached("overlay", records, false) {
		return app.AssistanceEvidence{}, errors.New("overlay fault was not observed in assisted recovery run records")
	}
	if !verifySafeCanonicalResume(records) {
		return app.AssistanceEvidence{}, errors.New("assisted recovery records do not show safe canonical resume after overlay dismissal")
	}
	return rec, nil
}

func verifySafeCanonicalResume(records []computer.Record) bool {
	seenOverlay := false
	seenPostOverlayClear := false
	for _, rec := range records {
		if rec.Observation == nil || !rec.Observation.Complete {
			continue
		}
		hasNotice := false
		for _, n := range rec.Observation.Nodes {
			if n.Name == "Session notice" {
				hasNotice = true
				break
			}
		}
		if hasNotice {
			seenOverlay = true
		} else if seenOverlay {
			seenPostOverlayClear = true
		}
	}
	return seenOverlay && seenPostOverlayClear
}

func scanForLeaks(name string, raw []byte, watched, secrets []string) error {
	text := string(raw)
	for _, w := range watched {
		if w != "" && strings.Contains(text, w) {
			return fmt.Errorf("leaked watched value %q in %s", w, name)
		}
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			return fmt.Errorf("leaked secret credential in %s", name)
		}
	}
	if googleAPIKeyPattern.MatchString(text) {
		return fmt.Errorf("leaked Google API key pattern in %s", name)
	}
	for _, tok := range forbiddenSanitizedTokens {
		if strings.Contains(text, tok) {
			return fmt.Errorf("leaked provider-private continuation token %q in %s", tok, name)
		}
	}
	return nil
}

// verifySanitizedArtifacts enforces refuseExposedCredentials on root and scans
// every file under dirs for leaked credentials, watched member inputs,
// forbidden provider-private continuation tokens, or private session.json files.
func verifySanitizedArtifacts(root string, dirs []string, watched []string, getenv func(string) string) error {
	if err := refuseExposedCredentials(nil, root, getenv); err != nil {
		return err
	}
	secrets := activeGeminiSecrets(getenv)
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		target := dir
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		info, err := os.Stat(target)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat sanitized artifact path %s: %w", dir, err)
		}
		checkFile := func(path string) error {
			if filepath.Base(path) == "session.json" {
				return fmt.Errorf("private continuation session.json must not be present in sanitized artifacts: %s", path)
			}
			fi, err := os.Stat(path)
			if err != nil {
				return err
			}
			if !fi.Mode().IsRegular() || fi.Size() == 0 || fi.Size() > 16<<20 {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			return scanForLeaks(rel, raw, watched, secrets)
		}
		if !info.IsDir() {
			if err := checkFile(target); err != nil {
				return err
			}
			continue
		}
		if err := filepath.WalkDir(target, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			return checkFile(path)
		}); err != nil {
			return err
		}
	}
	return nil
}

func sha256File(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// hostReady names the core checks that keep a campaign from starting. A Unix
// `go run ./cmd/qualify` does not link the FFI runtime; only text a person types
// needs it, and these scenarios type none, so that alone does not refuse one.
func hostReady(diag app.Diagnostic) error {
	if diag.Ready {
		return nil
	}
	failed, unlinked := []string{}, false
	for _, check := range diag.Checks {
		if check.Scope != app.DiagnosticScopeCore || check.Status != app.DiagnosticStatusFail {
			continue
		}
		if check.ID == "gusset" && diag.Gusset == "not_linked" {
			unlinked = true
			continue
		}
		failed = append(failed, check.Label+": "+check.Detail)
	}
	if len(failed) == 0 && unlinked {
		return nil
	}
	return errors.New(cmp.Or(strings.Join(failed, "; "), "no check says why"))
}
