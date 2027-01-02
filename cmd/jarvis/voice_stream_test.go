package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

func synthCLIUtterance(sampleRate int, d time.Duration) []byte {
	n := int(int64(sampleRate) * int64(d) / int64(time.Second))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		env := 0.25 + 0.75*math.Abs(math.Sin(2*math.Pi*4.0*t))
		sample := 0.25 * env * math.Sin(2*math.Pi*300.0*t)
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(int16(math.Round(sample*32767.0))))
	}
	return buf
}

func TestVoiceStreamSTTEmitsJSONLinesBeforeEOF(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "first command"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "second command"})
	}))
	defer srv.Close()

	spec := findCommandByName("voice")
	fs := flag.NewFlagSet("voice", flag.ContinueOnError)
	opts := spec.flags(fs)
	if err := fs.Parse([]string{
		"--root", t.TempDir(),
		"--mode", "stt",
		"--stream",
		"--audio-in", "-",
		"--stt-url", srv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		err := runVoice(context.Background(), opts, nil, inR, outW, io.Discard)
		_ = outW.Close()
		errCh <- err
	}()

	scanner := bufio.NewScanner(outR)
	lineCh := make(chan string, 4)
	go func() {
		for scanner.Scan() {
			lineCh <- scanner.Text()
		}
		close(lineCh)
	}()

	speech := synthCLIUtterance(16000, 400*time.Millisecond)
	silence := make([]byte, 16000*2*900/1000) // 900ms > 700ms default hangover

	// Write utterance 1 + silence while keeping stdin open.
	if _, err := inW.Write(append(append([]byte{}, speech...), silence...)); err != nil {
		t.Fatalf("write utterance 1: %v", err)
	}

	// First JSON line must arrive before EOF on stdin.
	select {
	case line, ok := <-lineCh:
		if !ok {
			t.Fatal("stdout closed before first JSON line")
		}
		var res app.VoiceTranscribeResult
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			t.Fatalf("unmarshal line 1 %q: %v", line, err)
		}
		if res.Text != "first command" {
			t.Fatalf("line 1 text = %q, want %q", res.Text, "first command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first JSON line before EOF")
	}

	// Write utterance 2 + silence and close stdin.
	if _, err := inW.Write(append(append([]byte{}, speech...), silence...)); err != nil {
		t.Fatalf("write utterance 2: %v", err)
	}
	_ = inW.Close()

	select {
	case line, ok := <-lineCh:
		if !ok {
			t.Fatal("stdout closed before second JSON line")
		}
		var res app.VoiceTranscribeResult
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			t.Fatalf("unmarshal line 2 %q: %v", line, err)
		}
		if res.Text != "second command" {
			t.Fatalf("line 2 text = %q, want %q", res.Text, "second command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second JSON line")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("runVoice --stream: %v", err)
	}
}
