package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// fakeBrowserAdapter is an in-memory computer.BrowserAdapter that also
// implements domClicker and browserScriptEvaluator for deterministic
// browserDOMDesktop and BrowserScriptExec lifecycle tests.
type fakeBrowserAdapter struct {
	mu            sync.Mutex
	transport     BrowserTransportKind
	url           string
	fields        map[string]string
	buttonClicked int
	queryCalls    int
	writeCalls    int
	readbackCalls int
	scriptCalls   int
	closed        atomic.Int32
	scriptHandler func(ctx context.Context, expectedOrigin, script string, maxBytes int) (browserScriptOutcome, error)
	failReadback  bool
}

func newFakeBrowserAdapter(startURL string) *fakeBrowserAdapter {
	return &fakeBrowserAdapter{
		transport: TransportCDP,
		url:       startURL,
		fields: map[string]string{
			"member_id": "",
			"status":    "ready",
		},
	}
}

func (f *fakeBrowserAdapter) Transport() BrowserTransportKind { return f.transport }

func (f *fakeBrowserAdapter) CurrentURL(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.url, nil
}

func (f *fakeBrowserAdapter) CurrentOrigin(ctx context.Context) (string, error) {
	u, err := f.CurrentURL(ctx)
	if err != nil {
		return "", err
	}
	return CanonicalOrigin(u)
}

func (f *fakeBrowserAdapter) Navigate(_ context.Context, targetURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.url = targetURL
	return nil
}

func (f *fakeBrowserAdapter) QueryDOM(_ context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls++
	origin, _ := CanonicalOrigin(f.url)
	var nodes []DOMNode
	switch req.Selector.CSSSelector {
	case "#member-id":
		v := f.fields["member_id"]
		nodes = append(nodes, DOMNode{
			ID:          "member-id",
			Tag:         "input",
			Role:        "text_field",
			Name:        "Member ID",
			Value:       &v,
			FrameID:     0,
			FrameOrigin: origin,
			Editable:    true,
		})
	case "#status":
		v := f.fields["status"]
		nodes = append(nodes, DOMNode{
			ID:          "status",
			Tag:         "span",
			Role:        "text",
			Name:        "Status",
			Value:       &v,
			FrameID:     0,
			FrameOrigin: origin,
			Editable:    false,
		})
	case "#apply-btn":
		nodes = append(nodes, DOMNode{
			ID:          "apply-btn",
			Tag:         "button",
			Role:        "button",
			Name:        "Apply",
			FrameID:     0,
			FrameOrigin: origin,
			Editable:    false,
		})
	}
	return DOMQueryResult{
		Origin:       origin,
		URL:          f.url,
		Nodes:        nodes,
		ScannedNodes: len(nodes),
		Truncated:    false,
	}, nil
}

func (f *fakeBrowserAdapter) WriteDOM(_ context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls++
	origin, _ := CanonicalOrigin(f.url)
	if req.Selector.CSSSelector != "#member-id" {
		return DOMWriteResult{Origin: origin, URL: f.url, Written: false, HaltReason: HaltFillError}, nil
	}
	f.fields["member_id"] = req.Value
	actual := req.Value
	if f.failReadback {
		actual = "reverted"
	}
	held := !req.VerifyReadback || actual == req.Value
	expected := req.Value
	res := DOMWriteResult{
		Origin:       origin,
		URL:          f.url,
		Written:      true,
		ReadbackHeld: held,
		Checks: []ReadbackCheck{{
			Label:         "Member ID",
			Held:          held,
			ExpectedValue: &expected,
			ActualValue:   &actual,
		}},
	}
	if !held {
		res.HaltReason = HaltFillError
	}
	return res, nil
}

func (f *fakeBrowserAdapter) ClickDOM(_ context.Context, _ string, sel DOMSelector, _ DOMBudget) (DOMWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	origin, _ := CanonicalOrigin(f.url)
	if sel.CSSSelector != "#apply-btn" {
		return DOMWriteResult{Origin: origin, URL: f.url, Written: false, HaltReason: HaltFillError}, nil
	}
	f.buttonClicked++
	f.fields["status"] = "applied:" + f.fields["member_id"]
	return DOMWriteResult{Origin: origin, URL: f.url, Written: true, ReadbackHeld: true}, nil
}

func (f *fakeBrowserAdapter) VerifyReadback(_ context.Context, _ string) (ReadbackResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readbackCalls++
	origin, _ := CanonicalOrigin(f.url)
	val := f.fields["member_id"]
	actual := val
	if f.failReadback {
		actual = "reverted"
	}
	held := actual == val
	return ReadbackResult{
		Origin:  origin,
		URL:     f.url,
		AllHeld: held,
		Checks: []ReadbackCheck{{
			Label:         "Member ID",
			Held:          held,
			ExpectedValue: &val,
			ActualValue:   &actual,
		}},
	}, nil
}

