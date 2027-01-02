package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOpenAIRealtimeEndpoint is the OpenAI Realtime WebSocket endpoint.
	DefaultOpenAIRealtimeEndpoint = "wss://api.openai.com/v1/realtime"
	// DefaultOpenAIRealtimeModel is the default OpenAI Realtime model.
	DefaultOpenAIRealtimeModel = "gpt-realtime-2.1"
	// OpenAIRealtimeSampleRate is the 24 kHz PCM16LE rate expected by OpenAI Realtime.
	OpenAIRealtimeSampleRate = 24000

	// DefaultQwenOmniEndpoint is Alibaba DashScope's international Qwen Omni Realtime WebSocket endpoint.
	DefaultQwenOmniEndpoint = "wss://dashscope-intl.aliyuncs.com/api-ws/v1/realtime"
	// DefaultQwenOmniModel is the default Qwen Omni Realtime model.
	DefaultQwenOmniModel = "qwen-omni-turbo-realtime"
	// QwenOmniSampleRate is the 16 kHz PCM16LE input rate expected by Qwen Omni.
	QwenOmniSampleRate = 16000
	// QwenOmniOutputSampleRate is the 24 kHz PCM16LE output rate emitted by Qwen Omni.
	QwenOmniOutputSampleRate = 24000

	openAIRealtimeHost = "api.openai.com"
	qwenOmniIntlHost   = "dashscope-intl.aliyuncs.com"
	qwenOmniCNHost     = "dashscope.aliyuncs.com"
)

type realtimeDialect struct {
	provider              string
	defaultEndpoint       string
	defaultModel          string
	inputSampleRate       int
	outputSampleRate      int
	sendOpenAIBetaHeader  bool
	enableInputTranscript bool
	useImageBufferAppend  bool
}

var (
	openAIDialect = realtimeDialect{
		provider:              LiveProviderOpenAI,
		defaultEndpoint:       DefaultOpenAIRealtimeEndpoint,
		defaultModel:          DefaultOpenAIRealtimeModel,
		inputSampleRate:       OpenAIRealtimeSampleRate,
		outputSampleRate:      OpenAIRealtimeSampleRate,
		sendOpenAIBetaHeader:  true,
		enableInputTranscript: true,
		useImageBufferAppend:  false,
	}
	qwenDialect = realtimeDialect{
		provider:              LiveProviderQwen,
		defaultEndpoint:       DefaultQwenOmniEndpoint,
		defaultModel:          DefaultQwenOmniModel,
		inputSampleRate:       QwenOmniSampleRate,
		outputSampleRate:      QwenOmniOutputSampleRate,
		sendOpenAIBetaHeader:  false,
		enableInputTranscript: false,
		useImageBufferAppend:  true,
	}
)

// OpenAIRealtimeSession implements LiveSession over the OpenAI Realtime
// WebSocket protocol (and compatible dialects such as Qwen Omni).
type OpenAIRealtimeSession struct {
	cfg     LiveSessionConfig
	dialect realtimeDialect
	events  chan LiveEvent

	mu           sync.Mutex
	conn         *wsConn
	sessionID    string
	lastFrameAt  time.Time
	hasSentFrame bool
	connecting   bool
	closed       bool
	readErr      error

	readDone  chan struct{}
	ready     chan struct{}
	readyOnce sync.Once
	closing   chan struct{}
}

// NewOpenAIRealtimeSession constructs an unconnected OpenAI Realtime session.
func NewOpenAIRealtimeSession(cfg LiveSessionConfig) *OpenAIRealtimeSession {
	return newRealtimeSession(cfg, openAIDialect)
}

// QwenOmniSession is a thin dialect over OpenAIRealtimeSession configured for
// DashScope's Qwen Omni Realtime WebSocket API at 16 kHz input audio.
type QwenOmniSession struct {
	*OpenAIRealtimeSession
}

// NewQwenOmniSession constructs an unconnected Qwen Omni Realtime session.
func NewQwenOmniSession(cfg LiveSessionConfig) *QwenOmniSession {
	return &QwenOmniSession{
		OpenAIRealtimeSession: newRealtimeSession(cfg, qwenDialect),
	}
}

