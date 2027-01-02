package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// Bounded DOM traversal limits aligned with vani/extension/src/composeddom.ts
// and Manvi/manvi/computer/browser.go.
const (
	ComposedMaxDepth = 4
	ComposedMaxNodes = 15000
	ComposedMaxMs    = 200
)

// BrowserTransportKind identifies the transport backing a BrowserDOMAdapter.
type BrowserTransportKind string

const (
	TransportExtension BrowserTransportKind = "extension"
	TransportCDP       BrowserTransportKind = "cdp"
	TransportBiDi      BrowserTransportKind = "bidi"
)

// BrowserSessionMode distinguishes live interactive user profiles from managed
// headless CI qualification targets.
type BrowserSessionMode string

const (
	SessionModeInteractive BrowserSessionMode = "interactive"
	SessionModeHeadless    BrowserSessionMode = "headless"
)

// FlowHaltReason mirrors the 13 halt reasons in vani/extension/src/multistep.ts:L18-L31.
type FlowHaltReason string

const (
	HaltFinalSubmit             FlowHaltReason = "final_submit"
	HaltMissedFields            FlowHaltReason = "missed_fields"
	HaltFileMissing             FlowHaltReason = "file_missing"
	HaltValidationError         FlowHaltReason = "validation_error"
	HaltMFAOrCaptcha            FlowHaltReason = "mfa_or_captcha"
	HaltNoAdvanceButton         FlowHaltReason = "no_advance_button"
	HaltAmbiguousAdvanceButtons FlowHaltReason = "ambiguous_advance_buttons"
	HaltStagnation              FlowHaltReason = "stagnation"
	HaltMaxSteps                FlowHaltReason = "max_steps"
	HaltOriginChanged           FlowHaltReason = "origin_changed"
	HaltUserStopped             FlowHaltReason = "user_stopped"
	HaltFillError               FlowHaltReason = "fill_error"
	HaltExpired                 FlowHaltReason = "expired"
)

// ValidFlowHaltReason reports whether r is one of the canonical halt reasons.
func ValidFlowHaltReason(r FlowHaltReason) bool {
	switch r {
	case HaltFinalSubmit,
		HaltMissedFields,
		HaltFileMissing,
		HaltValidationError,
		HaltMFAOrCaptcha,
		HaltNoAdvanceButton,
		HaltAmbiguousAdvanceButtons,
		HaltStagnation,
		HaltMaxSteps,
		HaltOriginChanged,
		HaltUserStopped,
		HaltFillError,
		HaltExpired:
		return true
	default:
		return false
	}
}

// DOMBudget bounds composed-DOM traversal across open and closed Shadow DOM.
type DOMBudget struct {
	MaxDepth int `json:"max_depth"`
	MaxNodes int `json:"max_nodes"`
	MaxMs    int `json:"max_ms"`
}

// DefaultDOMBudget returns the canonical composed-DOM budget.
func DefaultDOMBudget() DOMBudget {
	return DOMBudget{
		MaxDepth: ComposedMaxDepth,
		MaxNodes: ComposedMaxNodes,
		MaxMs:    ComposedMaxMs,
	}
}

// Clamped returns a copy of b clamped to [1, canonical max] on every dimension.
func (b DOMBudget) Clamped() DOMBudget {
	out := b
	if out.MaxDepth <= 0 || out.MaxDepth > ComposedMaxDepth {
		out.MaxDepth = ComposedMaxDepth
	}
	if out.MaxNodes <= 0 || out.MaxNodes > ComposedMaxNodes {
		out.MaxNodes = ComposedMaxNodes
	}
	if out.MaxMs <= 0 || out.MaxMs > ComposedMaxMs {
		out.MaxMs = ComposedMaxMs
	}
	return out
}

// DOMSelector addresses a browser DOM element across frames and Shadow DOM roots.
type DOMSelector struct {
	CSSSelector string   `json:"css_selector,omitempty"`
	ShadowPath  []string `json:"shadow_path,omitempty"`
	FrameID     *int64   `json:"frame_id,omitempty"`
	FrameOrigin string   `json:"frame_origin,omitempty"`
	Role        string   `json:"role,omitempty"`
	Name        string   `json:"name,omitempty"`
	Identifier  string   `json:"identifier,omitempty"`
}

