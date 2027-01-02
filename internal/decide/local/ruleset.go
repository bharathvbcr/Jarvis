package local

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// RulesetSchemaVersion is the only schema_version accepted by this package.
const RulesetSchemaVersion = 1

// Ruleset is the declarative schema for rules/ui_risk_v1.json.
// All fields are linear-time primitives so Go and Rust evaluate identical rules
// without backtracking.
type Ruleset struct {
	SchemaVersion       int                 `json:"schema_version"`
	InvisibleCodepoints []string            `json:"invisible_codepoints"`
	Lookalikes          map[string]string   `json:"lookalikes"`
	ReadLetters         string              `json:"read_letters"`
	HarmlessNames       []string            `json:"harmless_names"`
	LatinWordRules      map[string][]string `json:"latin_word_rules"`
	NonLatinRules       map[string][]string `json:"non_latin_rules"`
	CJKRules            CJKRules            `json:"cjk_rules"`
	HinglishNegation    HinglishNegation    `json:"hinglish_negation"`
}

// CJKRules defines CJK destructive terms and linear-time state guards.
type CJKRules struct {
	Terms              []string `json:"terms"`
	StateGuardPrefixes []string `json:"state_guard_prefixes"`
	StateGuardSuffixes []string `json:"state_guard_suffixes"`
}

// HinglishNegation defines token-level negation stripping rules.
type HinglishNegation struct {
	PreNegators    []string `json:"pre_negators"`
	PostNegators   []string `json:"post_negators"`
	PhraseNegators []string `json:"phrase_negators"`
	AuxVerbs       []string `json:"aux_verbs"`
}

type runeRange struct {
	lo rune
	hi rune
}

// ParseRuleset strictly decodes and validates a JSON ruleset against the v1 schema.
func ParseRuleset(raw []byte) (Ruleset, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rs Ruleset
	if err := dec.Decode(&rs); err != nil {
		return Ruleset{}, fmt.Errorf("local ruleset decode: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Ruleset{}, errors.New("local ruleset decode: trailing data after JSON object")
	}
	if err := ValidateRuleset(rs); err != nil {
		return Ruleset{}, err
	}
	return rs, nil
}

// ValidateRuleset enforces all schema constraints from rules/ui_risk_v1.schema.json.
func ValidateRuleset(rs Ruleset) error {
	if rs.SchemaVersion != RulesetSchemaVersion {
		return fmt.Errorf("local ruleset: schema_version %d, want %d", rs.SchemaVersion, RulesetSchemaVersion)
	}
	if len(rs.InvisibleCodepoints) == 0 {
		return errors.New("local ruleset: invisible_codepoints must not be empty")
	}
	for i, spec := range rs.InvisibleCodepoints {
		if _, err := parseCodepointRange(spec); err != nil {
			return fmt.Errorf("local ruleset: invisible_codepoints[%d] %q: %w", i, spec, err)
		}
	}
	if len(rs.Lookalikes) == 0 {
		return errors.New("local ruleset: lookalikes must not be empty")
	}
	for k, v := range rs.Lookalikes {
		if utf8.RuneCountInString(k) != 1 {
			return fmt.Errorf("local ruleset: lookalikes key %q must be a single rune", k)
		}
		if len(v) < 1 || len(v) > 2 {
			return fmt.Errorf("local ruleset: lookalikes value %q for %q must have length 1..2", v, k)
		}
	}
	if utf8.RuneCountInString(rs.ReadLetters) < 26 {
		return errors.New("local ruleset: read_letters must contain at least 26 letters")
	}
	if err := validateNonEmptyList("harmless_names", rs.HarmlessNames); err != nil {
		return err
	}
	if err := validateWordRuleMap("latin_word_rules", rs.LatinWordRules); err != nil {
		return err
	}
	if err := validateWordRuleMap("non_latin_rules", rs.NonLatinRules); err != nil {
		return err
	}
	if err := validateNonEmptyList("cjk_rules.terms", rs.CJKRules.Terms); err != nil {
		return err
	}
	if err := validateNonEmptyList("cjk_rules.state_guard_prefixes", rs.CJKRules.StateGuardPrefixes); err != nil {
		return err
	}
	if err := validateNonEmptyList("cjk_rules.state_guard_suffixes", rs.CJKRules.StateGuardSuffixes); err != nil {
		return err
	}
	if err := validateNonEmptyList("hinglish_negation.pre_negators", rs.HinglishNegation.PreNegators); err != nil {
		return err
	}
	if err := validateNonEmptyList("hinglish_negation.post_negators", rs.HinglishNegation.PostNegators); err != nil {
		return err
	}
	if err := validateNonEmptyList("hinglish_negation.phrase_negators", rs.HinglishNegation.PhraseNegators); err != nil {
		return err
	}
	if err := validateNonEmptyList("hinglish_negation.aux_verbs", rs.HinglishNegation.AuxVerbs); err != nil {
		return err
	}
	return nil
}

func validateNonEmptyList(field string, items []string) error {
	if len(items) == 0 {
		return fmt.Errorf("local ruleset: %s must not be empty", field)
	}
	for i, s := range items {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("local ruleset: %s[%d] must not be empty", field, i)
		}
	}
	return nil
}

func validateWordRuleMap(field string, m map[string][]string) error {
	if len(m) == 0 {
		return fmt.Errorf("local ruleset: %s must not be empty", field)
	}
	for lang, words := range m {
		if strings.TrimSpace(lang) == "" {
			return fmt.Errorf("local ruleset: %s has empty language key", field)
		}
		if err := validateNonEmptyList(field+"."+lang, words); err != nil {
			return err
		}
	}
	return nil
}

func parseCodepointRange(spec string) (runeRange, error) {
	loStr, hiStr, hasRange := strings.Cut(spec, "-")
	lo, err := parseHexRune(loStr)
	if err != nil {
		return runeRange{}, err
	}
	if !hasRange {
		return runeRange{lo: lo, hi: lo}, nil
	}
	hi, err := parseHexRune(hiStr)
	if err != nil {
		return runeRange{}, err
	}
	if hi < lo {
		return runeRange{}, fmt.Errorf("range end %X < start %X", hi, lo)
	}
	return runeRange{lo: lo, hi: hi}, nil
}

func parseHexRune(s string) (rune, error) {
	if len(s) < 4 || len(s) > 6 {
		return 0, fmt.Errorf("hex code point %q must be 4..6 hex digits", s)
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil || v > utf8.MaxRune {
		return 0, fmt.Errorf("invalid hex code point %q", s)
	}
	return rune(v), nil
}
