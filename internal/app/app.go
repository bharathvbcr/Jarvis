package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Jarvis/internal/childenv"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Jarvis/internal/procexit"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

type Config struct {
	Root, Broker, Verifier, Bank string
	// VerifierSHA256 optionally pins the expected lowercase hex SHA-256 digest
	// of the dcverify binary. When empty, New computes and pins the digest of
	// Verifier at startup if it exists as a regular file.
	VerifierSHA256 string
	// Operator is empty for a person or OperatorAgent for an agent in yolo
	// mode. It marks every run this App starts; see operator.go.
	Operator string
	// ModelProfile optionally overrides the workspace .local/model-profile.json
	// configuration. When nil, App loads .local/model-profile.json or falls back
	// to DefaultModelProfile().
	ModelProfile *ModelProfile
}

// maxRetainedRuns bounds the runs a host remembers. A new run evicts the
// finished one nobody asked about for longest, never one still going.
const maxRetainedRuns = 512

type App struct {
	jobs           jobRegistry
	cfg            Config
	verifierSHA256 string
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	inputsMu       sync.Mutex
	memoryMu       sync.Mutex
	memory         *memory.Store
	memoryClosed   bool
	active         string
	runs           map[string]*runEntry
	sessions       map[string]*interactiveSession
	client         *computer.Client
	credentials    *credentials.Resolver
	modelProfile   ModelProfile
	rejectedKeys   authLatch
	assistProvider func() llm.Provider
	adapters       map[string]TargetAdapter
	defaultAdapter TargetAdapter
	assistDecider  func() *DeciderRouter
	taskMemory     *TaskMemoryStore
	hints          *HintStore
	distillWG      sync.WaitGroup
	distillErrs    []error    // guarded by mu
	stabilityMu    sync.Mutex // serializes read-fold-write of stability
	publishMu      sync.Mutex // serializes revision allocation
	tasks          taskRegistry
	background     backgroundWork
	// The two hooks stand in for a real run in tests.
	routerReplayHook      func(context.Context, StartRequest) (RunView, error)
	routerDiscoveryHook   func(context.Context, DiscoveryRequest) (RunView, error)
	onQualificationNeeded func(catalog.Entry)
	voice                 voiceState
	instantRepeat         instant.RepeatState // the last scroll of the fast path, for "again"
	humanActs             atomic.Uint64
	approvalGate          InsertApprovalGate
	inputInjector         InputInjector
	// uiReplayHook stands in for a tier that uses the application, in tests.
	uiReplayHook func(*runEntry, *workflow.Program) error
	// browserAdapterFactory optionally replaces CDPBrowserAdapter construction in tests.
	browserAdapterFactory func(context.Context, BrowserTransportKind, StartRequest) (BrowserDOMAdapter, error)
}
type StartRequest struct {
	CapabilityPath string                    `json:"capability_path"`
	ContractPath   string                    `json:"contract_path"`
	Tenant         string                    `json:"tenant"`
	Inputs         map[string]workflow.Value `json:"inputs"`
	PID            uint32                    `json:"pid,omitempty"`
	Fault          string                    `json:"fault,omitempty"`
	Variant        string                    `json:"variant,omitempty"`
	Assisted       bool                      `json:"assisted,omitempty"`
	// AssistProvider, AssistModel and AssistBaseURL replace the profile's
	// decider for this run. Assisted is required with them.
	AssistProvider string `json:"assist_provider,omitempty"`
	AssistModel    string `json:"assist_model,omitempty"`
	AssistBaseURL  string `json:"assist_base_url,omitempty"`
	// AssistFixture is the recorded transcript for assist_provider fixture.
	AssistFixture string `json:"assist_fixture,omitempty"`
	// Mode says how the run may act: drive (the default), background, dry_run
	// or guide. The last two send no input and run no command, script or request.
	Mode      computer.SessionMode `json:"mode,omitempty"`
	TimeoutMS int64                `json:"timeout_ms,omitempty"`
	// Tier runs only this execution tier of the capability. Empty tries them
	// best first by what earlier runs recorded.
	Tier string `json:"tier,omitempty"`
	// BrowserURL, BrowserMode, BrowserDebugURL, and ChromeBinary configure
	// browser-targeted DOM/CDP runs when the reviewed policy declares AllowedOrigins.
	BrowserURL      string             `json:"browser_url,omitempty"`
	BrowserMode     BrowserSessionMode `json:"browser_mode,omitempty"`
	BrowserDebugURL string             `json:"browser_debug_url,omitempty"`
	ChromeBinary    string             `json:"chrome_binary,omitempty"`
}
type AssistanceReadiness struct {
	Eligible        bool     `json:"eligible"`
	Running         bool     `json:"running"`
	Used            bool     `json:"used"`
	EligibleTargets []string `json:"eligible_targets"`
	BlockingReasons []string `json:"blocking_reasons"`
}

// TimelineFacetOption pairs a canonical wire token with its backend-owned
// plain-language operator label and occurrence count across the full run.
type TimelineFacetOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

// TimelineFacets exposes available canonical filter options across a run's
// records so UI clients do not hardcode wire-to-label mappings.
type TimelineFacets struct {
	Kinds  []TimelineFacetOption `json:"kinds,omitempty"`
	Stages []TimelineFacetOption `json:"stages,omitempty"`
	Actors []TimelineFacetOption `json:"actors,omitempty"`
}

// RecordFrameLink carries the nearest preceding and following observation IDs
// across the full run for a record in RunView.Records. RunView.MarshalJSON
// merges these additive optional fields onto each serialized record object.
type RecordFrameLink struct {
	BeforeObservationID string `json:"before_observation_id,omitempty"`
	AfterObservationID  string `json:"after_observation_id,omitempty"`
}

// RunTimings records monotonic millisecond durations for each lifecycle phase
// of a run. Every field is an exported value type so ownedCopy copies RunView
// with no hidden references.
type RunTimings struct {
	StartupMillis      int64 `json:"startup_ms"`
	WorkflowMillis     int64 `json:"workflow_ms"`
	ObservationMillis  int64 `json:"observation_ms"`
	ResolutionMillis   int64 `json:"resolution_ms"`
	DispatchMillis     int64 `json:"dispatch_ms"`
	VerificationMillis int64 `json:"verification_ms"`
	TeardownMillis     int64 `json:"teardown_ms"`
}

type RunView struct {
	Admission       computer.AttachmentReadiness `json:"admission"`
	RunID           string                       `json:"run_id"`
	State           workflow.State               `json:"state"`
	PendingActionID string                       `json:"pending_action_id"`
	// PendingDetail is StepDetail of the step that waits for approval.
	PendingDetail       []string                       `json:"pending_detail,omitempty"`
	ProgramGeneration   uint64                         `json:"program_generation"`
	Capability          workflow.Capability            `json:"capability"`
	EvidenceDir         string                         `json:"evidence_dir"`
	Finished            bool                           `json:"finished"`
	TimedOut            bool                           `json:"timed_out,omitempty"`
	Error               string                         `json:"error,omitempty"`
	Report              *evidence.Report               `json:"report,omitempty"`
	Observation         *computer.Observation          `json:"observation,omitempty"`
	Records             []computer.Record              `json:"records"`
	RecordLinks         []RecordFrameLink              `json:"-"`
	Facets              *TimelineFacets                `json:"facets,omitempty"`
	TotalRecords        int                            `json:"total_records"`
	MatchedRecords      int                            `json:"matched_records,omitempty"`
	Offset              int                            `json:"offset,omitempty"`
	Assistance          string                         `json:"assistance,omitempty"`
	Assisted            bool                           `json:"assisted"`
	AssistanceReadiness AssistanceReadiness            `json:"assistance_readiness"`
	Controller          string                         `json:"controller,omitempty"`
	Interventions       []computer.InterventionRequest `json:"interventions,omitempty"`
	// Operator is "agent" for a run an agent operated in yolo mode. Such a run
	// is never evidence of a human approval.
	Operator string `json:"operator,omitempty"`
	// Mode is how the run may act. A dry_run or guide run sent no input, so a
	// passing report on one says what the screen already showed, not that the
	// capability works.
	Mode              computer.SessionMode       `json:"mode,omitempty"`
	Reconciliation    *Reconciliation            `json:"reconciliation,omitempty"`
	Matching          *computer.MatchDiagnostics `json:"matching,omitempty"`
	DiscoveryProgress *DiscoveryProgress         `json:"discovery_progress,omitempty"`
	DoneProof         *DoneProofVerdict          `json:"done_proof,omitempty"`
	Timings           *RunTimings                `json:"timings,omitempty"`
	// LatencyMillis runs from admission to the finish, over every tier tried.
	LatencyMillis  int64  `json:"latency_millis,omitempty"`
	ExecutionTier  string `json:"execution_tier,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

type runRecordJSON struct {
	computer.Record
	BeforeObservationID string `json:"before_observation_id,omitempty"`
	AfterObservationID  string `json:"after_observation_id,omitempty"`
}

// MarshalJSON merges RecordLinks into each serialized record object as additive
// optional before_observation_id and after_observation_id fields.
func (v RunView) MarshalJSON() ([]byte, error) {
	type runViewAlias RunView
	out := struct {
		runViewAlias
		Records []runRecordJSON `json:"records"`
	}{
		runViewAlias: runViewAlias(v),
	}
	if v.Records != nil {
		out.Records = make([]runRecordJSON, len(v.Records))
		for i, rec := range v.Records {
			item := runRecordJSON{Record: rec}
			if i < len(v.RecordLinks) {
				item.BeforeObservationID = v.RecordLinks[i].BeforeObservationID
				item.AfterObservationID = v.RecordLinks[i].AfterObservationID
			}
			out.Records[i] = item
		}
	}
	return json.Marshal(out)
}

// UnmarshalJSON decodes RunView and preserves any per-record before/after
// observation links in RecordLinks.
func (v *RunView) UnmarshalJSON(data []byte) error {
	type runViewAlias RunView
	var aux struct {
		runViewAlias
		Records []runRecordJSON `json:"records"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*v = RunView(aux.runViewAlias)
	if aux.Records != nil {
		v.Records = make([]computer.Record, len(aux.Records))
		hasLinks := false
		links := make([]RecordFrameLink, len(aux.Records))
		for i, item := range aux.Records {
			v.Records[i] = item.Record
			if item.BeforeObservationID != "" || item.AfterObservationID != "" {
				hasLinks = true
				links[i] = RecordFrameLink{
					BeforeObservationID: item.BeforeObservationID,
					AfterObservationID:  item.AfterObservationID,
				}
			}
		}
		if hasLinks {
			v.RecordLinks = links
		}
	}
	return nil
}

