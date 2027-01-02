package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	catalogSearchSchema    = `{"type":"object","properties":{"query":{"type":"string"}},"additionalProperties":false}`
	capabilityInvokeSchema = `{"type":"object","properties":{"id":{"type":"string"},"revision":{"type":"string"}},"required":["id"],"additionalProperties":false}`
)

type catalogSearchArgs struct {
	Query string `json:"query,omitempty"`
}

type capabilityInvokeArgs struct {
	ID       string `json:"id"`
	Revision string `json:"revision,omitempty"`
}

// catalogHint is a sanitized summary of an approved, human-promoted catalog
// capability used to seed discovery prompts and answer catalog_search calls.
type catalogHint struct {
	ID          string                       `json:"id"`
	Revision    string                       `json:"revision"`
	SHA256      string                       `json:"sha256"`
	Application string                       `json:"application"`
	Description string                       `json:"description"`
	Parameters  []workflow.Parameter         `json:"parameters"`
	Outputs     []workflow.OutputDecl        `json:"outputs,omitempty"`
	Outcomes    []workflow.OutcomeDef        `json:"outcomes,omitempty"`
	Targets     map[string]workflow.Selector `json:"targets,omitempty"`
	StepCount   int                          `json:"step_count"`
}

type catalogRouteMatch struct {
	admittedCapability
	Hint catalogHint
}

type catalogRouteResult struct {
	// Exact is set only when a single unambiguous approved, human-promoted
	// capability strictly matches the tenant application, input parameters,
	// and task intent.
	Exact *catalogRouteMatch
	// Plans holds the ranked execution tiers computed at admission for a live
	// Exact match.
	Plans []tierPlan
	// Hints contains all approved, human-promoted capabilities for the active
	// tenant application whose parameters are satisfied by the supplied inputs.
	Hints []catalogRouteMatch
}

// maxCatalogHints bounds what the catalog adds to one prompt or tool result.
const (
	maxCatalogHints     = 8
	maxCatalogHintBytes = 32 << 10
)

// admittedCapability is a catalog entry whose bytes are the reviewed ones and
// whose program, with the tenant's overlay applied, passes the tenant's policy.
type admittedCapability struct {
	Entry   catalog.Entry
	Program *workflow.Program
	Binding tenantBinding
}

// admitCatalogEntry is the one check between the catalog and anything that may
// run from it: the entry is not revoked, its file still has the digest it was
// registered with, and validateProgram accepts it for this tenant. Approval is a
// separate question; see approvedByPerson.
func (a *App) admitCatalogEntry(entry catalog.Entry, binding tenantBinding, unattended bool) (admittedCapability, error) {
	if entry.Status == catalog.StatusRevoked {
		return admittedCapability{}, fmt.Errorf("capability %s revision %s is revoked", entry.ID, entry.Revision)
	}
	base, err := a.Compile(entry.Path)
	if err != nil {
		return admittedCapability{}, err
	}
	if entry.SHA256 == "" || base.Digest() != entry.SHA256 {
		return admittedCapability{}, errors.New("catalog digest mismatch")
	}
	program, bound, err := a.compileForBinding(entry.Path, binding, unattended)
	if err != nil {
		return admittedCapability{}, err
	}
	return admittedCapability{Entry: entry, Program: program, Binding: bound}, nil
}

// approvedByPerson refuses an entry that is not approved, or that only an agent
// promoted.
func (a *App) approvedByPerson(entry catalog.Entry) error {
	if err := catalog.CheckUnattended(entry); err != nil {
		return err
	}
	return a.refuseAgentPromotion(entry)
}

// approvedMatch loads entry if it may run without a person choosing it.
func (a *App) approvedMatch(entry catalog.Entry, binding tenantBinding, unattended bool) (catalogRouteMatch, error) {
	if err := a.approvedByPerson(entry); err != nil {
		return catalogRouteMatch{}, err
	}
	admitted, err := a.admitCatalogEntry(entry, binding, unattended)
	if err != nil {
		return catalogRouteMatch{}, err
	}
	return catalogRouteMatch{admittedCapability: admitted, Hint: catalogHintFromCapability(entry, admitted.Program.Capability())}, nil
}

// approvedCatalogMatches returns every entry approvedMatch accepts whose
// parameters inputs can fill.
func (a *App) approvedCatalogMatches(binding tenantBinding, inputs map[string]workflow.Value, unattended bool) ([]catalogRouteMatch, error) {
	entries, err := a.Catalog().List()
	if err != nil {
		return nil, err
	}
	matches := make([]catalogRouteMatch, 0)
	for _, entry := range entries {
		m, err := a.approvedMatch(entry, binding, unattended)
		if err != nil || !catalogParametersCompatible(m.Hint.Parameters, inputs) {
			continue
		}
		matches = append(matches, m)
	}
	slices.SortFunc(matches, func(a, b catalogRouteMatch) int {
		if c := cmp.Compare(a.Entry.ID, b.Entry.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Entry.Revision, b.Entry.Revision)
	})
	return matches, nil
}

