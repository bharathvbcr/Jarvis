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
	s, err := a.openSplitDecider(context.Background(), models, ledger, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s == nil || len(s.backends) != 1 || s.backends[0].Name() != "desk:small" {
		t.Fatalf("opened %+v, want the local backend only", s)
	}
	models.Done, models.Risk = models.Done[:1], models.Risk[:1]
	if s, err = a.openSplitDecider(context.Background(), models, ledger, nil); err != nil || s != nil {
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

func TestSplitDeciderForRetainsLappiAndJevAndPreservesSingleHostPrivacy(t *testing.T) {
	root := t.TempDir()
	sockPath := filepath.Join(root, "lappi.sock")
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{
		TimeoutMS: 4500,
		Backends: []DeciderBackendConfig{
			{Name: "local-lappi", Kind: DeciderKindLappi, Model: "lappi-v1", Socket: sockPath},
			{Name: "or-jev", Kind: DeciderKindJev, Provider: ProviderOpenRouter, Model: "typesafe/jev-1.13"},
			{Name: "cloud-llm", Kind: DeciderKindLLM, Provider: ProviderGemini, Model: DiscoveryModel},
		},
	}
	a, err := New(context.Background(), Config{Root: root, ModelProfile: &profile})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Without a request-level provider override, all three backend kinds stay in order.
	planner, err := a.planner(DiscoveryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	models, err := a.splitDeciderFor(DiscoveryRequest{}, planner)
	if err != nil {
		t.Fatal(err)
	}
	if len(models.Done) != 3 || models.Done[0].Kind != DeciderKindLappi || models.Done[1].Kind != DeciderKindJev || models.Done[2].Kind != DeciderKindLLM {
		t.Fatalf("Done chain = %+v, want [lappi, jev, llm]", models.Done)
	}
	if models.Timeout != 4500*time.Millisecond {
		t.Fatalf("Timeout = %v, want 4.5s", models.Timeout)
	}
	desc := describeDeciders(models.Done)
	for _, want := range []string{"local-lappi:lappi-v1", "or-jev:typesafe/jev-1.13", "gemini:" + DiscoveryModel} {
		if !strings.Contains(desc, want) {
			t.Fatalf("describeDeciders = %q, missing %q", desc, want)
		}
	}
	if got := describeDeciders([]DeciderBackendConfig{{Name: "openrouter", Kind: DeciderKindJev, Provider: ProviderOpenRouter, Model: "typesafe/jev-1.13"}}); got != "jev:openrouter:typesafe/jev-1.13" {
		t.Fatalf("describeDeciders(openrouter jev) = %q, want jev:openrouter:typesafe/jev-1.13", got)
	}

	// With a request-level provider/base_url override, local lappi stays first
	// and only remote deciders (jev + cloud llm) are replaced by planner.target().
	overrideReq := DiscoveryRequest{Provider: "ollama:planner", BaseURL: "http://127.0.0.1:9/v1"}
	overridePlanner, err := a.planner(overrideReq)
	if err != nil {
		t.Fatal(err)
	}
	overridden, err := a.splitDeciderFor(overrideReq, overridePlanner)
	if err != nil {
		t.Fatal(err)
	}
	if len(overridden.Done) != 2 {
		t.Fatalf("overridden Done = %+v, want [lappi, ollama:planner]", overridden.Done)
	}
	if overridden.Done[0].Kind != DeciderKindLappi || overridden.Done[0].Socket != sockPath {
		t.Fatalf("overridden Done[0] = %+v, want retained lappi", overridden.Done[0])
	}
	if overridden.Done[1].Kind != DeciderKindLLM || overridden.Done[1].Provider != "ollama" || overridden.Done[1].Endpoint != "http://127.0.0.1:9/v1" {
		t.Fatalf("overridden Done[1] = %+v, want ollama on planner endpoint", overridden.Done[1])
	}
}

func TestOpenSplitDeciderRunsLappiAndJevWithCalibrationAndFallback(t *testing.T) {
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	sockDir, err := os.MkdirTemp(base, "split-lappi-*")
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

	var lappiMode atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
				switch lappiMode.Load() {
				case 0:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"done","score":0.91,"conformal_set":["done"]}}}` + "\n"))
				case 1:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"noul":true}}}` + "\n"))
				case 2:
					// Unlisted option (Rule 7 violation).
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"approve_transfer","score":0.99}}}` + "\n"))
				}
			}(conn)
		}
	}()

	var jevMode atomic.Int32
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch jevMode.Load() {
		case 0:
			_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"risky","confidence":0.87}}}`))
		case 1:
			// Unlisted option (Rule 7 violation).
			_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"approve_transfer","confidence":0.99}}}`))
		}
	}))
	t.Cleanup(jevSrv.Close)

	root := t.TempDir()
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{
		Backends: []DeciderBackendConfig{
			{Name: "local-lappi", Kind: DeciderKindLappi, Model: "lappi-small", Socket: sockPath},
			{Name: "local-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "jev-local", Endpoint: jevSrv.URL + "/v1/systemone"},
		},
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
		t.Fatal(err)
	}
	ledger, err := openCampaignLedger(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	split, err := a.openSplitDecider(context.Background(), models, ledger, nil)
	if err != nil {
		t.Fatalf("openSplitDecider: %v", err)
	}
	if !split.hasBackends() {
		t.Fatal("expected split decider to report active backends for lappi + jev")
	}

	// 1. Lappi answers directly with calibration preserved.
	ra, err := split.done.Route(context.Background(), decide.Question{
		Task:    "jarvis.discovery.step_done",
		Prompt:  "Did it finish?",
		Context: []byte(`{"task":"check balance"}`),
		Slots:   []decide.Slot{{Name: "step_done", Options: []string{"done", "continue"}}},
	})
	if err != nil {
		t.Fatalf("Route(lappi): %v", err)
	}
	rd := ra.Slots["step_done"]
	if rd.Reading != decide.Answered || rd.Value != "done" || rd.Lappi == nil || rd.Lappi.Score != 0.91 || len(rd.Lappi.ConformalSet) != 1 || rd.Lappi.ConformalSet[0] != "done" {
		t.Fatalf("lappi reading = %+v, want answered=done with LappiCalib", rd)
	}
	if ra.SlotBackend["step_done"] != "local-lappi:lappi-small" {
		t.Fatalf("lappi backend name = %q", ra.SlotBackend["step_done"])
	}

	// 2. When lappi abstains, router falls back cleanly to jev with JevCalib intact.
	lappiMode.Store(1)
	ra, err = split.risk.Route(context.Background(), decide.Question{
		Task:    "jarvis.discovery.risk",
		Prompt:  "Is this risky?",
		Context: []byte(`{"task":"check balance"}`),
		Slots:   []decide.Slot{{Name: "risk", Options: []string{"safe", "risky"}}},
	})
	if err != nil {
		t.Fatalf("Route(jev fallback): %v", err)
	}
	rd = ra.Slots["risk"]
	if rd.Reading != decide.Answered || rd.Value != "risky" || rd.Jev == nil || rd.Jev.Probability != 0.87 {
		t.Fatalf("jev fallback reading = %+v, want answered=risky with JevCalib", rd)
	}
	if ra.SlotBackend["risk"] != "local-jev:jev-local" {
		t.Fatalf("jev backend name = %q", ra.SlotBackend["risk"])
	}

	// 3. End-to-end split.ask records backend name in audit and enforces Rule 7.
	v := split.ask(context.Background(), "check balance", []splitQuestion{{Kind: decisionRisk, Prompt: "Is this risky?"}})[0]
	if !v.is("risky") || v.Audit.Backend != "local-jev:jev-local" {
		t.Fatalf("split.ask jev verdict = %+v", v)
	}
	lappiMode.Store(2)
	jevMode.Store(1)
	v = split.ask(context.Background(), "check balance", []splitQuestion{{Kind: decisionRisk, Prompt: "Is this risky?"}})[0]
	if v.Decided || !v.Audit.Fallback {
		t.Fatalf("Rule 7 violated: unlisted answer accepted: %+v", v)
	}
}

func TestSplitDeciderHonorsConfiguredTimeoutMS(t *testing.T) {
	root := t.TempDir()
	profile := DefaultModelProfile()
	profile.Decider.TimeoutMS = 60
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
	if models.Timeout != 60*time.Millisecond {
		t.Fatalf("models.Timeout = %v, want 60ms", models.Timeout)
	}

	slow := decide.NewRouter(funcDecideBackend{name: "slow", fn: func(ctx context.Context, _ decide.Question) (decide.Answer, error) {
		select {
		case <-time.After(500 * time.Millisecond):
			return decide.Answer{Slots: map[string]decide.SlotReading{"risk": {Reading: decide.Answered, Value: "safe"}}}, nil
		case <-ctx.Done():
			return decide.Answer{}, ctx.Err()
		}
	}})
	split := newSplitDecider(nil, slow)
	split.timeout = models.Timeout

	start := time.Now()
	v := split.ask(context.Background(), "task", []splitQuestion{{Kind: decisionRisk, Prompt: "risk?"}})[0]
	elapsed := time.Since(start)
	if v.Decided || v.Audit.Reading != string(decide.Unavailable) {
		t.Fatalf("slow verdict = %+v, want unavailable fallback", v)
	}
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("ask took %v, expected timeout near 60ms", elapsed)
	}

	// Unset TimeoutMS gives higher default when planner target serves as decider.
	profile2 := DefaultModelProfile()
	profile2.Decider = DeciderConfig{Backends: []DeciderBackendConfig{
		{Name: "small-decider", Kind: DeciderKindLLM, Provider: ProviderGemini, Model: "gemini-2.5-flash"},
	}}
	a2, err := New(context.Background(), Config{Root: t.TempDir(), ModelProfile: &profile2})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	p2, err := a2.planner(DiscoveryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dedicated, err := a2.splitDeciderFor(DiscoveryRequest{}, p2)
	if err != nil {
		t.Fatal(err)
	}
	if dedicated.Timeout != defaultSplitDeciderTimeout {
		t.Fatalf("dedicated timeout = %v, want %v", dedicated.Timeout, defaultSplitDeciderTimeout)
	}
	overrideReq := DiscoveryRequest{Provider: "ollama:planner", BaseURL: "http://127.0.0.1:9/v1"}
	pOverride, err := a2.planner(overrideReq)
	if err != nil {
		t.Fatal(err)
	}
	overridden, err := a2.splitDeciderFor(overrideReq, pOverride)
	if err != nil {
		t.Fatal(err)
	}
	if overridden.Timeout != plannerSplitDeciderTimeout {
		t.Fatalf("planner-as-decider timeout = %v, want %v", overridden.Timeout, plannerSplitDeciderTimeout)
	}
}

type capabilityDecideProvider struct {
	cap      llm.Capability
	hasCap   bool
	lastReq  llm.Request
	reply    string
	streamFn func(req llm.Request) string
}

func (p *capabilityDecideProvider) Name() string { return "test-provider" }
func (p *capabilityDecideProvider) Capability(model string) (llm.Capability, bool) {
	if !p.hasCap {
		return llm.Capability{}, false
	}
	c := p.cap
	c.Model = model
	return c, true
}
func (p *capabilityDecideProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.lastReq = req
	reply := p.reply
	if p.streamFn != nil {
		reply = p.streamFn(req)
	}
	return &settledStream{message: llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock{Text: reply}},
	}}, nil
}

func TestLLMDecideBackendReasoningBudgets(t *testing.T) {
	q := decide.Question{
		Task:    "jarvis.discovery.risk",
		Prompt:  "Is this risky?",
		Context: []byte(`{"task":"check balance"}`),
		Slots:   []decide.Slot{{Name: "risk", Options: []string{"safe", "risky"}}},
	}

	t.Run("suppresses_reasoning_when_none_supported", func(t *testing.T) {
		p := &capabilityDecideProvider{
			hasCap: true,
			cap: llm.Capability{
				SupportsReasoning: true,
				EffortLevels:      []string{"none", "low", "medium", "high"},
				MaxOutputTokens:   8192,
			},
			reply: `{"risk":"safe"}`,
		}
		b := &llmDecideBackend{name: "local", provider: p, model: "qwen3"}
		ans, err := b.Decide(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if p.lastReq.Effort != "none" || p.lastReq.MaxTokens != decideBackendMaxTokens {
			t.Fatalf("req Effort=%q MaxTokens=%d, want Effort=none MaxTokens=%d", p.lastReq.Effort, p.lastReq.MaxTokens, decideBackendMaxTokens)
		}
		if ans.Slots["risk"].Reading != decide.Answered || ans.Slots["risk"].Value != "safe" {
			t.Fatalf("ans = %+v", ans)
		}
	})

	t.Run("expands_max_tokens_when_reasoning_cannot_be_disabled", func(t *testing.T) {
		p := &capabilityDecideProvider{
			hasCap: true,
			cap: llm.Capability{
				SupportsReasoning: true,
				EffortLevels:      []string{"low", "medium", "high"},
				MaxOutputTokens:   4096,
			},
			streamFn: func(req llm.Request) string {
				if req.MaxTokens <= decideBackendMaxTokens {
					return `{"risk":` // truncated JSON when reasoning consumes 256 tokens
				}
				return `{"risk":"safe"}`
			},
		}
		b := &llmDecideBackend{name: "openai", provider: p, model: "o3-mini"}
		ans, err := b.Decide(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		wantTokens := decideBackendMaxTokens + decideReasoningHeadroom
		if p.lastReq.Effort != "" || p.lastReq.MaxTokens != wantTokens {
			t.Fatalf("req Effort=%q MaxTokens=%d, want Effort=\"\" MaxTokens=%d", p.lastReq.Effort, p.lastReq.MaxTokens, wantTokens)
		}
		if ans.Slots["risk"].Reading != decide.Answered || ans.Slots["risk"].Value != "safe" {
			t.Fatalf("ans = %+v, expected valid parsed JSON", ans)
		}
	})

	t.Run("non_reasoning_model_keeps_base_budget", func(t *testing.T) {
		p := &capabilityDecideProvider{
			hasCap: true,
			cap: llm.Capability{
				SupportsReasoning: false,
				MaxOutputTokens:   8192,
			},
			reply: `{"risk":"safe"}`,
		}
		b := &llmDecideBackend{name: "fast", provider: p, model: "small"}
		if _, err := b.Decide(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if p.lastReq.Effort != "" || p.lastReq.MaxTokens != decideBackendMaxTokens {
			t.Fatalf("req Effort=%q MaxTokens=%d, want Effort=\"\" MaxTokens=%d", p.lastReq.Effort, p.lastReq.MaxTokens, decideBackendMaxTokens)
		}
	})
}
