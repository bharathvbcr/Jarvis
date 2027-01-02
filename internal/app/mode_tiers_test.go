//go:build !windows

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// hostStepRoot is a workspace whose policy admits every kind of host step, and
// a capability that uses three of them, with a UI tier behind.
func hostStepRoot(t *testing.T, hits *atomic.Int32) (a *App, req StartRequest, marker string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"balance":"425000"}`))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, contract := setupV2TestRoot(t, []string{u.Hostname()}, []string{"/usr/bin/touch", "echo"}, nil)
	policyPath := filepath.Join(root, "policies", "jarvis-bank.json")
	raw, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(policyPath, []byte(strings.Replace(string(raw), `"http_request",`, `"http_request", "run_command",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)
	a, err = New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	marker = filepath.Join(root, "ran")
	steps := []map[string]any{
		{"id": "fetch", "kind": "http_request", "effect": "read", "http": map[string]any{"method": "GET", "url": srv.URL + "/balance"}},
		{"id": "script", "kind": "exec_script", "effect": "read", "script": map[string]any{
			"binary": "/usr/bin/touch", "args": []map[string]any{{"source": "literal", "literal": map[string]any{"type": "string", "text": marker}}},
		}},
		{"id": "command", "kind": "run_command", "effect": "read", "command": "echo ready", "argv": []string{"echo", "ready"}, "root": filepath.Join(root, "work")},
		concludeOK(),
	}
	doc, err := json.Marshal(map[string]any{
		"schema_version": 2, "id": "bank.v2.hosted", "revision": "1", "application": "jarvis-bank", "description": "Hosted steps",
		"targets":  map[string]any{"search": map[string]any{"strategies": []map[string]any{{"role": "button", "name": "Search"}}, "rationale": "r", "stability": "semantic"}},
		"outcomes": successOutcomes(), "limits": v2Limits(), "steps": steps,
		"tiers": []map[string]any{
			{"name": "host", "kind": "hybrid", "steps": steps},
			{"name": "ui", "kind": "ui", "steps": []map[string]any{{"id": "search", "kind": "press", "target": "search", "effect": "read"}, concludeOK()}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "capabilities", "hosted.json")
	if err = os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return a, StartRequest{CapabilityPath: path, ContractPath: contract, Tenant: "north", Inputs: map[string]workflow.Value{}}, marker
}

// approveUntilFinished is the person at the desk: an exec_script always waits for one.
func approveUntilFinished(t *testing.T, a *App, id string) RunView {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		v, err := a.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if v.Finished {
			return v
		}
		if v.State.Phase == workflow.AwaitingApproval && v.PendingActionID != "" {
			// A refusal means the run has moved on since the view was taken.
			_ = a.Control(context.Background(), id, computer.Control{Kind: "approve", Epoch: v.State.Epoch, ActionID: v.PendingActionID, ObservationID: v.State.Observation.ID})
		}
	}
	t.Fatal("run did not finish")
	return RunView{}
}

// A dry run and a guide promise that nothing happens, and a request, a script or
// a command is as real as a click. They also say nothing about a tier.
func TestModesWithoutInputRunNoHostStep(t *testing.T) {
	for _, mode := range []computer.SessionMode{computer.ModeDryRun, computer.ModeGuide} {
		t.Run(string(mode), func(t *testing.T) {
			var hits, ui atomic.Int32
			a, req, marker := hostStepRoot(t, &hits)
			a.uiReplayHook = func(*runEntry, *workflow.Program) error { ui.Add(1); return nil }
			req.Mode = mode
			id, err := a.Start(req)
			if err != nil {
				t.Fatal(err)
			}
			v := approveUntilFinished(t, a, id)
			if hits.Load() != 0 {
				t.Errorf("%s sent %d requests", mode, hits.Load())
			}
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("%s ran a program", mode)
			}
			if ui.Load() != 0 || v.FallbackReason != "" {
				t.Errorf("%s went on to another tier (%q)", mode, v.FallbackReason)
			}
			if v.Mode != mode || v.ExecutionTier != "host" {
				t.Errorf("mode=%q tier=%q", v.Mode, v.ExecutionTier)
			}
			planned := 0
			for _, r := range v.Records {
				switch r.Kind {
				case "planned_action":
					planned++
				case "script_result":
					t.Errorf("%s ran a command: %+v", mode, r.Script)
				}
				if r.Event != nil && r.Event.Delivery == "sent" {
					t.Errorf("%s reports a sent action: %+v", mode, r.Event)
				}
			}
			if v.State.Phase != workflow.Completed || v.Error != "" {
				t.Errorf("phase=%s error=%s", v.State.Phase, v.Error)
			}
			if planned != 3 {
				t.Errorf("planned %d host steps, want 3 (phase=%s error=%s)", planned, v.State.Phase, v.Error)
			}
			raw, err := os.ReadFile(filepath.Join(v.EvidenceDir, "mode.json"))
			if err != nil || !strings.Contains(string(raw), `"sends_input": false`) {
				t.Errorf("mode.json = %s (%v)", raw, err)
			}
			p, _, err := a.CompileForTenant(req.CapabilityPath, "north")
			if err != nil {
				t.Fatal(err)
			}
			if health, err := a.taskMemory.TierHealth("north", p.Digest()); err != nil || len(health) != 0 {
				t.Errorf("tier health = %+v (%v)", health, err)
			}
			if st := a.storedStability(p.Capability().ID, "1", p.Digest()); st != nil {
				t.Errorf("counted as a replay: %+v", st)
			}
		})
	}
}

