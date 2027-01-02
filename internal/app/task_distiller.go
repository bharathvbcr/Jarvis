package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

// DistillInput describes a completed (or partial) run trace to distill into
// an immutable capability revision in the catalog and index in task memory.
type DistillInput struct {
	RunID             string
	Tenant            string
	Application       string
	Task              string
	CapabilityID      string
	Description       string
	Parameters        []workflow.Parameter
	Targets           map[string]workflow.Selector
	Steps             []workflow.Step
	Outputs           []workflow.OutputDecl
	Outcomes          []workflow.OutcomeDef
	Recoveries        []workflow.Recovery
	NonSensitiveVals  map[string]string
	WindowFingerprint UIFingerprint
	Scrubber          func(string) string

	operator string // who ran the discovery; see TaskRunRequest.operator
}

// ScheduleDistillation runs trajectory distillation asynchronously in a
// tracked goroutine so discovery/replay callers are not blocked.
func (a *App) ScheduleDistillation(in DistillInput) {
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	a.distillWG.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.distillWG.Done()
		entry, dedup, err := a.distillContained(in)
		if err != nil {
			a.mu.Lock()
			a.distillErrs = append(a.distillErrs, fmt.Errorf("distill run %s: %w", in.RunID, err))
			if len(a.distillErrs) > 16 {
				a.distillErrs = a.distillErrs[1:]
			}
			a.mu.Unlock()
			return
		}
		if !dedup && a.onQualificationNeeded != nil {
			a.onQualificationNeeded(entry)
		}
	}()
}

// distillContained turns a panic into an error: nobody waits on this work, so it
// must not end the host.
func (a *App) distillContained(in DistillInput) (entry catalog.Entry, dedup bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.New("distillation stopped on an internal error")
		}
	}()
	return a.DistillNow(in)
}

// WaitDistillations blocks until every scheduled distillation has finished and
// returns what failed since the last call.
func (a *App) WaitDistillations() error {
	a.distillWG.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	err := errors.Join(a.distillErrs...)
	a.distillErrs = nil
	return err
}

// rememberDiscovery keeps the scrubbed trace of a discovery for the distiller.
// A trace that finished cleanly and read something, but was never published by
// the planner, is distilled into a draft. A trace that stopped on a failure is
// kept as history only: a capability made of its first half would answer the
// same task wrongly.
func (a *App) rememberDiscovery(req DiscoveryRequest, profile Profile, e *runEntry, exec *discoveryExecutor, params []workflow.Parameter, clean func(string) string, failure error) {
	targets, steps := exec.trace()
	if len(steps) == 0 {
		return
	}
	published := exec.isPublished()
	e.mu.Lock()
	observation, capability := e.view.Observation, e.view.Capability
	e.mu.Unlock()
	if !published {
		capability = workflow.Capability{} // the view still names the last one-step program
	}
	failureReason := ""
	if failure != nil {
		failureReason = failure.Error()
	}
	fingerprint := FingerprintFromObservation(observation, clean)
	values := extractNonSensitiveStrings(profile, req.Inputs)
	// History only feeds later generalization, so a store that cannot be written
	// does not fail the discovery.
	_ = a.taskMemory.AppendTrajectory(TrajectoryRecord{
		RunID:             e.view.RunID,
		Tenant:            req.Tenant,
		Application:       profile.Application,
		Task:              req.Task,
		Mode:              "discovery",
		Succeeded:         published && failure == nil,
		FailureReason:     failureReason,
		CapabilityID:      capability.ID,
		Revision:          capability.Revision,
		Parameters:        params,
		Targets:           targets,
		Steps:             steps,
		NonSensitiveVals:  values,
		WindowFingerprint: fingerprint,
	}, clean)
	extracts := slices.ContainsFunc(steps, func(s workflow.Step) bool { return s.Kind == "extract" })
	if published || failure != nil || !extracts {
		return
	}
	a.ScheduleDistillation(DistillInput{
		RunID:             e.view.RunID,
		Tenant:            req.Tenant,
		Application:       profile.Application,
		Task:              req.Task,
		Parameters:        params,
		Targets:           targets,
		Steps:             steps,
		NonSensitiveVals:  values,
		WindowFingerprint: fingerprint,
		Scrubber:          clean,
	})
}

