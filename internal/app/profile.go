package app

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// BankApplication is the synthetic bank. North and south are layouts of it,
// not separate applications.
const BankApplication = "jarvis-bank"

// InputsApplication is Vani's contact catalog. It is not a tenant of the bank.
const InputsApplication = "vani"

// ProfileKindInputs marks a profile the desktop loader must refuse. An empty
// window title is not this marker and is not a successful desktop load.
const ProfileKindInputs = "inputs"

// ProfileKindBrowser marks a browser-only profile loaded for browser surface
// operations (such as blind file injection into web forms). The desktop loader
// refuses it so browser-only profiles can never attach to OS windows.
const ProfileKindBrowser = "browser"

// ErrDesktopRefusesInputs is returned by the desktop loader. Drift and qualify
// load profiles through that loader, so an inputs profile cannot be admitted
// by leaving its window title empty.
var ErrDesktopRefusesInputs = errors.New("desktop loader refuses an inputs profile")

// Profiles select a tenant/platform surface. Their policy can only narrow the
// reviewed application policy loaded from policies/<application>.json.
//
// A tenant runs many capabilities but an overlay specializes exactly one, which
// it names by capability_id and revision. Profiles therefore carry a set of
// overlays and each compile applies only the one naming that capability; a
// capability no overlay names compiles from the reviewed base. Overlay is the
// single-entry shorthand and is equivalent to a one-element Overlays.
//
// Kind "inputs" is a different loader (no window, no broker, no discovery).
// profile stays the desktop loader and refuses that kind.
type Profile struct {
	SchemaVersion     int                  `json:"schema_version"`
	Tenant            string               `json:"tenant"`
	Application       string               `json:"application"`
	Policy            string               `json:"policy"`
	Platforms         []string             `json:"platforms"`
	WindowTitle       string               `json:"window_title,omitempty"`
	WindowMatcher     *WindowMatcher       `json:"window_matcher,omitempty"`
	ReadOnlyTargets   []computer.Selector  `json:"read_only_targets"`
	Overlay           string               `json:"overlay,omitempty"`
	Overlays          []string             `json:"overlays,omitempty"`
	Kind              string               `json:"kind,omitempty"`
	InputsApplication string               `json:"inputs_application,omitempty"`
	Parameters        []workflow.Parameter `json:"parameters,omitempty"`
	ScriptPolicy      *ScriptPolicy        `json:"script_policy,omitempty"`
}

func (p Profile) windowMatcher() WindowMatcher {
	if p.WindowMatcher != nil {
		return *p.WindowMatcher
	}
	return WindowMatcher{Title: p.WindowTitle}
}

