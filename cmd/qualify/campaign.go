package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// guidedCampaignScenarios is the canonical sequence of human-approved mutation,
// takeover, visual-click, post-commit fault, and assisted-recovery scenarios
// executed through the loopback 127.0.0.1 operator bridge.
var guidedCampaignScenarios = []string{
	"creation",
	"session-expired",
	"visual-click",
	"commit-noop",
	"false-ack",
	"crash-after-commit",
	"uncertain-delivery",
	"gemini-assist",
}

// guidedScenarioRecord captures the independent verification, saved-state
// oracle, reconciliation, and sanitized bundle provenance for one scenario in a
// guided host campaign.
type guidedScenarioRecord struct {
	Scenario                 string              `json:"scenario"`
	Tenant                   string              `json:"tenant"`
	Status                   string              `json:"status"` // "passed", "incomplete", "failed"
	ReportPath               string              `json:"report_path,omitempty"`
	RunID                    string              `json:"run_id,omitempty"`
	EvidenceDir              string              `json:"evidence_dir,omitempty"`
	SanitizedBundleDir       string              `json:"sanitized_bundle_dir,omitempty"`
	CapabilitySHA256         string              `json:"capability_sha256,omitempty"`
	ContractSHA256           string              `json:"contract_sha256,omitempty"`
	Phase                    workflow.Phase      `json:"phase,omitempty"`
	Verdict                  string              `json:"verdict,omitempty"`
	Outcome                  string              `json:"outcome,omitempty"`
	Oracle                   string              `json:"oracle,omitempty"`
	OracleVerified           bool                `json:"oracle_verified"`
	TaskOracleError          string              `json:"task_oracle_error,omitempty"`
	UIAcknowledgmentObserved bool                `json:"ui_acknowledgment_observed,omitempty"`
	ApprovalDenied           bool                `json:"approval_denied,omitempty"`
	ApprovedActionIDs        []string            `json:"approved_action_ids,omitempty"`
	FaultReached             bool                `json:"fault_reached,omitempty"`
	ReconciliationPath       string              `json:"reconciliation_path,omitempty"`
	ReconciliationVerified   bool                `json:"reconciliation_verified,omitempty"`
	AssistancePath           string              `json:"assistance_path,omitempty"`
	ExpectedBehaviorVerified bool                `json:"expected_behavior_verified"`
	CampaignPassed           bool                `json:"campaign_passed"`
	Error                    string              `json:"error,omitempty"`
	IncompleteReason         string              `json:"incomplete_reason,omitempty"`
	GeminiAssist             *geminiAssistReport `json:"gemini_assist,omitempty"`
}

// campaignManifest is the single auditable manifest emitted by a guided host
// campaign, binding exact executable SHA-256 digests, visual anchor capture,
// campaign budget settlement, PromptCacheKey usage, verifier verdicts, and
// independent saved-state oracle outcomes.
type campaignManifest struct {
	SchemaVersion                int                       `json:"schema_version"`
	StartedAt                    string                    `json:"started_at"`
	CompletedAt                  string                    `json:"completed_at,omitempty"`
	Platform                     string                    `json:"platform"`
	Architecture                 string                    `json:"architecture"`
	DesktopSession               string                    `json:"desktop_session"`
	Backend                      string                    `json:"backend,omitempty"`
	Tenant                       string                    `json:"tenant"`
	Interactive                  bool                      `json:"interactive"`
	OperatorBridge               bool                      `json:"operator_bridge"`
	Provenance                   provenance                `json:"provenance"`
	VisualAnchor                 *anchorCaptureRecord      `json:"visual_anchor,omitempty"`
	BudgetSettlement             *campaignBudgetSettlement `json:"budget_settlement,omitempty"`
	PromptCache                  *promptCacheUsage         `json:"prompt_cache,omitempty"`
	Scenarios                    []guidedScenarioRecord    `json:"scenarios"`
	PassedScenarios              int                       `json:"passed_scenarios"`
	IncompleteScenarios          int                       `json:"incomplete_scenarios"`
	FailedScenarios              int                       `json:"failed_scenarios"`
	AllExpectedBehaviorsVerified bool                      `json:"all_expected_behaviors_verified"`
}

