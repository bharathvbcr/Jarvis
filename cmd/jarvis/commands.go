package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type commandGroup string

const (
	groupWorkflow commandGroup = "Workflows & Capabilities"
	groupEvidence commandGroup = "Evidence & Diagnostics"
	groupHost     commandGroup = "Host & Agent Interface"
)

var commandGroupOrder = []commandGroup{
	groupWorkflow,
	groupEvidence,
	groupHost,
}

type commandSpec struct {
	name                 string
	tokens               []string
	group                commandGroup
	summary              string
	usage                string
	notes                string
	flags                func(fs *flag.FlagSet) any
	allowAfterPositional bool
	handlesPositional    bool
	serveLogged          bool
	run                  func(ctx context.Context, opts any, positional []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// Shared composable flag groups.

type rootFlags struct {
	root string
}

func addRootFlag(fs *flag.FlagSet, dst *rootFlags) {
	fs.StringVar(&dst.root, "root", ".", "Jarvis product root")
}

type hostBinaryFlags struct {
	broker   string
	verifier string
	bank     string
}

func addHostBinaryFlags(fs *flag.FlagSet, dst *hostBinaryFlags) {
	fs.StringVar(&dst.broker, "broker", "", "native broker executable")
	fs.StringVar(&dst.verifier, "verifier", "", "dcverify executable")
	fs.StringVar(&dst.bank, "bank", "", "bank executable")
}

type targetFlags struct {
	tenant string
	pid    uint
}

func addTargetFlags(fs *flag.FlagSet, dst *targetFlags) {
	fs.StringVar(&dst.tenant, "tenant", "north", "registered profile name from profiles/<tenant>.json")
	fs.UintVar(&dst.pid, "pid", 0, "attach existing application PID (required for non-bank profiles)")
}

func validatePID(pid uint) error {
	if uint64(pid) > uint64(^uint32(0)) {
		return &exitError{code: exitUsage, err: errors.New("PID exceeds platform identifier range")}
	}
	return nil
}

type optionalDurationFlag struct {
	value *time.Duration
	set   *bool
}

func (f optionalDurationFlag) String() string {
	if f.value == nil || *f.value == 0 {
		return ""
	}
	return f.value.String()
}

func (f optionalDurationFlag) Set(s string) error {
	d, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*f.value = d
	*f.set = true
	return nil
}

type runWatchFlags struct {
	events      bool
	yolo        bool
	timeout     time.Duration
	timeoutSet  bool
	gateTimeout time.Duration
	exportPath  string
}

func addRunWatchFlags(fs *flag.FlagSet, dst *runWatchFlags) {
	fs.BoolVar(&dst.events, "events", false, "write NDJSON run events on stdout; without --yolo, read no stdin and cancel at a human gate (exit 4)")
	fs.BoolVar(&dst.yolo, "yolo", false, "agent yolo mode (also JARVIS_AGENT_MODE=yolo); with --events, answer gates with NDJSON controls on stdin; the run is recorded as agent-operated")
	fs.Var(optionalDurationFlag{value: &dst.timeout, set: &dst.timeoutSet}, "timeout", "overall `duration` limit for the run (replay defaults to unbounded; discover defaults to 15m; exit 5 on timeout)")
	fs.DurationVar(&dst.gateTimeout, "gate-timeout", 5*time.Minute, "with --events --yolo: how long a gate waits for an answer before the run is cancelled")
	fs.StringVar(&dst.exportPath, "export", "", "write the finished run's evidence to this .zip")
}

type agentBaseFlags struct {
	rootFlags
	timeout time.Duration
	yolo    bool
}

func addAgentBaseFlags(fs *flag.FlagSet, dst *agentBaseFlags) {
	addRootFlag(fs, &dst.rootFlags)
	fs.DurationVar(&dst.timeout, "timeout", defaultCallTimeout, "bound on the whole call, including polling a background job")
	fs.BoolVar(&dst.yolo, "yolo", false, "agent yolo mode (also JARVIS_AGENT_MODE=yolo): admit catalog.promote, inputs.put, inputs.delete, memory.quirk.put, memory.purge and memory.export-lessons; results are recorded as the agent's")
}

// Per-command flag option structs.

type doctorFlags struct {
	rootFlags
	hostBinaryFlags
	provider        string
	requireGemini   bool
	requireProvider bool
}

type discoverFlags struct {
	rootFlags
	hostBinaryFlags
	targetFlags
	runWatchFlags
	inputs        string
	task          string
	provider      string
	model         string
	baseURL       string
	fixture       string
	contract      string
	resumeSession string
	modeFlags
}

// modeFlags choose how runs that nobody has reviewed may act.
type modeFlags struct {
	mode  string
	live  bool
	guide bool
}

func addModeFlags(fs *flag.FlagSet, dst *modeFlags, usage string) {
	fs.StringVar(&dst.mode, "mode", "", "drive|background|dry_run|guide: "+usage)
	fs.BoolVar(&dst.live, "live", false, "let discovered steps act on the desktop: short for --mode drive")
	fs.BoolVar(&dst.guide, "guide", false, "draw click-through hints and never act: short for --mode guide")
}

// session is the chosen mode, or empty for the operation's own default.
func (f modeFlags) session() (computer.SessionMode, error) {
	chosen := 0
	for _, set := range []bool{f.mode != "", f.live, f.guide} {
		if set {
			chosen++
		}
	}
	switch {
	case chosen > 1:
		return "", &exitError{code: exitUsage, err: errors.New("--mode, --live and --guide are mutually exclusive")}
	case f.live:
		return computer.ModeDrive, nil
	case f.guide:
		return computer.ModeGuide, nil
	case f.mode == "":
		return "", nil
	}
	mode, err := computer.ParseExecutionMode(f.mode)
	if err != nil {
		return "", &exitError{code: exitUsage, err: err}
	}
	return mode, nil
}

type budgetFlags struct {
	rootFlags
}

type compileFlags struct {
	rootFlags
	capability string
	register   bool
}

type replayFlags struct {
	rootFlags
	hostBinaryFlags
	targetFlags
	runWatchFlags
	capability     string
	contract       string
	inputs         string
	fault          string
	variant        string
	assisted       bool
	assistProvider string
	assistModel    string
	assistBaseURL  string
	assistFixture  string
	unattended     bool
	mode           string
	tier           string
}

type browserCheckFlags struct {
	rootFlags
	application string
	url         string
	chrome      string
}

type taskRunFlags struct {
	rootFlags
	hostBinaryFlags
	targetFlags
	runWatchFlags
	task           string
	inputs         string
	contract       string
	capabilityID   string
	fault          string
	variant        string
	assisted       bool
	unattended     bool
	provider       string
	model          string
	baseURL        string
	fixture        string
	approvalToken  string
	threshold      float64
	capability     string
	tier           string
	allowDiscovery bool
	modeFlags
}

type driftFlags struct {
	rootFlags
	hostBinaryFlags
	targetFlags
	capability string
}

type traceReplayFlags struct {
	rootFlags
	capability string
	inputs     string
	trace      string
	table      bool
}

type verifyFlags struct {
	rootFlags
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
	allowUnlocked bool
}

type catalogFlags struct {
	rootFlags
}

type catalogSignFlags struct {
	rootFlags
	capability string
	key        string
	keyID      string
	ttl        time.Duration
	out        string
}

type catalogPromoteFlags struct {
	rootFlags
	id            string
	revision      string
	approvalToken string
	approvers     string
}

type catalogHistoryFlags struct {
	rootFlags
	id string
}

type codegenFlags struct {
	rootFlags
	capability string
	out        string
}

type memoryExportOverlayFlags struct {
	rootFlags
	capability string
	tenant     string
	out        string
}

type serveFlags struct {
	rootFlags
	hostBinaryFlags
	qualifyBridge bool

	listen      string
	idleExit    time.Duration
	idleExitSet bool

	mcpListen    string
	mcpTokenFile string
}

type mcpFlags struct {
	rootFlags
	hostBinaryFlags
	socket    string
	idleExit  time.Duration
	yolo      bool
	http      string
	tokenFile string
}

type opsFlags struct {
	agentBaseFlags
}

type callFlags struct {
	agentBaseFlags
	params string
}

type logsFlags struct {
	pathOnly bool
	tail     int
	asJSON   bool
}

type voiceFlags struct {
	rootFlags
	mode         string
	stream       bool
	liveProvider string
	liveEndpoint string
	liveModel    string
	provider     string
	baseURL      string
	resumeHandle string
	sttURL       string
	sttModel     string
	sttWorker    string
	audioIn      string
	sampleRate   int
	timeout      time.Duration
}

const logsNotes = `Directory: JARVIS_LOG_DIR (absolute), else ~/Library/Logs/Jarvis on macOS,
%LOCALAPPDATA%\Jarvis\logs on Windows, else $XDG_STATE_HOME/jarvis/logs or
~/.local/state/jarvis/logs. JARVIS_FILE_LOG=0 turns the log off;
JARVIS_LOG_LEVEL=debug adds detail.`

var commandRegistry = []*commandSpec{
	{
		name:    "doctor",
		tokens:  []string{"doctor"},
		group:   groupEvidence,
		summary: "Check host, broker, verifier, and log readiness",
		usage:   "jarvis doctor [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &doctorFlags{}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.StringVar(&o.provider, "provider", "", "with --require-provider, check this provider's own host instead of the model profile")
			fs.BoolVar(&o.requireProvider, "require-provider", false, "exit non-zero when a credential the model profile needs is not configured")
			fs.BoolVar(&o.requireGemini, "require-gemini", false, "exit non-zero when Gemini credential is not configured")
			return o
		},
		run: runDoctor,
	},
	{
		name:    "discover",
		tokens:  []string{"discover"},
		group:   groupWorkflow,
		summary: "Discover and publish a workflow capability",
		usage:   "jarvis discover [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &discoverFlags{}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.StringVar(&o.inputs, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")
			addTargetFlags(fs, &o.targetFlags)
			fs.StringVar(&o.task, "task", "Look up the member balance, extract it as money in USD, and publish a reusable balance capability.", "discovery objective")
			fs.StringVar(&o.provider, "provider", "", "discovery planner provider, optionally provider:model: gemini, anthropic, bedrock, openai, xai, openrouter, openaicompat, local, ollama, lmstudio, vllm, fixture (recorded transcript) or stream-fixture (recorded line commands). Fixture evidence is labelled not live. Default: .local/model-profile.json, else gemini")
			fs.StringVar(&o.model, "model", "", "discovery planner model (default: the profile's, else the provider's)")
			fs.StringVar(&o.baseURL, "base-url", "", "discovery planner endpoint, https or loopback http (e.g. http://127.0.0.1:11434/v1)")
			fs.StringVar(&o.fixture, "fixture", "", "path to the recorded transcript for --provider fixture or stream-fixture (default: bundled testdata)")
			fs.StringVar(&o.contract, "contract", "", "independent acceptance contract the published capability must pass (default: only a declared success)")
			fs.StringVar(&o.resumeSession, "resume-session", "", "private saved discovery journal for continuation (same-provider required when replay/reasoning blocks exist)")
			addModeFlags(fs, &o.modeFlags, "what the discovery may do: dry_run plans and sends no input; drive acts; background acts without focus; guide draws hints for a person")
			addRunWatchFlags(fs, &o.runWatchFlags)
			return o
		},
		run: runDiscover,
	},
	{
		name:    "budget",
		tokens:  []string{"budget"},
		group:   groupEvidence,
		summary: "Inspect the campaign budget ledger without starting the host",
		usage:   "jarvis budget [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &budgetFlags{}
			addRootFlag(fs, &o.rootFlags)
			return o
		},
		run: runBudget,
	},
	{
		name:    "compile",
		tokens:  []string{"compile"},
		group:   groupWorkflow,
		summary: "Compile (and optionally register) a capability artifact",
		usage:   "jarvis compile [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &compileFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			fs.BoolVar(&o.register, "register", false, "register immutable revision")
			return o
		},
		run: runCompile,
	},
	{
		name:    "replay",
		tokens:  []string{"replay"},
		group:   groupWorkflow,
		summary: "Replay a capability against the bank application",
		usage:   "jarvis replay [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &replayFlags{}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			fs.StringVar(&o.contract, "contract", "scenarios/balance-m1001.contract.json", "independent acceptance contract")
			fs.StringVar(&o.inputs, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")
			addTargetFlags(fs, &o.targetFlags)
			fs.StringVar(&o.fault, "fault", "none", "seeded bank fault")
			fs.StringVar(&o.variant, "variant", "none", "bank UI variant (none|renamed-controls)")
			fs.StringVar(&o.mode, "mode", "drive", "execution mode (drive|dry_run|background|guide)")
			fs.BoolVar(&o.assisted, "assisted", false, "enable one explicitly requested safe model recovery")
			fs.StringVar(&o.assistProvider, "assist-provider", "", "assisted recovery provider, optionally provider:model, or fixture for a recorded transcript labelled not live (default: the decider in .local/model-profile.json, else gemini)")
			fs.StringVar(&o.assistModel, "assist-model", "", "assisted recovery model")
			fs.StringVar(&o.assistBaseURL, "assist-base-url", "", "assisted recovery endpoint, https or loopback http")
			fs.StringVar(&o.assistFixture, "assist-fixture", "", "recorded tool transcript for --assist-provider fixture (default: the bundled one)")
			fs.BoolVar(&o.unattended, "unattended", false, "refuse draft/revoked catalog capabilities")
			fs.StringVar(&o.tier, "tier", "", "run only this execution tier (default: the declared tiers, best first)")
			addRunWatchFlags(fs, &o.runWatchFlags)
			return o
		},
		run: runReplay,
	},
	{
		name:    "run",
		tokens:  []string{"run"},
		group:   groupWorkflow,
		summary: "Run a task by replaying a matching capability, or discover it if none matches",
		usage:   "jarvis run [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &taskRunFlags{}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			addTargetFlags(fs, &o.targetFlags)
			fs.StringVar(&o.task, "task", "", "task intent description to route and execute")
			fs.StringVar(&o.inputs, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")
			fs.StringVar(&o.contract, "contract", "", "independent acceptance contract (known for the bundled bank scenarios; required for any other capability)")
			fs.StringVar(&o.capability, "capability", "", "run this capability artifact instead of matching --task")
			fs.StringVar(&o.tier, "tier", "", "with --capability or --capability-id: run only this execution tier (default: the declared tiers, best first)")
			fs.BoolVar(&o.allowDiscovery, "allow-discovery", false, "with --capability and --task: discover the task if a read-only capability fails in every tier")
			fs.StringVar(&o.capabilityID, "capability-id", "", "exact capability ID confirmation (required for mutating capabilities)")
			fs.StringVar(&o.fault, "fault", "none", "seeded bank fault")
			fs.StringVar(&o.variant, "variant", "none", "bank UI variant (none|renamed-controls)")
			fs.BoolVar(&o.assisted, "assisted", false, "enable one explicitly requested safe model recovery")
			fs.BoolVar(&o.unattended, "unattended", false, "run only a revision approved for unattended use, and never discover")
			fs.StringVar(&o.provider, "provider", "", "discovery planner provider when nothing matches, as for jarvis discover")
			fs.StringVar(&o.model, "model", "", "discovery planner model (default: the profile's, else the provider's)")
			fs.StringVar(&o.baseURL, "base-url", "", "discovery planner endpoint, https or loopback http")
			fs.StringVar(&o.fixture, "fixture", "", "path to the recorded transcript for --provider fixture or stream-fixture (default: bundled testdata)")
			fs.StringVar(&o.approvalToken, "approval-token", "", "path to a signed human promotion approval token JSON for a mutating capability, checked against .local/approvers.json; only a person at a terminal may use it")
			fs.Float64Var(&o.threshold, "threshold", 0.55, "minimum semantic similarity threshold (0..1]")
			addModeFlags(fs, &o.modeFlags, "how the task may act (default: a matching capability replays in drive, a discovery only plans in dry_run)")
			addRunWatchFlags(fs, &o.runWatchFlags)
			return o
		},
		run: runTask,
	},
	{
		name:    "drift",
		tokens:  []string{"drift"},
		group:   groupWorkflow,
		summary: "Check a capability for UI drift",
		usage:   "jarvis drift [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &driftFlags{}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			addTargetFlags(fs, &o.targetFlags)
			return o
		},
		run: runDrift,
	},
	{
		name:    "browser-check",
		tokens:  []string{"browser-check"},
		group:   groupWorkflow,
		summary: "Check a policy's DOM selectors against a page in headless Chromium",
		usage:   "jarvis browser-check --application ID --url URL [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &browserCheckFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.application, "application", "", "policy to check (policies/<id>.json)")
			fs.StringVar(&o.url, "url", "", "page to open; the policy must allow its origin and path")
			fs.StringVar(&o.chrome, "chrome", "", "Chromium binary (default: a system Chrome or Chromium)")
			return o
		},
		run: runBrowserCheck,
	},
	{
		name:    "trace replay",
		tokens:  []string{"trace", "replay"},
		group:   groupEvidence,
		summary: "Reconstruct workflow state from an offline trace",
		usage:   "jarvis trace replay [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &traceReplayFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			fs.StringVar(&o.inputs, "inputs", "scenarios/m1001.inputs.json", "typed input JSON")
			fs.StringVar(&o.trace, "trace", "", "offline trace.json or events.jsonl path")
			fs.BoolVar(&o.table, "table", false, "render an aligned per-action six-clock latency table from v2 journals")
			return o
		},
		run: runTraceReplay,
	},
	{
		name:    "verify",
		tokens:  []string{"verify"},
		group:   groupEvidence,
		summary: "Verify an evidence bundle against a contract",
		usage:   "jarvis verify [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &verifyFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.verifier, "verifier", "", "dcverify executable")
			fs.StringVar(&o.contract, "contract", "scenarios/balance-m1001.contract.json", "independent acceptance contract")
			fs.StringVar(&o.bundle, "bundle", "", "evidence bundle path")
			fs.StringVar(&o.runID, "run-id", "", "independently expected run ID")
			fs.StringVar(&o.sessionID, "session-id", "", "independently expected session ID")
			fs.Uint64Var(&o.epoch, "epoch", 1, "independent admission epoch")
			fs.StringVar(&o.contractSHA, "contract-sha256", "", "independently expected contract hash")
			fs.StringVar(&o.capabilitySHA, "capability-sha256", "", "independently expected capability hash")
			fs.StringVar(&o.verifierSHA, "verifier-sha256", "", "independently expected verifier binary SHA-256 (required unless --allow-unlocked is set)")
			fs.StringVar(&o.policySHA, "policy-sha256", "", "independently expected policy SHA-256 for held-out lock comparator")
			fs.StringVar(&o.artifactsRoot, "artifacts-root", "", "evidence artifacts root directory (defaults to bundle parent directory)")
			fs.BoolVar(&o.allowUnlocked, "allow-unlocked", false, "explicitly allow unlocked verification without --verifier-sha256 (local debugging only)")
			return o
		},
		run: runVerify,
	},
	{
		name:    "catalog",
		tokens:  []string{"catalog"},
		group:   groupWorkflow,
		summary: "List registered catalog capabilities",
		usage:   "jarvis catalog [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &catalogFlags{}
			addRootFlag(fs, &o.rootFlags)
			return o
		},
		run: runCatalog,
	},
	{
		name:    "catalog sign",
		tokens:  []string{"catalog", "sign"},
		group:   groupWorkflow,
		summary: "Sign an offline human promotion approval token for a capability",
		usage:   "jarvis catalog sign --capability PATH --key KEY_PATH [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &catalogSignFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.capability, "capability", "", "capability artifact to compile and sign")
			fs.StringVar(&o.key, "key", "", "path to Ed25519 private signing key file (0600, outside .local/)")
			fs.StringVar(&o.keyID, "key-id", "", "approver key ID (defaults to key fingerprint)")
			fs.DurationVar(&o.ttl, "ttl", 24*time.Hour, "approval token validity duration")
			fs.StringVar(&o.out, "out", "", "write signed approval token JSON to this file")
			return o
		},
		run: runCatalogSign,
	},
	{
		name:    "catalog promote",
		tokens:  []string{"catalog", "promote"},
		group:   groupWorkflow,
		summary: "Promote a registered capability revision for unattended replay",
		usage:   "jarvis catalog promote --id ID --revision REV [--approval-token FILE] [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &catalogPromoteFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.id, "id", "", "registered capability ID")
			fs.StringVar(&o.revision, "revision", "", "registered capability revision")
			fs.StringVar(&o.approvalToken, "approval-token", "", "path to signed human approval token JSON (required without a TTY)")
			fs.StringVar(&o.approvers, "approvers", "", "path to trusted approvers JSON (defaults to .local/approvers.json)")
			return o
		},
		run: runCatalogPromote,
	},
	{
		name:    "catalog history",
		tokens:  []string{"catalog", "history"},
		group:   groupWorkflow,
		summary: "Show promotion audit history for a catalog capability",
		usage:   "jarvis catalog history --id ID [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &catalogHistoryFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.id, "id", "", "registered capability ID")
			return o
		},
		run: runCatalogHistory,
	},
	{
		name:    "codegen",
		tokens:  []string{"codegen"},
		group:   groupWorkflow,
		summary: "Generate Go code from a capability artifact",
		usage:   "jarvis codegen [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &codegenFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			fs.StringVar(&o.out, "out", "", "output file")
			return o
		},
		run: runCodegen,
	},
	{
		name:    "memory export-overlay",
		tokens:  []string{"memory", "export-overlay"},
		group:   groupWorkflow,
		summary: "Export what verified runs learned as a tenant overlay to review",
		usage:   "jarvis memory export-overlay --capability PATH --tenant TENANT [--out FILE]",
		flags: func(fs *flag.FlagSet) any {
			o := &memoryExportOverlayFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.capability, "capability", "examples/balance.json", "capability artifact")
			fs.StringVar(&o.tenant, "tenant", "north", "registered profile name from profiles/<tenant>.json")
			fs.StringVar(&o.out, "out", "", "write validated overlay JSON to this file (default stdout)")
			return o
		},
		run: runMemoryExportOverlay,
	},
	{
		name:        "serve",
		tokens:      []string{"serve"},
		group:       groupHost,
		summary:     "Run the JSON-RPC host plane on stdio or a persistent Unix socket",
		usage:       "jarvis serve [--listen PATH [--idle-exit D]] [--mcp-listen 127.0.0.1:PORT] [flags]",
		serveLogged: true,
		flags: func(fs *flag.FlagSet) any {
			o := &serveFlags{idleExit: defaultServeIdleExit}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.BoolVar(&o.qualifyBridge, "qualify-bridge", false, "expose loopback-only (127.0.0.1) qualification operator endpoint with a per-session random bearer token")
			fs.StringVar(&o.listen, "listen", "", "serve agents on this absolute Unix socket `path` instead of stdio, admitting only what the agent gate admits (0600 socket, peer UID checked)")
			fs.Var(optionalDurationFlag{value: &o.idleExit, set: &o.idleExitSet}, "idle-exit", "with --listen: exit after this `duration` with no client and no active run or job (default 5m)")
			fs.StringVar(&o.mcpListen, "mcp-listen", "", "also serve MCP over HTTP and WebSocket on `127.0.0.1:PORT`, behind a per-launch bearer token")
			fs.StringVar(&o.mcpTokenFile, "mcp-token-file", "", "with --mcp-listen: absolute `path` for the 0600 bearer token file (default: mcp-PORT.token in the private state directory)")
			return o
		},
		run: runServe,
	},
	{
		name:    "mcp",
		tokens:  []string{"mcp"},
		group:   groupHost,
		summary: "Serve Jarvis operations to an MCP client, on stdio or loopback HTTP",
		usage:   "jarvis mcp [--http 127.0.0.1:PORT] [--socket PATH] [--root DIR] [--yolo] [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &mcpFlags{idleExit: defaultServeIdleExit}
			addRootFlag(fs, &o.rootFlags)
			addHostBinaryFlags(fs, &o.hostBinaryFlags)
			fs.StringVar(&o.socket, "socket", "", "agent socket `path` of the jarvis serve host (default: one per user, root and mode; also JARVIS_MCP_SOCKET)")
			fs.DurationVar(&o.idleExit, "idle-exit", defaultServeIdleExit, "--idle-exit `duration` for a host this command has to start")
			fs.BoolVar(&o.yolo, "yolo", false, "agent yolo mode (also JARVIS_AGENT_MODE=yolo): admit human-only ops except jarvis.inputs.get")
			fs.StringVar(&o.http, "http", "", "serve HTTP and WebSocket on `127.0.0.1:PORT` behind a per-launch bearer token, instead of stdio")
			fs.StringVar(&o.tokenFile, "token-file", "", "with --http: absolute `path` for the 0600 bearer token file (default: mcp-PORT.token in the private state directory)")
			return o
		},
		run: runMCP,
	},
	{
		name:    "gusset-check",
		tokens:  []string{"gusset-check"},
		group:   groupEvidence,
		summary: "Run the linked Gusset Go-Rust FFI runtime self-test",
		usage:   "jarvis gusset-check",
		run:     runGussetCheck,
	},
	{
		name:              "ops",
		tokens:            []string{"ops"},
		group:             groupHost,
		summary:           "List host-plane operations and their agent classes",
		usage:             "jarvis ops [--root DIR] [--timeout D] [--yolo]",
		handlesPositional: true,
		flags: func(fs *flag.FlagSet) any {
			o := &opsFlags{}
			addAgentBaseFlags(fs, &o.agentBaseFlags)
			return o
		},
		run: runOps,
	},
	{
		name:                 "call",
		tokens:               []string{"call"},
		group:                groupHost,
		summary:              "Invoke one host-plane operation over stdio",
		usage:                "jarvis call OP [--params JSON|@FILE|-] [--root DIR] [--timeout D] [--yolo]",
		allowAfterPositional: true,
		handlesPositional:    true,
		flags: func(fs *flag.FlagSet) any {
			o := &callFlags{}
			addAgentBaseFlags(fs, &o.agentBaseFlags)
			fs.StringVar(&o.params, "params", "", "operation params as inline JSON, @FILE, or - for stdin (default {})")
			return o
		},
		run: runCall,
	},
	{
		name:    "logs",
		tokens:  []string{"logs"},
		group:   groupEvidence,
		summary: "Inspect durable logs written by jarvis serve",
		usage:   "jarvis logs [--path] [--tail N] [--json]",
		notes:   logsNotes,
		flags: func(fs *flag.FlagSet) any {
			o := &logsFlags{}
			fs.BoolVar(&o.pathOnly, "path", false, "print only the log directory")
			fs.IntVar(&o.tail, "tail", 0, "print the last N lines (newest archive + live file)")
			fs.BoolVar(&o.asJSON, "json", false, "one JSON object on stdout")
			return o
		},
		run: runLogs,
	},
	{
		name:    "voice",
		tokens:  []string{"voice"},
		group:   groupWorkflow,
		summary: "Transcribe audio with a local STT server, or stream it to Gemini Live (opt-in)",
		usage:   "jarvis voice [--mode stt|live] [flags]",
		flags: func(fs *flag.FlagSet) any {
			o := &voiceFlags{}
			addRootFlag(fs, &o.rootFlags)
			fs.StringVar(&o.mode, "mode", "stt", "voice mode: stt (local transcription) or live (streams audio to Gemini Live or local VAD+STT+llmrouter; prints transcripts, plays nothing)")
			fs.BoolVar(&o.stream, "stream", false, "in stt mode, segment continuous PCM16LE audio locally with EnergyVAD and emit one JSON transcript per utterance")
			fs.StringVar(&o.liveProvider, "live-provider", "", "live voice provider: gemini (default) or local")
			fs.StringVar(&o.liveEndpoint, "live-endpoint", "", "Gemini Live WebSocket URL: Google's Live host over wss, or a literal loopback address")
			fs.StringVar(&o.liveModel, "live-model", "", "live model name (Gemini Live model, or llmrouter model for --live-provider local)")
			fs.StringVar(&o.provider, "provider", "", "llmrouter provider for --live-provider local (e.g. ollama, anthropic, openai, local)")
			fs.StringVar(&o.baseURL, "base-url", "", "llmrouter endpoint override for --live-provider local")
			fs.StringVar(&o.resumeHandle, "resume-handle", "", "Gemini Live session resumption handle")
			fs.StringVar(&o.sttURL, "stt-url", "", "keyless loopback OpenAI-compatible STT URL (127.0.0.1 or ::1 only)")
			fs.StringVar(&o.sttModel, "stt-model", "whisper-1", "STT model name for loopback server")
			fs.StringVar(&o.sttWorker, "stt-worker", "", "external local speech worker executable (length-prefixed framing)")
			fs.StringVar(&o.audioIn, "audio-in", "", "mono PCM16LE audio file path or - for stdin")
			fs.IntVar(&o.sampleRate, "sample-rate", 16000, "input PCM16LE sample rate in Hz")
			fs.DurationVar(&o.timeout, "timeout", 60*time.Second, "overall timeout; a live session ends after this long")
			return o
		},
		run: runVoice,
	},
}

