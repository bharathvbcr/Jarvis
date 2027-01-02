package app

import (
	"context"
	"fmt"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// DriftReport is a read-only ladder dry-resolve across every capability target.
type DriftReport struct {
	Tenant       string                 `json:"tenant"`
	CapabilityID string                 `json:"capability_id"`
	Revision     string                 `json:"revision"`
	Digest       string                 `json:"digest"`
	Overlay      string                 `json:"overlay,omitempty"`
	WindowTitle  string                 `json:"window_title"`
	Targets      []computer.TargetDrift `json:"targets"`
	OCRError     string                 `json:"ocr_error,omitempty"`
}

type modeObserver interface {
	ObserveMode(ctx context.Context, s computer.Session, mode computer.ObservationMode) (computer.Observation, error)
}

type basicObserver interface {
	Observe(ctx context.Context, s computer.Session) (computer.Observation, error)
}

// observeSemantic requests a semantic-only observation when the observer
// supports ObserveMode, avoiding screenshot capture overhead for non-visual
// checks.
func observeSemantic(ctx context.Context, observer basicObserver, s computer.Session) (computer.Observation, error) {
	if mo, ok := observer.(modeObserver); ok {
		return mo.ObserveMode(ctx, s, computer.ObservationModeSemantic)
	}
	return observer.Observe(ctx, s)
}

// CompileForTenant compiles a capability and applies the profile overlay when
// the tenant binding references one. Digest covers base ‖ overlay when applied.
func (a *App) CompileForTenant(path, tenant string) (*workflow.Program, tenantBinding, error) {
	binding, err := a.profile(tenant)
	if err != nil {
		return nil, binding, err
	}
	return a.compileForBinding(path, binding, a.cfg.Operator == OperatorAgent)
}

// compileForBinding is the single program admission path: replay, discovery,
// drift and qualification all validate against the same reviewed policy. unattended
// refuses change-effect steps unless the policy declares unattended_change.
func (a *App) compileForBinding(path string, binding tenantBinding, unattended bool) (*workflow.Program, tenantBinding, error) {
	raw, err := readBounded(a.resolve(path), workflow.MaxArtifactBytes)
	if err != nil {
		return nil, binding, err
	}
	// Identify the base first so the tenant's specialization for this exact
	// capability revision can be selected. Applying a tenant's only overlay to
	// whatever was being compiled meant a tenant that specialized one capability
	// could not run any other.
	base, err := workflow.Compile(raw)
	if err != nil {
		return nil, binding, err
	}
	p := base
	if selected, ok := binding.overlayFor(base.Capability().ID, base.Capability().Revision); ok {
		binding.OverlayPath = selected.Path
		binding.OverlayBytes = selected.Bytes
		overlay := selected.Overlay
		binding.Overlay = &overlay
		if p, err = workflow.CompileWithOverlay(raw, selected.Bytes); err != nil {
			return nil, binding, err
		}
		if overlay.ScriptPolicy != nil {
			if binding.Policy.ScriptPolicy, err = narrowScriptPolicy(binding.Policy.ScriptPolicy, overlayNarrowing(*overlay.ScriptPolicy)); err != nil {
				return nil, binding, fmt.Errorf("overlay script_policy: %w", err)
			}
		}
	}
	if p.Capability().Application != binding.Profile.Application {
		return nil, binding, fmt.Errorf("capability application %q is not admitted by profile %q", p.Capability().Application, binding.Profile.Application)
	}
	if err = validateProgram(p, binding.Profile, binding.Policy, unattended); err != nil {
		return nil, binding, err
	}
	return p, binding, nil
}

// RequireDesktopProfile is the check qualify runs before a campaign. It uses
// the desktop loader, so an inputs profile is refused and an empty window is
// not treated as success.
func (a *App) RequireDesktopProfile(tenant string) error {
	_, err := a.profile(tenant)
	return err
}

// BuildDriftReport walks every target ladder against one observation.
func BuildDriftReport(p *workflow.Program, tenant, overlayPath, windowTitle string, obs computer.Observation) DriftReport {
	c := p.Capability()
	return DriftReport{
		Tenant:       tenant,
		CapabilityID: c.ID,
		Revision:     c.Revision,
		Digest:       p.Digest(),
		Overlay:      overlayPath,
		WindowTitle:  windowTitle,
		Targets:      computer.DryResolveTargets(c.Targets, obs),
		OCRError:     obs.OCRError,
	}
}

// Drift dry-resolves every target for a capability/tenant without acting.
// It launches or attaches the bank, observes once, reports rung index/ambiguity,
// then detaches. No Act calls are issued.
func (a *App) Drift(ctx context.Context, capabilityPath, tenant string, pid uint32) (DriftReport, error) {
	var out DriftReport
	if err := a.ctx.Err(); err != nil {
		return out, err
	}
	binding, err := a.profile(tenant)
	if err != nil {
		return out, err
	}
	// Drift never acts, so the unattended rule for change steps does not apply.
	p, binding, err := a.compileForBinding(capabilityPath, binding, false)
	if err != nil {
		return out, err
	}
	runID, err := identifier()
	if err != nil {
		return out, err
	}
	as, err := a.openAppSession(ctx, appSessionOptions{
		RunID:           runID,
		Application:     binding.Profile.Application,
		Tenant:          tenant,
		PID:             pid,
		BankDirName:     "drift-" + runID,
		ReadOnlyTargets: binding.Profile.ReadOnlyTargets,
		WindowMatcher:   binding.Profile.windowMatcher(),
		Sandbox:         binding.Policy.CompileSandboxManifest(),
		MismatchError: func(actual computer.Window) error {
			return fmt.Errorf("attached window %q does not match profile", actual.Title)
		},
		IgnoreCleanupErrors: true,
	})
	if err != nil {
		return out, err
	}
	defer as.close(nil, nil)
	client, session := as.client, as.session
	// A freshly launched window is usually still settling, and replay handles
	// that with bounded re-observation. Observing once here made the diagnostic
	// fail where execution succeeds: every campaign run needed exactly one
	// retry, so drift reported observation_inconsistent almost every time. Reuse
	// the engine's own definition of a transient capture failure and its budget.
	key := hintKeyFor(p, binding.Profile.Tenant)
	opened, waited, retries := time.Now(), time.Duration(0), 0
	if entry, _, _, err := a.hints.Load(key); err == nil && pid == 0 {
		waited = time.Duration(boundedRecommendedSettle(entry.Settle.RecommendedMS, p.Capability().Limits)) * time.Millisecond
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(waited):
		}
	}
	attempts := p.Capability().Limits.ObservationAttempts
	if attempts < 1 {
		attempts = 1
	}
	var obs computer.Observation
	for attempt := 1; ; attempt++ {
		obsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		obs, err = observeSemantic(obsCtx, client, session)
		cancel()
		if err == nil {
			break
		}
		if _, transient := computer.TransientObservation(err); !transient || attempt >= attempts {
			return out, err
		}
		retries++
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	windowTitle := session.Window.Title
	if windowTitle == "" {
		windowTitle = binding.Profile.WindowTitle
	}
	settle := int64(0)
	if pid == 0 {
		settle = settleSample(time.Since(opened), waited, retries)
	}
	report := BuildDriftReport(p, tenant, binding.OverlayPath, windowTitle, obs)
	// Advisory, like the hints a run records.
	_, _ = a.hints.RecordDrift(key, report, settle, p.Capability().Limits)
	return report, nil
}
