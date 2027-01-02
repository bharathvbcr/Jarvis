package voice

import (
	"encoding/binary"
	"math"
	"time"
)

// EnergyVADConfig configures the pure-Go energy-based voice activity detector.
type EnergyVADConfig struct {
	// SampleRate is the mono PCM16LE sample rate in Hz (default 16000).
	SampleRate int
	// FrameDuration is the analysis frame length (default 20ms).
	FrameDuration time.Duration
	// InitialNoiseFloor is the starting normalized RMS noise estimate in [0, 1] (default 0.004).
	InitialNoiseFloor float64
	// MinThreshold is the absolute RMS floor required for speech onset (default 0.012).
	MinThreshold float64
	// SpeechMultiplier scales the adaptive noise floor to compute the onset threshold (default 3.0).
	SpeechMultiplier float64
	// NoiseAlpha is the EMA smoothing factor for updating the noise floor during non-speech (default 0.05).
	NoiseAlpha float64
	// PreRollDuration is the audio history prepended when speech starts (default 300ms).
	PreRollDuration time.Duration
	// HangoverDuration is the base silence duration that closes an utterance (default 700ms).
	HangoverDuration time.Duration
	// AdaptiveHangoverMin is the minimum hangover used for long utterances (default 450ms).
	AdaptiveHangoverMin time.Duration
	// AdaptiveHangoverMax is the maximum hangover used for brief utterances/pauses (default 1200ms).
	AdaptiveHangoverMax time.Duration
	// SteadyNoiseDuration triggers steady-noise escape when flat energy persists above threshold (default 2.5s).
	SteadyNoiseDuration time.Duration
	// SteadyNoiseCVThreshold is the RMS coefficient of variation (stddev/mean) below which
	// sustained energy is classified as steady background noise rather than speech (default 0.15).
	SteadyNoiseCVThreshold float64
	// MaxUtteranceDuration caps a single utterance before force-emitting it (default 20s).
	MaxUtteranceDuration time.Duration
}

func (c EnergyVADConfig) withDefaults() EnergyVADConfig {
	if c.SampleRate <= 0 {
		c.SampleRate = TargetSampleRate
	}
	if c.FrameDuration <= 0 {
		c.FrameDuration = 20 * time.Millisecond
	}
	if c.InitialNoiseFloor <= 0 {
		c.InitialNoiseFloor = 0.004
	}
	if c.MinThreshold <= 0 {
		c.MinThreshold = 0.012
	}
	if c.SpeechMultiplier <= 0 {
		c.SpeechMultiplier = 3.0
	}
	if c.NoiseAlpha <= 0 || c.NoiseAlpha > 1 {
		c.NoiseAlpha = 0.05
	}
	if c.PreRollDuration <= 0 {
		c.PreRollDuration = 300 * time.Millisecond
	}
	if c.HangoverDuration <= 0 {
		c.HangoverDuration = 700 * time.Millisecond
	}
	if c.AdaptiveHangoverMin <= 0 {
		c.AdaptiveHangoverMin = min(450*time.Millisecond, c.HangoverDuration)
	}
	if c.AdaptiveHangoverMax <= 0 {
		c.AdaptiveHangoverMax = max(1200*time.Millisecond, c.HangoverDuration)
	}
	if c.AdaptiveHangoverMin > c.AdaptiveHangoverMax {
		c.AdaptiveHangoverMin = c.AdaptiveHangoverMax
	}
	if c.SteadyNoiseDuration <= 0 {
		c.SteadyNoiseDuration = 2500 * time.Millisecond
	}
	if c.SteadyNoiseCVThreshold <= 0 {
		c.SteadyNoiseCVThreshold = 0.15
	}
	if c.MaxUtteranceDuration <= 0 {
		c.MaxUtteranceDuration = 20 * time.Second
	}
	return c
}

