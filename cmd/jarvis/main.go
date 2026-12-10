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
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/codegen"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/spf13/cobra"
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

type cliIO struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return executeCLI(ctx, cliIO{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}, os.Args[1:])
}

func executeCLI(ctx context.Context, streams cliIO, args []string) error {
	rootCmd, ran := newRootCmd(streams, args)
	rootCmd.SetArgs(args)
	err := rootCmd.ExecuteContext(ctx)
	if err == nil {
		return nil
	}
	var exit *exitError
	if errors.As(err, &exit) {
		return err
	}
	if !*ran {
		return &exitError{code: exitUsage, err: err}
	}
	return err
}

func noArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.NoArgs(cmd, args); err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	return nil
}

func validatePID(pid uint) error {
	if uint64(pid) > uint64(^uint32(0)) {
		return errors.New("PID exceeds platform identifier range")
	}
	return nil
}

func resolveFrom(absRoot, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(absRoot, path)
}

func readInputsFile(absRoot, inputsPath string) (map[string]workflow.Value, error) {
	raw, err := os.ReadFile(resolveFrom(absRoot, inputsPath))
	if err != nil {
		return nil, err
	}
	var values map[string]workflow.Value
	err = workflow.DecodeStrict(raw, &values)
	return values, err
}

func newRootCmd(streams cliIO, rawArgs []string) (*cobra.Command, *bool) {
	var rootDir string
	ran := false
	wrap := func(fn func(cmd *cobra.Command, args []string) error) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			ran = true
			return fn(cmd, args)
		}
	}

	rootCmd := &cobra.Command{
		Use:           "jarvis",
		Short:         "Jarvis computer-use automation host and CLI",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	rootCmd.SetIn(streams.stdin)
	rootCmd.SetOut(streams.stderr)
	rootCmd.SetErr(streams.stderr)
	rootCmd.PersistentFlags().StringVar(&rootDir, "root", ".", "Jarvis product root")
	rootCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return &exitError{code: exitUsage, err: err}
	})

	rootCmd.AddCommand(
		newDoctorCmd(&rootDir, streams, wrap),
		newDiscoverCmd(&rootDir, streams, wrap),
		newCompileCmd(&rootDir, streams, wrap),
		newReplayCmd(&rootDir, streams, wrap),
		newDriftCmd(&rootDir, streams, wrap),
		newTraceCmd(&rootDir, streams, wrap),
		newVerifyCmd(&rootDir, streams, wrap),
		newCatalogCmd(&rootDir, streams, wrap),
		newCodegenCmd(&rootDir, streams, wrap),
		newServeCmd(&rootDir, streams, rawArgs, wrap),
		newGussetCheckCmd(streams, wrap),
		newOpsCmd(&rootDir, streams, wrap),
		newCallCmd(&rootDir, streams, wrap),
		newLogsCmd(streams, wrap),
	)

	return rootCmd, &ran
}

type runEWrapper func(func(*cobra.Command, []string) error) func(*cobra.Command, []string) error

func newGussetCheckCmd(streams cliIO, wrap runEWrapper) *cobra.Command {
	return &cobra.Command{
		Use:   "gusset-check",
		Short: "Verify the linked gusset policy engine",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			return gussetCheck(cmd.Context(), streams.stdout)
		}),
	}
}

func newTraceCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	traceCmd := &cobra.Command{
		Use:   "trace",
		Short: "Inspect and reconstruct recorded workflow traces",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
				if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
					msg += "\n\nDid you mean this?\n"
					for _, s := range suggestions {
						msg += fmt.Sprintf("\t%s\n", s)
					}
				}
				return &exitError{code: exitUsage, err: errors.New(msg)}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	var (
		capability string
		tracePath  string
		inputsPath string
	)
	replayCmd := &cobra.Command{
		Use:   "replay",
		Short: "Reconstruct workflow state offline from a trace journal",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(resolveFrom(absRoot, tracePath))
			if err != nil {
				return err
			}
			capBytes, err := os.ReadFile(resolveFrom(absRoot, capability))
			if err != nil {
				return err
			}
			inputs, err := readInputsFile(absRoot, inputsPath)
			if err != nil {
				return err
			}
			state, err := offline.Replay(capBytes, raw, inputs)
			if err != nil {
				return err
			}
			return writeJSON(streams.stdout, state)
		}),
	}
	replayCmd.Flags().StringVar(&capability, "capability", "examples/balance.json", "capability artifact")
	replayCmd.Flags().StringVar(&tracePath, "trace", "", "offline trace path")
	replayCmd.Flags().StringVar(&inputsPath, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")

	traceCmd.AddCommand(replayCmd)
	return traceCmd
}

func newVerifyCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		verifier      string
		contract      string
		bundle        string
		runID         string
		sessionID     string
		epoch         uint64
		contractSHA   string
		capabilitySHA string
		verifierSHA   string
		policySHA     string
		artifactsRoot string
	)
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify an evidence bundle independently",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			binary := verifier
			if binary == "" {
				binary = filepath.Join(absRoot, "build", "dcverify")
			} else {
				binary = resolveFrom(absRoot, binary)
			}
			resolvedBundle := resolveFrom(absRoot, bundle)
			artRoot := filepath.Dir(resolvedBundle)
			if artifactsRoot != "" {
				artRoot = resolveFrom(absRoot, artifactsRoot)
			}
			req := evidence.Request{
				Binary:           binary,
				ContractPath:     resolveFrom(absRoot, contract),
				BundlePath:       resolvedBundle,
				ArtifactsRoot:    artRoot,
				ContractSHA256:   contractSHA,
				CapabilitySHA256: capabilitySHA,
				RunID:            runID,
				SessionID:        sessionID,
				Epoch:            epoch,
			}
			var report evidence.Report
			if verifierSHA != "" || policySHA != "" {
				report, err = evidence.VerifyAgainstHeldOutLock(cmd.Context(), req, evidence.HeldOutLock{
					VerifierSHA256:   verifierSHA,
					ContractSHA256:   contractSHA,
					CapabilitySHA256: capabilitySHA,
					PolicySHA256:     policySHA,
				})
			} else {
				report, err = evidence.Verify(cmd.Context(), req)
			}
			if err != nil {
				return err
			}
			if err = writeJSON(streams.stdout, report); err != nil {
				return err
			}
			if report.Verdict != "passed" {
				return fmt.Errorf("evidence verdict: %s", report.Verdict)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&verifier, "verifier", "", "dcverify executable")
	cmd.Flags().StringVar(&contract, "contract", "scenarios/balance-m1001.contract.json", "independent acceptance contract")
	cmd.Flags().StringVar(&bundle, "bundle", "", "evidence bundle path")
	cmd.Flags().StringVar(&runID, "run-id", "", "independently expected run ID")
	cmd.Flags().StringVar(&sessionID, "session-id", "", "independently expected session ID")
	cmd.Flags().Uint64Var(&epoch, "epoch", 1, "independent admission epoch")
	cmd.Flags().StringVar(&contractSHA, "contract-sha256", "", "independently expected contract hash")
	cmd.Flags().StringVar(&capabilitySHA, "capability-sha256", "", "independently expected capability hash")
	cmd.Flags().StringVar(&verifierSHA, "verifier-sha256", "", "independently expected verifier binary SHA-256 (enables held-out lock comparator)")
	cmd.Flags().StringVar(&policySHA, "policy-sha256", "", "independently expected policy SHA-256 for held-out lock comparator")
	cmd.Flags().StringVar(&artifactsRoot, "artifacts-root", "", "evidence artifacts root directory (defaults to bundle parent directory)")
	return cmd
}

