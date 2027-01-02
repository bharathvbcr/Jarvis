package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// servedOps asks a real host-plane server built over a for its op list, the
// way the workbench and `jarvis call` learn it.
func servedOps(t *testing.T, a *App) []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer send.Close()
	defer output.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	go func() { _ = server.Serve(ctx, input); _ = receive.Close() }()
	go func() {
		_ = json.NewEncoder(send).Encode(serve.Request{ID: "hello", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1}`)})
	}()
	replies := make(chan serve.Response, 1)
	go func() {
		var response serve.Response
		if json.NewDecoder(output).Decode(&response) == nil {
			replies <- response
		}
	}()
	select {
	case response := <-replies:
		var hello serve.HelloResult
		if !response.OK || json.Unmarshal(response.Result, &hello) != nil {
			t.Fatalf("hello failed: %+v", response)
		}
		return hello.Ops
	case <-time.After(20 * time.Second):
		t.Fatal("hello did not answer within 20s")
	}
	return nil
}

func TestEveryServedJarvisOpIsClassified(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	served := map[string]bool{}
	for _, op := range servedOps(t, a) {
		served[op] = true
		if strings.HasPrefix(op, "jarvis.") {
			if _, ok := agentOps[op]; !ok {
				t.Errorf("%s is served but has no agent classification", op)
			}
		}
	}
	for op := range agentOps {
		if !served[op] {
			t.Errorf("%s is classified but not served (stale row)", op)
		}
	}
	for _, info := range AgentOps(servedOps(t, a)) {
		if !strings.HasPrefix(info.Op, "jarvis.") && info.Op != serve.OpHello && info.Class != OpRefused {
			t.Errorf("built-in %s classified %s, want refused", info.Op, info.Class)
		}
	}
}

// opsTable parses the ops table in docs/operations.md: rows of
// "| `jarvis.X` | class | notes |". It returns op -> class.
func opsTable(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "operations.md"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "| `jarvis.") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			t.Fatalf("malformed ops row: %q", line)
		}
		op := strings.Trim(strings.TrimSpace(cells[1]), "`")
		if _, dup := rows[op]; dup {
			t.Errorf("docs/operations.md lists %s twice", op)
		}
		rows[op] = strings.TrimSpace(cells[2])
	}
	return rows
}

// TestREADMEOpsTableMatchesAgentOps keeps the documented ops table (moved from
// the README to docs/operations.md) from drifting
// from the agentOps classification: every op listed under its class, and every
// classified op listed.
func TestREADMEOpsTableMatchesAgentOps(t *testing.T) {
	rows := opsTable(t)
	for op, p := range agentOps {
		got, ok := rows[op]
		switch {
		case !ok:
			t.Errorf("%s is classified %s in agentOps but missing from the docs/operations.md table", op, p.class)
		case got != string(p.class):
			t.Errorf("docs/operations.md lists %s as %q, agentOps classifies it %s", op, got, p.class)
		}
	}
	for op := range rows {
		if _, ok := agentOps[op]; !ok {
			t.Errorf("docs/operations.md lists %s, which agentOps does not classify", op)
		}
	}
}

func agentApp(t *testing.T) (*App, string) {
	t.Helper()
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, root
}

func wantCode(t *testing.T, got *serve.Error, code string) {
	t.Helper()
	if code == "" {
		if got != nil {
			t.Fatalf("refused: %+v", got)
		}
		return
	}
	if got == nil || got.Code != code {
		t.Fatalf("got %+v, want code %s", got, code)
	}
}

func TestAdmitAgentRefusesHumanOnlyOps(t *testing.T) {
	a, _ := agentApp(t)
	for _, op := range []string{
		"jarvis.catalog.promote", "jarvis.run.assist", "jarvis.run.assist.cancel", "jarvis.run.takeover", "jarvis.run.handback",
		"jarvis.run.act", "jarvis.key.set", "jarvis.inputs.put", "jarvis.inputs.delete", "jarvis.inputs.get", "jarvis.evidence.export",
	} {
		t.Run(op, func(t *testing.T) { wantCode(t, a.AdmitAgent(op, nil, false, AgentModeDefault), ErrAgentRefused) })
	}
}

