package app

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// Compile-time assertions that browserDOMDesktop satisfies computer.Desktop
// and computer.Focuser, and that both browser adapters share computer.BrowserAdapter.
var (
	_ computer.BrowserAdapter = (*CDPBrowserAdapter)(nil)
	_ computer.BrowserAdapter = (*ExtensionBrowserAdapter)(nil)
	_ computer.Desktop        = (*browserDOMDesktop)(nil)
	_ computer.Focuser        = (*browserDOMDesktop)(nil)
)

const defaultDOMFrameID = "frame-0"

// browserDOMDesktop adapts PolicyGatedBrowserBridge onto Manvi's
// computer.Desktop and computer.Focuser contracts so computer.StartRun can
// drive browser workflows on screenshot-free dom_frame surfaces with
// dom_backend_id handles.
type browserDOMDesktop struct {
	mu             sync.Mutex
	bridge         *PolicyGatedBrowserBridge
	expectedOrigin string
	frameID        string
	obsSeq         uint64
	approvalSeq    uint64
	lastObs        computer.Observation
	nodeSelectors  map[string]DOMSelector
	approvals      map[string]computer.Action
	paused         bool
}

func newBrowserDOMDesktop(bridge *PolicyGatedBrowserBridge, expectedOrigin, frameID string) *browserDOMDesktop {
	if frameID == "" {
		frameID = defaultDOMFrameID
	}
	return &browserDOMDesktop{
		bridge:         bridge,
		expectedOrigin: expectedOrigin,
		frameID:        frameID,
		nodeSelectors:  map[string]DOMSelector{},
		approvals:      map[string]computer.Action{},
	}
}

func domSelectorFromPolicy(s PolicySelector) DOMSelector {
	return DOMSelector{
		Role:        s.Role,
		Name:        s.Name,
		Identifier:  s.Identifier,
		CSSSelector: s.CSSSelector,
		ShadowPath:  slices.Clone(s.ShadowPath),
		FrameOrigin: s.FrameOrigin,
	}
}

func domBackendID(origin, frameID, nodeID, tag, name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(origin))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(frameID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(nodeID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(tag))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(name))
	// Ensure a non-zero backend ID.
	return h.Sum64() | 1
}

func domNodeActions(editable bool) []string {
	if editable {
		return []string{"set_value", "type_text", "press", "click"}
	}
	return []string{"press", "click"}
}

func (d *browserDOMDesktop) reviewedDOMSelectors() []PolicySelector {
	out := make([]PolicySelector, 0, len(d.bridge.Policy.EditableFields)+len(d.bridge.Policy.ReadOnlyTargets))
	appendUnique := func(list []PolicySelector) {
		for _, sel := range list {
			if sel.Visual != nil || sel.Ancestor != "" {
				continue
			}
			dup := false
			for _, existing := range out {
				if existing.equal(sel) {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, sel)
			}
		}
	}
	appendUnique(d.bridge.Policy.EditableFields)
	appendUnique(d.bridge.Policy.ReadOnlyTargets)
	return out
}

