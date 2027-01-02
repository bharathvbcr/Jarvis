package app

import (
	"github.com/bharathvbcr/Jarvis/internal/redact"
)

// redactWatched replaces every occurrence of every watched value (including
// trimmed, percent-encoded, and truncated prefix/suffix variants) and every
// credential pattern (auth schemes, unknown Authorization headers, signed URLs,
// user:pass@ URLs, and vendor tokens) with [redacted].
func redactWatched(text string, watched []string) string {
	return redact.Scrub(text, watched)
}

// redactError bounds and scrubs an error string to prevent oversized gateway
// error payloads from leaking credentials or stalling discovery loops.
func redactError(text string, watched []string) string {
	return redact.ScrubError(text, watched)
}
