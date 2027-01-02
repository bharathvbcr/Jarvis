package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// TestJarvisBrokerBrowserBridgeHelperProcess acts as a dev.vbcr.jarvis_bridge
// native messaging endpoint for Jarvis end-to-end tests against the Manvi
// native broker binary.
func TestJarvisBrokerBrowserBridgeHelperProcess(t *testing.T) {
	if os.Getenv("JARVIS_TEST_BROWSER_BRIDGE") != "1" {
		return
	}
	origin := "https://app.example.com"
	currentURL := "https://app.example.com/forms/apply"
	val := "initial"
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(os.Stdin, hdr[:]); err != nil {
			os.Exit(0)
		}
		n := binary.LittleEndian.Uint32(hdr[:])
		if n == 0 || n > maxNativeMessageBytes {
			os.Exit(2)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(os.Stdin, buf); err != nil {
			os.Exit(2)
		}
		var req map[string]any
		if err := json.Unmarshal(buf, &req); err != nil {
			os.Exit(3)
		}
		var reply any
		switch req["op"] {
		case "current_target":
			reply = computer.BrowserTarget{
				Origin:    origin,
				URL:       currentURL,
				Title:     "Example Application",
				FrameID:   "frame-main",
				Transport: computer.TransportExtension,
			}
		case "dom_query":
			v := val
			reply = computer.DOMQueryResult{
				Origin: origin,
				URL:    currentURL,
				Nodes: []computer.DOMNode{
					{
						ID:          "9001",
						Tag:         "input",
						Role:        "textbox",
						Name:        "Email",
						Value:       &v,
						FrameID:     0,
						FrameOrigin: origin,
						Editable:    true,
					},
				},
				ScannedNodes: 1,
			}
		case "dom_write":
			if s, ok := req["value"].(string); ok {
				val = s
			}
			exp, act := val, val
			reply = computer.DOMWriteResult{
				Origin:       origin,
				URL:          currentURL,
				Written:      true,
				ReadbackHeld: true,
				Checks: []computer.ReadbackCheck{
					{Label: "#email", Held: true, ExpectedValue: &exp, ActualValue: &act},
				},
			}
		case "dom_readback":
			exp, act := val, val
			reply = computer.ReadbackResult{
				Origin:  origin,
				URL:     currentURL,
				AllHeld: true,
				Checks: []computer.ReadbackCheck{
					{Label: "#email", Held: true, ExpectedValue: &exp, ActualValue: &act},
				},
			}
		case "flow_state":
			reply = computer.FlowStateSnapshot{
				Transport: computer.TransportExtension,
				Origin:    origin,
				URL:       currentURL,
				StepCount: 1,
				MaxSteps:  5,
				Frames: []computer.FrameStepEvaluation{
					{
						FrameID:        0,
						Origin:         origin,
						HasFinalSubmit: true,
						StepSignature:  "step-1",
						HasFields:      true,
					},
				},
				HaltReason: computer.HaltFinalSubmit,
			}
		case "run_browser_script":
			script, _ := req["script"].(string)
			reply = computer.BrowserScriptResult{
				Origin:   origin,
				URL:      currentURL,
				Stdout:   "jarvis-broker:" + script,
				Stderr:   "",
				ExitCode: 0,
			}
		default:
			reply = map[string]any{"error": "unknown_op", "message": "unsupported op"}
		}
		out, _ := json.Marshal(reply)
		var outHdr [4]byte
		binary.LittleEndian.PutUint32(outHdr[:], uint32(len(out)))
		_, _ = os.Stdout.Write(outHdr[:])
		_, _ = os.Stdout.Write(out)
	}
}

type fakeBrowserScriptBroker struct {
	called bool
	last   computer.BrowserScriptRequest
	res    computer.BrowserScriptResult
	err    error
}

func (f *fakeBrowserScriptBroker) RunBrowserScript(_ context.Context, _ computer.Session, req computer.BrowserScriptRequest) (computer.BrowserScriptResult, error) {
	f.called = true
	f.last = req
	if f.err != nil {
		return computer.BrowserScriptResult{}, f.err
	}
	return f.res, nil
}

