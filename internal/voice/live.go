package voice

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultGeminiLiveEndpoint is the Gemini Multimodal Live WebSocket endpoint.
	DefaultGeminiLiveEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	// DefaultGeminiLiveModel is the default native-audio Gemini Live model.
	DefaultGeminiLiveModel = "models/gemini-2.5-flash-native-audio-preview"
	// DefaultFrameCapInterval caps outbound screen frames to at most 1 fps.
	DefaultFrameCapInterval = time.Second

	liveAPIHost = "generativelanguage.googleapis.com"
)

// ValidateLiveEndpoint decides where the API key and raw audio may be sent for
// Gemini Live: Google's Live host over TLS, or a literal loopback address (a
// local relay or a test server). Everything else is refused.
func ValidateLiveEndpoint(rawURL string) error {
	return ValidateLiveEndpointForProvider(LiveProviderGemini, rawURL)
}

// ValidateLiveModel refuses a model name that is not a plain Gemini model id.
func ValidateLiveModel(model string) error {
	return ValidateLiveModelForProvider(LiveProviderGemini, model)
}

// LiveEventKind identifies server events emitted by a LiveSession.
type LiveEventKind string

const (
	EventSetupComplete     LiveEventKind = "setup_complete"
	EventAudioChunk        LiveEventKind = "audio_chunk"
	EventInputTranscript   LiveEventKind = "input_transcript"
	EventOutputTranscript  LiveEventKind = "output_transcript"
	EventText              LiveEventKind = "text"
	EventToolCall          LiveEventKind = "tool_call"
	EventToolCancellation  LiveEventKind = "tool_cancellation"
	EventTurnComplete      LiveEventKind = "turn_complete"
	EventInterrupted       LiveEventKind = "interrupted"
	EventSessionResumption LiveEventKind = "session_resumption"
	EventUsageMetadata     LiveEventKind = "usage_metadata"
	EventGoAway            LiveEventKind = "go_away"
	EventError             LiveEventKind = "error"
	EventClosed            LiveEventKind = "closed"
)

// LiveToolDeclaration describes one function tool exposed to Gemini Live.
type LiveToolDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall represents a function call requested by the live model.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// ToolResponse carries the result of one executed tool call back to the live model.
type ToolResponse struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

// LiveUsage reports token counts broken down by modality for campaign metering.
type LiveUsage struct {
	PromptTokens      int `json:"prompt_tokens"`
	ResponseTokens    int `json:"response_tokens"`
	TotalTokens       int `json:"total_tokens"`
	TextInputTokens   int `json:"text_input_tokens,omitempty"`
	TextOutputTokens  int `json:"text_output_tokens,omitempty"`
	AudioInputTokens  int `json:"audio_input_tokens,omitempty"`
	AudioOutputTokens int `json:"audio_output_tokens,omitempty"`
	VideoInputTokens  int `json:"video_input_tokens,omitempty"`
}

// LiveEvent is a normalized event produced by a LiveSession.
type LiveEvent struct {
	Kind            LiveEventKind `json:"kind"`
	Audio           []byte        `json:"-"`
	AudioMimeType   string        `json:"audio_mime_type,omitempty"`
	Text            string        `json:"text,omitempty"`
	ToolCalls       []ToolCall    `json:"tool_calls,omitempty"`
	CancelledIDs    []string      `json:"cancelled_ids,omitempty"`
	ResumptionToken string        `json:"resumption_token,omitempty"`
	Resumable       bool          `json:"resumable,omitempty"`
	Usage           *LiveUsage    `json:"usage,omitempty"`
	Err             error         `json:"-"`
	ErrorText       string        `json:"error,omitempty"`
}

// LiveSession is the decoupled bidirectional voice/multimodal session contract.
type LiveSession interface {
	Connect(ctx context.Context) error
	SendAudio(ctx context.Context, pcm []byte, sampleRate int) error
	SendFrame(ctx context.Context, data []byte, mimeType string) error
	SendText(ctx context.Context, text string, endOfTurn bool) error
	SendToolResponse(ctx context.Context, responses []ToolResponse) error
	Events() <-chan LiveEvent
	ResumptionHandle() string
	Close() error
}