// routeDiscoveryCatalog deterministically inspects the catalog before
// agent.NewLoop starts. It filters strictly to approved, human-promoted entries
// matching the tenant application and input parameters. It only sets Exact when
// there is a single unambiguous strict match; ambiguous matches fall back to
// Hints for the decision model.
func (a *App) routeDiscoveryCatalog(binding tenantBinding, task string, inputs map[string]workflow.Value, unattended bool) (catalogRouteResult, error) {
	matches, err := a.approvedCatalogMatches(binding, inputs, unattended)
	if err != nil {
		return catalogRouteResult{}, err
	}
	res := catalogRouteResult{Hints: matches}
	if len(matches) == 0 {
		return res, nil
	}

	var exactCandidates []catalogRouteMatch
	for _, m := range matches {
		cap := m.Program.Capability()
		// A capability that changes anything needs a person to name it, not a
		// sentence that seems to.
		if !catalogParametersMatchStrict(cap.Parameters, inputs) || !isReadOnlyCapability(cap) {
			continue
		}
		if catalogTaskMatchesStrict(task, cap) {
			exactCandidates = append(exactCandidates, m)
		}
	}
	// Never auto-execute an ambiguous match.
	if len(exactCandidates) == 1 {
		exact := exactCandidates[0]
		res.Exact = &exact
	}
	return res, nil
}

// findApprovedCapability returns the approved revision of the capability with
// this ID; the catalog keeps at most one approved at a time. A revision, when
// given, must be that one.
func (a *App) findApprovedCapability(binding tenantBinding, id, revision string, unattended bool) (catalogRouteMatch, error) {
	id = strings.TrimSpace(id)
	revision = strings.TrimSpace(revision)
	if id == "" {
		return catalogRouteMatch{}, errors.New("capability id is required")
	}
	entries, err := a.Catalog().List()
	if err != nil {
		return catalogRouteMatch{}, err
	}
	refusal := fmt.Errorf("capability %q not found in catalog", id)
	for _, entry := range entries {
		if entry.ID != id || (revision != "" && entry.Revision != revision) {
			continue
		}
		m, err := a.approvedMatch(entry, binding, unattended)
		if err != nil {
			refusal = err
			continue
		}
		return m, nil
	}
	return catalogRouteMatch{}, refusal
}