func TestPolicyDocumentNewScriptRunnerWiresBrowserScriptExecWithPolicyGate(t *testing.T) {
	root := t.TempDir()
	policy := PolicyDocument{
		SchemaVersion:      2,
		Application:        "demo-browser",
		AllowedOrigins:     []string{"https://app.example.com"},
		AllowedURLPaths:    []string{"/forms/apply"},
		PermittedStepKinds: []string{"run_browser_script"},
		PermittedEffects:   []string{"read"},
		ScriptPolicy: &ScriptPolicy{
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"https://app.example.com"},
			MaxOutputBytes:        1024,
			TimeoutSeconds:        10,
		},
	}

	broker := &fakeBrowserScriptBroker{
		res: computer.BrowserScriptResult{
			Origin:   "https://app.example.com",
			Stdout:   "ok-from-broker",
			ExitCode: 0,
		},
	}
	sess := computer.Session{
		ID:      "browser-sess-1",
		RunID:   "run-1",
		Epoch:   1,
		Surface: computer.DOMFrameSurface("https://app.example.com", "frame-main", "Demo"),
	}
	runner := policy.newScriptRunner(t.TempDir(), browserScriptTarget{broker: broker, session: sess})
	if runner == nil || runner.BrowserScriptExec == nil {
		t.Fatal("expected PolicyDocument.newScriptRunner to bind BrowserScriptExec when broker is supplied")
	}

	// 1. Allowed origin executes through broker RPC.
	rec, err := runner.Execute(context.Background(), workflow.Step{
		ID:         "read_title",
		Kind:       "run_browser_script",
		Effect:     "read",
		Origin:     "https://app.example.com",
		ScriptText: "document.title",
		Root:       root,
	}, computer.PrivacyPolicy{})
	if err != nil {
		t.Fatalf("Execute(run_browser_script) failed: %v (rec=%+v)", err, rec)
	}
	if !broker.called || broker.last.Origin != "https://app.example.com" || rec.Stdout != "ok-from-broker" {
		t.Fatalf("unexpected broker call/result: called=%v last=%+v rec=%+v", broker.called, broker.last, rec)
	}

	// 2. Disallowed origin is refused by Jarvis policy before reaching the broker.
	broker.called = false
	_, err = runner.Execute(context.Background(), workflow.Step{
		ID:         "evil_origin",
		Kind:       "run_browser_script",
		Effect:     "read",
		Origin:     "https://evil.example.com",
		ScriptText: "document.title",
		Root:       root,
	}, computer.PrivacyPolicy{})
	if err == nil {
		t.Fatal("expected disallowed browser origin to be refused")
	}
	if broker.called {
		t.Fatal("broker must not be invoked when Jarvis policy refuses origin")
	}

	// 3. Broker ErrExtensionTransportUnavailable maps to Jarvis ErrExtensionTransportUnavailable.
	broker.err = computer.ErrExtensionTransportUnavailable
	_, err = runner.Execute(context.Background(), workflow.Step{
		ID:         "unavailable_ext",
		Kind:       "run_browser_script",
		Effect:     "read",
		Origin:     "https://app.example.com",
		ScriptText: "document.title",
		Root:       root,
	}, computer.PrivacyPolicy{})
	if !errors.Is(err, ErrExtensionTransportUnavailable) {
		t.Fatalf("expected ErrExtensionTransportUnavailable, got %v", err)
	}
}

func findManviDesktopBinaryForTest(t *testing.T) string {
	t.Helper()
	name := "manvi-desktop"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	candidates := []string{
		filepath.Join("..", "..", "..", "Manvi", "native", "target", "debug", name),
		filepath.Join("..", "..", "..", "Manvi", "native", "target", "release", name),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs
			}
			return c
		}
	}
	t.Skip("manvi-desktop binary not built in sibling ../Manvi/native/target")
	return ""
}