func TestAdmitAgentRefusesApprovalBeforeProcessScope(t *testing.T) {
	a, _ := agentApp(t)
	for params, code := range map[string]string{
		`{"run_id":"r","control":{"kind":"approve","epoch":1}}`:                               ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"resume","epoch":1}}`:                                ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"takeover","epoch":1}}`:                              ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"handback","epoch":1}}`:                              ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"human_act","epoch":1}}`:                             ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"assisted_action","epoch":1}}`:                       ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"unknown","epoch":1}}`:                               ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"","epoch":1}}`:                                      ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"   ","epoch":1}}`:                                   ErrAgentRefused,
		`{"run_id":"r","control":{"epoch":1}}`:                                                ErrAgentRefused,
		`{"run_id":"r"}`:                                                                      ErrAgentRefused,
		`{}`:                                                                                  ErrAgentRefused,
		`{"run_id":"r","Control":{"KIND":" Approve "}}`:                                       ErrAgentRefused,
		`{"run_id":"r","Control":{"KIND":" Takeover "}}`:                                      ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"cancel"},"Control":{"kind":"human_act","epoch":1}}`: ErrAgentRefused,
		`{"run_id":"r","control":"approve"}`:                                                  ErrAgentRefused,
		`not json`:                                                                            ErrAgentRefused,
		`{"run_id":"r","control":{"kind":"deny","epoch":1}}`:                                  ErrProcessScoped,
		`{"run_id":"r","control":{"kind":"cancel","epoch":1}}`:                                ErrProcessScoped,
		`{"run_id":"r","control":{"kind":"pause","epoch":1}}`:                                 ErrProcessScoped,
		`{"run_id":"r","control":{"kind":"refresh","epoch":1}}`:                               ErrProcessScoped,
		`{"run_id":"r","control":{"kind":"focus","epoch":1}}`:                                 ErrProcessScoped,
		`{"run_id":"r","Control":{"KIND":" cancel "}}`:                                        ErrProcessScoped,
	} {
		t.Run(params, func(t *testing.T) {
			wantCode(t, a.AdmitAgent("jarvis.run.control", json.RawMessage(params), false, AgentModeDefault), code)
		})
	}
}

func TestAgentOpsControlNoteListsSafeControls(t *testing.T) {
	ops := AgentOps([]string{"jarvis.run.control"})
	if len(ops) != 1 {
		t.Fatalf("got %d ops, want 1", len(ops))
	}
	for _, safe := range safeControls {
		if !strings.Contains(ops[0].Note, safe) {
			t.Errorf("jarvis.run.control note %q does not mention safe control %q", ops[0].Note, safe)
		}
	}
}

func TestControlRejectsDedicatedHandlerKinds(t *testing.T) {
	a, _ := agentApp(t)
	cases := map[string]string{
		"human_act":         "jarvis.run.act",
		" HUMAN_ACT ":       "jarvis.run.act",
		"assisted_action":   "jarvis.run.assist",
		" Assisted_Action ": "jarvis.run.assist",
		"takeover":          "jarvis.run.takeover",
		"handback":          "jarvis.run.handback",
	}
	for kind, wantHandler := range cases {
		t.Run(kind, func(t *testing.T) {
			err := a.Control(context.Background(), "run-1", computer.Control{Kind: kind, Epoch: 1})
			if err == nil {
				t.Fatalf("Control(%q) succeeded, want error directing to %s", kind, wantHandler)
			}
			if !strings.Contains(err.Error(), wantHandler) {
				t.Fatalf("Control(%q) error %q does not direct caller to %s", kind, err.Error(), wantHandler)
			}
		})
	}
}

func TestAdmitAgentRefusesProcessScopedAndUnknownOps(t *testing.T) {
	a, _ := agentApp(t)
	for op, code := range map[string]string{
		"jarvis.run.start":       ErrProcessScoped,
		"jarvis.run.get":         ErrProcessScoped,
		"jarvis.job.get":         ErrProcessScoped,
		"jarvis.discovery.start": ErrProcessScoped,
		"jarvis.not-an-op":       ErrAgentRefused,
		"policy.check.command":   ErrAgentRefused,
		"chat.prepare":           ErrAgentRefused,
		serve.OpHello:            "",
		"jarvis.catalog.list":    "",
		"jarvis.inputs.profiles": "",
		"jarvis.doctor":          "",
	} {
		t.Run(op, func(t *testing.T) { wantCode(t, a.AdmitAgent(op, nil, false, AgentModeDefault), code) })
	}
}

func TestAdmitAgentKeepsInputParamsOffTheCommandLine(t *testing.T) {
	a, root := agentApp(t)
	if err := os.WriteFile(filepath.Join(root, "t.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"path":"t.json","capability_path":"t.json","inputs":{}}`)
	wantCode(t, a.AdmitAgent("jarvis.trace.replay", params, true, AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgent("jarvis.trace.replay", params, false, AgentModeDefault), "")
	wantCode(t, a.AdmitAgent("jarvis.catalog.list", nil, true, AgentModeDefault), "")
}

