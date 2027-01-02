package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestRecordLiveUsageMetersAudioAndVideoTokensInLedger(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	ledger, err := openCampaignLedger(ctx, root)
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}

	usage := LiveMediaUsage{
		TextInputTokens:   10,
		TextOutputTokens:  20,
		AudioInputTokens:  100,
		AudioOutputTokens: 50,
		VideoInputTokens:  40,
	}
	wantCharge := int64(10)*campaignLedgerPrices.Input +
		int64(20)*campaignLedgerPrices.Output +
		int64(100)*campaignLiveAudioInputRate +
		int64(50)*campaignLiveAudioOutputRate +
		int64(40)*campaignLiveVideoInputRate

	meter, err := newLiveMeter(ctx, ledger, llmrouter.Gemini, "gemini-2.5-flash-native-audio-preview")
	if err != nil {
		t.Fatalf("newLiveMeter: %v", err)
	}
	settled, err := meter.charge(ctx, usage)
	if err != nil {
		t.Fatalf("charge: %v", err)
	}
	if settled != wantCharge {
		t.Fatalf("settled = %d nano-USD, want %d", settled, wantCharge)
	}
	if err := meter.close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	report, err := InspectCampaignBudget(ctx, root)
	if err != nil {
		t.Fatalf("InspectCampaignBudget: %v", err)
	}
	if report.SpentNanoUSD != wantCharge {
		t.Fatalf("ledger SpentNanoUSD = %d, want %d", report.SpentNanoUSD, wantCharge)
	}
}

func TestVoiceAdmitEnforcesOpHumanOnlyBoundaries(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	// Human-only ops must always be refused for voice-triggered actions.
	humanOnlyOps := []string{
		"jarvis.catalog.promote",
		"jarvis.inputs.put",
		"jarvis.inputs.get",
		"jarvis.run.act",
		"jarvis.run.takeover",
		"jarvis.key.set",
		"jarvis.voice.start",
	}
	for _, op := range humanOnlyOps {
		refusal := a.AdmitVoiceOp(op, json.RawMessage(`{}`))
		if refusal == nil {
			t.Errorf("AdmitVoiceOp(%q) admitted, want refusal", op)
			continue
		}
		if refusal.Code != ErrAgentRefused {
			t.Errorf("AdmitVoiceOp(%q) code = %q, want %q", op, refusal.Code, ErrAgentRefused)
		}
	}

	// Unsafe run.control kind ("approve") must also be refused.
	if refusal := a.AdmitVoiceOp("jarvis.run.control", json.RawMessage(`{"run_id":"r1","control":{"kind":"approve"}}`)); refusal == nil || refusal.Code != ErrAgentRefused {
		t.Errorf("AdmitVoiceOp(approve control) = %+v, want E_AGENT_REFUSED", refusal)
	}

	// Read-only agent op is admitted.
	if refusal := a.AdmitVoiceOp("jarvis.budget.get", json.RawMessage(`{}`)); refusal != nil {
		t.Errorf("AdmitVoiceOp(jarvis.budget.get) refused: %+v", refusal)
	}
}

func TestTranscribeLocalScrubsCredentials(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	secretValue := "synthetic-gemini-secret-value-987654321"
	a.credentials.Set("gemini", credentials.NewSecret(secretValue, "test"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "my key is " + secretValue + " please check balance",
		})
	}))
	defer srv.Close()

	pcm := make([]byte, 320)
	text, err := a.TranscribeLocal(context.Background(), VoiceTranscribeRequest{
		PCMBase64:   base64.StdEncoding.EncodeToString(pcm),
		SampleRate:  16000,
		LoopbackURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("TranscribeLocal: %v", err)
	}
	if strings.Contains(text, secretValue) {
		t.Fatalf("transcript leaked credential: %q", text)
	}
	if !strings.Contains(text, "please check balance") {
		t.Fatalf("unexpected redacted transcript: %q", text)
	}
}

// fakeLive is a LiveSession that replays events and reports what it was sent.
type fakeLive struct {
	events  chan voice.LiveEvent
	connect func(context.Context) error
	once    sync.Once
	cfg     voice.GeminiLiveConfig
}

func newFakeLive(events ...voice.LiveEvent) *fakeLive {
	f := &fakeLive{events: make(chan voice.LiveEvent, 16)}
	for _, ev := range events {
		f.events <- ev
	}
	return f
}