func newRealtimeSession(cfg LiveSessionConfig, dialect realtimeDialect) *OpenAIRealtimeSession {
	if cfg.Endpoint == "" {
		cfg.Endpoint = dialect.defaultEndpoint
	}
	if cfg.Model == "" {
		cfg.Model = dialect.defaultModel
	}
	if cfg.FrameCapInterval <= 0 {
		cfg.FrameCapInterval = DefaultFrameCapInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &OpenAIRealtimeSession{
		cfg:     cfg,
		dialect: dialect,
		events:  make(chan LiveEvent, 64),
		ready:   make(chan struct{}),
		closing: make(chan struct{}),
	}
}

func (s *OpenAIRealtimeSession) scrub(text string) string {
	if s.cfg.APIKey != "" {
		text = strings.ReplaceAll(text, s.cfg.APIKey, "[redacted]")
	}
	if s.cfg.Scrubber != nil {
		text = s.cfg.Scrubber(text)
	}
	return text
}

// Connect opens the Realtime WebSocket, sends session.update, starts the read
// loop, and waits until the server acknowledges with session.updated.
func (s *OpenAIRealtimeSession) Connect(ctx context.Context) error {
	if err := ValidateLiveEndpointForProvider(s.dialect.provider, s.cfg.Endpoint); err != nil {
		return err
	}
	if err := ValidateLiveModelForProvider(s.dialect.provider, s.cfg.Model); err != nil {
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
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 2*wsHandshakeTimeout)
	defer cancel()
	if err := s.connect(ctx); err != nil {
		_ = s.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New(s.scrub(err.Error()))
	}
	return nil
}

func (s *OpenAIRealtimeSession) dialURL() (string, error) {
	u, err := url.Parse(s.cfg.Endpoint)
	if err != nil {
		return "", errors.New("invalid live endpoint URL")
	}
	q := u.Query()
	q.Set("model", s.cfg.Model)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (s *OpenAIRealtimeSession) connect(ctx context.Context) error {
	dialTarget, err := s.dialURL()
	if err != nil {
		return err
	}
	rawSetup, err := json.Marshal(s.buildSessionUpdate())
	if err != nil {
		return err
	}
	headers := http.Header{}
	if s.cfg.APIKey != "" {
		headers.Set("Authorization", "Bearer "+s.cfg.APIKey)
	}
	if s.dialect.sendOpenAIBetaHeader {
		headers.Set("OpenAI-Beta", "realtime=v1")
	}
	conn, _, err := dialWebSocket(ctx, dialTarget, headers, s.cfg.Dialer, s.cfg.TLSConfig)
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
		case <-s.ready:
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

func (s *OpenAIRealtimeSession) buildSessionUpdate() map[string]any {
	session := map[string]any{
		"modalities":          []string{"text", "audio"},
		"input_audio_format":  "pcm16",
		"output_audio_format": "pcm16",
		"turn_detection": map[string]any{
			"type":                "server_vad",
			"threshold":           0.5,
			"prefix_padding_ms":   300,
			"silence_duration_ms": 500,
		},
	}
	if s.dialect.enableInputTranscript {
		session["input_audio_transcription"] = map[string]any{
			"model": "whisper-1",
		}
	}
	if s.cfg.SystemInstruction != "" {
		session["instructions"] = s.cfg.SystemInstruction
	}
	if s.cfg.VoiceName != "" {
		session["voice"] = s.cfg.VoiceName
	}
	if len(s.cfg.Tools) > 0 {
		tools := make([]map[string]any, 0, len(s.cfg.Tools))
		for _, t := range s.cfg.Tools {
			entry := map[string]any{
				"type": "function",
				"name": t.Name,
			}
			if t.Description != "" {
				entry["description"] = t.Description
			}
			if len(t.Parameters) > 0 {
				entry["parameters"] = t.Parameters
			}
			tools = append(tools, entry)
		}
		session["tools"] = tools
	}
	return map[string]any{
		"type":    "session.update",
		"session": session,
	}
}

// SendAudio resamples PCM16LE mono audio to the provider's input rate (24 kHz
// for OpenAI Realtime, 16 kHz for Qwen Omni) and sends input_audio_buffer.append.
func (s *OpenAIRealtimeSession) SendAudio(ctx context.Context, pcm []byte, sampleRate int) error {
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
	resampled, err := ResamplePCM16LE(pcm, sampleRate, s.dialect.inputSampleRate)
	if err != nil {
		return err
	}
	return s.sendJSON(map[string]any{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(resampled),
	})
}

// SendFrame streams a screen image frame while enforcing the <= 1 fps cap.
func (s *OpenAIRealtimeSession) SendFrame(ctx context.Context, data []byte, mimeType string) error {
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

	encoded := base64.StdEncoding.EncodeToString(data)
	if s.dialect.useImageBufferAppend {
		return s.sendJSON(map[string]any{
			"type":  "input_image_buffer.append",
			"image": encoded,
		})
	}
	return s.sendJSON(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{
					"type":      "input_image",
					"image_url": fmt.Sprintf("data:%s;base64,%s", mimeType, encoded),
				},
			},
		},
	})
}