func TestAdmitAgentRefusesPrivateAndOutsidePaths(t *testing.T) {
	a, root := agentApp(t)
	private := filepath.Join(root, ".local", "inputs")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "vani.json"), []byte(`{"values":{"pin":"1234"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "trace.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(private, "vani.json"), filepath.Join(root, "innocent.json")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for params, code := range map[string]string{
		`{"path":"trace.json"}`:                                  "",
		`{"path":".local/inputs/vani.json"}`:                     ErrAgentRefused,
		`{"PATH":".local/inputs/vani.json"}`:                     ErrAgentRefused,
		`{"path":".LOCAL/inputs/vani.json"}`:                     ErrAgentRefused,
		`{"path":"x/../.local/inputs/vani.json"}`:                ErrAgentRefused,
		`{"path":"innocent.json"}`:                               ErrAgentRefused,
		`{"path":` + mustQuote(t, outside) + `}`:                 ErrAgentRefused,
		`{"path":"missing.json"}`:                                ErrAgentRefused,
		`{"path":7}`:                                             serve.ErrBadRequest,
		`{"path":"trace.json","path":".local/inputs/vani.json"}`: serve.ErrBadRequest,
	} {
		t.Run(params, func(t *testing.T) {
			// ".LOCAL" is refused as private state on a case-insensitive
			// filesystem and as missing on a case-sensitive one: both refuse.
			wantCode(t, a.AdmitAgent("jarvis.trace.load", json.RawMessage(params), true, AgentModeDefault), code)
		})
	}
}

func mustQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAdmitAgentLiveLiftsProcessScopedAndKeepsBoundaries(t *testing.T) {
	a, root := agentApp(t)
	if err := os.WriteFile(filepath.Join(root, "cap.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "contract.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(root, ".local", "inputs")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "secret.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Process-scoped ops are lifted in live mode.
	for op, params := range map[string]string{
		"jarvis.run.start":         `{"capability_path":"cap.json","contract_path":"contract.json","tenant":"north"}`,
		"jarvis.run.list":          `{}`,
		"jarvis.run.get":           `{"run_id":"r1"}`,
		"jarvis.run.control":       `{"run_id":"r1","control":{"kind":"cancel","epoch":1}}`,
		"jarvis.intervention.list": `{"run_id":"r1"}`,
		"jarvis.frame.get":         `{"run_id":"r1","observation_id":"o1"}`,
		"jarvis.discovery.start":   `{"tenant":"north","task":"check"}`,
		"jarvis.discovery.get":     `{"run_id":"r1"}`,
		"jarvis.catalog.list":      `{}`,
		"jarvis.capability.read":   `{"path":"cap.json"}`,
		"jarvis.doctor":            `{}`,
	} {
		t.Run("admit/"+op, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params), AgentModeDefault), "")
		})
	}

	// Human-only ops stay refused in default mode.
	for _, op := range []string{
		"jarvis.catalog.promote", "jarvis.run.assist", "jarvis.run.takeover",
		"jarvis.run.handback", "jarvis.run.act", "jarvis.key.set",
		"jarvis.inputs.put", "jarvis.inputs.delete", "jarvis.inputs.get",
		"jarvis.evidence.export",
	} {
		t.Run("refuse-human/"+op, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive(op, nil, AgentModeDefault), ErrAgentRefused)
		})
	}

	// Non-safe run.control kinds stay refused in default mode, admitted in yolo mode.
	for _, kind := range []string{"approve", "resume", "takeover", "human_act", ""} {
		params := json.RawMessage(`{"run_id":"r1","control":{"kind":` + mustQuote(t, kind) + `,"epoch":1}}`)
		t.Run("control-default/"+kind, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive("jarvis.run.control", params, AgentModeDefault), ErrAgentRefused)
		})
		t.Run("control-yolo/"+kind, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive("jarvis.run.control", params, AgentModeYolo), "")
		})
	}

	// jarvis.inputs.get stays permanently refused even in yolo mode.
	wantCode(t, a.AdmitAgentLive("jarvis.inputs.get", nil, AgentModeYolo), ErrAgentRefused)

	// .local/ path bounds remain enforced in both default and yolo modes.
	wantCode(t, a.AdmitAgentLive("jarvis.capability.read", json.RawMessage(`{"path":".local/inputs/secret.json"}`), AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgentLive("jarvis.capability.read", json.RawMessage(`{"path":".local/inputs/secret.json"}`), AgentModeYolo), ErrAgentRefused)
	wantCode(t, a.AdmitAgentLive("jarvis.run.start", json.RawMessage(`{"capability_path":".local/inputs/secret.json","contract_path":"contract.json"}`), AgentModeYolo), ErrAgentRefused)
}

func TestAdmitAgentLiveEnforcesHumanOnlyBeforeProcessScope(t *testing.T) {
	a, _ := agentApp(t)
	// Process-scoped ops are admitted in persistent mode.
	for _, op := range []string{
		"jarvis.run.start", "jarvis.run.list", "jarvis.run.get",
		"jarvis.intervention.list", "jarvis.job.get", "jarvis.job.cancel",
		"jarvis.discovery.start", "jarvis.discovery.get",
	} {
		t.Run("admit_"+op, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive(op, nil, AgentModeDefault), "")
		})
	}
	// Safe controls are admitted in persistent mode; human controls stay refused in default mode.
	wantCode(t, a.AdmitAgentLive("jarvis.run.control", json.RawMessage(`{"run_id":"r","control":{"kind":"cancel","epoch":1}}`), AgentModeDefault), "")
	wantCode(t, a.AdmitAgentLive("jarvis.run.control", json.RawMessage(`{"run_id":"r","control":{"kind":"approve","epoch":1}}`), AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgentLive("jarvis.run.control", json.RawMessage(`{"run_id":"r","control":{"kind":"approve","epoch":1}}`), AgentModeYolo), "")

	// OpHumanOnly ops stay refused in default mode.
	for _, op := range []string{
		"jarvis.catalog.promote", "jarvis.run.assist", "jarvis.run.takeover",
		"jarvis.run.handback", "jarvis.run.act", "jarvis.key.set",
		"jarvis.inputs.put", "jarvis.inputs.delete", "jarvis.inputs.get", "jarvis.evidence.export",
	} {
		t.Run("default_refuse_"+op, func(t *testing.T) {
			wantCode(t, a.AdmitAgentLive(op, nil, AgentModeDefault), ErrAgentRefused)
		})
	}
	// jarvis.inputs.get stays refused even in yolo mode.
	wantCode(t, a.AdmitAgentLive("jarvis.inputs.get", nil, AgentModeYolo), ErrAgentRefused)
	// Yolo mode admits live and disk human-only ops other than jarvis.inputs.get.
	wantCode(t, a.AdmitAgentLive("jarvis.catalog.promote", nil, AgentModeYolo), "")
	wantCode(t, a.AdmitAgentLive("jarvis.run.takeover", nil, AgentModeYolo), "")
}

func TestMCPToolsCoverAgentOps(t *testing.T) {
	for op := range agentOps {
		def, ok := mcpToolDefs[op]
		if !ok {
			t.Errorf("%s is in agentOps but missing from mcpToolDefs", op)
			continue
		}
		if !json.Valid([]byte(def.schema)) {
			t.Errorf("%s has invalid JSON schema: %s", op, def.schema)
		}
	}
	for op := range mcpToolDefs {
		if _, ok := agentOps[op]; !ok {
			t.Errorf("%s is in mcpToolDefs but missing from agentOps", op)
		}
	}
	defaultTools := MCPTools(AgentModeDefault)
	defaultSet := map[string]bool{}
	for _, tool := range defaultTools {
		defaultSet[tool.Name] = true
		if agentOps[tool.Name].class == OpHumanOnly {
			t.Errorf("default MCPTools must not include OpHumanOnly op %s", tool.Name)
		}
	}
	if !defaultSet["jarvis.catalog.list"] || !defaultSet["jarvis.run.get"] {
		t.Fatalf("default MCPTools missing expected ops: %+v", defaultSet)
	}
	for _, tool := range MCPTools(AgentModeYolo) {
		if tool.Name == "jarvis.inputs.get" {
			t.Fatal("jarvis.inputs.get must never be exposed in MCPTools")
		}
	}
}

func TestActiveCountTracksRunsAndJobs(t *testing.T) {
	a, _ := agentApp(t)
	if got := a.ActiveCount(); got != 0 {
		t.Fatalf("initial ActiveCount = %d, want 0", got)
	}
	a.mu.Lock()
	a.runs["r-active"] = &runEntry{view: RunView{RunID: "r-active", Finished: false}}
	a.runs["r-done"] = &runEntry{view: RunView{RunID: "r-done", Finished: true}}
	a.mu.Unlock()
	if got := a.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount with 1 active + 1 finished run = %d, want 1", got)
	}
	block := make(chan struct{})
	if _, err := a.jobs.start(a.ctx, "test.job", 5*time.Second, func(ctx context.Context) (json.RawMessage, error) {
		select {
		case <-block:
			return json.RawMessage(`{"ok":true}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got := a.ActiveCount(); got != 2 {
		close(block)
		t.Fatalf("ActiveCount with 1 active run + 1 active job = %d, want 2", got)
	}
	close(block)
}
