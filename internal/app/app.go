package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

type Config struct {
	Root, Broker, Verifier, Bank string
	// Operator is empty for a person or OperatorAgent for an agent in yolo
	// mode. It marks every run this App starts; see operator.go.
	Operator string
}
type App struct {
	jobs        jobRegistry
	cfg         Config
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	inputsMu    sync.Mutex
	active      string
	runs        map[string]*runEntry
	client      *computer.Client
	credentials *credentials.Resolver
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
}
type RunView struct {
	Admission         computer.AttachmentReadiness   `json:"admission"`
	RunID             string                         `json:"run_id"`
	State             workflow.State                 `json:"state"`
	PendingActionID   string                         `json:"pending_action_id"`
	ProgramGeneration uint64                         `json:"program_generation"`
	Capability        workflow.Capability            `json:"capability"`
	EvidenceDir       string                         `json:"evidence_dir"`
	Finished          bool                           `json:"finished"`
	Error             string                         `json:"error,omitempty"`
	Report            *evidence.Report               `json:"report,omitempty"`
	Observation       *computer.Observation          `json:"observation,omitempty"`
	Records           []computer.Record              `json:"records"`
	TotalRecords      int                            `json:"total_records"`
	MatchedRecords    int                            `json:"matched_records,omitempty"`
	Offset            int                            `json:"offset,omitempty"`
	Assistance        string                         `json:"assistance,omitempty"`
	Assisted          bool                           `json:"assisted"`
	Controller        string                         `json:"controller,omitempty"`
	Interventions     []computer.InterventionRequest `json:"interventions,omitempty"`
	// Operator is "agent" for a run an agent operated in yolo mode. Such a run
	// is never evidence of a human approval.
	Operator       string                     `json:"operator,omitempty"`
	Reconciliation *Reconciliation            `json:"reconciliation,omitempty"`
	Matching       *computer.MatchDiagnostics `json:"matching,omitempty"`
}
type runEntry struct {
	mu        sync.Mutex
	startedAt time.Time
	program   *workflow.Program
	privacy   computer.PrivacyPolicy
	view      RunView
	run       *computer.Run
	// liveSource replaces run as the source of the live part of the view. It is
	// nil in production; tests set it to a source whose values are deliberately
	// shared, to prove Get hands out copies whatever the run returns.
	liveSource        liveSource
	cancel            context.CancelFunc
	session           computer.Session
	expected          evidence.Request
	done              chan struct{}
	assisted          bool
	assistanceRunning bool
	assistanceUsed    bool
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
	if cfg.Bank == "" {
		cfg.Bank = filepath.Join(root, "build", "jarvis-bank"+suffix)
	}
	ctx, cancel := context.WithCancel(ctx)
	return &App{cfg: cfg, ctx: ctx, cancel: cancel, runs: map[string]*runEntry{}, credentials: credentials.NewResolver()}, nil
}
func (a *App) Close() error {
	a.cancel()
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
		err = errors.Join(err, c.Close())
	}
	return err
}
func (a *App) Root() string { return a.cfg.Root }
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
func (a *App) Start(req StartRequest) (string, error) {
	if err := a.ctx.Err(); err != nil {
		return "", err
	}
	if req.Tenant != "north" && req.Tenant != "south" {
		return "", errors.New("tenant must be north or south")
	}
	switch req.Fault {
	case "", "none", "overlay", "delay", "missing-control", "duplicate-control", "commit-noop", "false-ack", "crash-after-commit", "permission-denied", "session-expired":
	default:
		return "", errors.New("unsupported bank fault")
	}
	switch req.Variant {
	case "", "none", "renamed-controls":
	default:
		return "", errors.New("unsupported bank variant")
	}
	if req.Variant == "renamed-controls" && req.Tenant != "south" {
		return "", errors.New("renamed-controls variant requires south tenant")
	}
	p, binding, err := a.CompileForTenant(req.CapabilityPath, req.Tenant)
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
	id, err := identifier()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(a.ctx)
	entry := &runEntry{startedAt: time.Now().UTC(), program: p, cancel: cancel, done: make(chan struct{}), view: RunView{RunID: id, State: workflow.State{Phase: "admitted"}, Capability: p.Capability(), EvidenceDir: filepath.Join(a.cfg.Root, "evidence", "private", id), Records: []computer.Record{}}}
	entry.assisted = req.Assisted
	entry.view.ProgramGeneration = 1
	entry.view.Operator = a.cfg.Operator
	inputs := make(map[string]workflow.Value, len(req.Inputs))
	for k, v := range req.Inputs {
		inputs[k] = v
	}
	req.Inputs = inputs
	if admitGate != nil {
		admitGate()
	}
	a.mu.Lock()
	if err := a.ctx.Err(); err != nil {
		a.mu.Unlock()
		cancel()
		return "", err
	}
	if a.active != "" {
		a.mu.Unlock()
		cancel()
		return "", errors.New("interactive desktop already owned by run " + a.active)
	}
	if len(a.runs) >= 512 {
		a.mu.Unlock()
		cancel()
		return "", errors.New("512-run session limit reached; restart host after exporting evidence")
	}
	a.active = id
	a.runs[id] = entry
	a.mu.Unlock()
	go a.execute(ctx, entry, p, binding, contract, req)
	return id, nil
}
func (a *App) execute(ctx context.Context, e *runEntry, p *workflow.Program, binding tenantBinding, contract []byte, req StartRequest) {
	var failure error
	defer func() {
		e.cancel()
		a.mu.Lock()
		if a.active == e.view.RunID {
			a.active = ""
		}
		a.mu.Unlock()
		e.mu.Lock()
		if failure != nil {
			e.view.Error = failure.Error()
		}
		e.view.Finished = true
		e.mu.Unlock()
		close(e.done)
	}()
	client, err := a.broker()
	if err != nil {
		failure = err
		return
	}
	pid := req.PID
	var bank *ownedBank
	if pid == 0 {
		bankDir := filepath.Join(a.cfg.Root, ".local", "bank", e.view.RunID)
		if err = os.MkdirAll(bankDir, 0700); err != nil {
			failure = err
			return
		}
		args := []string{"--tenant", req.Tenant, "--state", filepath.Join(bankDir, "state.json")}
		if req.Fault != "" && req.Fault != "none" {
			args = append(args, "--fault", req.Fault)
		}
		if req.Variant != "" && req.Variant != "none" {
			args = append(args, "--variant", req.Variant)
		}
		bank, err = startOwnedBank(ctx, a.cfg.Bank, args...)
		if err != nil {
			failure = err
			return
		}
		pid = uint32(bank.cmd.Process.Pid)
		defer func() {
			failure = errors.Join(failure, bank.stop())
		}()

	}
	// No deadline of Jarvis's own: AttachFocusedReady bounds itself (25 s) and
	// lets an attempt in flight finish, where a shorter deadline here would cut
	// it off and retire the broker for a slow window instead of reporting it.
	session, admission, err := client.AttachFocusedReady(ctx, e.view.RunID, pid, binding.Profile.ReadOnlyTargets)
	e.mu.Lock()
	e.view.Admission = admission
	e.mu.Unlock()
	if err != nil {
		err = bank.admissionError(err)
		failure = errors.Join(err, a.discardBroker(client))
		return
	}
	defer func() {
		e.mu.Lock()
		s := e.session
		if e.run != nil {
			s.Epoch = e.run.Snapshot().Epoch
		}
		e.mu.Unlock()
		if s.ID == "" {
			s = session
		}
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := client.Control(c, s, "detach"); err != nil && failure == nil {
			failure = err
		}
	}()
	if session.Window.Title != binding.Profile.WindowTitle {
		failure = errors.New("attached window does not match the bank profile")
		return
	}
	recorder, err := NewRecorder(e.view.EvidenceDir, p, contract, session, binding.PolicySHA256)
	if err != nil {
		failure = err
		return
	}
	// Before StartRun, so no control can reach an unmarked run.
	if err = writeOperatorSidecar(e.view.EvidenceDir, a.cfg.Operator); err != nil {
		recorder.file.Close()
		failure = err
		return
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "binding.json"), binding.BindingBytes); err != nil {
		recorder.file.Close()
		failure = err
		return
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "policy.json"), binding.PolicyBytes); err != nil {
		recorder.file.Close()
		failure = err
		return
	}
	if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "policy.sha256"), []byte(binding.PolicySHA256+"\n")); err != nil {
		recorder.file.Close()
		failure = err
		return
	}
	if len(binding.OverlayBytes) > 0 {
		if err = writeAtomic(filepath.Join(e.view.EvidenceDir, "overlay.json"), binding.OverlayBytes); err != nil {
			recorder.file.Close()
			failure = err
			return
		}
	}
	e.mu.Lock()
	e.session = session
	e.expected = evidence.Request{Binary: a.cfg.Verifier, ContractPath: filepath.Join(e.view.EvidenceDir, "contract.json"), BundlePath: filepath.Join(e.view.EvidenceDir, "bundle.json"), ArtifactsRoot: e.view.EvidenceDir, ContractSHA256: digest(contract), CapabilitySHA256: p.Digest(), RunID: session.RunID, SessionID: session.ID, Epoch: session.Epoch}
	e.mu.Unlock()
	onRecord := a.replaySink(recorder, e)
	privacy := bankPrivacy(binding.Policy, req.Inputs)
	privacy.PID = session.Window.PID
	privacy.WindowID = session.Window.ID
	e.mu.Lock()
	e.privacy = privacy
	e.mu.Unlock()
	run, err := computer.StartRun(ctx, computer.RunOptions{Program: p, Inputs: req.Inputs, Desktop: client, Session: session, Privacy: privacy, OnRecord: onRecord, Assisted: req.Assisted})
	if err != nil {
		failure = err
		recorder.file.Close()
		return
	}
	e.mu.Lock()
	e.run = run
	e.mu.Unlock()
	result, runErr := run.Wait(context.Background())
	if result.State.Phase == workflow.Unknown {
		fenced := session
		fenced.Epoch = result.State.Epoch
		reconciliation, observation := observeUnknown(ctx, client, fenced, privacy, result.State, recorder.lastActionID())
		if observation != nil {
			if err = onRecord(computer.Record{Kind: "observation", Stage: "outcome_reconciliation", ActionID: reconciliation.ActionID, Actor: "coordinator", Epoch: fenced.Epoch, Observation: observation}); err != nil {
				failure = err
				recorder.file.Close()
				return
			}
		}
		if err = recorder.RecordReconciliation(reconciliation); err != nil {
			failure = err
			recorder.file.Close()
			return
		}
		e.mu.Lock()
		e.view.Reconciliation = &reconciliation
		e.mu.Unlock()
	}
	if err = recorder.Finish(result, run.Interventions()); err != nil {
		failure = err
		return
	}
	e.mu.Lock()
	e.view.State = result.State
	e.view.Observation = run.Observation()
	expected := e.expected
	e.mu.Unlock()
	report, err := evidence.Verify(ctx, expected)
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
	if runErr != nil && failure == nil {
		failure = runErr
	}
}

