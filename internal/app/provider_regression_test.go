package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func reusable(steps ...workflow.Step) workflow.Capability {
	return workflow.Capability{
		SchemaVersion: 1, Revision: "1", Application: BankApplication, Description: "Balance", Limits: workflow.DefaultLimits(),
		ID:      "bank.balance",
		Targets: map[string]workflow.Selector{"target_01": {Strategies: []workflow.Selector{{Role: "button", Name: "Search"}}, Rationale: "search button", Stability: "semantic"}},
		Steps:   steps,
	}
}

func TestReuseCatalogStepsKeepsSourcesApart(t *testing.T) {
	press := workflow.Step{ID: "step_01", Kind: "press", Target: "target_01", Effect: "read"}
	done := workflow.Step{ID: "end", Kind: "conclude", Outcome: "success"}

	first, err := reuseCatalogSteps(reusable(press, done), 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := reuseCatalogSteps(reusable(press, done), first.ActionCount)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Steps) != 1 || first.Steps[0].ID == second.Steps[0].ID || first.Steps[0].Target == second.Steps[0].Target {
		t.Fatalf("two reused capabilities share names: %+v and %+v", first.Steps, second.Steps)
	}
	if first.Steps[0].ID == press.ID {
		t.Fatal("a reused step keeps an ID discovery also gives its own steps")
	}
	if _, ok := first.Targets[first.Steps[0].Target]; !ok {
		t.Fatalf("reused step points at a missing target: %+v", first)
	}

	branch := press
	branch.Kind, branch.Otherwise = "branch", "end"
	jump := press
	jump.Next = "elsewhere"
	// capability_publish could not freeze this one after it ran.
	flat := reusable(press, done)
	flat.Targets = map[string]workflow.Selector{"target_01": {Role: "button", Name: "Search"}}
	for name, tc := range map[string]struct {
		capability workflow.Capability
		start      int
	}{
		"no ladder":        {flat, 0},
		"branch":           {reusable(branch, done), 0},
		"jump":             {reusable(jump, done), 0},
		"early conclusion": {reusable(done, press), 0},
		"nothing to run":   {reusable(done), 0},
		"action limit":     {reusable(press, done), discoveryMaxActions},
	} {
		if _, err := reuseCatalogSteps(tc.capability, tc.start); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCatalogTaskMatchNeedsAPlainOrder(t *testing.T) {
	capability := workflow.Capability{ID: "bank.balance", Description: "Look up member balance"}
	for task, want := range map[string]bool{
		"Run bank.balance for the member":            true,
		"please use capability bank.balance":         true,
		"look up  member balance":                    true,
		"do not run bank.balance":                    false,
		"run bank.balance and then open an account":  false,
		"run bank.balance, but not for this member":  false,
		"run bank.balance_v2":                        false,
		"run bank.balance now, please.":              true,
		"run bank.balance in the south branch":       false,
		"run bank.balance for member M-1002":         false,
		"use bank.balance to transfer the funds":     false,
		"explain why bank.balance failed":            false,
		"look up member balance then transfer funds": false,
		"": false,
	} {
		if got := catalogTaskMatchesStrict(task, capability); got != want {
			t.Errorf("%q: match = %v, want %v", task, got, want)
		}
	}
}

func TestFindApprovedCapabilityUsesTheApprovedRevision(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	for _, revision := range []string{"9", "10"} {
		e := putTestCapability(t, a, "bank.balance", revision, "jarvis-bank", "Look up member balance", params)
		if _, err := a.PromoteCatalogInteractive(e.ID, e.Revision); err != nil {
			t.Fatal(err)
		}
	}
	for _, revision := range []string{"", "10"} {
		if m, err := a.findApprovedCapability(testBankBinding(t), "bank.balance", revision, false); err != nil || m.Entry.Revision != "10" {
			t.Fatalf("revision %q = %+v, %v", revision, m.Entry, err)
		}
	}
	if _, err := a.findApprovedCapability(testBankBinding(t), "bank.balance", "9", false); err == nil {
		t.Fatal("a superseded revision was returned as approved")
	}
}

// The mutating button is a change however the model refers to it, so a plan
// cannot carry on past it.
func TestPlanSeesTheChangeControlBehindAStrategy(t *testing.T) {
	hidden := discoveryStepArgs{
		Kind: "press", Rationale: "r", Stability: "semantic",
		Strategies: []workflow.Selector{{Role: "button", Name: "Continue"}, {Role: "button", Name: "confirm  Creation"}},
	}
	plan := []discoveryStepArgs{hidden, {Kind: "press", Name: "Search", Rationale: "r", Stability: "semantic"}}
	if _, err := compileDiscoveryPlan(testBankBinding(t), nil, plan, nil, 0); err == nil || !strings.Contains(err.Error(), "plan boundary") {
		t.Fatalf("plan continued past a change: %v", err)
	}
	unnamed := []discoveryStepArgs{{Kind: "press", Rationale: "r", Stability: "semantic"}}
	if _, err := compileDiscoveryPlan(testBankBinding(t), nil, unnamed, nil, 0); err == nil {
		t.Fatal("a press of an unnamed button was accepted")
	}
	early := []discoveryStepArgs{{Kind: "conclude", Outcome: "success"}, {Kind: "press", Name: "Search", Rationale: "r", Stability: "semantic"}}
	if _, err := compileDiscoveryPlan(testBankBinding(t), nil, early, nil, 0); err == nil || !strings.Contains(err.Error(), "last step") {
		t.Fatalf("conclude in the middle of a plan: %v", err)
	}
}

func TestRoutedDiscoveryIsNeverLiveEvidence(t *testing.T) {
	planner := DefaultModelProfile().Planner
	if got := discoveryIdentity(planner, plannerProvider{}, true, false); got.Live || got.Provider != "catalog" || got.Model != "" || got.EvidenceClass != DiscoveryEvidenceNotLive {
		t.Fatalf("routed identity = %+v", got)
	}
	if got := discoveryIdentity(planner, plannerProvider{PriceRevision: "r"}, false, true); got.Live || got.Provider != "fast-path" || got.Model != "" || got.PriceRevision != "" || got.EvidenceClass != DiscoveryEvidenceNotLive {
		t.Fatalf("a plain command run without a model was recorded as %+v", got)
	}
	if got := discoveryIdentity(planner, plannerProvider{}, false, false); !got.Live || got.Provider != "gemini" || got.Model != DiscoveryModel {
		t.Fatalf("live identity = %+v", got)
	}
}

func jevProfile(endpoint string) ModelProfile {
	return ModelProfile{Decider: DeciderConfig{DeciderBackendConfig: DeciderBackendConfig{
		Kind: DeciderKindJev, Provider: "openai-compatible", Model: "m", Endpoint: endpoint, InputUSDPerMTok: 1, OutputUSDPerMTok: 1,
	}}}
}

// Each recovery builds a new router, so a rejected key has to be remembered by
// the App; a new key or profile is a new chance.
func TestRejectedKeyIsNotTriedAgainUntilItChanges(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	profile := jevProfile(srv.URL + "/v1/systemone")
	if err := a.SetModelProfile(profile); err != nil {
		t.Fatal(err)
	}
	ask := func(want int32) {
		t.Helper()
		opened, err := a.openDecideRouter(t.Context(), a.ModelProfile().Decider, decideRouterOptions{ToolMode: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := opened.Router.Route(t.Context(), decide.Question{
			Task:   "jarvis.assisted_recovery",
			Prompt: "p",
			Slots:  []decide.Slot{{Name: "action", Options: []string{"Back"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if got := calls.Load(); got != want {
			t.Fatalf("provider asked %d times, want %d", got, want)
		}
	}
	ask(1)
	if ok, reason := a.deciderReady(AssistOptions{}); ok {
		t.Fatalf("readiness ignores the rejected key (%q)", reason)
	}
	ask(1)
	if err := a.SetModelProfile(profile); err != nil {
		t.Fatal(err)
	}
	ask(2)
	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"openai-compatible","endpoint":"`+srv.URL+`","key":"synthetic-key-0123456789"}`); !r.OK {
		t.Fatalf("key.set: %+v", r.Error)
	}
	ask(3)
}

func TestJevKeepsTheChargeOfAnAnswerItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		held bool
	}{
		"unreadable answer": {"not json", true},
		"no usage":          {`{"answers":{"action":{"choice":"Back","confidence":0.9}}}`, true},
		"redirect":          {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			var leaked atomic.Bool
			other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
			defer other.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.body == "" {
					http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			root := t.TempDir()
			ledger, err := openCampaignLedger(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("TEST_JEV_KEY", "synthetic-key-0123456789")
			cfg := jevProfile(srv.URL + "/v1/systemone").Decider.DeciderBackendConfig
			cfg.KeyEnv = "TEST_JEV_KEY"
			b, err := newJevDecideBackend(cfg, nil, ledger)
			if err != nil {
				t.Fatal(err)
			}
			_, err = b.Decide(t.Context(), decide.Question{
				Task:   "jarvis.assisted_recovery",
				Prompt: "p",
				Slots:  []decide.Slot{{Name: "action", Options: []string{"Back"}}},
			})
			if tc.body == "" && err == nil {
				t.Fatal("a redirect was followed")
			}
			if err != nil && strings.Contains(err.Error(), "synthetic-key") {
				t.Fatal("the error carries the key")
			}
			if leaked.Load() {
				t.Fatal("the request followed a redirect to another host")
			}
			snap, err := ledger.Snapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.InFlight) != 0 || (tc.held && snap.CommittedNanoUSD() == 0) {
				t.Fatalf("ledger = %+v", snap)
			}
		})
	}
}

func TestLLMDeciderReportsARejectedKeyAndASpentBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	q := decide.Question{
		Task:    "jarvis.assisted_recovery",
		Prompt:  "p",
		Context: []byte("c"),
		Slots:   []decide.Slot{{Name: "action", Options: []string{"Back"}}},
	}
	for name, tc := range map[string]struct {
		capUSD float64
		detail string
	}{
		"rejected key": {0, "auth"},
		"spent cap":    {0.000001, "budget"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := a.SetModelProfile(ModelProfile{Decider: DeciderConfig{DeciderBackendConfig: DeciderBackendConfig{
				Kind: DeciderKindLLM, Provider: "openai-compatible", Model: "m", Endpoint: srv.URL, InputUSDPerMTok: 1, OutputUSDPerMTok: 1, DailyCapUSD: tc.capUSD,
			}}}); err != nil {
				t.Fatal(err)
			}
			opened, err := a.openDecideRouter(t.Context(), a.ModelProfile().Decider, decideRouterOptions{ToolMode: true})
			if err != nil {
				t.Fatal(err)
			}
			got, err := opened.Router.Route(t.Context(), q)
			if err != nil || !strings.HasPrefix(got.Slots["action"].Detail, tc.detail) {
				t.Fatalf("answer = %+v, %v; want detail prefix %q", got.Slots["action"], err, tc.detail)
			}
		})
	}
	if !authRejected(&transport.Error{Status: 402}) || authRejected(budget.ErrExhausted) || authRejected(errors.New("401")) {
		t.Fatal("authRejected misreads an error")
	}
}

func TestUnbuildableShadowIsRecordedAndDoesNotStopTheDecider(t *testing.T) {
	good := &stubDecideBackend{name: "good", provider: "ollama", model: "m", fn: func(context.Context, decide.Question) (decide.Answer, error) {
		return decide.Answer{Backend: "good", Slots: map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Back"}}}, nil
	}}
	router := decide.NewRouter(good)
	router.Shadow = &failedDecideBackend{cfg: DeciderBackendConfig{Name: "bad", Provider: "openai"}, err: errors.New("no ledger")}
	got, err := router.Route(t.Context(), decide.Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "p",
		Slots:  []decide.Slot{{Name: "action", Options: []string{"Back"}}},
	})
	if err != nil || got.Slots["action"].Value != "Back" || got.Shadow["action"].Reading != decide.Unavailable || !strings.Contains(got.Shadow["action"].Detail, "backend=bad") {
		t.Fatalf("answer = %+v, %v", got, err)
	}
}

// Switching model, provider or host must not carry over what belonged to the old
// one: its key, or rates that would price the new one too low.
func TestOverrideTargetDropsWhatBelongedToTheOldTarget(t *testing.T) {
	cfg, err := PlannerConfig{Provider: "openai-compatible", Model: "old", Endpoint: "https://llm.example.com/v1", KeyEnv: "OLD_KEY", InputUSDPerMTok: 1, OutputUSDPerMTok: 1}.normalizeAndValidate()
	if err != nil {
		t.Fatal(err)
	}
	base := cfg.target()
	same, err := overrideTarget(base, "", "", "")
	if err != nil || same != base {
		t.Fatalf("no override = %+v, %v", same, err)
	}
	model, err := overrideTarget(base, "", "new", "")
	if err != nil || model.Model != "new" || model.KeyEnv != "OLD_KEY" || model.InputUSDPerMTok != 0 {
		t.Fatalf("new model = %+v, %v", model, err)
	}
	host, err := overrideTarget(base, "", "", "https://other.example.com/v1")
	if err != nil || host.KeyEnv != "" || host.OutputUSDPerMTok != 0 {
		t.Fatalf("new host = %+v, %v", host, err)
	}
	provider, err := overrideTarget(base, "openai:gpt-4.1", "", "")
	if err != nil || provider.Endpoint != "" || provider.KeyEnv != "" || provider.Model != "gpt-4.1" {
		t.Fatalf("new provider = %+v, %v", provider, err)
	}
}

func TestDailyCapNeedsAPrice(t *testing.T) {
	if err := validateDailyCap(1, true); err == nil {
		t.Fatal("a cap that could never bind was accepted")
	}
	for _, bad := range []float64{-1, maxDailyCapUSD + 1} {
		if err := validateDailyCap(bad, false); err == nil {
			t.Errorf("cap %v accepted", bad)
		}
	}
	if err := validateDailyCap(1, false); err != nil {
		t.Fatal(err)
	}
}