// DiscoveryUsage holds cumulative token counts observed during discovery.
type DiscoveryUsage struct {
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int     `json:"reasoning_tokens,omitempty"`
	CacheHitRate     float64 `json:"cache_hit_rate,omitempty"`
}

// DiscoveryBudgetSummary summarizes campaign ledger spend against the soft cap.
type DiscoveryBudgetSummary struct {
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	InFlightNanoUSD  int64  `json:"in_flight_nano_usd"`
	SoftCapNanoUSD   int64  `json:"soft_cap_nano_usd"`
	RemainingNanoUSD int64  `json:"remaining_nano_usd"`
	CommittedUSD     string `json:"committed_usd,omitempty"`
	RemainingUSD     string `json:"remaining_usd,omitempty"`
}

// DiscoveryClockSummary aggregates live six-clock latency telemetry for a discovery run.
// Every field is an exported value type so ownedCopy copies RunView with no hidden references.
type DiscoveryClockSummary struct {
	Samples       int                   `json:"samples"`
	Last          computer.ActionTiming `json:"last"`
	ObservationMS int64                 `json:"observation_ms"`
	TransportMS   int64                 `json:"transport_ms"`
	InferenceMS   int64                 `json:"inference_ms"`
	DispatchMS    int64                 `json:"dispatch_ms"`
	AppResponseMS int64                 `json:"app_response_ms"`
	FeedbackMS    int64                 `json:"feedback_ms"`
	TotalMS       int64                 `json:"total_ms"`
}

func (s *DiscoveryClockSummary) add(t computer.ActionTiming) {
	s.Samples++
	s.Last = t
	s.ObservationMS += t.ObservationMS
	s.TransportMS += t.TransportMS
	s.InferenceMS += t.InferenceMS
	s.DispatchMS += t.DispatchMS
	s.AppResponseMS += t.AppResponseMS
	s.FeedbackMS += t.FeedbackMS
	s.TotalMS += t.TotalMS
}

// DiscoveryProgress reports live telemetry for an active or completed discovery run.
// Every field is an exported value type so ownedCopy copies RunView with no hidden references.
type DiscoveryProgress struct {
	Mode           computer.SessionMode   `json:"mode,omitempty"`
	ModelSteps     int                    `json:"model_steps"`
	MaxModelSteps  int                    `json:"max_model_steps"`
	DesktopActions int                    `json:"desktop_actions"`
	MaxActions     int                    `json:"max_actions"`
	ActiveTool     string                 `json:"active_tool,omitempty"`
	LastTool       string                 `json:"last_tool,omitempty"`
	LastToolStatus string                 `json:"last_tool_status,omitempty"`
	Usage          DiscoveryUsage         `json:"usage"`
	ElapsedMS      int64                  `json:"elapsed_ms"`
	Clocks         DiscoveryClockSummary  `json:"clocks"`
	Budget         DiscoveryBudgetSummary `json:"budget"`
	// LastVerifiedAtMS is when the latest screen was last known to be current,
	// and LastChangedRect what changed in it (x, y, width, height; empty when
	// nothing did). A broker without screen.delta reports only the first.
	LastVerifiedAtMS uint64   `json:"last_verified_at_ms,omitempty"`
	LastChangedRect  []uint32 `json:"last_changed_rect,omitempty"`
}

// recordSnapshot is an immutable copy-on-write snapshot of a run's append-only
// record history together with precomputed observation links and timeline
// facets. Once stored in runEntry.recordSnap, its published slice prefixes,
// facets, and maps are never mutated in place.
type recordSnapshot struct {
	records     []computer.Record
	links       []RecordFrameLink
	facets      *TimelineFacets
	lastObsID   string
	lastObsIdx  int
	kindCounts  map[string]int
	stageCounts map[string]int
	actorCounts map[string]int
}

type runEntry struct {
	mu          sync.Mutex
	startedAt   time.Time
	timeout     time.Duration
	operator    string
	application string
	tenant      string
	program     *workflow.Program
	privacy     computer.PrivacyPolicy
	view        RunView
	recordSnap  atomic.Pointer[recordSnapshot]
	run         *computer.Run
	// liveSource replaces run as the source of the live part of the view. It is
	// nil in production; tests set it to a source whose values are deliberately
	// shared, to prove Get hands out copies whatever the run returns.
	liveSource        liveSource
	cancel            context.CancelFunc
	session           computer.Session
	expected          evidence.Request
	lock              evidence.HeldOutLock
	done              chan struct{}
	assisted          bool
	assistOptions     AssistOptions
	assistanceRunning bool
	assistanceUsed    bool
	assistCancel      context.CancelFunc
	frameIndex        map[string]string
	frameIndexScanned bool
	// earlierTiers are the tiers that ran before this one, latest first. The view
	// keeps their records, and each has its frames in a directory of its own.
	earlierTiers []*runEntry
	policy       *PolicyDocument // the reviewed policy of a replay
	learning     runLearning
	lastUsed     time.Time // guarded by App.mu
}

