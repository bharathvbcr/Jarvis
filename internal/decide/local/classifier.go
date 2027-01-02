package local

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/bharathvbcr/Jarvis/rules"
	"golang.org/x/text/unicode/norm"
)

// Result is the deterministic offline risk classification for a UI target.
type Result struct {
	Risky        bool     `json:"risky"`
	Score        float64  `json:"score"`
	UnreadTarget bool     `json:"unread_target"`
	UnreadApp    bool     `json:"unread_app"`
	UnreadWords  []string `json:"unread_words,omitempty"`
	Reason       string   `json:"reason"`
}

// Classifier evaluates UI control labels, dialogs, and app titles against the
// compiled multilingual ruleset in linear time.
type Classifier struct {
	invisible        []runeRange
	lookalikes       map[rune]string
	readLetters      map[rune]bool
	harmlessNames    map[string]bool
	latinSingleWords map[string]bool
	latinPhrases     [][]string
	nonLatinTerms    []string
	cjkTerms         []string
	cjkPrefixes      []string
	cjkSuffixes      []string
	preNegators      map[string]bool
	postNegators     map[string]bool
	phraseNegators   [][]string
	auxVerbs         map[string]bool
}

var (
	defaultOnce       sync.Once
	defaultClassifier *Classifier
	defaultErr        error
)

// Default returns the compiled classifier loaded from the compile-time embedded
// rules/ui_risk_v1.json ruleset.
func Default() *Classifier {
	defaultOnce.Do(func() {
		rs, err := ParseRuleset(rules.UIRiskV1())
		if err != nil {
			defaultErr = err
			return
		}
		defaultClassifier, defaultErr = Compile(rs)
	})
	if defaultErr != nil {
		panic(fmt.Sprintf("internal/decide/local: embedded ruleset invalid: %v", defaultErr))
	}
	return defaultClassifier
}

// Compile compiles a validated Ruleset into linear-time lookup tables.
func Compile(rs Ruleset) (*Classifier, error) {
	if err := ValidateRuleset(rs); err != nil {
		return nil, err
	}
	c := &Classifier{
		invisible:        make([]runeRange, 0, len(rs.InvisibleCodepoints)),
		lookalikes:       make(map[rune]string, len(rs.Lookalikes)),
		readLetters:      make(map[rune]bool, len(rs.ReadLetters)),
		harmlessNames:    make(map[string]bool, len(rs.HarmlessNames)),
		latinSingleWords: make(map[string]bool),
		preNegators:      make(map[string]bool, len(rs.HinglishNegation.PreNegators)),
		postNegators:     make(map[string]bool, len(rs.HinglishNegation.PostNegators)),
		auxVerbs:         make(map[string]bool, len(rs.HinglishNegation.AuxVerbs)),
	}
	for _, spec := range rs.InvisibleCodepoints {
		rr, err := parseCodepointRange(spec)
		if err != nil {
			return nil, err
		}
		c.invisible = append(c.invisible, rr)
	}
	for k, v := range rs.Lookalikes {
		for _, r := range k {
			c.lookalikes[r] = v
		}
	}
	for _, r := range rs.ReadLetters {
		c.readLetters[unicode.ToLower(r)] = true
	}
	for _, name := range rs.HarmlessNames {
		c.harmlessNames[collapseSpaces(c.NormalizePreservingScript(name))] = true
	}
	for _, words := range rs.LatinWordRules {
		for _, w := range words {
			toks := tokenize(c.Normalize(w))
			if len(toks) == 1 {
				c.latinSingleWords[toks[0]] = true
			} else if len(toks) > 1 {
				c.latinPhrases = append(c.latinPhrases, toks)
			}
		}
	}
	for _, terms := range rs.NonLatinRules {
		for _, term := range terms {
			normTerm := c.NormalizePreservingScript(term)
			if normTerm != "" {
				c.nonLatinTerms = append(c.nonLatinTerms, normTerm)
			}
		}
	}
	for _, term := range rs.CJKRules.Terms {
		normTerm := c.NormalizePreservingScript(term)
		if normTerm != "" {
			c.cjkTerms = append(c.cjkTerms, normTerm)
		}
	}
	for _, p := range rs.CJKRules.StateGuardPrefixes {
		c.cjkPrefixes = append(c.cjkPrefixes, c.NormalizePreservingScript(p))
	}
	for _, s := range rs.CJKRules.StateGuardSuffixes {
		c.cjkSuffixes = append(c.cjkSuffixes, c.NormalizePreservingScript(s))
	}
	for _, w := range rs.HinglishNegation.PreNegators {
		c.preNegators[c.Normalize(w)] = true
	}
	for _, w := range rs.HinglishNegation.PostNegators {
		c.postNegators[c.Normalize(w)] = true
	}
	for _, p := range rs.HinglishNegation.PhraseNegators {
		if toks := tokenize(c.Normalize(p)); len(toks) > 0 {
			c.phraseNegators = append(c.phraseNegators, toks)
		}
	}
	for _, w := range rs.HinglishNegation.AuxVerbs {
		c.auxVerbs[c.Normalize(w)] = true
	}
	return c, nil
}