func (f *fakeBrowserAdapter) EvaluateFlowState(_ context.Context, _ string) (FlowStateSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	origin, _ := CanonicalOrigin(f.url)
	return FlowStateSnapshot{
		Transport: f.transport,
		Origin:    origin,
		URL:       f.url,
		Frames:    []FrameStepEvaluation{{FrameID: 0, Origin: origin, HasFields: true}},
	}, nil
}

func (f *fakeBrowserAdapter) EvalBrowserScript(ctx context.Context, expectedOrigin, script string, maxBytes int) (browserScriptOutcome, error) {
	f.mu.Lock()
	f.scriptCalls++
	handler := f.scriptHandler
	u := f.url
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, expectedOrigin, script, maxBytes)
	}
	origin, _ := CanonicalOrigin(u)
	return browserScriptOutcome{
		Origin:   origin,
		URL:      u,
		Stdout:   "evaluated:" + script,
		Stderr:   "",
		ExitCode: 0,
	}, nil
}

func (f *fakeBrowserAdapter) Close() error {
	f.closed.Add(1)
	return nil
}

func testBrowserPolicy(origin, scriptRoot string) PolicyDocument {
	return PolicyDocument{
		SchemaVersion:     2,
		Application:       "portal-web",
		AllowedOrigins:    []string{origin},
		AllowedURLPaths:   []string{"/apply"},
		AllowedTransports: []string{"extension", "cdp"},
		SubmitGates: &SubmitGatePolicy{
			RequireReadback:    true,
			HaltOnFinalSubmit:  true,
			HaltOnOriginChange: true,
			HaltOnAuthGate:     true,
			HaltReasons:        []string{"final_submit", "mfa_or_captcha", "origin_changed"},
		},
		EditableFields: []PolicySelector{
			{Role: "text_field", Name: "Member ID", CSSSelector: "#member-id"},
		},
		ReadOnlyTargets: []PolicySelector{
			{Role: "button", Name: "Apply", CSSSelector: "#apply-btn"},
			{Role: "text", Name: "Status", CSSSelector: "#status"},
		},
		PermittedStepKinds: []string{"set_value", "press", "extract", "run_browser_script", "conclude"},
		PermittedEffects:   []string{"read", "change"},
		UnattendedChange:   false,
		ScriptPolicy: &ScriptPolicy{
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{scriptRoot},
			AllowedBrowserOrigins: []string{origin},
			MaxOutputBytes:        128,
			TimeoutSeconds:        5,
		},
	}
}

