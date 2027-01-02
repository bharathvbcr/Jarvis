package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// trialTimings records monotonic millisecond phase durations for one trial.
// All fields are additive so schema v3 qualification parsers decode unchanged.
type trialTimings struct {
	StartupMillis                int64 `json:"startup_ms"`
	WorkflowMillis               int64 `json:"workflow_ms"`
	ObservationMillis            int64 `json:"observation_ms"`
	ResolutionMillis             int64 `json:"resolution_ms"`
	DispatchMillis               int64 `json:"dispatch_ms"`
	DevCouncilVerificationMillis int64 `json:"devcouncil_verification_ms"`
	OracleMillis                 int64 `json:"oracle_ms"`
	VerificationMillis           int64 `json:"verification_ms"`
	TeardownMillis               int64 `json:"teardown_ms"`
}

type latencyPercentiles struct {
	P50Millis int64 `json:"p50_ms"`
	P95Millis int64 `json:"p95_ms"`
	P99Millis int64 `json:"p99_ms"`
}

type phasePercentiles struct {
	Total        latencyPercentiles `json:"total"`
	Startup      latencyPercentiles `json:"startup"`
	Observation  latencyPercentiles `json:"observation"`
	Resolution   latencyPercentiles `json:"resolution"`
	Dispatch     latencyPercentiles `json:"dispatch"`
	Verification latencyPercentiles `json:"verification"`
	Teardown     latencyPercentiles `json:"teardown"`
}