func New(ctx context.Context, cfg Config) (*App, error) {
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	cfg.Root = root
	if err := validOperator(cfg.Operator); err != nil {
		return nil, err
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	if cfg.Broker == "" {
		cfg.Broker = filepath.Join(root, "build", "manvi-desktop"+suffix)
	}
	if cfg.Verifier == "" {
		cfg.Verifier = filepath.Join(root, "build", "dcverify"+suffix)
	}
	// The bank is optional: only launching one needs the binary, so an
	// inputs-only host starts without it and doctor reports it missing.
	if cfg.Bank == "" {
		cfg.Bank = filepath.Join(root, "build", "jarvis-bank"+suffix)
	}
	verifierSHA := cfg.VerifierSHA256
	if verifierSHA != "" {
		if !isLowerHex64(verifierSHA) {
			return nil, errors.New("verifier_sha256 must be 64-character lowercase hex SHA-256")
		}
	} else {
		sum, err := hashRegularFile(cfg.Verifier, 64<<20)
		if err == nil {
			verifierSHA = sum
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("hash verifier binary: %w", err)
		}
	}
	var profile ModelProfile
	if cfg.ModelProfile != nil {
		profile, err = cfg.ModelProfile.NormalizeAndValidate()
		if err != nil {
			return nil, err
		}
	} else {
		profile, err = LoadModelProfile(root)
		if err != nil {
			return nil, err
		}
	}
	childenv.Withhold(profile.keyEnvs()...)
	resolver := credentials.NewResolver()
	llmrouter.RegisterCredentials(resolver)
	ctx, cancel := context.WithCancel(ctx)
	return &App{
		cfg:            cfg,
		verifierSHA256: verifierSHA,
		ctx:            ctx,
		cancel:         cancel,
		runs:           map[string]*runEntry{},
		credentials:    resolver,
		modelProfile:   profile,
		taskMemory:     newTaskMemoryStore(root),
		hints:          NewHintStore(root),
		adapters: map[string]TargetAdapter{
			BankApplication:        &BankAdapter{},
			VaniDesktopApplication: &VaniDesktopAdapter{},
		},
		defaultAdapter: &DesktopAdapter{},
	}, nil
}

// ModelProfile returns the active workspace planner/decider ModelProfile.
func (a *App) ModelProfile() ModelProfile {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.modelProfile
}

// SetModelProfile validates, persists, and activates a new workspace ModelProfile.
func (a *App) SetModelProfile(p ModelProfile) error {
	saved, err := SaveModelProfile(a.cfg.Root, p)
	if err != nil {
		return err
	}
	childenv.Withhold(saved.keyEnvs()...)
	a.mu.Lock()
	a.modelProfile = saved
	a.mu.Unlock()
	a.rejectedKeys.clear()
	return nil
}
func (a *App) Close() error {
	a.cancel()
	a.StopVoice()
	// ScheduleDistillation checks the context and joins the group under a.mu, so
	// after this empty section no distillation can join while Close waits.
	a.mu.Lock()
	a.mu.Unlock()
	a.distillWG.Wait()
	a.mu.Lock()
	c := a.client
	pending := make([]*runEntry, 0, len(a.runs))
	blind := make([]*runEntry, 0)
	unfinished := 0
	for _, e := range a.runs {
		if e == nil {
			unfinished++
			continue
		}
		if e.done == nil {
			blind = append(blind, e)
			continue
		}
		select {
		case <-e.done:
		default:
			pending = append(pending, e)
		}
	}
	a.mu.Unlock()
	for _, e := range blind {
		e.mu.Lock()
		finished := e.view.Finished
		e.mu.Unlock()
		if !finished {
			unfinished++
		}
	}
	if len(pending) > 0 {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
	wait:
		for i, e := range pending {
			select {
			case <-e.done:
			case <-timer.C:
				unfinished++
				for _, rest := range pending[i+1:] {
					select {
					case <-rest.done:
					default:
						unfinished++
					}
				}
				break wait
			}
		}
	}
	var err error
	if unfinished > 0 {
		err = fmt.Errorf("close left %d run(s) without a finished exit", unfinished)
	}
	if c != nil {
		err = errors.Join(err, procexit.WithoutLateKill(c.Close()))
	}
	if !a.background.close(5 * time.Second) {
		err = errors.Join(err, errors.New("close left background work unfinished"))
	}
	err = errors.Join(err, a.closeMemoryStore())
	return err
}
func (a *App) Root() string { return a.cfg.Root }

// ActiveCount reports the number of active (unfinished) runs, running
// background jobs and tasks, and a live voice session, used by `jarvis serve --listen` to keep the Unix-socket
// daemon alive while work is in flight.
func (a *App) ActiveCount() int {
	a.mu.Lock()
	entries := make([]*runEntry, 0, len(a.runs))
	for _, e := range a.runs {
		entries = append(entries, e)
	}
	a.mu.Unlock()
	active := 0
	for _, e := range entries {
		if e == nil {
			continue
		}
		e.mu.Lock()
		finished := e.view.Finished
		e.mu.Unlock()
		if !finished {
			active++
		}
	}
	return active + a.jobs.activeCount() + a.tasks.activeCount() + a.voice.activeCount()
}
func (a *App) Catalog() catalog.Store {
	return catalog.Store{Root: filepath.Join(a.cfg.Root, ".local", "catalog")}
}
func (a *App) resolve(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(a.cfg.Root, path)
}
func (a *App) Compile(path string) (*workflow.Program, error) {
	raw, err := readBounded(a.resolve(path), workflow.MaxArtifactBytes)
	if err != nil {
		return nil, err
	}
	return workflow.Compile(raw)
}
func (a *App) broker() (*computer.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.ctx.Err(); err != nil {
		return nil, err
	}
	if a.client != nil {
		return a.client, nil
	}
	c, err := computer.Start(a.ctx, a.cfg.Broker)
	if err != nil {
		return nil, err
	}
	a.client = c
	return c, nil
}

// admitGate, when set, runs after validation and before the admission lock.
// Tests cancel the app in that window. Production leaves it nil, and it must
// not run while a.mu is held.
var admitGate func()

func identifier() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type runAdmission struct {
	phase             workflow.Phase
	timeout           time.Duration
	operator          string
	program           *workflow.Program
	assisted          bool
	assistOptions     AssistOptions
	programGeneration uint64
	inputs            map[string]workflow.Value
	mode              computer.SessionMode
	// headless admits a run beside whichever owns the interactive desktop.
	headless      bool
	executionTier string
}

func (a *App) admitRun(spec runAdmission) (context.Context, *runEntry, map[string]workflow.Value, error) {
	id, err := identifier()
	if err != nil {
		return nil, nil, nil, err
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if spec.timeout > 0 {
		ctx, cancel = context.WithTimeout(a.ctx, spec.timeout)
	} else {
		ctx, cancel = context.WithCancel(a.ctx)
	}
	op := spec.operator
	if op == "" {
		op = a.cfg.Operator
	}
	view := RunView{
		RunID:             id,
		State:             workflow.State{Phase: spec.phase},
		ProgramGeneration: spec.programGeneration,
		EvidenceDir:       filepath.Join(a.cfg.Root, "evidence", "private", id),
		Records:           []computer.Record{},
		Operator:          op,
		Mode:              spec.mode,
		ExecutionTier:     spec.executionTier,
	}
	if spec.program != nil {
		view.Capability = spec.program.Capability()
	}
	entry := &runEntry{
		startedAt:     time.Now().UTC(),
		timeout:       spec.timeout,
		operator:      op,
		program:       spec.program,
		cancel:        cancel,
		done:          make(chan struct{}),
		assisted:      spec.assisted,
		assistOptions: spec.assistOptions,
		view:          view,
	}
	inputs := make(map[string]workflow.Value, len(spec.inputs))
	for k, v := range spec.inputs {
		inputs[k] = v
	}
	if admitGate != nil {
		admitGate()
	}
	a.mu.Lock()
	if err := a.ctx.Err(); err != nil {
		a.mu.Unlock()
		cancel()
		return nil, nil, nil, err
	}
	if a.active != "" && !spec.headless {
		owner := a.active
		a.mu.Unlock()
		cancel()
		return nil, nil, nil, errors.New("interactive desktop already owned by run " + owner)
	}
	if len(a.runs) >= maxRetainedRuns && !a.evictFinishedRun() {
		a.mu.Unlock()
		cancel()
		return nil, nil, nil, fmt.Errorf("%d active runs in flight; wait for a run to finish before admitting another", maxRetainedRuns)
	}
	if !spec.headless {
		a.active = id
	}
	entry.lastUsed = time.Now()
	a.runs[id] = entry
	a.mu.Unlock()
	return ctx, entry, inputs, nil
}

func (a *App) finishRun(e *runEntry, finalize func(*runEntry)) {
	if e.cancel != nil {
		e.cancel()
	}
	a.mu.Lock()
	if a.active == e.view.RunID {
		a.active = ""
	}
	a.mu.Unlock()
	e.mu.Lock()
	if finalize != nil {
		finalize(e)
	}
	if !e.startedAt.IsZero() {
		e.view.LatencyMillis = max(time.Since(e.startedAt).Milliseconds(), 0)
	}
	e.view.Finished = true
	e.mu.Unlock()
	close(e.done)
}

// MaxRunTimeout is the longest timeout_ms / --timeout a replay run may request.
const MaxRunTimeout = 24 * time.Hour

// validateTimeoutMS converts a requested timeout to a duration. 0 means "use
// the default" and is always accepted; anything above max is rejected.
func validateTimeoutMS(ms int64, max time.Duration) (time.Duration, error) {
	if ms < 0 {
		return 0, errors.New("timeout_ms must be non-negative")
	}
	if ms > math.MaxInt64/int64(time.Millisecond) || time.Duration(ms)*time.Millisecond > max {
		return 0, fmt.Errorf("timeout_ms exceeds maximum of %s", max)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func timeoutFailure(timeout time.Duration, failure error) error {
	if failure != nil && errors.Is(failure, context.DeadlineExceeded) {
		return failure
	}
	var base error
	if timeout > 0 {
		base = fmt.Errorf("run timed out after %s: %w", timeout, context.DeadlineExceeded)
	} else {
		base = fmt.Errorf("run timed out: %w", context.DeadlineExceeded)
	}
	if failure != nil {
		return fmt.Errorf("%w (%v)", base, failure)
	}
	return base
}

func (a *App) Start(req StartRequest) (string, error) {
	return a.StartWithOperator(req, a.cfg.Operator)
}

// StartWithOperator starts a replay run attributed to operator (empty or
// OperatorAgent). A yolo agent socket uses it on a host a person also operates.
func (a *App) StartWithOperator(req StartRequest, operator string) (string, error) {
	if err := validOperator(operator); err != nil {
		return "", err
	}
	if err := a.ctx.Err(); err != nil {
		return "", err
	}
	timeout, err := validateTimeoutMS(req.TimeoutMS, MaxRunTimeout)
	if err != nil {
		return "", err
	}
	if req.Mode, err = computer.NormalizeSessionMode(req.Mode); err != nil {
		return "", err
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		return "", err
	}
	adapter := a.adapterFor(binding.Profile.Application)
	if err = adapter.ValidateStartOptions(req, binding); err != nil {
		return "", err
	}
	p, binding, err := a.compileForBinding(req.CapabilityPath, binding, a.actsForAgent(operator))
	if err != nil {
		return "", err
	}
	if err = p.ValidateInputs(req.Inputs); err != nil {
		return "", err
	}
	contract, err := readBounded(a.resolve(req.ContractPath), workflow.MaxArtifactBytes)
	if err != nil {
		return "", err
	}
	var contractDoc evidence.Contract
	if err = workflow.DecodeStrict(contract, &contractDoc); err != nil {
		return "", err
	}
	if contractDoc.SchemaVersion != 1 || len(contractDoc.Criteria) == 0 {
		return "", errors.New("independent acceptance contract required")
	}
	assistOptions := AssistOptions{Provider: req.AssistProvider, Model: req.AssistModel, BaseURL: req.AssistBaseURL}
	if req.AssistFixture != "" {
		assistOptions.Fixture = a.resolve(req.AssistFixture)
	}
	if assistOptions != (AssistOptions{}) {
		if !req.Assisted {
			return "", errors.New("assist_provider, assist_model, assist_base_url and assist_fixture require assisted")
		}
		if _, err := a.deciderFor(assistOptions); err != nil {
			return "", err
		}
	}
	plans, err := a.planTiers(p, req.Tenant, req.Tier, seededRun(req))
	if err != nil {
		return "", err
	}
	ctx, entry, inputs, err := a.admitRun(runAdmission{
		phase:             "admitted",
		timeout:           timeout,
		operator:          operator,
		program:           plans[0].program,
		headless:          !plans[0].program.HasUISteps(),
		executionTier:     plans[0].name,
		assisted:          req.Assisted,
		assistOptions:     assistOptions,
		programGeneration: 1,
		inputs:            req.Inputs,
		mode:              req.Mode,
	})
	if err != nil {
		return "", err
	}
	req.Inputs = inputs
	id := entry.view.RunID
	entry.mu.Lock()
	entry.application = binding.Profile.Application
	entry.tenant = binding.Profile.Tenant
	entry.policy = &binding.Policy
	entry.mu.Unlock()
	go a.execute(ctx, entry, plans, binding, contract, req)
	return id, nil
}

// workflowPhaseTimings totals the native phase durations a run's events carry.
func workflowPhaseTimings(events []workflow.Event) (observationMS, resolutionMS, dispatchMS int64) {
	for _, ev := range events {
		if ev.Timings == nil {
			continue
		}
		t := ev.Timings
		switch ev.Kind {
		case "observed", "observe_failed":
			if t.ObserveMillis != nil {
				observationMS += int64(*t.ObserveMillis)
			} else {
				for _, sub := range []*uint64{t.WorkerSpawnMillis, t.TreeWalk1Millis, t.SettlePauseMillis, t.ScreenshotCaptureMillis, t.TreeWalk2Millis} {
					if sub != nil {
						observationMS += int64(*sub)
					}
				}
			}
			if t.SanitizeFrameMillis != nil {
				observationMS += int64(*t.SanitizeFrameMillis)
			}
			if t.ResolveMillis != nil {
				resolutionMS += int64(*t.ResolveMillis)
			}
		case "receipt":
			if t.WorkerSpawnMillis != nil {
				dispatchMS += int64(*t.WorkerSpawnMillis)
			}
			if t.DispatchMillis != nil {
				dispatchMS += int64(*t.DispatchMillis)
			}
		}
	}
	return observationMS, resolutionMS, dispatchMS
}

func (a *App) execute(ctx context.Context, e *runEntry, plans []tierPlan, binding tenantBinding, contract []byte, req StartRequest) {
	var out tierOutput
	failure := a.executeTiers(ctx, e, plans, binding, contract, req, &out)
	acts := req.Mode.AllowsInput()
	if acts && !seededRun(req) {
		// A seeded fault says nothing about how the capability behaves, and
		// neither does a run that sent no input.
		e.mu.Lock()
		view := e.view
		e.mu.Unlock()
		if failure != nil {
			view.Error = failure.Error()
		}
		a.recordReplayOutcome(plans[0].program, view)
	}
	if acts {
		// Failed runs are remembered with the error they ended on.
		a.rememberRun(ctx, e, binding, "replay", out.recorder, failure)
	}
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(failure, context.DeadlineExceeded)
	a.finishRun(e, func(e *runEntry) {
		t := out.timings
		e.view.Timings = &t
		if timedOut {
			e.view.TimedOut = true
			failure = timeoutFailure(e.timeout, failure)
		}
		if failure != nil {
			e.view.Error = failure.Error()
		}
	})
}

// executeTier runs p once, in the application or, when no step of it needs a
// window, without one.
func (a *App) executeTier(ctx context.Context, e *runEntry, p *workflow.Program, binding tenantBinding, contract []byte, req StartRequest, out *tierOutput) (failure error) {
	headless := !p.HasUISteps()
	if !headless && a.uiReplayHook != nil {
		return a.uiReplayHook(e, p)
	}
	timings := &out.timings
	var lastResult *computer.RunResult
	startupStart := time.Now()
	startupRecorded := false
	defer func() {
		if !startupRecorded {
			timings.StartupMillis = time.Since(startupStart).Milliseconds()
		}
	}()
	if err := binding.Policy.gateExecScripts(ctx, p, req.Inputs, a.cfg.Root); err != nil {
		return err
	}
	hintKey := hintKeyFor(p, binding.Profile.Tenant)
	hints, err := a.runHints(e, hintKey, p, binding.Policy, headless, req)
	if err != nil {
		return err
	}
	// A nil desktop, not a nil client in it, is what makes a run headless.
	var desktop computer.Desktop
	var client *computer.Client
	var browserBridge *PolicyGatedBrowserBridge
	session := headlessSession(e.view.RunID, req.Mode)
	if isBrowserTarget(binding, req) {
		bridge, targetOrigin, currentURL, err := a.openBrowserSession(ctx, binding, req)
		if err != nil {
			return err
		}
		browserBridge = bridge
		defer func() {
			teardownStart := time.Now()
			if closeErr := browserBridge.Close(); closeErr != nil && failure == nil {
				failure = closeErr
			}
			timings.TeardownMillis = time.Since(teardownStart).Milliseconds()
		}()
		if !headless {
			domSurface := computer.DOMFrameSurface(targetOrigin, defaultDOMFrameID, targetOrigin)
			domSurface.URL = currentURL
			session = computer.Session{
				ID:      e.view.RunID + ":browser-dom",
				RunID:   e.view.RunID,
				Epoch:   1,
				Surface: domSurface,
				Mode:    req.Mode,
			}
			desktop = newBrowserDOMDesktop(browserBridge, targetOrigin, defaultDOMFrameID)
		}
	} else if !headless {
		as, err := a.openAppSession(ctx, appSessionOptions{
			RunID:           e.view.RunID,
			Application:     binding.Profile.Application,
			Tenant:          req.Tenant,
			PID:             req.PID,
			Mode:            req.Mode,
			BankDirName:     e.view.RunID,
			ExtraArgs:       a.adapterFor(binding.Profile.Application).LaunchArgs(req),
			ReadOnlyTargets: binding.Profile.ReadOnlyTargets,
			WindowMatcher:   binding.Profile.windowMatcher(),
			Sandbox:         binding.Policy.CompileSandboxManifest(),
			OnAdmission: func(admission computer.AttachmentReadiness) {
				e.mu.Lock()
				e.view.Admission = admission
				e.mu.Unlock()
			},
			MismatchError: func(computer.Window) error {
				return errors.New("attached window does not match the target profile")
			},
		})
		if err != nil {
			return err
		}
		defer func() {
			teardownStart := time.Now()
			as.close(&failure, func() computer.Session {
				e.mu.Lock()
				s := e.session
				if e.run != nil {
					s.Epoch = e.run.Snapshot().Epoch
				}
				e.mu.Unlock()
				return s
			})
			timings.TeardownMillis = time.Since(teardownStart).Milliseconds()
			if lastResult != nil {
				// The trace is a viewing aid outside the bundle; without this
				// rewrite the recorder's copy, which lacks the harness spans, stays.
				_ = writeJSON(filepath.Join(e.view.EvidenceDir, "perfetto.json"), traceEventsWithRunTimings(*lastResult, timings))
			}
		}()
		client, session = as.client, as.session
		desktop = client
	}
	recorder, err := NewRecorder(e.view.EvidenceDir, p, contract, session, binding.PolicySHA256)
	if err != nil {
		return err
	}
	out.recorder = recorder
	// Before StartRun, so no control can reach an unmarked run.
	if err = writeOperatorSidecar(e.view.EvidenceDir, a.runOperator(e)); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeModeSidecar(e.view.EvidenceDir, req.Mode); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "binding.json"), binding.BindingBytes); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "policy.json"), binding.PolicyBytes); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "policy.sha256"), []byte(binding.PolicySHA256+"\n")); err != nil {
		recorder.file.Close()
		return err
	}
	if len(binding.OverlayBytes) > 0 {
		if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "overlay.json"), binding.OverlayBytes); err != nil {
			recorder.file.Close()
			return err
		}
	}
	if hints != nil {
		if err = recorder.RecordHints(hints); err != nil {
			recorder.file.Close()
			return err
		}
	}
	e.mu.Lock()
	e.session = session
	contractDigest := digest(contract)
	capabilityDigest := p.Digest()
	e.expected = evidence.Request{
		Binary:           a.cfg.Verifier,
		ContractPath:     filepath.Join(e.view.EvidenceDir, "contract.json"),
		BundlePath:       filepath.Join(e.view.EvidenceDir, "bundle.json"),
		ArtifactsRoot:    e.view.EvidenceDir,
		PolicyPath:       filepath.Join(e.view.EvidenceDir, "policy.json"),
		ContractSHA256:   contractDigest,
		CapabilitySHA256: capabilityDigest,
		RunID:            session.RunID,
		SessionID:        session.ID,
		Epoch:            session.Epoch,
	}
	e.lock = evidence.HeldOutLock{
		VerifierSHA256:   a.verifierSHA256,
		ContractSHA256:   contractDigest,
		CapabilitySHA256: capabilityDigest,
		PolicySHA256:     binding.PolicySHA256,
	}
	e.mu.Unlock()
	onRecord := a.replaySink(recorder, e)
	privacy := capture.Scope(bankPrivacy(binding.Policy, req.Inputs), session)
	e.mu.Lock()
	e.privacy = privacy
	e.mu.Unlock()
	timings.StartupMillis = time.Since(startupStart).Milliseconds()
	startupRecorded = true
	workflowStart := time.Now()
	learning := runLearning{started: workflowStart}
	if hints != nil {
		learning.waited = time.Duration(hints.StartupSettleMillis) * time.Millisecond
	}
	e.mu.Lock()
	e.learning = learning
	e.mu.Unlock()
	run, err := computer.StartRun(ctx, computer.RunOptions{
		Program:           p,
		Inputs:            req.Inputs,
		Desktop:           desktop,
		Session:           session,
		Privacy:           privacy,
		ScriptRunner:      binding.Policy.newScriptRunner(a.cfg.Root, browserBridge),
		OffDesktop:        binding.Policy.offDesktopPolicy(),
		OnRecord:          onRecord,
		Assisted:          req.Assisted,
		Mode:              req.Mode,
		Hints:             hints,
		ReadOnlyAllowlist: binding.Policy.readOnlyAllowlist(),
	})
	if err != nil {
		timings.WorkflowMillis = time.Since(workflowStart).Milliseconds()
		recorder.file.Close()
		return err
	}
	e.mu.Lock()
	e.run = run
	e.mu.Unlock()
	result, runErr := run.Wait(context.Background())
	// The workflow phase includes reconciling an unknown outcome and writing the
	// bundle, so it is taken when those are over.
	timeWorkflow := func() {
		timings.WorkflowMillis = time.Since(workflowStart).Milliseconds()
		timings.ObservationMillis, timings.ResolutionMillis, timings.DispatchMillis = workflowPhaseTimings(result.Events)
	}
	if result.State.Phase == workflow.Unknown && !headless && client != nil {
		fenced := session
		fenced.Epoch = result.State.Epoch
		if err = reconcileUnknownOutcome(ctx, reconciliationRequest{
			observer: client,
			session:  fenced,
			privacy:  privacy,
			state:    result.State,
			actionID: recorder.lastActionID(),
			onRecord: onRecord,
			persist:  recorder.RecordReconciliation,
			entry:    e,
			failFast: true,
		}); err != nil {
			timeWorkflow()
			recorder.file.Close()
			return err
		}
	}
	if err = recorder.Finish(result, run.Interventions()); err != nil {
		timeWorkflow()
		return err
	}
	timeWorkflow()
	lastResult = &result
	e.mu.Lock()
	e.view.State = result.State
	e.view.Observation = run.Observation()
	expected := e.expected
	lock := e.lock
	e.mu.Unlock()
	verifyStart := time.Now()
	report, err := evidence.VerifyAgainstHeldOutLock(ctx, expected, lock)
	if err != nil {
		failure = err
	} else {
		if err = writeJSON(filepath.Join(e.view.EvidenceDir, "verification.json"), report); err != nil {
			failure = err
		}
		e.mu.Lock()
		e.view.Report = &report
		e.mu.Unlock()
	}
	timings.VerificationMillis = time.Since(verifyStart).Milliseconds()
	if runErr != nil && failure == nil {
		failure = runErr
	}
	if !headless && !seededRun(req) && req.Mode.AllowsInput() {
		e.mu.Lock()
		view := e.view
		if failure != nil {
			view.Error = failure.Error()
		}
		learned := e.learning.update(replaySucceeded(view))
		e.mu.Unlock()
		if req.PID != 0 {
			learned.SettleMillis = 0 // the window was open already
		}
		// Advisory: a store that cannot be written leaves the older hints.
		_, _ = a.hints.Record(hintKey, p, binding.Policy, learned)
	}
	return failure
}

