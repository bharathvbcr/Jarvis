package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/voice"
)

func runVoice(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*voiceFlags)
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{Root: absRoot})
	if err != nil {
		return err
	}
	defer a.Close()

	mode := strings.ToLower(strings.TrimSpace(opts.mode))
	switch mode {
	case "", "stt":
		if opts.stream {
			return runVoiceSTTStream(ctx, a, opts, resolve, stdin, stdout)
		}
		pcm, err := readAudioInput(opts.audioIn, resolve, stdin)
		if err != nil {
			return err
		}
		text, err := a.TranscribeLocal(ctx, app.VoiceTranscribeRequest{
			PCMBase64:   base64.StdEncoding.EncodeToString(pcm),
			SampleRate:  opts.sampleRate,
			LoopbackURL: opts.sttURL,
			Model:       opts.sttModel,
			WorkerCmd:   opts.sttWorker,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, app.VoiceTranscribeResult{Text: text})

	case "live":
		in, closeIn, err := openAudioInput(opts.audioIn, resolve, stdin)
		if err != nil {
			return err
		}
		defer closeIn()
		source, err := voice.NewPCMReaderSource(in, opts.sampleRate)
		if err != nil {
			return &exitError{code: exitUsage, err: err}
		}
		var out sync.Mutex
		_, err = a.StartVoice(ctx, app.VoiceStartRequest{
			Audio:            source,
			LiveProvider:     opts.liveProvider,
			Provider:         opts.provider,
			BaseURL:          opts.baseURL,
			Endpoint:         opts.liveEndpoint,
			Model:            opts.liveModel,
			STTURL:           opts.sttURL,
			STTModel:         opts.sttModel,
			STTWorkerCmd:     opts.sttWorker,
			ResumptionHandle: opts.resumeHandle,
			Notify: func(n voice.RunnerNotification) {
				if n.Text == "" {
					return
				}
				out.Lock()
				defer out.Unlock()
				_ = json.NewEncoder(stdout).Encode(voiceLine{Kind: n.Kind, TurnState: n.TurnState, Action: n.Action, Text: n.Text})
			},
		})
		if err != nil {
			return err
		}
		select {
		case <-a.VoiceDone():
		case <-ctx.Done():
		}
		status := a.StopVoice()
		out.Lock()
		defer out.Unlock()
		if err := writeJSON(stdout, status); err != nil {
			return err
		}
		if status.LastError != "" {
			return errors.New(status.LastError)
		}
		return nil

	default:
		return &exitError{code: exitUsage, err: fmt.Errorf("voice --mode must be stt or live, got %q", opts.mode)}
	}
}

func runVoiceSTTStream(ctx context.Context, a *app.App, opts *voiceFlags, resolve func(string) string, stdin io.Reader, stdout io.Writer) error {
	in, closeIn, err := openAudioInput(opts.audioIn, resolve, stdin)
	if err != nil {
		return err
	}
	defer closeIn()

	sampleRate := opts.sampleRate
	if sampleRate <= 0 {
		sampleRate = voice.TargetSampleRate
	}
	if err := voice.ValidatePCM16LE(nil, sampleRate); err != nil {
		return &exitError{code: exitUsage, err: err}
	}

	transcriber, closeTranscriber, err := a.NewLocalTranscriber(opts.sttURL, opts.sttModel, "", opts.sttWorker, nil)
	if err != nil {
		return err
	}
	if closeTranscriber != nil {
		defer closeTranscriber()
	}

	vad := voice.NewEnergyVAD(voice.EnergyVADConfig{SampleRate: voice.TargetSampleRate})
	enc := json.NewEncoder(stdout)
	chunkBytes := 2 * (sampleRate / 10) // 100ms chunks
	if chunkBytes < 2 {
		chunkBytes = 2
	}
	buf := make([]byte, chunkBytes)
	var leftover []byte
	var pending string

	emitUtterance := func(utt []byte, forceFlush bool) error {
		if len(utt) > 0 && voice.HeardSpeech(utt, voice.TargetSampleRate, 0, 0) {
			raw, err := transcriber.Transcribe(ctx, utt, voice.TargetSampleRate)
			if err != nil {
				return errors.New(a.ScrubVoiceText(err.Error()))
			}
			cleaned := voice.CleanTranscript(a.ScrubVoiceText(raw))
			if cleaned != "" {
				if pending != "" {
					pending += " " + cleaned
				} else {
					pending = cleaned
				}
			}
		}
		if pending == "" {
			return nil
		}
		if forceFlush || voice.LooksFinished(pending) {
			text := pending
			pending = ""
			return enc.Encode(app.VoiceTranscribeResult{Text: text})
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			chunk := append(leftover, buf[:n]...)
			if len(chunk)%2 != 0 {
				leftover = append([]byte(nil), chunk[len(chunk)-1])
				chunk = chunk[:len(chunk)-1]
			} else {
				leftover = nil
			}
			if len(chunk) > 0 {
				resampled, err := voice.ResamplePCM16LE(chunk, sampleRate, voice.TargetSampleRate)
				if err != nil {
					return err
				}
				for _, utt := range vad.Push(resampled) {
					if err := emitUtterance(utt, false); err != nil {
						return err
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if len(leftover) != 0 {
					return errors.New("audio input ends in the middle of a 16-bit sample")
				}
				if err := emitUtterance(vad.Flush(), true); err != nil {
					return err
				}
				return nil
			}
			return readErr
		}
	}
}

// voiceLine is one JSON line of a live session's transcript on stdout.
type voiceLine struct {
	Kind      string                 `json:"kind"`
	TurnState voice.TurnState        `json:"turn_state,omitempty"`
	Action    voice.TranscriptAction `json:"action,omitempty"`
	Text      string                 `json:"text"`
}

func openAudioInput(path string, resolve func(string) string, stdin io.Reader) (io.Reader, func(), error) {
	trimmed := strings.TrimSpace(path)
	switch trimmed {
	case "":
		return nil, nil, &exitError{code: exitUsage, err: errors.New("voice --audio-in is required (path to a PCM16LE file, or - for stdin)")}
	case "-":
		return stdin, func() {}, nil
	}
	f, err := os.Open(resolve(trimmed))
	if err != nil {
		return nil, nil, err
	}
	return f, func() { _ = f.Close() }, nil
}

func readAudioInput(path string, resolve func(string) string, stdin io.Reader) ([]byte, error) {
	in, closeIn, err := openAudioInput(path, resolve, stdin)
	if err != nil {
		return nil, err
	}
	defer closeIn()
	pcm, err := io.ReadAll(io.LimitReader(in, voice.MaxPCMBytes+1))
	if err != nil {
		return nil, err
	}
	if len(pcm) > voice.MaxPCMBytes {
		return nil, fmt.Errorf("audio input is larger than %d bytes; split it", voice.MaxPCMBytes)
	}
	return pcm, nil
}