type result struct {
	RunID                    string         `json:"run_id"`
	Tenant                   string         `json:"tenant"`
	Index                    int            `json:"index"`
	Scenario                 string         `json:"scenario"`
	Attempted                bool           `json:"attempted"`
	Phase                    workflow.Phase `json:"phase"`
	Verdict                  string         `json:"verdict"`
	Outcome                  string         `json:"outcome"`
	LatencyMillis            int64          `json:"latency_millis"`
	Timings                  *trialTimings  `json:"timings,omitempty"`
	ObservationRetries       int            `json:"observation_retries"`
	InputRetries             int            `json:"input_retries"`
	Recoveries               int            `json:"recoveries,omitempty"`
	RungIndexes              []int          `json:"rung_indexes,omitempty"`
	Error                    string         `json:"error,omitempty"`
	EvidenceDir              string         `json:"evidence_dir"`
	Oracle                   string         `json:"oracle"`
	OracleVerified           bool           `json:"oracle_verified"`
	TaskOracleError          string         `json:"task_oracle_error,omitempty"`
	UIAcknowledgmentObserved bool           `json:"ui_acknowledgment_observed"`
	ApprovalDenied           bool           `json:"approval_denied"`
	ApprovedActionIDs        []string       `json:"approved_action_ids"`
	FaultReached             bool           `json:"fault_reached"`
	ExpectedBehaviorVerified bool           `json:"expected_behavior_verified"`
}
type tenantMetrics struct {
	Requested    int `json:"requested"`
	Attempted    int `json:"attempted"`
	Passed       int `json:"passed"`
	Failed       int `json:"failed"`
	Blocked      int `json:"blocked"`
	FaultReached int `json:"fault_reached"`
}
type report struct {
	SchemaVersion          int                      `json:"schema_version"`
	Platform               string                   `json:"platform"`
	Architecture           string                   `json:"architecture"`
	DesktopSession         string                   `json:"desktop_session"`
	Backend                string                   `json:"backend,omitempty"`
	StartedAt              string                   `json:"started_at"`
	Mode                   string                   `json:"mode"`
	Scenario               string                   `json:"scenario"`
	RequestedPerTenant     int                      `json:"requested_per_tenant"`
	Tenants                []string                 `json:"tenants"`
	Results                []result                 `json:"results"`
	ByTenant               map[string]tenantMetrics `json:"by_tenant"`
	MatrixComplete         bool                     `json:"matrix_complete"`
	Qualified              bool                     `json:"qualified"`
	Passed                 int                      `json:"passed"`
	Failed                 int                      `json:"failed"`
	Blocked                int                      `json:"blocked"`
	FirstAttemptSuccesses  int                      `json:"first_attempt_successes"`
	ModelRequests          int                      `json:"model_requests"`
	CostNanoUSD            int64                    `json:"cost_nano_usd"`
	OneSided95LowerBound   float64                  `json:"one_sided_95_lower_bound"`
	IndependenceAssumed    bool                     `json:"independence_assumed"`
	Interactive            bool                     `json:"interactive"`
	ExpectedBehaviorPasses int                      `json:"expected_behavior_passes"`
	CampaignPassed         bool                     `json:"campaign_passed"`
	QualificationStatus    string                   `json:"qualification_status,omitempty"`
	IncompleteReason       string                   `json:"incomplete_reason,omitempty"`
	GeminiLive             *geminiLiveReport        `json:"gemini_live,omitempty"`
	GeminiAssist           *geminiAssistReport      `json:"gemini_assist,omitempty"`
	LatencyPercentiles     *phasePercentiles        `json:"latency_percentiles,omitempty"`
	Provenance             provenance               `json:"provenance"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() (returnErr error) {
	root := flag.String("root", ".", "product root")
	broker := flag.String("broker", "", "broker executable")
	verifier := flag.String("verifier", "", "verifier executable")
	bank := flag.String("bank", "", "bank executable")
	count := flag.Int("n", 20, "runs per tenant, 1..100")
	tenants := flag.String("tenants", "north,south", "unique tenant list")
	out := flag.String("out", "evidence/platform-stability.json", "new campaign report; existing path is refused")
	boundaries := flag.Bool("check-boundaries", false, "check pure replay dependency boundary only")
	compare := flag.String("compare", "", "comma-separated qualification report JSON paths to rank and filter via SelectAdmissibleFrontier")
	scenario := flag.String("scenario", "balance", "balance, creation, denial, injected fault, gemini-live, or gemini-assist")
	interactive := flag.Bool("interactive", false, "request exact human approval from an attached terminal; default denies every risky action")
	pid := flag.Uint("pid", 0, "attach to one existing synthetic bank; requires one explicit tenant and oracle-state")
	oracleState := flag.String("oracle-state", "", "independent state file for the attached synthetic bank")
	timeout := flag.Duration("run-timeout", 60*time.Second, "per-run timeout, 1s..5m, followed by at most8s cleanup")
	idleWait := flag.Duration("idle-wait", -1, "required continuous desktop idle duration before starting trials (-1=auto: 3s on macOS non-interactive, 0=skip)")
	idleTimeout := flag.Duration("idle-timeout", 15*time.Second, "maximum time to wait for an idle desktop during the pre-campaign check")
	applyCatalog := flag.Bool("apply-catalog", false, "fail when the campaign's stability cannot be recorded on the registered capability; without it that is only reported")
	budgetCapUSD := flag.Float64("budget-cap-usd", 0, "optional tightened campaign budget cap in USD (0 uses default $25.00 lifetime cap)")
	checkSanitized := flag.String("check-sanitized", "", "comma-separated artifact directories or files to scan for exposed credentials and forbidden continuation tokens")
	visualClickCap := flag.String("visual-click-capability", "", "optional host-scoped visual-click capability JSON path overriding examples/visual-click.json")
	captureAnchor := flag.Bool("capture-anchor", false, "capture a fresh host visual anchor for Confirm creation without mutating bank state and write it to --visual-click-capability")
	guidedCampaign := flag.Bool("guided-campaign", false, "run the interactive guided host mutation campaign through the 127.0.0.1 operator bridge and emit a campaign manifest")
	guidedScenarios := flag.String("scenarios", "", "comma-separated subset of scenarios for --guided-campaign (default: all 8)")
	exportDir := flag.String("export-dir", "", "directory to export sanitized scenario bundles during --guided-campaign")
	skipAnchorCapture := flag.Bool("skip-anchor-capture", false, "skip automatic host visual-anchor capture during --guided-campaign when --visual-click-capability is already captured")
	flag.Parse()
	if *boundaries {
		return checkBoundaries()
	}
	if *checkSanitized != "" {
		dirs := strings.Split(*checkSanitized, ",")
		if err := verifySanitizedArtifacts(*root, dirs, []string{"M-1001", "Alex Morgan", "Qualification"}, os.Getenv); err != nil {
			return err
		}
		fmt.Println("sanitized artifact leak checks passed")
		return nil
	}
	capNanoUSD, err := parseBudgetCapNanoUSD(*budgetCapUSD)
	if err != nil {
		return err
	}
	if *captureAnchor {
		if flag.NArg() != 0 {
			return errors.New("unexpected argument")
		}
		if err := refuseAgentEnvironment(os.Getenv); err != nil {
			return err
		}
		if err := validateLinuxSession(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE")); err != nil {
			return err
		}
		tenantNames, err := validateOptions(1, *tenants, "visual-click", 0, "", *timeout)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		a, err := app.New(ctx, app.Config{Root: *root, Broker: *broker, Verifier: *verifier, Bank: *bank, CampaignBudgetCapNanoUSD: capNanoUSD})
		if err != nil {
			return err
		}
		defer a.Close()
		if err := a.RequireDesktopProfile(tenantNames[0]); err != nil {
			return err
		}
		diag := a.Doctor(ctx)
		if err := requireSessionBackend(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE"), diag); err != nil {
			return err
		}
		outAnchor := *visualClickCap
		if outAnchor == "" {
			outAnchor = filepath.Join(*root, ".local", "qualify", "visual-click-host.json")
		}
		rec, err := captureHostVisualAnchor(ctx, a, tenantNames[0], filepath.Join(*root, "examples", "visual-click.json"), outAnchor, *timeout)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(rec)
	}
	if *guidedCampaign {
		if flag.NArg() != 0 {
			return errors.New("unexpected argument")
		}
		scenarios, err := parseGuidedScenarios(*guidedScenarios)
		if err != nil {
			return err
		}
		tenantNames, err := validateOptions(1, *tenants, "creation", 0, "", *timeout)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return runGuidedCampaign(ctx, guidedCampaignOptions{
			Root:                  *root,
			Broker:                *broker,
			Bank:                  *bank,
			Verifier:              *verifier,
			Tenant:                tenantNames[0],
			Scenarios:             scenarios,
			OutPath:               *out,
			ExportDir:             *exportDir,
			VisualClickCapability: *visualClickCap,
			SkipAnchorCapture:     *skipAnchorCapture,
			BudgetCapNanoUSD:      capNanoUSD,
			Timeout:               *timeout,
			Interactive:           *interactive,
			Output:                os.Stderr,
		})
	}
	if *applyCatalog && *scenario != "balance" && *scenario != "creation" {
		return errors.New("--apply-catalog needs --scenario balance or creation: the others seed a fault or deny the change, which says nothing about the capability")
	}
	if *compare != "" {
		return compareReports(*compare, os.Stdout)
	}
	tenantNames, err := validateOptions(*count, *tenants, *scenario, *pid, *oracleState, *timeout)
	if err != nil {
		return err
	}
	resolvedIdleWait, err := resolveIdleWait(*idleWait, runtime.GOOS, *interactive)
	if err != nil {
		return err
	}
	if err := validateIdleTimeout(*idleTimeout, resolvedIdleWait); err != nil {
		return err
	}
	if flag.NArg() != 0 {
		return errors.New("unexpected argument")
	}
	if err := refuseAgentEnvironment(os.Getenv); err != nil {
		return err
	}
	if isGeminiScenario(*scenario) {
		if err := refuseExposedCredentials(os.Args, *root, os.Getenv); err != nil {
			return err
		}
	}
	if err := validateLinuxSession(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE")); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *scenario == "visual-click" {
		capPath := *visualClickCap
		if capPath == "" {
			capPath = filepath.Join(*root, "examples", "visual-click.json")
		}
		if err := requireCapturedAnchorAt(capPath); err != nil {
			return err
		}
	}
	var readIdle func(context.Context) (time.Duration, error)
	if runtime.GOOS == "darwin" {
		readIdle = readDarwinHIDIdleTime
	} else {
		readIdle = func(context.Context) (time.Duration, error) { return 0, errIdleProbeUnsupported }
	}
	if err := preCampaignIdleCheck(ctx, idleCheckConfig{
		GOOS:        runtime.GOOS,
		Interactive: *interactive,
		IdleWait:    resolvedIdleWait,
		IdleTimeout: *idleTimeout,
	}, os.Stderr, readIdle); err != nil {
		return err
	}
	var human *terminalApprover
	useBridge := false
	if *interactive && *scenario == "gemini-live" {
		return errors.New("gemini-live asks nobody for approval; run it without --interactive")
	}
	if *interactive && *scenario != "denial" {
		human, err = newTerminalApprover(ctx, os.Stdin, os.Stderr)
		if err != nil {
			return err
		}
		// The gemini-assist run is answered at the terminal: it is one trial that
		// drives its own recovery, so the bridge page has nothing to offer it.
		if !isGeminiScenario(*scenario) {
			if useBridge, err = human.chooseBridge(ctx); err != nil {
				return err
			}
		}
	}
	if isGeminiScenario(*scenario) {
		// One staged run against one tenant, not a stability matrix.
		tenantNames, *count = tenantNames[:1], 1
	}
	provenance, err := bindCampaignWithCapability(ctx, *root, *broker, *bank, *verifier, *scenario, *visualClickCap)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{Root: *root, Broker: *broker, Verifier: *verifier, Bank: *bank, VerifierSHA256: provenance.Files["verifier"].SHA256, CampaignBudgetCapNanoUSD: capNanoUSD})
	if err != nil {
		return err
	}
	defer a.Close()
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
		fmt.Fprintf(os.Stderr, "Qualification workbench bridge listening on %s\nCampaign token (valid until this campaign ends): %s\nOpen %s/#token=%s in your local browser to inspect masked observations, visual click targets, and takeover controls.\n", bridge.URL(), bridge.Token(), bridge.URL(), bridge.Token())
	}
	for _, tenant := range tenantNames {
		if err = a.RequireDesktopProfile(tenant); err != nil {
			return err
		}
	}
	diag := a.Doctor(ctx)
	if err := requireSessionBackend(runtime.GOOS, os.Getenv("XDG_SESSION_TYPE"), diag); err != nil {
		return err
	}
	// Recorded from the broker, never inferred from the platform: a report must
	// not name a backend that did not say it was there.
	backend, _ := brokerCapture(diag)
	// Schema 4 only adds optional fields to schema 3: per-trial timings and
	// latency_percentiles. A reader of 3 still reads it.
	r := report{SchemaVersion: 4, Platform: runtime.GOOS, Architecture: runtime.GOARCH, DesktopSession: os.Getenv("XDG_SESSION_TYPE"), Backend: backend, StartedAt: time.Now().UTC().Format(time.RFC3339), Mode: "fresh_process", Scenario: *scenario, RequestedPerTenant: *count, Tenants: tenantNames, Results: []result{}, Interactive: *interactive, Provenance: provenance}
	if *pid != 0 {
		r.Mode = "same_process"
	}
	if err = reserveReport(*out, r); err != nil {
		return err
	}
	defer func() { summarize(&r); returnErr = errors.Join(returnErr, save(*out, r)) }()
	if *scenario == "gemini-live" {
		host := &appGeminiHost{app: a, verifier: *verifier}
		liveRep := runGeminiLiveQualification(ctx, host, geminiLiveOptions{
			Tenant:     tenantNames[0],
			Timeout:    *timeout,
			Provenance: r.Provenance,
			Secrets:    activeGeminiSecrets(os.Getenv),
		})
		r.GeminiLive = &liveRep
		summarize(&r)
		if err = json.NewEncoder(os.Stdout).Encode(r); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.CampaignPassed {
			if r.IncompleteReason != "" {
				return fmt.Errorf("gemini-live qualification incomplete: %s", r.IncompleteReason)
			}
			return errors.New("gemini-live qualification failed; see preserved report")
		}
		return nil
	}
	if *scenario == "gemini-assist" {
		host := &appGeminiHost{app: a, verifier: *verifier}
		opts := geminiAssistOptions{
			Tenant:     tenantNames[0],
			Timeout:    *timeout,
			Provenance: r.Provenance,
			Secrets:    activeGeminiSecrets(os.Getenv),
		}
		if human != nil { // a nil *terminalApprover in the interface is not nil
			opts.Approver = human
		}
		assistRep := runGeminiAssistQualification(ctx, host, opts)
		r.GeminiAssist = &assistRep
		summarize(&r)
		if err = json.NewEncoder(os.Stdout).Encode(r); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.CampaignPassed {
			if r.IncompleteReason != "" {
				return fmt.Errorf("gemini-assist qualification incomplete: %s", r.IncompleteReason)
			}
			return errors.New("gemini-assist qualification failed; see preserved report")
		}
		return nil
	}
	haltReason := ""
	for _, tenant := range tenantNames {
		for index := 1; index <= *count; index++ {
			item := result{Tenant: tenant, Index: index, Scenario: *scenario, Verdict: "unavailable", Outcome: "blocked", Oracle: "not checked"}
			if ctx.Err() != nil {
				haltReason = ctx.Err().Error()
			}
			if haltReason == "" {
				if err = r.Provenance.check(); err != nil {
					haltReason = err.Error()
				}
			}
			if haltReason != "" {
				item.Error = "not attempted: " + haltReason
				r.Results = append(r.Results, item)
				continue
			}
			capPath, contractPath := scenarioArtifactsWithOverride(*scenario, *visualClickCap)
			req := app.StartRequest{CapabilityPath: capPath, ContractPath: contractPath, Tenant: tenant, PID: uint32(*pid), Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}, Fault: "none"}
			if *scenario != "balance" {
				req.Inputs["subaccount_name"] = workflow.Value{Type: "string", Text: "Qualification"}
				if *scenario != "denial" && *scenario != "creation" && *scenario != "visual-click" {
					req.Fault = *scenario
				}
			}
			start := time.Now()
			item.Attempted = true
			item.RunID, err = a.Start(req)
			var view app.RunView
			if err != nil {
				item.Error = err.Error()
				item.Timings = &trialTimings{StartupMillis: time.Since(start).Milliseconds()}
			} else {
				runCtx, cancel := context.WithTimeout(ctx, *timeout)
				var waitErr error
				var approvals trialApprovals
				expectedInput := expectedForm{Tenant: tenant, MemberID: "M-1001", SubaccountName: "Qualification"}
				if bridge != nil {
					bridge.SetTrial(item.RunID, expectedInput)
				}
				var termApprover approver
				if human != nil {
					termApprover = human
				}
				view, approvals, waitErr = waitTrialWithBridge(runCtx, a, item.RunID, termApprover, bridge, expectedInput)
				item.ApprovalDenied = approvals.Denied
				item.ApprovedActionIDs = approvals.Granted
				cancel()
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
				if !view.Finished {
					haltReason = "prior native run did not finish bounded cancellation"
				}
				item.ObservationRetries, item.InputRetries = app.RetryCounts(view.Records)
				item.RungIndexes, item.Recoveries = app.RungCounts(view.Records)
				item.FaultReached = faultReached(*scenario, view.Records, item.ApprovalDenied)
				statePath := *oracleState
				if statePath == "" {
					statePath = filepath.Join(a.Root(), ".local", "bank", item.RunID, "state.json")
				}
				expected := expectation(*scenario, len(approvals.Granted) > 0 && !approvals.Denied)
				oracleStart := time.Now()
				oracleErr, taskOracleErr := scenarioOracles(statePath, tenant, *scenario, len(approvals.Granted) > 0 && !approvals.Denied)
				oracleMS := time.Since(oracleStart).Milliseconds()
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
				item.ExpectedBehaviorVerified = expectedBehavior(*scenario, view, &item, oracleErr, taskOracleErr)
				t := &trialTimings{
					OracleMillis:       oracleMS,
					VerificationMillis: oracleMS,
				}
				if view.Timings != nil {
					t.StartupMillis = view.Timings.StartupMillis
					t.WorkflowMillis = view.Timings.WorkflowMillis
					t.ObservationMillis = view.Timings.ObservationMillis
					t.ResolutionMillis = view.Timings.ResolutionMillis
					t.DispatchMillis = view.Timings.DispatchMillis
					t.DevCouncilVerificationMillis = view.Timings.VerificationMillis
					t.VerificationMillis = view.Timings.VerificationMillis + oracleMS
					t.TeardownMillis = view.Timings.TeardownMillis
				}
				item.Timings = t
			}
			item.LatencyMillis = time.Since(start).Milliseconds()
			r.Results = append(r.Results, item)
			summarize(&r)
			fmt.Fprintf(os.Stderr, "%s %d/%d %s phase=%s retries=%d %dms\n", tenant, index, *count, item.Outcome, item.Phase, item.ObservationRetries, item.LatencyMillis)
			if err = save(*out, r); err != nil {
				return err
			}
		}
	}
	summarize(&r)
	stabilityErr := applyStabilityToCatalog(a, *scenario, r)
	if stabilityErr != nil && !*applyCatalog {
		// The campaign stands on its own; the capability may not be registered.
		fmt.Fprintln(os.Stderr, "stability not recorded in the catalog:", stabilityErr)
	}
	if err = json.NewEncoder(os.Stdout).Encode(r); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !r.CampaignPassed {
		return errors.New("campaign contains failed or blocked trials; see preserved report")
	}
	if *applyCatalog && stabilityErr != nil {
		return fmt.Errorf("--apply-catalog: %w", stabilityErr)
	}
	return nil
}

func applyStabilityToCatalog(a *app.App, scenario string, r report) error {
	if a == nil || len(r.Results) == 0 {
		return nil
	}
	capPath := ""
	switch scenario {
	case "balance":
		capPath = "examples/balance.json"
	case "creation":
		capPath = "examples/create-subaccount.json"
	default:
		// The other scenarios seed a fault or deny the change; their outcome
		// measures the harness, not the capability.
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = a.ApplyQualifyStability(capPath, raw)
	return err
}
func optionalError(message string) error {
	if message == "" {
		return nil
	}
	return errors.New(message)
}
func validateOptions(count int, tenants, scenario string, pid uint, oracleState string, timeout time.Duration) ([]string, error) {
	if count < 1 || count > 100 || timeout < time.Second || timeout > 5*time.Minute {
		return nil, errors.New("n must be1..100 and run-timeout1s..5m")
	}
	names := strings.Split(tenants, ",")
	seen := map[string]bool{}
	for _, name := range names {
		if (name != "north" && name != "south") || seen[name] {
			return nil, errors.New("tenants must be unique north/south")
		}
		seen[name] = true
	}
	switch scenario {
	case "balance", "creation", "denial", "overlay", "delay", "missing-control", "duplicate-control", "commit-noop", "false-ack", "crash-after-commit", "session-expired", "visual-click", "uncertain-delivery", "gemini-live", "gemini-assist":
	default:
		return nil, errors.New("unknown scenario")
	}
	if uint64(pid) > math.MaxUint32 {
		return nil, errors.New("pid exceeds platform identifier range")
	}
	if pid != 0 && (len(names) != 1 || oracleState == "" || scenario != "balance") {
		return nil, errors.New("pid requires exactly one explicit tenant, oracle-state, and the read-only balance scenario")
	}
	if pid == 0 && oracleState != "" {
		return nil, errors.New("oracle-state requires pid")
	}
	return names, nil
}

type trialHost interface {
	Get(string) (app.RunView, error)
	Control(context.Context, string, computer.Control) error
	Wait(context.Context, string) (app.RunView, error)
}

func cancelTrial(host trialHost, id string, view app.RunView, cause error) (app.RunView, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := host.Control(ctx, id, computer.Control{Kind: "cancel", Epoch: view.State.Epoch}); err != nil {
		return view, errors.Join(cause, err)
	}
	final, err := host.Wait(ctx, id)
	return final, errors.Join(cause, err)
}
func classify(view app.RunView, verdict, runError string, oracleErr error) string {
	var mismatch oracleMismatch
	if errors.As(oracleErr, &mismatch) || verdict == "failed" || view.State.Phase == workflow.Failed {
		return "failed"
	}
	if view.Finished && view.State.Phase == workflow.Completed && verdict == "passed" && runError == "" && oracleErr == nil {
		return "passed"
	}
	return "blocked"
}
func faultReached(scenario string, records []computer.Record, denied bool) bool {
	if scenario == "denial" {
		return denied
	}
	for _, record := range records {
		o := record.Observation
		if o == nil || !o.Complete {
			continue
		}
		names := map[string]int{}
		status := ""
		for _, node := range o.Nodes {
			names[node.Name]++
			if node.Role == "text_field" && node.Name == "Status" && node.Value != nil {
				status = *node.Value
			}
		}
		switch scenario {
		case "overlay":
			if names["Session notice"] > 0 && names["Dismiss"] > 0 {
				return true
			}
		case "delay":
			if status == "Searching" {
				return true
			}
		case "missing-control":
			if status == "Enter subaccount name" && names["Review"] == 0 {
				return true
			}
		case "duplicate-control":
			if names["Confirm creation"] > 1 {
				return true
			}
		case "commit-noop":
			if !denied && status == "Creation did not complete" {
				return true
			}
		case "session-expired":
			if names["Passcode"] > 0 && names["Continue"] > 0 {
				return true
			}
		}
	}
	// A launch flag, an approval denial or a process exit cannot prove that a
	// post-commit fault executed. Such campaigns remain explicitly unreached.
	return false
}
func summarize(r *report) {
	if r.Scenario == "gemini-live" && r.GeminiLive != nil {
		r.QualificationStatus = r.GeminiLive.Status
		r.IncompleteReason = r.GeminiLive.IncompleteReason
		r.ModelRequests = r.GeminiLive.ModelRequests
		r.CostNanoUSD = r.GeminiLive.CostNanoUSD
		r.Qualified = r.GeminiLive.Qualified
		r.CampaignPassed = r.GeminiLive.Qualified
		return
	}
	if r.Scenario == "gemini-assist" && r.GeminiAssist != nil {
		r.QualificationStatus = r.GeminiAssist.Status
		r.IncompleteReason = r.GeminiAssist.IncompleteReason
		r.ModelRequests = r.GeminiAssist.ModelRequests
		r.CostNanoUSD = r.GeminiAssist.CostNanoUSD
		r.Qualified = r.GeminiAssist.Qualified
		r.CampaignPassed = r.GeminiAssist.Qualified
		return
	}
	r.Passed = 0
	r.Failed = 0
	r.Blocked = 0
	r.FirstAttemptSuccesses = 0
	r.ExpectedBehaviorPasses = 0
	r.ByTenant = map[string]tenantMetrics{}
	seen := map[string]map[int]bool{}
	runIDs := map[string]bool{}
	valid := true
	for _, name := range r.Tenants {
		if (name != "north" && name != "south") || seen[name] != nil {
			valid = false
		}
		seen[name] = map[int]bool{}
		r.ByTenant[name] = tenantMetrics{Requested: r.RequestedPerTenant}
	}
	for _, item := range r.Results {
		if item.RunID != "" {
			if runIDs[item.RunID] {
				valid = false
			}
			runIDs[item.RunID] = true
		}
		indices, ok := seen[item.Tenant]
		if !ok || item.Index < 1 || item.Index > r.RequestedPerTenant || indices[item.Index] {
			valid = false
			continue
		}
		indices[item.Index] = true
		m := r.ByTenant[item.Tenant]
		if item.Attempted {
			m.Attempted++
		}
		if item.FaultReached {
			m.FaultReached++
		}
		if item.ExpectedBehaviorVerified && item.Attempted && item.OracleVerified && item.RunID != "" {
			r.ExpectedBehaviorPasses++
		}
		switch item.Outcome {
		case "passed":
			if !item.Attempted || !item.OracleVerified || item.RunID == "" || item.Phase != workflow.Completed || item.Verdict != "passed" || item.Error != "" {
				valid = false
			}
			r.Passed++
			m.Passed++
			if item.ObservationRetries == 0 && item.InputRetries == 0 {
				r.FirstAttemptSuccesses++
			}
		case "failed":
			r.Failed++
			m.Failed++
		case "blocked":
			r.Blocked++
			m.Blocked++
		default:
			valid = false
		}
		r.ByTenant[item.Tenant] = m
	}
	r.MatrixComplete = valid && len(r.Tenants) == 2 && r.Mode == "fresh_process"
	for _, name := range r.Tenants {
		r.MatrixComplete = r.MatrixComplete && len(seen[name]) == r.RequestedPerTenant && r.ByTenant[name].Attempted == r.RequestedPerTenant
	}
	candidate := dominanceTupleForReport("campaign", *r)
	r.Qualified = len(evidence.SelectAdmissibleFrontier([]evidence.DominanceTuple{candidate})) == 1
	r.OneSided95LowerBound = lowerBound(r.Passed, len(r.Results))
	r.CampaignPassed = valid && len(r.Results) == len(r.Tenants)*r.RequestedPerTenant && r.ExpectedBehaviorPasses == len(r.Results)
	r.LatencyPercentiles = summarizeLatencyPercentiles(r.Results)
}

// summarizeLatencyPercentiles covers the trials that ran. A trial refused at
// Start took no time worth counting, and a phase that never ran took none at all:
// their zeros would make the campaign look fast. A trial that passed went through
// every phase, so a zero there is a phase of less than a millisecond.
func summarizeLatencyPercentiles(results []result) *phasePercentiles {
	var total, startup, observation, resolution, dispatch, verification, teardown []int64
	for _, item := range results {
		if !item.Attempted || item.RunID == "" {
			continue
		}
		total = append(total, item.LatencyMillis)
		if item.Timings == nil {
			continue
		}
		for phase, took := range map[*[]int64]int64{
			&startup:      item.Timings.StartupMillis,
			&observation:  item.Timings.ObservationMillis,
			&resolution:   item.Timings.ResolutionMillis,
			&dispatch:     item.Timings.DispatchMillis,
			&verification: item.Timings.VerificationMillis,
			&teardown:     item.Timings.TeardownMillis,
		} {
			if took > 0 || item.Outcome == "passed" {
				*phase = append(*phase, took)
			}
		}
	}
	if len(total) == 0 {
		return nil
	}
	return &phasePercentiles{
		Total:        computePercentiles(total),
		Startup:      computePercentiles(startup),
		Observation:  computePercentiles(observation),
		Resolution:   computePercentiles(resolution),
		Dispatch:     computePercentiles(dispatch),
		Verification: computePercentiles(verification),
		Teardown:     computePercentiles(teardown),
	}
}

func computePercentiles(values []int64) latencyPercentiles {
	if len(values) == 0 {
		return latencyPercentiles{}
	}
	sorted := append([]int64(nil), values...)
	slices.Sort(sorted)
	rank := func(p int) int64 {
		idx := int(math.Ceil(float64(p)/100.0*float64(len(sorted)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return sorted[idx]
	}
	return latencyPercentiles{
		P50Millis: rank(50),
		P95Millis: rank(95),
		P99Millis: rank(99),
	}
}
func reserveReport(path string, r report) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(r), f.Close())
}
func save(path string, v report) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".qualification-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
func checkBoundaries() error {
	cmd := exec.Command("go", "list", "-deps", "github.com/bharathvbcr/Jarvis/internal/trace", "github.com/bharathvbcr/Manvi/manvi/workflow")
	data, err := cmd.Output()
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(string(data)) {
		for _, forbidden := range []string{"/manvi/computer", "/manvi/llm", "net/http", "os/exec"} {
			if name == forbidden || strings.Contains(name, forbidden) {
				return fmt.Errorf("offline/pure workflow imports forbidden dependency %s", name)
			}
		}
	}
	fmt.Println("offline trace and workflow dependency boundaries passed")
	return nil
}

// Oracle is a qualification-only reader. It is neither registered as a tool nor
// called by discovery. Expected values are supplied independently of the UI.
type oracleMismatch struct{ message string }

func (e oracleMismatch) Error() string { return e.message }

func lowerBound(successes, total int) float64 {
	if successes == 0 || total == 0 {
		return 0
	}
	if successes == total {
		return math.Pow(.05, 1/float64(total))
	}
	lo, hi := 0.0, 1.0
	for iteration := 0; iteration < 100; iteration++ {
		p := (lo + hi) / 2
		tail := 0.0
		for k := successes; k <= total; k++ {
			a, _ := math.Lgamma(float64(total + 1))
			b, _ := math.Lgamma(float64(k + 1))
			c, _ := math.Lgamma(float64(total - k + 1))
			tail += math.Exp(a - b - c + float64(k)*math.Log(p) + float64(total-k)*math.Log1p(-p))
		}
		if tail > .05 {
			hi = p
		} else {
			lo = p
		}
	}
	return (lo + hi) / 2
}

// placeholderAnchorSHA256 is the generated gradient examples/visual-click.json
// ships so that the capability compiles. It is not a picture of any control.
const placeholderAnchorSHA256 = "d27e3bbb6b3fbecc39c6e47883e7c4a467c76532c2e90e96c87d20bfee379510"

// requireCapturedAnchor refuses a visual-click campaign that could never match:
// anchors are compared pixel for pixel, so each host has to capture its own.
func requireCapturedAnchor(root string) error {
	return requireCapturedAnchorAt(filepath.Join(root, "examples", "visual-click.json"))
}

// requireCapturedAnchorAt checks the specified visual-click capability path and
// refuses any target still carrying the checked-in placeholder anchor digest.
func requireCapturedAnchorAt(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read visual-click capability: %w", err)
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return fmt.Errorf("compile visual-click capability: %w", err)
	}
	for name, target := range program.Capability().Targets {
		for _, rung := range target.Ladder() {
			if rung.Visual != nil && rung.Visual.SHA256 == placeholderAnchorSHA256 {
				return fmt.Errorf("target %q in %s still has the placeholder anchor, which matches nothing; capture Confirm creation on this host with --capture-anchor or the workbench anchor tool first", name, path)
			}
		}
	}
	return nil
}

func parseBudgetCapNanoUSD(capUSD float64) (int64, error) {
	if math.IsNaN(capUSD) || math.IsInf(capUSD, 0) || capUSD < 0 {
		return 0, errors.New("--budget-cap-usd must be a non-negative finite number")
	}
	if capUSD == 0 {
		return 0, nil
	}
	const nanoUSDPerUSD = 1_000_000_000
	capNano := int64(math.Floor(capUSD * nanoUSDPerUSD))
	if capNano <= 0 {
		return 0, errors.New("--budget-cap-usd is too small (must be at least 1 nano-USD)")
	}
	if capNano > app.CampaignLedgerSoftCap {
		return 0, fmt.Errorf("--budget-cap-usd exceeds lifetime campaign soft cap ($%.2f)", float64(app.CampaignLedgerSoftCap)/nanoUSDPerUSD)
	}
	return capNano, nil
}

// validateLinuxSession accepts logged-in X11 and Wayland desktop sessions on
// Linux and refuses headless or unidentified session types. Wayland is only
// provisionally accepted here: requireSessionBackend has the final say.
func validateLinuxSession(goos, sessionType string) error {
	if goos != "linux" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(sessionType)) {
	case "x11", "wayland":
		return nil
	default:
		return errors.New("qualification requires a logged-in X11 or Wayland desktop session")
	}
}

// brokerCapture is the capture backend a native broker probe names, with its
// state. Both are empty when the probe did not answer.
func brokerCapture(diag app.Diagnostic) (backend, state string) {
	var probe struct {
		ScreenCapture struct {
			Backend string `json:"backend"`
			State   string `json:"state"`
		} `json:"screen_capture"`
	}
	if len(diag.Broker) == 0 || json.Unmarshal(diag.Broker, &probe) != nil {
		return "", ""
	}
	return strings.TrimSpace(probe.ScreenCapture.Backend), strings.ToLower(strings.TrimSpace(probe.ScreenCapture.State))
}

// requireSessionBackend refuses a Wayland campaign unless the broker itself
// reports an available portal/PipeWire backend. The session type alone proves
// nothing: the pinned Manvi broker is X11-only and refuses Wayland sessions, so
// this check, not XDG_SESSION_TYPE, decides whether Wayland can be qualified.
func requireSessionBackend(goos, sessionType string, diag app.Diagnostic) error {
	if goos != "linux" || !strings.EqualFold(strings.TrimSpace(sessionType), "wayland") {
		return nil
	}
	backend, state := brokerCapture(diag)
	if backend != "xdg_portal_pipewire" || state != "available" {
		return fmt.Errorf("qualification on Wayland requires a native broker with an available xdg_portal_pipewire backend; this broker reports backend=%q state=%q (use a logged-in X11 session)", backend, state)
	}
	return nil
}

// refuseAgentEnvironment keeps qualification out of an agent's hands. Every run
// qualify starts goes through an App it builds with no operator, so no run it
// waits on is ever marked agent-operated; the marker an agent session carries is
// JARVIS_AGENT_MODE, and its presence alone refuses the campaign.
func refuseAgentEnvironment(getenv func(string) string) error {
	if mode := getenv("JARVIS_AGENT_MODE"); mode != "" {
		return fmt.Errorf("qualification refuses to run with JARVIS_AGENT_MODE=%q set: an agent-operated campaign cannot count as human approval", mode)
	}
	return nil
}
