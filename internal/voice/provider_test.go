package voice

import (
	"context"
	"slices"
	"testing"
)

func TestLiveProviderRegistry(t *testing.T) {
	want := []string{LiveProviderGemini, LiveProviderOpenAI, LiveProviderQwen, LiveProviderFixture}
	if got := LiveProviders(); !slices.Equal(got, want) {
		t.Fatalf("LiveProviders() = %v, want %v", got, want)
	}

	for _, name := range want {
		spec, ok := LookupLiveProvider(name)
		if !ok {
			t.Fatalf("LookupLiveProvider(%q) = false", name)
		}
		if spec.Name != name {
			t.Errorf("spec.Name = %q, want %q", spec.Name, name)
		}
		if spec.NewSession == nil {
			t.Errorf("spec %q has nil NewSession", name)
		}
		if err := ValidateLiveModelForProvider(name, spec.DefaultModel); err != nil {
			t.Errorf("ValidateLiveModelForProvider(%q, %q) = %v", name, spec.DefaultModel, err)
		}
		if err := ValidateLiveEndpointForProvider(name, spec.DefaultEndpoint); err != nil {
			t.Errorf("ValidateLiveEndpointForProvider(%q, %q) = %v", name, spec.DefaultEndpoint, err)
		}
	}

	if _, ok := LookupLiveProvider("unknown"); ok {
		t.Fatal("unknown provider should not be found")
	}
	if _, err := NewLiveSession("unknown", LiveSessionConfig{}); err == nil {
		t.Fatal("NewLiveSession(unknown) should fail")
	}
}

func TestValidateLiveEndpointForProvider(t *testing.T) {
	cases := []struct {
		provider string
		endpoint string
		wantOK   bool
	}{
		{LiveProviderGemini, DefaultGeminiLiveEndpoint, true},
		{LiveProviderGemini, "ws://127.0.0.1:9000/live", true},
		{LiveProviderGemini, "ws://[::1]:9000/live", true},
		{LiveProviderGemini, DefaultOpenAIRealtimeEndpoint, false},

		{LiveProviderOpenAI, DefaultOpenAIRealtimeEndpoint, true},
		{LiveProviderOpenAI, "wss://api.openai.com:443/v1/realtime", true},
		{LiveProviderOpenAI, "ws://127.0.0.1:8080/v1/realtime", true},
		{LiveProviderOpenAI, "ws://[::1]:8080/v1/realtime", true},
		{LiveProviderOpenAI, "ws://api.openai.com/v1/realtime", false},
		{LiveProviderOpenAI, "wss://api.openai.com:8443/v1/realtime", false},
		{LiveProviderOpenAI, "wss://api.openai.com/v1/realtime?model=gpt-realtime-2.1", false},
		{LiveProviderOpenAI, "wss://user:pass@api.openai.com/v1/realtime", false},
		{LiveProviderOpenAI, "ws://localhost:8080/v1/realtime", false},
		{LiveProviderOpenAI, "ws://127.0.0.2:8080/v1/realtime", false},
		{LiveProviderOpenAI, DefaultGeminiLiveEndpoint, false},

		{LiveProviderQwen, DefaultQwenOmniEndpoint, true},
		{LiveProviderQwen, "wss://dashscope.aliyuncs.com/api-ws/v1/realtime", true},
		{LiveProviderQwen, "ws://127.0.0.1:9001/realtime", true},
		{LiveProviderQwen, "ws://[::1]:9001/realtime", true},
		{LiveProviderQwen, "ws://dashscope-intl.aliyuncs.com/api-ws/v1/realtime", false},
		{LiveProviderQwen, DefaultOpenAIRealtimeEndpoint, false},

		{LiveProviderFixture, "", true},
		{LiveProviderFixture, "ws://127.0.0.1:9000", false},

		{"unknown", "ws://127.0.0.1:9000", false},
	}

	for _, tc := range cases {
		err := ValidateLiveEndpointForProvider(tc.provider, tc.endpoint)
		if (err == nil) != tc.wantOK {
			t.Errorf("ValidateLiveEndpointForProvider(%q, %q) = %v, wantOK=%v", tc.provider, tc.endpoint, err, tc.wantOK)
		}
	}
}

func TestValidateLiveModelForProvider(t *testing.T) {
	cases := []struct {
		provider string
		model    string
		wantOK   bool
	}{
		{LiveProviderGemini, DefaultGeminiLiveModel, true},
		{LiveProviderGemini, "gemini-2.5-flash", true},
		{LiveProviderGemini, "../bad", false},
		{LiveProviderOpenAI, DefaultOpenAIRealtimeModel, true},
		{LiveProviderOpenAI, "models/gpt-realtime-2.1", false},
		{LiveProviderOpenAI, "", false},
		{LiveProviderQwen, DefaultQwenOmniModel, true},
		{LiveProviderQwen, "qwen3-omni-flash-realtime", true},
		{LiveProviderQwen, "bad model", false},
		{LiveProviderFixture, "", true},
		{LiveProviderFixture, "fixture", true},
		{LiveProviderFixture, "../bad", false},
	}
	for _, tc := range cases {
		err := ValidateLiveModelForProvider(tc.provider, tc.model)
		if (err == nil) != tc.wantOK {
			t.Errorf("ValidateLiveModelForProvider(%q, %q) = %v, wantOK=%v", tc.provider, tc.model, err, tc.wantOK)
		}
	}
}

func TestFixtureLiveSessionRoundTrip(t *testing.T) {
	s, err := NewLiveSession(LiveProviderFixture, LiveSessionConfig{})
	if err != nil {
		t.Fatalf("NewLiveSession(fixture): %v", err)
	}
	ctx := context.Background()
	if err := s.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if ev := <-s.Events(); ev.Kind != EventSetupComplete {
		t.Fatalf("first event = %+v, want setup_complete", ev)
	}
	if err := s.SendText(ctx, "hello fixture", true); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if ev := <-s.Events(); ev.Kind != EventOutputTranscript || ev.Text != "hello fixture" {
		t.Fatalf("second event = %+v, want output_transcript", ev)
	}
	if ev := <-s.Events(); ev.Kind != EventTurnComplete {
		t.Fatalf("third event = %+v, want turn_complete", ev)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