// An interrupted admission may have created a session whose identity never
// reached the host. Retire the broker and every helper before another owner is
// admitted; a lost attach response cannot leave a hidden desktop session.
func (a *App) discardBroker(c *computer.Client) error {
	err := c.Close()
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
	return e, nil
}

// appendRecord stores a frame-free copy of record in the run view. Frames are
// evidence files (jarvis.frame.get serves them); the view never carries them.
//
// The copy is made field by field (ownedCopy) and the frame is dropped from it
// before it is made, so nothing is encoded and the base64 string is never
// touched: the caller's record is left exactly as it was.
func (e *runEntry) appendRecord(record computer.Record) error {
	if record.Observation != nil {
		withoutFrame := *record.Observation
		withoutFrame.Screenshot.Base64 = ""
		record.Observation = &withoutFrame
	}
	owned := ownedCopy(record)
	e.mu.Lock()
	e.view.Records = append(e.view.Records, owned)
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
	e, err := a.entry(id)
	if err != nil {
		return RunView{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if cursor < 0 || cursor > len(e.view.Records) {
		return RunView{}, errRecordCursor
	}
	total := len(e.view.Records)
	v := e.view
	v.Records = v.Records[cursor:]
	v.Assisted = e.assisted
	v.TotalRecords = total
	live := e.liveSource
	if live == nil && e.run != nil {
		live = e.run
	}
	if live != nil {
		v.State = live.Snapshot()
		v.Observation = live.Observation()
		v.Controller = live.Controller()
		v.Interventions = live.Interventions()
	}
	if v.State.StepIndex >= 0 && v.State.StepIndex < len(v.Capability.Steps) {
		if e.program != nil {
			v.PendingActionID = v.State.ActionID(e.program)
		}
		if v.Observation != nil {
			diagnostic := computer.Diagnose(v.Capability.Targets[v.Capability.Steps[v.State.StepIndex].Target], *v.Observation)
			v.Matching = &diagnostic
		}
	}
	// The copy is the last step, after every live value is in v, so nothing the
	// caller can reach is owned by the run, whether or not the run copied it.
	return ownedCopy(v), nil
}

// RunQuery carries optional filter and pagination parameters for jarvis.run.get.
// When all filter and paging fields are empty/zero, QueryRun delegates to
// GetSince to preserve incremental cursor polling semantics.
type RunQuery struct {
	RunID         string  `json:"run_id"`
	CursorRecords int     `json:"cursor_records,omitempty"`
	Query         string  `json:"query,omitempty"`
	Kind          string  `json:"kind,omitempty"`
	Stage         string  `json:"stage,omitempty"`
	Actor         string  `json:"actor,omitempty"`
	Epoch         *uint64 `json:"epoch,omitempty"`
	RefusalsOnly  bool    `json:"refusals_only,omitempty"`
	Offset        int     `json:"offset,omitempty"`
	Limit         int     `json:"limit,omitempty"`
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
// filter or pagination fields are set, it delegates to GetSince.
func (a *App) QueryRun(q RunQuery) (RunView, error) {
	if !q.isPagedOrFiltered() {
		return a.GetSince(q.RunID, q.CursorRecords)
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
	e, err := a.entry(q.RunID)
	if err != nil {
		return RunView{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	total := len(e.view.Records)
	if q.CursorRecords < 0 || q.CursorRecords > total {
		return RunView{}, errRecordCursor
	}
	source := e.view.Records[q.CursorRecords:]
	matched := 0
	page := make([]computer.Record, 0, min(limit, len(source)))
	for _, rec := range source {
		if !recordMatches(rec, q) {
			continue
		}
		if matched >= q.Offset && len(page) < limit {
			page = append(page, rec)
		}
		matched++
	}
	v := e.view
	v.Records = page
	v.Assisted = e.assisted
	v.TotalRecords = total
	v.MatchedRecords = matched
	v.Offset = q.Offset
	live := e.liveSource
	if live == nil && e.run != nil {
		live = e.run
	}
	if live != nil {
		v.State = live.Snapshot()
		v.Observation = live.Observation()
		v.Controller = live.Controller()
		v.Interventions = live.Interventions()
	}
	if v.State.StepIndex >= 0 && v.State.StepIndex < len(v.Capability.Steps) {
		if e.program != nil {
			v.PendingActionID = v.State.ActionID(e.program)
		}
		if v.Observation != nil {
			diagnostic := computer.Diagnose(v.Capability.Targets[v.Capability.Steps[v.State.StepIndex].Target], *v.Observation)
			v.Matching = &diagnostic
		}
	}
	return ownedCopy(v), nil
}

func recordMatches(r computer.Record, q RunQuery) bool {
	if kind := strings.TrimSpace(q.Kind); kind != "" {
		if !strings.Contains(strings.ToLower(r.Kind), strings.ToLower(kind)) {
			return false
		}
	}
	if stage := strings.TrimSpace(q.Stage); stage != "" {
		if !strings.Contains(strings.ToLower(r.Stage), strings.ToLower(stage)) {
			return false
		}
	}
	if actor := strings.TrimSpace(q.Actor); actor != "" {
		if !strings.Contains(strings.ToLower(r.Actor), strings.ToLower(actor)) {
			return false
		}
	}
	if q.Epoch != nil && r.Epoch != *q.Epoch {
		return false
	}
	if q.RefusalsOnly {
		if r.Reason == "" && !strings.Contains(strings.ToLower(r.Kind), "refus") {
			return false
		}
	}
	if query := strings.ToLower(strings.TrimSpace(q.Query)); query != "" {
		matched := strings.Contains(strings.ToLower(r.Kind), query) ||
			strings.Contains(strings.ToLower(r.Stage), query) ||
			strings.Contains(strings.ToLower(r.ActionID), query) ||
			strings.Contains(strings.ToLower(r.Actor), query) ||
			strings.Contains(strings.ToLower(r.Reason), query) ||
			strings.Contains(strings.ToLower(r.StepKind), query) ||
			strings.Contains(strings.ToLower(r.RecoveryID), query)
		if !matched && r.Observation != nil {
			matched = strings.Contains(strings.ToLower(r.Observation.ID), query) ||
				strings.Contains(strings.ToLower(r.Observation.Window.Title), query)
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
		out.Runs = append(out.Runs, RunSummary{RunID: e.view.RunID, StartedAt: e.startedAt, State: RunStateSummary{SessionID: s.SessionID, Epoch: s.Epoch, Phase: s.Phase}, Finished: e.view.Finished, Error: e.view.Error, EvidenceDir: e.view.EvidenceDir})
		e.mu.Unlock()
	}
	sort.Slice(out.Runs, func(i, j int) bool {
		if out.Runs[i].StartedAt.Equal(out.Runs[j].StartedAt) {
			return out.Runs[i].RunID < out.Runs[j].RunID
		}
		return out.Runs[i].StartedAt.After(out.Runs[j].StartedAt)
	})
	return out
}
func (a *App) Control(ctx context.Context, id string, c computer.Control) error {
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
	Platform         string          `json:"platform"`
	Architecture     string          `json:"architecture"`
	Broker           json.RawMessage `json:"broker,omitempty"`
	Error            string          `json:"error,omitempty"`
	GeminiConfigured bool            `json:"gemini_configured"`
	Binaries         map[string]bool `json:"binaries"`
	Qualification    string          `json:"qualification"`
	// Gusset is the in-process Rust policy engine: "ok", "not_linked" (a
	// cgo-off build, which is what `dev build` ships), or the failure. A
	// not_linked engine is a fact about the build, not a fault.
	Gusset string `json:"gusset"`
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

func (a *App) Doctor(ctx context.Context) Diagnostic {
	d := Diagnostic{Platform: runtime.GOOS, Architecture: runtime.GOARCH, Binaries: map[string]bool{}, Qualification: "not_tested"}
	for name, path := range map[string]string{"broker": a.cfg.Broker, "bank": a.cfg.Bank, "verifier": a.cfg.Verifier} {
		info, err := os.Stat(path)
		d.Binaries[name] = err == nil && info.Mode().IsRegular()
	}
	gussetCtx, cancelGusset := context.WithTimeout(ctx, 5*time.Second)
	d.Gusset = gussetStatus(gussetcheck.SelfTest(gussetCtx))
	cancelGusset()
	_, err := a.credentials.Resolve("gemini")
	d.GeminiConfigured = err == nil
	c, err := a.broker()
	if err != nil {
		d.Error = err.Error()
		return d
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d.Broker, err = c.Probe(ctx)
	if err != nil {
		d.Error = err.Error()
	}
	return d
}
