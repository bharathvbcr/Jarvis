package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestNormalizeLiveProviderAndMCPSchema(t *testing.T) {
	for _, p := range []string{"gemini", "openai", "qwen", "fixture"} {
		got, err := normalizeLiveProvider(p, true)
		if err != nil || got != p {
			t.Errorf("normalizeLiveProvider(%q, true) = %q, %v", p, got, err)
		}
	}
	if got, err := normalizeLiveProvider("", true); err != nil || got != "gemini" {
		t.Errorf("normalizeLiveProvider(\"\", true) = %q, %v; want gemini", got, err)
	}
	if _, err := normalizeLiveProvider("unknown", true); err == nil {
		t.Error("normalizeLiveProvider(unknown, true) accepted unknown provider")
	}
	if _, err := normalizeLiveProvider("openai", false); err == nil {
		t.Error("normalizeLiveProvider(openai, false) accepted provider without voice_enabled")
	}

	// Verify jarvis.session.open MCP schema enum includes all 4 providers.
	var sessionOpenSchema json.RawMessage
	for _, tool := range MCPTools(AgentModeYolo) {
		if tool.Name == "jarvis.session.open" {
			sessionOpenSchema = tool.InputSchema
			break
		}
	}
	if len(sessionOpenSchema) == 0 {
		t.Fatal("jarvis.session.open missing from MCPTools")
	}
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(sessionOpenSchema, &schema); err != nil {
		t.Fatalf("unmarshal session.open schema: %v", err)
	}
	wantEnum := []string{"gemini", "openai", "qwen", "fixture"}
	if gotEnum := schema.Properties["live_provider"].Enum; !slices.Equal(gotEnum, wantEnum) {
		t.Fatalf("jarvis.session.open live_provider enum = %v, want %v", gotEnum, wantEnum)
	}
}

func TestVoiceCredentialForProviderHostIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DASHSCOPE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	// OpenAI: missing key rejected, canonical host accepted, loopback rejected without host-bound key.
	if _, err := a.voiceCredentialForProvider(voice.LiveProviderOpenAI, voice.DefaultOpenAIRealtimeEndpoint); err == nil {
		t.Fatal("openai accepted missing key")
	}
	a.credentials.Set(llmrouter.OpenAI, credentials.NewSecret("sk-openai-test-key-0123456789", "test"))
	if s, err := a.voiceCredentialForProvider(voice.LiveProviderOpenAI, voice.DefaultOpenAIRealtimeEndpoint); err != nil || !s.Present() {
		t.Fatalf("openai canonical host: %v", err)
	}
	if _, err := a.voiceCredentialForProvider(voice.LiveProviderOpenAI, "ws://127.0.0.1:9999/v1/realtime"); err == nil {
		t.Fatal("openai key leaked to loopback host")
	}

	// Qwen: DASHSCOPE_API_KEY accepted only on DashScope host, never on loopback.
	t.Setenv("DASHSCOPE_API_KEY", "sk-dashscope-test-key-0123456789")
	if s, err := a.voiceCredentialForProvider(voice.LiveProviderQwen, voice.DefaultQwenOmniEndpoint); err != nil || !s.Present() {
		t.Fatalf("qwen dashscope host: %v", err)
	}
	if _, err := a.voiceCredentialForProvider(voice.LiveProviderQwen, "ws://127.0.0.1:9998/realtime"); err == nil {
		t.Fatal("DASHSCOPE_API_KEY leaked to loopback host")
	}
	// Explicit host-bound key for loopback Qwen relay is accepted.
	if _, err := llmrouter.SetKey(a.credentials, llmrouter.OpenAICompat, "http://127.0.0.1:9998", "sk-loopback-qwen-0123456789"); err != nil {
		t.Fatalf("SetKey loopback qwen: %v", err)
	}
	if s, err := a.voiceCredentialForProvider(voice.LiveProviderQwen, "ws://127.0.0.1:9998/realtime"); err != nil || !s.Present() {
		t.Fatalf("qwen loopback with host-bound key: %v", err)
	}
}

