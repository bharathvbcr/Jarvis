// Package redact scrubs watched literal secrets and credential patterns from
// logs, errors, and evidence journals using Go's linear-time RE2 regexp engine.
package redact

import (
	"cmp"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Placeholder replaces every scrubbed credential or watched secret.
const Placeholder = "[redacted]"

// MaxScanBytes bounds pattern scanning per input string so oversized provider
// error payloads cannot stall discovery or logging loops.
const MaxScanBytes = 64 << 10

// minTruncatedSecretLen is the minimum length of a watched secret before its
// truncated prefix or suffix fragments are also watched. Short test tokens
// (like "abc" or "M-1001") are matched literally without fragment expansion.
const (
	minTruncatedSecretLen = 16
	truncatedFragmentLen  = 8
	minElidedSecretLen    = 10
)

type patternRule struct {
	re   *regexp.Regexp
	repl string
}

// All patterns use Go's RE2 engine (linear-time, no catastrophic backtracking).
// Rules are ordered from structured JSON/header contexts to standalone tokens
// so valid JSON syntax and support request IDs are preserved.
var (
	// Structured JSON header values: preserves surrounding quotes for valid JSON.
	reJSONAuthHeader = regexp.MustCompile(`(?i)("(?:proxy-)?authorization"\s*:\s*")([^"\r\n]+)(")`)
	reJSONKeyHeader  = regexp.MustCompile(`(?i)("(?:x-api-key|x-goog-api-key|x-auth-token|x-amz-security-token)"\s*:\s*")([^"\r\n]+)(")`)

	// Header / key-value forms for unknown Authorization and API key headers.
	reKVAuthHeader = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[:=]\s*)(\[redacted\]|[^\r\n"',}\]]+)`)
	reKVKeyHeader  = regexp.MustCompile(`(?i)\b((?:x-api-key|x-goog-api-key|x-auth-token|x-amz-security-token)\s*[:=]\s*)(\[redacted\]|[^\s"',}\]]+)`)

	// 13+ named HTTP authentication schemes outside Authorization headers:
	// Bearer, Basic, Token, ApiKey/Api-Key, Digest, HOBA, Mutual, Negotiate,
	// OAuth, SCRAM-SHA-1, SCRAM-SHA-256, AWS4-HMAC-SHA256, DPoP (+ Hawk, Vapid,
	// PrivateToken, MAC).
	reSchemeBearer    = regexp.MustCompile(`(?i)\b(bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	reSchemeBasic     = regexp.MustCompile(`(?i)\b(basic\s+)([A-Za-z0-9+/=]{12,})`)
	reSchemeToken     = regexp.MustCompile(`(?i)\b(token\s+)([A-Za-z0-9._~+/=-]{16,})`)
	reSchemeAPIKey    = regexp.MustCompile(`(?i)\b(api[-_]?key\s*[:=\s]\s*)([A-Za-z0-9._~+/=-]{12,})`)
	reSchemeAWS4      = regexp.MustCompile(`(?i)\b(aws4-hmac-sha256\s+)((?:[A-Za-z0-9_.-]+=[^\s,;}\]]+(?:,\s*)?)+)`)
	reSchemeDigest    = regexp.MustCompile(`(?i)\b(digest\s+)((?:(?:username|realm|nonce|response|uri|nc|cnonce|qop|opaque|algorithm)=(?:"[^"\r\n]*"|[^\s,;}\]]+)(?:,\s*)?)+)`)
	reSchemeOAuth     = regexp.MustCompile(`(?i)\b(oauth\s+)((?:oauth_[A-Za-z0-9_]+=(?:"[^"\r\n]*"|[A-Za-z0-9._~+/=%-]+)(?:,\s*)?)+|[A-Za-z0-9._~+/=-]{16,})`)
	reSchemeHOBA      = regexp.MustCompile(`(?i)\b(hoba\s+)([A-Za-z0-9._~+/=-]{12,})`)
	reSchemeMutual    = regexp.MustCompile(`(?i)\b(mutual\s+)([A-Za-z0-9._~+/=-]{12,})`)
	reSchemeNegotiate = regexp.MustCompile(`(?i)\b(negotiate\s+)([A-Za-z0-9._~+/=-]{12,})`)
	reSchemeSCRAM     = regexp.MustCompile(`(?i)\b(scram-sha-(?:1|256)\s+)((?:[A-Za-z0-9_.-]+=(?:"[^"\r\n]*"|[^\s,;}\]]+)(?:,\s*)?)+)`)
	reSchemeDPoP      = regexp.MustCompile(`(?i)\b(dpop\s+)([A-Za-z0-9._~+/=-]{16,})`)
	reSchemeOther     = regexp.MustCompile(`(?i)\b((?:hawk|vapid|privatetoken|mac)\s+)([^\s"',}\]]{12,})`)

	// Signed URL query parameters (AWS SigV4, GCS signed URLs, Azure SAS, API keys).
	reSignedURLParam = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|key|token|access[_-]?token|auth|signature|sig|x-amz-signature|x-amz-credential|x-amz-security-token|x-goog-signature|x-goog-credential|googleaccessid|awsaccesskeyid|se|sp|sv|sr|st)=)(\[redacted\]|[^&\s"'<>}\]]+)`)

	// user:pass@ URL credentials.
	reUserPassURL = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)([^/\s:@"'<>]+):([^/\s@"'<>]+)@`)

	// Vendor token prefixes & private keys.
	reGoogleKey     = regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{20,}`)
	reSkToken       = regexp.MustCompile(`\bsk-(?:ant-|proj-|live-|test-|svcacct-|or-(?:v1-)?)?[A-Za-z0-9_\-]{16,}`)
	reXAIToken      = regexp.MustCompile(`\bxai-[A-Za-z0-9_\-]{16,}`)
	reGitHubToken   = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)
	reAWSAccessKey  = regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`)
	reSlackToken    = regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z\-]{10,}`)
	reGoogleOAuth   = regexp.MustCompile(`\bya29\.[0-9A-Za-z\-_]{20,}`)
	reHFToken       = regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}`)
	rePplxToken     = regexp.MustCompile(`\bpplx-[A-Za-z0-9]{20,}`)
	reGroqToken     = regexp.MustCompile(`\bgsk_[A-Za-z0-9]{20,}`)
	reReplicateTok  = regexp.MustCompile(`\br8_[A-Za-z0-9]{20,}`)
	reJWT           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)
	rePEMPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
)

