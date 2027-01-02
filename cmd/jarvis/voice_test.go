package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/voice"
)

func voiceCommand(t *testing.T, stdin io.Reader, args ...string) (string, error) {
	t.Helper()
	spec := findCommandByName("voice")
	fs := flag.NewFlagSet("voice", flag.ContinueOnError)
	opts := spec.flags(fs)
	if err := fs.Parse(append([]string{"--root", t.TempDir()}, args...)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runVoice(context.Background(), opts, nil, stdin, &out, io.Discard)
	return out.String(), err
}

func TestVoiceTranscribesStdin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "check member balance"})
	}))
	defer srv.Close()
	out, err := voiceCommand(t, bytes.NewReader(make([]byte, 320)), "--audio-in", "-", "--stt-url", srv.URL)
	if err != nil || !strings.Contains(out, "check member balance") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestVoiceRefusesMissingOrOversizedAudio(t *testing.T) {
	for _, mode := range []string{"stt", "live"} {
		_, err := voiceCommand(t, nil, "--mode", mode)
		var exit *exitError
		if !errors.As(err, &exit) || exit.code != exitUsage {
			t.Errorf("%s without --audio-in = %v, want a usage error", mode, err)
		}
	}
	// Input over the limit is refused, not silently cut short.
	_, err := voiceCommand(t, io.LimitReader(zeros{}, voice.MaxPCMBytes+2), "--audio-in", "-", "--stt-url", "http://127.0.0.1:1")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized audio = %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func synthStreamSilence(sampleRate int, d time.Duration) []byte {
	n := int(math.Round(float64(sampleRate) * d.Seconds()))
	return make([]byte, n*2)
}

func synthStreamSpeech(sampleRate int, d time.Duration, amplitude float64) []byte {
	n := int(math.Round(float64(sampleRate) * d.Seconds()))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		env := 0.55 + 0.45*math.Sin(2*math.Pi*4.0*t)
		v := amplitude * env * math.Sin(2*math.Pi*300*t)
		s := int16(math.Round(v * 32767))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	return buf
}

func TestVoiceSTTStreamSegmentsMultipleUtterances(t *testing.T) {
	replies := []string{
		"[Music] check member balance.",
		"[BLANK_AUDIO]",
		"click submit now.",
	}
	var idx atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		i := int(idx.Add(1) - 1)
		text := ""
		if i < len(replies) {
			text = replies[i]
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
	}))
	defer srv.Close()

	var stream []byte
	stream = append(stream, synthStreamSilence(16000, 200*time.Millisecond)...)
	stream = append(stream, synthStreamSpeech(16000, 400*time.Millisecond, 0.30)...)
	stream = append(stream, synthStreamSilence(16000, 800*time.Millisecond)...)
	stream = append(stream, synthStreamSpeech(16000, 350*time.Millisecond, 0.30)...)
	stream = append(stream, synthStreamSilence(16000, 800*time.Millisecond)...)
	stream = append(stream, synthStreamSpeech(16000, 400*time.Millisecond, 0.30)...)
	stream = append(stream, synthStreamSilence(16000, 800*time.Millisecond)...)

	out, err := voiceCommand(t, bytes.NewReader(stream), "--mode", "stt", "--stream", "--audio-in", "-", "--stt-url", srv.URL)
	if err != nil {
		t.Fatalf("voice --mode stt --stream failed: %v", err)
	}

	var got []string
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var res app.VoiceTranscribeResult
		if err := dec.Decode(&res); err != nil {
			t.Fatalf("decode JSON line: %v (raw=%q)", err, out)
		}
		got = append(got, res.Text)
	}
	if len(got) != 2 || got[0] != "check member balance." || got[1] != "click submit now." {
		t.Fatalf("streamed transcripts = %q, want 2 cleaned utterances (raw=%q)", got, out)
	}
}