func TestLiveMeterRecordsActiveProviderAndRates(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ledger, err := openCampaignLedger(ctx, root)
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}

	meter, err := newLiveMeterForProvider(ctx, ledger, voice.LiveProviderOpenAI, voice.DefaultOpenAIRealtimeModel)
	if err != nil {
		t.Fatalf("newLiveMeterForProvider: %v", err)
	}

	// Verify the in-flight reservation recorded Provider: "openai", not "gemini".
	snap, err := ledger.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.InFlight) != 1 || snap.InFlight[0].Provider != voice.LiveProviderOpenAI {
		t.Fatalf("InFlight = %+v, want provider %q", snap.InFlight, voice.LiveProviderOpenAI)
	}

	usage := LiveMediaUsage{
		TextInputTokens:   10,
		TextOutputTokens:  20,
		AudioInputTokens:  30,
		AudioOutputTokens: 40,
	}
	wantCharge, err := ComputeLiveMediaChargeForProviderNanoUSD(voice.LiveProviderOpenAI, usage)
	if err != nil {
		t.Fatalf("ComputeLiveMediaChargeForProviderNanoUSD: %v", err)
	}
	gotCharge, err := meter.charge(ctx, usage)
	if err != nil {
		t.Fatalf("meter.charge: %v", err)
	}
	if gotCharge != wantCharge {
		t.Fatalf("charge = %d, want %d", gotCharge, wantCharge)
	}
	if err := meter.close(ctx); err != nil {
		t.Fatalf("meter.close: %v", err)
	}
}

func synthSpeechPCM(sampleRate int, d time.Duration, amp float64) []byte {
	n := int(int64(sampleRate) * int64(d) / int64(time.Second))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		env := 0.25 + 0.75*math.Abs(math.Sin(2*math.Pi*4.0*t))
		sample := amp * env * math.Sin(2*math.Pi*300.0*t)
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(int16(math.Round(sample*32767.0))))
	}
	return buf
}

func TestTranscribeStreamEmitsMultipleUtterancesBeforeEOF(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer a.Close()

	secretValue := "synthetic-stream-secret-987654321"
	a.credentials.Set("gemini", credentials.NewSecret(secretValue, "test"))

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "[MUSIC] check balance with " + secretValue})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "open settings (laughter)"})
	}))
	defer srv.Close()

	pr, pw := io.Pipe()
	gotCh := make(chan VoiceTranscribeResult, 4)
	errCh := make(chan error, 1)

	go func() {
		errCh <- a.TranscribeStream(context.Background(), VoiceTranscribeStreamRequest{
			Audio:       pr,
			SampleRate:  16000,
			LoopbackURL: srv.URL,
			VADConfig: voice.EnergyVADConfig{
				HangoverDuration: 200 * time.Millisecond,
				PreRollDuration:  100 * time.Millisecond,
			},
			OnTranscript: func(res VoiceTranscribeResult) error {
				gotCh <- res
				return nil
			},
		})
	}()

	// Write first utterance + silence gap, keeping pipe open (no EOF yet).
	speech := synthSpeechPCM(16000, 350*time.Millisecond, 0.25)
	silence := make([]byte, 16000*2*350/1000)
	if _, err := pw.Write(append(append([]byte{}, speech...), silence...)); err != nil {
		t.Fatalf("write utterance 1: %v", err)
	}

	// First transcript must arrive BEFORE EOF.
	select {
	case res := <-gotCh:
		if strings.Contains(res.Text, secretValue) || strings.Contains(res.Text, "[MUSIC]") {
			t.Fatalf("first transcript not cleaned/scrubbed: %q", res.Text)
		}
		if !strings.Contains(res.Text, "check balance") {
			t.Fatalf("unexpected first transcript: %q", res.Text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first transcript before EOF")
	}

	// Write second utterance + silence gap, then close pipe.
	if _, err := pw.Write(append(append([]byte{}, speech...), silence...)); err != nil {
		t.Fatalf("write utterance 2: %v", err)
	}
	_ = pw.Close()

	select {
	case res := <-gotCh:
		if res.Text != "open settings" {
			t.Fatalf("second transcript = %q, want %q", res.Text, "open settings")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second transcript")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("TranscribeStream: %v", err)
	}
}