// DistillNow generalizes non-sensitive dynamic inputs across recorded
// trajectories for the same intent/capability while keeping profile-declared
// sensitive fields strictly bound to Sensitive:true parameters, compiles and
// validates the capability against the tenant policy, publishes an immutable
// auto-versioned revision, and updates task memory.
func (a *App) DistillNow(in DistillInput) (catalog.Entry, bool, error) {
	if strings.TrimSpace(in.Tenant) == "" {
		return catalog.Entry{}, false, errors.New("distillation requires tenant")
	}
	if len(in.Steps) == 0 {
		return catalog.Entry{}, false, errors.New("distillation requires at least one observed step")
	}
	binding, err := a.profile(in.Tenant)
	if err != nil {
		return catalog.Entry{}, false, err
	}
	if in.Application == "" {
		in.Application = binding.Profile.Application
	}
	if in.Application != binding.Profile.Application {
		return catalog.Entry{}, false, errors.New("distillation application does not match tenant profile")
	}
	clean := in.Scrubber
	if clean == nil {
		clean = a.buildTaskScrubber(binding.Profile, nil)
	}

	capID := strings.TrimSpace(in.CapabilityID)
	if capID == "" {
		capID = deriveCapabilityID(in.Application, clean(in.Task))
	}

	// Collect historical trajectories for cross-run parameter generalization.
	trajectories, err := a.taskMemory.Trajectories()
	if err != nil {
		return catalog.Entry{}, false, err
	}
	params, steps := generalizeAcrossRuns(binding.Profile, in, trajectories)

	outputs := append([]workflow.OutputDecl(nil), in.Outputs...)
	if len(outputs) == 0 {
		outputs = inferOutputsFromSteps(steps)
	}
	outcomes := append([]workflow.OutcomeDef(nil), in.Outcomes...)
	if len(outcomes) == 0 {
		outNames := make([]string, 0, len(outputs))
		for _, o := range outputs {
			outNames = append(outNames, o.Name)
		}
		outcomes = []workflow.OutcomeDef{
			{ID: "success", Kind: "success", Description: "Distilled capability completed", Outputs: outNames},
		}
	}
	finalSteps, err := finalizeDiscoverySteps(steps, outcomes)
	if err != nil {
		return catalog.Entry{}, false, err
	}

	copiedTargets := make(map[string]workflow.Selector, len(in.Targets))
	for k, v := range in.Targets {
		copiedTargets[k] = v.Clone()
	}

	desc := strings.TrimSpace(clean(in.Description))
	if desc == "" {
		desc = strings.TrimSpace(clean(in.Task))
	}
	if desc == "" {
		desc = "Distilled capability " + capID
	}

	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            capID,
		Revision:      "1",
		Application:   binding.Profile.Application,
		Description:   desc,
		Parameters:    params,
		Targets:       copiedTargets,
		Outputs:       outputs,
		Outcomes:      outcomes,
		Recoveries:    append([]workflow.Recovery(nil), in.Recoveries...),
		Steps:         finalSteps,
		Limits:        workflow.DefaultLimits(),
	}

	raw, err := json.MarshalIndent(capDoc, "", "  ")
	if err != nil {
		return catalog.Entry{}, false, err
	}
	prog, err := workflow.Compile(raw)
	if err != nil {
		return catalog.Entry{}, false, err
	}
	// Never publish a distilled capability that violates the tenant's reviewed policy.
	if err := validateProgram(prog, binding.Profile, binding.Policy, a.actsForAgent(in.operator)); err != nil {
		return catalog.Entry{}, false, fmt.Errorf("distilled capability violates policy: %w", err)
	}

	entry, dedup, err := a.putCatalogAutoVersion(prog)
	if err != nil && !errors.Is(err, catalog.ErrPublishedUnsynced) {
		return catalog.Entry{}, false, err
	}

	// Re-compile the published artifact so we index its exact revision & digest.
	publishedRaw, readErr := readBounded(entry.Path, workflow.MaxArtifactBytes)
	publishedCap := prog.Capability()
	if readErr == nil {
		if publishedProg, compErr := workflow.Compile(publishedRaw); compErr == nil {
			publishedCap = publishedProg.Capability()
		}
	}

	fp := in.WindowFingerprint
	if fp.Digest == "" {
		fp = FingerprintFromCapability(binding.Profile.WindowTitle, publishedCap)
	}

	taskDesc := strings.TrimSpace(clean(in.Task))
	descs := []string{}
	if taskDesc != "" {
		descs = append(descs, taskDesc)
	}
	if desc != "" && !slices.Contains(descs, desc) {
		descs = append(descs, desc)
	}

	memEntry := TaskMemoryEntry{
		Tenant:            in.Tenant,
		Application:       binding.Profile.Application,
		IntentHash:        IntentHash(in.Tenant, binding.Profile.Application, taskDesc),
		TaskDescriptions:  descs,
		CapabilityID:      entry.ID,
		Revision:          entry.Revision,
		CapabilitySHA256:  entry.SHA256,
		CapabilityPath:    entry.Path,
		Parameters:        append([]workflow.Parameter(nil), publishedCap.Parameters...),
		ReadOnly:          isReadOnlyCapability(publishedCap, binding.Policy.ScriptPolicy),
		WindowFingerprint: fp,
		Stability:         entry.Stability,
	}
	if upsertErr := a.taskMemory.UpsertEntry(memEntry, clean); upsertErr != nil {
		return entry, dedup, upsertErr
	}
	return entry, dedup, nil
}