var scrubRules = []patternRule{
	{re: reJSONAuthHeader, repl: "${1}" + Placeholder + "${3}"},
	{re: reJSONKeyHeader, repl: "${1}" + Placeholder + "${3}"},
	{re: reKVAuthHeader, repl: "${1}" + Placeholder},
	{re: reKVKeyHeader, repl: "${1}" + Placeholder},
	{re: reSchemeBearer, repl: "${1}" + Placeholder},
	{re: reSchemeBasic, repl: "${1}" + Placeholder},
	{re: reSchemeToken, repl: "${1}" + Placeholder},
	{re: reSchemeAPIKey, repl: "${1}" + Placeholder},
	{re: reSchemeAWS4, repl: "${1}" + Placeholder},
	{re: reSchemeDigest, repl: "${1}" + Placeholder},
	{re: reSchemeOAuth, repl: "${1}" + Placeholder},
	{re: reSchemeHOBA, repl: "${1}" + Placeholder},
	{re: reSchemeMutual, repl: "${1}" + Placeholder},
	{re: reSchemeNegotiate, repl: "${1}" + Placeholder},
	{re: reSchemeSCRAM, repl: "${1}" + Placeholder},
	{re: reSchemeDPoP, repl: "${1}" + Placeholder},
	{re: reSchemeOther, repl: "${1}" + Placeholder},
	{re: reSignedURLParam, repl: "${1}" + Placeholder},
	{re: reUserPassURL, repl: "${1}" + Placeholder + "@"},
	{re: rePEMPrivateKey, repl: Placeholder},
	{re: reGoogleKey, repl: Placeholder},
	{re: reSkToken, repl: Placeholder},
	{re: reXAIToken, repl: Placeholder},
	{re: reGitHubToken, repl: Placeholder},
	{re: reAWSAccessKey, repl: Placeholder},
	{re: reSlackToken, repl: Placeholder},
	{re: reGoogleOAuth, repl: Placeholder},
	{re: reHFToken, repl: Placeholder},
	{re: rePplxToken, repl: Placeholder},
	{re: reGroqToken, repl: Placeholder},
	{re: reReplicateTok, repl: Placeholder},
	{re: reJWT, repl: Placeholder},
}

// Scrub removes every watched literal secret (including trimmed, percent-encoded,
// and truncated prefix/suffix forms) and every credential pattern from text.
// Pattern scanning is bounded to MaxScanBytes so oversized payloads cannot stall.
func Scrub(text string, watched []string) string {
	if text == "" {
		return ""
	}
	out := scrubWatchedLiterals(text, watched)
	return scrubPatternsBounded(out, MaxScanBytes)
}

