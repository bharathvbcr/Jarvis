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
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// voiceToolRefused is the notification for a tool call the model made.
const voiceToolRefused = "tool_refused"

// VoiceStartRequest configures an opt-in live voice session on the host.
// LiveProvider selects "gemini" (default) or "local" (local VAD/STT + llmrouter).
type VoiceStartRequest struct {
	// Endpoint receives the API key and raw audio, Audio is the only thing a
	// session listens to, and Notify sees its events. Local-only fields with
	// json:"-" cannot come from an RPC.
	Endpoint      string                         `json:"-"`
	BaseURL       string                         `json:"-"`
	STTWorkerCmd  string                         `json:"-"`
	STTWorkerArgs []string                       `json:"-"`
	Transcriber   voice.Transcriber              `json:"-"`
	Audio         voice.AudioSource              `json:"-"`
	Notify        func(voice.RunnerNotification) `json:"-"`
	// offline replaces the provider with a session that sends nothing, so it
	// needs no key and is not metered.
	offline voice.LiveSession

	LiveProvider      string `json:"live_provider,omitempty"`
	Provider          string `json:"provider,omitempty"`
	Model             string `json:"model,omitempty"`
	STTURL            string `json:"stt_url,omitempty"`
	STTModel          string `json:"stt_model,omitempty"`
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
	return scrubber.Clean(text)
}

// ScrubVoiceText redacts resolved credentials from voice text.
func (a *App) ScrubVoiceText(text string) string {
	return a.scrubVoiceText(text)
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
	liveProvider := strings.ToLower(strings.TrimSpace(req.LiveProvider))
	if liveProvider == "" {
		liveProvider = liveProviderGemini
	}
	if req.offline == nil {
		switch liveProvider {
		case liveProviderGemini:
			if req.Endpoint == "" {
				req.Endpoint = voice.DefaultGeminiLiveEndpoint
			}
			if req.Model == "" {
				req.Model = voice.DefaultGeminiLiveModel
			}
			if err := voice.ValidateLiveEndpoint(req.Endpoint); err != nil {
				return VoiceStatus{}, err
			}
			if err := voice.ValidateLiveModel(req.Model); err != nil {
				return VoiceStatus{}, err
			}
		case liveProviderLocal:
			// Local live sessions bypass Gemini endpoint/model validation and
			// instead validate through llmrouter and local STT in connectLocalVoice.
		default:
			return VoiceStatus{}, fmt.Errorf("live provider must be %s or %s", liveProviderGemini, liveProviderLocal)
		}
	}
	req.LiveProvider = liveProvider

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
	if strings.EqualFold(strings.TrimSpace(req.LiveProvider), liveProviderLocal) {
		return a.connectLocalVoice(ctx, req)
	}
	secret, err := a.voiceCredential(req.Endpoint)
	if err != nil {
		return nil, nil, err
	}
	apiKey, err := secret.Reveal()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve gemini credential: %w", err)
	}
	ledger, err := openCampaignLedger(ctx, a.cfg.Root)
	if err != nil {
		return nil, nil, fmt.Errorf("open campaign ledger: %w", err)
	}
	meter, err := newLiveMeter(ctx, ledger, llmrouter.Gemini, req.Model)
	if err != nil {
		return nil, nil, err
	}
	newSession := a.voice.newSession
	if newSession == nil {
		newSession = func(cfg voice.GeminiLiveConfig) voice.LiveSession { return voice.NewGeminiLiveSession(cfg) }
	}
	session := newSession(voice.GeminiLiveConfig{
		Endpoint:          req.Endpoint,
		Model:             req.Model,
		APIKey:            apiKey,
		SystemInstruction: req.SystemInstruction,
		VoiceName:         req.VoiceName,
		ResumptionHandle:  req.ResumptionHandle,
		Scrubber:          a.scrubVoiceText,
	})
	if err := session.Connect(ctx); err != nil {
		return nil, nil, errors.Join(err, session.Close(), meter.close(ctx))
	}
	return session, meter, nil
}

const maxLocalVoiceHistoryMessages = 40

