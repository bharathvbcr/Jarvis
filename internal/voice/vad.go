package voice

import (
	"encoding/binary"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	defaultVADFrameDuration       = 20 * time.Millisecond
	defaultVADMinSpeechDuration   = 160 * time.Millisecond
	defaultVADSilenceDuration     = 600 * time.Millisecond
	defaultVADPreSpeechPadding    = 200 * time.Millisecond
	defaultVADMaxUtterance        = 30 * time.Second
	defaultVADMinThreshold        = 0.015
	defaultVADSpeechMultiplier    = 3.0
	defaultVADContinueMultiplier  = 2.0
	defaultVADNoiseAlpha          = 0.05
	defaultVADInitialNoiseFloor   = 0.005
	defaultVADMaxNoiseFloor       = 0.35
	defaultVADSteadyNoiseEscape   = 2 * time.Second
	defaultVADSteadyNoiseMaxCV    = 0.15
	defaultHeardSpeechMinRMS      = 0.015
	defaultHeardSpeechMinDuration = 120 * time.Millisecond
)

// EnergyVADConfig configures an EnergyVAD segmenter for mono PCM16LE audio.
type EnergyVADConfig struct {
	// SampleRate is the input PCM16LE sample rate in Hz (default 16000).
	SampleRate int
	// FrameDuration is the analysis frame size (default 20ms).
	FrameDuration time.Duration
	// MinSpeechDuration is the minimum active speech duration required before
	// an utterance is emitted (default 160ms).
	MinSpeechDuration time.Duration
	// SilenceDuration is the trailing silence hangover required to close an
	// utterance (default 600ms).
	SilenceDuration time.Duration
	// PreSpeechPadding keeps this much audio immediately preceding speech onset
	// so initial phonemes are not clipped (default 200ms).
	PreSpeechPadding time.Duration
	// MaxUtteranceDuration bounds one utterance buffer before force-emitting
	// (default 30s).
	MaxUtteranceDuration time.Duration
	// MinThreshold is the minimum normalized RMS [0, 1] required to detect
	// speech even in a silent room (default 0.015).
	MinThreshold float64
	// SpeechMultiplier scales the adaptive noise floor to form the speech onset
	// threshold (default 3.0).
	SpeechMultiplier float64
	// ContinueMultiplier scales the adaptive noise floor to form the hysteresis
	// continuation threshold while in speech (default 2.0).
	ContinueMultiplier float64
	// NoiseAlpha is the EMA smoothing factor for updating the noise floor during
	// non-speech frames (default 0.05).
	NoiseAlpha float64
	// InitialNoiseFloor is the starting noise floor estimate (default 0.005).
	InitialNoiseFloor float64
	// SteadyNoiseEscapeDuration is how long a constant-amplitude (low-variance)
	// signal may hold speech open before VAD raises the noise floor and escapes
	// (default 2s). Set negative to disable.
	SteadyNoiseEscapeDuration time.Duration
	// SteadyNoiseMaxCV is the maximum coefficient of variation (stddev/mean) of
	// frame RMS values treated as steady background noise (default 0.15).
	SteadyNoiseMaxCV float64
}

func (c EnergyVADConfig) withDefaults() EnergyVADConfig {
	if c.SampleRate <= 0 {
		c.SampleRate = TargetSampleRate
	}
	if c.FrameDuration <= 0 {
		c.FrameDuration = defaultVADFrameDuration
	}
	if c.MinSpeechDuration <= 0 {
		c.MinSpeechDuration = defaultVADMinSpeechDuration
	}
	if c.SilenceDuration <= 0 {
		c.SilenceDuration = defaultVADSilenceDuration
	}
	if c.PreSpeechPadding <= 0 {
		c.PreSpeechPadding = defaultVADPreSpeechPadding
	}
	if c.MaxUtteranceDuration <= 0 {
		c.MaxUtteranceDuration = defaultVADMaxUtterance
	}
	if c.MinThreshold <= 0 {
		c.MinThreshold = defaultVADMinThreshold
	}
	if c.SpeechMultiplier <= 0 {
		c.SpeechMultiplier = defaultVADSpeechMultiplier
	}
	if c.ContinueMultiplier <= 0 {
		c.ContinueMultiplier = defaultVADContinueMultiplier
	}
	if c.NoiseAlpha <= 0 || c.NoiseAlpha > 1 {
		c.NoiseAlpha = defaultVADNoiseAlpha
	}
	if c.InitialNoiseFloor <= 0 {
		c.InitialNoiseFloor = defaultVADInitialNoiseFloor
	}
	if c.SteadyNoiseEscapeDuration == 0 {
		c.SteadyNoiseEscapeDuration = defaultVADSteadyNoiseEscape
	}
	if c.SteadyNoiseMaxCV <= 0 {
		c.SteadyNoiseMaxCV = defaultVADSteadyNoiseMaxCV
	}
	return c
}