func (f *fakeLive) Connect(ctx context.Context) error {
	if f.connect != nil {
		return f.connect(ctx)
	}
	return nil
}
func (f *fakeLive) SendAudio(context.Context, []byte, int) error                 { return nil }
func (f *fakeLive) SendFrame(context.Context, []byte, string) error              { return nil }
func (f *fakeLive) SendText(context.Context, string, bool) error                 { return nil }
func (f *fakeLive) SendToolResponse(context.Context, []voice.ToolResponse) error { return nil }
func (f *fakeLive) Events() <-chan voice.LiveEvent                               { return f.events }
func (f *fakeLive) ResumptionHandle() string                                     { return "" }
func (f *fakeLive) Close() error                                                 { f.once.Do(func() { close(f.events) }); return nil }

type quietSource struct{}

func (quietSource) NextChunk(ctx context.Context) ([]byte, int, error) {
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

func voiceApp(t *testing.T, live *fakeLive) *App {
	t.Helper()
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	a.credentials.Set("gemini", credentials.NewSecret("synthetic-gemini-secret-value-987654321", "test"))
	a.voice.newSession = func(cfg voice.GeminiLiveConfig) voice.LiveSession {
		if live == nil {
			t.Error("a session was opened")
			return newFakeLive()
		}
		live.cfg = cfg
		return live
	}
	return a
}

func committed(t *testing.T, a *App) int64 {
	t.Helper()
	ledger, err := openCampaignLedger(context.Background(), a.cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.CommittedNanoUSD()
}

func TestStartVoiceMetersAndEndsWithTheSession(t *testing.T) {
	a := voiceApp(t, newFakeLive(
		voice.LiveEvent{Kind: voice.EventOutputTranscript, Text: "key synthetic-gemini-secret-value-987654321 ok"},
		voice.LiveEvent{Kind: voice.EventUsageMetadata, Usage: &voice.LiveUsage{PromptTokens: 100, ResponseTokens: 10, TotalTokens: 115, AudioInputTokens: 40}},
		voice.LiveEvent{Kind: voice.EventClosed},
	))
	var mu sync.Mutex
	var texts []string
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}, Notify: func(n voice.RunnerNotification) {
		mu.Lock()
		texts = append(texts, n.Text)
		mu.Unlock()
	}}); err != nil {
		t.Fatal(err)
	}
	<-a.VoiceDone()
	st := a.VoiceStatus()
	// 60 unattributed input tokens and 5 reasoning tokens go at the audio rate.
	want := 100*campaignLiveAudioInputRate + 15*campaignLiveAudioOutputRate
	if st.Active || st.LastError != "" || st.MeteredNanoUSD != want {
		t.Fatalf("status = %+v, want ended with %d metered", st, want)
	}
	if got := committed(t, a); got != want {
		t.Fatalf("ledger committed %d, want %d: the hold must be released once usage is reported", got, want)
	}
	if joined := strings.Join(texts, " "); strings.Contains(joined, "987654321") || strings.Contains(st.LastTranscript, "987654321") {
		t.Fatalf("credential leaked: %q", joined)
	}
}

func TestStartVoiceKeepsTheHoldForUnreportedUsage(t *testing.T) {
	a := voiceApp(t, newFakeLive(
		voice.LiveEvent{Kind: voice.EventOutputTranscript, Text: "hello"},
		voice.LiveEvent{Kind: voice.EventClosed},
	))
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}}); err != nil {
		t.Fatal(err)
	}
	<-a.VoiceDone()
	if got := committed(t, a); got != liveHoldNanoUSD {
		t.Fatalf("ledger committed %d, want the retained hold %d", got, liveHoldNanoUSD)
	}
}

func TestStartVoiceStopsWhenTheCampaignCapIsReached(t *testing.T) {
	live := newFakeLive(voice.LiveEvent{Kind: voice.EventUsageMetadata, Usage: &voice.LiveUsage{
		AudioOutputTokens: int(campaignLedgerSoftCap / campaignLiveAudioOutputRate)}})
	a := voiceApp(t, live)
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}}); err != nil {
		t.Fatal(err)
	}
	<-a.VoiceDone() // the event queue stays open, so only the refusal can end it
	if st := a.VoiceStatus(); st.Active || !strings.Contains(st.LastError, "budget") {
		t.Fatalf("status = %+v, want the session ended by the budget", st)
	}
	if got := committed(t, a); got < campaignLedgerSoftCap-campaignLiveAudioOutputRate {
		t.Fatalf("the charge that reached the cap was not recorded: %d", got)
	}

	// The spent campaign also refuses the next session before it connects.
	a.voice.newSession = func(voice.GeminiLiveConfig) voice.LiveSession {
		t.Error("connected with no budget left")
		return newFakeLive()
	}
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}}); err == nil {
		t.Fatal("started with no budget left")
	}
}