// GeminiLiveConfig configures a GeminiLiveSession.
type GeminiLiveConfig struct {
	Endpoint          string
	Model             string
	APIKey            string
	SystemInstruction string
	VoiceName         string
	Tools             []LiveToolDeclaration
	ResumptionHandle  string
	// FrameCapInterval enforces <= 1 fps frame streaming (defaults to 1s).
	FrameCapInterval time.Duration
	// Scrubber redacts secrets from errors and transcripts before emission.
	Scrubber  func(string) string
	Dialer    *net.Dialer
	TLSConfig *tls.Config
	Now       func() time.Time
}

// GeminiLiveSession implements LiveSession over Gemini's BidiGenerateContent
// WebSocket protocol.
type GeminiLiveSession struct {
	cfg    GeminiLiveConfig
	events chan LiveEvent

	mu               sync.Mutex
	conn             *wsConn
	resumptionHandle string
	lastFrameAt      time.Time
	hasSentFrame     bool
	connecting       bool
	closed           bool
	readErr          error // why the read loop ended; set before readDone closes

	readDone  chan struct{}
	ready     chan struct{} // closed at setupComplete
	readyOnce sync.Once
	closing   chan struct{} // closed by Close, so emit never blocks forever
}

// NewGeminiLiveSession constructs an unconnected Gemini Live session.
func NewGeminiLiveSession(cfg GeminiLiveConfig) *GeminiLiveSession {
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultGeminiLiveEndpoint
	}
	if cfg.Model == "" {
		cfg.Model = DefaultGeminiLiveModel
	}
	if !strings.HasPrefix(cfg.Model, "models/") {
		cfg.Model = "models/" + cfg.Model
	}
	if cfg.FrameCapInterval <= 0 {
		cfg.FrameCapInterval = DefaultFrameCapInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &GeminiLiveSession{
		cfg:              cfg,
		events:           make(chan LiveEvent, 64),
		resumptionHandle: cfg.ResumptionHandle,
		ready:            make(chan struct{}),
		closing:          make(chan struct{}),
	}
}

func (s *GeminiLiveSession) scrub(text string) string {
	if s.cfg.APIKey != "" {
		text = strings.ReplaceAll(text, s.cfg.APIKey, "[redacted]")
	}
	if s.cfg.Scrubber != nil {
		text = s.cfg.Scrubber(text)
	}
	return text
}

// Connect opens the WebSocket, sends the BidiGenerateContent setup frame (with
// input/output transcription, sliding-window compression, and session
// resumption), starts the reader loop, and returns once the server has
// acknowledged the setup. Nothing may be streamed before that acknowledgement.
// A session connects at most once; a failed Connect closes it.
func (s *GeminiLiveSession) Connect(ctx context.Context) error {
	if err := ValidateLiveEndpoint(s.cfg.Endpoint); err != nil {
		return err
	}
	if err := ValidateLiveModel(s.cfg.Model); err != nil {
		return err
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return errors.New("live session already closed")
	case s.connecting:
		s.mu.Unlock()
		return errors.New("live session already connected")
	}
	s.connecting = true
	resumeHandle := s.resumptionHandle
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 2*wsHandshakeTimeout)
	defer cancel()
	if err := s.connect(ctx, resumeHandle); err != nil {
		_ = s.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New(s.scrub(err.Error()))
	}
	return nil
}