func findCommandByName(name string) *commandSpec {
	for _, spec := range commandRegistry {
		if spec.name == name {
			return spec
		}
	}
	return nil
}

func commandNamesList() string {
	names := make([]string, 0, len(commandRegistry))
	for _, spec := range commandRegistry {
		names = append(names, spec.name)
	}
	return strings.Join(names, ", ")
}

func lookupCommand(args []string) (*commandSpec, []string, error) {
	if len(args) == 0 {
		return nil, nil, &exitError{code: exitUsage, err: fmt.Errorf("commands: %s", commandNamesList())}
	}
	if args[0] == "trace" {
		if len(args) < 2 || args[1] != "replay" {
			return nil, nil, &exitError{code: exitUsage, err: errors.New("use trace replay")}
		}
		return findCommandByName("trace replay"), args[2:], nil
	}
	if len(args) >= 2 {
		for _, spec := range commandRegistry {
			if len(spec.tokens) == 2 && spec.tokens[0] == args[0] && spec.tokens[1] == args[1] {
				return spec, args[2:], nil
			}
		}
	}
	for _, spec := range commandRegistry {
		if len(spec.tokens) == 1 && spec.tokens[0] == args[0] {
			return spec, args[1:], nil
		}
	}
	return nil, nil, &exitError{code: exitUsage, err: fmt.Errorf("unknown command %q", args[0])}
}

