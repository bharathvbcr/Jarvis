package voice

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	heardSpeechMinDurationMS = 120
	heardSpeechFrameMS       = 20
	heardSpeechMinRMS        = 0.008
	heardSpeechFrameRMS      = 0.012
	heardSpeechMinFrames     = 3
)

// HeardSpeech reports whether pcm (mono PCM16LE at sampleRate Hz) contains
// enough sustained energy to represent speech rather than silence or a brief click.
func HeardSpeech(pcm []byte, sampleRate int) bool {
	if sampleRate <= 0 {
		sampleRate = TargetSampleRate
	}
	if len(pcm) < 2 {
		return false
	}
	evenLen := len(pcm) &^ 1
	pcm = pcm[:evenLen]

	minBytes := 2 * (sampleRate * heardSpeechMinDurationMS / 1000)
	if len(pcm) < minBytes {
		return false
	}
	if pcm16RMS(pcm) < heardSpeechMinRMS {
		return false
	}

	frameBytes := 2 * (sampleRate * heardSpeechFrameMS / 1000)
	if frameBytes < 2 {
		frameBytes = 2
	}
	active := 0
	for off := 0; off+frameBytes <= len(pcm); off += frameBytes {
		if pcm16RMS(pcm[off:off+frameBytes]) >= heardSpeechFrameRMS {
			active++
			if active >= heardSpeechMinFrames {
				return true
			}
		}
	}
	return false
}

var (
	bracketTagRe = regexp.MustCompile(`\[[^\]]*\]`)
	parenTagRe   = regexp.MustCompile(`\([^)]*\)`)
	starTagRe    = regexp.MustCompile(`\*[^*]*\*`)
	musicTagRe   = regexp.MustCompile(`♪[^♪]*♪|[♪♫]+`)
)

// CleanTranscript strips non-speech Whisper/STT tags such as [BLANK_AUDIO],
// [MUSIC], (laughter), *cough*, and music symbols, collapses whitespace, and
// returns an empty string if only punctuation or noise remains.
func CleanTranscript(text string) string {
	s := bracketTagRe.ReplaceAllString(text, " ")
	s = parenTagRe.ReplaceAllString(s, " ")
	s = starTagRe.ReplaceAllString(s, " ")
	s = musicTagRe.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	hasWord := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasWord = true
			break
		}
	}
	if !hasWord {
		return ""
	}
	return s
}

var danglingConnectors = map[string]struct{}{
	"a": {}, "an": {}, "the": {},
	"and": {}, "or": {}, "but": {}, "so": {}, "because": {}, "if": {}, "when": {}, "while": {}, "though": {}, "although": {}, "unless": {},
	"that": {}, "which": {}, "who": {}, "whom": {}, "whose": {},
	"to": {}, "for": {}, "of": {}, "in": {}, "on": {}, "at": {}, "with": {}, "from": {}, "about": {}, "into": {}, "onto": {}, "over": {}, "under": {},
	"my": {}, "your": {}, "his": {}, "her": {}, "its": {}, "our": {}, "their": {},
	"uh": {}, "um": {}, "er": {}, "erm": {}, "hmm": {}, "like": {},
}

// LooksFinished performs lightweight semantic endpointing on a partial or
// completed transcript, returning false when the speaker appears to have paused
// mid-sentence (trailing ellipsis, comma/colon/dash, or dangling connector) and
// true when the utterance appears semantically complete.
func LooksFinished(transcript string) bool {
	s := CleanTranscript(transcript)
	if s == "" {
		return false
	}
	if strings.HasSuffix(s, "...") || strings.HasSuffix(s, "…") {
		return false
	}
	lastRune := []rune(s)[len([]rune(s))-1]
	switch lastRune {
	case '.', '?', '!', '。', '？', '！':
		return true
	case ',', ';', ':', '-', '—', '–':
		return false
	}

	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	lastWord := strings.TrimFunc(strings.ToLower(fields[len(fields)-1]), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if _, dangling := danglingConnectors[lastWord]; dangling {
		return false
	}
	return true
}