// runHints reads what earlier runs of p measured. A seeded fault or variant is
// run as if there were none, and teaches nothing. A damaged store only costs an
// attended run its hints; a run nobody attends is refused.
func (a *App) runHints(e *runEntry, key HintKey, p *workflow.Program, policy PolicyDocument, headless bool, req StartRequest) (*computer.RuntimeHints, error) {
	if headless || seededRun(req) {
		return nil, nil
	}
	entry, digest, _, err := a.hints.Load(key)
	if err != nil {
		if a.actsForAgent(a.runOperator(e)) {
			return nil, err
		}
		return nil, nil
	}
	if req.PID != 0 {
		entry.Settle = SettleStats{} // the window was open already
	}
	return BuildHints(entry, digest, p, policy), nil
}

// An interrupted admission may have created a session whose identity never
// reached the host. Retire the broker and every helper before another owner is
// admitted; a lost attach response cannot leave a hidden desktop session.
func (a *App) discardBroker(c *computer.Client) error {
	err := procexit.WithoutLateKill(c.Close())
	a.mu.Lock()
	if a.client == c {
		a.client = nil
	}
	a.mu.Unlock()
	return err
}
func (a *App) entry(id string) (*runEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.runs[id]
	if e == nil {
		return nil, errors.New("unknown run")
	}
	e.lastUsed = time.Now()
	return e, nil
}