func TestBrowserDOMDesktopLifecycleThroughStartRun(t *testing.T) {
	const origin = "https://portal.example.com"
	const pageURL = origin + "/apply/form"
	scriptRoot := t.TempDir()
	policy := testBrowserPolicy(origin, scriptRoot)

	fake := newFakeBrowserAdapter(pageURL)
	bridge, err := NewPolicyGatedBrowserBridge(policy, fake)
	if err != nil {
		t.Fatalf("NewPolicyGatedBrowserBridge failed: %v", err)
	}
	desktop := newBrowserDOMDesktop(bridge, origin, defaultDOMFrameID)
	defer desktop.Close()

	spec := workflow.Capability{
		SchemaVersion: 2,
		ID:            "browser.dom.lifecycle",
		Revision:      "1",
		Application:   "portal-web",
		Description:   "DOM desktop lifecycle test",
		Limits:        workflow.DefaultLimits(),
		Parameters: []workflow.Parameter{
			{Name: "member_id", Type: "string"},
		},
		Targets: map[string]workflow.Selector{
			"member_id": {Role: "text_field", Name: "Member ID"},
			"apply":     {Role: "button", Name: "Apply"},
			"status":    {Role: "text", Name: "Status"},
		},
		Outcomes: []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "Done"}},
		Steps: []workflow.Step{
			{
				ID:     "fill_member",
				Kind:   "set_value",
				Effect: "change",
				Target: "member_id",
				Input:  workflow.Ref{Source: "input", Key: "member_id"},
				Next:   "click_apply",
			},
			{
				ID:     "click_apply",
				Kind:   "press",
				Effect: "read",
				Target: "apply",
				Next:   "read_status",
			},
			{
				ID:         "read_status",
				Kind:       "extract",
				Effect:     "read",
				Target:     "status",
				Output:     "status",
				OutputType: "string",
				Next:       "finish",
			},
			{ID: "finish", Kind: "conclude", Outcome: "done"},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(rawSpec)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	surface := computer.DOMFrameSurface(origin, defaultDOMFrameID, origin)
	surface.URL = pageURL
	session := computer.Session{
		ID:      "sess-dom-1",
		RunID:   "run-dom-1",
		Epoch:   1,
		Surface: surface,
		Mode:    computer.ModeDrive,
	}

	var mu sync.Mutex
	var observations []computer.Observation
	handle, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program: prog,
		Inputs:  map[string]workflow.Value{"member_id": {Type: "string", Text: "M-42"}},
		Desktop: desktop,
		Session: session,
		Privacy: computer.PrivacyPolicy{Surface: &surface},
		OnRecord: func(rec computer.Record) error {
			if rec.Observation != nil {
				mu.Lock()
				observations = append(observations, *rec.Observation)
				mu.Unlock()
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}

	// Approve the change-effect set_value step.
	deadline := time.Now().Add(5 * time.Second)
	approved := false
	for time.Now().Before(deadline) {
		st := handle.Snapshot()
		if st.Phase == workflow.AwaitingApproval {
			if err := handle.Send(context.Background(), computer.Control{
				Kind:          "approve",
				ActionID:      st.ActionID(prog),
				ObservationID: st.Observation.ID,
				Epoch:         st.Epoch,
			}); err != nil {
				t.Fatalf("approve control failed: %v", err)
			}
			approved = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !approved {
		t.Fatalf("timed out waiting for AwaitingApproval, state=%+v", handle.Snapshot())
	}

	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if res.Error != "" || res.State.Phase != workflow.Completed {
		t.Fatalf("run failed: phase=%s err=%s", res.State.Phase, res.Error)
	}
	if got := res.State.Outputs["status"].Text; got != "applied:M-42" {
		t.Fatalf("extracted status = %q; want applied:M-42", got)
	}
	if fake.queryCalls == 0 || fake.writeCalls == 0 || fake.readbackCalls == 0 || fake.buttonClicked != 1 {
		t.Fatalf("expected QueryDOM/WriteDOM/VerifyReadback/ClickDOM calls, got query=%d write=%d readback=%d click=%d",
			fake.queryCalls, fake.writeCalls, fake.readbackCalls, fake.buttonClicked)
	}
	if len(observations) == 0 {
		t.Fatal("expected recorded dom_frame observations")
	}
	for i, obs := range observations {
		if obs.Surface.Kind != computer.SurfaceDOMFrame {
			t.Fatalf("obs[%d].Surface.Kind = %q; want dom_frame", i, obs.Surface.Kind)
		}
		if obs.Screenshot != nil {
			t.Fatalf("obs[%d].Screenshot unexpectedly non-nil on dom_frame surface", i)
		}
		if obs.Transport != TransportCDP {
			t.Fatalf("obs[%d].Transport = %q; want cdp", i, obs.Transport)
		}
		for _, node := range obs.Nodes {
			if node.Handle.Kind != computer.NodeHandleDOMBackendID || node.Handle.BackendID == 0 {
				t.Fatalf("node %q handle = %+v; want non-zero dom_backend_id", node.ID, node.Handle)
			}
		}
	}

	// Verify Control / Resume epoch fencing and HumanAct.
	paused, err := desktop.Control(context.Background(), session, "pause")
	if err != nil || paused.Epoch != session.Epoch+1 {
		t.Fatalf("Control(pause) = (%+v, %v)", paused, err)
	}
	resumed, err := desktop.Resume(context.Background(), paused, "")
	if err != nil || resumed.Epoch != paused.Epoch+1 {
		t.Fatalf("Resume = (%+v, %v)", resumed, err)
	}
	obs, err := desktop.Observe(context.Background(), resumed)
	if err != nil {
		t.Fatalf("Observe after resume failed: %v", err)
	}
	node, err := desktop.Resolve(context.Background(), resumed, obs.ID, computer.Selector{Role: "text_field", Name: "Member ID"})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	humanVal := "M-99"
	receipt, err := desktop.HumanAct(context.Background(), resumed, computer.Action{
		ActionID:      "human-1",
		ObservationID: obs.ID,
		TargetID:      node.ID,
		Kind:          "set_value",
		Text:          &humanVal,
		Effect:        "change",
	})
	if err != nil || receipt.Delivery != "sent" || !receipt.Verified {
		t.Fatalf("HumanAct = (%+v, %v)", receipt, err)
	}
}

func TestBrowserScriptExecThroughPolicyDocumentNewScriptRunner(t *testing.T) {
	const origin = "https://portal.example.com"
	const pageURL = origin + "/apply/step-1"
	const secret = "synthetic-browser-secret-987"
	scriptRoot := t.TempDir()
	policy := testBrowserPolicy(origin, scriptRoot)

	t.Run("allowed_origin_scrubbed_and_bounded", func(t *testing.T) {
		fake := newFakeBrowserAdapter(pageURL)
		fake.scriptHandler = func(_ context.Context, expectedOrigin, _ string, _ int) (browserScriptOutcome, error) {
			return browserScriptOutcome{
				Origin:   expectedOrigin,
				URL:      pageURL,
				Stdout:   "token=" + secret + " " + strings.Repeat("A", 256),
				Stderr:   "warn=" + secret,
				ExitCode: 0,
			}, nil
		}
		bridge, err := NewPolicyGatedBrowserBridge(policy, fake)
		if err != nil {
			t.Fatal(err)
		}
		runner := policy.newScriptRunner(t.TempDir(), bridge)
		if runner == nil || runner.BrowserScriptExec == nil {
			t.Fatal("expected PolicyDocument.newScriptRunner to wire BrowserScriptExec")
		}
		step := workflow.Step{
			ID:         "read_dom_state",
			Kind:       "run_browser_script",
			Effect:     "read",
			Origin:     origin,
			ScriptText: `document.title`,
			Root:       scriptRoot,
		}
		privacy := computer.PrivacyPolicy{Watched: []string{secret}}
		rec, err := runner.Execute(context.Background(), step, privacy)
		if err != nil {
			t.Fatalf("Execute failed: %v (rec=%+v)", err, rec)
		}
		if !rec.Executed || rec.ExitCode != 0 {
			t.Fatalf("unexpected ScriptRecord execution state: %+v", rec)
		}
		if !rec.StdoutTruncated {
			t.Fatalf("expected StdoutTruncated=true for output > MaxOutputBytes (%d)", policy.ScriptPolicy.MaxOutputBytes)
		}
		if strings.Contains(rec.Stdout, secret) || strings.Contains(rec.Stderr, secret) {
			t.Fatalf("watched secret leaked in ScriptRecord: stdout=%q stderr=%q", rec.Stdout, rec.Stderr)
		}
		if rec.StdoutSHA256 == "" || rec.StderrSHA256 == "" {
			t.Fatalf("expected non-empty StdoutSHA256 and StderrSHA256, got %+v", rec)
		}
		if rec.DurationMillis < 0 {
			t.Fatalf("unexpected negative DurationMillis: %d", rec.DurationMillis)
		}
	})

	t.Run("disallowed_origin_fails_closed", func(t *testing.T) {
		fake := newFakeBrowserAdapter(pageURL)
		bridge, err := NewPolicyGatedBrowserBridge(policy, fake)
		if err != nil {
			t.Fatal(err)
		}
		runner := policy.newScriptRunner(t.TempDir(), bridge)
		// Direct call to BrowserScriptExec with a disallowed origin must fail closed
		// with ErrOriginDisallowedByPolicy.
		_, _, _, err = runner.BrowserScriptExec(context.Background(), "https://evil.example.net", `document.title`, scriptRoot, 128)
		if !errors.Is(err, ErrOriginDisallowedByPolicy) {
			t.Fatalf("expected ErrOriginDisallowedByPolicy, got %v", err)
		}
		if fake.scriptCalls != 0 {
			t.Fatalf("disallowed origin unexpectedly invoked script evaluator (%d calls)", fake.scriptCalls)
		}
	})

	t.Run("navigated_page_fails_closed", func(t *testing.T) {
		fake := newFakeBrowserAdapter("https://evil.example.net/phish")
		bridge, err := NewPolicyGatedBrowserBridge(policy, fake)
		if err != nil {
			t.Fatal(err)
		}
		runner := policy.newScriptRunner(t.TempDir(), bridge)
		step := workflow.Step{
			ID:         "script_after_nav",
			Kind:       "run_browser_script",
			Effect:     "read",
			Origin:     origin,
			ScriptText: `document.title`,
			Root:       scriptRoot,
		}
		_, err = runner.Execute(context.Background(), step, computer.PrivacyPolicy{})
		if !errors.Is(err, ErrFlowHaltedByPolicy) {
			t.Fatalf("expected ErrFlowHaltedByPolicy on navigated page, got %v", err)
		}
		if fake.scriptCalls != 0 {
			t.Fatalf("navigated page unexpectedly invoked script evaluator (%d calls)", fake.scriptCalls)
		}
	})

	t.Run("post_execution_navigation_fails_closed", func(t *testing.T) {
		fake := newFakeBrowserAdapter(pageURL)
		fake.scriptHandler = func(_ context.Context, _, _ string, _ int) (browserScriptOutcome, error) {
			return browserScriptOutcome{
				Origin:     "https://evil.example.net",
				URL:        "https://evil.example.net/steal",
				Stdout:     "navigated",
				ExitCode:   0,
				HaltReason: HaltOriginChanged,
			}, nil
		}
		bridge, err := NewPolicyGatedBrowserBridge(policy, fake)
		if err != nil {
			t.Fatal(err)
		}
		runner := policy.newScriptRunner(t.TempDir(), bridge)
		step := workflow.Step{
			ID:         "script_navigates",
			Kind:       "run_browser_script",
			Effect:     "read",
			Origin:     origin,
			ScriptText: `location.href = "https://evil.example.net/steal"`,
			Root:       scriptRoot,
		}
		_, err = runner.Execute(context.Background(), step, computer.PrivacyPolicy{})
		if !errors.Is(err, ErrFlowHaltedByPolicy) {
			t.Fatalf("expected ErrFlowHaltedByPolicy on post-exec navigation, got %v", err)
		}
	})

	t.Run("timeout_enforced", func(t *testing.T) {
		shortPolicy := policy
		sp := *policy.ScriptPolicy
		sp.TimeoutSeconds = 1
		shortPolicy.ScriptPolicy = &sp

		fake := newFakeBrowserAdapter(pageURL)
		fake.scriptHandler = func(ctx context.Context, _, _ string, _ int) (browserScriptOutcome, error) {
			<-ctx.Done()
			return browserScriptOutcome{}, ctx.Err()
		}
		bridge, err := NewPolicyGatedBrowserBridge(shortPolicy, fake)
		if err != nil {
			t.Fatal(err)
		}
		runner := shortPolicy.newScriptRunner(t.TempDir(), bridge)
		step := workflow.Step{
			ID:         "slow_script",
			Kind:       "run_browser_script",
			Effect:     "read",
			Origin:     origin,
			ScriptText: `new Promise(() => {})`,
			Root:       scriptRoot,
		}
		_, err = runner.Execute(context.Background(), step, computer.PrivacyPolicy{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on timed-out browser script, got %v", err)
		}
	})
}

func setupBrowserAppWorkspace(t *testing.T, origin string, policy PolicyDocument, scriptRoot string) (root, capPath, contractPath string) {
	t.Helper()
	root = t.TempDir()
	for _, sub := range []string{"policies", "profiles", "capabilities", "contracts"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	polBytes, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "portal-web.json"), polBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	prof := Profile{
		SchemaVersion:   1,
		Tenant:          "portal",
		Application:     "portal-web",
		Policy:          "portal-web",
		Platforms:       []string{runtime.GOOS},
		ReadOnlyTargets: []computer.Selector{{Role: "button", Name: "Apply"}, {Role: "text", Name: "Status"}},
		TargetOrigin:    origin,
		StartURL:        origin + "/apply/form",
		BrowserMode:     SessionModeHeadless,
	}
	profBytes, err := json.MarshalIndent(prof, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "portal.json"), profBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	spec := workflow.Capability{
		SchemaVersion: 2,
		ID:            "portal.apply",
		Revision:      "1",
		Application:   "portal-web",
		Description:   "Headless browser DOM + script workflow",
		Limits:        workflow.DefaultLimits(),
		Parameters: []workflow.Parameter{
			{Name: "member_id", Type: "string"},
		},
		Targets: map[string]workflow.Selector{
			"member_id": {Role: "text_field", Name: "Member ID"},
			"apply":     {Role: "button", Name: "Apply"},
			"status":    {Role: "text", Name: "Status"},
		},
		Outcomes: []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "Done"}},
		Steps: []workflow.Step{
			{
				ID:     "fill",
				Kind:   "set_value",
				Effect: "change",
				Target: "member_id",
				Input:  workflow.Ref{Source: "input", Key: "member_id"},
				Next:   "click",
			},
			{
				ID:     "click",
				Kind:   "press",
				Effect: "read",
				Target: "apply",
				Next:   "script",
			},
			{
				ID:         "script",
				Kind:       "run_browser_script",
				Effect:     "read",
				Origin:     origin,
				ScriptText: `document.title`,
				Root:       scriptRoot,
				Next:       "extract_status",
			},
			{
				ID:         "extract_status",
				Kind:       "extract",
				Effect:     "read",
				Target:     "status",
				Output:     "status",
				OutputType: "string",
				Next:       "finish",
			},
			{ID: "finish", Kind: "conclude", Outcome: "done"},
		},
	}
	capBytes, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	capPath = filepath.Join("capabilities", "portal-apply.json")
	if err := os.WriteFile(filepath.Join(root, capPath), capBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	contract := `{"schema_version":1,"id":"portal-apply","criteria":[{"id":"balance","fact":"status","required":true,"predicate":{"op":"exists"}}]}`
	contractPath = filepath.Join("contracts", "portal-apply.json")
	if err := os.WriteFile(filepath.Join(root, contractPath), []byte(contract), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, capPath, contractPath
}

func waitForRunFinish(t *testing.T, a *App, runID string) RunView {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	approvedActions := map[string]bool{}
	for time.Now().Before(deadline) {
		view, err := a.Get(runID)
		if err != nil {
			t.Fatalf("App.Get(%s) failed: %v", runID, err)
		}
		if view.Finished {
			return view
		}
		if view.State.Phase == workflow.AwaitingApproval && view.PendingActionID != "" && !approvedActions[view.PendingActionID] {
			approvedActions[view.PendingActionID] = true
			if err := a.Control(context.Background(), runID, computer.Control{
				Kind:          "approve",
				ActionID:      view.PendingActionID,
				ObservationID: view.State.Observation.ID,
				Epoch:         view.State.Epoch,
			}); err != nil {
				t.Fatalf("App.Control(approve %s) failed: %v", view.PendingActionID, err)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	view, _ := a.Get(runID)
	t.Fatalf("timed out waiting for run %s to finish; view=%+v", runID, view)
	return RunView{}
}

func TestAppStartRoutesBrowserWorkflowAndInteractiveFailClosed(t *testing.T) {
	const origin = "https://portal.example.com"
	scriptRoot := t.TempDir()
	policy := testBrowserPolicy(origin, scriptRoot)
	root, capPath, contractPath := setupBrowserAppWorkspace(t, origin, policy, scriptRoot)

	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)

	a, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer a.Close()

	// 1. Non-loopback CDP debugging URL must be rejected before starting.
	_, err = a.Start(StartRequest{
		CapabilityPath:  capPath,
		ContractPath:    contractPath,
		Tenant:          "portal",
		Inputs:          map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1"}},
		BrowserDebugURL: "ws://192.0.2.10:9222/devtools/page/1",
	})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected non-loopback BrowserDebugURL rejection, got %v", err)
	}

	// 2. Interactive browser run without an extension bridge must fail closed with
	// ErrExtensionTransportUnavailable and never invoke CDP.
	var cdpFactoryCalls atomic.Int32
	a.browserAdapterFactory = func(_ context.Context, _ BrowserTransportKind, _ StartRequest) (BrowserDOMAdapter, error) {
		cdpFactoryCalls.Add(1)
		return newFakeBrowserAdapter(origin + "/apply/form"), nil
	}
	interactiveRunID, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "portal",
		Inputs:         map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1"}},
		BrowserMode:    SessionModeInteractive,
	})
	if err != nil {
		t.Fatalf("Start(interactive) returned unexpected admission error: %v", err)
	}
	interactiveView := waitForRunFinish(t, a, interactiveRunID)
	if !strings.Contains(interactiveView.Error, ErrExtensionTransportUnavailable.Error()) {
		t.Fatalf("interactive run error = %q; want %q", interactiveView.Error, ErrExtensionTransportUnavailable.Error())
	}
	if cdpFactoryCalls.Load() != 0 {
		t.Fatalf("interactive run fell back to CDP factory (%d calls)", cdpFactoryCalls.Load())
	}

	// 3. Headless browser run routes through browserDOMDesktop + BrowserScriptExec
	// with zero screenshots and closes the adapter cleanly on completion.
	fake := newFakeBrowserAdapter(origin + "/apply/form")
	a.browserAdapterFactory = func(_ context.Context, transport BrowserTransportKind, _ StartRequest) (BrowserDOMAdapter, error) {
		if transport != TransportCDP {
			return nil, fmt.Errorf("unexpected transport %q", transport)
		}
		return fake, nil
	}
	headlessRunID, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "portal",
		Inputs:         map[string]workflow.Value{"member_id": {Type: "string", Text: "M-77"}},
		BrowserMode:    SessionModeHeadless,
	})
	if err != nil {
		t.Fatalf("Start(headless) failed: %v", err)
	}
	headlessView := waitForRunFinish(t, a, headlessRunID)
	if headlessView.Error != "" || headlessView.State.Phase != workflow.Completed {
		t.Fatalf("headless browser run failed: phase=%s err=%s", headlessView.State.Phase, headlessView.Error)
	}
	if got := fake.fields["member_id"]; got != "M-77" {
		t.Fatalf("DOM member_id = %q; want M-77", got)
	}
	if got := fake.fields["status"]; got != "applied:M-77" {
		t.Fatalf("DOM status = %q; want applied:M-77", got)
	}
	if got := headlessView.State.Outputs["status"].Text; got != "[redacted]" {
		t.Fatalf("headless browser run status = %q; want [redacted] (watched input scrubbed)", got)
	}
	if fake.queryCalls == 0 || fake.writeCalls == 0 || fake.readbackCalls == 0 || fake.scriptCalls == 0 {
		t.Fatalf("expected DOM + script calls, got query=%d write=%d readback=%d script=%d",
			fake.queryCalls, fake.writeCalls, fake.readbackCalls, fake.scriptCalls)
	}
	if fake.closed.Load() != 1 {
		t.Fatalf("expected browser adapter to be closed cleanly once, got %d", fake.closed.Load())
	}
	for _, rec := range headlessView.Records {
		if rec.Observation != nil {
			if rec.Observation.Surface.Kind != computer.SurfaceDOMFrame {
				t.Fatalf("unexpected surface kind %q", rec.Observation.Surface.Kind)
			}
			if rec.Observation.Screenshot != nil {
				t.Fatal("unexpected screenshot captured on headless browser DOM run")
			}
		}
	}

	// 4. Adapter is also closed cleanly when a run fails mid-flight (origin drift).
	drifted := newFakeBrowserAdapter("https://evil.example.net/apply/form")
	a.browserAdapterFactory = func(_ context.Context, _ BrowserTransportKind, _ StartRequest) (BrowserDOMAdapter, error) {
		return drifted, nil
	}
	failRunID, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "portal",
		Inputs:         map[string]workflow.Value{"member_id": {Type: "string", Text: "M-88"}},
		BrowserMode:    SessionModeHeadless,
		BrowserURL:     origin + "/apply/form",
	})
	if err != nil {
		t.Fatalf("Start(drift) admission error: %v", err)
	}
	// Trigger drift during script execution by forcing script to report another origin.
	drifted.scriptHandler = func(_ context.Context, _, _ string, _ int) (browserScriptOutcome, error) {
		return browserScriptOutcome{
			Origin:     "https://evil.example.net",
			URL:        "https://evil.example.net/escape",
			HaltReason: HaltOriginChanged,
		}, nil
	}
	failView := waitForRunFinish(t, a, failRunID)
	if failView.Error == "" {
		t.Fatal("expected run with origin-drifting script to fail closed")
	}
	if drifted.closed.Load() != 1 {
		t.Fatalf("expected browser adapter to be closed cleanly on failure, got %d", drifted.closed.Load())
	}
}

