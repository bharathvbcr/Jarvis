package voice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const defaultLocalEndpointWait = 800 * time.Millisecond

// LocalTurnResult is the normalized text reply and optional token usage
// returned by a LocalTurnHandler.
type LocalTurnResult struct {
	Text  string
	Usage *LiveUsage
}

// LocalTurnHandler executes one text turn against an llmrouter provider (or
// test stub) for a LocalLiveSession.
type LocalTurnHandler func(ctx context.Context, inputText string) (LocalTurnResult, error)

// LocalLiveConfig configures a LocalLiveSession that bridges local VAD and
// local STT (LoopbackSTT or SubprocessTranscriber) to any text-model turn
// handler.
type LocalLiveConfig struct {
	// Transcriber transcribes locally segmented PCM16LE utterances. Optional
	// for text-only sessions; required when SendAudio detects speech.
	Transcriber Transcriber
	// TurnHandler handles each completed user utterance or SendText turn.
	TurnHandler LocalTurnHandler
	// VADConfig tunes the local EnergyVAD segmenter. SampleRate is normalized
	// to TargetSampleRate (16 kHz) because SendAudio resamples before VAD.
	VADConfig EnergyVADConfig
	// EndpointWait is how long to wait for continuation speech when
	// LooksFinished returns false before committing the pending transcript.
	// Zero uses the default (800ms); negative commits immediately.
	EndpointWait time.Duration
	// Scrubber redacts secrets from errors and transcripts before emission.
	Scrubber func(string) string
	// CloseTranscriber closes Transcriber (if it implements io.Closer) when
	// LocalLiveSession.Close is called.
	CloseTranscriber bool
}

type localInputKind int

const (
	localInputUtterance localInputKind = iota
	localInputText
)

type localInput struct {
	kind localInputKind
	pcm  []byte
	text string
}

// LocalLiveSession implements LiveSession locally by segmenting streamed
// PCM16LE audio with EnergyVAD, transcribing each utterance via a local
// Transcriber, and invoking a caller-supplied TurnHandler backed by llmrouter.
type LocalLiveSession struct {
	cfg     LocalLiveConfig
	events  chan LiveEvent
	inputCh chan localInput
	closing chan struct{}

	mu         sync.Mutex
	vad        *EnergyVAD
	textBuf    strings.Builder
	connected  bool
	closed     bool
	cancel     context.CancelFunc
	workerDone chan struct{}
}

var _ LiveSession = (*LocalLiveSession)(nil)

// NewLocalLiveSession constructs an unconnected LocalLiveSession.
func NewLocalLiveSession(cfg LocalLiveConfig) *LocalLiveSession {
	cfg.VADConfig.SampleRate = TargetSampleRate
	if cfg.EndpointWait == 0 {
		cfg.EndpointWait = defaultLocalEndpointWait
	}
	return &LocalLiveSession{
		cfg:     cfg,
		events:  make(chan LiveEvent, 64),
		inputCh: make(chan localInput, 32),
		closing: make(chan struct{}),
		vad:     NewEnergyVAD(cfg.VADConfig),
	}
}

func (s *LocalLiveSession) scrub(text string) string {
	if s.cfg.Scrubber != nil {
		return s.cfg.Scrubber(text)
	}
	return text
}

// Connect initializes the local VAD/STT bridge and emits EventSetupComplete.
func (s *LocalLiveSession) Connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.cfg.TurnHandler == nil {
		return errors.New("local live session requires a TurnHandler")
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return errors.New("live session already closed")
	case s.connected:
		s.mu.Unlock()
		return errors.New("live session already connected")
	}
	workerCtx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	s.connected = true
	s.cancel = cancel
	s.workerDone = workerDone
	s.mu.Unlock()

	go s.workerLoop(workerCtx, workerDone)
	s.emit(LiveEvent{Kind: EventSetupComplete})
	return nil
}

// SendAudio validates and resamples PCM16LE mono audio to 16 kHz, feeds
// EnergyVAD, and enqueues completed utterances for local transcription and
// model turn execution.
func (s *LocalLiveSession) SendAudio(ctx context.Context, pcm []byte, sampleRate int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pcm) == 0 {
		return nil
	}
	if sampleRate <= 0 {
		sampleRate = TargetSampleRate
	}
	if err := ValidatePCM16LE(pcm, sampleRate); err != nil {
		return err
	}
	resampled, err := ResamplePCM16LE(pcm, sampleRate, TargetSampleRate)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed || !s.connected {
		s.mu.Unlock()
		return errors.New("live session is not connected")
	}
	utterances := s.vad.Push(resampled)
	s.mu.Unlock()

	for _, utt := range utterances {
		if err := s.enqueue(ctx, localInput{kind: localInputUtterance, pcm: utt}); err != nil {
			return err
		}
	}
	return nil
}

// SendFrame is a no-op for the local text-bridged live session.
func (s *LocalLiveSession) SendFrame(ctx context.Context, _ []byte, _ string) error {
	return ctx.Err()
}

