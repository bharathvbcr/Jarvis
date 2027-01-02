package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/codegen"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/mcpserver"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func main() {
	if err := run(); err != nil {
		code := exitFailed
		var exit *exitError
		if errors.As(err, &exit) {
			code = exit.code
		}
		if msg := err.Error(); msg != "" {
			fmt.Fprintln(os.Stderr, "jarvis:", msg)
		}
		os.Exit(code)
	}
}
func output(v any) error { return writeJSON(os.Stdout, v) }
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// isTerminal reports whether f is a character device, as a person's
// terminal is and a pipe or file is not.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func run() error {
	return runArgs(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

func resolveRoot(root string) (string, func(string) string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(absRoot, path)
	}
	return absRoot, resolve, nil
}

// appConfig builds an app.Config with the trust boundary between trusted user
// configuration (--config or DefaultUserConfigDir) and the default working
// directory (--root .). Explicit --root invocations without --config remain
// trusted for backward compatibility.
func (r rootFlags) appConfig(absRoot string, stderr io.Writer) app.Config {
	configDir := strings.TrimSpace(r.configPath)
	explicitConfig := configDir != ""
	if !explicitConfig {
		configDir = app.DefaultUserConfigDir()
	} else if absCfg, err := filepath.Abs(configDir); err == nil {
		configDir = absCfg
	}
	untrusted := false
	if explicitConfig {
		untrusted = !app.IsTrustedConfigRoot(absRoot, configDir)
	} else if !r.rootSet {
		untrusted = !app.IsTrustedConfigRoot(absRoot, configDir)
	}
	return app.Config{
		Root:          absRoot,
		ConfigDir:     configDir,
		UntrustedRoot: untrusted,
		WarnWriter:    stderr,
	}
}

func readWorkflowInputs(path string) (map[string]workflow.Value, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var values map[string]workflow.Value
	err = workflow.DecodeStrict(raw, &values)
	return values, err
}

func runGussetCheck(ctx context.Context, _ any, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	return gussetCheck(ctx, stdout)
}

func runBudget(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*budgetFlags)
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	// Budget inspection reads the campaign ledger without starting the product host, broker, or bank.
	report, err := app.InspectCampaignBudget(ctx, absRoot)
	if err != nil {
		return err
	}
	return writeJSON(stdout, report)
}

func runTraceReplay(_ context.Context, rawOpts any, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*traceReplayFlags)
	_, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	tracePath := resolve(opts.trace)
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		return err
	}
	var capBytes []byte
	if opts.capability != "" {
		capBytes, err = os.ReadFile(resolve(opts.capability))
		if err != nil {
			return err
		}
	}
	var inputs map[string]workflow.Value
	if opts.inputs != "" {
		inputs, err = readWorkflowInputs(resolve(opts.inputs))
		if err != nil {
			return err
		}
	}
	if strings.HasSuffix(tracePath, ".jsonl") {
		if opts.table {
			// The clocks need no program, and a discovery journal has many.
			capBytes = nil
		}
		res, err := offline.ReplayEventsJSONL(capBytes, raw, inputs)
		if err != nil {
			return err
		}
		if opts.table {
			return writeTimingTable(stdout, res)
		}
		return writeJSON(stdout, res)
	}
	res, err := offline.ReplaySteps(capBytes, raw, inputs)
	if err != nil {
		return err
	}
	if opts.table {
		return writeTimingTable(stdout, res)
	}
	return writeJSON(stdout, res.State)
}

func writeTimingTable(stdout io.Writer, res offline.ReplayResult) error {
	if res.TimingTable == "" {
		return errors.New("this trace carries no action timings")
	}
	_, err := io.WriteString(stdout, res.TimingTable)
	return err
}