func summarizeCampaignManifest(m *campaignManifest) {
	m.PassedScenarios = 0
	m.IncompleteScenarios = 0
	m.FailedScenarios = 0
	for _, s := range m.Scenarios {
		switch s.Status {
		case "passed":
			m.PassedScenarios++
		case "incomplete":
			m.IncompleteScenarios++
		default:
			m.FailedScenarios++
		}
	}
	m.AllExpectedBehaviorsVerified = len(m.Scenarios) > 0 &&
		m.PassedScenarios == len(m.Scenarios) &&
		m.IncompleteScenarios == 0 &&
		m.FailedScenarios == 0
}

func parseGuidedScenarios(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return append([]string(nil), guidedCampaignScenarios...), nil
	}
	parts := strings.Split(raw, ",")
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		if !slices.Contains(guidedCampaignScenarios, name) {
			return nil, fmt.Errorf("unsupported guided campaign scenario %q (allowed: %s)", name, strings.Join(guidedCampaignScenarios, ", "))
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate guided campaign scenario %q", name)
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, errors.New("guided campaign requires at least one scenario")
	}
	return out, nil
}

// exportSanitizedScenarioBundle copies public evidence files from srcDir into
// dstDir, refusing private continuation sessions or any file containing watched
// member inputs, credentials, or forbidden continuation tokens.
func exportSanitizedScenarioBundle(srcDir, dstDir string, watched, secrets []string) (string, error) {
	if strings.TrimSpace(srcDir) == "" {
		return "", errors.New("cannot export sanitized bundle: empty source evidence directory")
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return "", fmt.Errorf("create sanitized bundle dir: %w", err)
	}
	copied := 0
	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		base := d.Name()
		// Never copy private continuation sessions or raw unmasked frames.
		if base == "session.json" || strings.HasPrefix(strings.ToLower(base), "raw") {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read evidence file %s: %w", rel, err)
		}
		if !strings.HasSuffix(strings.ToLower(base), ".png") {
			if err := scanForLeaks(rel, raw, watched, secrets); err != nil {
				return err
			}
		}
		target := filepath.Join(dstDir, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return fmt.Errorf("write sanitized evidence file %s: %w", rel, err)
		}
		copied++
		return nil
	})
	if err != nil {
		return "", err
	}
	if copied == 0 {
		return "", fmt.Errorf("no public evidence files found in %s", srcDir)
	}
	return dstDir, nil
}

