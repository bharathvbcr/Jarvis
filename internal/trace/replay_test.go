package trace

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestOfflineTraceRejectsForeignAndTamperedState(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	event := workflow.Event{Sequence: 1, RunID: "run", SessionID: "session", Epoch: 1, Kind: "cancel"}
	state, _, err := workflow.Reduce(p, initial, event, nil)
	if err != nil {
		t.Fatal(err)
	}
	j := Journal{Initial: initial, State: state, Events: []workflow.Event{event}}
	encoded, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Replay(raw, encoded, nil); err != nil {
		t.Fatal(err)
	}
	forged := Journal{Initial: initial, State: initial, Events: []workflow.Event{}}
	forged.Initial.Phase = workflow.Completed
	forged.State.Phase = workflow.Completed
	encoded, _ = json.Marshal(forged)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("forged completed initial state accepted without events")
	}
	encoded, _ = json.Marshal(j)
	encoded = append(encoded[:len(encoded)-1], []byte(`,"passed":true}`)...)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("unrecognized runner verdict accepted")
	}
	j.State.Phase = workflow.Completed
	encoded, _ = json.Marshal(j)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("forged terminal completion accepted")
	}
	j.State = state
	j.Events[0].RunID = "foreign"
	encoded, _ = json.Marshal(j)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("foreign event accepted")
	}
}

func TestReplayStepsReturnsPerEventStateSnapshots(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run-step", "session-step", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev1 := workflow.Event{Sequence: 1, RunID: "run-step", SessionID: "session-step", Epoch: 1, NextEpoch: 2, Kind: "pause", Reason: "operator pause"}
	s1, _, err := workflow.Reduce(p, initial, ev1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev2 := workflow.Event{Sequence: 2, RunID: "run-step", SessionID: "session-step", Epoch: 2, Kind: "cancel", Reason: "operator cancel"}
	s2, _, err := workflow.Reduce(p, s1, ev2, nil)
	if err != nil {
		t.Fatal(err)
	}
	j := Journal{Initial: initial, State: s2, Events: []workflow.Event{ev1, ev2}}
	encoded, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ReplaySteps(raw, encoded, nil)
	if err != nil {
		t.Fatalf("ReplaySteps failed: %v", err)
	}
	if !reflect.DeepEqual(res.Initial, initial) {
		t.Fatalf("Initial = %+v, want %+v", res.Initial, initial)
	}
	if !reflect.DeepEqual(res.State, s2) {
		t.Fatalf("State = %+v, want %+v", res.State, s2)
	}
	if len(res.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(res.Steps))
	}
	if res.Steps[0].Index != 0 || !reflect.DeepEqual(res.Steps[0].After, s1) || res.Steps[0].Event.Kind != "pause" {
		t.Fatalf("step 0 mismatch: %+v", res.Steps[0])
	}
	if res.Steps[1].Index != 1 || !reflect.DeepEqual(res.Steps[0].After, s1) || !reflect.DeepEqual(res.Steps[1].After, s2) || res.Steps[1].Event.Kind != "cancel" {
		t.Fatalf("step 1 mismatch: %+v", res.Steps[1])
	}

	// Enforce 4096-event bound on stepped replay.
	tooMany := Journal{Initial: initial, State: initial, Events: make([]workflow.Event, 4097)}
	overEncoded, err := json.Marshal(tooMany)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplaySteps(raw, overEncoded, nil); err == nil {
		t.Fatal("expected error when trace exceeds 4096 events")
	}
}

func TestBoundStepsOmitsStepsOverLimit(t *testing.T) {
	steps := []ReplayStep{{Index: 0}, {Index: 1}, {Index: 2}}
	kept, truncated, err := BoundSteps(steps, 1<<20)
	if err != nil || truncated || len(kept) != len(steps) {
		t.Fatalf("under limit: kept=%d truncated=%v err=%v, want all steps kept", len(kept), truncated, err)
	}
	kept, truncated, err = BoundSteps(steps, 16)
	if err != nil || !truncated || kept != nil {
		t.Fatalf("over limit: kept=%v truncated=%v err=%v, want no steps and truncated", kept, truncated, err)
	}
}

func TestReplayStepOmitsBefore(t *testing.T) {
	encoded, err := json.Marshal(ReplayStep{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["before"]; ok {
		t.Fatal("ReplayStep still encodes a before state")
	}
}
