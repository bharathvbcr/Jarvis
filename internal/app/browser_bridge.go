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
	ComposedMaxDepth = computer.ComposedMaxDepth
	ComposedMaxNodes = computer.ComposedMaxNodes
	ComposedMaxMs    = computer.ComposedMaxMs
)

// BrowserTransportKind identifies the transport backing a BrowserDOMAdapter.
type BrowserTransportKind = computer.BrowserTransportKind

const (
	TransportExtension = computer.TransportExtension
	TransportCDP       = computer.TransportCDP
	TransportBiDi      = computer.TransportBiDi
)

// BrowserSessionMode distinguishes live interactive user profiles from managed
// headless CI qualification targets.
type BrowserSessionMode string

const (
	SessionModeInteractive BrowserSessionMode = "interactive"
	SessionModeHeadless    BrowserSessionMode = "headless"
)

// FlowHaltReason mirrors the 13 halt reasons in vani/extension/src/multistep.ts:L18-L31.
type FlowHaltReason = computer.FlowHaltReason

const (
	HaltFinalSubmit             = computer.HaltFinalSubmit
	HaltMissedFields            = computer.HaltMissedFields
	HaltFileMissing             = computer.HaltFileMissing
	HaltValidationError         = computer.HaltValidationError
	HaltMFAOrCaptcha            = computer.HaltMFAOrCaptcha
	HaltNoAdvanceButton         = computer.HaltNoAdvanceButton
	HaltAmbiguousAdvanceButtons = computer.HaltAmbiguousAdvanceButtons
	HaltStagnation              = computer.HaltStagnation
	HaltMaxSteps                = computer.HaltMaxSteps
	HaltOriginChanged           = computer.HaltOriginChanged
	HaltUserStopped             = computer.HaltUserStopped
	HaltFillError               = computer.HaltFillError
	HaltExpired                 = computer.HaltExpired
)

// ValidFlowHaltReason reports whether r is one of the canonical halt reasons.
func ValidFlowHaltReason(r FlowHaltReason) bool {
	return computer.ValidFlowHaltReason(r)
}

// DOMBudget bounds composed-DOM traversal across open and closed Shadow DOM.
type DOMBudget = computer.DOMBudget

// DefaultDOMBudget returns the canonical composed-DOM budget.
func DefaultDOMBudget() DOMBudget {
	return computer.DefaultDOMBudget()
}

// DOMSelector addresses a browser DOM element across frames and Shadow DOM roots.
type DOMSelector = computer.DOMSelector

// DOMNode describes a queried browser DOM element.
type DOMNode = computer.DOMNode

// DOMQueryRequest queries matching elements within a bounded composed DOM walk.
type DOMQueryRequest = computer.DOMQueryRequest

// DOMQueryResult is the response from a composed-DOM query.
type DOMQueryResult = computer.DOMQueryResult

// DOMWriteRequest writes a value to a controlled or native DOM input.
type DOMWriteRequest = computer.DOMWriteRequest

// ReadbackCheck mirrors WriteCheck from vani/extension/src/readback.ts.
type ReadbackCheck = computer.ReadbackCheck

// DOMWriteResult reports whether a write succeeded and held under readback.
type DOMWriteResult = computer.DOMWriteResult

// ReadbackResult reports aggregate controlled-input and file readback status.
type ReadbackResult = computer.ReadbackResult

// FrameStepEvaluation mirrors FrameStepEvaluation from vani/extension/src/multistep.ts.
type FrameStepEvaluation = computer.FrameStepEvaluation

// FlowStateSnapshot captures frame-aware multi-step flow state and halt status.
type FlowStateSnapshot = computer.FlowStateSnapshot

// BrowserDOMAdapter is the transport-agnostic browser DOM adapter contract
// shared directly with Manvi's computer.BrowserAdapter.
type BrowserDOMAdapter = computer.BrowserAdapter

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