func (e *runEntry) recordFrame(observationID, prefix string) {
	if observationID == "" || !validFramePrefix(prefix) {
		return
	}
	e.mu.Lock()
	if e.frameIndex == nil {
		e.frameIndex = map[string]string{}
	}
	if _, exists := e.frameIndex[observationID]; !exists {
		e.frameIndex[observationID] = prefix
	}
	e.mu.Unlock()
}

func snapshotMatchesRecords(snap *recordSnapshot, records []computer.Record) bool {
	if snap == nil || len(snap.records) != len(records) {
		return false
	}
	if len(records) == 0 {
		return (snap.records == nil) == (records == nil)
	}
	return &snap.records[0] == &records[0]
}

func buildFacetsFromCounts(kindCounts, stageCounts, actorCounts map[string]int) *TimelineFacets {
	facets := &TimelineFacets{
		Kinds:  buildFacetOptions(kindCounts, RecordKindLabel),
		Stages: buildFacetOptions(stageCounts, RecordStageLabel),
		Actors: buildFacetOptions(actorCounts, ActorLabel),
	}
	if len(facets.Kinds) == 0 && len(facets.Stages) == 0 && len(facets.Actors) == 0 {
		return nil
	}
	return facets
}

func buildRecordSnapshot(records []computer.Record) *recordSnapshot {
	if len(records) == 0 {
		return &recordSnapshot{
			records:    records,
			lastObsIdx: -1,
		}
	}
	links := computeRecordFrameLinks(records)
	lastObsID := ""
	lastObsIdx := -1
	kindCounts := map[string]int{}
	stageCounts := map[string]int{}
	actorCounts := map[string]int{}
	for i, r := range records {
		if r.Observation != nil && r.Observation.ID != "" {
			lastObsID = r.Observation.ID
			lastObsIdx = i
		}
		if r.Kind != "" {
			kindCounts[r.Kind]++
		}
		if stage := canonicalStageValue(r.Stage); stage != "" {
			stageCounts[stage]++
		}
		actorCounts[canonicalActorValue(r.Actor)]++
	}
	return &recordSnapshot{
		records:     records,
		links:       links,
		facets:      buildFacetsFromCounts(kindCounts, stageCounts, actorCounts),
		lastObsID:   lastObsID,
		lastObsIdx:  lastObsIdx,
		kindCounts:  kindCounts,
		stageCounts: stageCounts,
		actorCounts: actorCounts,
	}
}

