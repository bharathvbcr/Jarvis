package app

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/memory"
)

// A tool schema that misses a field hides it; one that invents a field gets the
// call refused by the strict decoder.
func TestMCPToolSchemasMatchTheRequests(t *testing.T) {
	for op, request := range map[string]any{
		"jarvis.run.start":             StartRequest{},
		"jarvis.run.get":               RunQuery{},
		"jarvis.discovery.start":       DiscoveryRequest{},
		"jarvis.discovery.get":         discoveryGetRequest{},
		"jarvis.decide":                DecideRequest{},
		"jarvis.task.run":              TaskRunRequest{},
		"jarvis.task.get":              taskIDRequest{},
		"jarvis.task.cancel":           taskIDRequest{},
		"jarvis.task.list":             TaskListRequest{},
		"jarvis.queue.start":           QueueStartRequest{},
		"jarvis.queue.get":             queueIDRequest{},
		"jarvis.queue.cancel":          queueIDRequest{},
		"jarvis.session.open":          SessionOpenRequest{},
		"jarvis.session.mode":          SessionModeRequest{},
		"jarvis.session.step":          SessionStepRequest{},
		"jarvis.session.get":           SessionGetRequest{},
		"jarvis.session.close":         SessionCloseRequest{},
		"jarvis.voice.start":           VoiceStartRequest{},
		"jarvis.voice.stop":            empty{},
		"jarvis.voice.status":          empty{},
		"jarvis.voice.transcribe":      VoiceTranscribeRequest{},
		"jarvis.memory.query":          memory.QueryOptions{},
		"jarvis.memory.runs":           memory.RunFilter{},
		"jarvis.memory.selectors":      memory.SelectorFilter{},
		"jarvis.memory.quirk.put":      memoryQuirkPutRequest{},
		"jarvis.memory.purge":          memory.PurgeOptions{},
		"jarvis.memory.export-lessons": memory.ExportOptions{},
		"jarvis.catalog.promote":       promoteRequest{},
		"jarvis.capability.compile":    compileRequest{},
	} {
		var schema struct {
			Properties           map[string]json.RawMessage `json:"properties"`
			Required             []string                   `json:"required"`
			AdditionalProperties *bool                      `json:"additionalProperties"`
		}
		if err := json.Unmarshal([]byte(mcpToolDefs[op].schema), &schema); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if schema.AdditionalProperties == nil || *schema.AdditionalProperties {
			t.Errorf("%s: schema admits unknown properties", op)
		}
		fields := map[string]bool{}
		for _, f := range reflect.VisibleFields(reflect.TypeOf(request)) {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				fields[name] = true
			}
		}
		for name := range fields {
			if _, ok := schema.Properties[name]; !ok {
				t.Errorf("%s: schema omits %q", op, name)
			}
		}
		for name := range schema.Properties {
			if !fields[name] {
				t.Errorf("%s: schema invents %q", op, name)
			}
		}
		for _, name := range schema.Required {
			if !fields[name] {
				t.Errorf("%s: schema requires unknown %q", op, name)
			}
		}
	}
}