func (a *App) connectLocalVoice(ctx context.Context, req VoiceStartRequest) (voice.LiveSession, *liveMeter, error) {
	target := a.ModelProfile().Planner.target()
	if rawProvider := strings.TrimSpace(req.Provider); rawProvider != "" {
		prov, model, err := llmrouter.ParseProvider(rawProvider)
		if err != nil {
			return nil, nil, err
		}
		if prov != "" && prov != target.Provider {
			target = llmrouter.Target{Provider: prov, Model: model}
		} else if model != "" {
			target.Model = model
		}
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		target.Model = model
	}
	if baseURL := strings.TrimSpace(req.BaseURL); baseURL != "" {
		target.Endpoint = baseURL
	}

	ledger, err := openCampaignLedger(ctx, a.cfg.Root)
	if err != nil {
		return nil, nil, fmt.Errorf("open campaign ledger: %w", err)
	}

	opened, err := llmrouter.Open(target, a.credentials, ledger, a.scrubVoiceText)
	if err != nil {
		return nil, nil, err
	}

	transcriber := req.Transcriber
	closeTranscriber := false
	if transcriber == nil && (strings.TrimSpace(req.STTWorkerCmd) != "" || strings.TrimSpace(req.STTURL) != "") {
		t, closeFn, err := a.NewLocalTranscriber(req.STTURL, req.STTModel, "", req.STTWorkerCmd, req.STTWorkerArgs)
		if err != nil {
			return nil, nil, err
		}
		transcriber = t
		closeTranscriber = closeFn != nil
	}

	var histMu sync.Mutex
	var history []llm.Message
	turnHandler := func(turnCtx context.Context, inputText string) (voice.LocalTurnResult, error) {
		histMu.Lock()
		msgs := make([]llm.Message, len(history), len(history)+1)
		copy(msgs, history)
		userMsg := llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: inputText}},
		}
		msgs = append(msgs, userMsg)
		histMu.Unlock()

		stream, err := opened.Provider.Stream(turnCtx, llm.Request{
			Model:    opened.Target.Model,
			System:   req.SystemInstruction,
			Messages: msgs,
		})
		if err != nil {
			return voice.LocalTurnResult{}, err
		}
		defer func() { _ = stream.Close() }()
		for {
			if _, err := stream.Next(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return voice.LocalTurnResult{}, err
			}
		}
		resp, err := stream.Response()
		if err != nil {
			return voice.LocalTurnResult{}, err
		}
		reply := strings.TrimSpace(resp.Message.Text())

		histMu.Lock()
		history = append(history, userMsg)
		if reply != "" {
			history = append(history, llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: reply}},
			})
		}
		if len(history) > maxLocalVoiceHistoryMessages {
			history = history[len(history)-maxLocalVoiceHistoryMessages:]
		}
		histMu.Unlock()

		return voice.LocalTurnResult{Text: reply}, nil
	}

	session := voice.NewLocalLiveSession(voice.LocalLiveConfig{
		Transcriber:      transcriber,
		TurnHandler:      turnHandler,
		Scrubber:         a.scrubVoiceText,
		CloseTranscriber: closeTranscriber,
	})
	if err := session.Connect(ctx); err != nil {
		return nil, nil, errors.Join(err, session.Close())
	}
	// opened.Provider already reserves and settles against the campaign ledger
	// with opened.Target.Provider (or runs zero-cost for local loopback servers),
	// so no Gemini liveMeter is attached.
	return session, nil, nil
}

// voiceCredential returns the Gemini key bound to the live endpoint's host. The
// workbench or GEMINI_API_KEY key is Google's: another host needs a key of its
// own, set for that host.
func (a *App) voiceCredential(endpoint string) (credentials.Secret, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return credentials.Secret{}, errors.New("invalid live endpoint URL")
	}
	scheme := "https"
	if strings.EqualFold(u.Scheme, "ws") {
		scheme = "http"
	}
	secret, err := llmrouter.Credential(a.credentials, llmrouter.Target{Provider: llmrouter.Gemini, Endpoint: scheme + "://" + u.Host})
	if err != nil {
		return credentials.Secret{}, fmt.Errorf("live voice: %w", err)
	}
	if !secret.Present() {
		return credentials.Secret{}, fmt.Errorf("live voice: no Gemini key is bound to %s", u.Host)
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

// NewLocalTranscriber constructs either a keyless loopback STT client or an
// isolated speech worker subprocess, refusing configurations that name both or
// neither.
func (a *App) NewLocalTranscriber(loopbackURL, model, language, workerCmd string, workerArgs []string) (voice.Transcriber, func() error, error) {
	hasWorker, hasURL := strings.TrimSpace(workerCmd) != "", strings.TrimSpace(loopbackURL) != ""
	if hasWorker && hasURL {
		return nil, nil, errors.New("choose one local STT backend: a loopback URL or a worker")
	}
	switch {
	case hasWorker:
		w, err := voice.NewSubprocessTranscriber(voice.SubprocessSTTConfig{
			Command: workerCmd,
			Args:    workerArgs,
		})
		if err != nil {
			return nil, nil, err
		}
		return w, w.Close, nil
	case hasURL:
		l, err := voice.NewLoopbackSTT(voice.LoopbackSTTConfig{
			BaseURL:  loopbackURL,
			Model:    model,
			Language: language,
		})
		if err != nil {
			return nil, nil, err
		}
		return l, nil, nil
	default:
		return nil, nil, errors.New("local STT needs a backend: loopback_url, or --stt-worker on the CLI")
	}
}

// TranscribeLocal transcribes PCM16LE audio locally using either a keyless
// loopback OpenAI-compatible STT server or an isolated local speech worker.
func (a *App) TranscribeLocal(ctx context.Context, req VoiceTranscribeRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.WorkerCmd) != "" && strings.TrimSpace(req.LoopbackURL) != "" {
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

	transcriber, closeFn, err := a.NewLocalTranscriber(req.LoopbackURL, req.Model, req.Language, req.WorkerCmd, req.WorkerArgs)
	if err != nil {
		return "", err
	}
	if closeFn != nil {
		defer closeFn()
	}

	text, err := transcriber.Transcribe(ctx, pcm, rate)
	if err != nil {
		return "", errors.New(a.scrubVoiceText(err.Error()))
	}
	return a.scrubVoiceText(text), nil
}