func runVerify(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*verifyFlags)
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	binary := opts.verifier
	if binary == "" {
		binary = filepath.Join(absRoot, "build", "dcverify")
	} else {
		binary = resolve(binary)
	}
	resolvedBundle := resolve(opts.bundle)
	artRoot := filepath.Dir(resolvedBundle)
	if opts.artifactsRoot != "" {
		artRoot = resolve(opts.artifactsRoot)
	}
	req := evidence.Request{
		Binary:           binary,
		ContractPath:     resolve(opts.contract),
		BundlePath:       resolvedBundle,
		ArtifactsRoot:    artRoot,
		ContractSHA256:   opts.contractSHA,
		CapabilitySHA256: opts.capabilitySHA,
		RunID:            opts.runID,
		SessionID:        opts.sessionID,
		Epoch:            opts.epoch,
	}
	var report evidence.Report
	switch {
	case opts.verifierSHA != "" || opts.policySHA != "":
		report, err = evidence.VerifyAgainstHeldOutLock(ctx, req, evidence.HeldOutLock{
			VerifierSHA256:   opts.verifierSHA,
			ContractSHA256:   opts.contractSHA,
			CapabilitySHA256: opts.capabilitySHA,
			PolicySHA256:     opts.policySHA,
		})
	case opts.allowUnlocked:
		report, err = evidence.Verify(ctx, req)
	default:
		return errors.New("held-out lock verification requires --verifier-sha256 (pass --allow-unlocked to allow unlocked verification)")
	}
	if err != nil {
		return err
	}
	if err = writeJSON(stdout, report); err != nil {
		return err
	}
	if report.Verdict != "passed" {
		return fmt.Errorf("evidence verdict: %s", report.Verdict)
	}
	return nil
}

const defaultServeIdleExit = 5 * time.Minute

// serveGateway puts the MCP gateway in front of a in this process.
func serveGateway(ctx context.Context, a *app.App, mode app.AgentMode, opts *serveFlags, stderr io.Writer) (stop func() error, err error) {
	caller, err := mcpserver.NewAppCaller(ctx, a, mode)
	if err != nil {
		return nil, err
	}
	server, err := mcpserver.NewServer(mcpserver.ServerConfig{App: a, Caller: caller, Mode: mode, Version: buildVersion()})
	if err != nil {
		return nil, errors.Join(err, caller.Close())
	}
	gateway, err := mcpserver.Start(mcpserver.Config{ListenAddr: opts.mcpListen, TokenFile: opts.mcpTokenFile, Server: server, Log: stderr})
	if err != nil {
		return nil, errors.Join(err, caller.Close())
	}
	return func() error { return errors.Join(closeGateway(gateway), caller.Close()) }, nil
}

func runServe(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*serveFlags)
	if opts.idleExitSet && opts.listen == "" {
		return usageErrorf("--idle-exit applies to --listen: a stdio server ends when its host closes stdin")
	}
	if opts.listen != "" {
		if opts.qualifyBridge {
			return usageErrorf("--qualify-bridge applies to a stdio host: a qualification run is a person's, and --listen serves agents")
		}
		if !validSocketFlag(opts.listen) {
			return usageErrorf("--listen needs an absolute socket path")
		}
		if err := checkIdleExit(opts.idleExit); err != nil {
			return err
		}
	}
	if err := checkGateway("--mcp-listen", opts.mcpListen, "--mcp-token-file", opts.mcpTokenFile); err != nil {
		return err
	}
	// The mode agent transports are gated under. The stdio plane is a person's
	// and has no mode.
	mode := app.AgentModeDefault
	if opts.listen != "" || opts.mcpListen != "" {
		var err error
		if mode, err = resolveAgentMode(false); err != nil {
			return &exitError{code: exitUsage, err: err}
		}
	}
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	ctx, stop := untilTerminated(ctx)
	defer stop()
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank = opts.broker, opts.verifier, opts.bank
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	var stopGateway func() error
	var closeOnce sync.Once
	closeApp := func() (err error) {
		closeOnce.Do(func() {
			if stopGateway != nil {
				err = stopGateway()
			}
			err = errors.Join(err, a.Close())
		})
		return err
	}
	defer func() { _ = closeApp() }()
	if opts.qualifyBridge {
		// The bridge prints its bearer token. A pipe or a file on stderr is
		// somebody's log, so the token goes to a terminal or nowhere.
		if f, ok := stderr.(*os.File); !ok || !isTerminal(f) {
			return errors.New("--qualify-bridge prints its bearer token to stderr and requires stderr to be a terminal")
		}
		_, stopBridge, err := startQualifyBridge(a, stderr, qualifybridge.Options{})
		if err != nil {
			return err
		}
		defer func() { _ = stopBridge() }()
	}

	activity := a.ActiveCount
	if opts.mcpListen != "" {
		if stopGateway, err = serveGateway(ctx, a, mode, opts, stderr); err != nil {
			return err
		}
		// Someone asked for this gateway, and its clients never touch the
		// socket: it keeps the host up until the host is stopped.
		activity = func() int { return a.ActiveCount() + 1 }
	}
	if opts.listen != "" {
		defer ignoreDetachedSignals()()
		server, listenErr := serve.ListenSocket(ctx, serve.SocketConfig{
			Path:               filepath.Clean(opts.listen),
			Options:            serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(mode)}},
			BackgroundActivity: activity,
			OnShutdown:         closeApp,
			IdleExit:           opts.idleExit,
			Log:                stderr,
		})
		if listenErr != nil {
			return listenErr
		}
		_, _ = fmt.Fprintf(stderr, "jarvis serve: listening on %s (owner %s, pid %d, agent mode %s); idle exit %s\n", server.Path(), server.OwnerID(), os.Getpid(), mode, opts.idleExit)
		err = server.Serve(ctx)
	} else {
		stopAgents := hostAgentSocket(ctx, a, absRoot, stderr)
		err = serve.New(stdout, serve.Options{HardRules: true, Modules: []serve.Module{a}}).Serve(ctx, stdin)
		stopAgents()
	}
	err = errors.Join(err, closeApp())
	// The policy plane's engine handle, when this build links one. Bounded,
	// so a stuck engine is reported rather than hanging exit.
	err = errors.Join(err, shutdownGusset(2*time.Second))
	// Worker respawns and caught panics, which the bounded ring would
	// otherwise evict unseen. Write to os.Stderr so startServeLog's mirror
	// captures it alongside the real stderr.
	_, _ = drainGussetLogs(os.Stderr)
	return err
}

