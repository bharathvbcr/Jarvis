package voice

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubTranscriber struct {
	mu      sync.Mutex
	outputs []string
	calls   int
	closed  bool
}

func (s *stubTranscriber) Transcribe(_ context.Context, _ []byte, _ int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx < len(s.outputs) {
		return s.outputs[idx], nil
	}
	return "", nil
}

func (s *stubTranscriber) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func TestLocalLiveSessionSegmentsStreamIntoMultipleTurns(t *testing.T) {
	stt := &stubTranscriber{
		outputs: []string{
			"[Music] check member balance.",
			"click submit button.",
		},
	}

	var mu sync.Mutex
	var prompts []string
	session := NewLocalLiveSession(LocalLiveConfig{
		Transcriber:      stt,
		CloseTranscriber: true,
		TurnHandler: func(_ context.Context, input string) (LocalTurnResult, error) {
			mu.Lock()
			prompts = append(prompts, input)
			mu.Unlock()
			return LocalTurnResult{Text: "Reply: " + input}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := session.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Build a continuous PCM16LE stream containing two utterances separated by silence.
	var stream []byte
	stream = append(stream, synthSilence(TargetSampleRate, 200*time.Millisecond)...)
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 400*time.Millisecond, 0.3)...)
	stream = append(stream, synthSilence(TargetSampleRate, 800*time.Millisecond)...)
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 400*time.Millisecond, 0.3)...)
	stream = append(stream, synthSilence(TargetSampleRate, 800*time.Millisecond)...)

	for off := 0; off < len(stream); off += 3200 {
		end := min(off+3200, len(stream))
		if err := session.SendAudio(ctx, stream[off:end], TargetSampleRate); err != nil {
			t.Fatalf("SendAudio: %v", err)
		}
	}

	var events []LiveEvent
	turnsDone := 0
	for turnsDone < 2 {
		select {
		case ev, ok := <-session.Events():
			if !ok {
				t.Fatalf("events closed early after %d turns", turnsDone)
			}
			events = append(events, ev)
			if ev.Kind == EventTurnComplete {
				turnsDone++
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for 2 turns; got events=%+v", events)
		}
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !stt.closed {
		t.Error("expected CloseTranscriber to close transcriber")
	}

	var inputs, outputs []string
	var sawSetup bool
	for _, ev := range events {
		switch ev.Kind {
		case EventSetupComplete:
			sawSetup = true
		case EventInputTranscript:
			inputs = append(inputs, ev.Text)
		case EventOutputTranscript:
			outputs = append(outputs, ev.Text)
		}
	}
	if !sawSetup {
		t.Error("missing EventSetupComplete")
	}
	if len(inputs) != 2 || inputs[0] != "check member balance." || inputs[1] != "click submit button." {
		t.Fatalf("inputs = %q, want 2 cleaned transcripts", inputs)
	}
	if len(outputs) != 2 || outputs[0] != "Reply: check member balance." || outputs[1] != "Reply: click submit button." {
		t.Fatalf("outputs = %q, want 2 model replies", outputs)
	}
}

func TestLocalLiveSessionJoinsMidSentencePause(t *testing.T) {
	stt := &stubTranscriber{
		outputs: []string{
			"check the balance and",
			"open settings.",
		},
	}

	var prompts []string
	session := NewLocalLiveSession(LocalLiveConfig{
		Transcriber:  stt,
		EndpointWait: 2 * time.Second,
		TurnHandler: func(_ context.Context, input string) (LocalTurnResult, error) {
			prompts = append(prompts, input)
			return LocalTurnResult{Text: "Done."}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := session.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer session.Close()

	var stream []byte
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 350*time.Millisecond, 0.3)...)
	stream = append(stream, synthSilence(TargetSampleRate, 700*time.Millisecond)...)
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 350*time.Millisecond, 0.3)...)
	stream = append(stream, synthSilence(TargetSampleRate, 700*time.Millisecond)...)

	if err := session.SendAudio(ctx, stream, TargetSampleRate); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}

	for {
		select {
		case ev := <-session.Events():
			if ev.Kind == EventTurnComplete {
				if len(prompts) != 1 || prompts[0] != "check the balance and open settings." {
					t.Fatalf("prompts = %q, want single joined prompt", prompts)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for joined turn")
		}
	}
}

func TestLocalLiveSessionWithLiveRunnerPreservesBargeIn(t *testing.T) {
	session := NewLocalLiveSession(LocalLiveConfig{
		TurnHandler: func(_ context.Context, input string) (LocalTurnResult, error) {
			return LocalTurnResult{Text: "Use the submit button."}, nil
		},
		Scrubber: func(s string) string {
			return strings.ReplaceAll(s, "SECRET", "[redacted]")
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := session.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	var mu sync.Mutex
	var got []RunnerNotification
	doneCh := make(chan struct{})
	runner := NewLiveRunner(LiveRunnerConfig{
		Session: session,
		OnNotify: func(n RunnerNotification) {
			mu.Lock()
			got = append(got, n)
			mu.Unlock()
			if n.Kind == string(EventTurnComplete) {
				select {
				case <-doneCh:
				default:
					close(doneCh)
				}
			}
		},
	})

	runErr := make(chan error, 1)
	go func() {
		runErr <- runner.Run(ctx)
	}()

	if err := session.SendText(ctx, "where is SECRET button?", true); err != nil {
		t.Fatalf("SendText: %v", err)
	}

	select {
	case <-doneCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for LiveRunner turn completion")
	}
	runner.Stop()
	<-runErr

	mu.Lock()
	defer mu.Unlock()
	var sawInput, sawOutput bool
	for _, n := range got {
		if strings.Contains(n.Text, "SECRET") {
			t.Fatalf("scrubber did not redact notification: %+v", n)
		}
		if n.Kind == string(EventInputTranscript) && strings.Contains(n.Text, "[redacted]") {
			sawInput = true
		}
		if n.Kind == string(EventOutputTranscript) && n.Text == "Use the submit button." {
			sawOutput = true
		}
	}
	if !sawInput || !sawOutput {
		t.Fatalf("missing expected notifications: got=%+v", got)
	}
}