func newServeCmd(rootDir *string, streams cliIO, rawArgs []string, wrap runEWrapper) *cobra.Command {
	var (
		broker   string
		verifier string
		bank     string
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the stdio JSON-RPC host plane for the workbench",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) (err error) {
			logArgs := rawArgs
			if len(logArgs) > 0 && logArgs[0] == "serve" {
				logArgs = logArgs[1:]
			}
			finish := startServeLog(logArgs)
			defer func() {
				// A panic must not end the session as "ok": record it, close the
				// log, and let the panic carry on.
				r := recover()
				err = finish(err, r)
				if r != nil {
					panic(r)
				}
			}()
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot, Broker: broker, Verifier: verifier, Bank: bank})
			if err != nil {
				return err
			}
			defer a.Close()
			err = serve.New(streams.stdout, serve.Options{HardRules: true, Modules: []serve.Module{a}}).Serve(cmd.Context(), streams.stdin)
			// The policy plane's engine handle, when this build links one. Bounded,
			// so a stuck engine is reported rather than hanging exit.
			err = errors.Join(err, gussetcheck.Shutdown(2*time.Second))
			// Worker respawns and caught panics, which the bounded ring would
			// otherwise evict unseen.
			_, _ = drainGussetLogs(os.Stderr)
			return err
		}),
	}
	cmd.Flags().StringVar(&broker, "broker", "", "native broker executable")
	cmd.Flags().StringVar(&verifier, "verifier", "", "dcverify executable")
	cmd.Flags().StringVar(&bank, "bank", "", "bank executable")
	return cmd
}

func newDoctorCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		broker   string
		verifier string
		bank     string
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check platform, binaries, engine, and durable log status",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot, Broker: broker, Verifier: verifier, Bank: bank})
			if err != nil {
				return err
			}
			defer a.Close()
			return writeJSON(streams.stdout, doctorReport{Diagnostic: a.Doctor(cmd.Context()), Log: currentLogStatus()})
		}),
	}
	cmd.Flags().StringVar(&broker, "broker", "", "native broker executable")
	cmd.Flags().StringVar(&verifier, "verifier", "", "dcverify executable")
	cmd.Flags().StringVar(&bank, "bank", "", "bank executable")
	return cmd
}

func newCompileCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		capability string
		register   bool
	)
	cmd := &cobra.Command{
		Use:   "compile",
		Short: "Compile a capability artifact and optionally register it in the catalog",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot})
			if err != nil {
				return err
			}
			defer a.Close()
			p, err := a.Compile(capability)
			if err != nil {
				return err
			}
			if register {
				e, err := a.Catalog().Put(p)
				if err != nil {
					return err
				}
				return writeJSON(streams.stdout, e)
			}
			return writeJSON(streams.stdout, struct {
				SHA256     string              `json:"sha256"`
				Capability workflow.Capability `json:"capability"`
			}{p.Digest(), p.Capability()})
		}),
	}
	cmd.Flags().StringVar(&capability, "capability", "examples/balance.json", "capability artifact")
	cmd.Flags().BoolVar(&register, "register", false, "register immutable revision")
	return cmd
}

func newDriftCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		broker     string
		bank       string
		capability string
		tenant     string
		pid        uint
	)
	cmd := &cobra.Command{
		Use:   "drift",
		Short: "Check a capability against the live application UI for drift",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			if err := validatePID(pid); err != nil {
				return err
			}
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot, Broker: broker, Bank: bank})
			if err != nil {
				return err
			}
			defer a.Close()
			report, err := a.Drift(cmd.Context(), capability, tenant, uint32(pid))
			if err != nil {
				return err
			}
			return writeJSON(streams.stdout, report)
		}),
	}
	cmd.Flags().StringVar(&broker, "broker", "", "native broker executable")
	cmd.Flags().StringVar(&bank, "bank", "", "bank executable")
	cmd.Flags().StringVar(&capability, "capability", "examples/balance.json", "capability artifact")
	cmd.Flags().StringVar(&tenant, "tenant", "north", "north or south")
	cmd.Flags().UintVar(&pid, "pid", 0, "attach existing bank PID")
	return cmd
}

func newCatalogCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	return &cobra.Command{
		Use:   "catalog",
		Short: "List registered capabilities in the local catalog",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot})
			if err != nil {
				return err
			}
			defer a.Close()
			entries, err := a.Catalog().List()
			if err != nil {
				return err
			}
			return writeJSON(streams.stdout, entries)
		}),
	}
}

func newCodegenCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		capability  string
		destination string
	)
	cmd := &cobra.Command{
		Use:   "codegen",
		Short: "Generate Go client code from a compiled capability",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			absRoot, err := filepath.Abs(*rootDir)
			if err != nil {
				return err
			}
			a, err := app.New(cmd.Context(), app.Config{Root: absRoot})
			if err != nil {
				return err
			}
			defer a.Close()
			p, err := a.Compile(capability)
			if err != nil {
				return err
			}
			source, err := codegen.Go(p)
			if err != nil {
				return err
			}
			if destination != "" {
				return os.WriteFile(resolveFrom(absRoot, destination), source, 0600)
			}
			_, err = streams.stdout.Write(source)
			return err
		}),
	}
	cmd.Flags().StringVar(&capability, "capability", "examples/balance.json", "capability artifact")
	cmd.Flags().StringVar(&destination, "out", "", "output file")
	return cmd
}

type runWatchFlags struct {
	broker      string
	verifier    string
	bank        string
	inputsPath  string
	tenant      string
	pid         uint
	events      bool
	yolo        bool
	gateTimeout time.Duration
	exportPath  string
}

func bindCommonRunFlags(cmd *cobra.Command, f *runWatchFlags) {
	cmd.Flags().StringVar(&f.broker, "broker", "", "native broker executable")
	cmd.Flags().StringVar(&f.verifier, "verifier", "", "dcverify executable")
	cmd.Flags().StringVar(&f.bank, "bank", "", "bank executable")
	cmd.Flags().StringVar(&f.inputsPath, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")
	cmd.Flags().StringVar(&f.tenant, "tenant", "north", "north or south")
	cmd.Flags().UintVar(&f.pid, "pid", 0, "attach existing bank PID")
	cmd.Flags().BoolVar(&f.events, "events", false, "write NDJSON run events on stdout; without --yolo, read no stdin and cancel at a human gate (exit 4)")
	cmd.Flags().BoolVar(&f.yolo, "yolo", false, "agent yolo mode (also JARVIS_AGENT_MODE=yolo); with --events, answer gates with NDJSON controls on stdin; the run is recorded as agent-operated")
	cmd.Flags().DurationVar(&f.gateTimeout, "gate-timeout", 5*time.Minute, "with --events --yolo: how long a gate waits for an answer before the run is cancelled")
	cmd.Flags().StringVar(&f.exportPath, "export", "", "write the finished run's evidence to this .zip")
}

func runAndWatch(ctx context.Context, rootDir string, f runWatchFlags, streams cliIO, start func(a *app.App, inputs map[string]workflow.Value) (string, error)) error {
	if err := validatePID(f.pid); err != nil {
		return err
	}
	mode, err := resolveAgentMode(f.yolo)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	if f.gateTimeout <= 0 || f.gateTimeout > time.Hour {
		return &exitError{code: exitUsage, err: errors.New("--gate-timeout must be within (0, 1h]")}
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{Root: absRoot, Broker: f.broker, Verifier: f.verifier, Bank: f.bank, Operator: operatorFor(mode)})
	if err != nil {
		return err
	}
	defer a.Close()

	inputs, err := readInputsFile(absRoot, f.inputsPath)
	if err != nil {
		return err
	}
	id, err := start(a, inputs)
	if err != nil {
		return err
	}
	fmt.Fprintln(streams.stderr, "run", id)
	o := watchOptions{events: f.events, stdout: streams.stdout, stderr: streams.stderr, poll: 150 * time.Millisecond, gateTimeout: f.gateTimeout, cancelGrace: 30 * time.Second}
	switch {
	case f.events:
		if err := writeLine(streams.stdout, runEvent{Event: "started", RunID: id}); err != nil {
			return err
		}
		if mode == app.AgentModeYolo {
			o.answers = readAnswers(ctx, streams.stdin)
		}
	default:
		if file, ok := streams.stdin.(*os.File); ok {
			o.stdinTTY = isTerminal(file)
		}
		lines := make(chan string, 1)
		go func() {
			scanner := bufio.NewScanner(streams.stdin)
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
	if f.exportPath == "" || ctx.Err() != nil {
		return watchErr
	}
	path, err := a.Export(id, f.exportPath)
	if err != nil {
		return errors.Join(watchErr, fmt.Errorf("export: %w", err))
	}
	if f.events {
		err = writeLine(streams.stdout, runEvent{Event: "exported", RunID: id, Path: path})
	} else {
		_, err = fmt.Fprintln(streams.stderr, "exported", path)
	}
	return errors.Join(watchErr, err)
}

func newReplayCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		common     runWatchFlags
		capability string
		contract   string
		fault      string
		variant    string
		assisted   bool
		unattended bool
	)
	cmd := &cobra.Command{
		Use:   "replay",
		Short: "Execute a capability workflow against the live application",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			return runAndWatch(cmd.Context(), *rootDir, common, streams, func(a *app.App, inputs map[string]workflow.Value) (string, error) {
				if unattended {
					if err := a.RequireApprovedForUnattended(capability); err != nil {
						return "", err
					}
				}
				return a.Start(app.StartRequest{
					CapabilityPath: capability,
					ContractPath:   contract,
					Tenant:         common.tenant,
					Inputs:         inputs,
					PID:            uint32(common.pid),
					Fault:          fault,
					Variant:        variant,
					Assisted:       assisted,
				})
			})
		}),
	}
	bindCommonRunFlags(cmd, &common)
	cmd.Flags().StringVar(&capability, "capability", "examples/balance.json", "capability artifact")
	cmd.Flags().StringVar(&contract, "contract", "scenarios/balance-m1001.contract.json", "independent acceptance contract")
	cmd.Flags().StringVar(&fault, "fault", "none", "seeded bank fault")
	cmd.Flags().StringVar(&variant, "variant", "none", "bank UI variant (none|renamed-controls)")
	cmd.Flags().BoolVar(&assisted, "assisted", false, "enable one explicitly requested safe model recovery")
	cmd.Flags().BoolVar(&unattended, "unattended", false, "refuse draft/revoked catalog capabilities")
	return cmd
}