func buildFlagSet(spec *commandSpec) (*flag.FlagSet, any) {
	fs := flag.NewFlagSet("jarvis "+spec.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts any
	if spec.flags != nil {
		opts = spec.flags(fs)
	}
	return fs, opts
}

// parseCommandFlags parses args against spec's scoped FlagSet.
// flag.ErrHelp prints scoped usage to stderr and returns helpRequested=true with err=nil.
// Any flag parse error is wrapped in exitError{code: exitUsage}.
func parseCommandFlags(spec *commandSpec, args []string, stderr io.Writer) (opts any, positional []string, helpRequested bool, err error) {
	fs, opts := buildFlagSet(spec)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, nil, true, writeCommandHelp(stderr, spec, fs)
		}
		return nil, nil, false, &exitError{code: exitUsage, err: err}
	}
	rest := fs.Args()
	if spec.allowAfterPositional && len(rest) > 0 {
		first := rest[0]
		if err := fs.Parse(rest[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, nil, true, writeCommandHelp(stderr, spec, fs)
			}
			return nil, nil, false, &exitError{code: exitUsage, err: err}
		}
		rest = append([]string{first}, fs.Args()...)
	}
	if !spec.handlesPositional && len(rest) != 0 {
		return nil, nil, false, &exitError{code: exitUsage, err: errors.New("unexpected positional arguments")}
	}
	return opts, rest, false, nil
}

