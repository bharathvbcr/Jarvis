package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	liveProviderGemini = "gemini"
	// liveProviderLocal segments audio locally with EnergyVAD, transcribes via
	// local STT, and routes text turns through llmrouter.
	liveProviderLocal = "local"
	// liveProviderFixture answers offline, with silence for speech. It needs no
	// key and spends nothing.
	liveProviderFixture = "fixture"

	liveOutputRateHz = 24000
	// sessionAudioChunk is about 100 ms of 16 kHz speech, the size live models
	// expect, so a long clip does not go out as one message.
	sessionAudioChunk = 3200
	// maxVoiceControls and maxVoicePrompt bound the text one turn sends.
	maxVoiceControls = 60
	maxVoicePrompt   = 8 << 10
)

const sessionVoiceInstruction = "You guide a person through a desktop application. Each request lists the controls on the screen. Say in one or two short sentences which control to use next. You cannot operate the application, change the mode or approve anything; tell the person to do it."

func normalizeLiveProvider(name string, enabled bool) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	switch {
	case !enabled && name != "":
		return "", fmt.Errorf("live provider %q requires voice_enabled", name)
	case !enabled:
		return "", nil
	case name == "":
		return liveProviderGemini, nil
	case name == liveProviderGemini || name == liveProviderLocal || name == liveProviderFixture:
		return name, nil
	}
	return "", fmt.Errorf("live provider must be %s, %s or %s", liveProviderGemini, liveProviderLocal, liveProviderFixture)
}

type sessionAudio struct {
	pcm  []byte
	rate int
}

// sessionAudioSource gives the live session the audio of voice steps, a chunk
// at a time. Only the runner's audio pump calls it.
type sessionAudioSource struct {
	in   <-chan sessionAudio
	rest sessionAudio
}

func (s *sessionAudioSource) NextChunk(ctx context.Context) ([]byte, int, error) {
	if len(s.rest.pcm) == 0 {
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case s.rest = <-s.in:
		}
	}
	n := min(len(s.rest.pcm), sessionAudioChunk)
	chunk := s.rest.pcm[:n]
	s.rest.pcm = s.rest.pcm[n:]
	return chunk, s.rest.rate, nil
}

// startVoice opens the App's one live voice session for this session. Voice is
// billed to the campaign ledger by StartVoice and never drives the desktop.
func (s *interactiveSession) startVoice(ctx context.Context) error {
	audio := make(chan sessionAudio, 4)
	req := VoiceStartRequest{Audio: &sessionAudioSource{in: audio}, Notify: s.onVoice, SystemInstruction: sessionVoiceInstruction}
	switch s.liveProvider {
	case liveProviderFixture:
		req.offline = newFixtureLive()
	case liveProviderLocal:
		req.LiveProvider = liveProviderLocal
	}
	if _, err := s.app.StartVoice(ctx, req); err != nil {
		return err
	}
	s.voiceDone = s.app.VoiceDone()
	s.mu.Lock()
	s.audio = audio
	s.mu.Unlock()
	return nil
}

// stopVoice ends the live session this one started, and no later one.
func (s *interactiveSession) stopVoice() {
	if s.voiceDone != nil && s.app.VoiceDone() == s.voiceDone {
		s.app.StopVoice()
	}
}

func (s *interactiveSession) voiceStep(ctx context.Context, req SessionStepRequest) (SessionStepResult, error) {
	if s.liveProvider == "" {
		return SessionStepResult{}, errors.New("voice is off for this session; open one with voice_enabled")
	}
	if strings.TrimSpace(req.Prompt) == "" && req.AudioPCM16B64 == "" {
		return SessionStepResult{}, errors.New("voice needs prompt or audio_pcm16_base64")
	}
	if len(req.Prompt) > maxVoicePrompt {
		return SessionStepResult{}, fmt.Errorf("prompt is longer than %d bytes", maxVoicePrompt)
	}
	clip, err := decodeSessionAudio(req.AudioPCM16B64, req.SampleRateHz)
	if err != nil {
		return SessionStepResult{}, err
	}
	return s.do(ctx, "voice", req.Epoch, nil, func(ctx context.Context) (string, error) {
		return "sent; the answer arrives as events", s.speak(ctx, req.Prompt, clip)
	})
}

// speak sends one turn. A prompt goes with the names of the controls on the
// screen, cleaned of watched values; pixels and field values are never sent.
func (s *interactiveSession) speak(ctx context.Context, prompt string, clip sessionAudio) error {
	select {
	case <-s.voiceDone:
		return errors.New("the live voice session has ended; open another session to use voice")
	default:
	}
	if len(clip.pcm) > 0 {
		s.mu.Lock()
		if s.stream != nil && EncodeFrame(s.stream, SessionStreamFrame{Type: FrameTypePCM16Audio, Audio: &PCM16AudioFrame{
			Direction: AudioDirectionInput, SampleRateHz: uint32(clip.rate), Channels: 1, Epoch: s.epoch, Data: clip.pcm,
		}}) != nil {
			s.stream = nil
		}
		audio := s.audio
		s.mu.Unlock()
		select {
		case audio <- clip:
		default:
			return errors.New("earlier audio is still being sent")
		}
	}
	if strings.TrimSpace(prompt) != "" {
		o, err := s.exec.observe(ctx)
		if err != nil {
			return fmt.Errorf("voice needs the screen: %w", err)
		}
		if err := s.app.sendVoiceText(ctx, s.voiceDone, s.clean(prompt)+"\n\nControls on the screen:\n"+s.controls(o)); err != nil {
			return err
		}
	}
	return s.journal("voice_turn", s.liveProvider, "", fmt.Sprintf("audio_bytes=%d prompt_bytes=%d", len(clip.pcm), len(prompt)))
}