// DOMNode describes a queried browser DOM element.
type DOMNode struct {
	ID             string  `json:"id"`
	Tag            string  `json:"tag"`
	Role           string  `json:"role,omitempty"`
	Name           string  `json:"name,omitempty"`
	Value          *string `json:"value,omitempty"`
	ShadowDepth    int     `json:"shadow_depth"`
	InClosedShadow bool    `json:"in_closed_shadow,omitempty"`
	FrameID        int64   `json:"frame_id"`
	FrameOrigin    string  `json:"frame_origin,omitempty"`
	Editable       bool    `json:"editable"`
	Disabled       bool    `json:"disabled"`
}

// DOMQueryRequest queries matching elements within a bounded composed DOM walk.
type DOMQueryRequest struct {
	ExpectedOrigin string      `json:"expected_origin"`
	Selector       DOMSelector `json:"selector"`
	Budget         DOMBudget   `json:"budget"`
}

// DOMQueryResult is the response from a composed-DOM query.
type DOMQueryResult struct {
	Origin       string         `json:"origin"`
	URL          string         `json:"url"`
	Nodes        []DOMNode      `json:"nodes"`
	ScannedNodes int            `json:"scanned_nodes"`
	Truncated    bool           `json:"truncated"`
	HaltReason   FlowHaltReason `json:"halt_reason,omitempty"`
}

// DOMWriteRequest writes a value to a controlled or native DOM input.
type DOMWriteRequest struct {
	ExpectedOrigin string      `json:"expected_origin"`
	Selector       DOMSelector `json:"selector"`
	Value          string      `json:"value"`
	VerifyReadback bool        `json:"verify_readback"`
	Budget         DOMBudget   `json:"budget"`
}

// DOMFileWriteRequest attaches one or more staged local file paths to a browser
// <input type="file"> element.
type DOMFileWriteRequest struct {
	ExpectedOrigin string      `json:"expected_origin"`
	Selector       DOMSelector `json:"selector"`
	Files          []string    `json:"files"`
	VerifyReadback bool        `json:"verify_readback"`
	Budget         DOMBudget   `json:"budget"`
}

// ReadbackCheck mirrors WriteCheck from vani/extension/src/readback.ts.
type ReadbackCheck struct {
	Label         string  `json:"label"`
	Held          bool    `json:"held"`
	ExpectedValue *string `json:"expected_value,omitempty"`
	ActualValue   *string `json:"actual_value,omitempty"`
	UserEdited    bool    `json:"user_edited,omitempty"`
}

// DOMWriteResult reports whether a write succeeded and held under readback.
type DOMWriteResult struct {
	Origin       string          `json:"origin"`
	URL          string          `json:"url"`
	Written      bool            `json:"written"`
	ReadbackHeld bool            `json:"readback_held"`
	Checks       []ReadbackCheck `json:"checks,omitempty"`
	HaltReason   FlowHaltReason  `json:"halt_reason,omitempty"`
}

// ReadbackResult reports aggregate controlled-input and file readback status.
type ReadbackResult struct {
	Origin     string          `json:"origin"`
	URL        string          `json:"url"`
	AllHeld    bool            `json:"all_held"`
	Checks     []ReadbackCheck `json:"checks"`
	HaltReason FlowHaltReason  `json:"halt_reason,omitempty"`
}

// FrameStepEvaluation mirrors FrameStepEvaluation from vani/extension/src/multistep.ts.
type FrameStepEvaluation struct {
	FrameID         int64  `json:"frame_id"`
	Origin          string `json:"origin,omitempty"`
	MissedCount     int    `json:"missed_count"`
	FileMissing     bool   `json:"file_missing"`
	ValidationError string `json:"validation_error,omitempty"`
	AuthGate        string `json:"auth_gate,omitempty"`
	HasFinalSubmit  bool   `json:"has_final_submit"`
	AdvanceCount    int    `json:"advance_count"`
	AdvanceLabel    string `json:"advance_label,omitempty"`
	StepSignature   string `json:"step_signature"`
	HasFields       bool   `json:"has_fields"`
}