func writeTopLevelHelp(w io.Writer) error {
	var b strings.Builder
	b.WriteString("Usage:\n")
	b.WriteString("  jarvis <command> [flags]\n")
	b.WriteString("  jarvis help [command]\n")
	for _, group := range commandGroupOrder {
		b.WriteString("\n")
		b.WriteString(string(group))
		b.WriteString(":\n")
		for _, spec := range commandRegistry {
			if spec.group != group {
				continue
			}
			fmt.Fprintf(&b, "  %-18s%s\n", spec.name, spec.summary)
		}
	}
	b.WriteString("\nRun 'jarvis help <command>' or 'jarvis <command> --help' for command-specific flags.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func writeCommandHelp(w io.Writer, spec *commandSpec, fs *flag.FlagSet) error {
	var b strings.Builder
	fmt.Fprintf(&b, "jarvis %s: %s\n\nUsage:\n  %s\n", spec.name, spec.summary, spec.usage)
	hasFlags := false
	fs.VisitAll(func(*flag.Flag) { hasFlags = true })
	if hasFlags {
		b.WriteString("\nFlags:\n")
		fs.SetOutput(&b)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	if spec.notes != "" {
		b.WriteString("\n")
		b.WriteString(spec.notes)
		if !strings.HasSuffix(spec.notes, "\n") {
			b.WriteString("\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func runHelp(topics []string, stderr io.Writer) error {
	if len(topics) == 0 {
		return writeTopLevelHelp(stderr)
	}
	spec, rest, err := lookupCommand(topics)
	if err != nil {
		return &exitError{code: exitUsage, err: fmt.Errorf("unknown help topic %q", strings.Join(topics, " "))}
	}
	if len(rest) != 0 {
		return &exitError{code: exitUsage, err: fmt.Errorf("unknown help topic %q", strings.Join(topics, " "))}
	}
	fs, _ := buildFlagSet(spec)
	return writeCommandHelp(stderr, spec, fs)
}

func runArgs(args []string, stdin io.Reader, stdout, stderr io.Writer) (err error) {
	if len(args) == 0 {
		return &exitError{code: exitUsage, err: fmt.Errorf("commands: %s", commandNamesList())}
	}
	if args[0] == "-h" || args[0] == "--help" {
		return writeTopLevelHelp(stderr)
	}
	if args[0] == "help" {
		return runHelp(args[1:], stderr)
	}

	spec, cmdArgs, err := lookupCommand(args)
	if err != nil {
		return err
	}

	opts, positional, helpRequested, parseErr := parseCommandFlags(spec, cmdArgs, stderr)
	if helpRequested {
		return parseErr
	}

	// serve is the one background mode: log it from before app.New (including
	// real flag/usage errors), while skipping the log when help was requested.
	if spec.serveLogged {
		finish := startServeLog(cmdArgs)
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

	if parseErr != nil {
		return parseErr
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return spec.run(ctx, opts, positional, stdin, stdout, stderr)
}
