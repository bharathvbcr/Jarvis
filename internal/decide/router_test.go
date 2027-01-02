package decide

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type stubBackend struct {
	name   string
	serves func(string) bool
	decide func(context.Context, Question) (Answer, error)
}

func (s stubBackend) Name() string            { return s.name }
func (s stubBackend) Serves(task string) bool { return s.serves == nil || s.serves(task) }
func (s stubBackend) Decide(ctx context.Context, q Question) (Answer, error) {
	return s.decide(ctx, q)
}

func TestRouterRule7AndFallbackChain(t *testing.T) {
	q := Question{
		Task:   "jarvis.discovery.step_done",
		Prompt: "Is the step done?",
		Slots:  []Slot{{Name: "step_done", Options: []string{"done", "continue"}}},
	}

	// Backend 1 abstains, Backend 2 answers with a valid caller-supplied option.
	b1 := stubBackend{
		name: "lappi",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "lappi", Slots: map[string]SlotReading{"step_done": {Reading: Abstained}}}, nil
		},
	}
	b2 := stubBackend{
		name: "jev",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "jev", Slots: map[string]SlotReading{"step_done": {Reading: Answered, Value: "done", Jev: &JevCalib{Probability: 0.94}}}}, nil
		},
	}
	r := NewRouter(b1, b2)
	ra, err := r.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if ra.Slots["step_done"].Reading != Answered || ra.Slots["step_done"].Value != "done" {
		t.Fatalf("unexpected slot reading: %+v", ra.Slots["step_done"])
	}
	if ra.SlotBackend["step_done"] != "jev" {
		t.Fatalf("SlotBackend = %q, want jev", ra.SlotBackend["step_done"])
	}

	// Rule 7: a backend returning a value outside the caller's closed options is sanitized to Failed.
	rogue := stubBackend{
		name: "rogue",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "rogue", Slots: map[string]SlotReading{"step_done": {Reading: Answered, Value: "allow_unattended_change"}}}, nil
		},
	}
	r2 := NewRouter(rogue)
	ra2, err := r2.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route rogue: %v", err)
	}
	if ra2.Slots["step_done"].Reading != Failed || ra2.Slots["step_done"].Value != "" {
		t.Fatalf("Rule 7 violated: %+v", ra2.Slots["step_done"])
	}

	// Unavailable backend returns Unavailable cleanly without crashing.
	down := stubBackend{
		name: "lappi",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{}, errors.New("connection refused")
		},
	}
	r3 := NewRouter(down)
	ra3, err := r3.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route down: %v", err)
	}
	if ra3.Slots["step_done"].Reading != Unavailable {
		t.Fatalf("expected Unavailable, got %+v", ra3.Slots["step_done"])
	}
}

