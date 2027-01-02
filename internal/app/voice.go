package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// voiceToolRefused is the notification for a tool call the model made.
const voiceToolRefused = "tool_refused"

// VoiceStartRequest configures an opt-in live voice session on the host.
type VoiceStartRequest struct {
	// Endpoint receives the API key and raw audio, Audio is the only thing a
	// session listens to, and Notify sees its events. None can come from an RPC.
	Endpoint string                         `json:"-"`
	Audio    voice.AudioSource              `json:"-"`
	Notify   func(voice.RunnerNotification) `json:"-"`
	// offline replaces the provider with a session that sends nothing, so it
	// needs no key and is not metered.
	offline voice.LiveSession

	Provider          string `json:"provider,omitempty"`
	Model             string `json:"model,omitempty"`
	SystemInstruction string `json:"system_instruction,omitempty"`
	VoiceName         string `json:"voice_name,omitempty"`
	ResumptionHandle  string `json:"resumption_handle,omitempty"`
}

// VoiceTranscribeRequest transcribes base64-encoded PCM16LE audio using either
// a keyless loopback OpenAI-compatible STT endpoint or an isolated local speech
// worker subprocess.
type VoiceTranscribeRequest struct {
	PCMBase64   string `json:"pcm_base64"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	LoopbackURL string `json:"loopback_url,omitempty"`
	Model       string `json:"model,omitempty"`
	Language    string `json:"language,omitempty"`
	// The worker is a program to execute, so only the local CLI may name it.
	WorkerCmd  string   `json:"-"`
	WorkerArgs []string `json:"-"`
}

// VoiceTranscribeResult is the redacted transcription returned by local STT.
type VoiceTranscribeResult struct {
	Text string `json:"text"`
}

// VoiceStatus reports the live voice session state in memory.
type VoiceStatus struct {
	Active           bool            `json:"active"`
	Generation       uint64          `json:"generation,omitempty"`
	TurnState        voice.TurnState `json:"turn_state,omitempty"`
	ResumptionHandle string          `json:"resumption_handle,omitempty"`
	LastTranscript   string          `json:"last_transcript,omitempty"`
	LastError        string          `json:"last_error,omitempty"`
	MeteredNanoUSD   int64           `json:"metered_nano_usd,omitempty"`
}

type voiceState struct {
	mu               sync.Mutex
	active           bool
	runner           *voice.LiveRunner
	send             func(context.Context, string) error
	cancel           context.CancelFunc
	done             chan struct{}
	resumptionHandle string
	lastTranscript   string
	lastError        string
	meteredNanoUSD   int64

	// newSession stands in for the Gemini Live connection in tests.
	newSession func(voice.GeminiLiveConfig) voice.LiveSession
}

func (v *voiceState) activeCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.active {
		return 1
	}
	return 0
}

// voiceTranscribeRPCTimeout bounds jarvis.voice.transcribe. The host answers
// jarvis ops one at a time, so a slow speech server would otherwise hold up
// run controls, cancellation included. The CLI's own --timeout applies there.
const voiceTranscribeRPCTimeout = 10 * time.Second

func (a *App) configureVoice(register opRegistrar) error {
	if err := register("jarvis.voice.start", handler(func(ctx context.Context, p VoiceStartRequest) (VoiceStatus, error) {
		return a.StartVoice(ctx, p)
	})); err != nil {
		return err
	}
	if err := register("jarvis.voice.stop", handler(func(_ context.Context, _ empty) (VoiceStatus, error) {
		return a.StopVoice(), nil
	})); err != nil {
		return err
	}
	if err := register("jarvis.voice.status", handler(func(_ context.Context, _ empty) (VoiceStatus, error) {
		return a.VoiceStatus(), nil
	})); err != nil {
		return err
	}
	return register("jarvis.voice.transcribe", handler(func(ctx context.Context, p VoiceTranscribeRequest) (VoiceTranscribeResult, error) {
		ctx, cancel := context.WithTimeout(ctx, voiceTranscribeRPCTimeout)
		defer cancel()
		text, err := a.TranscribeLocal(ctx, p)
		return VoiceTranscribeResult{Text: text}, err
	}))
}

// scrubVoiceText redacts resolved credentials from voice transcripts and error
// strings. It cannot recognise other sensitive speech, such as a member's data.
func (a *App) scrubVoiceText(text string) string {
	scrubber := a.newScrubber()
	llmrouter.WatchKeyEnv(scrubber, "DASHSCOPE_API_KEY")
	return scrubber.Clean(text)
}

// AdmitVoiceOp enforces Jarvis's default-deny host-plane classification and
// OpHumanOnly boundaries for actions triggered by a voice session. Voice input
// never bypasses OpHumanOnly approval gates.
func (a *App) AdmitVoiceOp(op string, params json.RawMessage) *serve.Error {
	return a.AdmitAgent(op, params, false, AgentModeDefault)
}

// meteredAudio marks the session as having unreported usage for every chunk
// that goes out.
type meteredAudio struct {
	voice.AudioSource
	meter *liveMeter
}

func (m meteredAudio) NextChunk(ctx context.Context) ([]byte, int, error) {
	pcm, rate, err := m.AudioSource.NextChunk(ctx)
	if len(pcm) > 0 {
		m.meter.touch()
	}
	return pcm, rate, err
}

// StartVoice opens an opt-in live voice session over req.Audio. Usage is
// metered against the campaign ledger, and a session that cannot be metered
// does not start or does not go on. The app captures no microphone or screen
// and plays no audio, so without an audio source there is nothing to start.
func (a *App) StartVoice(ctx context.Context, req VoiceStartRequest) (VoiceStatus, error) {
	if err := a.ctx.Err(); err != nil {
		return VoiceStatus{}, err
	}
	if req.Audio == nil {
		return VoiceStatus{}, errors.New("no audio source: this host captures no microphone; pipe PCM16LE audio to jarvis voice --mode live --audio-in -")
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = voice.LiveProviderGemini
	}
	spec, ok := voice.LookupLiveProvider(provider)
	if !ok {
		return VoiceStatus{}, fmt.Errorf("live provider must be one of %s", strings.Join(voice.LiveProviders(), ", "))
	}
	req.Provider = spec.Name
	if req.Endpoint == "" {
		req.Endpoint = spec.DefaultEndpoint
	}
	if req.Model == "" {
		req.Model = spec.DefaultModel
	}
	if err := voice.ValidateLiveEndpointForProvider(req.Provider, req.Endpoint); err != nil {
		return VoiceStatus{}, err
	}
	if err := voice.ValidateLiveModelForProvider(req.Provider, req.Model); err != nil {
		return VoiceStatus{}, err
	}

	runCtx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})
	a.voice.mu.Lock()
	if a.voice.active {
		a.voice.mu.Unlock()
		cancel()
		return VoiceStatus{}, errors.New("a live voice session is already active")
	}
	a.voice.active, a.voice.cancel, a.voice.done = true, cancel, done
	a.voice.resumptionHandle = req.ResumptionHandle
	a.voice.lastTranscript, a.voice.lastError, a.voice.meteredNanoUSD = "", "", 0
	a.voice.mu.Unlock()

	finish := func(err error) {
		cancel()
		a.voice.mu.Lock()
		// Being stopped, or reaching the app's own deadline, is not a failure.
		stopped := errors.Is(err, context.Canceled) || (a.ctx.Err() != nil && errors.Is(err, a.ctx.Err()))
		if err != nil && !stopped {
			a.voice.lastError = a.scrubVoiceText(err.Error())
		}
		a.voice.active, a.voice.runner, a.voice.send, a.voice.cancel = false, nil, nil, nil
		a.voice.mu.Unlock()
		close(done)
	}

	// Connecting ends with the caller or with StopVoice, whichever comes first.
	stop := context.AfterFunc(ctx, cancel)
	session, meter, err := a.connectVoice(runCtx, req)
	if err == nil && !stop() {
		err = errors.Join(ctx.Err(), session.Close(), meter.close(ctx))
	}
	stop()
	if err != nil {
		err = errors.New(a.scrubVoiceText(err.Error()))
		finish(err)
		return VoiceStatus{}, err
	}

	runner := voice.NewLiveRunner(voice.LiveRunnerConfig{
		Session:     session,
		AudioSource: meteredAudio{AudioSource: req.Audio, meter: meter},
		OnUsage: func(uCtx context.Context, u voice.LiveUsage) error {
			charge, err := meter.charge(uCtx, liveMediaUsage(u))
			a.voice.mu.Lock()
			a.voice.meteredNanoUSD += charge
			a.voice.mu.Unlock()
			return err
		},
		// No tool is declared to the model. A call it makes anyway is refused
		// by the agent policy, or because nothing here dispatches it.
		OnToolCall: func(_ context.Context, call voice.ToolCall) (map[string]any, error) {
			if req.Notify != nil {
				req.Notify(voice.RunnerNotification{Kind: voiceToolRefused, Text: a.scrubVoiceText(call.Name)})
			}
			if refusal := a.AdmitVoiceOp(call.Name, call.Args); refusal != nil {
				return nil, fmt.Errorf("%s: %s", refusal.Code, refusal.Message)
			}
			return nil, fmt.Errorf("voice tool %q requires host dispatch", call.Name)
		},
		OnNotify: func(n voice.RunnerNotification) {
			n.Text = a.scrubVoiceText(n.Text)
			if n.Err != nil {
				n.Err = errors.New(a.scrubVoiceText(n.Err.Error()))
			}
			switch n.Kind {
			case string(voice.EventAudioChunk), string(voice.EventOutputTranscript), string(voice.EventText):
				meter.touch()
			}
			a.voice.mu.Lock()
			a.voice.resumptionHandle = cmp.Or(session.ResumptionHandle(), a.voice.resumptionHandle)
			a.voice.lastTranscript = cmp.Or(n.Text, a.voice.lastTranscript)
			if n.Err != nil {
				a.voice.lastError = n.Err.Error()
			}
			a.voice.mu.Unlock()
			if req.Notify != nil {
				req.Notify(n)
			}
		},
	})
	a.voice.mu.Lock()
	a.voice.runner = runner
	a.voice.send = func(ctx context.Context, text string) error {
		meter.touch()
		return session.SendText(ctx, text, true)
	}
	a.voice.mu.Unlock()

	go func() {
		err := runner.Run(runCtx)
		if cerr := meter.close(runCtx); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close live voice budget: %w", cerr))
		}
		finish(err)
	}()
	return a.VoiceStatus(), nil
}

// connectVoice reserves budget first, so an exhausted or unreadable campaign
// ledger refuses the session before anything is sent.
func (a *App) connectVoice(ctx context.Context, req VoiceStartRequest) (voice.LiveSession, *liveMeter, error) {
	if req.offline != nil {
		return req.offline, nil, req.offline.Connect(ctx)
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = voice.LiveProviderGemini
	}
	if provider == voice.LiveProviderFixture {
		session := voice.NewFixtureLiveSession(voice.LiveSessionConfig{
			Model:             req.Model,
			SystemInstruction: req.SystemInstruction,
			VoiceName:         req.VoiceName,
			Scrubber:          a.scrubVoiceText,
		})
		return session, nil, session.Connect(ctx)
	}
	secret, err := a.voiceCredentialForProvider(provider, req.Endpoint)
	if err != nil {
		return nil, nil, err
	}
	apiKey, err := secret.Reveal()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve %s credential: %w", provider, err)
	}
	ledger, err := openCampaignLedger(ctx, a.cfg.Root)
	if err != nil {
		return nil, nil, fmt.Errorf("open campaign ledger: %w", err)
	}
	meter, err := newLiveMeterForProvider(ctx, ledger, provider, req.Model)
	if err != nil {
		return nil, nil, err
	}
	cfg := voice.LiveSessionConfig{
		Endpoint:          req.Endpoint,
		Model:             req.Model,
		APIKey:            apiKey,
		SystemInstruction: req.SystemInstruction,
		VoiceName:         req.VoiceName,
		ResumptionHandle:  req.ResumptionHandle,
		Scrubber:          a.scrubVoiceText,
	}
	var session voice.LiveSession
	if a.voice.newSession != nil {
		session = a.voice.newSession(cfg)
	} else {
		session, err = voice.NewLiveSession(provider, cfg)
		if err != nil {
			return nil, nil, errors.Join(err, meter.close(ctx))
		}
	}
	if err := session.Connect(ctx); err != nil {
		return nil, nil, errors.Join(err, session.Close(), meter.close(ctx))
	}
	return session, meter, nil
}

// voiceCredential returns the Gemini key bound to the live endpoint's host.
func (a *App) voiceCredential(endpoint string) (credentials.Secret, error) {
	return a.voiceCredentialForProvider(voice.LiveProviderGemini, endpoint)
}

// voiceCredentialForProvider returns the provider key bound to the live
// endpoint's host. Each vendor's key is only sent to that vendor's allowlisted
// host; a loopback relay requires its own explicit host-bound key.
func (a *App) voiceCredentialForProvider(provider, endpoint string) (credentials.Secret, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		provider = voice.LiveProviderGemini
	}
	spec, ok := voice.LookupLiveProvider(provider)
	if !ok {
		return credentials.Secret{}, fmt.Errorf("live voice: unknown provider %q", provider)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return credentials.Secret{}, errors.New("invalid live endpoint URL")
	}
	scheme := "https"
	if strings.EqualFold(u.Scheme, "ws") {
		scheme = "http"
	}
	httpEndpoint := scheme + "://" + u.Host

	var secret credentials.Secret
	switch provider {
	case voice.LiveProviderGemini:
		secret, err = llmrouter.Credential(a.credentials, llmrouter.Target{Provider: llmrouter.Gemini, Endpoint: httpEndpoint})
	case voice.LiveProviderOpenAI:
		secret, err = llmrouter.Credential(a.credentials, llmrouter.Target{Provider: llmrouter.OpenAI, Endpoint: httpEndpoint})
	case voice.LiveProviderQwen:
		secret, err = llmrouter.Credential(a.credentials, llmrouter.Target{Provider: llmrouter.OpenAICompat, Endpoint: httpEndpoint})
		if (err != nil || !secret.Present()) && slices.ContainsFunc(spec.AllowedHosts, func(allowed string) bool {
			return strings.EqualFold(u.Hostname(), allowed)
		}) {
			secret, err = llmrouter.Credential(a.credentials, llmrouter.Target{
				Provider: llmrouter.OpenAICompat,
				Endpoint: httpEndpoint,
				KeyEnv:   "DASHSCOPE_API_KEY",
			})
		}
	default:
		return credentials.Secret{}, fmt.Errorf("live voice: provider %q does not use remote credentials", provider)
	}
	if err != nil {
		return credentials.Secret{}, fmt.Errorf("live voice: %w", err)
	}
	if !secret.Present() {
		return credentials.Secret{}, fmt.Errorf("live voice: no %s key is bound to %s", provider, u.Host)
	}
	return secret, nil
}

// sendVoiceText sends one written turn to the live session that owner names by
// its done channel.
func (a *App) sendVoiceText(ctx context.Context, owner <-chan struct{}, text string) error {
	a.voice.mu.Lock()
	send := a.voice.send
	current := a.voice.done == owner
	a.voice.mu.Unlock()
	if send == nil || !current {
		return errors.New("the live voice session has ended")
	}
	if err := send(ctx, text); err != nil {
		return errors.New(a.scrubVoiceText(err.Error()))
	}
	return nil
}

// StopVoice ends the active live voice session, if any, and waits for its
// audio and event goroutines to exit.
func (a *App) StopVoice() VoiceStatus {
	a.voice.mu.Lock()
	cancel := a.voice.cancel
	done := a.voice.done
	a.voice.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
	return a.VoiceStatus()
}

// VoiceDone is closed when the latest live voice session has ended.
func (a *App) VoiceDone() <-chan struct{} {
	a.voice.mu.Lock()
	defer a.voice.mu.Unlock()
	return a.voice.done
}

// VoiceStatus returns a snapshot of the current live voice session state.
func (a *App) VoiceStatus() VoiceStatus {
	a.voice.mu.Lock()
	defer a.voice.mu.Unlock()
	st := VoiceStatus{
		Active:           a.voice.active,
		ResumptionHandle: a.voice.resumptionHandle,
		LastTranscript:   a.voice.lastTranscript,
		LastError:        a.voice.lastError,
		MeteredNanoUSD:   a.voice.meteredNanoUSD,
	}
	if a.voice.runner != nil {
		st.Generation = a.voice.runner.Generation()
		st.TurnState = a.voice.runner.TurnState()
	}
	return st
}

// TranscribeLocal transcribes PCM16LE audio locally using either a keyless
// loopback OpenAI-compatible STT server or an isolated local speech worker.
func (a *App) TranscribeLocal(ctx context.Context, req VoiceTranscribeRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	hasWorker, hasURL := strings.TrimSpace(req.WorkerCmd) != "", strings.TrimSpace(req.LoopbackURL) != ""
	if hasWorker && hasURL {
		return "", errors.New("choose one local STT backend: a loopback URL or a worker")
	}
	if base64.StdEncoding.DecodedLen(len(req.PCMBase64)) > voice.MaxPCMBytes+2 {
		return "", fmt.Errorf("audio is larger than %d bytes", voice.MaxPCMBytes)
	}
	if strings.TrimSpace(req.PCMBase64) == "" {
		return "", errors.New("pcm_base64 is required")
	}
	pcm, err := base64.StdEncoding.DecodeString(req.PCMBase64)
	if err != nil {
		return "", fmt.Errorf("invalid pcm_base64: %w", err)
	}
	rate := cmp.Or(req.SampleRate, voice.TargetSampleRate)
	if err := voice.ValidatePCM16LE(pcm, rate); err != nil {
		return "", err
	}

	var transcriber voice.Transcriber
	switch {
	case hasWorker:
		w, err := voice.NewSubprocessTranscriber(voice.SubprocessSTTConfig{
			Command: req.WorkerCmd,
			Args:    req.WorkerArgs,
		})
		if err != nil {
			return "", err
		}
		defer w.Close()
		transcriber = w
	case hasURL:
		l, err := voice.NewLoopbackSTT(voice.LoopbackSTTConfig{
			BaseURL:  req.LoopbackURL,
			Model:    req.Model,
			Language: req.Language,
		})
		if err != nil {
			return "", err
		}
		transcriber = l
	default:
		return "", errors.New("local STT needs a backend: loopback_url, or --stt-worker on the CLI")
	}

	text, err := transcriber.Transcribe(ctx, pcm, rate)
	if err != nil {
		return "", errors.New(a.scrubVoiceText(err.Error()))
	}
	return a.scrubVoiceText(text), nil
}

// VoiceTranscribeStreamRequest configures continuous local STT segmented by
// pure-Go EnergyVAD.
type VoiceTranscribeStreamRequest struct {
	Audio        io.Reader
	SampleRate   int
	LoopbackURL  string
	Model        string
	Language     string
	WorkerCmd    string
	WorkerArgs   []string
	VADConfig    voice.EnergyVADConfig
	OnTranscript func(VoiceTranscribeResult) error
}

// TranscribeStream reads a continuous mono PCM16LE stream, segments spoken
// utterances with EnergyVAD, filters silent segments with HeardSpeech, cleans
// non-speech tags with CleanTranscript, scrubs credentials, and invokes
// OnTranscript as each utterance completes without waiting for EOF.
func (a *App) TranscribeStream(ctx context.Context, req VoiceTranscribeStreamRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if req.Audio == nil {
		return errors.New("audio reader is required")
	}
	hasWorker, hasURL := strings.TrimSpace(req.WorkerCmd) != "", strings.TrimSpace(req.LoopbackURL) != ""
	if hasWorker && hasURL {
		return errors.New("choose one local STT backend: a loopback URL or a worker")
	}
	rate := cmp.Or(req.SampleRate, voice.TargetSampleRate)
	if err := voice.ValidatePCM16LE(nil, rate); err != nil {
		return err
	}

	var transcriber voice.Transcriber
	switch {
	case hasWorker:
		w, err := voice.NewSubprocessTranscriber(voice.SubprocessSTTConfig{
			Command: req.WorkerCmd,
			Args:    req.WorkerArgs,
		})
		if err != nil {
			return err
		}
		defer w.Close()
		transcriber = w
	case hasURL:
		l, err := voice.NewLoopbackSTT(voice.LoopbackSTTConfig{
			BaseURL:  req.LoopbackURL,
			Model:    req.Model,
			Language: req.Language,
		})
		if err != nil {
			return err
		}
		transcriber = l
	default:
		return errors.New("local STT needs a backend: loopback_url, or --stt-worker on the CLI")
	}

	vadCfg := req.VADConfig
	vadCfg.SampleRate = rate
	vad := voice.NewEnergyVAD(vadCfg)

	emitSegment := func(pcm []byte) error {
		if !voice.HeardSpeech(pcm, rate) {
			return nil
		}
		text, err := transcriber.Transcribe(ctx, pcm, rate)
		if err != nil {
			return errors.New(a.scrubVoiceText(err.Error()))
		}
		text = voice.CleanTranscript(text)
		text = a.scrubVoiceText(text)
		if text == "" {
			return nil
		}
		if req.OnTranscript != nil {
			return req.OnTranscript(VoiceTranscribeResult{Text: text})
		}
		return nil
	}

	chunkBytes := 2 * max(rate/50, 1) // 20ms frame
	buf := make([]byte, chunkBytes)
	var carry byte
	hasCarry := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := req.Audio.Read(buf)
		if n > 0 {
			var chunk []byte
			if hasCarry {
				chunk = make([]byte, 0, n+1)
				chunk = append(chunk, carry)
				chunk = append(chunk, buf[:n]...)
				hasCarry = false
			} else {
				chunk = buf[:n]
			}
			if len(chunk)%2 != 0 {
				carry = chunk[len(chunk)-1]
				hasCarry = true
				chunk = chunk[:len(chunk)-1]
			}
			if len(chunk) > 0 {
				for _, seg := range vad.ProcessChunk(chunk) {
					if err := emitSegment(seg); err != nil {
						return err
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if hasCarry {
					return errors.New("audio input ends in the middle of a 16-bit sample")
				}
				if tail := vad.Flush(); len(tail) > 0 {
					if err := emitSegment(tail); err != nil {
						return err
					}
				}
				return nil
			}
			return fmt.Errorf("read audio input: %w", readErr)
		}
	}
}
