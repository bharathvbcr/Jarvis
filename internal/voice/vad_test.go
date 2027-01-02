package voice

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

// synthPCM generates mono PCM16LE audio of duration d at sampleRate Hz with
// amplitude in [0, 1] and optional amplitude modulation (speech-like envelope).
func synthPCM(sampleRate int, d time.Duration, amp float64, modulated bool) []byte {
	n := int(int64(sampleRate) * int64(d) / int64(time.Second))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		env := 1.0
		if modulated {
			// Syllabic ~4 Hz amplitude modulation gives speech-like RMS variance.
			env = 0.25 + 0.75*math.Abs(math.Sin(2*math.Pi*4.0*t))
		}
		sample := amp * env * math.Sin(2*math.Pi*300.0*t)
		v := int16(math.Round(sample * 32767.0))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func TestEnergyVADAdaptiveNoiseFloorAndMultiUtterance(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{
		SampleRate:        16000,
		InitialNoiseFloor: 0.002,
		MinThreshold:      0.012,
		HangoverDuration:  400 * time.Millisecond,
		PreRollDuration:   200 * time.Millisecond,
	})

	// Feed low-level ambient hum below MinThreshold; noise floor should rise toward it.
	ambient := synthPCM(16000, 600*time.Millisecond, 0.008, false)
	if segs := vad.ProcessChunk(ambient); len(segs) != 0 {
		t.Fatalf("ambient noise emitted %d utterances, want 0", len(segs))
	}
	if vad.NoiseFloor() <= 0.002 {
		t.Fatalf("NoiseFloor() = %f, expected upward adaptation from 0.002", vad.NoiseFloor())
	}

	// Feed two modulated utterances separated by silence.
	speech1 := synthPCM(16000, 500*time.Millisecond, 0.25, true)
	silence := make([]byte, 16000*2*600/1000) // 600ms silence (> 400ms hangover)
	speech2 := synthPCM(16000, 400*time.Millisecond, 0.25, true)

	var stream []byte
	stream = append(stream, speech1...)
	stream = append(stream, silence...)
	stream = append(stream, speech2...)
	stream = append(stream, silence...)

	segs := vad.ProcessChunk(stream)
	if len(segs) != 2 {
		t.Fatalf("got %d utterances, want 2", len(segs))
	}
	for i, seg := range segs {
		if !HeardSpeech(seg, 16000) {
			t.Errorf("utterance %d rejected by HeardSpeech", i)
		}
		// Pre-roll + speech + hangover should exceed raw speech length.
		if len(seg) <= len(speech2) {
			t.Errorf("utterance %d length %d unexpectedly short (pre-roll missing?)", i, len(seg))
		}
	}
}

func TestEnergyVADSteadyNoiseEscape(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{
		SampleRate:             16000,
		InitialNoiseFloor:      0.004,
		MinThreshold:           0.012,
		SteadyNoiseDuration:    500 * time.Millisecond,
		SteadyNoiseCVThreshold: 0.15,
	})

	// Feed steady constant-amplitude fan/hum above threshold for 800ms.
	steady := synthPCM(16000, 800*time.Millisecond, 0.10, false)
	segs := vad.ProcessChunk(steady)
	if len(segs) != 0 {
		t.Fatalf("steady noise emitted %d utterances, want 0", len(segs))
	}
	if vad.InSpeech() {
		t.Fatal("VAD remained inSpeech after steady-noise escape")
	}
	if vad.NoiseFloor() < 0.05 {
		t.Fatalf("NoiseFloor() = %f, want absorbed steady noise level", vad.NoiseFloor())
	}
}

func TestEnergyVADMaxUtteranceCapAndFlush(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{
		SampleRate:           16000,
		PreRollDuration:      100 * time.Millisecond,
		MaxUtteranceDuration: 600 * time.Millisecond,
	})

	// Continuous modulated speech for 1 second must force-emit at max cap and leave remainder for Flush.
	longSpeech := synthPCM(16000, 1000*time.Millisecond, 0.25, true)
	segs := vad.ProcessChunk(longSpeech)
	if len(segs) != 1 {
		t.Fatalf("got %d segments from max cap, want 1", len(segs))
	}
	tail := vad.Flush()
	if len(tail) == 0 {
		t.Fatal("Flush() returned empty tail after remaining speech")
	}
}

func TestHeardSpeech(t *testing.T) {
	if HeardSpeech(nil, 16000) {
		t.Error("empty buffer should not be heard as speech")
	}
	if HeardSpeech(make([]byte, 16000), 16000) {
		t.Error("silence buffer should not be heard as speech")
	}
	// Very short 40ms click should be rejected.
	if HeardSpeech(synthPCM(16000, 40*time.Millisecond, 0.5, false), 16000) {
		t.Error("40ms click should not be heard as speech")
	}
	// 300ms modulated speech should be accepted.
	if !HeardSpeech(synthPCM(16000, 300*time.Millisecond, 0.2, true), 16000) {
		t.Error("300ms speech should be heard as speech")
	}
}

func TestCleanTranscript(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[BLANK_AUDIO]", ""},
		{"  [MUSIC] (applause) *cough* ♪ la la ♪  ", ""},
		{"...", ""},
		{"[MUSIC] check member balance (laughter)", "check member balance"},
		{"  open   the   account  page. ", "open the account page."},
	}
	for _, tc := range cases {
		if got := CleanTranscript(tc.in); got != tc.want {
			t.Errorf("CleanTranscript(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLooksFinished(t *testing.T) {
	finished := []string{
		"Check my balance.",
		"What is the total?",
		"Stop!",
		"open the settings page",
		"transfer fifty dollars",
	}
	for _, s := range finished {
		if !LooksFinished(s) {
			t.Errorf("LooksFinished(%q) = false, want true", s)
		}
	}

	unfinished := []string{
		"",
		"[BLANK_AUDIO]",
		"I want to...",
		"Check the balance,",
		"Open the",
		"Transfer money to",
		"Check balance and",
		"Wait um",
		"Show me the report -",
	}
	for _, s := range unfinished {
		if LooksFinished(s) {
			t.Errorf("LooksFinished(%q) = true, want false", s)
		}
	}
}