func TestBrokerPolicyGatedBrowserBridgeAndRunBrowserScriptEndToEnd(t *testing.T) {
	bin := findManviDesktopBinaryForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := computer.Start(ctx, bin)
	if err != nil {
		t.Fatalf("computer.Start: %v", err)
	}
	defer client.Close()

	root := t.TempDir()
	policy := PolicyDocument{
		SchemaVersion:     2,
		Application:       "demo-browser",
		AllowedOrigins:    []string{"https://app.example.com"},
		AllowedURLPaths:   []string{"/forms/apply"},
		AllowedTransports: []string{"extension"},
		SubmitGates: &SubmitGatePolicy{
			RequireReadback:    true,
			HaltOnFinalSubmit:  true,
			HaltOnOriginChange: true,
			HaltOnAuthGate:     true,
			HaltReasons:        []string{"final_submit", "mfa_or_captcha", "origin_changed"},
		},
		EditableFields: []PolicySelector{
			{CSSSelector: "#email"},
		},
		ReadOnlyTargets: []PolicySelector{
			{CSSSelector: "#email"},
		},
		PermittedStepKinds: []string{"set_value", "click", "run_browser_script"},
		PermittedEffects:   []string{"read", "change"},
		ScriptPolicy: &ScriptPolicy{
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"https://app.example.com"},
			MaxOutputBytes:        1024,
			TimeoutSeconds:        10,
		},
	}

	// 1. Interactive without extension fails closed with ErrExtensionTransportUnavailable.
	_, err = NewBrokerPolicyGatedBrowserBridge(policy, client, computer.Session{ID: "unused"}, TransportSelectionRequest{
		Mode:               SessionModeInteractive,
		TargetOrigin:       "https://app.example.com",
		ExtensionAvailable: false,
		CDPAvailable:       true,
	})
	if !errors.Is(err, ErrExtensionTransportUnavailable) {
		t.Fatalf("expected ErrExtensionTransportUnavailable, got %v", err)
	}

	// 2. Attach browser session on the real Manvi broker with native messaging bridge.
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := client.AttachBrowser(ctx, "jarvis-e2e-1", computer.BrowserAttachRequest{
		SessionMode:        computer.SessionModeInteractive,
		Origin:             "https://app.example.com",
		URL:                "https://app.example.com/forms/apply",
		Title:              "Example Application",
		FrameID:            "frame-main",
		ExtensionAvailable: true,
		BridgeCommand:      []string{"env", "JARVIS_TEST_BROWSER_BRIDGE=1", testBin, "-test.run=^TestJarvisBrokerBrowserBridgeHelperProcess$"},
	})
	if err != nil {
		t.Fatalf("AttachBrowser: %v", err)
	}

	// 3. Observe returns SurfaceDOMFrame with NodeHandleDOMBackendID.
	obs, err := client.Observe(ctx, sess)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.Surface.Kind != computer.SurfaceDOMFrame || len(obs.Nodes) != 1 || obs.Nodes[0].Handle.Kind != computer.NodeHandleDOMBackendID {
		t.Fatalf("unexpected DOM observation: surface=%+v nodes=%+v", obs.Surface, obs.Nodes)
	}

	// 4. PolicyGatedBrowserBridge wraps computer.Client's browser adapter.
	bridge, err := NewBrokerPolicyGatedBrowserBridge(policy, client, sess, TransportSelectionRequest{
		Mode:               SessionModeInteractive,
		TargetOrigin:       "https://app.example.com",
		ExtensionAvailable: true,
	})
	if err != nil {
		t.Fatalf("NewBrokerPolicyGatedBrowserBridge: %v", err)
	}

	// Allowed selector query & write succeed.
	qRes, err := bridge.QueryDOM(ctx, DOMQueryRequest{
		ExpectedOrigin: "https://app.example.com",
		Selector:       DOMSelector{CSSSelector: "#email"},
	})
	if err != nil || len(qRes.Nodes) != 1 {
		t.Fatalf("bridge.QueryDOM: res=%+v err=%v", qRes, err)
	}
	wRes, err := bridge.WriteDOM(ctx, DOMWriteRequest{
		ExpectedOrigin: "https://app.example.com",
		Selector:       DOMSelector{CSSSelector: "#email"},
		Value:          "alice@example.com",
		VerifyReadback: true,
	})
	if err != nil || !wRes.Written || !wRes.ReadbackHeld {
		t.Fatalf("bridge.WriteDOM: res=%+v err=%v", wRes, err)
	}

	// Disallowed selector is blocked by Jarvis policy gate.
	_, err = bridge.WriteDOM(ctx, DOMWriteRequest{
		ExpectedOrigin: "https://app.example.com",
		Selector:       DOMSelector{CSSSelector: "#submit-wire"},
		Value:          "nope",
	})
	if !errors.Is(err, ErrSelectorDisallowedByPolicy) {
		t.Fatalf("expected ErrSelectorDisallowedByPolicy, got %v", err)
	}

	// Final submit gate halts flow before submit.
	snap, err := bridge.EvaluateFlowState(ctx, "https://app.example.com")
	if !errors.Is(err, ErrFlowHaltedByPolicy) || snap.HaltReason != HaltFinalSubmit {
		t.Fatalf("expected final_submit halt, got snap=%+v err=%v", snap, err)
	}

	// 5. PolicyDocument.newScriptRunner runs run_browser_script through broker RPC.
	runner := policy.newScriptRunner(t.TempDir(), browserScriptTarget{broker: client, session: sess})
	rec, err := runner.Execute(ctx, workflow.Step{
		ID:         "browser_step",
		Kind:       "run_browser_script",
		Effect:     "read",
		Origin:     "https://app.example.com",
		ScriptText: "document.title",
		Root:       root,
	}, computer.PrivacyPolicy{})
	if err != nil {
		t.Fatalf("run_browser_script via broker failed: %v (rec=%+v)", err, rec)
	}
	if rec.Stdout != "jarvis-broker:document.title" || rec.ExitCode != 0 {
		t.Fatalf("unexpected run_browser_script record: %+v", rec)
	}
}