func (s *GeminiLiveSession) connect(ctx context.Context, resumeHandle string) error {
	rawSetup, err := json.Marshal(s.buildSetupMessage(resumeHandle))
	if err != nil {
		return err
	}
	headers := http.Header{}
	if s.cfg.APIKey != "" {
		headers.Set("x-goog-api-key", s.cfg.APIKey)
	}
	conn, _, err := dialWebSocket(ctx, s.cfg.Endpoint, headers, s.cfg.Dialer, s.cfg.TLSConfig)
	if err != nil {
		return err
	}
	if err := conn.WriteText(rawSetup); err != nil {
		_ = conn.Close()
		return err
	}

	readDone := make(chan struct{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return errors.New("live session closed during connect")
	}
	s.conn = conn
	s.readDone = readDone
	s.mu.Unlock()
	go s.readLoop(conn, readDone)

	select {
	case <-s.ready:
		return nil
	case <-readDone:
		select {
		case <-s.ready: // set up and already over: the events say how it ended
			return nil
		default:
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.readErr != nil {
			return fmt.Errorf("live session ended before setup completed: %w", s.readErr)
		}
		return errors.New("live session ended before setup completed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *GeminiLiveSession) buildSetupMessage(resumeHandle string) map[string]any {
	genCfg := map[string]any{
		"responseModalities": []string{"AUDIO"},
	}
	if s.cfg.VoiceName != "" {
		genCfg["speechConfig"] = map[string]any{
			"voiceConfig": map[string]any{
				"prebuiltVoiceConfig": map[string]any{
					"voiceName": s.cfg.VoiceName,
				},
			},
		}
	}

	sessionResumption := map[string]any{}
	if resumeHandle != "" {
		sessionResumption["handle"] = resumeHandle
	}

	setup := map[string]any{
		"model":                    s.cfg.Model,
		"generationConfig":         genCfg,
		"inputAudioTranscription":  map[string]any{},
		"outputAudioTranscription": map[string]any{},
		"contextWindowCompression": map[string]any{
			"slidingWindow": map[string]any{},
		},
		"sessionResumption": sessionResumption,
	}
	if s.cfg.SystemInstruction != "" {
		setup["systemInstruction"] = map[string]any{
			"parts": []map[string]any{
				{"text": s.cfg.SystemInstruction},
			},
		}
	}
	if len(s.cfg.Tools) > 0 {
		setup["tools"] = []map[string]any{
			{"functionDeclarations": s.cfg.Tools},
		}
	}
	return map[string]any{"setup": setup}
}

// SendAudio resamples PCM16LE mono audio to 16 kHz and streams it via
// realtimeInput.audio.
func (s *GeminiLiveSession) SendAudio(ctx context.Context, pcm []byte, sampleRate int) error {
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
	payload := map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{
				"mimeType": fmt.Sprintf("audio/pcm;rate=%d", TargetSampleRate),
				"data":     base64.StdEncoding.EncodeToString(resampled),
			},
		},
	}
	return s.sendJSON(payload)
}

// SendFrame streams a screen image frame while enforcing the <= 1 fps cap.
// Frames arriving faster than FrameCapInterval are silently dropped so the
// session never exceeds 1 fps.
func (s *GeminiLiveSession) SendFrame(ctx context.Context, data []byte, mimeType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	now := s.cfg.Now()
	s.mu.Lock()
	if s.hasSentFrame && now.Sub(s.lastFrameAt) < s.cfg.FrameCapInterval {
		s.mu.Unlock()
		return nil
	}
	s.lastFrameAt = now
	s.hasSentFrame = true
	s.mu.Unlock()

	payload := map[string]any{
		"realtimeInput": map[string]any{
			"video": map[string]any{
				"mimeType": mimeType,
				"data":     base64.StdEncoding.EncodeToString(data),
			},
		},
	}
	return s.sendJSON(payload)
}

// SendText sends a user text turn via clientContent.
func (s *GeminiLiveSession) SendText(ctx context.Context, text string, endOfTurn bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload := map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{
					"role": "user",
					"parts": []map[string]any{
						{"text": text},
					},
				},
			},
			"turnComplete": endOfTurn,
		},
	}
	return s.sendJSON(payload)
}

// SendToolResponse returns tool execution outputs to Gemini Live.
func (s *GeminiLiveSession) SendToolResponse(ctx context.Context, responses []ToolResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload := map[string]any{
		"toolResponse": map[string]any{
			"functionResponses": responses,
		},
	}
	return s.sendJSON(payload)
}