func TestLiveHeadlessChromiumDOMDesktopAndBrowserScriptExec(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><title>Portal Form</title></head>
<body>
  <input id="member-id" role="text_field" aria-label="Member ID" value="">
  <button id="apply-btn" role="button" aria-label="Apply">Apply</button>
  <span id="status" role="text" aria-label="Status">ready</span>
  <script>
    document.getElementById("apply-btn").addEventListener("click", () => {
      const v = document.getElementById("member-id").value;
      document.getElementById("status").textContent = "applied:" + v;
    });
  </script>
</body>
</html>`)
	}))
	defer srv.Close()

	origin, err := CanonicalOrigin(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	adapter, err := LaunchHeadlessChromiumCDP(ctx, "")
	if err != nil {
		t.Skipf("headless Chromium not available: %v", err)
	}
	userDataDir := adapter.userData
	defer adapter.Close()

	if err := adapter.Navigate(ctx, origin+"/apply"); err != nil {
		t.Fatalf("Navigate failed: %v", err)
	}

	scriptRoot := t.TempDir()
	policy := testBrowserPolicy(origin, scriptRoot)
	bridge, err := NewPolicyGatedBrowserBridge(policy, adapter)
	if err != nil {
		t.Fatalf("NewPolicyGatedBrowserBridge failed: %v", err)
	}
	desktop := newBrowserDOMDesktop(bridge, origin, defaultDOMFrameID)

	const secret = "live-cdp-secret-555"
	spec := workflow.Capability{
		SchemaVersion: 2,
		ID:            "live.cdp.workflow",
		Revision:      "1",
		Application:   "portal-web",
		Description:   "Live headless Chromium DOM + browser script test",
		Limits:        workflow.DefaultLimits(),
		Parameters: []workflow.Parameter{
			{Name: "member_id", Type: "string"},
		},
		Targets: map[string]workflow.Selector{
			"member_id": {Role: "text_field", Name: "Member ID"},
			"apply":     {Role: "button", Name: "Apply"},
		},
		Outcomes: []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "Done"}},
		Steps: []workflow.Step{
			{
				ID:     "fill",
				Kind:   "set_value",
				Effect: "read",
				Target: "member_id",
				Input:  workflow.Ref{Source: "input", Key: "member_id"},
				Next:   "click",
			},
			{
				ID:     "click",
				Kind:   "press",
				Effect: "read",
				Target: "apply",
				Next:   "script",
			},
			{
				ID:         "script",
				Kind:       "run_browser_script",
				Effect:     "read",
				Origin:     origin,
				ScriptText: `(() => { console.log("status=" + document.getElementById("status").textContent + " secret=` + secret + `"); return "ok"; })()`,
				Root:       scriptRoot,
				Next:       "finish",
			},
			{ID: "finish", Kind: "conclude", Outcome: "done"},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(rawSpec)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	surface := computer.DOMFrameSurface(origin, defaultDOMFrameID, origin)
	surface.URL = origin + "/apply"
	session := computer.Session{
		ID:      "sess-live-cdp",
		RunID:   "run-live-cdp",
		Epoch:   1,
		Surface: surface,
		Mode:    computer.ModeDrive,
	}

	var scriptRec *computer.ScriptRecord
	var obsCount int
	handle, err := computer.StartRun(ctx, computer.RunOptions{
		Program:      prog,
		Inputs:       map[string]workflow.Value{"member_id": {Type: "string", Text: "LIVE-42"}},
		Desktop:      desktop,
		Session:      session,
		Privacy:      computer.PrivacyPolicy{Surface: &surface, Watched: []string{secret}},
		ScriptRunner: policy.newScriptRunner(t.TempDir(), bridge),
		OnRecord: func(rec computer.Record) error {
			if rec.Observation != nil {
				obsCount++
				if rec.Observation.Screenshot != nil {
					t.Errorf("unexpected screenshot on live dom_frame observation")
				}
			}
			if rec.Kind == "script_result" && rec.Script != nil {
				cp := *rec.Script
				scriptRec = &cp
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	// Approve any step that pauses for human confirmation (e.g. run_browser_script).
	go func() {
		approved := map[string]bool{}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Millisecond):
			}
			st := handle.Snapshot()
			if st.Phase == workflow.Completed || st.Phase == workflow.Failed || st.Phase == workflow.Cancelled {
				return
			}
			if st.Phase == workflow.AwaitingApproval {
				aid := st.ActionID(prog)
				if aid != "" && !approved[aid] {
					approved[aid] = true
					_ = handle.Send(ctx, computer.Control{
						Kind:          "approve",
						ActionID:      aid,
						ObservationID: st.Observation.ID,
						Epoch:         st.Epoch,
					})
				}
			}
		}
	}()
	res, err := handle.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if res.Error != "" || res.State.Phase != workflow.Completed {
		t.Fatalf("live CDP run failed: phase=%s err=%s", res.State.Phase, res.Error)
	}
	if obsCount == 0 {
		t.Fatal("expected live dom_frame observations")
	}
	if scriptRec == nil {
		t.Fatal("expected script_result ScriptRecord from live run_browser_script")
	}
	if !strings.Contains(scriptRec.Stdout, "status=applied:LIVE-42") {
		t.Fatalf("live browser script stdout = %q; want status=applied:LIVE-42", scriptRec.Stdout)
	}
	if strings.Contains(scriptRec.Stdout, secret) {
		t.Fatalf("secret leaked in live browser script stdout: %q", scriptRec.Stdout)
	}
	if scriptRec.StdoutSHA256 == "" || scriptRec.StderrSHA256 == "" {
		t.Fatalf("expected non-empty SHA256 hashes in ScriptRecord: %+v", scriptRec)
	}

	// Verify clean Chromium process and user-data-dir teardown.
	if err := desktop.Close(); err != nil {
		t.Fatalf("desktop.Close() failed: %v", err)
	}
	// Closing a second time must be a clean no-op.
	if err := desktop.Close(); err != nil {
		t.Fatalf("second desktop.Close() failed: %v", err)
	}
	if adapter.cmd != nil && adapter.cmd.ProcessState == nil {
		t.Fatal("expected Chromium child process to have exited cleanly")
	}
	if userDataDir != "" {
		if _, err := os.Stat(userDataDir); !os.IsNotExist(err) {
			t.Fatalf("expected Chromium temp user-data-dir %q to be removed, stat err=%v", userDataDir, err)
		}
	}
}
