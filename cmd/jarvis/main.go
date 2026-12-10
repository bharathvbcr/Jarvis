package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/codegen"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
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
func output(v interface{}) error { return writeJSON(os.Stdout, v) }
func writeJSON(w io.Writer, v interface{}) error {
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
func run() (err error) {
	if len(os.Args) < 2 {
		return errors.New("commands: doctor, discover, compile, replay, drift, trace replay, verify, catalog, codegen, serve, gusset-check, ops, call, logs, budget")
	}
	command := os.Args[1]
	args := os.Args[2:]
	// logs only reads the durable log directory; it needs no product host.
	if command == "logs" {
		return logsCommand(args, os.Stdout, os.Stderr)
	}
	// serve is the one background mode: log it from before flag parsing and
	// app.New, so a bad root or broker is recorded too.
	if command == "serve" {
		finish := startServeLog(args)
		defer func() {
			// A panic must not end the session as "ok": record it, close the
			// log, and let the panic carry on.
			r := recover()
			err = finish(err, r)
			if r != nil {
				panic(r)
			}
		}()
	}
	// The agent commands parse their own flags: call takes the op as a
	// positional argument, which the shared flag set refuses.
	if command == "ops" || command == "call" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return agentCommand(ctx, command, args, os.Stdin, os.Stdout)
	}
	if command == "trace" {
		if len(args) == 0 || args[0] != "replay" {
			return errors.New("use trace replay")
		}
		command = "trace-replay"
		args = args[1:]
	}
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	root := f.String("root", ".", "Jarvis product root")
	broker := f.String("broker", "", "native broker executable")
	verifier := f.String("verifier", "", "dcverify executable")
	bank := f.String("bank", "", "bank executable")
	capability := f.String("capability", "examples/balance.json", "capability artifact")
	contract := f.String("contract", "scenarios/balance-m1001.contract.json", "independent acceptance contract")
	inputsPath := f.String("inputs", "scenarios/m1001.inputs.json", "typed input JSON")
	tenant := f.String("tenant", "north", "north or south")
	pid := f.Uint("pid", 0, "attach existing bank PID")
	fault := f.String("fault", "none", "seeded bank fault")
	variant := f.String("variant", "none", "bank UI variant (none|renamed-controls)")
	destination := f.String("out", "", "output file")
	register := f.Bool("register", false, "register immutable revision")
	task := f.String("task", "Look up the member balance, extract it as money in USD, and publish a reusable balance capability.", "discovery objective")
	provider := f.String("provider", "gemini", "discovery LLM: gemini (live) or fixture (recorded Manvi mock-wire transcript; evidence labelled not live)")
	fixture := f.String("fixture", "", "path to recorded discovery tool transcript for --provider fixture (default: bundled testdata)")
	tracePath := f.String("trace", "", "offline trace path")
	resumeSession := f.String("resume-session", "", "private saved Gemini journal for continuation")
	assisted := f.Bool("assisted", false, "enable one explicitly requested safe model recovery")
	unattended := f.Bool("unattended", false, "refuse draft/revoked catalog capabilities")
	bundle := f.String("bundle", "", "evidence bundle path")
	runID := f.String("run-id", "", "independently expected run ID")
	sessionID := f.String("session-id", "", "independently expected session ID")
	epoch := f.Uint64("epoch", 1, "independent admission epoch")
	contractSHA := f.String("contract-sha256", "", "independently expected contract hash")
	capabilitySHA := f.String("capability-sha256", "", "independently expected capability hash")
	verifierSHA := f.String("verifier-sha256", "", "independently expected verifier binary SHA-256 (enables held-out lock comparator)")
	policySHA := f.String("policy-sha256", "", "independently expected policy SHA-256 for held-out lock comparator")
	artifactsRoot := f.String("artifacts-root", "", "evidence artifacts root directory (defaults to bundle parent directory)")
	events := f.Bool("events", false, "replay/discover: write NDJSON run events on stdout; without --yolo, read no stdin and cancel at a human gate (exit 4)")
	yolo := f.Bool("yolo", false, "replay/discover: agent yolo mode (also JARVIS_AGENT_MODE=yolo); with --events, answer gates with NDJSON controls on stdin; the run is recorded as agent-operated")
	gateTimeout := f.Duration("gate-timeout", 5*time.Minute, "replay/discover --events --yolo: how long a gate waits for an answer before the run is cancelled")
	exportPath := f.String("export", "", "replay/discover: write the finished run's evidence to this .zip")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if uint64(*pid) > uint64(^uint32(0)) {
		return errors.New("PID exceeds platform identifier range")
	}
	absRoot, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(absRoot, path)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	readInputs := func() (map[string]workflow.Value, error) {
		raw, err := os.ReadFile(resolve(*inputsPath))
		if err != nil {
			return nil, err
		}
		var values map[string]workflow.Value
		err = workflow.DecodeStrict(raw, &values)
		return values, err
	}
	// The engine check needs no product host, broker, or bank either.
	if command == "gusset-check" {
		return gussetCheck(ctx, os.Stdout)
	}
	// Campaign budget inspection reads the ledger directly without starting the broker or bank.
	if command == "budget" {
		snap, err := app.BudgetSnapshot(ctx, absRoot)
		if err != nil {
			return err
		}
		return output(snap)
	}
	// Offline reconstruction never creates the product host, broker, or provider.
	if command == "trace-replay" {
		raw, err := os.ReadFile(resolve(*tracePath))
		if err != nil {
			return err
		}
		cap, err := os.ReadFile(resolve(*capability))
		if err != nil {
			return err
		}
		inputs, err := readInputs()
		if err != nil {
			return err
		}
		state, err := offline.Replay(cap, raw, inputs)
		if err != nil {
			return err
		}
		return output(state)
	}
	// Independent verification runs out-of-band without initializing the product broker or bank.
	if command == "verify" {
		binary := *verifier
		if binary == "" {
			binary = filepath.Join(absRoot, "build", "dcverify")
		} else {
			binary = resolve(binary)
		}
		resolvedBundle := resolve(*bundle)
		artRoot := filepath.Dir(resolvedBundle)
		if *artifactsRoot != "" {
			artRoot = resolve(*artifactsRoot)
		}
		req := evidence.Request{
			Binary:           binary,
			ContractPath:     resolve(*contract),
			BundlePath:       resolvedBundle,
			ArtifactsRoot:    artRoot,
			ContractSHA256:   *contractSHA,
			CapabilitySHA256: *capabilitySHA,
			RunID:            *runID,
			SessionID:        *sessionID,
			Epoch:            *epoch,
		}
		var (
			report evidence.Report
			err    error
		)
		if *verifierSHA != "" || *policySHA != "" {
			report, err = evidence.VerifyAgainstHeldOutLock(ctx, req, evidence.HeldOutLock{
				VerifierSHA256:   *verifierSHA,
				ContractSHA256:   *contractSHA,
				CapabilitySHA256: *capabilitySHA,
				PolicySHA256:     *policySHA,
			})
		} else {
			report, err = evidence.Verify(ctx, req)
		}
		if err != nil {
			return err
		}
		if err = output(report); err != nil {
			return err
		}
		if report.Verdict != "passed" {
			return fmt.Errorf("evidence verdict: %s", report.Verdict)
		}
		return nil
	}
	// The agent mode applies to replay and discover only; every other command,
	// serve above all, ignores JARVIS_AGENT_MODE.
	mode := app.AgentModeDefault
	if command == "replay" || command == "discover" {
		if mode, err = resolveAgentMode(*yolo); err != nil {
			return &exitError{code: exitUsage, err: err}
		}
		if *gateTimeout <= 0 || *gateTimeout > time.Hour {
			return &exitError{code: exitUsage, err: errors.New("--gate-timeout must be within (0, 1h]")}
		}
	} else if *yolo || *exportPath != "" {
		return &exitError{code: exitUsage, err: errors.New("--yolo and --export apply to replay and discover; use jarvis call --yolo for operations")}
	}
	a, err := app.New(ctx, app.Config{Root: absRoot, Broker: *broker, Verifier: *verifier, Bank: *bank, Operator: operatorFor(mode)})
	if err != nil {
		return err
	}
	defer a.Close()
	switch command {
	case "serve":
		err := serve.New(os.Stdout, serve.Options{HardRules: true, Modules: []serve.Module{a}}).Serve(ctx, os.Stdin)
		// The policy plane's engine handle, when this build links one. Bounded,
		// so a stuck engine is reported rather than hanging exit.
		err = errors.Join(err, gussetcheck.Shutdown(2*time.Second))
		// Worker respawns and caught panics, which the bounded ring would
		// otherwise evict unseen.
		_, _ = drainGussetLogs(os.Stderr)
		return err
	case "doctor":
		return output(doctorReport{Diagnostic: a.Doctor(ctx), Log: currentLogStatus()})
	case "compile":
		p, err := a.Compile(*capability)
		if err != nil {
			return err
		}
		if *register {
			e, err := a.Catalog().Put(p)
			if err != nil {
				return err
			}
			return output(e)
		}
		return output(struct {
			SHA256     string              `json:"sha256"`
			Capability workflow.Capability `json:"capability"`
		}{p.Digest(), p.Capability()})
	case "drift":
		report, err := a.Drift(ctx, *capability, *tenant, uint32(*pid))
		if err != nil {
			return err
		}
		return output(report)
	case "catalog":
		entries, err := a.Catalog().List()
		if err != nil {
			return err
		}
		return output(entries)
	case "codegen":
		p, err := a.Compile(*capability)
		if err != nil {
			return err
		}
		source, err := codegen.Go(p)
		if err != nil {
			return err
		}
		if *destination != "" {
			return os.WriteFile(resolve(*destination), source, 0600)
		}
		_, err = os.Stdout.Write(source)
		return err
	case "replay", "discover":
		inputs, err := readInputs()
		if err != nil {
			return err
		}
		var id string
		if command == "replay" {
			if *unattended {
				if err = a.RequireApprovedForUnattended(*capability); err != nil {
					return err
				}
			}
			id, err = a.Start(app.StartRequest{CapabilityPath: *capability, ContractPath: *contract, Tenant: *tenant, Inputs: inputs, PID: uint32(*pid), Fault: *fault, Variant: *variant, Assisted: *assisted})
		} else {
			id, err = a.Discover(app.DiscoveryRequest{Tenant: *tenant, Task: *task, Inputs: inputs, PID: uint32(*pid), ResumeSession: *resumeSession, Provider: *provider, Fixture: *fixture})
		}
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "run", id)
		o := watchOptions{events: *events, stdout: os.Stdout, stderr: os.Stderr, poll: 150 * time.Millisecond, gateTimeout: *gateTimeout, cancelGrace: 30 * time.Second}
		if command == "discover" {
			o.discovery = true
			o.heartbeat = 10 * time.Second
			o.budgetSnapshot = func(ctx context.Context) (app.CampaignBudget, error) {
				return app.BudgetSnapshot(ctx, absRoot)
			}
		}
		switch {
		case *events:
			if err := writeLine(os.Stdout, runEvent{Event: "started", RunID: id}); err != nil {
				return err
			}
			if mode == app.AgentModeYolo {
				o.answers = readAnswers(ctx, os.Stdin)
			}
		default:
			o.stdinTTY = isTerminal(os.Stdin)
			lines := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(os.Stdin)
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
		watchErr := watchRun(ctx, a, id, o)
		if *exportPath == "" || ctx.Err() != nil {
			return watchErr
		}
		path, err := a.Export(id, *exportPath)
		if err != nil {
			return errors.Join(watchErr, fmt.Errorf("export: %w", err))
		}
		if *events {
			err = writeLine(os.Stdout, runEvent{Event: "exported", RunID: id, Path: path})
		} else {
			_, err = fmt.Fprintln(os.Stderr, "exported", path)
		}
		return errors.Join(watchErr, err)
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}