// FlowStateSnapshot captures frame-aware multi-step flow state and halt status.
type FlowStateSnapshot struct {
	Transport  BrowserTransportKind  `json:"transport"`
	Origin     string                `json:"origin"`
	URL        string                `json:"url"`
	StepCount  int                   `json:"step_count"`
	MaxSteps   int                   `json:"max_steps"`
	Frames     []FrameStepEvaluation `json:"frames"`
	HaltReason FlowHaltReason        `json:"halt_reason,omitempty"`
	HaltDetail string                `json:"halt_detail,omitempty"`
}

// BrowserDOMAdapter is the transport-agnostic browser DOM adapter contract
// implemented by both ExtensionBrowserAdapter and CDPBrowserAdapter.
type BrowserDOMAdapter interface {
	Transport() BrowserTransportKind
	CurrentOrigin(ctx context.Context) (string, error)
	CurrentURL(ctx context.Context) (string, error)
	QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error)
	WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error)
	WriteFile(ctx context.Context, req DOMFileWriteRequest) (DOMWriteResult, error)
	VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error)
	EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error)
	Close() error
}

// Transport selection errors.
var (
	ErrExtensionTransportUnavailable = errors.New("interactive browser session requires unavailable extension bridge; refusing silent fallback to CDP")
	ErrHeadlessTransportUnavailable  = errors.New("headless browser session has no permitted CDP or BiDi transport available")
	ErrTransportDisallowedByPolicy   = errors.New("browser transport is not permitted by reviewed policy")
	ErrOriginDisallowedByPolicy      = errors.New("browser origin is outside reviewed policy allowlist")
	ErrURLPathDisallowedByPolicy     = errors.New("browser URL path is outside reviewed policy allowlist")
	ErrSelectorDisallowedByPolicy    = errors.New("browser DOM selector is outside reviewed policy allowlist")
	ErrUnsupportedFrame              = errors.New("browser adapter addresses only the top frame at its expected origin")
	ErrFlowHaltedByPolicy            = errors.New("browser flow halted by policy gate")
)

// TransportSelectionRequest describes the runtime environment for deterministic
// browser transport selection.
type TransportSelectionRequest struct {
	Mode               BrowserSessionMode
	TargetOrigin       string
	ExtensionAvailable bool
	CDPAvailable       bool
	BiDiAvailable      bool
	PreferBiDi         bool
}

// SelectBrowserTransport deterministically selects the browser transport for a
// session under the reviewed policy, failing closed if no permitted transport
// matches. Interactive sessions ALWAYS require the extension bridge and NEVER
// fall back to an unauthenticated CDP/BiDi browser instance.
func SelectBrowserTransport(req TransportSelectionRequest, policy PolicyDocument) (BrowserTransportKind, error) {
	if !policy.AllowsOrigin(req.TargetOrigin) {
		return "", fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, req.TargetOrigin)
	}
	switch req.Mode {
	case SessionModeInteractive:
		if !policy.AllowsTransport(TransportExtension) {
			return "", fmt.Errorf("%w: extension", ErrTransportDisallowedByPolicy)
		}
		if !req.ExtensionAvailable {
			// Guardrail: never silently fall back to CDP on interactive user workflows.
			return "", ErrExtensionTransportUnavailable
		}
		return TransportExtension, nil

	case SessionModeHeadless:
		if req.PreferBiDi && req.BiDiAvailable && policy.AllowsTransport(TransportBiDi) {
			return TransportBiDi, nil
		}
		if req.CDPAvailable && policy.AllowsTransport(TransportCDP) {
			return TransportCDP, nil
		}
		if req.BiDiAvailable && policy.AllowsTransport(TransportBiDi) {
			return TransportBiDi, nil
		}
		if !policy.AllowsTransport(TransportCDP) && !policy.AllowsTransport(TransportBiDi) {
			return "", fmt.Errorf("%w: neither cdp nor bidi permitted", ErrTransportDisallowedByPolicy)
		}
		return "", ErrHeadlessTransportUnavailable

	default:
		return "", fmt.Errorf("unsupported browser session mode %q", req.Mode)
	}
}

// PolicyGatedBrowserBridge wraps any BrowserDOMAdapter and enforces identical
// default-deny origin, URL path, DOM selector, readback, and submit-halt gates
// from PolicyDocument before and after dispatching to the underlying transport.
type PolicyGatedBrowserBridge struct {
	Policy  PolicyDocument
	Adapter BrowserDOMAdapter
}