// SendText appends a user text message and triggers a response when endOfTurn is true.
func (s *OpenAIRealtimeSession) SendText(ctx context.Context, text string, endOfTurn bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.sendJSON(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{
					"type": "input_text",
					"text": text,
				},
			},
		},
	}); err != nil {
		return err
	}
	if endOfTurn {
		return s.sendJSON(map[string]any{"type": "response.create"})
	}
	return nil
}

// SendToolResponse returns function call results and triggers a follow-up response.
func (s *OpenAIRealtimeSession) SendToolResponse(ctx context.Context, responses []ToolResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, resp := range responses {
		outJSON, err := json.Marshal(resp.Response)
		if err != nil {
			return err
		}
		if err := s.sendJSON(map[string]any{
			"type": "conversation.item.create",
			"item": map[string]any{
				"type":    "function_call_output",
				"call_id": resp.ID,
				"output":  string(outJSON),
			},
		}); err != nil {
			return err
		}
	}
	return s.sendJSON(map[string]any{"type": "response.create"})
}

func (s *OpenAIRealtimeSession) sendJSON(v any) error {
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

// Events returns the normalized server event stream.
func (s *OpenAIRealtimeSession) Events() <-chan LiveEvent {
	return s.events
}

// ResumptionHandle returns the server session ID if one was reported.
func (s *OpenAIRealtimeSession) ResumptionHandle() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// Close shuts down the WebSocket connection and waits for the read loop to exit.
func (s *OpenAIRealtimeSession) Close() error {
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

func (s *OpenAIRealtimeSession) emit(ev LiveEvent) {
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

func (s *OpenAIRealtimeSession) emitError(text string) {
	clean := s.scrub(text)
	s.emit(LiveEvent{Kind: EventError, Err: errors.New(clean), ErrorText: clean})
}

func (s *OpenAIRealtimeSession) readLoop(conn *wsConn, done chan struct{}) {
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
			if !wasClosed && !(errors.As(err, &closeErr) && closeErr.clean()) {
				s.emitError(err.Error())
			}
			return
		}
		s.handleServerPayload(data)
	}
}

type openAIServerMessage struct {
	Type       string `json:"type"`
	Delta      string `json:"delta,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	CallID     string `json:"call_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Arguments  string `json:"arguments,omitempty"`
	Session    *struct {
		ID string `json:"id,omitempty"`
	} `json:"session,omitempty"`
	Response *struct {
		Status string `json:"status,omitempty"`
		Usage  *struct {
			TotalTokens       int `json:"total_tokens,omitempty"`
			InputTokens       int `json:"input_tokens,omitempty"`
			OutputTokens      int `json:"output_tokens,omitempty"`
			InputTokenDetails *struct {
				TextTokens  int `json:"text_tokens,omitempty"`
				AudioTokens int `json:"audio_tokens,omitempty"`
				ImageTokens int `json:"image_tokens,omitempty"`
			} `json:"input_token_details,omitempty"`
			OutputTokenDetails *struct {
				TextTokens  int `json:"text_tokens,omitempty"`
				AudioTokens int `json:"audio_tokens,omitempty"`
			} `json:"output_token_details,omitempty"`
		} `json:"usage,omitempty"`
	} `json:"response,omitempty"`
	Error *struct {
		Type    string `json:"type,omitempty"`
		Code    string `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

func (s *OpenAIRealtimeSession) handleServerPayload(data []byte) {
	var msg openAIServerMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		s.emitError(fmt.Sprintf("decode realtime server message: %v", err))
		return
	}
	if msg.Session != nil && msg.Session.ID != "" {
		s.mu.Lock()
		s.sessionID = msg.Session.ID
		s.mu.Unlock()
	}

	switch msg.Type {
	case "session.created":
		// Server greets with session.created before acknowledging session.update.
	case "session.updated":
		s.readyOnce.Do(func() { close(s.ready) })
		s.emit(LiveEvent{Kind: EventSetupComplete})
	case "input_audio_buffer.speech_started":
		s.emit(LiveEvent{Kind: EventInterrupted})
	case "conversation.item.input_audio_transcription.completed":
		if msg.Transcript != "" {
			s.emit(LiveEvent{Kind: EventInputTranscript, Text: s.scrub(msg.Transcript)})
		}
	case "response.audio_transcript.delta", "response.output_audio_transcript.delta":
		if msg.Delta != "" {
			s.emit(LiveEvent{Kind: EventOutputTranscript, Text: s.scrub(msg.Delta)})
		}
	case "response.text.delta", "response.output_text.delta":
		if msg.Delta != "" {
			s.emit(LiveEvent{Kind: EventText, Text: s.scrub(msg.Delta)})
		}
	case "response.audio.delta", "response.output_audio.delta":
		if msg.Delta != "" {
			raw, err := base64.StdEncoding.DecodeString(msg.Delta)
			if err != nil {
				s.emitError("realtime server sent audio that is not base64")
				return
			}
			s.emit(LiveEvent{
				Kind:          EventAudioChunk,
				Audio:         raw,
				AudioMimeType: fmt.Sprintf("audio/pcm;rate=%d", s.dialect.outputSampleRate),
			})
		}
	case "response.function_call_arguments.done":
		if msg.Name != "" {
			args := json.RawMessage(msg.Arguments)
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			s.emit(LiveEvent{
				Kind: EventToolCall,
				ToolCalls: []ToolCall{{
					ID:   msg.CallID,
					Name: msg.Name,
					Args: args,
				}},
			})
		}
	case "response.done":
		if msg.Response != nil && msg.Response.Usage != nil {
			u := msg.Response.Usage
			usage := &LiveUsage{
				PromptTokens:   u.InputTokens,
				ResponseTokens: u.OutputTokens,
				TotalTokens:    u.TotalTokens,
			}
			if u.InputTokenDetails != nil {
				usage.TextInputTokens = u.InputTokenDetails.TextTokens
				usage.AudioInputTokens = u.InputTokenDetails.AudioTokens
				usage.VideoInputTokens = u.InputTokenDetails.ImageTokens
			}
			if u.OutputTokenDetails != nil {
				usage.TextOutputTokens = u.OutputTokenDetails.TextTokens
				usage.AudioOutputTokens = u.OutputTokenDetails.AudioTokens
			}
			s.emit(LiveEvent{Kind: EventUsageMetadata, Usage: usage})
		}
		s.emit(LiveEvent{Kind: EventTurnComplete})
	case "error":
		errText := "realtime server error"
		if msg.Error != nil {
			if msg.Error.Message != "" {
				errText = msg.Error.Message
			} else if msg.Error.Type != "" {
				errText = msg.Error.Type
			}
		}
		s.emitError(errText)
	}
}