func saveManifest(path string, m campaignManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(filepath.Dir(path), ".campaign-manifest-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

type guidedCampaignOptions struct {
	Root                  string
	Broker                string
	Bank                  string
	Verifier              string
	Tenant                string
	Scenarios             []string
	OutPath               string
	ExportDir             string
	VisualClickCapability string
	SkipAnchorCapture     bool
	BudgetCapNanoUSD      int64
	Timeout               time.Duration
	Interactive           bool
	Output                io.Writer
}

func runGuidedCampaign(ctx context.Context, opts guidedCampaignOptions) error {
	if !opts.Interactive {
		return errors.New("--guided-campaign requires --interactive with an attached human terminal; approvals are never scripted or piped")
	}
	if err := refuseAgentEnvironment(os.Getenv); err != nil {
		return err
	}
	if err := validateLinuxSession(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE")); err != nil {
		return err
	}
	if slices.Contains(opts.Scenarios, "gemini-assist") {
		if err := refuseExposedCredentials(os.Args, opts.Root, os.Getenv); err != nil {
			return err
		}
	}
	out := opts.Output
	if out == nil {
		out = os.Stderr
	}
	human, err := newTerminalApprover(ctx, os.Stdin, out)
	if err != nil {
		return err
	}
	useBridge, err := human.chooseBridge(ctx)
	if err != nil {
		return err
	}
	if !useBridge && slices.Contains(opts.Scenarios, "session-expired") {
		return errors.New("guided campaign includes session-expired which requires the 127.0.0.1 operator bridge; re-run and type 'enable'")
	}

	prov, err := bindCampaignWithCapability(ctx, opts.Root, opts.Broker, opts.Bank, opts.Verifier, "creation", "")
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{
		Root:                     opts.Root,
		Broker:                   opts.Broker,
		Verifier:                 opts.Verifier,
		Bank:                     opts.Bank,
		VerifierSHA256:           prov.Files["verifier"].SHA256,
		CampaignBudgetCapNanoUSD: opts.BudgetCapNanoUSD,
	})
	if err != nil {
		return err
	}
	defer a.Close()

	if err := a.RequireDesktopProfile(opts.Tenant); err != nil {
		return err
	}
	diag := a.Doctor(ctx)
	if err := requireSessionBackend(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE"), diag); err != nil {
		return err
	}
	backend, _ := brokerCapture(diag)

	var bridge *qualifybridge.Server
	if useBridge {
		bridge, err = qualifybridge.New(a, qualifybridge.Options{})
		if err != nil {
			return err
		}
		defer func() {
			closeCtx, cancelClose := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelClose()
			_ = bridge.Close(closeCtx)
		}()
		fmt.Fprintf(out, "\nGuided qualification operator bridge listening on %s\nCampaign token (valid until this campaign ends): %s\nOpen %s/#token=%s in your local browser to inspect masked observations, takeover controls, and approve checkpoints.\n\n",
			bridge.URL(), bridge.Token(), bridge.URL(), bridge.Token())
	}

	beforeBudget, err := a.CampaignBudget(ctx)
	if err != nil {
		return fmt.Errorf("inspect initial campaign budget: %w", err)
	}

	exportDir := opts.ExportDir
	if exportDir == "" {
		exportDir = filepath.Join(filepath.Dir(opts.OutPath), "bundles")
	}

	manifest := campaignManifest{
		SchemaVersion:  1,
		StartedAt:      time.Now().UTC().Format(time.RFC3339),
		Platform:       runtime.GOOS,
		Architecture:   runtime.GOARCH,
		DesktopSession: os.Getenv("XDG_SESSION_TYPE"),
		Backend:        backend,
		Tenant:         opts.Tenant,
		Interactive:    opts.Interactive,
		OperatorBridge: bridge != nil,
		Provenance:     prov,
		Scenarios:      make([]guidedScenarioRecord, 0, len(opts.Scenarios)),
	}

	// Reserve the manifest path before running scenarios so existing manifests are never overwritten.
	if err := os.MkdirAll(filepath.Dir(opts.OutPath), 0o700); err != nil {
		return err
	}
	reserveFile, err := os.OpenFile(opts.OutPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(json.NewEncoder(reserveFile).Encode(manifest), reserveFile.Close()); err != nil {
		return err
	}

	visualCapPath := opts.VisualClickCapability
	if slices.Contains(opts.Scenarios, "visual-click") {
		if visualCapPath == "" {
			visualCapPath = filepath.Join(opts.Root, "examples", "visual-click.json")
		}
		if err := requireCapturedAnchorAt(visualCapPath); err != nil {
			if opts.SkipAnchorCapture {
				return fmt.Errorf("visual-click anchor invalid and --skip-anchor-capture set: %w", err)
			}
			hostAnchorPath := filepath.Join(opts.Root, ".local", "qualify", "visual-click-host.json")
			fmt.Fprintf(out, "[anchor] Capturing fresh host visual anchor for Confirm creation on tenant %s...\n", opts.Tenant)
			captured, capErr := captureHostVisualAnchor(ctx, a, opts.Tenant, filepath.Join(opts.Root, "examples", "visual-click.json"), hostAnchorPath, opts.Timeout)
			if capErr != nil {
				return fmt.Errorf("host visual-anchor capture failed: %w", capErr)
			}
			manifest.VisualAnchor = &captured
			visualCapPath = captured.CapabilityPath
			fmt.Fprintf(out, "[anchor] Captured non-placeholder anchor sha256=%s (%dx%d) -> %s\n", captured.SHA256, captured.Width, captured.Height, captured.CapabilityPath)
		}
	}

	watched := []string{"M-1001", "Alex Morgan", "Qualification"}
	secrets := activeGeminiSecrets(os.Getenv)

	for i, scenario := range opts.Scenarios {
		fmt.Fprintf(out, "\n=== [%d/%d] Scenario: %s (tenant=%s) ===\n", i+1, len(opts.Scenarios), scenario, opts.Tenant)
		rec := guidedScenarioRecord{
			Scenario: scenario,
			Tenant:   opts.Tenant,
			Status:   "failed",
		}
		if ctx.Err() != nil {
			rec.Error = ctx.Err().Error()
			manifest.Scenarios = append(manifest.Scenarios, rec)
			break
		}
		if err := prov.check(); err != nil {
			rec.Error = err.Error()
			manifest.Scenarios = append(manifest.Scenarios, rec)
			break
		}

		if scenario == "gemini-assist" {
			host := &appGeminiHost{app: a, verifier: opts.Verifier}
			assistRep := runGeminiAssistQualification(ctx, host, geminiAssistOptions{
				Tenant:     opts.Tenant,
				Timeout:    opts.Timeout,
				Approver:   human,
				Bridge:     bridge,
				Provenance: prov,
				Secrets:    secrets,
			})
			rec.GeminiAssist = &assistRep
			rec.RunID = assistRep.RunID
			rec.EvidenceDir = assistRep.EvidenceDir
			rec.IncompleteReason = assistRep.IncompleteReason
			rec.CampaignPassed = assistRep.Qualified
			rec.ExpectedBehaviorVerified = assistRep.Qualified
			if assistRep.EvidenceDir != "" {
				assistPath := filepath.Join(assistRep.EvidenceDir, "assistance.json")
				if _, statErr := os.Stat(assistPath); statErr == nil {
					rec.AssistancePath = assistPath
				}
				bundleDst := filepath.Join(exportDir, fmt.Sprintf("%s-%s", scenario, opts.Tenant))
				if exported, expErr := exportSanitizedScenarioBundle(assistRep.EvidenceDir, bundleDst, watched, secrets); expErr == nil {
					rec.SanitizedBundleDir = exported
				} else {
					rec.Error = strings.TrimPrefix(rec.Error+"; export bundle: "+expErr.Error(), "; ")
				}
			}
			switch assistRep.Status {
			case "qualified":
				rec.Status = "passed"
			case "incomplete":
				rec.Status = "incomplete"
			default:
				rec.Status = "failed"
				if len(assistRep.Stages) > 0 {
					rec.Error = assistRep.Stages[len(assistRep.Stages)-1].Error
				}
			}
			manifest.Scenarios = append(manifest.Scenarios, rec)
			summarizeCampaignManifest(&manifest)
			if err := saveManifest(opts.OutPath, manifest); err != nil {
				return err
			}
			continue
		}

		capPath, contractPath := scenarioArtifactsWithOverride(scenario, visualCapPath)
		if capDigest, err := sha256File(resolvePath(opts.Root, capPath)); err == nil {
			rec.CapabilitySHA256 = capDigest
		}
		if contractDigest, err := sha256File(resolvePath(opts.Root, contractPath)); err == nil {
			rec.ContractSHA256 = contractDigest
		}
		req := app.StartRequest{
			CapabilityPath: capPath,
			ContractPath:   contractPath,
			Tenant:         opts.Tenant,
			Inputs: map[string]workflow.Value{
				"member_id":       {Type: "string", Text: "M-1001"},
				"subaccount_name": {Type: "string", Text: "Qualification"},
			},
			Fault: "none",
		}
		if scenario != "creation" && scenario != "visual-click" {
			req.Fault = scenario
		}

		item := result{Tenant: opts.Tenant, Index: 1, Scenario: scenario, Verdict: "unavailable", Outcome: "blocked", Oracle: "not checked", Attempted: true}
		runID, startErr := a.Start(req)
		if startErr != nil {
			rec.Error = startErr.Error()
			manifest.Scenarios = append(manifest.Scenarios, rec)
			summarizeCampaignManifest(&manifest)
			_ = saveManifest(opts.OutPath, manifest)
			continue
		}
		item.RunID = runID
		runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		expectedInput := expectedForm{Tenant: opts.Tenant, MemberID: "M-1001", SubaccountName: "Qualification"}
		if bridge != nil {
			bridge.SetTrial(runID, expectedInput)
		}
		view, approvals, waitErr := waitTrialWithBridge(runCtx, a, runID, human, bridge, expectedInput)
		cancel()

		item.ApprovalDenied = approvals.Denied
		item.ApprovedActionIDs = approvals.Granted
		item.Phase = view.State.Phase
		item.EvidenceDir = view.EvidenceDir
		item.Error = view.Error
		if waitErr != nil {
			item.Error = errors.Join(waitErr, optionalError(item.Error)).Error()
		}
		if item.Error == "" && view.State.Phase != workflow.Completed {
			item.Error = view.State.Reason
		}
		if view.Report != nil {
			item.Verdict = view.Report.Verdict
		}
		item.FaultReached = faultReached(scenario, view.Records, item.ApprovalDenied)
		statePath := filepath.Join(a.Root(), ".local", "bank", runID, "state.json")
		approved := len(approvals.Granted) > 0 && !approvals.Denied
		expected := expectation(scenario, approved)
		oracleErr, taskOracleErr := scenarioOracles(statePath, opts.Tenant, scenario, approved)
		if oracleErr == nil {
			item.Oracle = expected.description()
			item.OracleVerified = true
		} else {
			item.Oracle = oracleErr.Error()
		}
		if taskOracleErr != nil {
			item.TaskOracleError = taskOracleErr.Error()
		}
		item.Outcome = classify(view, item.Verdict, item.Error, taskOracleErr)
		item.ExpectedBehaviorVerified = expectedBehavior(scenario, view, &item, oracleErr, taskOracleErr)

		rec.RunID = item.RunID
		rec.EvidenceDir = item.EvidenceDir
		rec.Phase = item.Phase
		rec.Verdict = item.Verdict
		rec.Outcome = item.Outcome
		rec.Oracle = item.Oracle
		rec.OracleVerified = item.OracleVerified
		rec.TaskOracleError = item.TaskOracleError
		rec.UIAcknowledgmentObserved = item.UIAcknowledgmentObserved
		rec.ApprovalDenied = item.ApprovalDenied
		rec.ApprovedActionIDs = item.ApprovedActionIDs
		rec.FaultReached = item.FaultReached
		rec.ExpectedBehaviorVerified = item.ExpectedBehaviorVerified
		rec.CampaignPassed = item.ExpectedBehaviorVerified && item.OracleVerified && item.RunID != ""
		rec.Error = item.Error

		if scenario == "crash-after-commit" || scenario == "uncertain-delivery" {
			rec.ReconciliationVerified = reconciliationVerified(view)
			if view.EvidenceDir != "" {
				reconPath := filepath.Join(view.EvidenceDir, "reconciliation.json")
				if _, statErr := os.Stat(reconPath); statErr == nil {
					rec.ReconciliationPath = reconPath
				}
			}
		}

		if view.EvidenceDir != "" {
			bundleDst := filepath.Join(exportDir, fmt.Sprintf("%s-%s", scenario, opts.Tenant))
			if exported, expErr := exportSanitizedScenarioBundle(view.EvidenceDir, bundleDst, watched, secrets); expErr == nil {
				rec.SanitizedBundleDir = exported
			} else {
				rec.Error = strings.TrimPrefix(rec.Error+"; export bundle: "+expErr.Error(), "; ")
			}
		}

		if rec.CampaignPassed {
			rec.Status = "passed"
		} else {
			rec.Status = "failed"
		}

		fmt.Fprintf(out, "[%s] status=%s phase=%s verdict=%s outcome=%s oracle_verified=%v expected_behavior_verified=%v\n",
			scenario, rec.Status, rec.Phase, rec.Verdict, rec.Outcome, rec.OracleVerified, rec.ExpectedBehaviorVerified)

		manifest.Scenarios = append(manifest.Scenarios, rec)
		summarizeCampaignManifest(&manifest)
		if err := saveManifest(opts.OutPath, manifest); err != nil {
			return err
		}
	}

	if afterBudget, err := a.CampaignBudget(context.WithoutCancel(ctx)); err == nil {
		manifest.BudgetSettlement = summarizeBudgetSettlement(beforeBudget, afterBudget)
	}
	manifest.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	summarizeCampaignManifest(&manifest)
	if err := saveManifest(opts.OutPath, manifest); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(manifest); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !manifest.AllExpectedBehaviorsVerified {
		return fmt.Errorf("guided campaign finished with passed=%d incomplete=%d failed=%d; see %s",
			manifest.PassedScenarios, manifest.IncompleteScenarios, manifest.FailedScenarios, opts.OutPath)
	}
	return nil
}

func resolvePath(root, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}