// SendText sends a user text turn directly to the TurnHandler.
func (s *LocalLiveSession) SendText(ctx context.Context, text string, endOfTurn bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed || !s.connected {
		s.mu.Unlock()
		return errors.New("live session is not connected")
	}
	if text != "" {
		if s.textBuf.Len() > 0 {
			s.textBuf.WriteByte(' ')
		}
		s.textBuf.WriteString(text)
	}
	if !endOfTurn {
		s.mu.Unlock()
		return nil
	}
	combined := strings.TrimSpace(s.textBuf.String())
	s.textBuf.Reset()
	s.mu.Unlock()

	if combined == "" {
		return nil
	}
	return s.enqueue(ctx, localInput{kind: localInputText, text: combined})
}

// SendToolResponse is a no-op for LocalLiveSession.
func (s *LocalLiveSession) SendToolResponse(ctx context.Context, _ []ToolResponse) error {
	return ctx.Err()
}

// Events returns the channel of normalized LiveEvent values.
func (s *LocalLiveSession) Events() <-chan LiveEvent {
	return s.events
}

// ResumptionHandle returns an empty string because local sessions do not use
// remote WebSocket resumption handles.
func (s *LocalLiveSession) ResumptionHandle() string {
	return ""
}

// Close shuts down the local worker goroutine, closes the transcriber if
// configured, and closes the Events channel.
func (s *LocalLiveSession) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.workerDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	s.closed = true
	close(s.closing)
	cancel := s.cancel
	done := s.workerDone
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	} else {
		close(s.events)
	}
	if s.cfg.CloseTranscriber {
		if closer, ok := s.cfg.Transcriber.(io.Closer); ok {
			return closer.Close()
		}
	}
	return nil
}

func (s *LocalLiveSession) enqueue(ctx context.Context, in localInput) error {
	select {
	case s.inputCh <- in:
		return nil
	case <-s.closing:
		return errors.New("live session is closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *LocalLiveSession) emit(ev LiveEvent) {
	select {
	case s.events <- ev:
		return
	default:
	}
	select {
	case s.events <- ev:
	case <-s.closing:
	}
}

func (s *LocalLiveSession) emitError(text string) {
	clean := s.scrub(text)
	s.emit(LiveEvent{Kind: EventError, Err: errors.New(clean), ErrorText: clean})
}

func (s *LocalLiveSession) workerLoop(ctx context.Context, done chan struct{}) {
	defer func() {
		s.emit(LiveEvent{Kind: EventClosed})
		close(s.events)
		close(done)
	}()

	var pending string
	var timer *time.Timer
	var timerCh <-chan time.Time

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerCh = nil
		}
	}
	defer stopTimer()

	armTimer := func() {
		stopTimer()
		if s.cfg.EndpointWait > 0 {
			timer = time.NewTimer(s.cfg.EndpointWait)
			timerCh = timer.C
		}
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-timerCh:
			timer = nil
			timerCh = nil
			if pending != "" {
				text := pending
				pending = ""
				if !s.executeTurn(ctx, text) {
					return
				}
			}

		case in := <-s.inputCh:
			switch in.kind {
			case localInputText:
				stopTimer()
				if pending != "" {
					prev := pending
					pending = ""
					if !s.executeTurn(ctx, prev) {
						return
					}
				}
				if !s.executeTurn(ctx, in.text) {
					return
				}

			case localInputUtterance:
				if !HeardSpeech(in.pcm, TargetSampleRate, 0, 0) {
					continue
				}
				if s.cfg.Transcriber == nil {
					s.emitError("local live session has no local STT transcriber configured")
					return
				}
				raw, err := s.cfg.Transcriber.Transcribe(ctx, in.pcm, TargetSampleRate)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					s.emitError(fmt.Sprintf("local STT transcribe: %v", err))
					return
				}
				cleaned := CleanTranscript(raw)
				if cleaned == "" {
					continue
				}
				combined := cleaned
				if pending != "" {
					combined = pending + " " + cleaned
				}
				if LooksFinished(combined) || s.cfg.EndpointWait < 0 {
					stopTimer()
					pending = ""
					if !s.executeTurn(ctx, combined) {
						return
					}
				} else {
					pending = combined
					armTimer()
				}
			}
		}
	}
}

func (s *LocalLiveSession) executeTurn(ctx context.Context, inputText string) bool {
	cleanInput := s.scrub(strings.TrimSpace(inputText))
	if cleanInput == "" {
		return true
	}
	s.emit(LiveEvent{Kind: EventInputTranscript, Text: cleanInput})

	res, err := s.cfg.TurnHandler(ctx, cleanInput)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		s.emitError(err.Error())
		return false
	}
	if res.Usage != nil {
		s.emit(LiveEvent{Kind: EventUsageMetadata, Usage: res.Usage})
	}
	if outText := s.scrub(strings.TrimSpace(res.Text)); outText != "" {
		s.emit(LiveEvent{Kind: EventOutputTranscript, Text: outText})
	}
	s.emit(LiveEvent{Kind: EventTurnComplete})
	return true
}