// reuseCatalogSteps prepares an approved capability's steps to be frozen into
// the one being discovered. IDs get a prefix so two sources cannot collide. Only
// a straight line of steps can be continued from: a branch, or a conclusion in
// the middle, would end the new capability before its later steps. The returned
// program is those steps under their new IDs, so the evidence of this run never
// confuses them with steps discovered before.
func reuseCatalogSteps(capability workflow.Capability, startAction int) (compiledDiscoveryPlan, error) {
	if !desktopOnly(capability) {
		return compiledDiscoveryPlan{}, fmt.Errorf("capability %q has execution tiers or steps outside the application, which a discovery does not run; run it on its own with replay", capability.ID)
	}
	steps := append([]workflow.Step(nil), capability.Steps...)
	if n := len(steps); n > 0 && steps[n-1].Kind == "conclude" {
		steps = steps[:n-1]
	}
	if startAction+len(steps) > discoveryMaxActions {
		return compiledDiscoveryPlan{}, fmt.Errorf("%d action limit reached", discoveryMaxActions)
	}
	prefix := fmt.Sprintf("reuse_%02d_", startAction+1)
	reused := compiledDiscoveryPlan{Targets: map[string]workflow.Selector{}, ActionCount: len(steps), ReusePrefix: prefix}
	for i, step := range steps {
		next := ""
		if i+1 < len(steps) {
			next = steps[i+1].ID
		} else if len(capability.Steps) > len(steps) {
			next = capability.Steps[len(steps)].ID
		}
		if step.Kind == "conclude" || step.Kind == "branch" || step.Otherwise != "" || (step.Next != "" && step.Next != next) {
			return compiledDiscoveryPlan{}, fmt.Errorf("capability %q branches and cannot be continued from here; run it on its own with replay, or reuse its selectors", capability.ID)
		}
		selector, ok := capability.Targets[step.Target]
		if !ok {
			return compiledDiscoveryPlan{}, fmt.Errorf("capability %q step %q has no target", capability.ID, step.ID)
		}
		// capability_publish freezes only selectors with a reviewed ladder.
		if len(selector.Strategies) == 0 {
			return compiledDiscoveryPlan{}, fmt.Errorf("capability %q finds %q without a locator ladder, so its steps cannot be published again; run it on its own with replay, or reuse its selectors", capability.ID, step.Target)
		}
		step.ID, step.Target, step.Next = prefix+step.ID, prefix+step.Target, ""
		reused.Targets[step.Target] = selector.Clone()
		reused.Steps = append(reused.Steps, step)
	}
	if len(reused.Steps) == 0 {
		return compiledDiscoveryPlan{}, fmt.Errorf("capability %q has no steps to run", capability.ID)
	}
	execTargets := make(map[string]workflow.Selector, len(reused.Targets)+1)
	for name, selector := range reused.Targets {
		execTargets[name] = selector.Clone()
	}
	execSteps := append([]workflow.Step(nil), reused.Steps...)
	if !observingStep(execSteps[len(execSteps)-1].Kind) {
		execSteps = appendCheckpoint(execSteps, execTargets, startAction+reused.ActionCount)
	}
	reused.Capability = workflow.Capability{
		SchemaVersion: 1,
		ID:            discoveryReuseCapability,
		Revision:      fmt.Sprint(startAction + reused.ActionCount),
		Application:   capability.Application,
		Description:   "Reused " + capability.ID,
		Parameters:    append([]workflow.Parameter(nil), capability.Parameters...),
		Targets:       execTargets,
		Steps:         execSteps,
		Limits:        capability.Limits,
	}
	raw, err := json.Marshal(reused.Capability)
	if err != nil {
		return compiledDiscoveryPlan{}, err
	}
	if reused.Program, err = workflow.Compile(raw); err != nil {
		return compiledDiscoveryPlan{}, fmt.Errorf("capability %q cannot be continued from here: %w", capability.ID, err)
	}
	return reused, nil
}

func catalogParametersCompatible(params []workflow.Parameter, inputs map[string]workflow.Value) bool {
	for _, p := range params {
		v, ok := inputs[p.Name]
		if !ok {
			return false
		}
		if p.Type != "" && v.Type != "" && v.Type != p.Type {
			return false
		}
	}
	return true
}

func catalogParametersMatchStrict(params []workflow.Parameter, inputs map[string]workflow.Value) bool {
	if len(params) != len(inputs) {
		return false
	}
	return catalogParametersCompatible(params, inputs)
}

func catalogTaskMatchesStrict(task string, cap workflow.Capability) bool {
	words := strings.Fields(normalizeIntentText(task))
	if len(words) == 0 {
		return false
	}
	if strings.Join(words, " ") == normalizeIntentText(cap.Description) {
		return true
	}
	// Otherwise the task must be a plain order to run this ID. Naming the ID is
	// not enough: "do not use bank.balance" names it too, and "run bank.balance
	// and then ..." asks for more than it does.
	if words[0] == "please" {
		words = words[1:]
	}
	if len(words) < 2 || !slices.Contains([]string{"run", "execute", "invoke", "replay", "use"}, words[0]) {
		return false
	}
	words = words[1:]
	if words[0] == "capability" && len(words) > 1 {
		words = words[1:]
	}
	if strings.TrimRight(words[0], ".,:;") != strings.ToLower(cap.ID) {
		return false
	}
	// Any other word may ask for something the capability does not do ("in the
	// south branch", "twice"), and the planner can still read it.
	for _, w := range words[1:] {
		if !slices.Contains([]string{"", "please", "now", "for", "the", "this", "member"}, strings.Trim(w, ".,:;")) {
			return false
		}
	}
	return true
}

func normalizeIntentText(s string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
	return strings.Join(fields, " ")
}

func catalogHintFromCapability(entry catalog.Entry, cap workflow.Capability) catalogHint {
	targets := make(map[string]workflow.Selector, len(cap.Targets))
	for k, v := range cap.Targets {
		targets[k] = v.Clone()
	}
	return catalogHint{
		ID:          entry.ID,
		Revision:    entry.Revision,
		SHA256:      entry.SHA256,
		Application: cap.Application,
		Description: cap.Description,
		Parameters:  append([]workflow.Parameter(nil), cap.Parameters...),
		Outputs:     append([]workflow.OutputDecl(nil), cap.Outputs...),
		Outcomes:    append([]workflow.OutcomeDef(nil), cap.Outcomes...),
		Targets:     targets,
		StepCount:   len(cap.Steps),
	}
}