// EnergyVAD segments continuous mono PCM16LE audio into utterances using an
// adaptive noise floor, pre-roll ring buffer, adaptive hangover, steady-noise
// escape, and maximum utterance cap.
type EnergyVAD struct {
	cfg EnergyVADConfig

	frameBytes        int
	preRollFrames     int
	steadyNoiseFrames int
	maxUtterFrames    int

	noiseFloor float64
	inSpeech   bool

	pending []byte
	preRoll [][]byte

	utterance     []byte
	utterFrames   int
	speechFrames  int
	silenceFrames int

	// Running RMS statistics for steady-noise escape.
	rmsSum   float64
	rmsSqSum float64
	rmsCount int
}

// NewEnergyVAD creates a pure-Go EnergyVAD segmenter.
func NewEnergyVAD(cfg EnergyVADConfig) *EnergyVAD {
	cfg = cfg.withDefaults()
	frameSamples := int(int64(cfg.SampleRate) * int64(cfg.FrameDuration) / int64(time.Second))
	if frameSamples < 1 {
		frameSamples = 1
	}
	framesFor := func(d time.Duration) int {
		n := int(d / cfg.FrameDuration)
		if n < 1 {
			return 1
		}
		return n
	}
	return &EnergyVAD{
		cfg:               cfg,
		frameBytes:        frameSamples * 2,
		preRollFrames:     framesFor(cfg.PreRollDuration),
		steadyNoiseFrames: framesFor(cfg.SteadyNoiseDuration),
		maxUtterFrames:    framesFor(cfg.MaxUtteranceDuration),
		noiseFloor:        cfg.InitialNoiseFloor,
	}
}

// NoiseFloor returns the current adaptive RMS noise floor estimate in [0, 1].
func (v *EnergyVAD) NoiseFloor() float64 {
	return v.noiseFloor
}

// InSpeech reports whether the detector is currently inside an utterance.
func (v *EnergyVAD) InSpeech() bool {
	return v.inSpeech
}

// Reset clears any in-progress utterance and buffered frames while preserving
// the learned noise floor.
func (v *EnergyVAD) Reset() {
	v.inSpeech = false
	v.pending = v.pending[:0]
	v.preRoll = v.preRoll[:0]
	v.utterance = nil
	v.utterFrames = 0
	v.speechFrames = 0
	v.silenceFrames = 0
	v.rmsSum = 0
	v.rmsSqSum = 0
	v.rmsCount = 0
}

// ProcessChunk ingests raw mono PCM16LE bytes and returns zero or more
// completed utterance segments.
func (v *EnergyVAD) ProcessChunk(pcm []byte) [][]byte {
	if len(pcm) == 0 {
		return nil
	}
	v.pending = append(v.pending, pcm...)
	var completed [][]byte
	for len(v.pending) >= v.frameBytes {
		frame := make([]byte, v.frameBytes)
		copy(frame, v.pending[:v.frameBytes])
		v.pending = v.pending[v.frameBytes:]
		if seg := v.processFrame(frame); len(seg) > 0 {
			completed = append(completed, seg)
		}
	}
	return completed
}

// Flush returns any in-progress utterance buffered at end-of-stream and resets
// the speech state.
func (v *EnergyVAD) Flush() []byte {
	if !v.inSpeech {
		v.pending = v.pending[:0]
		return nil
	}
	if len(v.pending) >= 2 {
		even := len(v.pending) &^ 1
		v.utterance = append(v.utterance, v.pending[:even]...)
	}
	out := v.utterance
	v.resetSpeechState()
	v.pending = v.pending[:0]
	return out
}

func (v *EnergyVAD) threshold() float64 {
	return math.Max(v.cfg.MinThreshold, v.noiseFloor*v.cfg.SpeechMultiplier)
}