func TestLiveAgentMayNotRedirectTheScreen(t *testing.T) {
	a, _ := agentApp(t)
	for op, params := range map[string][2]string{
		"jarvis.discovery.start": {`{"tenant":"north","task":"t","base_url":"http://127.0.0.1:9"}`, `{"tenant":"north","task":"t","base_url":""}`},
		"jarvis.task.run":        {`{"tenant":"north","task":"t","Base_URL":"http://127.0.0.1:9"}`, `{"tenant":"north","task":"t","provider":"fixture"}`},
		"jarvis.queue.start":     {`{"tenant":"north","checklist":"- [ ] t","Base_URL":"http://127.0.0.1:9"}`, `{"tenant":"north","checklist":"- [ ] t","provider":"fixture"}`},
		"jarvis.decide":          {`{"tenant":"north","questions":[{"name":"ok","type":"predicate","prompt":"ok?"}],"base_url":"http://127.0.0.1:9"}`, `{"tenant":"north","questions":[{"name":"ok","type":"predicate","prompt":"ok?"}],"base_url":""}`},
		"jarvis.run.start":       {`{"tenant":"north","assist_base_url":"http://127.0.0.1:9"}`, `{"tenant":"north"}`},
	} {
		wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params[0]), AgentModeDefault), ErrAgentRefused)
		wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params[0]), AgentModeYolo), "")
		wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params[1]), AgentModeDefault), "")
	}
	// Naming a provider picks its host just as well. A fixture has none.
	for op, param := range map[string]string{
		"jarvis.discovery.start": "provider",
		"jarvis.task.run":        "Provider",
		"jarvis.queue.start":     "provider",
		"jarvis.decide":          "Provider",
		"jarvis.run.start":       "assist_provider",
	} {
		for value, code := range map[string]string{"openrouter": ErrAgentRefused, "ollama:llava": ErrAgentRefused, "local": ErrAgentRefused, "fixture": "", "stream-fixture": ""} {
			params := json.RawMessage(`{"tenant":"north","` + param + `":"` + value + `"}`)
			wantCode(t, a.AdmitAgentLive(op, params, AgentModeDefault), code)
			wantCode(t, a.AdmitAgentLive(op, params, AgentModeYolo), "")
		}
	}
	// Steps nobody reviewed take the pointer and keyboard only for a person, or in
	// yolo mode, whichever operation asks for it.
	for _, op := range []string{"jarvis.task.run", "jarvis.queue.start", "jarvis.discovery.start"} {
		for _, params := range []string{`{"tenant":"north","mode":"drive"}`, `{"tenant":"north","MODE":" Drive "}`, `{"tenant":"north","mode":1}`} {
			wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params), AgentModeDefault), ErrAgentRefused)
		}
		wantCode(t, a.AdmitAgentLive(op, json.RawMessage(`{"tenant":"north","mode":"drive"}`), AgentModeYolo), "")
		for _, params := range []string{`{"tenant":"north"}`, `{"tenant":"north","mode":"dry_run"}`, `{"tenant":"north","mode":"background"}`} {
			wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params), AgentModeDefault), "")
		}
	}
	// Task, queue, and discovery contracts and fixtures are bounded like every path.
	for _, params := range []string{`{"contract_path":".local/model-profile.json"}`, `{"contract_path":"/etc/hostname"}`, `{"fixture":"/etc/hostname"}`} {
		for _, op := range []string{"jarvis.task.run", "jarvis.queue.start", "jarvis.discovery.start"} {
			wantCode(t, a.AdmitAgentLive(op, json.RawMessage(params), AgentModeYolo), ErrAgentRefused)
		}
	}
	// Per-item paths inside jarvis.queue.start items are also bounded.
	for _, params := range []string{
		`{"tenant":"north","items":[{"task":"t","contract_path":".local/model-profile.json"}]}`,
		`{"tenant":"north","items":[{"task":"t","capability_path":"/etc/hostname"}]}`,
	} {
		wantCode(t, a.AdmitAgentLive("jarvis.queue.start", json.RawMessage(params), AgentModeYolo), ErrAgentRefused)
	}
	// A transcript is what a person said; only yolo reaches it.
	for _, op := range []string{"jarvis.voice.start", "jarvis.voice.stop", "jarvis.voice.status", "jarvis.voice.transcribe", "jarvis.memory.purge", "jarvis.memory.quirk.put", "jarvis.memory.export-lessons"} {
		wantCode(t, a.AdmitAgentLive(op, nil, AgentModeDefault), ErrAgentRefused)
		wantCode(t, a.AdmitAgentLive(op, nil, AgentModeYolo), "")
	}
}

// A yolo agent on a person's host is held to the agent's rule: a change step
// needs the policy's unattended_change, whichever operation starts it.
func TestYoloTransportOnAPersonsHostKeepsTheUnattendedRule(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	req := StartRequest{CapabilityPath: "examples/create-subaccount.json", ContractPath: "scenarios/subaccount.contract.json", Tenant: "north"}
	if _, err := a.StartWithOperator(req, OperatorAgent); err == nil || !strings.Contains(err.Error(), "unattended_change=true") {
		t.Fatalf("agent start on a person's host = %v", err)
	}
	// The person's own start is past that rule and stops at the missing inputs.
	if _, err := a.StartWithOperator(req, ""); err == nil || strings.Contains(err.Error(), "unattended_change") {
		t.Fatalf("person start = %v", err)
	}
	agent := &App{cfg: Config{Operator: OperatorAgent}}
	if !a.actsForAgent(OperatorAgent) || a.actsForAgent("") || !agent.actsForAgent("") {
		t.Fatal("actsForAgent does not follow the transport and the App")
	}
}

func TestTaskRunsBelongToTheRequestsOperator(t *testing.T) {
	for operator, want := range map[string]string{"": "", OperatorAgent: OperatorAgent} {
		a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
		useVerifier(t, a, passingVerifier(t))
		transcript := writeTranscript(t, root, scriptedCall{"desktop_plan_execute", `{"steps":[` + readBalanceStep + `]}`}, scriptedCall{"capability_publish", publishBalance})
		res, err := a.RunTask(context.Background(), TaskRunRequest{Tenant: "browser-portal", Task: "Look up something new", PID: 1, Provider: DiscoveryProviderFixture, Fixture: transcript, operator: operator})
		if res.RunID == "" {
			t.Fatalf("operator %q: no run: %v", operator, err)
		}
		view, getErr := a.Get(res.RunID)
		if getErr != nil || view.Operator != want {
			t.Errorf("operator %q: run is operated by %q (%v)", operator, view.Operator, getErr)
		}
	}
}

func TestActiveCountTracksTasksAndVoice(t *testing.T) {
	a, _ := agentApp(t)
	a.tasks.jobs = map[string]*taskJob{"t1": {view: TaskView{Status: "running"}}, "t2": {view: TaskView{Status: "succeeded"}}}
	a.voice.active = true
	if got := a.ActiveCount(); got != 2 {
		t.Fatalf("ActiveCount = %d, want a running task and a voice session", got)
	}
	a.voice.active = false
	delete(a.tasks.jobs, "t1")
}

func TestVoiceToolsAreListedOnlyInYolo(t *testing.T) {
	voice := func(tool MCPTool) bool { return strings.HasPrefix(tool.Name, "jarvis.voice.") }
	if slices.ContainsFunc(MCPTools(AgentModeDefault), voice) || !slices.ContainsFunc(MCPTools(AgentModeYolo), voice) {
		t.Fatal("voice operations must be listed in yolo mode only")
	}
}