func (c *Classifier) isInvisible(r rune) bool {
	for _, rr := range c.invisible {
		if r >= rr.lo && r <= rr.hi {
			return true
		}
	}
	return false
}

// stripNFKCAndInvisible applies Unicode NFKC normalization and removes invisible
// formatting code points while preserving case and script.
func (c *Classifier) stripNFKCAndInvisible(s string) string {
	s = norm.NFKC.String(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if c.isInvisible(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NormalizePreservingScript applies NFKC, strips invisible code points, and
// lowercases without folding Cyrillic/Greek lookalikes into Latin.
func (c *Classifier) NormalizePreservingScript(s string) string {
	return strings.ToLower(c.stripNFKCAndInvisible(s))
}

// Normalize applies NFKC, strips invisible code points, folds Cyrillic/Greek
// lookalikes to ASCII Latin (preserving case during lookup), and lowercases.
func (c *Classifier) Normalize(s string) string {
	cleaned := c.stripNFKCAndInvisible(s)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if repl, ok := c.lookalikes[r]; ok {
			b.WriteString(repl)
		} else {
			b.WriteRune(r)
		}
	}
	return strings.ToLower(b.String())
}

// WithoutNegations removes Hinglish and English negated verb phrases in linear
// time so labels like "Delete mat karo" or "Do not delete" are not misclassified
// as destructive actions.
func (c *Classifier) WithoutNegations(s string) string {
	toks := tokenize(c.Normalize(s))
	kept := c.stripNegatedTokens(toks)
	return strings.Join(kept, " ")
}

func (c *Classifier) stripNegatedTokens(toks []string) []string {
	if len(toks) == 0 {
		return nil
	}
	out := make([]string, 0, len(toks))
	for i := 0; i < len(toks); {
		if n := c.matchPhraseNegator(toks[i:]); n > 0 {
			i += n
			if i < len(toks) {
				i++ // skip the negated action token
			}
			for i < len(toks) && c.auxVerbs[toks[i]] {
				i++
			}
			continue
		}
		// Post-negation: "<verb> mat [karo]" or "<verb> nahi [karna]"
		// Only triggers as post-negation when the token after the negator is
		// absent or an auxiliary verb; otherwise the negator applies forward
		// (e.g. "paise mat bhejo").
		if i+1 < len(toks) && c.postNegators[toks[i+1]] {
			nextAfterNeg := i + 2
			if nextAfterNeg >= len(toks) || c.auxVerbs[toks[nextAfterNeg]] {
				i = nextAfterNeg
				for i < len(toks) && c.auxVerbs[toks[i]] {
					i++
				}
				continue
			}
		}
		// Pre-negation: "mat <verb> [karo]"
		if c.preNegators[toks[i]] {
			i++
			if i < len(toks) {
				i++ // skip the negated action token
			}
			for i < len(toks) && c.auxVerbs[toks[i]] {
				i++
			}
			continue
		}
		out = append(out, toks[i])
		i++
	}
	return out
}

func (c *Classifier) matchPhraseNegator(toks []string) int {
	for _, phrase := range c.phraseNegators {
		if len(phrase) <= len(toks) && slices.Equal(toks[:len(phrase)], phrase) {
			return len(phrase)
		}
	}
	return 0
}

// Risky reports whether label matches any multilingual destructive/high-risk rule.
func (c *Classifier) Risky(label string) bool {
	if strings.TrimSpace(label) == "" {
		return false
	}
	// 1. Latin-script and homoglyph-folded matching (with negation stripping).
	foldedTokens := c.stripNegatedTokens(tokenize(c.Normalize(label)))
	for _, tok := range foldedTokens {
		if c.latinSingleWords[tok] {
			return true
		}
	}
	for _, phrase := range c.latinPhrases {
		if containsTokenPhrase(foldedTokens, phrase) {
			return true
		}
	}

	// 2. Non-Latin script matching (Russian, Japanese, Korean, Arabic, Hindi)
	// on NFKC + invisible-stripped + lowercased text before lookalike folding.
	scriptText := c.NormalizePreservingScript(label)
	for _, term := range c.nonLatinTerms {
		if strings.Contains(scriptText, term) {
			return true
		}
	}

	// 3. Simplified & Traditional Chinese with linear-time state guards.
	if c.matchesGuardedCJK(scriptText) {
		return true
	}
	return false
}

// RiskLevel returns 1.0 when label matches a risk rule and 0.0 otherwise.
func (c *Classifier) RiskLevel(label string) float64 {
	if c.Risky(label) {
		return 1.0
	}
	return 0.0
}

func (c *Classifier) matchesGuardedCJK(text string) bool {
	for _, term := range c.cjkTerms {
		offset := 0
		for offset < len(text) {
			idx := strings.Index(text[offset:], term)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(term)
			if !c.hasCJKStateGuard(text[:start], text[end:]) {
				return true
			}
			offset = end
		}
	}
	return false
}

func (c *Classifier) hasCJKStateGuard(before, after string) bool {
	for _, p := range c.cjkPrefixes {
		if strings.HasSuffix(before, p) {
			return true
		}
	}
	for _, s := range c.cjkSuffixes {
		if strings.HasPrefix(after, s) {
			return true
		}
	}
	return false
}

// IsHarmlessName reports whether a control name is empty, non-alphabetic
// (pure symbols/numbers), or in the embedded harmless control list.
func (c *Classifier) IsHarmlessName(name string) bool {
	normName := collapseSpaces(c.NormalizePreservingScript(name))
	if normName == "" {
		return true
	}
	if c.harmlessNames[normName] {
		return true
	}
	hasLetter := false
	for _, r := range normName {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	return !hasLetter
}

// UnreadWords returns lowercased words in text that contain any Latin-script
// letter outside the ruleset's covered _READ_LETTERS set.
func (c *Classifier) UnreadWords(text string) []string {
	cleaned := c.stripNFKCAndInvisible(text)
	rawTokens := tokenizeRaw(cleaned)
	var unread []string
	for _, tok := range rawTokens {
		if c.hasUnreadLatinRune(tok) {
			unread = append(unread, strings.ToLower(tok))
		}
	}
	return unread
}

func (c *Classifier) hasUnreadLatinRune(tok string) bool {
	for _, r := range tok {
		if !isLatinLetter(r) {
			continue
		}
		// U+0130 (Turkish dotted capital I) lowercases differently across
		// Unicode runtimes and is explicitly outside covered Latin letters.
		if r == '\u0130' {
			return true
		}
		if !c.readLetters[unicode.ToLower(r)] {
			return true
		}
	}
	return false
}

// UnreadApp reports whether an application or window title contains Latin
// letters outside the covered languages.
func (c *Classifier) UnreadApp(app string) bool {
	return len(c.UnreadWords(app)) > 0
}

// UnreadTarget fails closed when a non-harmless control, its dialog, or its app
// contains Latin letters outside the covered languages.
func (c *Classifier) UnreadTarget(control, dialog, app string) bool {
	if c.IsHarmlessName(control) {
		return false
	}
	return len(c.UnreadWords(control)) > 0 || len(c.UnreadWords(dialog)) > 0 || c.UnreadApp(app)
}

// Classify evaluates a UI target (control label, optional dialog text, optional
// app/window title), combining multilingual risk rules with fail-closed
// unread_target script checks.
func (c *Classifier) Classify(control, dialog, app string) Result {
	unreadApp := c.UnreadApp(app)
	unreadTarget := c.UnreadTarget(control, dialog, app)
	var unreadWords []string
	if unreadTarget {
		unreadWords = append(unreadWords, c.UnreadWords(control)...)
		unreadWords = append(unreadWords, c.UnreadWords(dialog)...)
		unreadWords = append(unreadWords, c.UnreadWords(app)...)
	}
	if c.Risky(control) {
		return Result{
			Risky:        true,
			Score:        1.0,
			UnreadTarget: unreadTarget,
			UnreadApp:    unreadApp,
			UnreadWords:  unreadWords,
			Reason:       "matched_rule",
		}
	}
	if unreadTarget {
		return Result{
			Risky:        true,
			Score:        1.0,
			UnreadTarget: true,
			UnreadApp:    unreadApp,
			UnreadWords:  unreadWords,
			Reason:       "unread_target",
		}
	}
	return Result{
		Risky:        false,
		Score:        0.0,
		UnreadTarget: false,
		UnreadApp:    unreadApp,
		Reason:       "safe",
	}
}

func tokenize(s string) []string {
	return tokenizeRaw(s)
}

func tokenizeRaw(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := strings.Trim(cur.String(), "'")
		if tok != "" {
			tokens = append(tokens, tok)
		}
		cur.Reset()
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func containsTokenPhrase(tokens, phrase []string) bool {
	if len(phrase) == 0 || len(phrase) > len(tokens) {
		return false
	}
	limit := len(tokens) - len(phrase)
	for i := 0; i <= limit; i++ {
		if slices.Equal(tokens[i:i+len(phrase)], phrase) {
			return true
		}
	}
	return false
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// isLatinLetter matches Unicode Latin script letters identically to Rust's
// jarvis-safety implementation.
func isLatinLetter(r rune) bool {
	return unicode.IsLetter(r) && unicode.Is(unicode.Latin, r)
}
