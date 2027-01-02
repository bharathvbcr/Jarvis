package app

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func tieredProgram(t *testing.T) *workflow.Program {
	t.Helper()
	request := func(id, method, effect, next string) workflow.Step {
		return workflow.Step{ID: id, Kind: "http_request", Effect: effect, Output: id, OutputType: "string", Next: next,
			HTTP: &workflow.HTTPRequestSpec{Method: method, URL: "https://api.example.com/" + id}}
	}
	done := workflow.Step{ID: "done", Kind: "conclude", Outcome: "ok"}
	raw, err := json.Marshal(workflow.Capability{
		SchemaVersion: 2, ID: "x", Revision: "1", Application: "demo-app", Description: "d",
		Targets:  map[string]workflow.Selector{},
		Outcomes: []workflow.OutcomeDef{{ID: "ok", Kind: "success", Description: "ok"}},
		Steps:    []workflow.Step{request("look", "GET", "read", "done"), done},
		Tiers: []workflow.ExecutionTier{{Name: "api", Kind: "off_desktop",
			Steps: []workflow.Step{request("look", "GET", "read", "create"), request("create", "POST", "change", "check"), request("check", "GET", "read", "done"), done}}},
		Limits: workflow.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A capability whose own steps only read can still change something in a tier.
func TestReadOnlyCapabilityCountsItsTiers(t *testing.T) {
	c := tieredProgram(t).Capability()
	if isReadOnlyCapability(c, nil) {
		t.Fatal("a tier with a change step passed as read-only")
	}
	c.Tiers = nil
	if !isReadOnlyCapability(c, nil) {
		t.Fatal("the read steps alone were refused")
	}
	c.Steps[0] = workflow.Step{ID: "run", Kind: "exec_script", Effect: "read"}
	if isReadOnlyCapability(c, nil) {
		t.Fatal("a program's own read label was believed")
	}
}

func TestAlwaysConfirmBinariesTreatsDefaultReadOnlyCommandAsMutating(t *testing.T) {
	catStep := workflow.Step{ID: "read_file", Kind: "run_command", Effect: "read", Argv: []string{"cat", "balance.txt"}}
	printenvStep := workflow.Step{ID: "read_env", Kind: "run_command", Effect: "read", Argv: []string{"printenv", "HOME"}}
	done := workflow.Step{ID: "done", Kind: "conclude", Outcome: "ok"}

	if mayChange([]workflow.Step{catStep, done}, nil) {
		t.Fatal("cat should be treated as read-only when ScriptPolicy is nil")
	}
	sp := &ScriptPolicy{AlwaysConfirmBinaries: []string{"cat", "printenv"}}
	if !mayChange([]workflow.Step{catStep, done}, sp) {
		t.Fatal("mayChange ignored AlwaysConfirmBinaries for cat")
	}
	if !mayChange([]workflow.Step{printenvStep, done}, sp) {
		t.Fatal("mayChange ignored AlwaysConfirmBinaries for printenv")
	}

	topLevelCap := workflow.Capability{
		SchemaVersion: 2, ID: "bank.read_file", Revision: "1", Application: "demo-app", Description: "Read file",
		Steps:  []workflow.Step{catStep, done},
		Limits: workflow.DefaultLimits(),
	}
	if !isReadOnlyCapability(topLevelCap, nil) {
		t.Fatal("top-level cat capability should be read-only when ScriptPolicy is nil")
	}
	if isReadOnlyCapability(topLevelCap, sp) {
		t.Fatal("isReadOnlyCapability ignored AlwaysConfirmBinaries in top-level Steps")
	}

	tieredCap := workflow.Capability{
		SchemaVersion: 2, ID: "bank.read_env", Revision: "1", Application: "demo-app", Description: "Read env",
		Steps: []workflow.Step{
			{ID: "look", Kind: "http_request", Effect: "read", Output: "look", OutputType: "string", Next: "done",
				HTTP: &workflow.HTTPRequestSpec{Method: "GET", URL: "https://api.example.com/look"}},
			done,
		},
		Tiers: []workflow.ExecutionTier{{
			Name:  "cli",
			Kind:  "off_desktop",
			Steps: []workflow.Step{printenvStep, done},
		}},
		Limits: workflow.DefaultLimits(),
	}
	if !isReadOnlyCapability(tieredCap, nil) {
		t.Fatal("tiered printenv capability should be read-only when ScriptPolicy is nil")
	}
	if isReadOnlyCapability(tieredCap, sp) {
		t.Fatal("isReadOnlyCapability ignored AlwaysConfirmBinaries in Tiers")
	}
}

func TestFallBackNeverRepeatsAChange(t *testing.T) {
	p, err := tieredProgram(t).SelectTier("api")
	if err != nil {
		t.Fatal(err)
	}
	receipt := func(step, delivery string) computer.Record {
		return computer.Record{Kind: "event", Event: &workflow.Event{Kind: "receipt", ActionID: "r:" + step + ":dispatch:1", Delivery: delivery}}
	}
	for _, tc := range []struct {
		name    string
		phase   workflow.Phase
		records []computer.Record
		want    bool
	}{
		{"a read failed", workflow.Failed, []computer.Record{receipt("look", "failed")}, true},
		{"the change never left", workflow.Failed, []computer.Record{receipt("look", "sent"), receipt("create", "not_sent")}, true},
		{"the change was made and a later read failed", workflow.Failed, []computer.Record{receipt("create", "sent"), receipt("check", "failed")}, false},
		{"a retried change was made", workflow.Failed, []computer.Record{receipt("create:attempt:2", "sent")}, false},
		{"an action of no known step", workflow.Failed, []computer.Record{receipt("other", "sent")}, false},
		{"the outcome is unknown", workflow.Unknown, nil, false},
		{"a person said no", workflow.Cancelled, nil, false},
		{"a person holds it", workflow.Paused, nil, false},
		{"it never started", "admitted", nil, true},
		{"it started and its end was lost", "admitted", []computer.Record{receipt("look", "sent")}, false},
	} {
		if got := mayFallBack(p, RunView{RunID: "r", State: workflow.State{Phase: tc.phase}, Records: tc.records}, nil); got != tc.want {
			t.Errorf("%s: mayFallBack = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFallBackBlocksReplayAfterAlwaysConfirmBinaryRan(t *testing.T) {
	done := workflow.Step{ID: "done", Kind: "conclude", Outcome: "ok"}
	raw, err := json.Marshal(workflow.Capability{
		SchemaVersion: 2, ID: "bank.cli_read", Revision: "1", Application: "demo-app", Description: "Read via cat",
		Targets:  map[string]workflow.Selector{},
		Outcomes: []workflow.OutcomeDef{{ID: "ok", Kind: "success", Description: "ok"}},
		Steps: []workflow.Step{
			{ID: "dump", Kind: "run_command", Effect: "read", Argv: []string{"cat", "balance.txt"}, Root: t.TempDir(), Next: "check"},
			{ID: "check", Kind: "http_request", Effect: "read", Output: "check", OutputType: "string", Next: "done",
				HTTP: &workflow.HTTPRequestSpec{Method: "GET", URL: "https://api.example.com/check"}},
			done,
		},
		Limits: workflow.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	view := RunView{
		RunID: "r",
		State: workflow.State{Phase: workflow.Failed},
		Records: []computer.Record{
			{Kind: "event", Event: &workflow.Event{Kind: "script_completed", ActionID: "r:dump:dispatch:1", Delivery: "sent"}},
			{Kind: "event", Event: &workflow.Event{Kind: "receipt", ActionID: "r:check:dispatch:2", Delivery: "failed"}},
		},
	}
	if !mayFallBack(p, view, nil) {
		t.Fatal("mayFallBack should allow fallback for default read-only cat when ScriptPolicy is nil")
	}
	sp := &ScriptPolicy{AlwaysConfirmBinaries: []string{"cat"}}
	if mayFallBack(p, view, sp) {
		t.Fatal("mayFallBack allowed tier fallback after confirmed AlwaysConfirmBinaries command already ran")
	}
}

// Typed money from a host step is minor units; the same text on a screen is not.
func TestOffDesktopMoneyIsMinorUnits(t *testing.T) {
	text := "425000 USD"
	o := computer.Observation{Nodes: []computer.Node{{Name: "balance", Value: &text}}}
	facts := factsFromObservation(o)
	if _, ok := facts["balance_minor"]; ok {
		t.Fatalf("a screen's %q was read as minor units: %s", text, facts["balance_minor"])
	}
	offDesktopMoneyFacts(facts, o)
	if string(facts["balance_minor"]) != "425000" || string(facts["currency"]) != `"USD"` {
		t.Fatalf("facts = %s %s", facts["balance_minor"], facts["currency"])
	}
}