// generalizeAcrossRuns merges profile-bound sensitive parameters with dynamic
// non-sensitive parameters whose values vary across multiple recorded runs.
func generalizeAcrossRuns(profile Profile, in DistillInput, history []TrajectoryRecord) ([]workflow.Parameter, []workflow.Step) {
	sensitiveByName := map[string]workflow.Parameter{}
	for _, p := range profile.Parameters {
		if p.Sensitive {
			sensitiveByName[p.Name] = p
		}
	}

	// Track distinct non-sensitive values observed per key across matching runs.
	observedVals := map[string]map[string]struct{}{}
	addVal := func(k, v string) {
		if k == "" || v == "" {
			return
		}
		if _, isSensitive := sensitiveByName[k]; isSensitive {
			return
		}
		if observedVals[k] == nil {
			observedVals[k] = map[string]struct{}{}
		}
		observedVals[k][v] = struct{}{}
	}

	for k, v := range in.NonSensitiveVals {
		addVal(k, v)
	}
	for _, tr := range history {
		if tr.Tenant != in.Tenant || tr.Application != in.Application {
			continue
		}
		if in.CapabilityID != "" && tr.CapabilityID != "" && tr.CapabilityID != in.CapabilityID {
			continue
		}
		for k, v := range tr.NonSensitiveVals {
			addVal(k, v)
		}
	}

	// Build parameter map preserving profile sensitivity strictly.
	paramMap := map[string]workflow.Parameter{}
	paramOrder := []string{}
	addParam := func(p workflow.Parameter) {
		if p.Name == "" {
			return
		}
		// Profile-declared sensitive parameters can never be downgraded.
		if sp, ok := sensitiveByName[p.Name]; ok {
			p = sp
		}
		if _, exists := paramMap[p.Name]; !exists {
			paramOrder = append(paramOrder, p.Name)
		}
		paramMap[p.Name] = p
	}

	for _, p := range in.Parameters {
		addParam(p)
	}

	// Generalize any non-sensitive key observed with 2+ distinct values across runs.
	generalizedKeys := map[string]bool{}
	// In name order, so the same runs always distill to the same document and
	// deduplicate.
	for _, k := range slices.Sorted(maps.Keys(observedVals)) {
		if len(observedVals[k]) >= 2 {
			generalizedKeys[k] = true
			addParam(workflow.Parameter{Name: k, Type: "string", Sensitive: false})
		}
	}

	// Rewrite literal step inputs whose values match a generalized non-sensitive key.
	steps := make([]workflow.Step, len(in.Steps))
	for i, s := range in.Steps {
		steps[i] = s
		if s.Kind == "set_value" && s.Input.Source == "literal" && s.Input.Literal.Type == "string" {
			lit := s.Input.Literal.Text
			for _, k := range slices.Sorted(maps.Keys(generalizedKeys)) {
				if curVal, ok := in.NonSensitiveVals[k]; ok && curVal == lit {
					steps[i].Input = workflow.Ref{Source: "input", Key: k}
					break
				}
			}
		}
		if s.Kind == "set_value" && s.Input.Source == "input" && s.Input.Key != "" {
			if sp, ok := sensitiveByName[s.Input.Key]; ok {
				addParam(sp)
			} else if _, ok := paramMap[s.Input.Key]; !ok {
				addParam(workflow.Parameter{Name: s.Input.Key, Type: "string", Sensitive: false})
			}
		}
	}

	params := make([]workflow.Parameter, 0, len(paramOrder))
	for _, name := range paramOrder {
		params = append(params, paramMap[name])
	}
	return params, steps
}

func inferOutputsFromSteps(steps []workflow.Step) []workflow.OutputDecl {
	seen := map[string]bool{}
	var out []workflow.OutputDecl
	for _, s := range steps {
		if s.Kind != "extract" || s.Output == "" || seen[s.Output] {
			continue
		}
		seen[s.Output] = true
		typ := s.OutputType
		if typ == "" {
			typ = "string"
		}
		decl := workflow.OutputDecl{
			Name:        s.Output,
			Type:        typ,
			Currency:    s.Currency,
			Description: "Extracted " + s.Output,
		}
		if typ == "money" && decl.Currency == "" {
			decl.Currency = "USD"
		}
		out = append(out, decl)
	}
	return out
}

func deriveCapabilityID(application, task string) string {
	tokens := tokenizeSemantic(task)
	if len(tokens) > 4 {
		tokens = tokens[:4]
	}
	slug := strings.Join(tokens, "-")
	if slug == "" {
		slug = "task"
	}
	prefix := strings.ReplaceAll(strings.ToLower(application), "_", "-")
	id := prefix + "." + slug
	if len(id) > 80 {
		id = id[:80]
	}
	return id
}
