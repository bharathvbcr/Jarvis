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
			in, closeIn, err := openAudioInput(opts.audioIn, resolve, stdin)
			if err != nil {
				return err
			}
			defer closeIn()
			enc := json.NewEncoder(stdout)
			return a.TranscribeStream(ctx, app.VoiceTranscribeStreamRequest{
				Audio:       in,
				SampleRate:  opts.sampleRate,
				LoopbackURL: opts.sttURL,
				Model:       opts.sttModel,
				WorkerCmd:   opts.sttWorker,
				OnTranscript: func(res app.VoiceTranscribeResult) error {
					return enc.Encode(res)
				},
			})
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
			Provider:         opts.liveProvider,
			Audio:            source,
			Endpoint:         opts.liveEndpoint,
			Model:            opts.liveModel,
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
