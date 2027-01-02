package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type spyMCPInjector struct {
	texts []string
}

func (s *spyMCPInjector) VerifyTarget(_ context.Context, _ app.InsertTarget) error { return nil }
func (s *spyMCPInjector) InjectText(_ context.Context, _ app.InsertTarget, text string) error {
	s.texts = append(s.texts, text)
	return nil
}
func (s *spyMCPInjector) InjectFile(_ context.Context, _ app.InsertTarget, _ workflow.FileAttachment, _ []byte) error {
	return errors.New("unsupported")
}

func setupVaniMCPWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		"profiles/vani.json",
		"policies/vani.json",
		"profiles/vani-desktop.json",
		"policies/vani-desktop.json",
		"profiles/vani-browser.json",
		"policies/vani-browser.json",
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Also add an object parameter catalog ("vani-obj") to exercise string, object, and array injection.
	objPolicy := `{"schema_version":1,"application":"vani-obj","parameters":[{"name":"address","type":"object","sensitive":true}]}`
	objProfile := `{"schema_version":1,"tenant":"vani-obj","application":"vani-obj","policy":"vani-obj","kind":"inputs","platforms":["darwin","windows","linux"],"parameters":[{"name":"address","type":"object","sensitive":true}]}`
	if err := os.WriteFile(filepath.Join(root, "policies", "vani-obj.json"), []byte(objPolicy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-obj.json"), []byte(objProfile), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestDefaultModeMCPInsertInputWithInteractiveApprovalGate(t *testing.T) {
	root := setupVaniMCPWorkspace(t)
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Seed secrets via yolo AppCaller (since inputs.put is human/yolo-only).
	yoloCaller, err := NewAppCaller(context.Background(), a, app.AgentModeYolo)
	if err != nil {
		t.Fatal(err)
	}
	defer yoloCaller.Close()

	const (
		emailSecret   = "mcp-secret-email-3310@example.com"
		workSecret    = `[{"company":"McpSecretCorp-4401","title":"Staff"}]`
		addressSecret = `{"street":"742 Secret Terrace","city":"Metropolis"}`
	)
	for _, put := range []string{
		`{"application":"vani","key":"email","value":{"type":"string","text":"` + emailSecret + `"}}`,
		`{"application":"vani","key":"work_history","value":{"type":"array","json":` + workSecret + `}}`,
		`{"application":"vani-obj","key":"address","value":{"type":"object","json":` + addressSecret + `}}`,
	} {
		if _, err := yoloCaller.Call(context.Background(), "jarvis.inputs.put", json.RawMessage(put)); err != nil {
			t.Fatalf("seed put failed: %v", err)
		}
	}

	// 1. Without an interactive approval gate, default-mode MCP omits and refuses insert-input.
	noGateSrv := appServer(t, a, app.AgentModeDefault)
	res := noGateSrv.callTool(context.Background(), "jarvis.inputs.insert-input", json.RawMessage(`{"application":"vani","key":"email","target":{"tenant":"vani-browser","expected_origin":"https://apply.vani.local","css_selector":"input[name='email']"}}`))
	if code := resultCode(t, res); code != app.ErrAgentRefused {
		t.Fatalf("default-mode insert-input without gate = %q, want %s", code, app.ErrAgentRefused)
	}

	// 2. Install interactive approval gate + spy injector; default-mode MCP now lists and admits insert-input.
	inj := &spyMCPInjector{}
	a.SetInputInjector(inj)
	var gateReqs []app.InsertApprovalRequest
	gateDecision := true
	var gateErr error
	a.SetInsertApprovalGate(func(ctx context.Context, req app.InsertApprovalRequest) (bool, error) {
		gateReqs = append(gateReqs, req)
		if gateErr != nil {
			return false, gateErr
		}
		return gateDecision, ctx.Err()
	})

	srv := appServer(t, a, app.AgentModeDefault)
	listRaw := srv.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !strings.Contains(string(listRaw), `"jarvis.inputs.insert-input"`) {
		t.Fatalf("default-mode tools/list missing jarvis.inputs.insert-input when gate is active: %s", listRaw)
	}
	if strings.Contains(string(listRaw), `"jarvis.inputs.get"`) {
		t.Fatalf("tools/list must never expose jarvis.inputs.get: %s", listRaw)
	}

	// 3. Approve string, array, and object values over default-mode MCP; verify zero secret leakage.
	calls := []struct {
		name   string
		args   string
		secret string
	}{
		{
			name:   "string",
			args:   `{"application":"vani","key":"email","target":{"tenant":"vani-browser","expected_origin":"https://apply.vani.local","css_selector":"input[name='email']"}}`,
			secret: emailSecret,
		},
		{
			name:   "array",
			args:   `{"application":"vani","key":"work_history","target":{"tenant":"vani-browser","expected_origin":"https://apply.vani.local","css_selector":"textarea[name='work_history']"}}`,
			secret: "McpSecretCorp-4401",
		},
		{
			name:   "object",
			args:   `{"application":"vani-obj","key":"address","target":{"tenant":"vani-browser","expected_origin":"https://apply.vani.local","css_selector":"textarea[name='work_history']"}}`,
			secret: "742 Secret Terrace",
		},
	}
	for _, tc := range calls {
		callRes := srv.callTool(context.Background(), "jarvis.inputs.insert-input", json.RawMessage(tc.args))
		if callRes.IsError {
			t.Fatalf("%s call failed: %+v", tc.name, callRes)
		}
		rawRes, _ := json.Marshal(callRes)
		if strings.Contains(string(rawRes), tc.secret) {
			t.Fatalf("%s MCP response leaked secret: %s", tc.name, rawRes)
		}
	}
	if len(inj.texts) != 3 || inj.texts[0] != emailSecret || inj.texts[1] != workSecret || inj.texts[2] != addressSecret {
		t.Fatalf("unexpected injected values: %+v", inj.texts)
	}
	if len(gateReqs) != 3 || gateReqs[0].Key != "email" || gateReqs[1].Key != "work_history" || gateReqs[2].Key != "address" {
		t.Fatalf("unexpected gate requests: %+v", gateReqs)
	}

	// 4. Denial fails closed before injection.
	gateDecision = false
	denied := srv.callTool(context.Background(), "jarvis.inputs.insert-input", json.RawMessage(calls[0].args))
	if !denied.IsError || len(inj.texts) != 3 {
		t.Fatalf("denied call did not fail closed: res=%+v texts=%d", denied, len(inj.texts))
	}
	rawDenied, _ := json.Marshal(denied)
	if strings.Contains(string(rawDenied), emailSecret) {
		t.Fatalf("denied response leaked secret: %s", rawDenied)
	}

	// 5. Timeout fails closed before injection.
	gateDecision = true
	gateErr = context.DeadlineExceeded
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	timedOut := srv.callTool(timeoutCtx, "jarvis.inputs.insert-input", json.RawMessage(calls[0].args))
	if !timedOut.IsError || len(inj.texts) != 3 {
		t.Fatalf("timed out call did not fail closed: res=%+v texts=%d", timedOut, len(inj.texts))
	}

	// 6. jarvis.inputs.get stays refused in both default and yolo modes.
	for _, mode := range []app.AgentMode{app.AgentModeDefault, app.AgentModeYolo} {
		s := appServer(t, a, mode)
		getRes := s.callTool(context.Background(), "jarvis.inputs.get", json.RawMessage(`{"application":"vani","key":"email"}`))
		if code := resultCode(t, getRes); code != app.ErrAgentRefused {
			t.Fatalf("jarvis.inputs.get in mode %q = %q, want %s", mode, code, app.ErrAgentRefused)
		}
		var _ mcp.CallToolResult = getRes
	}
}