// Observe queries the policy-reviewed DOM selectors through
// PolicyGatedBrowserBridge and returns a screenshot-free dom_frame observation
// with dom_backend_id handles.
func (d *browserDOMDesktop) Observe(ctx context.Context, session computer.Session) (computer.Observation, error) {
	if d.bridge == nil {
		return computer.Observation{}, errors.New("browser DOM bridge is not initialized")
	}
	currentURL, err := d.bridge.checkCurrentTarget(ctx, d.expectedOrigin)
	if err != nil {
		return computer.Observation{}, err
	}

	selectors := d.reviewedDOMSelectors()
	nodes := make([]computer.Node, 0, len(selectors))
	nodeSelectors := make(map[string]DOMSelector, len(selectors))
	seenKeys := make(map[string]bool, len(selectors))
	complete := true
	truncatedReason := ""
	obsOrigin := d.expectedOrigin
	obsURL := currentURL

	for _, psel := range selectors {
		domSel := domSelectorFromPolicy(psel)
		res, err := d.bridge.QueryDOM(ctx, DOMQueryRequest{
			ExpectedOrigin: d.expectedOrigin,
			Selector:       domSel,
			Budget:         DefaultDOMBudget(),
		})
		if err != nil {
			return computer.Observation{}, err
		}
		if res.Origin != "" {
			obsOrigin = res.Origin
		}
		if res.URL != "" {
			obsURL = res.URL
		}
		if res.Truncated {
			complete = false
			truncatedReason = "dom_budget_exceeded"
		}
		for _, dn := range res.Nodes {
			dedupKey := fmt.Sprintf("%d|%s|%s|%s|%s", dn.FrameID, dn.ID, dn.Tag, dn.Role, dn.Name)
			if seenKeys[dedupKey] {
				continue
			}
			seenKeys[dedupKey] = true

			nodeID := fmt.Sprintf("dom-%d", len(nodes))
			role := dn.Role
			if role == "" {
				role = dn.Tag
			}
			if role == "" {
				role = psel.Role
			}
			name := dn.Name
			if name == "" {
				name = psel.Name
			}
			var valPtr *string
			if dn.Value != nil {
				v := *dn.Value
				valPtr = &v
			}
			var idPtr *string
			if psel.Identifier != "" {
				id := psel.Identifier
				idPtr = &id
			} else if dn.ID != "" && !strings.HasPrefix(dn.ID, "node-0-") {
				id := dn.ID
				idPtr = &id
			}
			backendID := domBackendID(obsOrigin, d.frameID, dn.ID, dn.Tag, name)
			nodes = append(nodes, computer.Node{
				ID:         nodeID,
				Role:       role,
				Name:       name,
				Value:      valPtr,
				Identifier: idPtr,
				Enabled:    !dn.Disabled,
				Editable:   dn.Editable,
				Actions:    domNodeActions(dn.Editable),
				Handle:     computer.DOMBackendIDHandle(backendID),
			})
			nodeSelectors[nodeID] = domSel
		}
	}

	surface := computer.DOMFrameSurface(obsOrigin, d.frameID, obsOrigin)
	surface.URL = obsURL
	nowMS := uint64(time.Now().UnixMilli())

	d.mu.Lock()
	d.obsSeq++
	obs := computer.Observation{
		ID:               fmt.Sprintf("dom-obs-%d", d.obsSeq),
		Epoch:            session.Epoch,
		CapturedAtMillis: nowMS,
		TreeAtMillis:     nowMS,
		Surface:          surface,
		Nodes:            nodes,
		Screenshot:       nil,
		Mode:             computer.ObservationModeSemantic,
		Complete:         complete,
		TruncatedReason:  truncatedReason,
		Transport:        d.bridge.Adapter.Transport(),
	}
	d.lastObs = obs
	d.nodeSelectors = nodeSelectors
	d.mu.Unlock()
	return obs, nil
}