// ScrubError bounds an error string to MaxScanBytes before scrubbing so huge
// gateway error bodies remain safe and bounded in logs and UI views.
func ScrubError(text string, watched []string) string {
	if text == "" {
		return ""
	}
	truncated := false
	if len(text) > MaxScanBytes {
		text = text[:MaxScanBytes]
		truncated = true
	}
	out := Scrub(text, watched)
	if truncated {
		out += "...[truncated]"
	}
	return out
}

// ContainsSecret reports whether text contains any unredacted credential pattern
// or private key marker. It is used by journal verification to catch leaks.
func ContainsSecret(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "BEGIN PRIVATE KEY") || strings.Contains(text, "PRIVATE KEY-----") {
		return true
	}
	// Scan in bounded windows with small overlap so a secret straddling a
	// boundary is still caught while keeping every regex call bounded.
	const overlap = 256
	for start := 0; start < len(text); {
		end := min(start+MaxScanBytes, len(text))
		window := text[start:end]
		if windowContainsSecret(window) {
			return true
		}
		if end == len(text) {
			break
		}
		start = end - overlap
	}
	return false
}

func windowContainsSecret(window string) bool {
	for _, rule := range scrubRules {
		matches := rule.re.FindAllStringSubmatch(window, -1)
		for _, m := range matches {
			// Skip values that are already redacted.
			if isAlreadyRedactedMatch(m) {
				continue
			}
			return true
		}
	}
	return false
}

func isAlreadyRedactedMatch(submatches []string) bool {
	if len(submatches) == 0 {
		return true
	}
	// For rules with capture groups, group 2 is the credential value.
	if len(submatches) >= 3 {
		val := strings.TrimSpace(submatches[2])
		return val == Placeholder || val == "[REDACTED]"
	}
	full := strings.TrimSpace(submatches[0])
	return full == Placeholder || full == "[REDACTED]"
}

func scrubPatternsBounded(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return applyPatterns(text)
	}
	return applyPatterns(text[:limit]) + text[limit:]
}

func applyPatterns(text string) string {
	out := text
	for _, rule := range scrubRules {
		out = rule.re.ReplaceAllString(out, rule.repl)
	}
	return out
}

// expandWatched builds the deduplicated set of literal variants for watched
// secrets: exact, trimmed, percent-encoded (query & path), and for sufficiently
// long secrets, truncated prefix/suffix and elided forms.
func expandWatched(watched []string) []string {
	if len(watched) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(watched)*4)
	var out []string
	add := func(s string) {
		if s == "" || s == Placeholder {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, raw := range watched {
		if raw == "" {
			continue
		}
		add(raw)
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		add(trimmed)
		add(url.QueryEscape(trimmed))
		add(url.PathEscape(trimmed))
		if len(trimmed) >= minTruncatedSecretLen {
			add(trimmed[:truncatedFragmentLen])
			add(trimmed[len(trimmed)-truncatedFragmentLen:])
		}
		if len(trimmed) >= minElidedSecretLen {
			p := trimmed[:4]
			s := trimmed[len(trimmed)-4:]
			add(p + "..." + s)
			add(p + "\u2026" + s)
		}
	}
	return out
}

// scrubWatchedLiterals replaces every occurrence of every watched variant with
// Placeholder. Overlapping matches are merged before replacement so the result
// is independent of watched slice order and leaves no secret fragments behind.
func scrubWatchedLiterals(text string, watched []string) string {
	variants := expandWatched(watched)
	if len(variants) == 0 {
		return text
	}
	type span struct{ lo, hi int }
	var spans []span
	for _, w := range variants {
		for from := 0; from < len(text); {
			i := strings.Index(text[from:], w)
			if i < 0 {
				break
			}
			spans = append(spans, span{from + i, from + i + len(w)})
			from += i + 1
		}
	}
	if len(spans) == 0 {
		return text
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.lo, b.lo) })
	var out strings.Builder
	at := 0
	for i := 0; i < len(spans); {
		lo, hi := spans[i].lo, spans[i].hi
		for i++; i < len(spans) && spans[i].lo < hi; i++ {
			hi = max(hi, spans[i].hi)
		}
		out.WriteString(text[at:lo])
		out.WriteString(Placeholder)
		at = hi
	}
	out.WriteString(text[at:])
	return out.String()
}