func runDoctor(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*doctorFlags)
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank = opts.broker, opts.verifier, opts.bank
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	provider, model, err := llmrouter.ParseProvider(opts.provider)
	if err != nil || model != "" || llmrouter.IsFixture(provider) {
		return &exitError{code: exitUsage, err: errors.New("--provider takes one live provider name: " + strings.Join(llmrouter.Providers(), ", "))}
	}
	diag := a.Doctor(ctx)
	credentialReady := diag.ProfileCredentialsReady
	if provider != "" {
		credentialReady = llmrouter.IsLocal(provider) || slices.Contains(diag.ProvidersConfigured, provider)
	}
	if err := writeJSON(stdout, doctorReport{Diagnostic: diag, Log: currentLogStatus()}); err != nil {
		return err
	}
	if !diag.Ready || (opts.requireGemini && !diag.GeminiConfigured) || (opts.requireProvider && !credentialReady) {
		return &exitError{code: exitFailed}
	}
	return nil
}

func runCompile(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*compileFlags)
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	p, err := a.Compile(opts.capability)
	if err != nil {
		return err
	}
	if opts.register {
		e, err := a.Catalog().Put(p)
		if err != nil {
			return err
		}
		return writeJSON(stdout, e)
	}
	return writeJSON(stdout, struct {
		SHA256     string              `json:"sha256"`
		Capability workflow.Capability `json:"capability"`
	}{p.Digest(), p.Capability()})
}

func runBrowserCheck(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*browserCheckFlags)
	if opts.application == "" || opts.url == "" {
		return &exitError{code: exitUsage, err: errors.New("--application and --url are required")}
	}
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	report, err := a.BrowserCheck(ctx, opts.application, opts.url, opts.chrome)
	if err != nil {
		return err
	}
	if err = writeJSON(stdout, report); err != nil {
		return err
	}
	if !report.OK {
		return errors.New("a reviewed selector did not resolve to exactly one element")
	}
	return nil
}

func runDrift(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*driftFlags)
	if err := validatePID(opts.pid); err != nil {
		return err
	}
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank = opts.broker, opts.verifier, opts.bank
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	report, err := a.Drift(ctx, opts.capability, opts.tenant, uint32(opts.pid))
	if err != nil {
		return err
	}
	return writeJSON(stdout, report)
}

func runCatalog(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*catalogFlags)
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	entries, err := a.Catalog().List()
	if err != nil {
		return err
	}
	return writeJSON(stdout, entries)
}