func filterCatalogHints(matches []catalogRouteMatch, query string) []catalogHint {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]catalogHint, 0, len(matches))
	for _, m := range matches {
		if q == "" ||
			strings.Contains(strings.ToLower(m.Hint.ID), q) ||
			strings.Contains(strings.ToLower(m.Hint.Description), q) {
			out = append(out, m.Hint)
		}
	}
	return out
}

// formatCatalogHintsForPrompt lists the approved capabilities for the first
// message, and says so when it leaves some out.
func formatCatalogHintsForPrompt(matches []catalogRouteMatch) string {
	hints := []catalogHint{}
	size := 0
	for _, m := range matches {
		raw, err := json.Marshal(m.Hint)
		if err != nil || len(hints) == maxCatalogHints || size+len(raw) > maxCatalogHintBytes {
			continue
		}
		size += len(raw)
		hints = append(hints, m.Hint)
	}
	if len(hints) == 0 {
		if len(matches) == 0 {
			return ""
		}
		return fmt.Sprintf("\n%d approved catalog capabilities exist for this application; list them with catalog_search.", len(matches))
	}
	raw, err := json.Marshal(hints)
	if err != nil {
		return ""
	}
	text := "\nApproved catalog capabilities and stable selector hints for this application (use capability_invoke or reuse these selectors): " + string(raw)
	if omitted := len(matches) - len(hints); omitted > 0 {
		text += fmt.Sprintf("\n%d more are not shown; find them with catalog_search.", omitted)
	}
	return text
}

// isReadOnlyCapability reports that no step of cap, in any tier, has to be treated
// as a change. A host command's own "read" label is not enough (stepMayChange).
func isReadOnlyCapability(cap workflow.Capability) bool {
	if len(cap.Steps) == 0 {
		return false
	}
	return !mayChange(cap.Steps) && !slices.ContainsFunc(cap.Tiers, func(t workflow.ExecutionTier) bool { return mayChange(t.Steps) })
}

// concludesInSuccess reports whether a run of c can end in a declared success,
// which the default discovery contract asks for.
func concludesInSuccess(c workflow.Capability) bool {
	for _, s := range c.Steps {
		if s.Kind == "conclude" && slices.ContainsFunc(c.Outcomes, func(o workflow.OutcomeDef) bool { return o.ID == s.Outcome && o.Kind == "success" }) {
			return true
		}
	}
	return false
}

// remapRuntimeHints copies hints for a reused capability whose target names
// carry prefix (e.g. "reuse_01_"). StartupSettleMillis is cleared because the
// target window is already open during mid-discovery capability_invoke.
func remapRuntimeHints(hints *computer.RuntimeHints, prefix string) *computer.RuntimeHints {
	if hints == nil {
		return nil
	}
	out := &computer.RuntimeHints{
		MemoryDigest:      hints.MemoryDigest,
		TargetOrder:       make(map[string][]int, len(hints.TargetOrder)),
		FallbackSelectors: make(map[string][]workflow.Selector, len(hints.FallbackSelectors)),
		AutoRecoveries:    slices.Clone(hints.AutoRecoveries),
	}
	for name, order := range hints.TargetOrder {
		out.TargetOrder[prefix+name] = slices.Clone(order)
	}
	for name, selectors := range hints.FallbackSelectors {
		cloned := make([]workflow.Selector, len(selectors))
		for i, sel := range selectors {
			cloned[i] = sel.Clone()
		}
		out.FallbackSelectors[prefix+name] = cloned
	}
	if len(out.TargetOrder) == 0 && len(out.FallbackSelectors) == 0 && len(out.AutoRecoveries) == 0 {
		return nil
	}
	return out
}

// stripReusePrefixUpdate turns observations from a capability_invoke run into a
// HintUpdate keyed by the original capability's target names. SettleMillis is
// left 0 because the window was already open.
func stripReusePrefixUpdate(l runLearning, prefix string) HintUpdate {
	u := HintUpdate{Verified: true}
	for name, rung := range l.rungs {
		orig, ok := strings.CutPrefix(name, prefix)
		if !ok || orig == "" {
			continue
		}
		if u.Rungs == nil {
			u.Rungs = map[string]int{}
		}
		u.Rungs[orig] = rung
	}
	for name, path := range l.paths {
		orig, ok := strings.CutPrefix(name, prefix)
		if !ok || orig == "" || len(path) == 0 {
			continue
		}
		if u.NativePaths == nil {
			u.NativePaths = map[string][]uint32{}
		}
		u.NativePaths[orig] = slices.Clone(path)
	}
	return u
}