func TestStartVoiceRefusesBeforeConnecting(t *testing.T) {
	a := voiceApp(t, nil)
	for name, req := range map[string]VoiceStartRequest{
		"no audio":           {},
		"foreign endpoint":   {Audio: quietSource{}, Endpoint: "wss://example.com/live"},
		"plaintext endpoint": {Audio: quietSource{}, Endpoint: "ws://generativelanguage.googleapis.com/live"},
		"model":              {Audio: quietSource{}, Model: "../x"},
	} {
		if _, err := a.StartVoice(context.Background(), req); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	path := campaignLedgerPath(a.cfg.Root)
	if err := os.MkdirAll(path, 0o700); err != nil { // a directory is no ledger
		t.Fatal(err)
	}
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}}); err == nil || a.VoiceStatus().Active {
		t.Fatalf("started without a usable ledger: %v", err)
	}
}

func TestStopVoiceEndsAConnectInProgressAndASecondStartIsRefused(t *testing.T) {
	live := newFakeLive()
	entered := make(chan struct{})
	live.connect = func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	a := voiceApp(t, live)
	started := make(chan error, 1)
	go func() {
		_, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}})
		started <- err
	}()
	<-entered
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{Audio: quietSource{}}); err == nil {
		t.Fatal("a second session started")
	}
	if st := a.StopVoice(); st.Active {
		t.Fatalf("still active: %+v", st)
	}
	if err := <-started; err == nil {
		t.Fatal("StartVoice succeeded after StopVoice")
	}
	if got := committed(t, a); got != 0 {
		t.Fatalf("a session that never connected kept %d", got)
	}
}

func TestVoiceRPCCannotNameAProgramOrEndpoint(t *testing.T) {
	var tr VoiceTranscribeRequest
	var st VoiceStartRequest
	raw := []byte(`{"pcm_base64":"AAA=","worker_cmd":"/bin/sh","worker_args":["-c","id"],"WorkerCmd":"/bin/sh","endpoint":"ws://127.0.0.1:1","Endpoint":"ws://127.0.0.1:1"}`)
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if tr.WorkerCmd != "" || tr.WorkerArgs != nil || st.Endpoint != "" {
		t.Fatalf("RPC set local-only fields: %+v %+v", tr, st)
	}
}