func runCodegen(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*codegenFlags)
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	p, err := a.Compile(opts.capability)
	if err != nil {
		return err
	}
	source, err := codegen.Go(p)
	if err != nil {
		return err
	}
	if opts.out != "" {
		return os.WriteFile(resolve(opts.out), source, 0600)
	}
	_, err = stdout.Write(source)
	return err
}

func runMemoryExportOverlay(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*memoryExportOverlayFlags)
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	_, raw, err := a.ExportHintsOverlay(opts.capability, opts.tenant)
	if err != nil {
		return err
	}
	if opts.out != "" {
		outPath := resolve(opts.out)
		if err := os.MkdirAll(filepath.Dir(outPath), 0700); err != nil {
			return err
		}
		return os.WriteFile(outPath, raw, 0600)
	}
	_, err = stdout.Write(raw)
	return err
}

func validateWatchFlags(w runWatchFlags, maxTimeout time.Duration) (app.AgentMode, error) {
	mode, err := resolveAgentMode(w.yolo)
	if err != nil {
		return "", &exitError{code: exitUsage, err: err}
	}
	if w.timeout < 0 || (w.timeoutSet && w.timeout == 0) {
		return "", &exitError{code: exitUsage, err: errors.New("--timeout must be positive")}
	}
	if w.timeout > maxTimeout {
		return "", &exitError{code: exitUsage, err: fmt.Errorf("--timeout must be at most %s", maxTimeout)}
	}
	if w.gateTimeout <= 0 || w.gateTimeout > time.Hour {
		return "", &exitError{code: exitUsage, err: errors.New("--gate-timeout must be within (0, 1h]")}
	}
	return mode, nil
}

func durationToTimeoutMS(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	ms := d / time.Millisecond
	if d%time.Millisecond != 0 {
		ms++
	}
	return int64(ms)
}

func runReplay(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*replayFlags)
	if err := validatePID(opts.pid); err != nil {
		return err
	}
	mode, err := validateWatchFlags(opts.runWatchFlags, app.MaxRunTimeout)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank, cfg.Operator = opts.broker, opts.verifier, opts.bank, operatorFor(mode)
	a, err := app.New(appCtx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	inputs, err := readWorkflowInputs(resolve(opts.inputs))
	if err != nil {
		return err
	}
	if opts.unattended {
		if err = a.RequireApprovedForUnattended(opts.capability); err != nil {
			return err
		}
		if err = a.RequireValidHintsForUnattended(opts.capability, opts.tenant); err != nil {
			return err
		}
	}
	id, err := a.Start(app.StartRequest{
		CapabilityPath: opts.capability,
		ContractPath:   opts.contract,
		Tenant:         opts.tenant,
		Inputs:         inputs,
		PID:            uint32(opts.pid),
		Fault:          opts.fault,
		Variant:        opts.variant,
		Assisted:       opts.assisted,
		AssistProvider: opts.assistProvider,
		AssistModel:    opts.assistModel,
		AssistBaseURL:  opts.assistBaseURL,
		Mode:           computer.SessionMode(opts.mode),
		AssistFixture:  opts.assistFixture,
		TimeoutMS:      durationToTimeoutMS(opts.timeout),
		Tier:           opts.tier,
	})
	if err != nil {
		return err
	}
	return watchAndExport(ctx, a, id, mode, opts.runWatchFlags, stdin, stdout, stderr)
}

