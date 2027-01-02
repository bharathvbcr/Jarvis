package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type funcDecideBackend struct {
	name string
	fn   func(ctx context.Context, q decide.Question) (decide.Answer, error)
}

func (f funcDecideBackend) Name() string       { return f.name }
func (f funcDecideBackend) Serves(string) bool { return true }
func (f funcDecideBackend) Decide(ctx context.Context, q decide.Question) (decide.Answer, error) {
	return f.fn(ctx, q)
}

// answerWith picks an option by question kind; an absent kind abstains.
func answerWith(name string, values map[decisionKind]string) *decide.Router {
	return decide.NewRouter(funcDecideBackend{name: name, fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
		slot := q.Slots[0].Name
		reading := decide.SlotReading{Reading: decide.Abstained}
		if v, ok := values[decisionKind(slot)]; ok {
			reading = decide.SlotReading{Reading: decide.Answered, Value: v}
		}
		return decide.Answer{Slots: map[string]decide.SlotReading{slot: reading}}, nil
	}})
}

func TestSplitDeciderRunsConcurrentlyAndPreservesOrder(t *testing.T) {
	// Every question waits for all four: a sequential decider would time out.
	var arrived sync.WaitGroup
	arrived.Add(4)
	release := make(chan struct{})
	go func() { arrived.Wait(); close(release) }()
	backend := func(name string, values map[string]string) *decide.Router {
		return decide.NewRouter(funcDecideBackend{name: name, fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			arrived.Done()
			select {
			case <-release:
			case <-ctx.Done():
				return decide.Answer{}, ctx.Err()
			}
			slot := q.Slots[0].Name
			return decide.Answer{Slots: map[string]decide.SlotReading{slot: {Reading: decide.Answered, Value: values[q.Prompt]}}}, nil
		}})
	}
	split := newSplitDecider(
		backend("done-fast", map[string]string{"q1": "done", "q3": "continue"}),
		backend("risk-fast", map[string]string{"q0": "risky", "q2": "replan"}),
	)
	questions := []splitQuestion{
		{Kind: decisionRisk, Prompt: "q0"},
		{Kind: decisionStepDone, Prompt: "q1"},
		{Kind: decisionNeedsReplan, Prompt: "q2"},
		{Kind: decisionStepDone, Prompt: "q3"},
	}
	answers := split.ask(context.Background(), "task", questions)
	wantValues := []string{"risky", "done", "replan", "continue"}
	wantBackends := []string{"risk-fast", "done-fast", "risk-fast", "done-fast"}
	for i, a := range answers {
		if !a.Decided || a.Kind != questions[i].Kind || a.Value != wantValues[i] || a.Audit.Backend != wantBackends[i] {
			t.Fatalf("answer[%d] = %+v, want %s from %s", i, a, wantValues[i], wantBackends[i])
		}
	}
	if got := split.snapshot(); len(got) != 4 || got[2].Task != "jarvis.discovery.needs_replan" {
		t.Fatalf("audits = %+v", got)
	}
}

func TestSplitDeciderHandlesPartialErrorsCleanly(t *testing.T) {
	broken := decide.NewRouter(funcDecideBackend{name: "risk", fn: func(context.Context, decide.Question) (decide.Answer, error) {
		return decide.Answer{}, errors.New("risk model 503")
	}})
	split := newSplitDecider(answerWith("done", map[decisionKind]string{decisionStepDone: "done"}), broken)
	answers := split.ask(context.Background(), "task", []splitQuestion{
		{Kind: decisionRisk, Prompt: "check risk"},
		{Kind: decisionStepDone, Prompt: "check done"},
	})
	if answers[0].Decided || !answers[0].Audit.Fallback || answers[0].Audit.Reading != string(decide.Unavailable) {
		t.Fatalf("failed question = %+v, want an undecided fallback", answers[0])
	}
	if !answers[1].is("done") {
		t.Fatalf("successful answer lost: %+v", answers[1])
	}
}