// NewPolicyGatedBrowserBridge validates that the policy admits the adapter's
// transport before returning a gated bridge.
func NewPolicyGatedBrowserBridge(policy PolicyDocument, adapter BrowserDOMAdapter) (*PolicyGatedBrowserBridge, error) {
	if adapter == nil {
		return nil, errors.New("browser adapter is required")
	}
	if err := policy.validate(); err != nil {
		return nil, err
	}
	if !policy.AllowsTransport(adapter.Transport()) {
		return nil, fmt.Errorf("%w: %s", ErrTransportDisallowedByPolicy, adapter.Transport())
	}
	return &PolicyGatedBrowserBridge{Policy: policy, Adapter: adapter}, nil
}

func (g *PolicyGatedBrowserBridge) checkCurrentTarget(ctx context.Context, expectedOrigin string) (string, error) {
	if !g.Policy.AllowsOrigin(expectedOrigin) {
		return "", fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, expectedOrigin)
	}
	currentURL, err := g.Adapter.CurrentURL(ctx)
	if err != nil {
		return "", err
	}
	origin, err := CanonicalOrigin(currentURL)
	if err != nil || origin != expectedOrigin {
		return currentURL, fmt.Errorf("%w: expected %q, observed %q (%s)", ErrFlowHaltedByPolicy, expectedOrigin, origin, HaltOriginChanged)
	}
	if !g.Policy.AllowsURL(currentURL) {
		return currentURL, ErrURLPathDisallowedByPolicy
	}
	return currentURL, nil
}

// checkResultTarget holds a transport's answer to the same origin and path as the
// request: the page may have navigated between the check and the dispatch.
func (g *PolicyGatedBrowserBridge) checkResultTarget(expectedOrigin, origin, url string) error {
	urlOrigin, err := CanonicalOrigin(url)
	if err != nil || origin != expectedOrigin || urlOrigin != expectedOrigin {
		return fmt.Errorf("%w: expected %q, result came from %q (%s)", ErrFlowHaltedByPolicy, expectedOrigin, origin, HaltOriginChanged)
	}
	if !g.Policy.AllowsURL(url) {
		return ErrURLPathDisallowedByPolicy
	}
	return nil
}

// QueryDOM enforces origin, URL path, read-selector allowlist, and DOM budget
// bounds before dispatching to the transport.
func (g *PolicyGatedBrowserBridge) QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	if _, err := g.checkCurrentTarget(ctx, req.ExpectedOrigin); err != nil {
		return DOMQueryResult{HaltReason: HaltOriginChanged}, err
	}
	if !g.Policy.AllowsDOMSelector(req.Selector, false) {
		return DOMQueryResult{}, fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, req.Selector.CSSSelector)
	}
	req.Budget = req.Budget.Clamped()
	res, err := g.Adapter.QueryDOM(ctx, req)
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(req.ExpectedOrigin, res.Origin, res.URL); err != nil {
		return DOMQueryResult{HaltReason: HaltOriginChanged}, err
	}
	return res, nil
}

// WriteDOM enforces origin, URL path, editable-selector allowlist, DOM budget
// bounds, and policy-mandated controlled-input readback checks.
func (g *PolicyGatedBrowserBridge) WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	if _, err := g.checkCurrentTarget(ctx, req.ExpectedOrigin); err != nil {
		return DOMWriteResult{HaltReason: HaltOriginChanged}, err
	}
	if !g.Policy.AllowsDOMSelector(req.Selector, true) {
		return DOMWriteResult{}, fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, req.Selector.CSSSelector)
	}
	if g.Policy.RequiresReadback() {
		req.VerifyReadback = true
	}
	req.Budget = req.Budget.Clamped()
	res, err := g.Adapter.WriteDOM(ctx, req)
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(req.ExpectedOrigin, res.Origin, res.URL); err != nil {
		return res, err
	}
	if !res.Written {
		return res, fmt.Errorf("%w: nothing was written (%s)", ErrFlowHaltedByPolicy, HaltFillError)
	}
	if req.VerifyReadback && !res.ReadbackHeld {
		return res, fmt.Errorf("%w: controlled-input readback failed", ErrFlowHaltedByPolicy)
	}
	return res, nil
}