// ClickDOM enforces origin, URL path, selector allowlist, and DOM budget bounds
// before clicking a single matched element on transports that support it.
func (g *PolicyGatedBrowserBridge) ClickDOM(ctx context.Context, expectedOrigin string, sel DOMSelector, budget DOMBudget) (DOMWriteResult, error) {
	if _, err := g.checkCurrentTarget(ctx, expectedOrigin); err != nil {
		return DOMWriteResult{HaltReason: HaltOriginChanged}, err
	}
	if !g.Policy.AllowsDOMSelector(sel, false) {
		return DOMWriteResult{}, fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, sel.CSSSelector)
	}
	budget = budget.Clamped()
	clicker, ok := g.Adapter.(domClicker)
	if !ok {
		// Adapters without direct click support still verify target presence through QueryDOM.
		res, err := g.QueryDOM(ctx, DOMQueryRequest{ExpectedOrigin: expectedOrigin, Selector: sel, Budget: budget})
		if err != nil {
			return DOMWriteResult{Origin: res.Origin, URL: res.URL, HaltReason: res.HaltReason}, err
		}
		if len(res.Nodes) != 1 || res.Nodes[0].Disabled {
			return DOMWriteResult{Origin: res.Origin, URL: res.URL, HaltReason: HaltFillError}, fmt.Errorf("%w: click target missing or ambiguous (%s)", ErrFlowHaltedByPolicy, HaltFillError)
		}
		return DOMWriteResult{Origin: res.Origin, URL: res.URL, Written: true, ReadbackHeld: true}, nil
	}
	res, err := clicker.ClickDOM(ctx, expectedOrigin, sel, budget)
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(expectedOrigin, res.Origin, res.URL); err != nil {
		return res, err
	}
	if !res.Written {
		return res, fmt.Errorf("%w: click was not dispatched (%s)", ErrFlowHaltedByPolicy, HaltFillError)
	}
	return res, nil
}

// EvalBrowserScript enforces origin and URL allowlists before and after running
// a reviewed run_browser_script payload against the underlying browser transport.
func (g *PolicyGatedBrowserBridge) EvalBrowserScript(ctx context.Context, expectedOrigin, script string, maxBytes int) (browserScriptOutcome, error) {
	if !g.Policy.AllowsOrigin(expectedOrigin) {
		return browserScriptOutcome{HaltReason: HaltOriginChanged}, fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, expectedOrigin)
	}
	liveOrigin, err := g.Adapter.CurrentOrigin(ctx)
	if err != nil {
		return browserScriptOutcome{}, err
	}
	if liveOrigin != expectedOrigin {
		return browserScriptOutcome{Origin: liveOrigin, HaltReason: HaltOriginChanged}, fmt.Errorf("%w: expected %q, observed %q (%s)", ErrFlowHaltedByPolicy, expectedOrigin, liveOrigin, HaltOriginChanged)
	}
	if _, err := g.checkCurrentTarget(ctx, expectedOrigin); err != nil {
		return browserScriptOutcome{Origin: liveOrigin, HaltReason: HaltOriginChanged}, err
	}
	eval, ok := g.Adapter.(browserScriptEvaluator)
	if !ok {
		return browserScriptOutcome{}, errors.New("browser transport does not support browser script execution")
	}
	res, err := eval.EvalBrowserScript(ctx, expectedOrigin, script, maxBytes)
	if err != nil {
		return res, err
	}
	if res.HaltReason != "" && g.Policy.ShouldHaltReason(res.HaltReason) {
		return res, fmt.Errorf("%w: %s", ErrFlowHaltedByPolicy, res.HaltReason)
	}
	if err := g.checkResultTarget(expectedOrigin, res.Origin, res.URL); err != nil {
		return res, err
	}
	return res, nil
}

// Close closes the underlying browser adapter cleanly.
func (g *PolicyGatedBrowserBridge) Close() error {
	if g == nil || g.Adapter == nil {
		return nil
	}
	return g.Adapter.Close()
}