func (v *EnergyVAD) adaptiveHangoverFrames() int {
	speechDur := time.Duration(v.speechFrames) * v.cfg.FrameDuration
	// Interpolate hangover: short speech (< 1s) gets base/longer hangover to
	// tolerate hesitation; longer speech (>= 4s) tightens toward AdaptiveHangoverMin.
	var target time.Duration
	switch {
	case speechDur <= time.Second:
		target = v.cfg.HangoverDuration
	case speechDur >= 4*time.Second:
		target = v.cfg.AdaptiveHangoverMin
	default:
		frac := float64(speechDur-time.Second) / float64(3*time.Second)
		target = v.cfg.HangoverDuration - time.Duration(frac*float64(v.cfg.HangoverDuration-v.cfg.AdaptiveHangoverMin))
	}
	if target < v.cfg.AdaptiveHangoverMin {
		target = v.cfg.AdaptiveHangoverMin
	}
	if target > v.cfg.AdaptiveHangoverMax {
		target = v.cfg.AdaptiveHangoverMax
	}
	frames := int(target / v.cfg.FrameDuration)
	if frames < 1 {
		return 1
	}
	return frames
}

func (v *EnergyVAD) processFrame(frame []byte) []byte {
	rms := pcm16RMS(frame)
	thresh := v.threshold()

	if !v.inSpeech {
		v.pushPreRoll(frame)
		if rms > thresh {
			v.inSpeech = true
			v.utterance = make([]byte, 0, len(v.preRoll)*v.frameBytes)
			for _, pf := range v.preRoll {
				v.utterance = append(v.utterance, pf...)
			}
			v.utterFrames = len(v.preRoll)
			v.preRoll = v.preRoll[:0]
			v.speechFrames = 1
			v.silenceFrames = 0
			v.rmsSum = rms
			v.rmsSqSum = rms * rms
			v.rmsCount = 1
			return nil
		}
		// Update adaptive noise floor with EMA during non-speech.
		v.noiseFloor = (1-v.cfg.NoiseAlpha)*v.noiseFloor + v.cfg.NoiseAlpha*rms
		return nil
	}

	// Currently inside speech.
	v.utterance = append(v.utterance, frame...)
	v.utterFrames++

	if rms > thresh {
		v.silenceFrames = 0
		v.speechFrames++
		v.rmsSum += rms
		v.rmsSqSum += rms * rms
		v.rmsCount++

		// Steady-noise escape: sustained energy with very low amplitude variance
		// (e.g. HVAC, fan, hum) is absorbed into the noise floor rather than emitted.
		if v.speechFrames >= v.steadyNoiseFrames && v.rmsCount > 0 {
			mean := v.rmsSum / float64(v.rmsCount)
			variance := v.rmsSqSum/float64(v.rmsCount) - mean*mean
			if variance < 0 {
				variance = 0
			}
			if mean > 0 && math.Sqrt(variance)/mean < v.cfg.SteadyNoiseCVThreshold {
				if mean > v.noiseFloor {
					v.noiseFloor = mean
				}
				v.resetSpeechState()
				return nil
			}
		}
	} else {
		v.silenceFrames++
		if v.silenceFrames >= v.adaptiveHangoverFrames() {
			out := v.utterance
			v.resetSpeechState()
			return out
		}
	}

	if v.utterFrames >= v.maxUtterFrames {
		out := v.utterance
		v.resetSpeechState()
		return out
	}
	return nil
}

func (v *EnergyVAD) pushPreRoll(frame []byte) {
	if len(v.preRoll) >= v.preRollFrames {
		copy(v.preRoll, v.preRoll[1:])
		v.preRoll[len(v.preRoll)-1] = frame
		return
	}
	v.preRoll = append(v.preRoll, frame)
}

func (v *EnergyVAD) resetSpeechState() {
	v.inSpeech = false
	v.utterance = nil
	v.utterFrames = 0
	v.speechFrames = 0
	v.silenceFrames = 0
	v.rmsSum = 0
	v.rmsSqSum = 0
	v.rmsCount = 0
}

// pcm16RMS computes normalized root-mean-square amplitude in [0.0, 1.0] for
// signed 16-bit little-endian mono PCM audio.
func pcm16RMS(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
		sumSq += s * s
	}
	return math.Sqrt(sumSq / float64(n))
}