func (s *interactiveSession) controls(o computer.Observation) string {
	var out strings.Builder
	lines := 0
	for _, n := range o.Nodes {
		if n.Name == "" {
			continue
		}
		if lines++; lines > maxVoiceControls {
			out.WriteString("(more)\n")
			break
		}
		fmt.Fprintf(&out, "%s: %.120s\n", n.Role, s.clean(n.Name))
	}
	return out.String()
}

// bargeIn silences the answer in progress. It is not queued behind other work,
// because it has to be able to interrupt.
func (s *interactiveSession) bargeIn(epoch uint64) (SessionStepResult, error) {
	s.mu.Lock()
	if err := s.admitLocked(epoch); err != nil {
		s.mu.Unlock()
		return SessionStepResult{}, err
	}
	cursor := s.eventSeq
	reason := "nothing was being said"
	if s.speaking {
		reason = "the answer in progress was silenced"
		s.muted = true
		s.silenceLocked()
	}
	s.emitLocked(SessionEvent{Type: "barge_in", Reason: reason})
	s.mu.Unlock()
	return s.result(cursor), nil
}

// silenceLocked drops speech that nobody has collected yet.
func (s *interactiveSession) silenceLocked() {
	s.events = slices.DeleteFunc(s.events, func(ev SessionEvent) bool { return ev.Type == "voice_audio" })
	s.audioBytes = 0
}

// onVoice turns what the live session reports into session events. Its text is
// already cleaned of credentials; clean also removes the watched inputs.
func (s *interactiveSession) onVoice(n voice.RunnerNotification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := s.clean(n.Text)
	switch n.Kind {
	case string(voice.EventAudioChunk):
		s.speaking = true
		if !s.muted {
			s.emitLocked(SessionEvent{Type: "voice_audio", Audio: slices.Clone(n.Audio)})
		}
	case string(voice.EventTurnComplete), "needs_input":
		s.speaking, s.muted = false, false
		if text != "" {
			s.emitLocked(SessionEvent{Type: "voice_transcript", Transcript: text, Reason: string(n.TurnState)})
		}
	case string(voice.EventInterrupted), "transcript_guard":
		if n.Action == voice.TranscriptActionEcho {
			return
		}
		s.speaking, s.muted = false, false
		s.silenceLocked()
		s.emitLocked(SessionEvent{Type: "barge_in", Transcript: text, Reason: "the person spoke"})
	case string(voice.EventInputTranscript):
		s.emitLocked(SessionEvent{Type: "voice_heard", Transcript: text})
	case voiceToolRefused:
		s.emitLocked(SessionEvent{Type: "voice_command_refused", Reason: text})
	case string(voice.EventError), string(voice.EventClosed):
		if n.Err != nil {
			text = s.clean(n.Err.Error())
		}
		s.speaking = false
		s.emitLocked(SessionEvent{Type: "voice_ended", Reason: text})
	}
}

// fixtureLive is an offline voice.LiveSession: it answers every text with the
// first control it was told about and a hundredth of a second of silence.
type fixtureLive struct {
	events chan voice.LiveEvent
	closed chan struct{}
	once   sync.Once
}

func newFixtureLive() *fixtureLive {
	return &fixtureLive{events: make(chan voice.LiveEvent, 16), closed: make(chan struct{})}
}

func (f *fixtureLive) answer(ctx context.Context, text string) error {
	for _, ev := range []voice.LiveEvent{
		{Kind: voice.EventOutputTranscript, Text: text},
		{Kind: voice.EventAudioChunk, Audio: make([]byte, liveOutputRateHz/100*2)},
		{Kind: voice.EventTurnComplete},
	} {
		select {
		case f.events <- ev:
		case <-f.closed:
			return io.ErrClosedPipe
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *fixtureLive) SendText(ctx context.Context, text string, _ bool) error {
	_, controls, _ := strings.Cut(text, "Controls on the screen:\n")
	first, _, _ := strings.Cut(controls, "\n")
	if first == "" {
		return f.answer(ctx, "Guide ready.")
	}
	return f.answer(ctx, "The first control is "+first+".")
}

func (f *fixtureLive) Connect(ctx context.Context) error                            { return ctx.Err() }
func (f *fixtureLive) SendAudio(context.Context, []byte, int) error                 { return nil }
func (f *fixtureLive) SendFrame(context.Context, []byte, string) error              { return nil }
func (f *fixtureLive) SendToolResponse(context.Context, []voice.ToolResponse) error { return nil }
func (f *fixtureLive) Events() <-chan voice.LiveEvent                               { return f.events }
func (f *fixtureLive) ResumptionHandle() string                                     { return "" }
func (f *fixtureLive) Close() error                                                 { f.once.Do(func() { close(f.closed) }); return nil }