func TestTranscribeLocalRefusesBadInput(t *testing.T) {
	a := voiceApp(t, nil)
	good := base64.StdEncoding.EncodeToString(make([]byte, 320))
	for name, req := range map[string]VoiceTranscribeRequest{
		"both backends": {PCMBase64: good, LoopbackURL: "http://127.0.0.1:1", WorkerCmd: "/bin/true"},
		"no backend":    {PCMBase64: good},
		"rate":          {PCMBase64: good, SampleRate: 1, LoopbackURL: "http://127.0.0.1:1"},
		"odd length":    {PCMBase64: "AAAA", LoopbackURL: "http://127.0.0.1:1"},
		"too large":     {PCMBase64: strings.Repeat("A", 24<<20), LoopbackURL: "http://127.0.0.1:1"},
	} {
		if _, err := a.TranscribeLocal(context.Background(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNormalizeLiveProviderAndMCPSchemaAcceptLocal(t *testing.T) {
	for _, want := range []string{"gemini", "local", "fixture"} {
		got, err := normalizeLiveProvider(want, true)
		if err != nil || got != want {
			t.Fatalf("normalizeLiveProvider(%q, true) = %q, %v; want %q", want, got, err, want)
		}
	}
	got, err := normalizeLiveProvider("", true)
	if err != nil || got != "gemini" {
		t.Fatalf("normalizeLiveProvider(\"\", true) = %q, %v; want gemini", got, err)
	}
	if _, err := normalizeLiveProvider("unknown", true); err == nil {
		t.Fatal("expected error for unknown live_provider")
	}

	def, ok := mcpToolDefs["jarvis.session.open"]
	if !ok {
		t.Fatal("jarvis.session.open missing from mcpToolDefs")
	}
	if !strings.Contains(def.schema, `"enum":["gemini","local","fixture"]`) {
		t.Fatalf("jarvis.session.open schema does not allow local: %s", def.schema)
	}
}

func TestStartVoiceLocalSucceedsWithoutGeminiKeyAndMetersActualProvider(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"Click the submit button.\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	// Configure a priced non-Gemini llmrouter provider in the model profile without
	// any GEMINI_API_KEY present.
	p := DefaultModelProfile()
	p.Planner = PlannerConfig{
		Provider:         "openai-compatible:gpt-4.1",
		Endpoint:         srv.URL,
		InputUSDPerMTok:  2,
		OutputUSDPerMTok: 8,
	}
	if err := a.SetModelProfile(p); err != nil {
		t.Fatalf("SetModelProfile: %v", err)
	}

	doneCh := make(chan string, 1)
	errCh := make(chan string, 1)
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{
		LiveProvider: "local",
		Audio:        quietSource{},
		Notify: func(n voice.RunnerNotification) {
			if n.Kind == string(voice.EventTurnComplete) {
				select {
				case doneCh <- n.Text:
				default:
				}
			}
			if n.Kind == string(voice.EventError) {
				select {
				case errCh <- n.Text:
				default:
				}
			}
		},
	}); err != nil {
		t.Fatalf("StartVoice(local) without GEMINI_API_KEY failed: %v", err)
	}
	defer a.StopVoice()

	if err := a.sendVoiceText(context.Background(), a.VoiceDone(), "where is submit?"); err != nil {
		t.Fatalf("sendVoiceText: %v", err)
	}

	select {
	case reply := <-doneCh:
		if reply != "Click the submit button." {
			t.Fatalf("reply = %q, want %q", reply, "Click the submit button.")
		}
	case errText := <-errCh:
		t.Fatalf("local live voice error: %s (status=%+v)", errText, a.VoiceStatus())
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for local live voice turn (status=%+v)", a.VoiceStatus())
	}

	// Verify campaign ledger recorded the llmrouter turn spend (1000*2000 + 200*8000).
	wantCharge := int64(1000)*2000 + int64(200)*8000
	if got := committed(t, a); got != wantCharge {
		t.Fatalf("ledger committed = %d, want %d", got, wantCharge)
	}

	// Verify liveMeter itself also attributes reservations/settlements to its provider.
	ledger, err := openCampaignLedger(context.Background(), a.cfg.Root)
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}
	m, err := newLiveMeter(context.Background(), ledger, llmrouter.OpenAI, "gpt-4.1")
	if err != nil {
		t.Fatalf("newLiveMeter(openai): %v", err)
	}
	if m.provider != llmrouter.OpenAI {
		t.Fatalf("liveMeter.provider = %q, want %q", m.provider, llmrouter.OpenAI)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("ledger.Snapshot: %v", err)
	}
	foundOpenAI := false
	for _, att := range snap.InFlight {
		if att.Provider == llmrouter.OpenAI {
			foundOpenAI = true
		}
	}
	if !foundOpenAI {
		t.Fatalf("expected in-flight reservation attributed to %q, got %+v", llmrouter.OpenAI, snap.InFlight)
	}
	if err := m.close(context.Background()); err != nil {
		t.Fatalf("meter.close: %v", err)
	}
}

func TestStartVoiceLocalZeroCostLoopbackOllamaWithoutAnyAPIKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	// Mock local OpenAI-compatible Ollama server on 127.0.0.1.
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"Use the Member ID field.\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	doneCh := make(chan string, 1)
	if _, err := a.StartVoice(context.Background(), VoiceStartRequest{
		LiveProvider: "local",
		Provider:     "ollama",
		Model:        "qwen2.5:7b",
		BaseURL:      llmSrv.URL + "/v1",
		Audio:        quietSource{},
		Notify: func(n voice.RunnerNotification) {
			if n.Kind == string(voice.EventTurnComplete) {
				select {
				case doneCh <- n.Text:
				default:
				}
			}
		},
	}); err != nil {
		t.Fatalf("StartVoice(local/ollama): %v", err)
	}
	defer a.StopVoice()

	if err := a.sendVoiceText(context.Background(), a.VoiceDone(), "which field next?"); err != nil {
		t.Fatalf("sendVoiceText: %v", err)
	}

	select {
	case reply := <-doneCh:
		if reply != "Use the Member ID field." {
			t.Fatalf("reply = %q, want %q", reply, "Use the Member ID field.")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ollama local live reply")
	}
	if got := committed(t, a); got != 0 {
		t.Fatalf("local loopback ollama spent %d nano-USD, want 0", got)
	}
}