// Resolve matches sel against the most recent dom_frame observation.
func (d *browserDOMDesktop) Resolve(_ context.Context, _ computer.Session, observationID string, sel computer.Selector) (computer.Node, error) {
	if sel.Visual != nil {
		return computer.Node{}, &computer.BrokerError{
			Code:     "unsupported",
			Delivery: "not_sent",
			Message:  "visual selectors are not supported on dom_frame surfaces",
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastObs.ID == "" || (observationID != "" && observationID != d.lastObs.ID) {
		return computer.Node{}, &computer.BrokerError{
			Code:     "stale_observation",
			Delivery: "not_sent",
			Message:  "dom observation is stale",
		}
	}
	var matched *computer.Node
	for i := range d.lastObs.Nodes {
		n := &d.lastObs.Nodes[i]
		if sel.Role != "" && n.Role != sel.Role {
			continue
		}
		if sel.Name != "" && n.Name != sel.Name {
			continue
		}
		if sel.Identifier != "" && (n.Identifier == nil || *n.Identifier != sel.Identifier) {
			continue
		}
		if sel.Backend != nil && sel.Backend.Locator != "" {
			if domSel, ok := d.nodeSelectors[n.ID]; !ok || domSel.CSSSelector != sel.Backend.Locator {
				continue
			}
		}
		if matched != nil {
			return computer.Node{}, &computer.BrokerError{
				Code:     "target_ambiguous",
				Delivery: "not_sent",
				Message:  "multiple DOM nodes matched selector",
			}
		}
		matched = n
	}
	if matched == nil {
		return computer.Node{}, &computer.BrokerError{
			Code:     "target_missing",
			Delivery: "not_sent",
			Message:  "no DOM node matched selector",
		}
	}
	return *matched, nil
}

// Approve binds a single-use approval token to a resolved DOM action.
func (d *browserDOMDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastObs.ID == "" || (a.ObservationID != "" && a.ObservationID != d.lastObs.ID) {
		return "", &computer.BrokerError{
			Code:     "stale_observation",
			Delivery: "not_sent",
			Message:  "cannot approve action against stale DOM observation",
		}
	}
	if _, ok := d.nodeSelectors[a.TargetID]; !ok {
		return "", &computer.BrokerError{
			Code:     "target_missing",
			Delivery: "not_sent",
			Message:  "approval target missing from DOM observation",
		}
	}
	d.approvalSeq++
	id := fmt.Sprintf("dom-approval-%d", d.approvalSeq)
	d.approvals[id] = a
	return id, nil
}

// Act executes a resolved DOM action through PolicyGatedBrowserBridge with
// mandatory controlled-input readback verification on writes.
func (d *browserDOMDesktop) Act(ctx context.Context, session computer.Session, a computer.Action) (computer.Receipt, error) {
	return d.dispatchAction(ctx, session, a, true)
}

// HumanAct executes an operator-initiated DOM action during takeover.
func (d *browserDOMDesktop) HumanAct(ctx context.Context, session computer.Session, a computer.Action) (computer.Receipt, error) {
	return d.dispatchAction(ctx, session, a, false)
}

func (d *browserDOMDesktop) dispatchAction(ctx context.Context, _ computer.Session, a computer.Action, requireApproval bool) (computer.Receipt, error) {
	d.mu.Lock()
	if d.lastObs.ID == "" || (a.ObservationID != "" && a.ObservationID != d.lastObs.ID) {
		d.mu.Unlock()
		return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &computer.BrokerError{
			Code:     "stale_observation",
			Delivery: "not_sent",
			Message:  "DOM observation is stale",
		}
	}
	domSel, ok := d.nodeSelectors[a.TargetID]
	if !ok {
		d.mu.Unlock()
		return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &computer.BrokerError{
			Code:     "target_missing",
			Delivery: "not_sent",
			Message:  "DOM target missing from current observation",
		}
	}
	if requireApproval && a.Effect == "change" {
		if a.ApprovalID == "" {
			d.mu.Unlock()
			return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &computer.BrokerError{
				Code:     "approval_required",
				Delivery: "not_sent",
				Message:  "change action requires approval token",
			}
		}
		if _, ok := d.approvals[a.ApprovalID]; !ok {
			d.mu.Unlock()
			return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &computer.BrokerError{
				Code:     "approval_invalid",
				Delivery: "not_sent",
				Message:  "approval token is unknown or already consumed",
			}
		}
		delete(d.approvals, a.ApprovalID)
	}
	d.mu.Unlock()

	switch a.Kind {
	case "set_value", "type_text":
		if a.Text == nil {
			return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, errors.New("set_value requires text input")
		}
		writeRes, err := d.bridge.WriteDOM(ctx, DOMWriteRequest{
			ExpectedOrigin: d.expectedOrigin,
			Selector:       domSel,
			Value:          *a.Text,
			VerifyReadback: true,
			Budget:         DefaultDOMBudget(),
		})
		if err != nil {
			delivery := "not_sent"
			if writeRes.Written {
				delivery = "sent"
			}
			return computer.Receipt{ActionID: a.ActionID, Delivery: delivery, Verified: false}, err
		}
		verified := writeRes.ReadbackHeld
		if d.bridge.Policy.RequiresReadback() {
			rb, err := d.bridge.VerifyReadback(ctx, d.expectedOrigin)
			if err != nil {
				return computer.Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: false}, err
			}
			verified = verified && rb.AllHeld
		}
		return computer.Receipt{
			ActionID:           a.ActionID,
			Delivery:           "sent",
			DispatchedAtMillis: uint64(time.Now().UnixMilli()),
			Verified:           verified,
		}, nil

	case "press", "click":
		clickRes, err := d.bridge.ClickDOM(ctx, d.expectedOrigin, domSel, DefaultDOMBudget())
		if err != nil {
			delivery := "not_sent"
			if clickRes.Written {
				delivery = "sent"
			}
			return computer.Receipt{ActionID: a.ActionID, Delivery: delivery, Verified: false}, err
		}
		return computer.Receipt{
			ActionID:           a.ActionID,
			Delivery:           "sent",
			DispatchedAtMillis: uint64(time.Now().UnixMilli()),
			Verified:           clickRes.Written,
		}, nil

	default:
		return computer.Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &computer.BrokerError{
			Code:     "unsupported",
			Delivery: "not_sent",
			Message:  fmt.Sprintf("unsupported browser DOM action kind %q", a.Kind),
		}
	}
}

// Control fences the browser DOM session epoch on pause/cancel transitions.
func (d *browserDOMDesktop) Control(_ context.Context, session computer.Session, kind string) (computer.Session, error) {
	d.mu.Lock()
	d.paused = (kind == "pause")
	clear(d.approvals)
	d.mu.Unlock()
	session.Epoch++
	return session, nil
}

// Resume advances the browser DOM session epoch after human takeover.
func (d *browserDOMDesktop) Resume(_ context.Context, session computer.Session, _ string) (computer.Session, error) {
	d.mu.Lock()
	d.paused = false
	clear(d.approvals)
	d.mu.Unlock()
	session.Epoch++
	return session, nil
}

// Focus revalidates the active browser page's origin and URL path without
// changing the session epoch, satisfying computer.Focuser for change-action
// approval revalidation.
func (d *browserDOMDesktop) Focus(ctx context.Context, session computer.Session) (computer.Session, error) {
	if d.bridge == nil {
		return session, errors.New("browser DOM bridge is not initialized")
	}
	if _, err := d.bridge.checkCurrentTarget(ctx, d.expectedOrigin); err != nil {
		return session, err
	}
	d.mu.Lock()
	clear(d.approvals)
	d.mu.Unlock()
	return session, nil
}

// Close cleanly closes the underlying PolicyGatedBrowserBridge.
func (d *browserDOMDesktop) Close() error {
	if d == nil || d.bridge == nil {
		return nil
	}
	return d.bridge.Close()
}

// isBrowserTarget reports whether a workflow run targets a browser DOM/CDP
// surface rather than a native OS window broker.
func isBrowserTarget(binding tenantBinding, req StartRequest) bool {
	if len(binding.Policy.AllowedOrigins) == 0 {
		return false
	}
	if req.BrowserURL != "" || req.BrowserMode != "" || req.BrowserDebugURL != "" || req.ChromeBinary != "" {
		return true
	}
	return binding.Profile.TargetOrigin != "" || binding.Profile.StartURL != "" || binding.Profile.BrowserMode != ""
}

// openBrowserSession selects the browser transport under the reviewed policy,
// connects or launches a loopback CDP browser adapter, navigates to targetURL
// if configured, wraps it in PolicyGatedBrowserBridge, and verifies the active
// origin and URL path. Interactive sessions without an extension bridge fail
// closed with ErrExtensionTransportUnavailable.
func (a *App) openBrowserSession(ctx context.Context, binding tenantBinding, req StartRequest) (*PolicyGatedBrowserBridge, string, string, error) {
	targetURL := req.BrowserURL
	if targetURL == "" {
		targetURL = binding.Profile.StartURL
	}
	targetOrigin := binding.Profile.TargetOrigin
	if targetURL != "" {
		var err error
		targetOrigin, err = CanonicalOrigin(targetURL)
		if err != nil {
			return nil, "", "", fmt.Errorf("%w: %v", ErrOriginDisallowedByPolicy, err)
		}
	} else if targetOrigin == "" && len(binding.Policy.AllowedOrigins) == 1 {
		targetOrigin = binding.Policy.AllowedOrigins[0]
	}

	mode := req.BrowserMode
	if mode == "" {
		mode = binding.Profile.BrowserMode
	}
	if mode == "" {
		mode = SessionModeHeadless
	}

	if req.BrowserDebugURL != "" {
		if err := ValidateLoopbackEndpoint(req.BrowserDebugURL); err != nil {
			return nil, "", "", err
		}
	}

	transport, err := SelectBrowserTransport(TransportSelectionRequest{
		Mode:               mode,
		TargetOrigin:       targetOrigin,
		ExtensionAvailable: false,
		CDPAvailable:       true,
		BiDiAvailable:      false,
	}, binding.Policy)
	if err != nil {
		return nil, "", "", err
	}
	if targetURL != "" && !binding.Policy.AllowsURL(targetURL) {
		return nil, "", "", ErrURLPathDisallowedByPolicy
	}

	var adapter BrowserDOMAdapter
	if a.browserAdapterFactory != nil {
		adapter, err = a.browserAdapterFactory(ctx, transport, req)
	} else if req.BrowserDebugURL != "" {
		adapter, err = NewCDPBrowserAdapter(ctx, req.BrowserDebugURL)
	} else {
		adapter, err = LaunchHeadlessChromiumCDP(ctx, req.ChromeBinary)
	}
	if err != nil {
		return nil, "", "", err
	}

	bridge, err := NewPolicyGatedBrowserBridge(binding.Policy, adapter)
	if err != nil {
		_ = adapter.Close()
		return nil, "", "", err
	}

	if targetURL != "" {
		if nav, ok := adapter.(interface {
			Navigate(context.Context, string) error
		}); ok {
			if err := nav.Navigate(ctx, targetURL); err != nil {
				_ = bridge.Close()
				return nil, "", "", err
			}
		}
	}

	currentURL, err := bridge.checkCurrentTarget(ctx, targetOrigin)
	if err != nil {
		_ = bridge.Close()
		return nil, "", "", err
	}
	return bridge, targetOrigin, currentURL, nil
}