func (s *GeminiLiveSession) sendJSON(v any) error {
	s.mu.Lock()
	conn := s.conn
	closed := s.closed
	s.mu.Unlock()
	if closed || conn == nil {
		return errors.New("live session is not connected")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := conn.WriteText(raw); err != nil {
		return errors.New(s.scrub(err.Error()))
	}
	return nil
}

// Events returns the channel of parsed server events. It is closed when the
// read loop exits.
func (s *GeminiLiveSession) Events() <-chan LiveEvent {
	return s.events
}

// ResumptionHandle returns the most recent session resumption handle issued by
// Gemini Live, or the configured initial handle.
func (s *GeminiLiveSession) ResumptionHandle() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumptionHandle
}

// Close closes the underlying WebSocket connection and waits for the read loop
// to exit cleanly.
func (s *GeminiLiveSession) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.readDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	s.closed = true
	close(s.closing)
	conn := s.conn
	done := s.readDone
	s.mu.Unlock()

	var err error
	if conn != nil {
		err = conn.Shutdown(1000, "normal closure")
	}
	if done != nil {
		<-done
	} else {
		close(s.events)
	}
	return err
}

// emit delivers ev, waiting for the consumer unless the session is closing.
func (s *GeminiLiveSession) emit(ev LiveEvent) {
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

func (s *GeminiLiveSession) emitError(text string) {
	clean := s.scrub(text)
	s.emit(LiveEvent{Kind: EventError, Err: errors.New(clean), ErrorText: clean})
}

func (s *GeminiLiveSession) readLoop(conn *wsConn, done chan struct{}) {
	defer func() {
		s.emit(LiveEvent{Kind: EventClosed})
		close(s.events)
		close(done)
	}()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			_ = conn.Close()
			var closeErr *wsCloseError
			s.mu.Lock()
			s.readErr = err
			wasClosed := s.closed
			s.mu.Unlock()
			// A connection that ends without a normal close frame was lost.
			if !wasClosed && !(errors.As(err, &closeErr) && closeErr.clean()) {
				s.emitError(err.Error())
			}
			return
		}
		s.handleServerPayload(data)
	}
}

