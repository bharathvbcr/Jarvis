package voice

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func synthSilence(sampleRate int, d time.Duration) []byte {
	n := int(math.Round(float64(sampleRate) * d.Seconds()))
	return make([]byte, n*2)
}

func synthTone(sampleRate int, d time.Duration, freqHz, amplitude float64) []byte {
	n := int(math.Round(float64(sampleRate) * d.Seconds()))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := amplitude * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate))
		s := int16(math.Round(v * 32767))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	return buf
}

// synthModulatedSpeech generates a syllabically amplitude-modulated tone so its
// frame RMS varies naturally like human speech.
func synthModulatedSpeech(sampleRate int, d time.Duration, amplitude float64) []byte {
	n := int(math.Round(float64(sampleRate) * d.Seconds()))
	buf := make([]byte, n*2)
	for i := 0; i < n; i++ {
		t := float64(i) / float64(sampleRate)
		env := 0.55 + 0.45*math.Sin(2*math.Pi*4.0*t) // 4 Hz syllable modulation
		v := amplitude * env * math.Sin(2*math.Pi*300*t)
		s := int16(math.Round(v * 32767))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	return buf
}

func TestEnergyVADSilenceProducesNoUtterances(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{SampleRate: TargetSampleRate})
	silence := synthSilence(TargetSampleRate, 2*time.Second)
	if utts := vad.Push(silence); len(utts) != 0 {
		t.Fatalf("got %d utterances from silence, want 0", len(utts))
	}
	if flushed := vad.Flush(); len(flushed) != 0 {
		t.Fatalf("Flush() returned %d bytes from silence, want 0", len(flushed))
	}
}

func TestEnergyVADSegmentsMultipleUtterances(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{SampleRate: TargetSampleRate})
	var stream []byte
	stream = append(stream, synthSilence(TargetSampleRate, 300*time.Millisecond)...)
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 500*time.Millisecond, 0.25)...)
	stream = append(stream, synthSilence(TargetSampleRate, 800*time.Millisecond)...)
	stream = append(stream, synthModulatedSpeech(TargetSampleRate, 400*time.Millisecond, 0.30)...)
	stream = append(stream, synthSilence(TargetSampleRate, 800*time.Millisecond)...)

	var utterances [][]byte
	// Feed in uneven chunks (e.g. 1000 bytes) to exercise internal remainder framing.
	for off := 0; off < len(stream); off += 1000 {
		end := min(off+1000, len(stream))
		utterances = append(utterances, vad.Push(stream[off:end])...)
	}
	if flushed := vad.Flush(); len(flushed) > 0 {
		utterances = append(utterances, flushed)
	}
	if len(utterances) != 2 {
		t.Fatalf("got %d utterances, want 2", len(utterances))
	}
	for i, utt := range utterances {
		if !HeardSpeech(utt, TargetSampleRate, 0, 0) {
			t.Errorf("utterance %d failed HeardSpeech", i)
		}
	}
}

func TestEnergyVADAdaptiveNoiseFloorAndSteadyNoiseEscape(t *testing.T) {
	vad := NewEnergyVAD(EnergyVADConfig{
		SampleRate:                TargetSampleRate,
		SteadyNoiseEscapeDuration: 1 * time.Second,
		SilenceDuration:           400 * time.Millisecond,
	})
	initialFloor := vad.NoiseFloor()

	// Feed 1.5s of constant-amplitude hum (CV ~ 0) well above initial noise floor.
	hum := synthTone(TargetSampleRate, 1500*time.Millisecond, 120, 0.08)
	utts := vad.Push(hum)
	if len(utts) != 0 {
		t.Fatalf("steady hum produced %d utterances, want 0", len(utts))
	}
	if vad.InSpeech() {
		t.Fatal("VAD remained stuck in speech on steady background hum")
	}
	if vad.NoiseFloor() <= initialFloor*2 {
		t.Fatalf("noise floor did not adapt upward: initial=%f current=%f", initialFloor, vad.NoiseFloor())
	}

	// Louder modulated speech above the adapted noise floor must still be detected.
	var speech []byte
	speech = append(speech, synthModulatedSpeech(TargetSampleRate, 500*time.Millisecond, 0.40)...)
	speech = append(speech, synthSilence(TargetSampleRate, 600*time.Millisecond)...)
	utts = vad.Push(speech)
	if len(utts) != 1 {
		t.Fatalf("got %d utterances after noise adaptation, want 1", len(utts))
	}
}

func TestHeardSpeech(t *testing.T) {
	if HeardSpeech(synthSilence(TargetSampleRate, time.Second), TargetSampleRate, 0, 0) {
		t.Fatal("HeardSpeech returned true for silence")
	}
	// Very short click (< 120ms) should be rejected.
	if HeardSpeech(synthTone(TargetSampleRate, 40*time.Millisecond, 440, 0.3), TargetSampleRate, 0, 0) {
		t.Fatal("HeardSpeech returned true for 40ms click")
	}
	if !HeardSpeech(synthTone(TargetSampleRate, 300*time.Millisecond, 300, 0.2), TargetSampleRate, 0, 0) {
		t.Fatal("HeardSpeech returned false for 300ms tone")
	}
}

func TestCleanTranscript(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[BLANK_AUDIO]", ""},
		{"  [Music]  (sighs) *cough* <|nospeech|> ", ""},
		{"[inaudible] check   member balance (background noise)", "check member balance"},
		{"... !!!", ""},
		{"Open the accounts tab.", "Open the accounts tab."},
	}
	for _, tc := range cases {
		if got := CleanTranscript(tc.in); got != tc.want {
			t.Errorf("CleanTranscript(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLooksFinished(t *testing.T) {
	complete := []string{
		"Check member balance.",
		"What is the balance?",
		"Stop!",
		"Click submit",
		"Open the settings menu",
	}
	for _, s := range complete {
		if !LooksFinished(s) {
			t.Errorf("LooksFinished(%q) = false, want true", s)
		}
	}

	incomplete := []string{
		"",
		"   ",
		"Check the balance and",
		"Click on the",
		"I want to transfer money to",
		"Open the form,",
		"Wait, uh",
		"Because if",
	}
	for _, s := range incomplete {
		if LooksFinished(s) {
			t.Errorf("LooksFinished(%q) = true, want false", s)
		}
	}
}