func appendRecordSnapshot(prev *recordSnapshot, owned computer.Record) *recordSnapshot {
	var (
		prevRecords     []computer.Record
		prevLinks       []RecordFrameLink
		prevLastObsID   string
		prevLastObsIdx  = -1
		prevKindCounts  map[string]int
		prevStageCounts map[string]int
		prevActorCounts map[string]int
	)
	if prev != nil {
		prevRecords = prev.records
		prevLinks = prev.links
		prevLastObsID = prev.lastObsID
		prevLastObsIdx = prev.lastObsIdx
		prevKindCounts = prev.kindCounts
		prevStageCounts = prev.stageCounts
		prevActorCounts = prev.actorCounts
	}

	nextIdx := len(prevRecords)
	// Readers only read snap.records[:len(prevRecords)], and appendRecord is
	// serialized by e.mu, so appending at index nextIdx never mutates any
	// element visible to concurrent readers.
	nextRecords := append(prevRecords, owned)

	newLink := RecordFrameLink{BeforeObservationID: prevLastObsID}
	var nextLinks []RecordFrameLink
	nextLastObsID := prevLastObsID
	nextLastObsIdx := prevLastObsIdx

	if owned.Observation != nil && owned.Observation.ID != "" {
		obsID := owned.Observation.ID
		// Copy links before backfilling AfterObservationID so concurrent
		// readers holding prev.links never observe in-place mutation.
		nextLinks = make([]RecordFrameLink, len(prevLinks)+1)
		copy(nextLinks, prevLinks)
		start := prevLastObsIdx
		if start < 0 {
			start = 0
		}
		for i := start; i < len(prevLinks); i++ {
			nextLinks[i].AfterObservationID = obsID
		}
		nextLinks[len(prevLinks)] = newLink
		nextLastObsID = obsID
		nextLastObsIdx = nextIdx
	} else {
		nextLinks = append(prevLinks, newLink)
	}

	kindCounts := maps.Clone(prevKindCounts)
	if kindCounts == nil {
		kindCounts = map[string]int{}
	}
	if owned.Kind != "" {
		kindCounts[owned.Kind]++
	}
	stageCounts := maps.Clone(prevStageCounts)
	if stageCounts == nil {
		stageCounts = map[string]int{}
	}
	if stage := canonicalStageValue(owned.Stage); stage != "" {
		stageCounts[stage]++
	}
	actorCounts := maps.Clone(prevActorCounts)
	if actorCounts == nil {
		actorCounts = map[string]int{}
	}
	actorCounts[canonicalActorValue(owned.Actor)]++

	return &recordSnapshot{
		records:     nextRecords,
		links:       nextLinks,
		facets:      buildFacetsFromCounts(kindCounts, stageCounts, actorCounts),
		lastObsID:   nextLastObsID,
		lastObsIdx:  nextLastObsIdx,
		kindCounts:  kindCounts,
		stageCounts: stageCounts,
		actorCounts: actorCounts,
	}
}

// appendRecord stores a frame-free copy of record in the run view. Frames are
// evidence files (jarvis.frame.get serves them); the view never carries them.
//
// The copy is made field by field (ownedCopy) and the frame is dropped from it
// before it is made, so nothing is encoded and the base64 string is never
// touched: the caller's record is left exactly as it was.
func (e *runEntry) appendRecord(record computer.Record) error {
	if record.Observation != nil {
		withoutFrame := capture.WithoutPixels(*record.Observation)
		record.Observation = &withoutFrame
	}
	owned := ownedCopy(record)
	e.mu.Lock()
	prev := e.recordSnap.Load()
	if !snapshotMatchesRecords(prev, e.view.Records) {
		// Clone e.view.Records before appending so truncations in tests never
		// overwrite a backing array still referenced by a published snapshot.
		prev = buildRecordSnapshot(slices.Clone(e.view.Records))
	}
	next := appendRecordSnapshot(prev, owned)
	e.view.Records = next.records
	e.recordSnap.Store(next)
	e.mu.Unlock()
	return nil
}

// errRecordCursor is returned by GetSince for a cursor past the records seen.
var errRecordCursor = errors.New("record cursor out of range")

// Get returns the whole run view, every record included.
func (a *App) Get(id string) (RunView, error) { return a.GetSince(id, 0) }

// GetSince returns the run view with only the records from index cursor on;
// TotalRecords still counts them all. A poller that keeps the total it was last
// given pays for the records that arrived since, not for every record of the
// run on every poll. Records are append-only, so the cursor stays meaningful.
//
// The view is a private copy: nothing in it aliases run state, so a caller may
// write to any part of it (TestGetViewCannotMutateRunState).
func (a *App) GetSince(id string, cursor int) (RunView, error) {
	return a.runView(id, cursor, nil, viewOptions{})
}

type viewOptions struct {
	KnownObservationID string
	OmitScreenshot     bool
}

func omitObservationScreenshot(obs *computer.Observation, opts viewOptions) *computer.Observation {
	if obs == nil || obs.Screenshot == nil || obs.Screenshot.Base64 == "" {
		return obs
	}
	if !opts.OmitScreenshot && (opts.KnownObservationID == "" || obs.ID != opts.KnownObservationID) {
		return obs
	}
	withoutFrame := capture.WithoutPixels(*obs)
	return &withoutFrame
}

// recordPage selects the page of source records a paged query returns and
// reports how many source records matched and the page's offset.
type recordPage func(source []computer.Record, links []RecordFrameLink) (page []computer.Record, pageLinks []RecordFrameLink, matched, offset int)

// runView assembles a private copy of the run view holding the records from
// index cursor on, narrowed by sel when it is non-nil.
func (a *App) runView(id string, cursor int, sel recordPage, opts viewOptions) (RunView, error) {
	e, err := a.entry(id)
	if err != nil {
		return RunView{}, err
	}
	deciderOK, missingReason := a.deciderReady(e.assistOptions)
	e.mu.Lock()
	snap := e.recordSnap.Load()
	if !snapshotMatchesRecords(snap, e.view.Records) {
		snap = buildRecordSnapshot(e.view.Records)
		e.recordSnap.Store(snap)
	}
	v := e.view
	v.Assisted = e.assisted
	if !v.Finished && !e.startedAt.IsZero() {
		v.LatencyMillis = max(time.Since(e.startedAt).Milliseconds(), 0)
	}
	if v.DiscoveryProgress != nil {
		p := *v.DiscoveryProgress
		if !v.Finished && !e.startedAt.IsZero() {
			p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
		}
		v.DiscoveryProgress = &p
	}
	live := e.liveSource
	if live == nil && e.run != nil {
		live = e.run
	}
	program := e.program
	assistanceRunning := e.assistanceRunning
	assistanceUsed := e.assistanceUsed
	policy := e.policy
	e.mu.Unlock()

	total := len(snap.records)
	if cursor < 0 || cursor > total {
		return RunView{}, errRecordCursor
	}
	v.Facets = snap.facets
	v.Records = snap.records[cursor:]
	v.RecordLinks = snap.links[cursor:]
	if sel != nil {
		v.Records, v.RecordLinks, v.MatchedRecords, v.Offset = sel(v.Records, v.RecordLinks)
	}
	v.TotalRecords = total
	if live != nil {
		v.State = live.Snapshot()
		v.Observation = live.Observation()
		v.Controller = live.Controller()
		v.Interventions = live.Interventions()
	}
	v.AssistanceReadiness = computeAssistanceReadinessFrom(policy, v.Assisted, v.Finished, assistanceRunning, assistanceUsed, v.State, v.Observation, live != nil, deciderOK, missingReason)
	if v.State.StepIndex >= 0 && v.State.StepIndex < len(v.Capability.Steps) {
		if program != nil {
			v.PendingActionID = v.State.ActionID(program)
		}
		if v.State.Phase == workflow.AwaitingApproval {
			v.PendingDetail = StepDetail(v.Capability.Steps[v.State.StepIndex])
		}
		if v.Observation != nil {
			diagnostic := computer.Diagnose(v.Capability.Targets[v.Capability.Steps[v.State.StepIndex].Target], *v.Observation)
			v.Matching = &diagnostic
		}
	}
	v.Observation = omitObservationScreenshot(v.Observation, opts)
	// The copy is the last step, after every live value is in v, so nothing the
	// caller can reach is owned by the run, whether or not the run copied it.
	return ownedCopy(v), nil
}

// RunQuery carries optional filter and pagination parameters for jarvis.run.get.
// When all filter and paging fields are empty/zero, QueryRun delegates to
// incremental cursor polling semantics while honoring screenshot options.
type RunQuery struct {
	RunID              string  `json:"run_id"`
	CursorRecords      int     `json:"cursor_records,omitempty"`
	KnownObservationID string  `json:"known_observation_id,omitempty"`
	OmitScreenshot     bool    `json:"omit_screenshot,omitempty"`
	Query              string  `json:"query,omitempty"`
	Kind               string  `json:"kind,omitempty"`
	Stage              string  `json:"stage,omitempty"`
	Actor              string  `json:"actor,omitempty"`
	Epoch              *uint64 `json:"epoch,omitempty"`
	RefusalsOnly       bool    `json:"refusals_only,omitempty"`
	Offset             int     `json:"offset,omitempty"`
	Limit              int     `json:"limit,omitempty"`
}

const (
	defaultTimelinePageLimit = 200
	maxTimelinePageLimit     = 4096
)