type geminiServerMessage struct {
	SetupComplete *json.RawMessage `json:"setupComplete,omitempty"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text       string `json:"text,omitempty"`
				InlineData *struct {
					MimeType string `json:"mimeType,omitempty"`
					Data     string `json:"data,omitempty"`
				} `json:"inlineData,omitempty"`
			} `json:"parts,omitempty"`
		} `json:"modelTurn,omitempty"`
		InputTranscription *struct {
			Text string `json:"text,omitempty"`
		} `json:"inputTranscription,omitempty"`
		OutputTranscription *struct {
			Text string `json:"text,omitempty"`
		} `json:"outputTranscription,omitempty"`
		TurnComplete bool `json:"turnComplete,omitempty"`
		Interrupted  bool `json:"interrupted,omitempty"`
	} `json:"serverContent,omitempty"`
	ToolCall *struct {
		FunctionCalls []ToolCall `json:"functionCalls,omitempty"`
	} `json:"toolCall,omitempty"`
	ToolCallCancellation *struct {
		IDs []string `json:"ids,omitempty"`
	} `json:"toolCallCancellation,omitempty"`
	SessionResumptionUpdate *struct {
		NewHandle string `json:"newHandle,omitempty"`
		Resumable bool   `json:"resumable,omitempty"`
	} `json:"sessionResumptionUpdate,omitempty"`
	UsageMetadata *struct {
		PromptTokenCount      int                   `json:"promptTokenCount,omitempty"`
		ResponseTokenCount    int                   `json:"responseTokenCount,omitempty"`
		TotalTokenCount       int                   `json:"totalTokenCount,omitempty"`
		PromptTokensDetails   []modalityTokenDetail `json:"promptTokensDetails,omitempty"`
		ResponseTokensDetails []modalityTokenDetail `json:"responseTokensDetails,omitempty"`
	} `json:"usageMetadata,omitempty"`
	GoAway *struct {
		TimeLeft string `json:"timeLeft,omitempty"`
	} `json:"goAway,omitempty"`
}

type modalityTokenDetail struct {
	Modality   string `json:"modality,omitempty"`
	TokenCount int    `json:"tokenCount,omitempty"`
}

func (s *GeminiLiveSession) handleServerPayload(data []byte) {
	var msg geminiServerMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		s.emitError(fmt.Sprintf("decode live server message: %v", err))
		return
	}
	if msg.SetupComplete != nil {
		s.readyOnce.Do(func() { close(s.ready) })
		s.emit(LiveEvent{Kind: EventSetupComplete})
	}
	if msg.SessionResumptionUpdate != nil {
		if msg.SessionResumptionUpdate.NewHandle != "" {
			s.mu.Lock()
			s.resumptionHandle = msg.SessionResumptionUpdate.NewHandle
			s.mu.Unlock()
		}
		s.emit(LiveEvent{
			Kind:            EventSessionResumption,
			ResumptionToken: msg.SessionResumptionUpdate.NewHandle,
			Resumable:       msg.SessionResumptionUpdate.Resumable,
		})
	}
	if msg.UsageMetadata != nil {
		usage := &LiveUsage{
			PromptTokens:   msg.UsageMetadata.PromptTokenCount,
			ResponseTokens: msg.UsageMetadata.ResponseTokenCount,
			TotalTokens:    msg.UsageMetadata.TotalTokenCount,
		}
		for _, d := range msg.UsageMetadata.PromptTokensDetails {
			switch strings.ToUpper(d.Modality) {
			case "AUDIO":
				usage.AudioInputTokens += d.TokenCount
			case "IMAGE", "VIDEO":
				usage.VideoInputTokens += d.TokenCount
			case "TEXT":
				usage.TextInputTokens += d.TokenCount
			}
		}
		for _, d := range msg.UsageMetadata.ResponseTokensDetails {
			switch strings.ToUpper(d.Modality) {
			case "AUDIO":
				usage.AudioOutputTokens += d.TokenCount
			case "TEXT":
				usage.TextOutputTokens += d.TokenCount
			}
		}
		s.emit(LiveEvent{Kind: EventUsageMetadata, Usage: usage})
	}
	if msg.ServerContent != nil {
		sc := msg.ServerContent
		if sc.Interrupted {
			s.emit(LiveEvent{Kind: EventInterrupted})
		}
		if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
			s.emit(LiveEvent{Kind: EventInputTranscript, Text: s.scrub(sc.InputTranscription.Text)})
		}
		if sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" {
			s.emit(LiveEvent{Kind: EventOutputTranscript, Text: s.scrub(sc.OutputTranscription.Text)})
		}
		if sc.ModelTurn != nil {
			for _, part := range sc.ModelTurn.Parts {
				if part.Text != "" {
					s.emit(LiveEvent{Kind: EventText, Text: s.scrub(part.Text)})
				}
				if part.InlineData != nil && part.InlineData.Data != "" {
					raw, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
					if err != nil {
						s.emitError("live server sent audio that is not base64")
						return
					}
					s.emit(LiveEvent{
						Kind:          EventAudioChunk,
						Audio:         raw,
						AudioMimeType: part.InlineData.MimeType,
					})
				}
			}
		}
		if sc.TurnComplete {
			s.emit(LiveEvent{Kind: EventTurnComplete})
		}
	}
	if msg.ToolCall != nil && len(msg.ToolCall.FunctionCalls) > 0 {
		s.emit(LiveEvent{Kind: EventToolCall, ToolCalls: msg.ToolCall.FunctionCalls})
	}
	if msg.ToolCallCancellation != nil && len(msg.ToolCallCancellation.IDs) > 0 {
		s.emit(LiveEvent{Kind: EventToolCancellation, CancelledIDs: msg.ToolCallCancellation.IDs})
	}
	if msg.GoAway != nil {
		s.emit(LiveEvent{Kind: EventGoAway, Text: msg.GoAway.TimeLeft})
	}
}