// EnergyVAD segments a continuous mono PCM16LE audio stream into discrete
// speech utterances using an adaptive noise floor, onset/continuation
// hysteresis, hangover silence timing, and steady-noise escape.
type EnergyVAD struct {
	cfg EnergyVADConfig

	frameBytes        int
	minSpeechFrames   int
	silenceFrames     int
	prePadFrames      int
	maxUtteranceFrame int
	steadyEscapeFrame int

	noiseFloor float64
	remainder  []byte

	// Pre-speech ring buffer of recent non-speech frames.
	preRing [][]byte

	// Active utterance state.
	inSpeech     bool
	speechFrames int
	quietFrames  int
	totalFrames  int
	utteranceBuf []byte
	recentRMS    []float64
}

// NewEnergyVAD constructs a stateful EnergyVAD with defaults applied.
func NewEnergyVAD(cfg EnergyVADConfig) *EnergyVAD {
	cfg = cfg.withDefaults()
	frameSamples := int(math.Round(float64(cfg.SampleRate) * cfg.FrameDuration.Seconds()))
	if frameSamples < 1 {
		frameSamples = 1
	}
	framesFor := func(d time.Duration) int {
		if d <= 0 {
			return 0
		}
		n := int(math.Ceil(d.Seconds() / cfg.FrameDuration.Seconds()))
		if n < 1 {
			n = 1
		}
		return n
	}
	v := &EnergyVAD{
		cfg:               cfg,
		frameBytes:        frameSamples * 2,
		minSpeechFrames:   framesFor(cfg.MinSpeechDuration),
		silenceFrames:     framesFor(cfg.SilenceDuration),
		prePadFrames:      framesFor(cfg.PreSpeechPadding),
		maxUtteranceFrame: framesFor(cfg.MaxUtteranceDuration),
		steadyEscapeFrame: framesFor(cfg.SteadyNoiseEscapeDuration),
		noiseFloor:        cfg.InitialNoiseFloor,
	}
	return v
}

// NoiseFloor returns the current adaptive background noise RMS estimate.
func (v *EnergyVAD) NoiseFloor() float64 {
	return v.noiseFloor
}

// InSpeech reports whether the segmenter is currently inside an active speech
// segment.
func (v *EnergyVAD) InSpeech() bool {
	return v.inSpeech
}

// Reset clears buffered audio and speech state while preserving configuration.
func (v *EnergyVAD) Reset() {
	v.noiseFloor = v.cfg.InitialNoiseFloor
	v.remainder = nil
	v.preRing = nil
	v.clearUtterance()
}

func (v *EnergyVAD) clearUtterance() {
	v.inSpeech = false
	v.speechFrames = 0
	v.quietFrames = 0
	v.totalFrames = 0
	v.utteranceBuf = nil
	v.recentRMS = nil
}

// Push feeds raw mono PCM16LE bytes and returns any completed utterances.
func (v *EnergyVAD) Push(pcm []byte) [][]byte {
	if len(pcm) == 0 {
		return nil
	}
	v.remainder = append(v.remainder, pcm...)
	var out [][]byte
	for len(v.remainder) >= v.frameBytes {
		frame := v.remainder[:v.frameBytes]
		if utt := v.processFrame(frame); len(utt) > 0 {
			out = append(out, utt)
		}
		v.remainder = v.remainder[v.frameBytes:]
	}
	// Compact remainder to avoid holding onto a large backing array.
	if len(v.remainder) == 0 {
		v.remainder = nil
	} else if cap(v.remainder) > 4*v.frameBytes {
		rem := make([]byte, len(v.remainder))
		copy(rem, v.remainder)
		v.remainder = rem
	}
	return out
}

// Flush finalizes any in-progress utterance at end-of-stream if it meets
// MinSpeechDuration, and resets active utterance state.
func (v *EnergyVAD) Flush() []byte {
	// Include any complete samples left in remainder if currently speaking.
	if v.inSpeech && len(v.remainder) >= 2 {
		even := len(v.remainder) &^ 1
		v.utteranceBuf = append(v.utteranceBuf, v.remainder[:even]...)
	}
	v.remainder = nil
	if !v.inSpeech || v.speechFrames < v.minSpeechFrames || len(v.utteranceBuf) == 0 {
		v.clearUtterance()
		return nil
	}
	utt := make([]byte, len(v.utteranceBuf))
	copy(utt, v.utteranceBuf)
	v.clearUtterance()
	return utt
}