func runTask(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*taskRunFlags)
	if err := validatePID(opts.pid); err != nil {
		return err
	}
	sessionMode, err := opts.modeFlags.session()
	if err != nil {
		return err
	}
	mode, err := validateWatchFlags(opts.runWatchFlags, app.MaxRunTimeout)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	approvalToken := ""
	if strings.TrimSpace(opts.approvalToken) != "" {
		// The token promotes the capability and the run starts at once, so a
		// person has to be the one presenting it.
		if mode == app.AgentModeYolo || opts.events || !stdinIsTerminal(stdin) {
			return writeApprovalRefusal(stderr, "terminal_required",
				"jarvis run accepts --approval-token only from a person at a terminal; promote headlessly with jarvis catalog promote")
		}
		approvalToken = resolve(opts.approvalToken)
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank, cfg.Operator = opts.broker, opts.verifier, opts.bank, operatorFor(mode)
	a, err := app.New(appCtx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	inputs, err := readWorkflowInputs(resolve(opts.inputs))
	if err != nil {
		return err
	}
	req := app.TaskRunRequest{
		Tenant:            opts.tenant,
		Task:              opts.task,
		Inputs:            inputs,
		ContractPath:      opts.contract,
		CapabilityID:      opts.capabilityID,
		CapabilityPath:    opts.capability,
		Tier:              opts.tier,
		AllowDiscovery:    opts.allowDiscovery,
		PID:               uint32(opts.pid),
		Fault:             opts.fault,
		Variant:           opts.variant,
		Assisted:          opts.assisted,
		Unattended:        opts.unattended,
		Provider:          opts.provider,
		Model:             opts.model,
		BaseURL:           opts.baseURL,
		Fixture:           opts.fixture,
		ApprovalTokenPath: approvalToken,
		SemanticThreshold: opts.threshold,
		TimeoutMS:         durationToTimeoutMS(opts.timeout),
		Mode:              sessionMode,
	}
	// One reader of stdin serves the replay and a discovery that follows it.
	abort, stopAbort := watchSecondInterrupt(ctx)
	defer stopAbort()
	o := newWatchOptions(ctx, mode, opts.runWatchFlags, 150*time.Millisecond, 30*time.Second, stdin, stdout, stderr)
	o.abort = abort
	if !o.events {
		o.stdout = io.Discard // stdout carries the task result, not each run
	}
	res, taskErr := a.RunTaskWatched(ctx, req, func(ctx context.Context, id string) error {
		fmt.Fprintln(stderr, "run", id)
		if o.events {
			if err := writeLine(stdout, runEvent{Event: "started", RunID: id}); err != nil {
				return err
			}
		}
		return watchRun(ctx, a, id, o)
	})
	if opts.exportPath != "" && res.RunID != "" {
		if v, err := a.Get(res.RunID); err == nil && v.Finished {
			taskErr = errors.Join(taskErr, exportRun(abort, a, res.RunID, opts.runWatchFlags, stdout, stderr))
		}
	}
	// The process ends here, so wait for the draft revision to be written. It
	// is a by-product: failing to distill does not fail the task.
	if err := a.WaitDistillations(); err != nil {
		fmt.Fprintln(stderr, "warning:", err)
	}
	if res.Route == "" {
		return taskErr
	}
	noteHeldMode(stderr, res.Mode)
	if o.events {
		err = writeLine(stdout, taskEvent{Event: "task", Task: res})
	} else {
		err = writeJSON(stdout, res)
	}
	return errors.Join(taskErr, err)
}

// taskEvent is the last NDJSON line of `jarvis run --events`.
type taskEvent struct {
	Event string            `json:"event"`
	Task  app.TaskRunResult `json:"task"`
}

func runDiscover(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*discoverFlags)
	if err := validatePID(opts.pid); err != nil {
		return err
	}
	sessionMode, err := opts.modeFlags.session()
	if err != nil {
		return err
	}
	mode, err := validateWatchFlags(opts.runWatchFlags, app.MaxDiscoveryTimeout)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Broker, cfg.Verifier, cfg.Bank, cfg.Operator = opts.broker, opts.verifier, opts.bank, operatorFor(mode)
	a, err := app.New(appCtx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	inputs, err := readWorkflowInputs(resolve(opts.inputs))
	if err != nil {
		return err
	}
	id, err := a.Discover(app.DiscoveryRequest{
		Tenant:        opts.tenant,
		Task:          opts.task,
		Inputs:        inputs,
		PID:           uint32(opts.pid),
		ResumeSession: opts.resumeSession,
		Provider:      opts.provider,
		Model:         opts.model,
		BaseURL:       opts.baseURL,
		Fixture:       opts.fixture,
		ContractPath:  opts.contract,
		TimeoutMS:     durationToTimeoutMS(opts.timeout),
		Mode:          sessionMode,
	})
	if err != nil {
		return err
	}
	if sessionMode == "" {
		sessionMode = computer.ModeDryRun // what the App makes of an empty mode
	}
	noteHeldMode(stderr, sessionMode)
	return watchAndExport(ctx, a, id, mode, opts.runWatchFlags, stdin, stdout, stderr)
}

// noteHeldMode tells a person that a run in this mode carries nothing out.
func noteHeldMode(stderr io.Writer, mode computer.SessionMode) {
	if mode != "" && !mode.AllowsInput() {
		fmt.Fprintf(stderr, "note: mode %s sends no input, so the task is not carried out; pass --live to act\n", mode)
	}
}

type watchExportHost interface {
	runHost
	ExportContext(ctx context.Context, id, destination string) (string, error)
}

const exportTimeout = 30 * time.Second

// watchSecondInterrupt returns a channel that closes if a second os.Interrupt
// arrives after ctx is cancelled. The returned stop function releases signal
// resources and stops the background goroutine.
func watchSecondInterrupt(ctx context.Context) (<-chan struct{}, func()) {
	abort := make(chan struct{})
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
			return
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		defer signal.Stop(sigCh)
		select {
		case <-sigCh:
			close(abort)
		case <-done:
		}
	}()
	return abort, func() { close(done) }
}