func TestSplitDeciderBoundsASilentBackend(t *testing.T) {
	silent := decide.NewRouter(funcDecideBackend{name: "slow", fn: func(ctx context.Context, _ decide.Question) (decide.Answer, error) {
		<-ctx.Done()
		return decide.Answer{}, ctx.Err()
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if v := newSplitDecider(silent, nil).ask(ctx, "task", []splitQuestion{{Kind: decisionRisk, Prompt: "risk?"}})[0]; v.Decided {
		t.Fatalf("verdict without an answer: %+v", v)
	}
}

func TestSummarizedContextStaysValidJSON(t *testing.T) {
	big := strings.Repeat("x", 4096)
	o := computer.Observation{Surface: computer.OSWindowSurface(computer.Window{Title: "Bank"})}
	for range 100 {
		o.Nodes = append(o.Nodes, computer.Node{Role: "text_field", Name: big, Enabled: true})
	}
	raw := summarizeSanitizedContext("task", &o)
	if len(raw) > decide.MaxContextBytes || !json.Valid(raw) {
		t.Fatalf("context is %d bytes, valid=%v", len(raw), json.Valid(raw))
	}
}

func TestDiscoveryModelsAreValidatedBeforeAdmission(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	resolve := func(req DiscoveryRequest) (splitDeciderModels, error) {
		t.Helper()
		planner, err := a.planner(req)
		if err != nil {
			t.Fatal(err)
		}
		return a.splitDeciderFor(req, planner)
	}
	models, err := resolve(DiscoveryRequest{DoneModel: "gemini-2.5-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if got := describeDeciders(models.Done); got != "gemini:gemini-2.5-flash" {
		t.Fatalf("done = %q", got)
	}
	if got := describeDeciders(models.Risk); got != "gemini:"+DiscoveryModel {
		t.Fatalf("risk = %q, want the profile's decider", got)
	}
	// The deciders follow a planner the request chose, so the screen goes to one
	// host only.
	models, err = resolve(DiscoveryRequest{Provider: "ollama:planner", BaseURL: "http://127.0.0.1:9/v1", RiskModel: "small"})
	if err != nil {
		t.Fatal(err)
	}
	for want, got := range map[string][]DeciderBackendConfig{"ollama:planner": models.Done, "ollama:small": models.Risk} {
		if describeDeciders(got) != want || got[0].Endpoint != "http://127.0.0.1:9/v1" {
			t.Fatalf("decider = %+v, want %s on the planner's endpoint", got, want)
		}
	}
	for _, provider := range []string{DiscoveryProviderFixture, DiscoveryProviderStreamFixture} {
		if _, err := resolve(DiscoveryRequest{Provider: provider, DoneModel: "gemini-2.5-flash"}); err == nil {
			t.Fatalf("%s accepted a model it cannot use", provider)
		}
	}
	for field, req := range map[string]DiscoveryRequest{"done_model": {DoneModel: "a b"}, "risk_model": {RiskModel: "gemini nope"}} {
		if _, err := resolve(req); err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("unusable model accepted: %+v: %v", req, err)
		}
		req.Tenant, req.Task = "north", "x"
		if _, err := a.Discover(req); err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("Discover err = %v", err)
		}
	}
	if n := len(a.ListRuns().Runs); n != 0 {
		t.Fatalf("%d runs were admitted", n)
	}
}

// The deciders use the profile's decider role: their own key rules, and no key
// means no question rather than a failed run.
func TestSplitDeciderOpensOnlyBackendsWithAKey(t *testing.T) {
	for _, name := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "LOCAL_API_KEY"} {
		t.Setenv(name, "")
	}
	root := t.TempDir()
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{Backends: []DeciderBackendConfig{
		{Name: "cloud", Provider: ProviderGemini},
		{Name: "desk", Provider: "ollama", Model: "small"},
	}}
	a, err := New(context.Background(), Config{Root: root, ModelProfile: &profile})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	planner, err := a.planner(DiscoveryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	models, err := a.splitDeciderFor(DiscoveryRequest{}, planner)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := openCampaignLedger(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.openDiscoverySplitDecider(context.Background(), models, ledger, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s == nil || len(s.done.Backends()) != 1 || s.done.Backends()[0] != "desk:small" {
		t.Fatalf("opened %+v, want the local backend only", s)
	}
	models.Done, models.Risk = models.Done[:1], models.Risk[:1]
	if s, err = a.openDiscoverySplitDecider(context.Background(), models, ledger, nil); err != nil || s != nil {
		t.Fatalf("a keyless decider was opened: %+v, %v", s, err)
	}
}

func TestModelSplitDeciderUsesConfiguredModelsAndOnlyListedAnswers(t *testing.T) {
	replies := map[string]string{
		"done-model": "```json\n{\"step_done\":\"done\"}\n```",
		"risk-model": `{"risk":"approve it"}`,
	}
	provider := &fakeAssistProvider{streamFn: func(_ context.Context, req llm.Request) (llm.Stream, error) {
		if strings.Contains(req.Messages[0].Text(), "M-1001") {
			t.Error("sensitive value reached the decider")
		}
		return &settledStream{message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: replies[req.Model]}}}}, nil
	}}
	clean := func(s string) string { return redactWatched(s, []string{"M-1001"}) }
	split := newSplitDecider(
		decide.NewRouter(&llmDecideBackend{provider: provider, model: "done-model", clean: clean}),
		decide.NewRouter(&llmDecideBackend{provider: provider, model: "risk-model", clean: clean}),
	)
	got := split.ask(context.Background(), "find M-1001", []splitQuestion{{Kind: decisionStepDone, Prompt: "done?"}, {Kind: decisionRisk, Prompt: "risk?"}})
	if !got[0].is("done") || got[0].Audit.Backend != "llm:done-model" {
		t.Fatalf("done = %+v", got[0])
	}
	if got[1].Decided || got[1].Audit.Reading != string(decide.Failed) {
		t.Fatalf("an unlisted answer was accepted: %+v", got[1])
	}
	for _, text := range []string{"", "yes", "true", `{"risk":true}`, `["risky"]`, `{}`} {
		if r := parseDecideReply(text, []decide.Slot{{Name: "risk", Options: []string{"safe", "risky"}}})["risk"]; r.Reading == decide.Answered {
			t.Fatalf("reply %q read as an answer: %+v", text, r)
		}
	}
}

func TestDiscoverySplitDeciderUsesLappiJevShadowAndTimeout(t *testing.T) {
	// 1. Lappi Unix socket: answers step_done directly, abstains (noul) on other slots so jev handles fallback.
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	sockDir, err := os.MkdirTemp(base, "lappi-disc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					Slots []struct {
						Name string `json:"name"`
					} `json:"slots"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				slots := map[string]any{}
				for _, s := range req.Slots {
					if s.Name == "step_done" {
						slots[s.Name] = map[string]any{"value": "done", "score": 0.91, "conformal_set": []string{"done"}}
					} else {
						slots[s.Name] = map[string]any{"noul": true}
					}
				}
				raw, _ := json.Marshal(map[string]any{"schema_version": 1, "status": "ok", "slots": slots})
				_, _ = c.Write(append(raw, '\n'))
			}(conn)
		}
	}()

	// 2. Jev HTTP Decisions API fallback: answers risk, needs_replan, and route_target.
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		answers := map[string]any{}
		for slot := range req.Questions {
			switch slot {
			case "risk":
				answers[slot] = map[string]any{"choice": "risky", "confidence": 0.93}
			case "needs_replan":
				answers[slot] = map[string]any{"choice": "replan", "confidence": 0.89}
			case "route_target":
				answers[slot] = map[string]any{"choice": "Search", "confidence": 0.95}
			default:
				answers[slot] = map[string]any{"choice": "done", "confidence": 0.9}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer jevSrv.Close()

	// 3. Shadow Jev HTTP server to confirm Shadow and ShadowGraceMS are wired for discovery.
	var shadowCalls atomic.Int32
	shadowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"step_done":{"choice":"done","confidence":0.8},"risk":{"choice":"safe","confidence":0.8},"needs_replan":{"choice":"continue","confidence":0.8},"route_target":{"choice":"Search","confidence":0.8}}}`))
	}))
	defer shadowSrv.Close()

	root := t.TempDir()
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{
		Backends: []DeciderBackendConfig{
			{Name: "local-lappi", Kind: DeciderKindLappi, Model: "lappi-small", Socket: sockPath},
			{Name: "local-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "jev-local", Endpoint: jevSrv.URL + "/v1/systemone"},
		},
		Shadow:        &DeciderBackendConfig{Name: "shadow-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "jev-shadow", Endpoint: shadowSrv.URL + "/v1/systemone"},
		TimeoutMS:     3500,
		ShadowGraceMS: 400,
	}
	a, err := New(context.Background(), Config{Root: root, ModelProfile: &profile})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	planner, err := a.planner(DiscoveryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	models, err := a.splitDeciderFor(DiscoveryRequest{}, planner)
	if err != nil {
		t.Fatalf("splitDeciderFor: %v", err)
	}
	if len(models.Done) != 2 || models.Done[0].Kind != DeciderKindLappi || models.Done[1].Kind != DeciderKindJev {
		t.Fatalf("Done chain = %+v, want [lappi, jev]", models.Done)
	}
	if models.Shadow == nil || models.Shadow.Name != "shadow-jev" || models.TimeoutMS != 3500 || models.ShadowGraceMS != 400 {
		t.Fatalf("models shadow/timeouts = %+v", models)
	}

	// Host isolation: explicit req.Provider / req.BaseURL keeps deciders on the caller's host and drops Shadow.
	isoReq := DiscoveryRequest{Provider: "ollama:planner", BaseURL: "http://127.0.0.1:9/v1"}
	isoPlanner, err := a.planner(isoReq)
	if err != nil {
		t.Fatal(err)
	}
	isoModels, err := a.splitDeciderFor(isoReq, isoPlanner)
	if err != nil {
		t.Fatalf("splitDeciderFor(isolated): %v", err)
	}
	if len(isoModels.Done) != 1 || isoModels.Done[0].Endpoint != "http://127.0.0.1:9/v1" || isoModels.Shadow != nil {
		t.Fatalf("host isolation violated: %+v", isoModels)
	}

	ledger, err := openCampaignLedger(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	splitter, err := a.openDiscoverySplitDecider(context.Background(), models, ledger, nil)
	if err != nil {
		t.Fatalf("openDiscoverySplitDecider: %v", err)
	}
	if splitter == nil || splitter.done == nil || splitter.risk == nil {
		t.Fatalf("splitter = %+v, want non-nil done and risk routers", splitter)
	}
	if splitter.done.Timeout != 3500*time.Millisecond || splitter.done.ShadowGrace != 400*time.Millisecond || splitter.done.Shadow == nil {
		t.Fatalf("done router settings = timeout:%v grace:%v shadow:%v", splitter.done.Timeout, splitter.done.ShadowGrace, splitter.done.Shadow)
	}
	if splitter.risk.Timeout != 3500*time.Millisecond || splitter.risk.ShadowGrace != 400*time.Millisecond || splitter.risk.Shadow == nil {
		t.Fatalf("risk router settings = timeout:%v grace:%v shadow:%v", splitter.risk.Timeout, splitter.risk.ShadowGrace, splitter.risk.Shadow)
	}

	obs := computer.Observation{
		Surface: computer.OSWindowSurface(computer.Window{Title: "Bank"}),
		Nodes: []computer.Node{
			{ID: "n1", Role: "button", Name: "Search", Enabled: true},
			{ID: "n2", Role: "button", Name: "Export", Enabled: true},
		},
	}
	exec := &discoveryExecutor{
		task:     "search accounts",
		splitter: splitter,
		last:     &obs,
		clean:    func(s string) string { return s },
	}
	compiled := compiledDiscoveryPlan{
		Targets: map[string]workflow.Selector{
			"t1": {Strategies: []workflow.Selector{{Role: "button", Name: "Search"}}},
		},
		Steps: []workflow.Step{{ID: "s1", Kind: "press", Target: "t1", Effect: "read"}},
	}

	// checkRisk routes through lappi (abstains) -> jev (answers risky).
	if !exec.checkRisk(context.Background(), compiled) {
		t.Fatal("checkRisk = false, want true from jev fallback")
	}

	// verifySteps routes step_done -> lappi ("done") and needs_replan -> jev ("replan").
	var out discoveryToolResult
	exec.verifySteps(context.Background(), compiled, &obs, &out)
	if !out.Replan || !strings.Contains(out.Text, "step_done=done") || !strings.Contains(out.Text, "needs_replan=replan") {
		t.Fatalf("verifySteps out = %+v", out)
	}

	// routeTarget routes through lappi (abstains) -> jev (answers "Search").
	policy := PolicyDocument{
		Windows: []string{"Bank"},
		ReadOnlyTargets: []PolicySelector{
			{Role: "button", Name: "Search"},
			{Role: "button", Name: "Export"},
		},
	}
	target, decided, audit := splitter.routeTarget(context.Background(), "search accounts", obs, policy)
	if !decided || target != "Search" || audit.Backend != "local-jev" {
		t.Fatalf("routeTarget = (%q, %v, %+v), want Search from local-jev", target, decided, audit)
	}

	// Verify step_done audit came from lappi and shadow was invoked across all 4 questions.
	audits := splitter.snapshot()
	if len(audits) != 4 || audits[1].Backend != "local-lappi" || audits[1].Value != "done" {
		t.Fatalf("audits = %+v", audits)
	}
	if shadowCalls.Load() != 4 {
		t.Fatalf("shadowCalls = %d, want 4", shadowCalls.Load())
	}
}