func TestRouterShadowGraceAndDisagree(t *testing.T) {
	q := Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "Pick safe button",
		Slots:  []Slot{{Name: "action", Options: []string{"Back", "Dismiss"}}},
	}

	t.Run("fast_shadow_completes_within_grace", func(t *testing.T) {
		var disagreed atomic.Bool
		primary := stubBackend{
			name: "lappi",
			decide: func(context.Context, Question) (Answer, error) {
				return Answer{Backend: "lappi", Slots: map[string]SlotReading{"action": {Reading: Answered, Value: "Back"}}}, nil
			},
		}
		shadow := stubBackend{
			name: "jev",
			decide: func(context.Context, Question) (Answer, error) {
				return Answer{Backend: "jev", CostUSD: 0.001, Slots: map[string]SlotReading{"action": {Reading: Answered, Value: "Dismiss", Jev: &JevCalib{Probability: 0.9}}}}, nil
			},
		}
		r := NewRouter(primary)
		r.Shadow = shadow
		r.ShadowGrace = 200 * time.Millisecond
		r.OnDisagree = func(task, slot string, p, s SlotReading) {
			if task == q.Task && slot == "action" && p.Value == "Back" && s.Value == "Dismiss" {
				disagreed.Store(true)
			}
		}
		ra, err := r.Route(context.Background(), q)
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if ra.Slots["action"].Value != "Back" {
			t.Fatalf("primary = %+v", ra.Slots["action"])
		}
		if ra.Shadow["action"].Value != "Dismiss" || ra.ShadowCostUSD != 0.001 {
			t.Fatalf("shadow = %+v cost=%v", ra.Shadow, ra.ShadowCostUSD)
		}
		if !disagreed.Load() {
			t.Fatal("expected OnDisagree to fire")
		}
		if r.ShadowErrors() != 0 {
			t.Fatalf("ShadowErrors = %d, want 0", r.ShadowErrors())
		}
	})

	t.Run("slow_shadow_canceled_after_grace", func(t *testing.T) {
		var canceled atomic.Bool
		primary := stubBackend{
			name: "fast",
			decide: func(context.Context, Question) (Answer, error) {
				return Answer{Backend: "fast", Slots: map[string]SlotReading{"action": {Reading: Answered, Value: "Back"}}}, nil
			},
		}
		slowShadow := stubBackend{
			name: "slow",
			decide: func(ctx context.Context, _ Question) (Answer, error) {
				select {
				case <-ctx.Done():
					canceled.Store(true)
					return Answer{}, ctx.Err()
				case <-time.After(5 * time.Second):
					return Answer{Backend: "slow", Slots: map[string]SlotReading{"action": {Reading: Answered, Value: "Dismiss"}}}, nil
				}
			},
		}
		r := NewRouter(primary)
		r.Shadow = slowShadow
		r.ShadowGrace = 30 * time.Millisecond

		start := time.Now()
		ra, err := r.Route(context.Background(), q)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if elapsed > time.Second {
			t.Fatalf("Route blocked on slow shadow: %v", elapsed)
		}
		if ra.Slots["action"].Value != "Back" {
			t.Fatalf("primary = %+v", ra.Slots["action"])
		}
		if sh := ra.Shadow["action"]; sh.Reading != Unavailable || sh.Detail != "deadline;backend=slow" {
			t.Fatalf("shadow = %+v, want Unavailable/deadline;backend=slow", sh)
		}
		if r.ShadowErrors() != 1 {
			t.Fatalf("ShadowErrors = %d, want 1", r.ShadowErrors())
		}
		deadline := time.Now().Add(200 * time.Millisecond)
		for !canceled.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !canceled.Load() {
			t.Fatal("expected slow shadow context to be canceled after ShadowGrace")
		}
	})
}

func TestRouterShadowAuthDisableAndSingleOption(t *testing.T) {
	q := Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "Confirm single button",
		Slots:  []Slot{{Name: "action", Options: []string{"Back"}}},
	}
	var shadowCalls atomic.Int32
	primary := stubBackend{
		name: "primary",
		decide: func(context.Context, Question) (Answer, error) {
			return Answer{Backend: "primary", Slots: map[string]SlotReading{"action": {Reading: Answered, Value: "Back"}}}, nil
		},
	}
	shadow := stubBackend{
		name: "shadow-auth",
		decide: func(context.Context, Question) (Answer, error) {
			shadowCalls.Add(1)
			return Answer{}, ErrAuth
		},
	}
	r := NewRouter(primary)
	r.Shadow = shadow
	r.ShadowGrace = 100 * time.Millisecond

	ra1, err := r.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 1: %v", err)
	}
	if ra1.Slots["action"].Value != "Back" || ra1.Shadow["action"].Reading != Unavailable || shadowCalls.Load() != 1 {
		t.Fatalf("ra1 = %+v shadowCalls=%d", ra1, shadowCalls.Load())
	}
	if len(ra1.SlotAttempts["action"]) != 1 || ra1.SlotAttempts["action"][0].Value != "Back" {
		t.Fatalf("SlotAttempts = %+v", ra1.SlotAttempts)
	}

	// Second call skips auth-disabled shadow and records NotAsked/ReasonAuth.
	ra2, err := r.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 2: %v", err)
	}
	if shadowCalls.Load() != 1 {
		t.Fatalf("shadowCalls = %d, want 1", shadowCalls.Load())
	}
	if sh := ra2.Shadow["action"]; sh.Reading != NotAsked || sh.NotAskedReason != ReasonAuth {
		t.Fatalf("ra2 shadow = %+v, want NotAsked/auth", sh)
	}
}