func watchAndExport(ctx context.Context, a *app.App, id string, mode app.AgentMode, w runWatchFlags, stdin io.Reader, stdout, stderr io.Writer) error {
	abort, stopAbort := watchSecondInterrupt(ctx)
	defer stopAbort()
	return watchAndExportWithHost(ctx, abort, a, id, mode, w, 150*time.Millisecond, 30*time.Second, stdin, stdout, stderr)
}

// newWatchOptions starts reading stdin for a watch: answer lines in yolo events
// mode, operator commands otherwise. It may be used for several runs in turn.
func newWatchOptions(ctx context.Context, mode app.AgentMode, w runWatchFlags, poll, cancelGrace time.Duration, stdin io.Reader, stdout, stderr io.Writer) watchOptions {
	o := watchOptions{events: w.events, stdout: stdout, stderr: stderr, poll: poll, gateTimeout: w.gateTimeout, cancelGrace: cancelGrace}
	switch {
	case w.events:
		if mode == app.AgentModeYolo {
			o.answers = readAnswers(ctx, stdin)
		}
	default:
		if f, ok := stdin.(*os.File); ok {
			o.stdinTTY = isTerminal(f)
		}
		lines := make(chan string, 1)
		go func() {
			scanner := bufio.NewScanner(stdin)
			for scanner.Scan() {
				select {
				case lines <- scanner.Text():
				case <-ctx.Done():
					return
				}
			}
			// EOF (or a read error): no answer can come, so watchRun cancels
			// at a gate rather than waiting for the run's own timeout.
			close(lines)
		}()
		o.lines = lines
	}
	return o
}

// exportRun writes a finished run's evidence to --export. A second interrupt
// abandons it.
func exportRun(abort <-chan struct{}, h watchExportHost, id string, w runWatchFlags, stdout, stderr io.Writer) error {
	exportCtx, cancelExport := context.WithTimeout(context.Background(), exportTimeout)
	defer cancelExport()
	if abort != nil {
		go func() {
			select {
			case <-abort:
				cancelExport()
			case <-exportCtx.Done():
			}
		}()
	}
	path, err := h.ExportContext(exportCtx, id, w.exportPath)
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	if w.events {
		err = writeLine(stdout, runEvent{Event: "exported", RunID: id, Path: path})
	} else {
		_, err = fmt.Fprintln(stderr, "exported", path)
	}
	return err
}

func watchAndExportWithHost(ctx context.Context, abort <-chan struct{}, h watchExportHost, id string, mode app.AgentMode, w runWatchFlags, poll, cancelGrace time.Duration, stdin io.Reader, stdout, stderr io.Writer) error {
	fmt.Fprintln(stderr, "run", id)
	o := newWatchOptions(ctx, mode, w, poll, cancelGrace, stdin, stdout, stderr)
	o.abort = abort
	if w.events {
		if err := writeLine(stdout, runEvent{Event: "started", RunID: id}); err != nil {
			return err
		}
	}
	watchErr := watchRun(ctx, h, id, o)
	if w.exportPath == "" {
		return watchErr
	}
	select {
	case <-abort:
		return watchErr
	default:
	}
	if v, err := h.Get(id); err != nil || !v.Finished {
		return watchErr
	}
	return errors.Join(watchErr, exportRun(abort, h, id, w, stdout, stderr))
}