func (v *EnergyVAD) processFrame(frame []byte) []byte {
	rms := pcm16LERMS(frame)
	onsetThresh := math.Max(v.cfg.MinThreshold, v.noiseFloor*v.cfg.SpeechMultiplier)
	contThresh := math.Max(v.cfg.MinThreshold*0.75, v.noiseFloor*v.cfg.ContinueMultiplier)

	if !v.inSpeech {
		if rms >= onsetThresh {
			v.inSpeech = true
			v.speechFrames = 1
			v.quietFrames = 0
			v.totalFrames = 1
			v.utteranceBuf = v.utteranceBuf[:0]
			for _, pf := range v.preRing {
				v.utteranceBuf = append(v.utteranceBuf, pf...)
			}
			v.preRing = nil
			v.utteranceBuf = append(v.utteranceBuf, frame...)
			v.recentRMS = append(v.recentRMS[:0], rms)
			return nil
		}
		// Update adaptive noise floor smoothly on non-speech frames.
		v.updateNoiseFloor(rms)
		v.pushPrePad(frame)
		return nil
	}

	// Currently inside speech.
	v.utteranceBuf = append(v.utteranceBuf, frame...)
	v.totalFrames++
	v.recentRMS = append(v.recentRMS, rms)

	if rms >= contThresh {
		v.speechFrames++
		v.quietFrames = 0
	} else {
		v.quietFrames++
	}

	// Steady-noise escape: if energy stays flat (low CV) for the escape window,
	// treat it as a new constant background noise source (e.g. fan/hum) rather
	// than speech, raise the noise floor, and drop the false utterance.
	if v.steadyEscapeFrame > 0 && v.quietFrames == 0 && len(v.recentRMS) >= v.steadyEscapeFrame {
		window := v.recentRMS[len(v.recentRMS)-v.steadyEscapeFrame:]
		mean, cv := meanAndCV(window)
		if mean > v.noiseFloor && cv <= v.cfg.SteadyNoiseMaxCV {
			v.noiseFloor = math.Min(mean, defaultVADMaxNoiseFloor)
			v.clearUtterance()
			return nil
		}
	}

	// End of utterance on sustained hangover silence or max duration cap.
	if v.quietFrames >= v.silenceFrames || v.totalFrames >= v.maxUtteranceFrame {
		if v.speechFrames < v.minSpeechFrames {
			v.clearUtterance()
			return nil
		}
		utt := make([]byte, len(v.utteranceBuf))
		copy(utt, v.utteranceBuf)
		v.clearUtterance()
		return utt
	}
	return nil
}

func (v *EnergyVAD) updateNoiseFloor(rms float64) {
	alpha := v.cfg.NoiseAlpha
	// Adapt downward faster than upward so sudden transient spikes don't push the
	// floor up too quickly, while quieter rooms settle promptly.
	if rms < v.noiseFloor {
		alpha = math.Min(1.0, alpha*2.0)
	}
	v.noiseFloor = (1-alpha)*v.noiseFloor + alpha*rms
	if v.noiseFloor < 1e-4 {
		v.noiseFloor = 1e-4
	}
	if v.noiseFloor > defaultVADMaxNoiseFloor {
		v.noiseFloor = defaultVADMaxNoiseFloor
	}
}

func (v *EnergyVAD) pushPrePad(frame []byte) {
	if v.prePadFrames <= 0 {
		return
	}
	cp := make([]byte, len(frame))
	copy(cp, frame)
	v.preRing = append(v.preRing, cp)
	if len(v.preRing) > v.prePadFrames {
		v.preRing = v.preRing[len(v.preRing)-v.prePadFrames:]
	}
}

