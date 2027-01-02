package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// DefaultSemanticThreshold is the minimum bounded semantic similarity score
	// required for Stage-2 semantic routing to select a cached capability.
	DefaultSemanticThreshold = 0.55

	// maxFingerprintBonus is the maximum similarity boost (+0.10) added by
	// bestSemanticSimilarity when a live UI fingerprint matches a candidate.
	maxFingerprintBonus = 0.10

	// similarityEpsilon absorbs IEEE-754 rounding at threshold/margin boundaries.
	similarityEpsilon = 1e-9

	// Route constants reported in TaskRunResult.Route.
	RouteReplayExact       = "replay_exact"
	RouteReplaySemantic    = "replay_semantic"
	RouteDiscoveryFallback = "discovery_fallback"
	RouteDiscoveryMiss     = "discovery_miss"
	RouteBlockedApproval   = "blocked_approval"
	RouteReplayNamed       = "replay_named" // the caller named the artifact
)

// routingObserveTimeout bounds a lazy read-only broker observation during routing.
var routingObserveTimeout = 2 * time.Second

// TaskRunRequest is the unified execution request for `jarvis run` and
// `jarvis.task.run`. It orchestrates cache lookup, deterministic Manvi replay,
// drift detection, and LLM discovery fallback.
type TaskRunRequest struct {
	Tenant       string                    `json:"tenant"`
	Task         string                    `json:"task"`
	Inputs       map[string]workflow.Value `json:"inputs,omitempty"`
	ContractPath string                    `json:"contract_path,omitempty"`
	CapabilityID string                    `json:"capability_id,omitempty"`
	// CapabilityPath runs this artifact and matches nothing. Task is then needed
	// only for the discovery AllowDiscovery permits after a read-only artifact
	// failed in every tier.
	CapabilityPath string `json:"capability_path,omitempty"`
	AllowDiscovery bool   `json:"allow_discovery,omitempty"`
	// Tier pins one execution tier of the capability that runs.
	Tier       string `json:"tier,omitempty"`
	PID        uint32 `json:"pid,omitempty"`
	Fault      string `json:"fault,omitempty"`
	Variant    string `json:"variant,omitempty"`
	Assisted   bool   `json:"assisted,omitempty"`
	Unattended bool   `json:"unattended,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	Fixture    string `json:"fixture,omitempty"`
	// ApprovalTokenPath lets a person at the command line promote the matched
	// revision with a signed token, checked against the workspace's trusted
	// approvers. It is not part of jarvis.task.run, and there is no way to name
	// another trust store: a caller that did would approve itself.
	ApprovalTokenPath string  `json:"-"`
	SemanticThreshold float64 `json:"semantic_threshold,omitempty"`
	TimeoutMS         int64   `json:"timeout_ms,omitempty"`
	// Mode applies to every run of the task. Empty replays a matching capability
	// in drive, as jarvis.run.start does, and discovers in dry_run, as
	// jarvis.discovery.start does: steps nobody has reviewed act only when the
	// caller says so.
	Mode computer.SessionMode `json:"mode,omitempty"`
	// operator is who the task's runs are for: empty for the App's own, or
	// OperatorAgent. The transport sets it, never the request.
	operator string
}

// TaskRunResult reports how the unified router executed the task.
// LLMCalls counts planner calls; the split decider's are in discovery.json.
type TaskRunResult struct {
	RunID        string  `json:"run_id,omitempty"`
	Tier         string  `json:"tier,omitempty"`
	Route        string  `json:"route"`
	CapabilityID string  `json:"capability_id,omitempty"`
	Revision     string  `json:"revision,omitempty"`
	Similarity   float64 `json:"similarity,omitempty"`
	FallbackFrom string  `json:"fallback_from,omitempty"`
	// FallbackReason says why an earlier tier or run was given up.
	FallbackReason string `json:"fallback_reason,omitempty"`
	LLMCalls       int    `json:"llm_calls"`
	// Mode is the mode of the run RunID names. In dry_run and guide the task was
	// not carried out.
	Mode      computer.SessionMode `json:"mode,omitempty"`
	Stability *catalog.Stability   `json:"stability,omitempty"`
}

// TaskMatch describes a candidate capability matched by the two-stage router.
type TaskMatch struct {
	Stage          string // "exact" or "semantic"
	CapabilityID   string
	Revision       string
	CapabilityPath string
	CapabilitySHA  string
	Similarity     float64
	StabilityScore float64
	ReadOnly       bool
	// Approved is set for a revision a person promoted.
	Approved  bool
	Stability *catalog.Stability
	Entry     TaskMemoryEntry
}

// TaskRunWatcher follows one run a task started until it finishes, answering
// its gates. An error stops the run and the task.
type TaskRunWatcher func(ctx context.Context, runID string) error

func (r TaskRunRequest) validate() error {
	if len(r.Task) > 8192 || strings.TrimSpace(r.Task) == "" && (r.CapabilityPath == "" || r.AllowDiscovery) {
		return errors.New("task must contain 1..8192 bytes")
	}
	if r.CapabilityPath != "" && r.CapabilityID != "" {
		return errors.New("name a capability by capability_path or by capability_id, not both")
	}
	if r.CapabilityPath == "" && r.AllowDiscovery {
		return errors.New("allow_discovery goes with capability_path; a task without one is discovered when nothing matches")
	}
	if r.AllowDiscovery && r.Unattended {
		return errors.New("an unattended task is never discovered, so allow_discovery cannot go with unattended")
	}
	if r.Tier != "" && r.CapabilityPath == "" && r.CapabilityID == "" {
		return errors.New("tier needs the capability it belongs to: name one with capability_path or capability_id")
	}
	if !(r.SemanticThreshold >= 0 && r.SemanticThreshold <= 1) { // NaN fails too
		return errors.New("semantic_threshold must be within (0,1], or 0 for the default")
	}
	if r.Mode != "" && !r.Mode.Valid() {
		return fmt.Errorf("unsupported mode %q (want dry_run, background, drive, or guide)", r.Mode)
	}
	if r.ApprovalTokenPath != "" && r.Mode != "" && !r.Mode.AllowsInput() {
		return fmt.Errorf("mode %s carries nothing out, so it takes no approval token", r.Mode)
	}
	_, err := validateTimeoutMS(r.TimeoutMS, MaxRunTimeout)
	return err
}

// discovery is the discovery a task falls back to. The task router has matched
// the catalog already, so the pre-loop catalog router does not run again.
func (r TaskRunRequest) discovery() DiscoveryRequest {
	return DiscoveryRequest{
		Tenant:           r.Tenant,
		Task:             r.Task,
		Inputs:           r.Inputs,
		PID:              r.PID,
		Provider:         r.Provider,
		Model:            r.Model,
		BaseURL:          r.BaseURL,
		Fixture:          r.Fixture,
		ContractPath:     r.ContractPath,
		TimeoutMS:        min(r.TimeoutMS, MaxDiscoveryTimeout.Milliseconds()),
		Mode:             r.Mode,
		skipCatalogRoute: true,
	}
}

// admitTask validates everything about a request that needs no match, the tenant
// profile and the planner a fallback would use included.
func (a *App) admitTask(req TaskRunRequest) (tenantBinding, error) {
	if err := req.validate(); err != nil {
		return tenantBinding{}, err
	}
	if req.ApprovalTokenPath != "" && a.actsForAgent(req.operator) {
		return tenantBinding{}, errors.New("an agent-operated task cannot use an approval token: a person promotes the capability")
	}
	if req.CapabilityPath == "" || req.AllowDiscovery {
		if _, err := a.planner(req.discovery()); err != nil {
			return tenantBinding{}, err
		}
	}
	return a.profile(req.Tenant)
}

// MatchTask executes the two-stage matcher:
//   - Stage 1: exact (tenant, application, intent_hash) or explicit capability_id.
//   - Stage 2: bounded semantic similarity with strict confidence threshold.
//
// Every candidate is validated against the tenant's Application, Parameters,
// and PolicyDocument allowlists before being returned.
func (a *App) MatchTask(req TaskRunRequest, obs *computer.Observation) (*TaskMatch, error) {
	return a.matchTask(a.ctx, req, obs, false)
}

func (a *App) matchTask(ctx context.Context, req TaskRunRequest, obs *computer.Observation, lazyObserve bool) (*TaskMatch, error) {
	binding, err := a.admitTask(req)
	if err != nil {
		return nil, err
	}
	if err := validateTaskInputs(binding.Profile, req.Inputs); err != nil {
		return nil, err
	}

	threshold := req.SemanticThreshold
	if threshold == 0 {
		threshold = DefaultSemanticThreshold
	}

	clean := a.buildTaskScrubber(binding.Profile, req.Inputs)
	scrubbedTask := clean(req.Task)
	wantHash := IntentHash(req.Tenant, binding.Profile.Application, scrubbedTask)
	obsFP := FingerprintFromObservation(obs, clean)

	candidates, err := a.collectRoutingCandidates(req.Tenant, binding)
	if err != nil {
		return nil, err
	}

	var exactMatches []TaskMatch
	var stage2 []TaskMatch

	for _, cand := range candidates {
		if cand.Application != binding.Profile.Application {
			continue
		}
		// A named capability is the only one the caller confirmed.
		if req.CapabilityID != "" && cand.CapabilityID != req.CapabilityID {
			continue
		}
		// The catalog decides what may run; task memory only finds it. An entry
		// that is unregistered, revoked or changed on disk is not a candidate.
		entry, err := a.Catalog().Get(cand.CapabilityID, cand.Revision)
		if err != nil || entry.SHA256 != cand.CapabilitySHA256 {
			continue
		}
		admitted, err := a.admitCatalogEntry(entry, binding, a.actsForAgent(req.operator))
		if err != nil || admitted.Program.ValidateInputs(req.Inputs) != nil {
			continue
		}
		prog := admitted.Program
		cand.CapabilityPath = entry.Path
		cand.Stability = a.storedStability(entry.ID, entry.Revision, entry.SHA256)
		match := TaskMatch{
			Stage:          "exact",
			CapabilityID:   cand.CapabilityID,
			Revision:       cand.Revision,
			CapabilityPath: entry.Path,
			CapabilitySHA:  entry.SHA256,
			Similarity:     1,
			StabilityScore: stabilityRankScore(cand.Stability),
			ReadOnly:       isReadOnlyCapability(prog.Capability()),
			Approved:       a.approvedByPerson(entry) == nil,
			Stability:      cand.Stability,
			Entry:          cand,
		}
		if req.CapabilityID != "" || (cand.Tenant == req.Tenant && cand.matchesPhrase(wantHash)) || catalogTaskMatchesStrict(scrubbedTask, prog.Capability()) {
			exactMatches = append(exactMatches, match)
			continue
		}
		match.Stage = "semantic"
		stage2 = append(stage2, match)
	}

	scoreStage2 := func(fp UIFingerprint) []TaskMatch {
		var matched []TaskMatch
		for i := range stage2 {
			stage2[i].Similarity = bestSemanticSimilarity(scrubbedTask, stage2[i].Entry.TaskDescriptions, fp, stage2[i].Entry.WindowFingerprint)
			if stage2[i].Similarity >= threshold {
				matched = append(matched, stage2[i])
			}
		}
		return matched
	}

	exactOut, semanticOut := preferReviewed(slices.Clone(exactMatches), scoreStage2(obsFP), req.Unattended)

	// The closest intent wins, then a revision a person approved; stability only
	// chooses between candidates that fit about equally well.
	sortMatches := func(list []TaskMatch) {
		slices.SortStableFunc(list, func(x, y TaskMatch) int {
			return cmp.Or(
				cmp.Compare(math.Round(y.Similarity*10), math.Round(x.Similarity*10)),
				approvedFirst(x, y),
				cmp.Compare(y.StabilityScore, x.StabilityScore),
				cmp.Compare(y.Similarity, x.Similarity),
				compareRevisions(y.Revision, x.Revision),
			)
		})
	}

	if len(exactOut) > 0 {
		sortMatches(exactOut)
		// Revisions of one capability compete; two capabilities under one
		// sentence are for the caller to tell apart.
		if i := slices.IndexFunc(exactOut, func(m TaskMatch) bool { return m.CapabilityID != exactOut[0].CapabilityID }); i > 0 {
			return nil, fmt.Errorf("the task matches both %s and %s; name one with capability_id (--capability-id)", exactOut[0].CapabilityID, exactOut[i].CapabilityID)
		}
		m := exactOut[0]
		return &m, nil
	}

	if lazyObserve && obs == nil && needsLiveObservation(stage2, semanticOut, threshold) {
		if liveObs := a.observeForRouter(ctx, req, binding); liveObs != nil {
			liveFP := FingerprintFromObservation(liveObs, clean)
			if liveFP.Digest != "" {
				exactOut, semanticOut = preferReviewed(slices.Clone(exactMatches), scoreStage2(liveFP), req.Unattended)
				if len(exactOut) > 0 {
					sortMatches(exactOut)
					if i := slices.IndexFunc(exactOut, func(m TaskMatch) bool { return m.CapabilityID != exactOut[0].CapabilityID }); i > 0 {
						return nil, fmt.Errorf("the task matches both %s and %s; name one with capability_id (--capability-id)", exactOut[0].CapabilityID, exactOut[i].CapabilityID)
					}
					m := exactOut[0]
					return &m, nil
				}
			}
		}
	}

	if len(semanticOut) > 0 {
		sortMatches(semanticOut)
		m := semanticOut[0]
		return &m, nil
	}
	return nil, nil
}

// needsLiveObservation reports whether a +0.10 UI fingerprint bonus from a live
// desktop observation can promote a borderline candidate past threshold or
// disambiguate between competing capabilities within 0.10 of the top score.
func needsLiveObservation(stage2, semanticMatches []TaskMatch, threshold float64) bool {
	if len(stage2) == 0 {
		return false
	}
	if len(semanticMatches) == 0 {
		for _, m := range stage2 {
			if m.Similarity > 0 && m.Similarity+maxFingerprintBonus+similarityEpsilon >= threshold {
				return true
			}
		}
		return false
	}
	topIdx := 0
	for i := 1; i < len(semanticMatches); i++ {
		if semanticMatches[i].Similarity > semanticMatches[topIdx].Similarity {
			topIdx = i
		}
	}
	topSim := semanticMatches[topIdx].Similarity
	topCapID := semanticMatches[topIdx].CapabilityID
	for _, m := range stage2 {
		if m.CapabilityID == topCapID {
			continue
		}
		if m.Similarity > 0 && m.Similarity+maxFingerprintBonus+similarityEpsilon >= topSim {
			return true
		}
	}
	return false
}

// activeSessionObservation returns a copy of the latest observation from an
// open interactive session matching the tenant, application, and PID (when
// specified). Returns nil when no active session observation is available.
func (a *App) activeSessionObservation(tenant, application string, pid uint32) *computer.Observation {
	a.mu.Lock()
	if len(a.sessions) == 0 {
		a.mu.Unlock()
		return nil
	}
	sessions := make([]*interactiveSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		if s != nil {
			sessions = append(sessions, s)
		}
	}
	a.mu.Unlock()

	var (
		best        *computer.Observation
		bestStarted time.Time
		bestID      string
	)
	for _, s := range sessions {
		s.mu.Lock()
		closed := s.closed || s.closing != ""
		s.mu.Unlock()
		if closed || s.entry == nil {
			continue
		}
		e := s.entry
		e.mu.Lock()
		obs := e.view.Observation
		finished := e.view.Finished
		eTenant := e.tenant
		eApp := e.application
		startedAt := e.startedAt
		sessionPID := e.session.EffectiveSurface().PID
		if sessionPID == 0 && obs != nil {
			sessionPID = obs.Surface.PID
		}
		var obsCopy computer.Observation
		if !finished && obs != nil && eTenant == tenant && (eApp == "" || eApp == application) && (pid == 0 || sessionPID == pid) {
			obsCopy = *obs
			obsCopy.Nodes = slices.Clone(obs.Nodes)
		} else {
			obs = nil
		}
		e.mu.Unlock()
		if obs == nil {
			continue
		}
		if best == nil || startedAt.After(bestStarted) || (startedAt.Equal(bestStarted) && s.id > bestID) {
			c := obsCopy
			best = &c
			bestStarted = startedAt
			bestID = s.id
		}
	}
	return best
}

// observeForRouter captures one bounded read-only observation for semantic
// routing, reusing an active session's latest observation when available.
// When no active session exists and req.PID == 0, it returns nil without
// spawning a synthetic bank process. Any probe error or timeout degrades
// cleanly to nil (text-only routing).
func (a *App) observeForRouter(ctx context.Context, req TaskRunRequest, binding tenantBinding) *computer.Observation {
	if obs := a.activeSessionObservation(req.Tenant, binding.Profile.Application, req.PID); obs != nil {
		return obs
	}
	if req.PID == 0 {
		return nil
	}
	if ctx == nil {
		ctx = a.ctx
	}
	if ctx.Err() != nil {
		return nil
	}
	obsCtx, cancel := context.WithTimeout(ctx, routingObserveTimeout)
	defer cancel()

	if a.routerObserveHook != nil {
		obs, err := a.routerObserveHook(obsCtx, req)
		if err != nil {
			return nil
		}
		return obs
	}

	runID, err := identifier()
	if err != nil {
		return nil
	}
	as, err := a.openAppSession(obsCtx, appSessionOptions{
		RunID:               runID,
		Application:         binding.Profile.Application,
		Tenant:              req.Tenant,
		PID:                 req.PID,
		Mode:                computer.ModeDryRun,
		ReadOnlyTargets:     binding.Profile.ReadOnlyTargets,
		WindowMatcher:       binding.Profile.windowMatcher(),
		Sandbox:             binding.Policy.CompileSandboxManifest(),
		IgnoreCleanupErrors: true,
	})
	if err != nil {
		return nil
	}
	defer as.close(nil, nil)
	obs, err := as.client.Observe(obsCtx, as.session)
	if err != nil {
		return nil
	}
	return &obs
}

func approvedFirst(x, y TaskMatch) int {
	switch {
	case x.Approved == y.Approved:
		return 0
	case x.Approved:
		return -1
	}
	return 1
}

// preferReviewed drops the matches that a better revision of the same capability
// supersedes. Anyone who can reach the host may register a draft under an
// approved ID and any revision number, so while a revision a person promoted
// still fits the task and has not drifted, no draft of that capability runs in
// its place. A drifted revision steps aside for another one, normally the draft
// distilled after the drift; an unattended task never runs a draft, so there the
// approved revision stays.
func preferReviewed(exact, semantic []TaskMatch, unattended bool) ([]TaskMatch, []TaskMatch) {
	reviewed, current := map[string]bool{}, map[string]bool{}
	for _, m := range slices.Concat(exact, semantic) {
		drifted := m.Entry.DriftedAt != ""
		reviewed[m.CapabilityID] = reviewed[m.CapabilityID] || m.Approved && (unattended || !drifted)
		current[m.CapabilityID] = current[m.CapabilityID] || !drifted
	}
	superseded := func(m TaskMatch) bool {
		if reviewed[m.CapabilityID] {
			return !m.Approved
		}
		return m.Entry.DriftedAt != "" && current[m.CapabilityID]
	}
	return slices.DeleteFunc(exact, superseded), slices.DeleteFunc(semantic, superseded)
}

// compareRevisions orders numeric revisions by value, so 10 follows 9.
func compareRevisions(a, b string) int {
	x, xErr := strconv.Atoi(a)
	y, yErr := strconv.Atoi(b)
	if xErr == nil && yErr == nil {
		return cmp.Compare(x, y)
	}
	return strings.Compare(a, b)
}

func (a *App) collectRoutingCandidates(tenant string, binding tenantBinding) ([]TaskMemoryEntry, error) {
	memEntries, err := a.taskMemory.Entries()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]TaskMemoryEntry, 0, len(memEntries))
	for _, e := range memEntries {
		if e.Tenant != "" && e.Tenant != tenant {
			continue
		}
		key := e.CapabilityID + "@" + e.Revision
		seen[key] = true
		out = append(out, e)
	}
	// Also include registered catalog entries not yet indexed in task memory.
	catEntries, listErr := a.Catalog().List()
	var partial *catalog.PartialListError
	if listErr != nil && !errors.As(listErr, &partial) {
		return nil, listErr
	}
	for _, ce := range catEntries {
		key := ce.ID + "@" + ce.Revision
		if seen[key] || ce.Status == catalog.StatusRevoked {
			continue
		}
		prog, compErr := a.Compile(ce.Path)
		if compErr != nil {
			continue
		}
		c := prog.Capability()
		if c.Application != binding.Profile.Application {
			continue
		}
		descs := []string{}
		if strings.TrimSpace(c.Description) != "" {
			descs = append(descs, c.Description)
		}
		out = append(out, TaskMemoryEntry{
			Tenant:            tenant,
			Application:       c.Application,
			IntentHash:        IntentHash(tenant, c.Application, c.Description),
			TaskDescriptions:  descs,
			CapabilityID:      ce.ID,
			Revision:          ce.Revision,
			CapabilitySHA256:  ce.SHA256,
			CapabilityPath:    ce.Path,
			Parameters:        c.Parameters,
			ReadOnly:          isReadOnlyCapability(c),
			WindowFingerprint: FingerprintFromCapability(binding.Profile.WindowTitle, c),
			Stability:         ce.Stability,
		})
	}
	return out, nil
}

// RunTask executes a task through the unified router:
//  1. Matches it against task memory and the catalog (exact, then semantic).
//  2. Runs a match by deterministic replay, with no model call.
//  3. If a read-only replay stops because a control is gone, records the drift
//     and discovers the task again.
//  4. If nothing matches, discovers the task.
//
// A capability that changes anything runs only when the caller names it, and
// its replay still stops for a person at the change. Any other replay failure
// is returned as it is: discovery would repeat work whose outcome is unknown.
// With Unattended nothing is discovered, because a discovery runs steps nobody
// has approved.
func (a *App) RunTask(ctx context.Context, req TaskRunRequest) (TaskRunResult, error) {
	return a.RunTaskWatched(ctx, req, nil)
}

// RunTaskWatched is RunTask with a watcher for each run it starts.
func (a *App) RunTaskWatched(ctx context.Context, req TaskRunRequest, watch TaskRunWatcher) (TaskRunResult, error) {
	if err := errors.Join(a.ctx.Err(), ctx.Err()); err != nil {
		return TaskRunResult{}, err
	}
	binding, err := a.admitTask(req)
	if err != nil {
		return TaskRunResult{}, err
	}
	named := req.CapabilityPath != ""
	var match *TaskMatch
	if named {
		match, err = a.namedCapability(req, binding)
	} else {
		match, err = a.matchTask(ctx, req, nil, true)
	}
	if err != nil {
		return TaskRunResult{}, err
	}
	if match == nil {
		if req.CapabilityID != "" {
			return TaskRunResult{}, fmt.Errorf("no registered revision of capability %s accepts these inputs for tenant %s", req.CapabilityID, req.Tenant)
		}
		return a.discoverTask(ctx, req, binding.Profile, watch, TaskRunResult{Route: RouteDiscoveryMiss})
	}
	res := TaskRunResult{
		Route:        RouteReplaySemantic,
		CapabilityID: match.CapabilityID,
		Revision:     match.Revision,
		Similarity:   match.Similarity,
		Stability:    match.Stability,
	}
	if match.Stage == "exact" {
		res.Route = RouteReplayExact
	}
	if named {
		res.Route = RouteReplayNamed
	}
	if err := a.admitTaskMatch(req, match); err != nil {
		res.Route = RouteBlockedApproval
		return res, err
	}
	contractPath := req.ContractPath
	if contractPath == "" {
		if contractPath, err = a.contractForTask(match.CapabilityID, req.Inputs); err != nil {
			return res, err
		}
	}
	prog, err := a.Compile(match.CapabilityPath)
	if err != nil {
		return res, err
	}
	start := StartRequest{
		CapabilityPath: match.CapabilityPath,
		ContractPath:   contractPath,
		Tenant:         req.Tenant,
		Inputs:         req.Inputs,
		PID:            req.PID,
		Fault:          req.Fault,
		Variant:        req.Variant,
		Assisted:       req.Assisted,
		TimeoutMS:      req.TimeoutMS,
		Mode:           req.Mode,
		Tier:           req.Tier,
	}
	seeded := seededRun(start)
	view, replayErr := a.executeReplayForRouter(ctx, prog, start, req.operator, routerWait{watch: watch, stopOnDrift: match.ReadOnly && !req.Assisted && (!named || req.AllowDiscovery), stopOnPause: req.Unattended && watch == nil})
	res.RunID, res.Mode, res.Tier, res.FallbackReason = view.RunID, view.Mode, view.ExecutionTier, view.FallbackReason
	res.Stability = a.storedStability(match.CapabilityID, match.Revision, match.CapabilitySHA)
	succeeded := replayErr == nil && replaySucceeded(view)
	failureReason := ""
	if !succeeded {
		failureReason = replayFailureReason(view, replayErr)
	}
	if req.Mode != "" && !req.Mode.AllowsInput() {
		// The replay sent no input. Whatever it found says nothing about the
		// capability, so nothing is learned from it and nothing follows it.
		if replayErr == nil && !succeeded {
			replayErr = errors.New(failureReason)
		}
		return res, errors.Join(ctx.Err(), replayErr)
	}
	clean := a.buildTaskScrubber(binding.Profile, req.Inputs)
	if view.RunID != "" && !named {
		// History only feeds later generalization; the run stands without it.
		_ = a.taskMemory.AppendTrajectory(TrajectoryRecord{
			RunID:             view.RunID,
			Tenant:            req.Tenant,
			Application:       binding.Profile.Application,
			Task:              req.Task,
			Mode:              "replay",
			Succeeded:         succeeded,
			FailureReason:     failureReason,
			CapabilityID:      match.CapabilityID,
			Revision:          match.Revision,
			NonSensitiveVals:  extractNonSensitiveStrings(binding.Profile, req.Inputs),
			WindowFingerprint: FingerprintFromObservation(view.Observation, clean),
		}, clean)
	}
	if succeeded {
		// The new phrasing is not learned: it would match the same way next time
		// anyway, and learning it would let one loose match vouch for the next.
		if !seeded && !named {
			_ = a.taskMemory.SetDrifted(match.Entry, false)
		}
		return res, nil
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if replayErr == nil {
		replayErr = errors.New(failureReason)
	}
	if named {
		// The caller chose this artifact, so only the caller's leave discovers it
		// again. A run that did not end in a plain failure is for a person.
		if !req.AllowDiscovery || seeded || !match.ReadOnly || !(replayDrifted(view) || view.State.Phase == workflow.Failed) {
			return res, replayErr
		}
		return a.discoverTask(ctx, req, binding.Profile, watch, TaskRunResult{
			Route:          RouteDiscoveryFallback,
			CapabilityID:   match.CapabilityID,
			Revision:       match.Revision,
			FallbackFrom:   view.RunID,
			FallbackReason: failureReason,
			Stability:      res.Stability,
		})
	}
	if !replayDrifted(view) {
		return res, replayErr
	}
	drift := fmt.Errorf("replay of %s revision %s could not find one of its controls", match.CapabilityID, match.Revision)
	switch {
	case seeded:
		return res, fmt.Errorf("%w; discovery does not reproduce the seeded fault or variant, so it was not tried", drift)
	case !match.ReadOnly:
		return res, fmt.Errorf("%w; it changes the account, so a person has to look before anything runs again", drift)
	}
	if err := a.taskMemory.SetDrifted(match.Entry, true); err != nil {
		drift = errors.Join(drift, err)
	}
	if req.Unattended {
		return res, fmt.Errorf("%w; an unattended task is not discovered again, because its steps would run without approval", drift)
	}
	return a.discoverTask(ctx, req, binding.Profile, watch, TaskRunResult{
		Route:        RouteDiscoveryFallback,
		CapabilityID: match.CapabilityID,
		Revision:     match.Revision,
		FallbackFrom: view.RunID,
		Stability:    res.Stability,
	})
}

// namedCapability is the match for an artifact the caller named by path. The
// same policy admits it, but nothing about it is indexed for later tasks.
func (a *App) namedCapability(req TaskRunRequest, binding tenantBinding) (*TaskMatch, error) {
	p, _, err := a.compileForBinding(req.CapabilityPath, binding, a.actsForAgent(req.operator))
	if err != nil {
		return nil, err
	}
	if err := p.ValidateInputs(req.Inputs); err != nil {
		return nil, err
	}
	c := p.Capability()
	return &TaskMatch{
		CapabilityID:   c.ID,
		Revision:       c.Revision,
		CapabilityPath: req.CapabilityPath,
		CapabilitySHA:  p.Digest(),
		ReadOnly:       isReadOnlyCapability(c),
	}, nil
}

// admitTaskMatch applies the approval gates to a matched capability before
// anything runs.
func (a *App) admitTaskMatch(req TaskRunRequest, match *TaskMatch) error {
	if !match.ReadOnly {
		if req.CapabilityPath == "" && req.CapabilityID != match.CapabilityID {
			return fmt.Errorf("mutating capability %s revision %s contains change-effect steps and requires exact capability_id confirmation and human approval", match.CapabilityID, match.Revision)
		}
		if req.ApprovalTokenPath != "" {
			if _, err := a.PromoteCatalogWithToken(match.CapabilityID, match.Revision, req.ApprovalTokenPath, ""); err != nil {
				return fmt.Errorf("mutating capability %s revision %s approval token rejected: %w", match.CapabilityID, match.Revision, err)
			}
		}
	}
	if !req.Unattended {
		return nil
	}
	if err := a.RequireApprovedForUnattended(match.CapabilityPath); err != nil {
		return fmt.Errorf("capability %s revision %s blocked for unattended execution: %w", match.CapabilityID, match.Revision, err)
	}
	if err := a.RequireValidHintsForUnattended(match.CapabilityPath, req.Tenant); err != nil {
		return fmt.Errorf("capability %s revision %s blocked for unattended execution: %w", match.CapabilityID, match.Revision, err)
	}
	return nil
}

// discoverTask runs a discovery for the task and schedules distillation of what
// it published. res carries what is already known about the route.
func (a *App) discoverTask(ctx context.Context, req TaskRunRequest, profile Profile, watch TaskRunWatcher, res TaskRunResult) (TaskRunResult, error) {
	if req.Unattended {
		return res, errors.New("no approved capability matches this task, and an unattended task is not discovered: its steps would run without approval")
	}
	view, err := a.executeDiscoveryForRouter(ctx, req.discovery(), req.operator, routerWait{watch: watch})
	res.RunID, res.Mode = view.RunID, view.Mode
	res.LLMCalls = discoveryLLMCalls(view)
	if err == nil && view.Error != "" {
		err = errors.New(view.Error)
	}
	if err != nil {
		return res, err
	}
	if view.Mode != "" && !view.Mode.AllowsInput() {
		return res, nil // a plan, or guidance; nothing was discovered to distill
	}
	found := view.Capability
	if found.ID == "" || isDiscoveryProgram(found.ID) || len(found.Steps) == 0 {
		// A single plain command runs without publishing a capability.
		return res, nil
	}
	res.CapabilityID, res.Revision = found.ID, found.Revision
	clean := a.buildTaskScrubber(profile, req.Inputs)
	a.ScheduleDistillation(DistillInput{
		operator:          req.operator,
		RunID:             view.RunID,
		Tenant:            req.Tenant,
		Application:       profile.Application,
		Task:              req.Task,
		CapabilityID:      found.ID,
		Description:       found.Description,
		Parameters:        found.Parameters,
		Targets:           found.Targets,
		Steps:             found.Steps,
		Outputs:           found.Outputs,
		Outcomes:          found.Outcomes,
		Recoveries:        found.Recoveries,
		NonSensitiveVals:  extractNonSensitiveStrings(profile, req.Inputs),
		WindowFingerprint: FingerprintFromObservation(view.Observation, clean),
		Scrubber:          clean,
	})
	return res, nil
}

func (a *App) executeReplayForRouter(ctx context.Context, p *workflow.Program, req StartRequest, operator string, wait routerWait) (RunView, error) {
	if a.routerReplayHook != nil {
		view, err := a.routerReplayHook(ctx, req)
		a.recordReplayOutcome(p, view) // execute does this for a real run
		return view, err
	}
	id, err := a.StartWithOperator(req, operator)
	if err != nil {
		return RunView{}, err
	}
	return a.awaitTaskRun(ctx, id, wait)
}

func (a *App) executeDiscoveryForRouter(ctx context.Context, req DiscoveryRequest, operator string, wait routerWait) (RunView, error) {
	if a.routerDiscoveryHook != nil {
		return a.routerDiscoveryHook(ctx, req)
	}
	id, err := a.DiscoverWithOperator(req, operator)
	if err != nil {
		return RunView{}, err
	}
	return a.awaitTaskRun(ctx, id, wait)
}

type routerWait struct {
	watch TaskRunWatcher
	// stopOnDrift cancels a run paused because a control is gone. The engine
	// holds such a run for a person, and the router has something better to do.
	stopOnDrift bool
	// stopOnPause cancels a run paused for any reason when nobody can answer.
	stopOnPause bool
}

const (
	taskRunPoll        = 100 * time.Millisecond
	taskRunCancelGrace = 35 * time.Second
)

// awaitTaskRun waits for a run the router started. The run belongs to the task,
// so it is cancelled when the task is, and never left behind.
func (a *App) awaitTaskRun(ctx context.Context, id string, wait routerWait) (RunView, error) {
	e, err := a.entry(id)
	if err != nil {
		return RunView{}, err
	}
	if report, ok := ctx.Value(taskRunIDKey{}).(func(string)); ok {
		report(id)
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	var watched chan error
	if wait.watch != nil {
		watched = make(chan error, 1)
		go func() { watched <- wait.watch(watchCtx, id) }()
	}
	var watchErr error
	var grace <-chan time.Time
	stop := func() {
		if grace == nil {
			e.cancel()
			grace = time.After(taskRunCancelGrace)
		}
	}
	ticker := time.NewTicker(taskRunPoll)
	defer ticker.Stop()
	done := ctx.Done()
	for {
		select {
		case <-e.done:
			if watched != nil {
				watchErr = <-watched // it ends with the run
			}
			view, err := a.Get(id)
			return view, errors.Join(watchErr, err)
		case watchErr = <-watched:
			watched = nil
			if watchErr != nil {
				stop()
			}
		case <-done:
			done = nil
			stop()
		case <-grace:
			view, _ := a.Get(id)
			return view, errors.Join(ctx.Err(), watchErr, fmt.Errorf("run %s did not finish within %s of being cancelled", id, taskRunCancelGrace))
		case <-ticker.C:
			e.mu.Lock()
			run := e.run
			e.mu.Unlock()
			if run == nil {
				continue
			}
			state := run.Snapshot()
			if state.Phase == workflow.Paused && (wait.stopOnPause || wait.stopOnDrift && state.Cause == workflow.FailureAmbiguousTarget) {
				stop()
			}
		}
	}
}

func discoveryLLMCalls(view RunView) int {
	if view.DiscoveryProgress == nil {
		return 0
	}
	return view.DiscoveryProgress.ModelSteps
}

func replayFailureReason(view RunView, err error) string {
	switch {
	case view.Error != "":
		return view.Error
	case err != nil:
		return err.Error()
	case view.State.Reason != "":
		return view.State.Reason
	case view.Report == nil:
		return "independent verification did not run"
	case view.Report.Verdict != "passed":
		return "independent verification: " + view.Report.Verdict
	}
	return "run ended " + string(view.State.Phase)
}

var bankMember = regexp.MustCompile(`^[Mm]-?([0-9]{1,9})$`)

// contractForTask picks the independent acceptance contract of a bundled
// scenario. A contract states the expected answer, so there is none to guess
// for any other capability or member: the caller has to name one.
func (a *App) contractForTask(capabilityID string, inputs map[string]workflow.Value) (string, error) {
	path := ""
	switch capabilityID {
	case "bank.balance":
		if m := bankMember.FindStringSubmatch(inputs["member_id"].Text); m != nil {
			path = "scenarios/balance-m" + m[1] + ".contract.json"
		}
	case "bank.create-subaccount":
		path = "scenarios/subaccount.contract.json"
	}
	if path != "" {
		if _, err := readBounded(a.resolve(path), workflow.MaxArtifactBytes); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no acceptance contract is known for %s with these inputs; name one with contract_path (--contract)", capabilityID)
}

// extractNonSensitiveStrings keeps the string inputs the profile declares
// non-sensitive. Everything else, undeclared names included, stays out of task
// memory.
func extractNonSensitiveStrings(profile Profile, inputs map[string]workflow.Value) map[string]string {
	var out map[string]string
	for _, p := range profile.Parameters {
		v, ok := inputs[p.Name]
		if p.Sensitive || !ok || v.Type != "string" || strings.TrimSpace(v.Text) == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[p.Name] = v.Text
	}
	return out
}

// --- Bounded deterministic semantic similarity ---

var semanticStopwords = map[string]bool{
	"a": true, "an": true, "the": true, "for": true, "of": true, "to": true,
	"in": true, "on": true, "and": true, "or": true, "with": true, "please": true,
	"return": true, "as": true, "is": true, "it": true, "from": true, "by": true,
}

var semanticSynonyms = map[string]string{
	"check":       "get",
	"lookup":      "get",
	"look":        "get",
	"fetch":       "get",
	"retrieve":    "get",
	"read":        "get",
	"show":        "get",
	"view":        "get",
	"find":        "get",
	"query":       "get",
	"inspect":     "get",
	"checking":    "account",
	"savings":     "account",
	"member":      "account",
	"customer":    "account",
	"user":        "account",
	"funds":       "balance",
	"amount":      "balance",
	"money":       "balance",
	"usd":         "balance",
	"balances":    "balance",
	"create":      "new",
	"open":        "new",
	"add":         "new",
	"make":        "new",
	"subaccounts": "subaccount",
}

func tokenizeSemantic(text string) []string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, text)
	raw := strings.Fields(cleaned)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if len(tok) <= 1 || semanticStopwords[tok] {
			continue
		}
		if canon, ok := semanticSynonyms[tok]; ok {
			tok = canon
		}
		out = append(out, tok)
	}
	return out
}

func tokenCosineSimilarity(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	freqA := map[string]float64{}
	freqB := map[string]float64{}
	for _, t := range a {
		freqA[t]++
	}
	for _, t := range b {
		freqB[t]++
	}
	var dot, normA, normB float64
	for t, va := range freqA {
		normA += va * va
		if vb, ok := freqB[t]; ok {
			dot += va * vb
		}
	}
	for _, vb := range freqB {
		normB += vb * vb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func trigramSimilarity(a, b string) float64 {
	grams := func(s string) map[string]struct{} {
		norm := strings.Join(tokenizeSemantic(s), " ")
		res := map[string]struct{}{}
		if len(norm) < 3 {
			if norm != "" {
				res[norm] = struct{}{}
			}
			return res
		}
		for i := 0; i <= len(norm)-3; i++ {
			res[norm[i:i+3]] = struct{}{}
		}
		return res
	}
	ga, gb := grams(a), grams(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	inter := 0
	for g := range ga {
		if _, ok := gb[g]; ok {
			inter++
		}
	}
	union := len(ga) + len(gb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func fingerprintSimilarity(a, b UIFingerprint) float64 {
	if a.Digest == "" || b.Digest == "" {
		return 0
	}
	if a.Digest == b.Digest {
		return 1.0
	}
	var score float64
	if a.WindowTitle != "" && strings.EqualFold(a.WindowTitle, b.WindowTitle) {
		score += 0.4
	}
	if len(a.ControlLabels) > 0 && len(b.ControlLabels) > 0 {
		setB := make(map[string]struct{}, len(b.ControlLabels))
		for _, l := range b.ControlLabels {
			setB[strings.ToLower(l)] = struct{}{}
		}
		inter := 0
		for _, l := range a.ControlLabels {
			if _, ok := setB[strings.ToLower(l)]; ok {
				inter++
			}
		}
		union := len(a.ControlLabels) + len(b.ControlLabels) - inter
		if union > 0 {
			score += 0.6 * (float64(inter) / float64(union))
		}
	}
	return clamp01(score)
}

func bestSemanticSimilarity(query string, descriptions []string, obsFP, candFP UIFingerprint) float64 {
	qTokens := tokenizeSemantic(query)
	if len(qTokens) == 0 || len(descriptions) == 0 {
		return 0
	}
	bestText := 0.0
	for _, desc := range descriptions {
		dTokens := tokenizeSemantic(desc)
		tokSim := tokenCosineSimilarity(qTokens, dTokens)
		triSim := trigramSimilarity(query, desc)
		combined := 0.75*tokSim + 0.25*triSim
		if combined > bestText {
			bestText = combined
		}
	}
	if bestText == 0 {
		return 0
	}
	fpSim := fingerprintSimilarity(obsFP, candFP)
	if fpSim > 0 {
		// Bounded UI fingerprint bonus (up to +0.10, never exceeding 1.0).
		return clamp01(bestText + 0.10*fpSim)
	}
	return clamp01(bestText)
}
