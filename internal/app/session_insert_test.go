package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func installShippedVaniWorkspace(t *testing.T, root string) {
	t.Helper()
	for _, rel := range []string{
		"profiles/vani.json",
		"policies/vani.json",
		"profiles/vani-desktop.json",
		"policies/vani-desktop.json",
		"profiles/vani-browser.json",
		"policies/vani-browser.json",
	} {
		raw, err := os.ReadFile(filepath.Join("../..", rel))
		if err != nil {
			t.Fatalf("read shipped %s: %v", rel, err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func waitForPendingInsert(t *testing.T, a *App, runID string) RunView {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		v, err := a.QueryRun(RunQuery{RunID: runID, OmitScreenshot: true})
		if err != nil {
			t.Fatal(err)
		}
		if v.State.Phase == workflow.AwaitingApproval && v.PendingActionID != "" {
			return v
		}
	}
	t.Fatal("timed out waiting for insert_input approval intervention")
	return RunView{}
}

// fakeSessionBrowserAdapter is an in-memory BrowserDOMAdapter for testing
// policy-gated browser autofill through interactive sessions.
type fakeSessionBrowserAdapter struct {
	mu       sync.Mutex
	origin   string
	url      string
	nodes    map[string]DOMNode
	written  map[string]string
	writeErr error
}

func newFakeSessionBrowserAdapter(origin, pageURL string) *fakeSessionBrowserAdapter {
	return &fakeSessionBrowserAdapter{
		origin: origin,
		url:    pageURL,
		nodes: map[string]DOMNode{
			`input[name="email"]`:           {ID: "dom-email", Tag: "input", Role: "text_field", Name: "Email", Editable: true},
			`textarea[name="work_history"]`: {ID: "dom-work", Tag: "textarea", Role: "text_field", Name: "Work History", Editable: true},
			`input[type="password"]`:        {ID: "dom-pass", Tag: "input", Role: "password", Name: "Password", Editable: true},
		},
		written: map[string]string{},
	}
}

func (f *fakeSessionBrowserAdapter) Transport() BrowserTransportKind { return TransportExtension }
func (f *fakeSessionBrowserAdapter) CurrentOrigin(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.origin, nil
}
func (f *fakeSessionBrowserAdapter) CurrentURL(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.url, nil
}
func (f *fakeSessionBrowserAdapter) QueryDOM(_ context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matched []DOMNode
	if n, ok := f.nodes[req.Selector.CSSSelector]; ok {
		matched = append(matched, n)
	}
	return DOMQueryResult{Origin: f.origin, URL: f.url, Nodes: matched, ScannedNodes: len(f.nodes)}, nil
}
func (f *fakeSessionBrowserAdapter) WriteDOM(_ context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return DOMWriteResult{Origin: f.origin, URL: f.url}, f.writeErr
	}
	f.written[req.Selector.CSSSelector] = req.Value
	val := req.Value
	return DOMWriteResult{
		Origin:       f.origin,
		URL:          f.url,
		Written:      true,
		ReadbackHeld: true,
		Checks:       []ReadbackCheck{{Label: req.Selector.Name, Held: true, ExpectedValue: &val, ActualValue: &val}},
	}, nil
}
func (f *fakeSessionBrowserAdapter) VerifyReadback(context.Context, string) (ReadbackResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ReadbackResult{Origin: f.origin, URL: f.url, AllHeld: true}, nil
}
func (f *fakeSessionBrowserAdapter) EvaluateFlowState(context.Context, string) (FlowStateSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return FlowStateSnapshot{Transport: TransportExtension, Origin: f.origin, URL: f.url}, nil
}
func (f *fakeSessionBrowserAdapter) Close() error { return nil }

func TestShippedVaniProfilesAndPoliciesLoadCleanly(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Pure kind:"inputs" profile remains refused by desktop loader.
	if _, err := a.profile(InputsApplication); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("App.profile(vani) = %v, want ErrDesktopRefusesInputs", err)
	}

	// Shipped desktop and browser profiles load cleanly and bind the vani inputs catalog.
	for _, tenant := range []string{VaniDesktopApplication, VaniBrowserApplication} {
		binding, err := a.profile(tenant)
		if err != nil {
			t.Fatalf("App.profile(%q): %v", tenant, err)
		}
		if got := a.inputsCatalogOf(binding.Profile); got != InputsApplication {
			t.Fatalf("%s inputsCatalogOf = %q, want %q", tenant, got, InputsApplication)
		}
		if len(binding.Profile.Parameters) != 11 {
			t.Fatalf("%s bound %d parameters, want 11 from profiles/vani.json", tenant, len(binding.Profile.Parameters))
		}
		if binding.Policy.UnattendedChange {
			t.Fatalf("%s policy must keep unattended_change=false", tenant)
		}
		if len(binding.Policy.SensitiveTargets) == 0 {
			t.Fatalf("%s policy must declare sensitive_targets", tenant)
		}
	}
	browserBinding, err := a.profile(VaniBrowserApplication)
	if err != nil {
		t.Fatal(err)
	}
	if !browserBinding.Policy.AllowsOrigin("https://vani.local") || !browserBinding.Policy.AllowsTransport(TransportExtension) {
		t.Fatalf("vani-browser policy missing reviewed origin/transport: %+v", browserBinding.Policy)
	}
}

func TestSessionInsertInputDesktopApprovalAndPrivacy(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_WINDOW_TITLE", "Vani — Profile")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)

	root := t.TempDir()
	installShippedVaniWorkspace(t, root)
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const emailSecret = "ada-session-secret-991@example.com"
	const workSecret = `[{"company":"Analytical Engines","role":"Lead Mathematician"}]`
	ctx := context.Background()
	if err := a.inputsPut(ctx, InputsApplication, "email", workflow.Value{Type: "string", Text: emailSecret}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputsPut(ctx, InputsApplication, "work_history", workflow.Value{Type: "array", JSON: workflow.JSONData(workSecret)}); err != nil {
		t.Fatal(err)
	}

	// Default-mode agent opens a session in background mode on shipped vani-desktop.
	agentCtx := withAgentCaller(ctx)
	openRes, err := a.OpenSession(agentCtx, SessionOpenRequest{
		Tenant: VaniDesktopApplication,
		PID:    4242,
		Mode:   computer.ModeBackground,
	})
	if err != nil {
		t.Fatal(err)
	}
	view := settle(t, a, openRes.Session.SessionID).Session
	if view.Closed {
		t.Fatalf("session closed during open: %s", view.LastError)
	}
	id := view.SessionID

	// Verify agent admission rules: insert_input is allowed, run.control approve is refused, inputs.get is refused.
	if refusal := a.AdmitAgentLive("jarvis.session.step", json.RawMessage(`{"session_id":"`+id+`","kind":"insert_input"}`), AgentModeDefault); refusal != nil {
		t.Fatalf("default-mode agent refused insert_input: %+v", refusal)
	}
	if refusal := a.AdmitAgentLive("jarvis.run.control", json.RawMessage(`{"run_id":"`+id+`","control":{"kind":"approve","epoch":1}}`), AgentModeDefault); refusal == nil || refusal.Code != ErrAgentRefused {
		t.Fatalf("default-mode agent allowed approve control: %+v", refusal)
	}
	if refusal := a.AdmitAgentLive("jarvis.inputs.get", json.RawMessage(`{"application":"vani","key":"email"}`), AgentModeYolo); refusal == nil || refusal.Code != ErrAgentRefused {
		t.Fatalf("inputs.get allowed in yolo mode: %+v", refusal)
	}

	// 1. Agent proposes blind text injection for email.
	stepRes, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     view.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "email",
			Target:      SessionInsertTarget{Role: "text_field", Name: "Email"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if stepRes.Session.Busy != "insert_input" || len(stepRes.Session.PendingActions) != 1 {
		t.Fatalf("expected paused insert_input, got %+v", stepRes.Session)
	}
	pending := waitForPendingInsert(t, a, id)
	if pending.State.Phase != workflow.AwaitingApproval || pending.PendingActionID == "" {
		t.Fatalf("run view not awaiting approval: %+v", pending)
	}
	if len(pending.PendingDetail) == 0 || !strings.Contains(pending.PendingDetail[0], "vani.email") || !strings.Contains(pending.PendingDetail[0], "Email") {
		t.Fatalf("unexpected pending detail: %+v", pending.PendingDetail)
	}
	ivs, err := a.ListInterventions(id)
	if err != nil || len(ivs) != 1 || ivs[0].Status != "pending" || ivs[0].ID != pending.PendingActionID {
		t.Fatalf("interventions = %+v, err = %v", ivs, err)
	}

	// No secret in session view, run view, or interventions while waiting.
	for name, obj := range map[string]any{"session": stepRes, "run": pending, "interventions": ivs} {
		raw, _ := json.Marshal(obj)
		if strings.Contains(string(raw), emailSecret) {
			t.Fatalf("%s leaked secret while waiting: %s", name, raw)
		}
	}

	// Human approves via jarvis.run.control.
	if err := a.Control(ctx, id, computer.Control{
		Kind:     "approve",
		Epoch:    pending.State.Epoch,
		ActionID: pending.PendingActionID,
	}); err != nil {
		t.Fatalf("human approve failed: %v", err)
	}
	afterEmail := settle(t, a, id)
	if afterEmail.Session.LastError != "" || afterEmail.Session.DispatchedCount != 1 {
		t.Fatalf("after email approval: %+v", afterEmail.Session)
	}
	var action computer.Action
	rawAct, err := os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawAct, &action); err != nil {
		t.Fatal(err)
	}
	if action.Kind != "set_value" || action.TargetID != "email" || action.Text == nil || *action.Text != emailSecret || !action.Sensitive {
		t.Fatalf("unexpected broker action: %+v", action)
	}

	// 2. Agent proposes blind structured-field (array) injection for work_history.
	if _, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     afterEmail.Session.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "work_history",
			Target:      SessionInsertTarget{Role: "text_field", Name: "Work History"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pendingWork := waitForPendingInsert(t, a, id)
	if err := a.Control(ctx, id, computer.Control{
		Kind:     "approve",
		Epoch:    pendingWork.State.Epoch,
		ActionID: pendingWork.PendingActionID,
	}); err != nil {
		t.Fatalf("human approve work_history failed: %v", err)
	}
	afterWork := settle(t, a, id)
	if afterWork.Session.LastError != "" || afterWork.Session.DispatchedCount != 2 {
		t.Fatalf("after work_history approval: %+v", afterWork.Session)
	}
	rawAct, err = os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawAct, &action); err != nil {
		t.Fatal(err)
	}
	if action.TargetID != "work_history" || action.Text == nil || *action.Text != workSecret || !action.Sensitive {
		t.Fatalf("unexpected work_history broker action: %+v", action)
	}

	// Close session and audit every artifact for zero secret bytes.
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	closed := settle(t, a, id)
	if !closed.Session.Closed || closed.Session.LastError != "" {
		t.Fatalf("close session: %+v", closed.Session)
	}

	runView, err := a.QueryRun(RunQuery{RunID: id, OmitScreenshot: true})
	if err != nil {
		t.Fatal(err)
	}
	journalRaw, err := os.ReadFile(filepath.Join(closed.Session.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.VerifyJournalBytes(journalRaw); err != nil {
		t.Fatalf("journal verification failed: %v", err)
	}
	serveLogRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}

	artifacts := map[string][]byte{
		"session_get": mustMarshal(t, closed),
		"run_get":     mustMarshal(t, runView),
		"journal":     journalRaw,
		"serve.log":   serveLogRaw,
	}
	// Also scan all frame-*.json files in the evidence directory.
	frames, _ := filepath.Glob(filepath.Join(closed.Session.EvidenceDir, "frame-*.json"))
	if len(frames) == 0 {
		t.Fatal("expected post-injection masked observation frames in evidence directory")
	}
	for _, f := range frames {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		artifacts[filepath.Base(f)] = b
	}
	for name, body := range artifacts {
		for _, secret := range []string{emailSecret, workSecret, "Analytical Engines"} {
			if strings.Contains(string(body), secret) {
				t.Fatalf("%s leaked secret %q", name, secret)
			}
		}
	}
	if !strings.Contains(string(serveLogRaw), "op=insert-input actor=person application=vani key=email value=[redacted]") {
		t.Fatalf("serve.log missing redacted email audit line:\n%s", serveLogRaw)
	}
}

func TestSessionInsertInputDenyKeepsSessionOpenWithoutResolvingSecret(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_WINDOW_TITLE", "Vani — Profile")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)

	root := t.TempDir()
	installShippedVaniWorkspace(t, root)
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Intentionally DO NOT store "email" in vault: if deny tried to resolve the
	// secret, it would fail with missing value rather than cleanly recording denial.
	ctx := context.Background()
	agentCtx := withAgentCaller(ctx)
	openRes, err := a.OpenSession(agentCtx, SessionOpenRequest{
		Tenant: VaniDesktopApplication,
		PID:    4242,
		Mode:   computer.ModeBackground,
	})
	if err != nil {
		t.Fatal(err)
	}
	view := settle(t, a, openRes.Session.SessionID).Session
	id := view.SessionID

	if _, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     view.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "email",
			Target:      SessionInsertTarget{Role: "text_field", Name: "Email"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pending := waitForPendingInsert(t, a, id)

	if err := a.Control(ctx, id, computer.Control{
		Kind:     "deny",
		Epoch:    pending.State.Epoch,
		ActionID: pending.PendingActionID,
	}); err != nil {
		t.Fatalf("deny control failed: %v", err)
	}
	afterDeny := settle(t, a, id)
	if afterDeny.Session.Closed || afterDeny.Session.LastError != "" || afterDeny.Session.LastResult != "denied" || afterDeny.Session.DroppedActions != 1 || afterDeny.Session.DispatchedCount != 0 {
		t.Fatalf("unexpected state after deny: %+v", afterDeny.Session)
	}
	if _, err := os.Stat(actLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied insert_input dispatched a broker action: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "inputs", "serve.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied insert_input wrote serve.log: %v", err)
	}

	// Session stays open for further steps (for example observe).
	obsRes, err := a.StepSession(agentCtx, SessionStepRequest{SessionID: id, Kind: "observe", Epoch: afterDeny.Session.Epoch})
	if err != nil || obsRes.Session.LastError != "" {
		t.Fatalf("session could not take further steps after deny: %+v %v", obsRes.Session, err)
	}

	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	closed := settle(t, a, id)
	journalRaw, err := os.ReadFile(filepath.Join(closed.Session.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(journalRaw), `"stage":"denied"`) {
		t.Fatalf("journal missing denial record:\n%s", journalRaw)
	}
}

func TestSessionInsertInputBrowserBridgeApprovalAndYolo(t *testing.T) {
	root := t.TempDir()
	installShippedVaniWorkspace(t, root)
	adapter := newFakeSessionBrowserAdapter("https://vani.local", "https://vani.local/apply")

	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetBrowserAdapter(adapter)

	const emailSecret = "browser-secret-ada@example.com"
	const workSecret = `[{"company":"Babbage Labs","role":"Architect"}]`
	ctx := context.Background()
	if err := a.inputsPut(ctx, InputsApplication, "email", workflow.Value{Type: "string", Text: emailSecret}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputsPut(ctx, InputsApplication, "work_history", workflow.Value{Type: "array", JSON: workflow.JSONData(workSecret)}); err != nil {
		t.Fatal(err)
	}

	// 1. Default-mode agent opens vani-browser session, proposes email autofill, human approves.
	agentCtx := withAgentCaller(ctx)
	openRes, err := a.OpenSession(agentCtx, SessionOpenRequest{
		Tenant: VaniBrowserApplication,
		Mode:   computer.ModeBackground,
	})
	if err != nil {
		t.Fatal(err)
	}
	view := settle(t, a, openRes.Session.SessionID).Session
	if view.Closed {
		t.Fatalf("browser session closed: %s", view.LastError)
	}
	id := view.SessionID

	if _, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     view.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "email",
			Target: SessionInsertTarget{
				ExpectedOrigin: "https://vani.local",
				Role:           "text_field",
				Name:           "Email",
				CSSSelector:    `input[name="email"]`,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pending := waitForPendingInsert(t, a, id)
	if err := a.Control(ctx, id, computer.Control{
		Kind:     "approve",
		Epoch:    pending.State.Epoch,
		ActionID: pending.PendingActionID,
	}); err != nil {
		t.Fatalf("approve browser insert_input: %v", err)
	}
	after := settle(t, a, id)
	if after.Session.LastError != "" || after.Session.DispatchedCount != 1 {
		t.Fatalf("after browser approval: %+v", after.Session)
	}
	if got := adapter.written[`input[name="email"]`]; got != emailSecret {
		t.Fatalf("browser DOM email value = %q, want %q", got, emailSecret)
	}

	// Password target must be refused on browser sessions.
	pwRes, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     after.Session.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "email",
			Target: SessionInsertTarget{
				ExpectedOrigin: "https://vani.local",
				Role:           "password",
				Name:           "Password",
				CSSSelector:    `input[type="password"]`,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pwSettled := settle(t, a, id)
	if pwSettled.Session.LastError == "" || !strings.Contains(pwSettled.Session.LastError, "password") {
		t.Fatalf("expected password refusal, got %+v (step=%+v)", pwSettled.Session, pwRes.Session)
	}

	// File parameter (resume_pdf) must be refused as out of scope.
	if _, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     pwSettled.Session.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "resume_pdf",
			Target: SessionInsertTarget{
				ExpectedOrigin: "https://vani.local",
				Role:           "text_field",
				Name:           "Email",
				CSSSelector:    `input[name="email"]`,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	fileSettled := settle(t, a, id)
	if !strings.Contains(fileSettled.Session.LastError, "file") {
		t.Fatalf("expected file parameter refusal, got %+v", fileSettled.Session)
	}

	// Secret-leaking browser error must be scrubbed before returning or journaling.
	adapter.writeErr = errors.New("DOM write rejected value " + emailSecret)
	if _, err := a.StepSession(agentCtx, SessionStepRequest{
		SessionID: id,
		Kind:      "insert_input",
		Epoch:     fileSettled.Session.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "email",
			Target: SessionInsertTarget{
				ExpectedOrigin: "https://vani.local",
				Role:           "text_field",
				Name:           "Email",
				CSSSelector:    `input[name="email"]`,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	pendingErr := waitForPendingInsert(t, a, id)
	if err := a.Control(ctx, id, computer.Control{Kind: "approve", Epoch: pendingErr.State.Epoch, ActionID: pendingErr.PendingActionID}); err != nil {
		t.Fatal(err)
	}
	errSettled := settle(t, a, id)
	if errSettled.Session.LastError == "" || strings.Contains(errSettled.Session.LastError, emailSecret) {
		t.Fatalf("browser error leaked secret or was empty: %+v", errSettled.Session)
	}
	adapter.writeErr = nil

	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	closed := settle(t, a, id)
	journalRaw, err := os.ReadFile(filepath.Join(closed.Session.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(journalRaw), emailSecret) {
		t.Fatalf("browser session journal leaked secret:\n%s", journalRaw)
	}

	// 2. --yolo mode (OperatorAgent) completes structured work_history injection without pausing.
	yoloApp, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer yoloApp.Close()
	yoloApp.SetBrowserAdapter(adapter)

	yoloOpen, err := yoloApp.OpenSession(ctx, SessionOpenRequest{
		Tenant: VaniBrowserApplication,
		Mode:   computer.ModeBackground,
	})
	if err != nil {
		t.Fatal(err)
	}
	yoloView := settle(t, yoloApp, yoloOpen.Session.SessionID).Session
	yoloStep, err := yoloApp.StepSession(ctx, SessionStepRequest{
		SessionID: yoloView.SessionID,
		Kind:      "insert_input",
		Epoch:     yoloView.Epoch,
		InsertInput: &SessionInsertInputArgs{
			Application: InputsApplication,
			Key:         "work_history",
			Target: SessionInsertTarget{
				ExpectedOrigin: "https://vani.local",
				Role:           "text_field",
				Name:           "Work History",
				CSSSelector:    `textarea[name="work_history"]`,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	yoloSettled := settle(t, yoloApp, yoloView.SessionID)
	if yoloSettled.Session.LastError != "" || yoloSettled.Session.DispatchedCount != 1 || len(yoloStep.Session.PendingActions) != 0 {
		t.Fatalf("yolo browser insert_input: %+v", yoloSettled.Session)
	}
	if got := adapter.written[`textarea[name="work_history"]`]; got != workSecret {
		t.Fatalf("yolo browser work_history = %q, want %q", got, workSecret)
	}
	if _, err := yoloApp.CloseSession(ctx, SessionCloseRequest{SessionID: yoloView.SessionID}); err != nil {
		t.Fatal(err)
	}
	settle(t, yoloApp, yoloView.SessionID)

	serveLogRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serveLogRaw), emailSecret) || strings.Contains(string(serveLogRaw), workSecret) {
		t.Fatalf("serve.log leaked secret:\n%s", serveLogRaw)
	}
	if !strings.Contains(string(serveLogRaw), "op=insert-input actor=agent application=vani key=work_history value=[redacted]") {
		t.Fatalf("serve.log missing yolo agent entry:\n%s", serveLogRaw)
	}
}

func TestDirectInputsInsertInputWorksWithShippedVaniDesktopProfile(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_WINDOW_TITLE", "Vani — Profile")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)

	root := t.TempDir()
	installShippedVaniWorkspace(t, root)
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const secret = "direct-insert-secret@example.com"
	ctx := context.Background()
	if err := a.inputsPut(ctx, InputsApplication, "email", workflow.Value{Type: "string", Text: secret}); err != nil {
		t.Fatal(err)
	}
	res, err := a.inputsInsertInput(ctx, inputsInsertRequest{
		Application: InputsApplication,
		Key:         "email",
		Target:      InsertTarget{Tenant: VaniDesktopApplication, PID: 4242, Role: "text_field", Name: "Email"},
	})
	if err != nil || !res.Injected {
		t.Fatalf("direct inputsInsertInput with shipped vani-desktop: res=%+v err=%v", res, err)
	}
	raw, err := os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	var action computer.Action
	if err := json.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	if action.Text == nil || *action.Text != secret || !action.Sensitive {
		t.Fatalf("direct insert action = %+v", action)
	}

	// Verify MCPTools exposes jarvis.session.step with insert_input in default mode.
	tools := MCPTools(AgentModeDefault)
	idx := slices.IndexFunc(tools, func(tool MCPTool) bool { return tool.Name == "jarvis.session.step" })
	if idx < 0 || !strings.Contains(string(tools[idx].InputSchema), `"insert_input"`) {
		t.Fatalf("default-mode MCPTools missing insert_input on jarvis.session.step")
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