// pcm16LERMS computes the normalized root-mean-square amplitude in [0, 1] of
// signed 16-bit little-endian PCM audio.
func pcm16LERMS(pcm []byte) float64 {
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

func meanAndCV(vals []float64) (mean, cv float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	var sum float64
	for _, x := range vals {
		sum += x
	}
	mean = sum / float64(len(vals))
	if mean == 0 {
		return 0, 0
	}
	var varSum float64
	for _, x := range vals {
		d := x - mean
		varSum += d * d
	}
	stddev := math.Sqrt(varSum / float64(len(vals)))
	return mean, stddev / mean
}

// HeardSpeech reports whether pcm contains meaningful speech energy above
// minRMS for at least minDuration. Zero values use defaults (0.015 RMS, 120ms).
func HeardSpeech(pcm []byte, sampleRate int, minRMS float64, minDuration time.Duration) bool {
	if len(pcm) < 2 || len(pcm)%2 != 0 {
		return false
	}
	if sampleRate <= 0 {
		sampleRate = TargetSampleRate
	}
	if minRMS <= 0 {
		minRMS = defaultHeardSpeechMinRMS
	}
	if minDuration <= 0 {
		minDuration = defaultHeardSpeechMinDuration
	}
	frameSamples := int(math.Round(float64(sampleRate) * defaultVADFrameDuration.Seconds()))
	if frameSamples < 1 {
		frameSamples = 1
	}
	frameBytes := frameSamples * 2
	neededFrames := int(math.Ceil(minDuration.Seconds() / defaultVADFrameDuration.Seconds()))
	if neededFrames < 1 {
		neededFrames = 1
	}
	if len(pcm) < frameBytes {
		return pcm16LERMS(pcm) >= minRMS && float64(len(pcm)/2)/float64(sampleRate) >= minDuration.Seconds()
	}
	activeFrames := 0
	for off := 0; off+frameBytes <= len(pcm); off += frameBytes {
		if pcm16LERMS(pcm[off:off+frameBytes]) >= minRMS {
			activeFrames++
			if activeFrames >= neededFrames {
				return true
			}
		}
	}
	return false
}

var (
	reSquareTag  = regexp.MustCompile(`\[[^\]]*\]`)
	reParenTag   = regexp.MustCompile(`\([^)]*\)`)
	reStarTag    = regexp.MustCompile(`\*[^*]*\*`)
	reWhisperTag = regexp.MustCompile(`<\|[^|]*\|>`)
)

// CleanTranscript strips common local-STT non-speech noise tags (such as
// [BLANK_AUDIO], [Music], (sighs), *cough*, <|nospeech|>), normalizes
// whitespace, and returns "" if no substantive words remain.
func CleanTranscript(raw string) string {
	s := reWhisperTag.ReplaceAllString(raw, " ")
	s = reSquareTag.ReplaceAllString(s, " ")
	s = reParenTag.ReplaceAllString(s, " ")
	s = reStarTag.ReplaceAllString(s, " ")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	cleaned := strings.Join(fields, " ")
	hasWord := false
	for _, r := range cleaned {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasWord = true
			break
		}
	}
	if !hasWord {
		return ""
	}
	return cleaned
}

var incompleteTrailingWords = map[string]struct{}{
	"a": {}, "an": {}, "the": {},
	"and": {}, "or": {}, "but": {}, "nor": {}, "so": {}, "yet": {},
	"because": {}, "although": {}, "though": {}, "unless": {}, "until": {},
	"if": {}, "when": {}, "while": {}, "where": {}, "whether": {},
	"that": {}, "which": {}, "who": {}, "whom": {}, "whose": {},
	"to": {}, "for": {}, "of": {}, "in": {}, "on": {}, "at": {},
	"with": {}, "from": {}, "by": {}, "about": {}, "as": {}, "into": {},
	"onto": {}, "over": {}, "under": {}, "between": {}, "through": {},
	"my": {}, "your": {}, "our": {}, "their": {}, "his": {}, "her": {}, "its": {},
	"this": {}, "these": {}, "those": {},
	"is": {}, "are": {}, "was": {}, "were": {}, "be": {}, "been": {}, "being": {},
	"will": {}, "would": {}, "shall": {}, "should": {}, "can": {}, "could": {}, "may": {}, "might": {}, "must": {},
	"uh": {}, "um": {}, "er": {}, "uhh": {}, "umm": {}, "hmm": {},
}

// LooksFinished reports whether a cleaned transcript appears semantically
// complete rather than paused mid-sentence.
func LooksFinished(transcript string) bool {
	s := strings.TrimSpace(transcript)
	if s == "" {
		return false
	}
	// Strip trailing closing quotes/brackets when inspecting final punctuation.
	trimmed := strings.TrimRight(s, `"'”’)]}`)
	if trimmed == "" {
		return false
	}
	lastRune := rune(0)
	for _, r := range trimmed {
		lastRune = r
	}
	switch lastRune {
	case '.', '?', '!', '…':
		return true
	case ',', ';', ':', '-', '—', '–':
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	lastWord := strings.ToLower(strings.TrimFunc(fields[len(fields)-1], func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	}))
	if lastWord == "" {
		return false
	}
	if _, incomplete := incompleteTrailingWords[lastWord]; incomplete {
		return false
	}
	return true
}