func newDiscoverCmd(rootDir *string, streams cliIO, wrap runEWrapper) *cobra.Command {
	var (
		common        runWatchFlags
		task          string
		provider      string
		fixture       string
		resumeSession string
	)
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "Discover and publish a reusable capability workflow",
		Args:  noArgs,
		RunE: wrap(func(cmd *cobra.Command, _ []string) error {
			return runAndWatch(cmd.Context(), *rootDir, common, streams, func(a *app.App, inputs map[string]workflow.Value) (string, error) {
				return a.Discover(app.DiscoveryRequest{
					Tenant:        common.tenant,
					Task:          task,
					Inputs:        inputs,
					PID:           uint32(common.pid),
					ResumeSession: resumeSession,
					Provider:      provider,
					Fixture:       fixture,
				})
			})
		}),
	}
	bindCommonRunFlags(cmd, &common)
	cmd.Flags().StringVar(&task, "task", "Look up the member balance, extract it as money in USD, and publish a reusable balance capability.", "discovery objective")
	cmd.Flags().StringVar(&provider, "provider", "gemini", "discovery LLM: gemini (live) or fixture (recorded Manvi mock-wire transcript; evidence labelled not live)")
	cmd.Flags().StringVar(&fixture, "fixture", "", "path to recorded discovery tool transcript for --provider fixture (default: bundled testdata)")
	cmd.Flags().StringVar(&resumeSession, "resume-session", "", "private saved Gemini journal for continuation")
	return cmd
}
