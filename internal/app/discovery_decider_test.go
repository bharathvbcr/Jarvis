package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// answerWith picks an option by question kind; an absent kind abstains.
func answerWith(name string, values map[decisionKind]string) *DeciderRouter {
	return NewDeciderRouter(&stubDeciderBackend{name: name, provider: name, model: name, fn: func(_ context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
		reading := DeciderSlotReading{Reading: DeciderAbstained}
		if v, ok := values[decisionKind(q.slotName())]; ok {
			reading = DeciderSlotReading{Reading: DeciderAnswered, Value: v}
		}
		return DeciderBackendResult{Reading: reading}, nil
	}})
}

func TestSplitDeciderRunsConcurrentlyAndPreservesOrder(t *testing.T) {
	// Every question waits for all four: a sequential decider would time out.
	var arrived sync.WaitGroup
	arrived.Add(4)
	release := make(chan struct{})
	go func() { arrived.Wait(); close(release) }()
	backend := func(name string, values map[string]string) *DeciderRouter {
		return NewDeciderRouter(&stubDeciderBackend{name: name, provider: name, model: name, fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			arrived.Done()
			select {
			case <-release:
			case <-ctx.Done():
				return DeciderBackendResult{}, ctx.Err()
			}
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: values[q.Prompt]}}, nil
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
	broken := NewDeciderRouter(&stubDeciderBackend{name: "risk", provider: "risk", model: "risk", fn: func(context.Context, DeciderQuestion) (DeciderBackendResult, error) {
		return DeciderBackendResult{}, errors.New("risk model 503")
	}})
	split := newSplitDecider(answerWith("done", map[decisionKind]string{decisionStepDone: "done"}), broken)
	answers := split.ask(context.Background(), "task", []splitQuestion{
		{Kind: decisionRisk, Prompt: "check risk"},
		{Kind: decisionStepDone, Prompt: "check done"},
	})
	if answers[0].Decided || !answers[0].Audit.Fallback || answers[0].Audit.Reading != string(DeciderUnavailable) {
		t.Fatalf("failed question = %+v, want an undecided fallback", answers[0])
	}
	if !answers[1].is("done") {
		t.Fatalf("successful answer lost: %+v", answers[1])
	}
}

func TestSplitDeciderBoundsASilentBackend(t *testing.T) {
	silent := NewDeciderRouter(&stubDeciderBackend{name: "slow", provider: "slow", model: "slow", fn: func(ctx context.Context, _ DeciderQuestion) (DeciderBackendResult, error) {
		<-ctx.Done()
		return DeciderBackendResult{}, ctx.Err()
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

func TestSplitDeciderForPreservesLappiJevAndOverrides(t *testing.T) {
	root := t.TempDir()
	sockPath := filepath.Join(root, "lappi.sock")
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{
		Backends: []DeciderBackendConfig{
			{Name: "fast-lappi", Kind: DeciderKindLappi, Model: "lappi-small", Socket: sockPath},
			{Name: "fast-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "qwen2.5-vl", Endpoint: "http://127.0.0.1:9999/v1/systemone"},
			{Name: "fallback-llm", Kind: DeciderKindLLM, Provider: ProviderGemini, Model: DiscoveryModel},
		},
		Shadow:        &DeciderBackendConfig{Name: "shadow-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "shadow-m", Endpoint: "http://127.0.0.1:9998/v1/systemone"},
		TimeoutMS:     1500,
		ShadowGraceMS: 120,
	}
	a, err := New(context.Background(), Config{Root: root, ModelProfile: &profile})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// 1. Default live request keeps full [lappi, jev, llm] chain and shadow.
	planner, err := a.planner(DiscoveryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	models, err := a.splitDeciderFor(DiscoveryRequest{}, planner)
	if err != nil {
		t.Fatalf("splitDeciderFor: %v", err)
	}
	if got := describeDeciders(models.Done); got != "lappi:lappi-small, local:qwen2.5-vl, gemini:"+DiscoveryModel {
		t.Fatalf("done = %q, want full lappi+jev+llm chain", got)
	}
	if models.Shadow == nil || models.Shadow.Name != "shadow-jev" || models.ShadowGraceMS != 120 || models.TimeoutMS != 1500 {
		t.Fatalf("shadow/timeouts = %+v", models)
	}

	// 2. --provider / --base-url retargets remote backends while preserving local Lappi
	// and dropping remote shadow so screen data does not leave the chosen host.
	retargetReq := DiscoveryRequest{Provider: "ollama:planner", BaseURL: "http://127.0.0.1:9/v1"}
	retargetPlanner, err := a.planner(retargetReq)
	if err != nil {
		t.Fatal(err)
	}
	models, err = a.splitDeciderFor(retargetReq, retargetPlanner)
	if err != nil {
		t.Fatalf("splitDeciderFor(retarget): %v", err)
	}
	if got := describeDeciders(models.Done); got != "lappi:lappi-small, ollama:planner" {
		t.Fatalf("retargeted done = %q, want lappi + ollama:planner", got)
	}
	if models.Shadow != nil {
		t.Fatalf("remote shadow was not dropped on host retarget: %+v", models.Shadow)
	}

	// 3. done_model / risk_model cleanly find the chat LLM backend even when Lappi/Jev are first.
	overrideReq := DiscoveryRequest{DoneModel: "gemini-2.5-flash"}
	models, err = a.splitDeciderFor(overrideReq, planner)
	if err != nil {
		t.Fatalf("splitDeciderFor(done_model): %v", err)
	}
	if got := describeDeciders(models.Done); got != "gemini:gemini-2.5-flash" {
		t.Fatalf("done override = %q, want gemini:gemini-2.5-flash", got)
	}
	if got := describeDeciders(models.Risk); got != "lappi:lappi-small, local:qwen2.5-vl, gemini:"+DiscoveryModel {
		t.Fatalf("risk without override = %q", got)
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
	if s == nil || len(s.backends) != 1 || s.backends[0].Name() != "desk" || s.backends[0].Model() != "small" {
		t.Fatalf("opened %+v, want the local backend only", s)
	}
	models.Done, models.Risk = models.Done[:1], models.Risk[:1]
	if s, err = a.openSplitDecider(context.Background(), models, ledger, nil); err != nil || s != nil {
		t.Fatalf("a keyless decider was opened: %+v, %v", s, err)
	}
}

func TestSplitDeciderFastBackendFallbackScreenshotAndShadow(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\ndiscovery-screenshot")
	wantDataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	var jevSawImage atomic.Bool
	jevSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
			State     struct {
				Images []string `json:"images"`
			} `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.State.Images) == 1 && body.State.Images[0] == wantDataURI {
			jevSawImage.Store(true)
		}
		slot := "step_done"
		choice := "done"
		if _, ok := body.Questions["risk"]; ok {
			slot, choice = "risk", "safe"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"` + slot + `":{"choice":"` + choice + `","confidence":0.95}},"usage":{"input_tokens":30,"output_tokens":5}}`))
	}))
	defer jevSrv.Close()

	// Slow shadow server that blocks until client cancels after ShadowGraceMS.
	var shadowCanceled atomic.Bool
	shadowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			shadowCanceled.Store(true)
		case <-time.After(5 * time.Second):
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"choice":"continue","confidence":0.5}}}`))
		}
	}))
	defer shadowSrv.Close()

	root := t.TempDir()
	// Absent Lappi socket forces fallback to Jev through DeciderRouter.
	absentSock := filepath.Join(root, "absent.sock")
	profile := DefaultModelProfile()
	profile.Decider = DeciderConfig{
		Backends: []DeciderBackendConfig{
			{Name: "missing-lappi", Kind: DeciderKindLappi, Model: "lappi-small", Socket: absentSock},
			{Name: "local-jev", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "qwen2.5-vl", Endpoint: jevSrv.URL + "/v1/systemone"},
		},
		Shadow:        &DeciderBackendConfig{Name: "slow-shadow", Kind: DeciderKindJev, Provider: ProviderLocal, Model: "shadow-m", Endpoint: shadowSrv.URL + "/v1/systemone"},
		ShadowGraceMS: 50,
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
	if split == nil || len(split.backends) != 2 {
		t.Fatalf("opened backends = %d, want 2 (lappi + jev)", len(split.backends))
	}

	obs := computer.Observation{
		Surface:    computer.OSWindowSurface(computer.Window{Title: "Bank"}),
		Screenshot: &computer.Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString(pngBytes)},
	}
	start := time.Now()
	verdicts := split.ask(context.Background(), "press Search", []splitQuestion{
		{Kind: decisionStepDone, Prompt: "Did press finish?", Observation: &obs},
		{Kind: decisionRisk, Prompt: "Is it risky?", Observation: &obs},
	})
	elapsed := time.Since(start)
	if elapsed > 1*time.Second {
		t.Fatalf("slow shadow delayed discovery: elapsed=%v", elapsed)
	}
	if !verdicts[0].is("done") || verdicts[0].Audit.Backend != "local-jev" {
		t.Fatalf("step_done verdict = %+v, want done from local-jev", verdicts[0])
	}
	if !verdicts[1].is("safe") || verdicts[1].Audit.Backend != "local-jev" {
		t.Fatalf("risk verdict = %+v, want safe from local-jev", verdicts[1])
	}
	if !jevSawImage.Load() {
		t.Fatal("expected sanitized PNG screenshot to reach Jev backend")
	}
	if verdicts[0].Audit.Shadow == nil || verdicts[0].Audit.Shadow.Reading != DeciderUnavailable {
		t.Fatalf("shadow audit = %+v, want unavailable/deadline", verdicts[0].Audit.Shadow)
	}
	if usage := split.usage(); usage.InputTokens != 60 || usage.OutputTokens != 10 {
		t.Fatalf("DeciderUsage = %+v, want 60/10", usage)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for !shadowCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !shadowCanceled.Load() {
		t.Fatal("expected slow shadow request context to be canceled after ShadowGraceMS")
	}
}

func TestModelSplitDeciderUsesConfiguredModelsAndOnlyListedAnswers(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\nllm-screenshot")
	replies := map[string]string{
		"done-model": "```json\n{\"step_done\":\"done\"}\n```",
		"risk-model": `{"risk":"approve it"}`,
	}
	var sawImage atomic.Bool
	provider := &fakeAssistProvider{streamFn: func(_ context.Context, req llm.Request) (llm.Stream, error) {
		if strings.Contains(req.Messages[0].Text(), "M-1001") {
			t.Error("sensitive value reached the decider")
		}
		for _, block := range req.Messages[0].Content {
			if img, ok := block.(llm.ImageBlock); ok && img.MediaType == "image/png" && bytes.Equal(img.Data, pngBytes) {
				sawImage.Store(true)
			}
		}
		return &staticStream{resp: llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: replies[req.Model]}}},
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 2},
		}}, nil
	}}
	clean := func(s string) string { return redactWatched(s, []string{"M-1001"}) }
	split := newSplitDecider(
		NewDeciderRouter(&llmDeciderBackend{name: "done", providerName: "llm", model: "done-model", provider: provider, clean: clean, jsonMode: true}),
		NewDeciderRouter(&llmDeciderBackend{name: "risk", providerName: "llm", model: "risk-model", provider: provider, clean: clean, jsonMode: true}),
	)
	obs := computer.Observation{
		Surface:    computer.OSWindowSurface(computer.Window{Title: "Bank"}),
		Screenshot: &computer.Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString(pngBytes)},
	}
	got := split.ask(context.Background(), "find M-1001", []splitQuestion{
		{Kind: decisionStepDone, Prompt: "done?", Observation: &obs},
		{Kind: decisionRisk, Prompt: "risk?", Observation: &obs},
	})
	if !got[0].is("done") || got[0].Audit.Backend != "done" {
		t.Fatalf("done = %+v", got[0])
	}
	if got[1].Decided || got[1].Audit.Reading != string(DeciderFailed) {
		t.Fatalf("an unlisted answer was accepted: %+v", got[1])
	}
	if !sawImage.Load() {
		t.Fatal("expected sanitized screenshot to be attached as llm.ImageBlock")
	}
	if u := split.usage(); u.InputTokens != 20 || u.OutputTokens != 4 {
		t.Fatalf("usage = %+v, want 20/4", u)
	}
	for _, text := range []string{"", "yes", "true", `{"risk":true}`, `["risky"]`, `{}`} {
		if r := parseJSONDeciderReply(text, "risk", []string{"safe", "risky"}); r.Reading == DeciderAnswered {
			t.Fatalf("reply %q read as an answer: %+v", text, r)
		}
	}
}
