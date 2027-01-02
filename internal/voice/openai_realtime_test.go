package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenAIRealtimeSessionRoundTrip(t *testing.T) {
	const apiKey = "sk-test-openai-realtime-secret-12345"

	var (
		mu             sync.Mutex
		gotAuth        string
		gotBeta        string
		gotModelQuery  string
		gotClientTypes []string
		gotAudioBytes  []byte
		gotSetup       map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("OpenAI-Beta")
		gotModelQuery = r.URL.Query().Get("model")
		mu.Unlock()

		ws, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer ws.Close()

		// Send session.created first, as OpenAI Realtime does.
		_ = ws.WriteText([]byte(`{"type":"session.created","session":{"id":"sess_openai_1"}}`))

		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]any
			if err := json.Unmarshal(data, &msg); err != nil {
				return
			}
			msgType, _ := msg["type"].(string)
			mu.Lock()
			gotClientTypes = append(gotClientTypes, msgType)
			mu.Unlock()

			switch msgType {
			case "session.update":
				mu.Lock()
				gotSetup = msg
				mu.Unlock()
				_ = ws.WriteText([]byte(`{"type":"session.updated","session":{"id":"sess_openai_1"}}`))
			case "input_audio_buffer.append":
				b64, _ := msg["audio"].(string)
				decoded, _ := base64.StdEncoding.DecodeString(b64)
				mu.Lock()
				gotAudioBytes = append(gotAudioBytes, decoded...)
				mu.Unlock()

				// Simulate full realtime turn: speech started (barge-in), input transcript,
				// output transcript, audio chunk, tool call, error with secret, and response.done with usage.
				_ = ws.WriteText([]byte(`{"type":"input_audio_buffer.speech_started"}`))
				_ = ws.WriteText([]byte(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"check balance"}`))
				_ = ws.WriteText([]byte(`{"type":"response.audio_transcript.delta","delta":"Your balance is $100."}`))
				outPCM := base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0x03, 0x04})
				_ = ws.WriteText([]byte(`{"type":"response.audio.delta","delta":"` + outPCM + `"}`))
				_ = ws.WriteText([]byte(`{"type":"response.function_call_arguments.done","call_id":"call_1","name":"jarvis.budget.get","arguments":"{}"}`))
				_ = ws.WriteText([]byte(`{"type":"error","error":{"type":"invalid_request","message":"bad token ` + apiKey + `"}}`))
				_ = ws.WriteText([]byte(`{"type":"response.done","response":{"status":"completed","usage":{"total_tokens":150,"input_tokens":100,"output_tokens":50,"input_token_details":{"text_tokens":20,"audio_tokens":80},"output_token_details":{"text_tokens":10,"audio_tokens":40}}}}`))
			}
		}
	}))
	defer srv.Close()

	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http")
	sess := NewOpenAIRealtimeSession(LiveSessionConfig{
		Endpoint:          endpoint,
		Model:             DefaultOpenAIRealtimeModel,
		APIKey:            apiKey,
		SystemInstruction: "Be concise.",
		VoiceName:         "alloy",
		Tools: []LiveToolDeclaration{{
			Name:        "jarvis.budget.get",
			Description: "Get budget",
			Parameters:  json.RawMessage(`{"type":"object"}`),
		}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := sess.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Send 100ms of 16 kHz mono PCM16LE (1600 samples = 3200 bytes).
	// OpenAI Realtime expects 24 kHz (2400 samples = 4800 bytes).
	pcm16k := make([]byte, 3200)
	if err := sess.SendAudio(ctx, pcm16k, 16000); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}

	var (
		gotSetupComplete bool
		gotInterrupted   bool
		gotInputText     string
		gotOutputText    string
		gotAudioChunk    []byte
		gotAudioMime     string
		gotToolCalls     []ToolCall
		gotUsage         *LiveUsage
		gotTurnComplete  bool
		gotErrorText     string
	)

	for !gotTurnComplete {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events channel closed before turn_complete")
			}
			switch ev.Kind {
			case EventSetupComplete:
				gotSetupComplete = true
			case EventInterrupted:
				gotInterrupted = true
			case EventInputTranscript:
				gotInputText = ev.Text
			case EventOutputTranscript:
				gotOutputText = ev.Text
			case EventAudioChunk:
				gotAudioChunk = ev.Audio
				gotAudioMime = ev.AudioMimeType
			case EventToolCall:
				gotToolCalls = ev.ToolCalls
			case EventUsageMetadata:
				gotUsage = ev.Usage
			case EventError:
				gotErrorText = ev.ErrorText
			case EventTurnComplete:
				gotTurnComplete = true
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for realtime events")
		}
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if gotAuth != "Bearer "+apiKey {
		t.Errorf("Authorization = %q, want Bearer key", gotAuth)
	}
	if gotBeta != "realtime=v1" {
		t.Errorf("OpenAI-Beta = %q, want realtime=v1", gotBeta)
	}
	if gotModelQuery != DefaultOpenAIRealtimeModel {
		t.Errorf("model query = %q, want %q", gotModelQuery, DefaultOpenAIRealtimeModel)
	}
	if gotSetup == nil {
		t.Fatal("server did not receive session.update")
	}
	if len(gotAudioBytes) != 4800 {
		t.Errorf("resampled 24kHz audio length = %d bytes, want 4800", len(gotAudioBytes))
	}
	if !gotSetupComplete || !gotInterrupted || !gotTurnComplete {
		t.Errorf("flags: setup=%v interrupted=%v turnComplete=%v", gotSetupComplete, gotInterrupted, gotTurnComplete)
	}
	if gotInputText != "check balance" {
		t.Errorf("input transcript = %q", gotInputText)
	}
	if gotOutputText != "Your balance is $100." {
		t.Errorf("output transcript = %q", gotOutputText)
	}
	if !bytes.Equal(gotAudioChunk, []byte{0x01, 0x02, 0x03, 0x04}) || gotAudioMime != "audio/pcm;rate=24000" {
		t.Errorf("audio chunk = %x (%q)", gotAudioChunk, gotAudioMime)
	}
	if len(gotToolCalls) != 1 || gotToolCalls[0].Name != "jarvis.budget.get" || gotToolCalls[0].ID != "call_1" {
		t.Errorf("tool calls = %+v", gotToolCalls)
	}
	if gotUsage == nil || gotUsage.PromptTokens != 100 || gotUsage.ResponseTokens != 50 || gotUsage.AudioInputTokens != 80 || gotUsage.AudioOutputTokens != 40 {
		t.Errorf("usage = %+v", gotUsage)
	}
	if gotErrorText == "" || strings.Contains(gotErrorText, apiKey) {
		t.Errorf("error text = %q, want scrubbed error without API key", gotErrorText)
	}
	if sess.ResumptionHandle() != "sess_openai_1" {
		t.Errorf("ResumptionHandle() = %q, want sess_openai_1", sess.ResumptionHandle())
	}
}

func TestQwenOmniSessionDialect(t *testing.T) {
	const apiKey = "sk-dashscope-test-secret-67890"

	var (
		mu             sync.Mutex
		gotAuth        string
		gotBeta        string
		gotModelQuery  string
		gotAudioBytes  []byte
		gotImageEvents int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotBeta = r.Header.Get("OpenAI-Beta")
		gotModelQuery = r.URL.Query().Get("model")
		mu.Unlock()

		ws, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer ws.Close()

		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]any
			if err := json.Unmarshal(data, &msg); err != nil {
				return
			}
			switch msg["type"] {
			case "session.update":
				_ = ws.WriteText([]byte(`{"type":"session.updated","session":{"id":"sess_qwen_1"}}`))
			case "input_audio_buffer.append":
				b64, _ := msg["audio"].(string)
				decoded, _ := base64.StdEncoding.DecodeString(b64)
				mu.Lock()
				gotAudioBytes = append(gotAudioBytes, decoded...)
				mu.Unlock()
			case "input_image_buffer.append":
				mu.Lock()
				gotImageEvents++
				mu.Unlock()
				_ = ws.WriteText([]byte(`{"type":"response.output_audio_transcript.delta","delta":"I see the login form."}`))
				_ = ws.WriteText([]byte(`{"type":"response.done","response":{"status":"completed","usage":{"total_tokens":30,"input_tokens":20,"output_tokens":10}}}`))
			}
		}
	}))
	defer srv.Close()

	now := time.Unix(1000, 0)
	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http")
	sess := NewQwenOmniSession(LiveSessionConfig{
		Endpoint: endpoint,
		APIKey:   apiKey,
		Now:      func() time.Time { return now },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := sess.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Send 100ms of 24 kHz PCM16LE (4800 bytes); Qwen Omni expects 16 kHz (3200 bytes).
	if err := sess.SendAudio(ctx, make([]byte, 4800), 24000); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	// Send two frames at the same timestamp; the second must be rate-limited by 1 fps cap.
	if err := sess.SendFrame(ctx, []byte("jpeg-1"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 1: %v", err)
	}
	if err := sess.SendFrame(ctx, []byte("jpeg-2"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 2: %v", err)
	}

	var gotText string
	var gotUsage *LiveUsage
	var done bool
	for !done {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("events closed unexpectedly")
			}
			switch ev.Kind {
			case EventOutputTranscript:
				gotText = ev.Text
			case EventUsageMetadata:
				gotUsage = ev.Usage
			case EventTurnComplete:
				done = true
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for qwen events")
		}
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer "+apiKey {
		t.Errorf("Authorization = %q, want Bearer key", gotAuth)
	}
	if gotBeta != "" {
		t.Errorf("OpenAI-Beta = %q, want empty for Qwen", gotBeta)
	}
	if gotModelQuery != DefaultQwenOmniModel {
		t.Errorf("model query = %q, want %q", gotModelQuery, DefaultQwenOmniModel)
	}
	if len(gotAudioBytes) != 3200 {
		t.Errorf("resampled 16kHz audio length = %d bytes, want 3200", len(gotAudioBytes))
	}
	if gotImageEvents != 1 {
		t.Errorf("image events = %d, want 1 (second frame capped)", gotImageEvents)
	}
	if gotText != "I see the login form." {
		t.Errorf("output transcript = %q", gotText)
	}
	if gotUsage == nil || gotUsage.TotalTokens != 30 {
		t.Errorf("usage = %+v, want total 30", gotUsage)
	}
}