func (q RunQuery) isPagedOrFiltered() bool {
	return strings.TrimSpace(q.Query) != "" ||
		strings.TrimSpace(q.Kind) != "" ||
		strings.TrimSpace(q.Stage) != "" ||
		strings.TrimSpace(q.Actor) != "" ||
		q.Epoch != nil ||
		q.RefusalsOnly ||
		q.Offset != 0 ||
		q.Limit != 0
}

// QueryRun returns a RunView filtered and/or paginated according to q. When no
// filter or pagination fields are set, it uses incremental cursor polling.
func (a *App) QueryRun(q RunQuery) (RunView, error) {
	opts := viewOptions{
		KnownObservationID: q.KnownObservationID,
		OmitScreenshot:     q.OmitScreenshot,
	}
	if !q.isPagedOrFiltered() {
		return a.runView(q.RunID, q.CursorRecords, nil, opts)
	}
	if q.Offset < 0 {
		return RunView{}, errors.New("record offset must be non-negative")
	}
	if q.Limit < 0 {
		return RunView{}, errors.New("record limit must be non-negative")
	}
	limit := q.Limit
	if limit == 0 {
		limit = defaultTimelinePageLimit
	}
	if limit > maxTimelinePageLimit {
		limit = maxTimelinePageLimit
	}
	cq := compileRunQuery(q)
	return a.runView(q.RunID, q.CursorRecords, func(source []computer.Record, links []RecordFrameLink) ([]computer.Record, []RecordFrameLink, int, int) {
		matched := 0
		pageCap := min(limit, len(source))
		page := make([]computer.Record, 0, pageCap)
		pageLinks := make([]RecordFrameLink, 0, pageCap)
		for i, rec := range source {
			if !recordMatches(rec, cq) {
				continue
			}
			if matched >= q.Offset && len(page) < limit {
				page = append(page, rec)
				if i < len(links) {
					pageLinks = append(pageLinks, links[i])
				} else {
					pageLinks = append(pageLinks, RecordFrameLink{})
				}
			}
			matched++
		}
		return page, pageLinks, matched, q.Offset
	}, opts)
}

// RecordKindLabel maps a canonical timeline record kind wire token to its
// backend-owned plain-language operator label.
func RecordKindLabel(kind string) string {
	switch kind {
	case "":
		return "Record"
	case "observation":
		return "Observation"
	case "event":
		return "Event"
	case "control_refused":
		return "Control refused"
	case "action":
		return "Action"
	case "receipt":
		return "Receipt"
	case "intervention":
		return "Intervention"
	case "human_action":
		return "Human action"
	case "recovery":
		return "Recovery"
	default:
		return humanizeToken(kind)
	}
}

// RecordStageLabel maps a canonical timeline record stage wire token to its
// backend-owned plain-language operator label.
func RecordStageLabel(stage string) string {
	switch stage {
	case "":
		return ""
	case "observe", "before":
		return "Before"
	case "observe_after", "after":
		return "After"
	case "action", "dispatch":
		return "Action"
	case "discovery_capture":
		return "Discovery capture"
	case "outcome_reconciliation":
		return "Reconciliation"
	case "human_capture":
		return "Human capture"
	default:
		return humanizeToken(stage)
	}
}

// ActorLabel maps a canonical timeline actor wire token to its backend-owned
// plain-language operator label.
func ActorLabel(actor string) string {
	switch actor {
	case "", "system":
		return "System"
	case "automation":
		return "Automation"
	case "human":
		return "Human"
	case "coordinator":
		return "Coordinator"
	case "discovery":
		return "Discovery"
	case "model_recovery":
		return "Assisted recovery"
	case "agent":
		return "Agent"
	default:
		return humanizeToken(actor)
	}
}

func humanizeToken(token string) string {
	cleaned := strings.NewReplacer("_", " ", "-", " ").Replace(token)
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) == 0 {
		return ""
	}
	return strings.ToUpper(string(runes[0])) + string(runes[1:])
}

