package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Jarvis/internal/decide/local"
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
	if s, err = a.openSplitDecider(context.Background(), models, ledger, nil); err != nil {
		t.Fatalf("openSplitDecider(keyless): %v", err)
	}
	if s == nil || len(s.backends) != 0 {
		t.Fatalf("keyless decider opened LLM backends = %+v, want offline local risk fallback only", s)
	}
	verdicts := s.ask(context.Background(), "task", []splitQuestion{
		{Kind: decisionStepDone, Prompt: "done?"},
		{Kind: decisionRisk, Prompt: `Is "Usuń" risky?`, Facts: map[string]string{"target": "Usuń", "window": "Pliki"}},
	})
	if verdicts[0].Decided || verdicts[0].Audit.Reading != string(decide.NotAsked) {
		t.Fatalf("step_done without LLM = %+v, want not_asked", verdicts[0])
	}
	if !verdicts[1].is("risky") || verdicts[1].Audit.Backend != "local" {
		t.Fatalf("risk without LLM = %+v, want risky from local", verdicts[1])
	}
}

func TestSplitDeciderRiskFallsBackToLocalWhenRemoteFails(t *testing.T) {
	failing := funcDecideBackend{name: "remote-llm", fn: func(context.Context, decide.Question) (decide.Answer, error) {
		return decide.Answer{}, errors.New("remote unreachable")
	}}
	split := newSplitDecider(
		answerWith("done-fast", map[decisionKind]string{decisionStepDone: "done"}),
		decide.NewRouter(failing, local.New()),
	)
	questions := []splitQuestion{
		{Kind: decisionRisk, Prompt: `Is press of "Dеlеtе" risky?`, Facts: map[string]string{"target": "Dеlеtе", "window": "Files"}},
		{Kind: decisionRisk, Prompt: `Is press of "已删除" risky?`, Facts: map[string]string{"target": "已删除", "window": "文件"}},
		{Kind: decisionRisk, Prompt: `Is press of "Đồng ý" risky?`, Facts: map[string]string{"target": "Đồng ý", "window": "Bank"}},
		{Kind: decisionRisk, Prompt: `Is press of "Cancel" risky?`, Facts: map[string]string{"target": "Cancel", "window": "Ngân hàng điện tử"}},
	}
	got := split.ask(context.Background(), "task", questions)
	want := []string{"risky", "safe", "risky", "safe"}
	for i, w := range want {
		if !got[i].is(w) || got[i].Audit.Backend != "local" {
			t.Fatalf("verdict[%d] = %+v, want %q from local", i, got[i], w)
		}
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