func validTenantID(tenant string) error {
	if tenant == "" || strings.Contains(tenant, "/") || strings.Contains(tenant, `\`) || strings.Contains(tenant, "..") || !parameterName.MatchString(tenant) {
		return errors.New("unknown tenant binding: invalid profile name")
	}
	return nil
}

// tenantOverlay is one reviewed specialization and the exact bytes it was read
// from, so evidence records what was applied rather than a re-serialization.
type tenantOverlay struct {
	Path    string
	Bytes   []byte
	Overlay workflow.Overlay
}

type tenantBinding struct {
	Profile      Profile
	Policy       PolicyDocument
	PolicyBytes  []byte
	PolicySHA256 string
	BindingBytes []byte
	// Overlays holds every reviewed specialization this tenant declares.
	Overlays []tenantOverlay
	// The remaining fields describe the overlay selected for one compile and
	// stay empty until compileForTenant chooses one.
	OverlayPath  string
	OverlayBytes []byte
	Overlay      *workflow.Overlay
}

// overlayFor returns the reviewed specialization naming this exact capability
// revision. Selection is by identity, never by position, so adding an overlay
// for one capability cannot change how another compiles.
func (b tenantBinding) overlayFor(id, revision string) (tenantOverlay, bool) {
	for _, o := range b.Overlays {
		if o.Overlay.CapabilityID == id && o.Overlay.Revision == revision {
			return o, true
		}
	}
	return tenantOverlay{}, false
}

// profile is the only desktop profile loader. Everything a run, discovery, drift
// or qualification may do is checked here against the reviewed policy; the
// application's adapter can then only refuse the binding or narrow it.
func (a *App) profile(tenant string) (tenantBinding, error) {
	var out tenantBinding
	if err := validTenantID(tenant); err != nil {
		return out, err
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "profiles", tenant+".json"), 1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("unknown tenant binding %q", tenant)
		}
		return out, err
	}
	var p Profile
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return out, err
	}
	if p.SchemaVersion != 1 || p.Tenant != tenant || p.Application == "" {
		return out, errors.New("profile identity mismatch")
	}
	// An inputs profile is refused here even when its window title is empty.
	// Empty is not rewritten into a successful inputs load.
	if p.Kind == ProfileKindInputs {
		return out, ErrDesktopRefusesInputs
	}
	if p.Kind != "" {
		return out, errors.New("unknown profile kind")
	}
	if p.WindowTitle != "" && p.WindowMatcher != nil {
		return out, errors.New("profile cannot specify both window_title and window_matcher")
	}
	matcher := p.windowMatcher()
	if err = matcher.validate(); err != nil {
		return out, errors.New("profile identity mismatch")
	}
	if err = validateParameterList(p.Parameters, false); err != nil {
		return out, err
	}
	if p.InputsApplication != "" {
		inputsBinding, err := a.inputsProfile(p.InputsApplication)
		if err != nil {
			return out, fmt.Errorf("profile inputs_application %q: %w", p.InputsApplication, err)
		}
		merged, err := mergeInputsParameters(p.Parameters, inputsBinding.Profile.Parameters)
		if err != nil {
			return out, err
		}
		p.Parameters = merged
	}
	if p.Policy == "" {
		p.Policy = p.Application
	}
	if p.Policy != p.Application {
		return out, errors.New("profile policy reference must match application")
	}
	supported := false
	for _, platform := range p.Platforms {
		if platform == runtime.GOOS {
			supported = true
		}
	}
	if !supported {
		return out, errors.New("profile does not support this platform")
	}
	policy, policyBytes, policySHA, err := a.loadPolicy(p.Policy)
	if err != nil {
		return out, err
	}
	if policy.Application != p.Application {
		return out, errors.New("profile application does not match reviewed policy")
	}
	if !policy.AllowsWindowMatcher(matcher) {
		return out, fmt.Errorf("profile window %s is outside reviewed policy", matcher.describe())
	}
	for _, target := range p.ReadOnlyTargets {
		if !policy.AllowsReadOnly(target) {
			return out, fmt.Errorf("binding attempts to widen input policy for %s", target.Name)
		}
	}
	if p.ScriptPolicy != nil {
		// From here on policy.ScriptPolicy is the tenant's, never the wider base.
		if policy.ScriptPolicy, err = narrowScriptPolicy(policy.ScriptPolicy, p.ScriptPolicy.narrowing()); err != nil {
			return out, fmt.Errorf("profile script_policy: %w", err)
		}
	}
	if err = policy.ScriptPolicy.keepsOutOfPrivateState(a.cfg.Root); err != nil {
		return out, err
	}
	out = tenantBinding{Profile: p, Policy: policy, PolicyBytes: policyBytes, PolicySHA256: policySHA, BindingBytes: raw}
	paths := p.Overlays
	if p.Overlay != "" {
		paths = append([]string{p.Overlay}, paths...)
	}
	for _, path := range paths {
		overlayRaw, err := readBounded(a.resolve(path), workflow.MaxArtifactBytes)
		if err != nil {
			return out, err
		}
		o, err := workflow.DecodeOverlay(overlayRaw)
		if err != nil {
			return out, err
		}
		if o.Tenant != p.Tenant {
			return out, errors.New("overlay tenant does not match profile")
		}
		if err = assertOverlayWithinPolicy(o, policy); err != nil {
			return out, err
		}
		// Two overlays naming one capability revision would make the applied
		// specialization depend on ordering. Refuse rather than pick.
		if _, duplicate := out.overlayFor(o.CapabilityID, o.Revision); duplicate {
			return out, fmt.Errorf("tenant declares two overlays for %s revision %s", o.CapabilityID, o.Revision)
		}
		out.Overlays = append(out.Overlays, tenantOverlay{Path: path, Bytes: overlayRaw, Overlay: o})
	}
	return a.adapterFor(p.Application).NarrowBinding(a, out)
}

// browserProfile loads a reviewed profile for browser-surface operations. It
// accepts either a kind="browser" profile (which has no OS window and relies on
// Policy.AllowedOrigins) or a hybrid desktop+browser profile loaded via profile().
func (a *App) browserProfile(tenant string) (tenantBinding, error) {
	var out tenantBinding
	if err := validTenantID(tenant); err != nil {
		return out, err
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "profiles", tenant+".json"), 1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("unknown tenant binding %q", tenant)
		}
		return out, err
	}
	var p Profile
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return out, err
	}
	if p.Kind != ProfileKindBrowser {
		return a.profile(tenant)
	}
	if p.SchemaVersion != 1 || p.Tenant != tenant || p.Application == "" {
		return out, errors.New("profile identity mismatch")
	}
	if p.WindowTitle != "" || p.WindowMatcher != nil {
		return out, errors.New("browser profile must not declare a desktop window matcher")
	}
	if err = validateParameterList(p.Parameters, false); err != nil {
		return out, err
	}
	if p.InputsApplication != "" {
		inputsBinding, err := a.inputsProfile(p.InputsApplication)
		if err != nil {
			return out, fmt.Errorf("profile inputs_application %q: %w", p.InputsApplication, err)
		}
		merged, err := mergeInputsParameters(p.Parameters, inputsBinding.Profile.Parameters)
		if err != nil {
			return out, err
		}
		p.Parameters = merged
	}
	if p.Policy == "" {
		p.Policy = p.Application
	}
	if p.Policy != p.Application {
		return out, errors.New("profile policy reference must match application")
	}
	supported := false
	for _, platform := range p.Platforms {
		if platform == runtime.GOOS {
			supported = true
		}
	}
	if !supported {
		return out, errors.New("profile does not support this platform")
	}
	policy, policyBytes, policySHA, err := a.loadPolicy(p.Policy)
	if err != nil {
		return out, err
	}
	if policy.Application != p.Application {
		return out, errors.New("profile application does not match reviewed policy")
	}
	if len(policy.AllowedOrigins) == 0 {
		return out, errors.New("browser profile policy requires at least one allowed origin")
	}
	out = tenantBinding{Profile: p, Policy: policy, PolicyBytes: policyBytes, PolicySHA256: policySHA, BindingBytes: raw}
	return a.adapterFor(p.Application).NarrowBinding(a, out)
}

// mergeInputsParameters appends reviewed sensitive parameters from an inputs
// catalog onto a desktop profile's parameter list without allowing the desktop
// profile to weaken sensitivity or redefine a parameter with a conflicting type.
func mergeInputsParameters(base, catalog []workflow.Parameter) ([]workflow.Parameter, error) {
	out := make([]workflow.Parameter, 0, len(base)+len(catalog))
	existing := make(map[string]workflow.Parameter, len(base))
	for _, p := range base {
		out = append(out, p)
		existing[p.Name] = p
	}
	for _, p := range catalog {
		if prev, ok := existing[p.Name]; ok {
			if prev != p {
				return nil, fmt.Errorf("profile parameter %q conflicts with inputs catalog", p.Name)
			}
			continue
		}
		out = append(out, p)
		existing[p.Name] = p
	}
	return out, nil
}

// assertOverlayWithinPolicy refuses overlay target rungs outside the reviewed
// allowlists. Overlays may only replace ladders with already-permitted selectors.
func assertOverlayWithinPolicy(o workflow.Overlay, policy PolicyDocument) error {
	for name, sel := range o.Targets {
		for i, rung := range sel.Ladder() {
			want := policySelectorFromWorkflow(rung)
			if policy.containsSelector(policy.ReadOnlyTargets, want) || policy.containsSelector(policy.EditableFields, want) {
				continue
			}
			return fmt.Errorf("overlay target %s rung %d widens policy with %s", name, i, want.label())
		}
	}
	if o.ScriptPolicy != nil {
		if _, err := narrowScriptPolicy(policy.ScriptPolicy, overlayNarrowing(*o.ScriptPolicy)); err != nil {
			return fmt.Errorf("overlay script_policy: %w", err)
		}
	}
	return nil
}

func validateProgram(p *workflow.Program, profile Profile, policy PolicyDocument, unattended bool) error {
	c := p.Capability()
	if err := validateSteps(c.Steps, c.Targets, profile, policy, unattended); err != nil {
		return err
	}
	for _, tier := range c.Tiers {
		targets := maps.Clone(c.Targets)
		if targets == nil {
			targets = map[string]workflow.Selector{}
		}
		maps.Copy(targets, tier.Targets)
		if err := validateSteps(tier.Steps, targets, profile, policy, unattended); err != nil {
			return fmt.Errorf("tier %s: %w", tier.Name, err)
		}
	}
	return nil
}

func validateSteps(steps []workflow.Step, targets map[string]workflow.Selector, profile Profile, policy PolicyDocument, unattended bool) error {
	for _, step := range steps {
		if step.Kind == "conclude" {
			if !policy.AllowsStepKind(step.Kind) {
				return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
			}
			continue
		}
		if !policy.AllowsStepKind(step.Kind) {
			return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
		}
		if !policy.AllowsEffect(step.Effect) {
			return fmt.Errorf("step %s uses effect %q outside reviewed policy", step.ID, step.Effect)
		}
		if unattended && !policy.UnattendedChange && stepMayChange(step, policy.ScriptPolicy) {
			return fmt.Errorf("step %s requires unattended_change=true for unattended execution", step.ID)
		}
		if step.Kind == "key_chord" && step.Effect != "change" {
			return fmt.Errorf("step %s: a key chord reaches the whole application and must have effect change", step.ID)
		}
		if step.IsScript() || workflow.IsOffDesktopStepKind(step.Kind) {
			if err := validateHostStep(step, policy.ScriptPolicy); err != nil {
				return err
			}
			continue
		}
		selector := targets[step.Target]
		if step.Kind == "extract" || step.Kind == "assert" || step.Kind == "branch" || step.Kind == "wait" {
			continue
		}
		if step.Kind == "set_value" || step.Kind == "type_text" {
			if !policyAllowsEditableLadder(policy, selector) {
				return errors.New("binding permits value entry only in reviewed editable fields")
			}
		}
		if step.Effect == "change" {
			continue
		}
		if !profileAllowsReadLadder(profile, selector) {
			return fmt.Errorf("read-effect step %s lacks a trusted profile binding", step.ID)
		}
	}
	return nil
}

func policyAllowsReadOnlyLadder(policy PolicyDocument, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		if !policy.containsSelector(policy.ReadOnlyTargets, policySelectorFromWorkflow(rung)) {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}

func policyAllowsEditableLadder(policy PolicyDocument, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		if !policy.AllowsEditable(rung) {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}

func profileAllowsReadLadder(profile Profile, selector workflow.Selector) bool {
	for _, rung := range selector.Ladder() {
		want := policySelectorFromWorkflow(rung)
		found := false
		for _, allowed := range profile.ReadOnlyTargets {
			if policySelectorFromComputer(allowed).equal(want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(selector.Ladder()) > 0
}

// The trusted application boundary owns privacy. Capability metadata can ask
// for additional protection; it cannot make bank entry fields public.
func bankPrivacy(policy PolicyDocument, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	p := computer.PrivacyPolicy{SensitiveTargets: policy.SensitiveComputerSelectors()}
	for _, v := range inputs {
		if v.Type == "string" && v.Text != "" {
			p.Watched = append(p.Watched, v.Text)
		}
	}
	return p
}