func buildFacetOptions(counts map[string]int, labelFn func(string) string) []TimelineFacetOption {
	if len(counts) == 0 {
		return nil
	}
	out := make([]TimelineFacetOption, 0, len(counts))
	for value, count := range counts {
		out = append(out, TimelineFacetOption{
			Value: value,
			Label: labelFn(value),
			Count: count,
		})
	}
	slices.SortFunc(out, func(a, b TimelineFacetOption) int {
		if c := cmp.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return out
}

// computeRecordFrameLinks resolves the nearest preceding and nearest following
// observation IDs across the full run for every record so non-observation rows
// retain capture context even across filtered or paginated timeline boundaries.
func computeRecordFrameLinks(records []computer.Record) []RecordFrameLink {
	if len(records) == 0 {
		return nil
	}
	links := make([]RecordFrameLink, len(records))
	lastObs := ""
	for i := range records {
		links[i].BeforeObservationID = lastObs
		if records[i].Observation != nil && records[i].Observation.ID != "" {
			lastObs = records[i].Observation.ID
		}
	}
	nextObs := ""
	for i := len(records) - 1; i >= 0; i-- {
		links[i].AfterObservationID = nextObs
		if records[i].Observation != nil && records[i].Observation.ID != "" {
			nextObs = records[i].Observation.ID
		}
	}
	return links
}

// canonicalStageValue folds the stage aliases that share one operator label
// into a single wire token: observe/before, observe_after/after and
// action/dispatch. Other stages are returned trimmed and unchanged.
func canonicalStageValue(stage string) string {
	switch s := strings.TrimSpace(stage); s {
	case "observe", "before":
		return "before"
	case "observe_after", "after":
		return "after"
	case "action", "dispatch":
		return "action"
	default:
		return s
	}
}

// canonicalActorValue maps an empty actor to the "system" token that the
// timeline facets offer and the filter accepts.
func canonicalActorValue(actor string) string {
	if s := strings.TrimSpace(actor); s != "" {
		return s
	}
	return "system"
}

type compiledRunQuery struct {
	kind           string
	stage          string
	canonicalStage string
	actor          string
	query          string
	hasEpoch       bool
	epoch          uint64
	refusalsOnly   bool
}

func compileRunQuery(q RunQuery) compiledRunQuery {
	stage := strings.ToLower(strings.TrimSpace(q.Stage))
	cq := compiledRunQuery{
		kind:           strings.ToLower(strings.TrimSpace(q.Kind)),
		stage:          stage,
		canonicalStage: canonicalStageValue(stage),
		actor:          strings.ToLower(strings.TrimSpace(q.Actor)),
		query:          strings.ToLower(strings.TrimSpace(q.Query)),
		refusalsOnly:   q.RefusalsOnly,
	}
	if q.Epoch != nil {
		cq.hasEpoch = true
		cq.epoch = *q.Epoch
	}
	return cq
}

// stageMatchesCompiledFilter reports whether a record stage equals a
// pre-normalized filter after canonicalisation, comparing either the wire token
// or its plain label case-insensitively. Matching is exact, not substring:
// choosing the "before" facet must not also return "observe_after" rows.
func stageMatchesCompiledFilter(token, label, filter, canonicalFilter string) bool {
	if filter == "" {
		return true
	}
	if strings.EqualFold(canonicalStageValue(token), canonicalFilter) {
		return true
	}
	return label != "" && strings.ToLower(label) == filter
}

func fieldMatchesCompiledFilter(token, label, filter string) bool {
	if filter == "" {
		return true
	}
	if strings.Contains(strings.ToLower(token), filter) {
		return true
	}
	return label != "" && strings.Contains(strings.ToLower(label), filter)
}

func recordMatches(r computer.Record, cq compiledRunQuery) bool {
	if cq.hasEpoch && r.Epoch != cq.epoch {
		return false
	}
	if cq.refusalsOnly {
		if r.Reason == "" && !strings.Contains(strings.ToLower(r.Kind), "refus") {
			return false
		}
	}
	var kindLabel, stageLabel, actorLabel string
	if cq.kind != "" {
		kindLabel = RecordKindLabel(r.Kind)
		if !fieldMatchesCompiledFilter(r.Kind, kindLabel, cq.kind) {
			return false
		}
	}
	if cq.stage != "" {
		stageLabel = RecordStageLabel(r.Stage)
		if !stageMatchesCompiledFilter(r.Stage, stageLabel, cq.stage, cq.canonicalStage) {
			return false
		}
	}
	if cq.actor != "" {
		actorLabel = ActorLabel(r.Actor)
		if !fieldMatchesCompiledFilter(r.Actor, actorLabel, cq.actor) {
			return false
		}
	}
	if cq.query != "" {
		if cq.kind == "" {
			kindLabel = RecordKindLabel(r.Kind)
		}
		if cq.stage == "" {
			stageLabel = RecordStageLabel(r.Stage)
		}
		if cq.actor == "" {
			actorLabel = ActorLabel(r.Actor)
		}
		matched := strings.Contains(strings.ToLower(r.Kind), cq.query) ||
			strings.Contains(strings.ToLower(kindLabel), cq.query) ||
			strings.Contains(strings.ToLower(r.Stage), cq.query) ||
			strings.Contains(strings.ToLower(stageLabel), cq.query) ||
			strings.Contains(strings.ToLower(r.ActionID), cq.query) ||
			strings.Contains(strings.ToLower(r.Actor), cq.query) ||
			strings.Contains(strings.ToLower(actorLabel), cq.query) ||
			strings.Contains(strings.ToLower(r.Reason), cq.query) ||
			strings.Contains(strings.ToLower(r.StepKind), cq.query) ||
			strings.Contains(strings.ToLower(r.RecoveryID), cq.query)
		if !matched && r.Observation != nil {
			matched = strings.Contains(strings.ToLower(r.Observation.ID), cq.query) ||
				strings.Contains(strings.ToLower(r.Observation.Surface.Title), cq.query)
		}
		if !matched {
			return false
		}
	}
	return true
}

// liveSource is what the view reads from a running run. *computer.Run is the
// only production implementation.
type liveSource interface {
	Snapshot() workflow.State
	Observation() *computer.Observation
	Controller() string
	Interventions() []computer.InterventionRequest
}

// RunList deliberately excludes inputs, outputs, frames and tool records. Full
// detail is fetched only for the selected identity through Get.
type RunList struct {
	Runs         []RunSummary `json:"runs"`
	TotalRuns    int          `json:"total_runs"`
	Truncated    bool         `json:"truncated"`
	DesktopOwner string       `json:"desktop_owner,omitempty"`
}
type RunSummary struct {
	RunID       string          `json:"run_id"`
	StartedAt   time.Time       `json:"started_at"`
	State       RunStateSummary `json:"state"`
	Finished    bool            `json:"finished"`
	TimedOut    bool            `json:"timed_out,omitempty"`
	Error       string          `json:"error,omitempty"`
	EvidenceDir string          `json:"evidence_dir"`
}
type RunStateSummary struct {
	SessionID string         `json:"session_id"`
	Epoch     uint64         `json:"epoch"`
	Phase     workflow.Phase `json:"phase"`
}

func (a *App) ListRuns() RunList {
	a.mu.Lock()
	entries := make([]*runEntry, 0, len(a.runs))
	for _, e := range a.runs {
		entries = append(entries, e)
	}
	owner := a.active
	a.mu.Unlock()
	out := RunList{Runs: make([]RunSummary, 0, len(entries)), TotalRuns: len(entries), DesktopOwner: owner}
	for _, e := range entries {
		e.mu.Lock()
		s := e.view.State
		if e.run != nil {
			s = e.run.Snapshot()
		}
		out.Runs = append(out.Runs, RunSummary{RunID: e.view.RunID, StartedAt: e.startedAt, State: RunStateSummary{SessionID: s.SessionID, Epoch: s.Epoch, Phase: s.Phase}, Finished: e.view.Finished, TimedOut: e.view.TimedOut, Error: e.view.Error, EvidenceDir: e.view.EvidenceDir})
		e.mu.Unlock()
	}
	slices.SortFunc(out.Runs, func(a, b RunSummary) int {
		return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.RunID, b.RunID))
	})
	return out
}
func (a *App) Control(ctx context.Context, id string, c computer.Control) error {
	switch strings.ToLower(strings.TrimSpace(c.Kind)) {
	case "human_act":
		return errors.New(`control kind "human_act" must use jarvis.run.act (ActHuman)`)
	case "assisted_action":
		return errors.New(`control kind "assisted_action" must use jarvis.run.assist (Assist)`)
	case "takeover":
		return errors.New(`control kind "takeover" must use jarvis.run.takeover (Takeover)`)
	case "handback":
		return errors.New(`control kind "handback" must use jarvis.run.handback (Handback)`)
	}
	e, err := a.entry(id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	run := e.run
	done := e.view.Finished
	e.mu.Unlock()
	if done {
		return errors.New("run is retired")
	}
	if c.Kind == "cancel" {
		if run != nil && c.Epoch != run.Snapshot().Epoch {
			return errors.New("stale control epoch")
		}
		e.mu.Lock()
		assistCancel := e.assistCancel
		e.mu.Unlock()
		if assistCancel != nil {
			assistCancel()
		}
		e.cancel()
		return nil
	}
	if run == nil {
		return errors.New("run has not attached yet")
	}
	return run.Send(ctx, c)
}
func (a *App) Wait(ctx context.Context, id string) (RunView, error) {
	e, err := a.entry(id)
	if err != nil {
		return RunView{}, err
	}
	select {
	case <-ctx.Done():
		return RunView{}, ctx.Err()
	case <-e.done:
		return a.Get(id)
	}
}

type Diagnostic struct {
	Platform            string               `json:"platform"`
	Architecture        string               `json:"architecture"`
	Broker              json.RawMessage      `json:"broker,omitempty"`
	Error               string               `json:"error,omitempty"`
	GeminiConfigured    bool                 `json:"gemini_configured"`
	ModelProfile        *ModelProfileSummary `json:"model_profile,omitempty"`
	ProviderCredentials map[string]bool      `json:"provider_credentials,omitempty"`
	// ProvidersConfigured lists every provider whose own host has a key, whether
	// or not the profile uses it.
	ProvidersConfigured     []string                      `json:"providers_configured,omitempty"`
	ProfileCredentialsReady bool                          `json:"profile_credentials_ready,omitempty"`
	Binaries                map[string]bool               `json:"binaries"`
	BinaryCompat            map[string]CompatBinaryResult `json:"binary_compat,omitempty"`
	CompatError             string                        `json:"compat_error,omitempty"`
	Qualification           string                        `json:"qualification"`
	// Gusset is the Go-Rust FFI runtime self-test status: "ok", "not_linked"
	// (a cgo-off build), or the failure. Live policy decisions run in Go
	// fnmatch, but text input needs the engine: not_linked fails a Unix build,
	// which can link it, and is only a warning on Windows, which cannot.
	Gusset string            `json:"gusset"`
	Ready  bool              `json:"ready"`
	Checks []DiagnosticCheck `json:"checks"`
}

// gussetStatus renders the result of gussetcheck.SelfTest for the doctor report.
func gussetStatus(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, gussetcheck.ErrNotLinked):
		return "not_linked"
	default:
		return "failed: " + err.Error()
	}
}

// credentialStatus reports, for every provider the profile uses, whether the key
// bound to each configured host is present.
func (a *App) credentialStatus(profile ModelProfile) (status map[string]bool, ready bool) {
	status, ready = map[string]bool{}, true
	check := func(provider string, t llmrouter.Target) {
		ok := provider == DeciderKindLappi
		if !ok {
			_, err := llmrouter.Credential(a.credentials, t)
			ok = err == nil
		}
		if seen, known := status[provider]; known {
			ok = ok && seen
		}
		status[provider] = ok
		ready = ready && ok
	}
	if !llmrouter.IsFixture(profile.Planner.Provider) {
		check(profile.Planner.Provider, profile.Planner.target())
	}
	backends := profile.Decider.EffectiveBackends()
	if profile.Decider.Shadow != nil {
		backends = append(backends, *profile.Decider.Shadow)
	}
	for _, b := range backends {
		check(b.Provider, b.target())
	}
	return status, ready
}

func (a *App) Doctor(ctx context.Context) Diagnostic {
	d := Diagnostic{
		Platform:      runtime.GOOS,
		Architecture:  runtime.GOARCH,
		Binaries:      map[string]bool{"broker": false, "bank": false, "verifier": false},
		Qualification: "not_tested",
	}
	compatResults, compatErr := verifyBinariesCompat(ctx, a.cfg.Verifier, []CompatBinaryTarget{
		{Name: "broker", Path: a.cfg.Broker},
		{Name: "bank", Path: a.cfg.Bank},
		{Name: "verifier", Path: a.cfg.Verifier},
	})
	if compatErr != nil {
		d.CompatError = compatErr.Error()
	} else {
		d.BinaryCompat = compatResults
		for _, name := range []string{"broker", "bank", "verifier"} {
			res, ok := compatResults[name]
			d.Binaries[name] = ok && res.OK
		}
	}
	gussetCtx, cancelGusset := context.WithTimeout(ctx, 5*time.Second)
	d.Gusset = gussetStatus(gussetcheck.SelfTest(gussetCtx))
	cancelGusset()
	d.GeminiConfigured = llmrouter.Configured(a.credentials, ProviderGemini)
	profile := a.ModelProfile()
	summary := profile.Summary()
	d.ModelProfile = &summary
	d.ProviderCredentials, d.ProfileCredentialsReady = a.credentialStatus(profile)
	for _, provider := range llmrouter.Providers() {
		if !llmrouter.IsLocal(provider) && llmrouter.Configured(a.credentials, provider) {
			d.ProvidersConfigured = append(d.ProvidersConfigured, provider)
		}
	}
	c, err := a.broker()
	if err != nil {
		d.Error = err.Error()
		return finalizeDiagnostic(d)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d.Broker, err = c.Probe(ctx)
	if err != nil {
		d.Error = err.Error()
	}
	return finalizeDiagnostic(d)
}