// WriteFile enforces origin, URL path, explicit set_file step permission,
// editable-selector allowlist, DOM budget bounds, and readback checks before
// and after attaching staged files to an <input type="file"> element.
func (g *PolicyGatedBrowserBridge) WriteFile(ctx context.Context, req DOMFileWriteRequest) (DOMWriteResult, error) {
	if _, err := g.checkCurrentTarget(ctx, req.ExpectedOrigin); err != nil {
		return DOMWriteResult{HaltReason: HaltOriginChanged}, err
	}
	if !g.Policy.AllowsStepKind(computer.ActionKindSetFile) {
		return DOMWriteResult{}, fmt.Errorf("%w: step kind %q is not permitted", ErrFlowHaltedByPolicy, computer.ActionKindSetFile)
	}
	if !g.Policy.AllowsDOMSelector(req.Selector, true) {
		return DOMWriteResult{}, fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, req.Selector.CSSSelector)
	}
	if len(req.Files) == 0 {
		return DOMWriteResult{}, errors.New("browser file write requires at least one file path")
	}
	if g.Policy.RequiresReadback() {
		req.VerifyReadback = true
	}
	req.Budget = req.Budget.Clamped()
	res, err := g.Adapter.WriteFile(ctx, req)
	// Strip any expected/actual values from file readback checks so staged paths
	// or filenames are never returned in observations or results.
	for i := range res.Checks {
		res.Checks[i].ExpectedValue = nil
		res.Checks[i].ActualValue = nil
	}
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(req.ExpectedOrigin, res.Origin, res.URL); err != nil {
		return res, err
	}
	if !res.Written {
		return res, fmt.Errorf("%w: file input was not updated (%s)", ErrFlowHaltedByPolicy, HaltFillError)
	}
	if req.VerifyReadback && !res.ReadbackHeld {
		return res, fmt.Errorf("%w: file input readback failed", ErrFlowHaltedByPolicy)
	}
	return res, nil
}

// VerifyReadback enforces origin checks and verifies all tracked field writes held.
func (g *PolicyGatedBrowserBridge) VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error) {
	if _, err := g.checkCurrentTarget(ctx, expectedOrigin); err != nil {
		return ReadbackResult{HaltReason: HaltOriginChanged}, err
	}
	res, err := g.Adapter.VerifyReadback(ctx, expectedOrigin)
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(expectedOrigin, res.Origin, res.URL); err != nil {
		return res, err
	}
	if g.Policy.RequiresReadback() && !res.AllHeld {
		return res, fmt.Errorf("%w: readback verification failed", ErrFlowHaltedByPolicy)
	}
	return res, nil
}

// EvaluateFlowState enforces origin checks and policy submit-halt gates across frames.
func (g *PolicyGatedBrowserBridge) EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error) {
	if _, err := g.checkCurrentTarget(ctx, expectedOrigin); err != nil {
		return FlowStateSnapshot{
			Transport:  g.Adapter.Transport(),
			HaltReason: HaltOriginChanged,
			HaltDetail: err.Error(),
		}, err
	}
	snap, err := g.Adapter.EvaluateFlowState(ctx, expectedOrigin)
	if err != nil {
		return snap, err
	}
	if snap.HaltReason != "" && g.Policy.ShouldHaltReason(snap.HaltReason) {
		return snap, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, snap.HaltReason)
	}
	if err := g.checkResultTarget(expectedOrigin, snap.Origin, snap.URL); err != nil {
		return snap, err
	}
	// The transport reports one reason. A frame can still hold a gate that a
	// lesser reason, such as a validation message, hid.
	if len(snap.Frames) == 0 {
		return snap, fmt.Errorf("%w: transport evaluated no frame", ErrFlowHaltedByPolicy)
	}
	for _, frame := range snap.Frames {
		for reason, present := range map[FlowHaltReason]bool{
			HaltMFAOrCaptcha: frame.AuthGate != "",
			HaltFinalSubmit:  frame.HasFinalSubmit,
		} {
			if present && g.Policy.ShouldHaltReason(reason) {
				snap.HaltReason = reason
				return snap, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, reason)
			}
		}
	}
	return snap, nil
}
