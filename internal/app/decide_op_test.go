package app

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestDecideOnLiveRunWithCalibrationMetadata(t *testing.T) {
	a, _ := agentApp(t)
	a.mu.Lock()
	a.runs["run-live-1"] = &runEntry{
		view: RunView{
			RunID: "run-live-1",
			Observation: &computer.Observation{
				ID:      "obs-live-42",
				Surface: computer.OSWindowSurface(computer.Window{Title: "North Bank Portal"}),
				Nodes: []computer.Node{
					{Role: "button", Name: "Submit", Enabled: true},
					{Role: "button", Name: "Cancel", Enabled: true},
				},
			},
		},
	}
	a.mu.Unlock()

	lappiBackend := funcDecideBackend{
		name: "lappi-local",
		fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
			slot := q.Slots[0]
			switch slot.Name {
			case "ready":
				return decide.Answer{
					Backend: "lappi-local",
					Slots: map[string]decide.SlotReading{
						"ready": {
							Reading: decide.Answered,
							Value:   "true",
							Lappi: &decide.LappiCalib{
								Score:        0.92,
								ConformalSet: []string{"true"},
							},
						},
					},
				}, nil
			case "next_action":
				// Decline so router falls back to Jev.
				return decide.Answer{
					Backend: "lappi-local",
					Slots: map[string]decide.SlotReading{
						"next_action": {Reading: decide.Abstained},
					},
				}, nil
			default:
				return decide.Answer{
					Backend: "lappi-local",
					Slots: map[string]decide.SlotReading{
						slot.Name: {Reading: decide.Refused, Detail: "task_not_trained"},
					},
				}, nil
			}
		},
	}
	jevBackend := funcDecideBackend{
		name: "jev-cloud",
		fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
			slot := q.Slots[0]
			switch slot.Name {
			case "next_action":
				return decide.Answer{
					Backend: "jev-cloud",
					CostUSD: 0.0004,
					Slots: map[string]decide.SlotReading{
						"next_action": {
							Reading: decide.Answered,
							Value:   "Submit",
							Jev:     &decide.JevCalib{Probability: 0.87},
						},
					},
				}, nil
			case "quality":
				return decide.Answer{
					Backend: "jev-cloud",
					CostUSD: 0.0002,
					Slots: map[string]decide.SlotReading{
						"quality": {
							Reading: decide.Answered,
							Value:   "4",
							Jev:     &decide.JevCalib{Probability: 0.78},
						},
					},
				}, nil
			default:
				// Return an out-of-option value to verify Rule 7 enforcement.
				return decide.Answer{
					Backend: "jev-cloud",
					Slots: map[string]decide.SlotReading{
						slot.Name: {Reading: decide.Answered, Value: "INVENTED_OPTION"},
					},
				}, nil
			}
		},
	}
	a.decideRouterHook = func(context.Context, DecideRequest) (*decide.Router, error) {
		return decide.NewRouter(lappiBackend, jevBackend), nil
	}

	resp, err := a.Decide(context.Background(), DecideRequest{
		RunID:         "run-live-1",
		ObservationID: "obs-live-42",
		Questions: []DecideQuestion{
			{Name: "ready", Type: "predicate", Prompt: "Is the form ready?"},
			{Name: "next_action", Type: "choice", Prompt: "Which button is primary?", Options: []string{"Submit", "Cancel"}},
			{Name: "quality", Type: "score", Prompt: "Rate screen clarity 1..5"},
			{Name: "rule7_guard", Type: "choice", Prompt: "Pick A or B", Options: []string{"A", "B"}},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if resp.RunID != "run-live-1" || resp.ObservationID != "obs-live-42" || resp.Window != "North Bank Portal" {
		t.Fatalf("unexpected header: %+v", resp)
	}
	if len(resp.Slots) != 4 {
		t.Fatalf("got %d slots, want 4", len(resp.Slots))
	}

	// Slot 0: predicate answered by Lappi with LappiCalib.
	s0 := resp.Slots[0]
	if s0.Reading != decide.Answered || s0.Value != "true" || s0.Backend != "lappi-local" {
		t.Fatalf("slot 0 = %+v", s0)
	}
	if s0.Lappi == nil || s0.Lappi.Score != 0.92 || len(s0.Lappi.ConformalSet) != 1 || s0.Lappi.ConformalSet[0] != "true" {
		t.Fatalf("slot 0 lappi calib = %+v", s0.Lappi)
	}
	if s0.Jev != nil {
		t.Fatalf("slot 0 unexpected jev calib: %+v", s0.Jev)
	}

	// Slot 1: choice fell back to Jev with JevCalib and cost.
	s1 := resp.Slots[1]
	if s1.Reading != decide.Answered || s1.Value != "Submit" || s1.Backend != "jev-cloud" || s1.CostUSD != 0.0004 {
		t.Fatalf("slot 1 = %+v", s1)
	}
	if s1.Jev == nil || s1.Jev.Probability != 0.87 {
		t.Fatalf("slot 1 jev calib = %+v", s1.Jev)
	}

	// Slot 2: score answered with default 1..5 scale.
	s2 := resp.Slots[2]
	if s2.Reading != decide.Answered || s2.Value != "4" || s2.Backend != "jev-cloud" {
		t.Fatalf("slot 2 = %+v", s2)
	}

	// Slot 3: Rule 7 rejects out-of-option value.
	s3 := resp.Slots[3]
	if s3.Reading != decide.Failed || s3.Value != "" || !strings.Contains(s3.Detail, "invalid_value") {
		t.Fatalf("slot 3 must reject out-of-option value per Rule 7: %+v", s3)
	}
}

func TestDecideOnStandaloneTenantSnapshot(t *testing.T) {
	a, _ := agentApp(t)
	var observedTenant string
	var observedPID uint32
	a.decideObserveHook = func(_ context.Context, tenant string, pid uint32) (computer.Observation, error) {
		observedTenant = tenant
		observedPID = pid
		return computer.Observation{
			ID:      "snap-99",
			Surface: computer.OSWindowSurface(computer.Window{Title: "Standalone App", PID: pid}),
		}, nil
	}
	a.decideRouterHook = func(context.Context, DecideRequest) (*decide.Router, error) {
		return decide.NewRouter(funcDecideBackend{
			name: "local-decider",
			fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
				slot := q.Slots[0]
				return decide.Answer{
					Backend: "local-decider",
					Slots: map[string]decide.SlotReading{
						slot.Name: {Reading: decide.Answered, Value: slot.Options[0]},
					},
				}, nil
			},
		}), nil
	}

	resp, err := a.Decide(context.Background(), DecideRequest{
		Tenant: "north",
		PID:    4242,
		Questions: []DecideQuestion{
			{Name: "visible", Type: "predicate", Prompt: "Is the window visible?"},
		},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if observedTenant != "north" || observedPID != 4242 {
		t.Fatalf("observe hook got (%q, %d), want (north, 4242)", observedTenant, observedPID)
	}
	if resp.Tenant != "north" || resp.ObservationID != "snap-99" || resp.Window != "Standalone App" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if len(resp.Slots) != 1 || resp.Slots[0].Value != "true" {
		t.Fatalf("unexpected slots: %+v", resp.Slots)
	}
}

func TestDecideValidation(t *testing.T) {
	a, _ := agentApp(t)
	cases := []struct {
		name string
		req  DecideRequest
		want string
	}{
		{"neither target", DecideRequest{Questions: []DecideQuestion{{Name: "q", Type: "predicate", Prompt: "p"}}}, "either run_id or tenant"},
		{"both targets", DecideRequest{RunID: "r1", Tenant: "north", Questions: []DecideQuestion{{Name: "q", Type: "predicate", Prompt: "p"}}}, "not both"},
		{"obs without run", DecideRequest{Tenant: "north", ObservationID: "o1", Questions: []DecideQuestion{{Name: "q", Type: "predicate", Prompt: "p"}}}, "observation_id requires run_id"},
		{"no questions", DecideRequest{Tenant: "north"}, "at least one question"},
		{"duplicate names", DecideRequest{Tenant: "north", Questions: []DecideQuestion{
			{Name: "q", Type: "predicate", Prompt: "p1"},
			{Name: "q", Type: "predicate", Prompt: "p2"},
		}}, "duplicate question name"},
		{"bad type", DecideRequest{Tenant: "north", Questions: []DecideQuestion{{Name: "q", Type: "freeform", Prompt: "p"}}}, "unsupported question type"},
		{"choice too few options", DecideRequest{Tenant: "north", Questions: []DecideQuestion{{Name: "q", Type: "choice", Prompt: "p", Options: []string{"only"}}}}, "choice requires"},
		{"predicate 3 options", DecideRequest{Tenant: "north", Questions: []DecideQuestion{{Name: "q", Type: "predicate", Prompt: "p", Options: []string{"a", "b", "c"}}}}, "exactly 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.Decide(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestDecideAsyncOverRouter(t *testing.T) {
	a, _ := agentApp(t)
	a.decideObserveHook = func(context.Context, string, uint32) (computer.Observation, error) {
		return computer.Observation{ID: "obs-async", Surface: computer.OSWindowSurface(computer.Window{Title: "Async Window"})}, nil
	}
	a.decideRouterHook = func(context.Context, DecideRequest) (*decide.Router, error) {
		return decide.NewRouter(funcDecideBackend{
			name: "mock-jev",
			fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
				return decide.Answer{
					Backend: "mock-jev",
					Slots: map[string]decide.SlotReading{
						q.Slots[0].Name: {Reading: decide.Answered, Value: "false", Jev: &decide.JevCalib{Probability: 0.91}},
					},
				}, nil
			},
		}), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer send.Close()
	defer output.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a.AgentModule(AgentModeDefault)}})
	go func() { _ = server.Serve(ctx, input); _ = receive.Close() }()

	enc := json.NewEncoder(send)
	dec := json.NewDecoder(output)
	call := func(id, op string, params json.RawMessage) serve.Response {
		t.Helper()
		if err := enc.Encode(serve.Request{ID: id, Op: op, Params: params}); err != nil {
			t.Fatalf("encode %s: %v", op, err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatalf("decode %s: %v", op, err)
		}
		if !resp.OK {
			t.Fatalf("%s failed: %+v", op, resp.Error)
		}
		return resp
	}

	params := json.RawMessage(`{"tenant":"north","questions":[{"name":"err","type":"predicate","prompt":"Is an error banner shown?"}]}`)
	startResp := call("1", "jarvis.decide", params)
	var job JobView
	if err := json.Unmarshal(startResp.Result, &job); err != nil {
		t.Fatalf("decode JobView: %v", err)
	}
	if job.JobID == "" || job.Operation != "jarvis.decide" {
		t.Fatalf("unexpected job: %+v", job)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pollResp := call("poll", "jarvis.job.get", json.RawMessage(`{"id":`+mustQuote(t, job.JobID)+`}`))
		if err := json.Unmarshal(pollResp.Result, &job); err != nil {
			t.Fatal(err)
		}
		if job.Status == "succeeded" || job.Status == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Status != "succeeded" {
		t.Fatalf("job status = %q (err=%q), want succeeded", job.Status, job.Error)
	}
	var resp DecideResponse
	if err := json.Unmarshal(job.Result, &resp); err != nil {
		t.Fatalf("decode DecideResponse: %v", err)
	}
	if len(resp.Slots) != 1 || resp.Slots[0].Value != "false" || resp.Slots[0].Jev == nil || resp.Slots[0].Jev.Probability != 0.91 {
		t.Fatalf("unexpected async decide result: %+v", resp)
	}
}