// The same capability in drive does run them, so the test above proves the mode.
func TestDriveRunsHostSteps(t *testing.T) {
	var hits atomic.Int32
	a, req, marker := hostStepRoot(t, &hits)
	req.Tier = "host"
	id, err := a.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	v := approveUntilFinished(t, a, id)
	if hits.Load() != 1 {
		t.Errorf("requests = %d (phase=%s error=%s)", hits.Load(), v.State.Phase, v.Error)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("program did not run: %v (phase=%s error=%s)", err, v.State.Phase, v.Error)
	}
}

// An agent that starts a run also answers the run's prompts, so with
// unattended_change=false a prompt protects nothing: a command that only claims
// to read is refused before it starts, whatever its label says.
func TestAgentCannotApproveItsOwnFalseReadLabel(t *testing.T) {
	root, contract := setupV2TestRoot(t, nil, []string{"/usr/bin/touch", "echo"}, nil)
	work := filepath.Join(root, "work")
	policyPath := filepath.Join(root, "policies", "jarvis-bank.json")
	raw, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(policyPath, []byte(strings.Replace(string(raw), `"http_request",`, `"http_request", "run_command",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)
	person, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	defer person.Close()
	agent, err := New(context.Background(), Config{Root: root, Verifier: verifier, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	request := func(name string, argv ...string) StartRequest {
		t.Helper()
		doc, err := json.Marshal(map[string]any{
			"schema_version": 2, "id": "bank.v2." + name, "revision": "1", "application": "jarvis-bank", "description": "One command",
			"targets": map[string]any{}, "outcomes": successOutcomes(), "limits": v2Limits(),
			"steps": []map[string]any{{"id": "run", "kind": "run_command", "effect": "read", "argv": argv, "root": work}, concludeOK()},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "capabilities", name+".json")
		if err = os.WriteFile(path, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		return StartRequest{CapabilityPath: path, ContractPath: contract, Tenant: "north", Inputs: map[string]workflow.Value{}}
	}
	marker := filepath.Join(work, "made")
	touch := request("touch", "/usr/bin/touch", marker)
	if _, err := agent.Start(touch); err == nil || !strings.Contains(err.Error(), "unattended_change=true") {
		t.Fatalf("an agent started a command that only claims to read: %v", err)
	}
	id, err := agent.Start(request("echo", "echo", "ready"))
	if err != nil {
		t.Fatalf("a command known to only read was refused: %v", err)
	}
	waitForRunFinished(t, agent, id, 10*time.Second)
	if id, err = person.Start(touch); err != nil {
		t.Fatal(err)
	}
	approveUntilFinished(t, person, id)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("a person's approved command did not run: %v", err)
	}
	program, err := person.Compile(touch.CapabilityPath)
	if err != nil {
		t.Fatal(err)
	}
	if isReadOnlyCapability(program.Capability(), nil) {
		t.Error("a command that only claims to read passed as a read-only capability")
	}
	// It ran, so a second way to do the same task could do it twice.
	view, err := person.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	view.State.Phase = workflow.Failed
	if mayFallBack(program, view, nil) {
		t.Error("another tier may repeat an approved command")
	}
}

func testApp(t *testing.T) *App {
	t.Helper()
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestEvictedSessionIsForgotten(t *testing.T) {
	a := testApp(t)
	_, e, _, err := a.admitRun(runAdmission{phase: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	id := e.view.RunID
	a.mu.Lock()
	a.sessions = map[string]*interactiveSession{id: {app: a, entry: e, id: id}}
	a.mu.Unlock()
	a.finishRun(e, nil)
	a.mu.Lock()
	evicted := a.evictFinishedRun()
	a.mu.Unlock()
	if _, err := a.session(id); !evicted || err == nil {
		t.Fatalf("evicted=%v, session still known", evicted)
	}
}

// A discovery has no script runner and picks no tier, so it must leave such a
// capability to jarvis run instead of failing half way through it.
func TestDiscoveryLeavesTieredAndHostCapabilitiesAlone(t *testing.T) {
	c := tieredProgram(t).Capability()
	if desktopOnly(c) {
		t.Fatal("a capability with tiers was taken for a desktop one")
	}
	c.Tiers = nil
	if desktopOnly(c) {
		t.Fatal("a capability with an http_request was taken for a desktop one")
	}
	if _, err := reuseCatalogSteps(c, 0); err == nil || !strings.Contains(err.Error(), "on its own with replay") {
		t.Fatalf("reuse = %v", err)
	}
}

func TestInsertInputWaitsForTheDesktop(t *testing.T) {
	a := testApp(t)
	if err := a.acquireDesktop("run-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.acquireDesktop("insert"); err == nil {
		t.Fatal("two owners of one desktop")
	}
	a.releaseDesktop("insert") // not the owner: no effect
	if a.acquireDesktop("insert") == nil {
		t.Fatal("a stranger released the desktop")
	}
	a.releaseDesktop("run-1")
	if err := a.acquireDesktop("insert"); err != nil {
		t.Fatal(err)
	}
}
