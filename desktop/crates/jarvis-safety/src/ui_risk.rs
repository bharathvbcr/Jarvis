//! Shared multilingual UI risk classifier backed by the compile-time embedded
//! `rules/ui_risk_v1.json` ruleset.
//!
//! Mirrors `Jarvis/internal/decide/local` so Go orchestration and Rust safety
//! components evaluate identical linear-time rules with zero drift.

use std::collections::{HashMap, HashSet};
use std::sync::OnceLock;

use serde::{Deserialize, Serialize};
use unicode_normalization::UnicodeNormalization;

/// Canonical ruleset schema version supported by this module.
pub const RULESET_SCHEMA_VERSION: u32 = 1;

/// Compile-time embedded canonical multilingual UI risk ruleset.
pub const UI_RISK_V1_JSON: &str = include_str!("../../../../rules/ui_risk_v1.json");

/// Compile-time embedded JSON Schema for `ui_risk_v1.json`.
pub const UI_RISK_V1_SCHEMA_JSON: &str = include_str!("../../../../rules/ui_risk_v1.schema.json");

/// Declarative ruleset matching `rules/ui_risk_v1.schema.json`.
#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Ruleset {
    pub schema_version: u32,
    pub invisible_codepoints: Vec<String>,
    pub lookalikes: HashMap<String, String>,
    pub read_letters: String,
    pub harmless_names: Vec<String>,
    pub latin_word_rules: HashMap<String, Vec<String>>,
    pub non_latin_rules: HashMap<String, Vec<String>>,
    pub cjk_rules: CjkRules,
    pub hinglish_negation: HinglishNegation,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct CjkRules {
    pub terms: Vec<String>,
    pub state_guard_prefixes: Vec<String>,
    pub state_guard_suffixes: Vec<String>,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct HinglishNegation {
    pub pre_negators: Vec<String>,
    pub post_negators: Vec<String>,
    pub phrase_negators: Vec<String>,
    pub aux_verbs: Vec<String>,
}

/// Deterministic offline risk classification result.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Classification {
    pub risky: bool,
    pub score: f64,
    pub unread_target: bool,
    pub unread_app: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub unread_words: Vec<String>,
    pub reason: String,
}

/// Compiled linear-time multilingual UI risk classifier.
#[derive(Debug, Clone)]
pub struct Classifier {
    invisible: Vec<(u32, u32)>,
    lookalikes: HashMap<char, String>,
    read_letters: HashSet<char>,
    harmless_names: HashSet<String>,
    latin_single_words: HashSet<String>,
    latin_phrases: Vec<Vec<String>>,
    non_latin_terms: Vec<String>,
    cjk_terms: Vec<String>,
    cjk_prefixes: Vec<String>,
    cjk_suffixes: Vec<String>,
    pre_negators: HashSet<String>,
    post_negators: HashSet<String>,
    phrase_negators: Vec<Vec<String>>,
    aux_verbs: HashSet<String>,
}

/// Returns the default classifier compiled from the embedded `ui_risk_v1.json`.
pub fn default_classifier() -> &'static Classifier {
    static INSTANCE: OnceLock<Classifier> = OnceLock::new();
    INSTANCE.get_or_init(|| {
        let rs = parse_ruleset(UI_RISK_V1_JSON).expect("embedded ui_risk_v1.json must be valid");
        Classifier::compile(&rs).expect("embedded ui_risk_v1.json must compile")
    })
}

/// Strictly parses and validates a JSON ruleset string against the v1 schema.
pub fn parse_ruleset(raw: &str) -> Result<Ruleset, String> {
    let rs: Ruleset =
        serde_json::from_str(raw).map_err(|e| format!("ui_risk ruleset decode: {e}"))?;
    validate_ruleset(&rs)?;
    Ok(rs)
}

/// Enforces all schema constraints from `rules/ui_risk_v1.schema.json`.
pub fn validate_ruleset(rs: &Ruleset) -> Result<(), String> {
    if rs.schema_version != RULESET_SCHEMA_VERSION {
        return Err(format!(
            "ui_risk ruleset: schema_version {}, want {RULESET_SCHEMA_VERSION}",
            rs.schema_version
        ));
    }
    if rs.invisible_codepoints.is_empty() {
        return Err("ui_risk ruleset: invisible_codepoints must not be empty".to_string());
    }
    for (i, spec) in rs.invisible_codepoints.iter().enumerate() {
        parse_codepoint_range(spec)
            .map_err(|e| format!("ui_risk ruleset: invisible_codepoints[{i}] {spec:?}: {e}"))?;
    }
    if rs.lookalikes.is_empty() {
        return Err("ui_risk ruleset: lookalikes must not be empty".to_string());
    }
    for (k, v) in &rs.lookalikes {
        if k.chars().count() != 1 {
            return Err(format!(
                "ui_risk ruleset: lookalikes key {k:?} must be a single char"
            ));
        }
        if v.is_empty() || v.len() > 2 {
            return Err(format!(
                "ui_risk ruleset: lookalikes value {v:?} for {k:?} must have length 1..2"
            ));
        }
    }
    if rs.read_letters.chars().count() < 26 {
        return Err("ui_risk ruleset: read_letters must contain at least 26 letters".to_string());
    }
    validate_non_empty_list("harmless_names", &rs.harmless_names)?;
    validate_word_rule_map("latin_word_rules", &rs.latin_word_rules)?;
    validate_word_rule_map("non_latin_rules", &rs.non_latin_rules)?;
    validate_non_empty_list("cjk_rules.terms", &rs.cjk_rules.terms)?;
    validate_non_empty_list(
        "cjk_rules.state_guard_prefixes",
        &rs.cjk_rules.state_guard_prefixes,
    )?;
    validate_non_empty_list(
        "cjk_rules.state_guard_suffixes",
        &rs.cjk_rules.state_guard_suffixes,
    )?;
    validate_non_empty_list(
        "hinglish_negation.pre_negators",
        &rs.hinglish_negation.pre_negators,
    )?;
    validate_non_empty_list(
        "hinglish_negation.post_negators",
        &rs.hinglish_negation.post_negators,
    )?;
    validate_non_empty_list(
        "hinglish_negation.phrase_negators",
        &rs.hinglish_negation.phrase_negators,
    )?;
    validate_non_empty_list(
        "hinglish_negation.aux_verbs",
        &rs.hinglish_negation.aux_verbs,
    )?;
    Ok(())
}

fn validate_non_empty_list(field: &str, items: &[String]) -> Result<(), String> {
    if items.is_empty() {
        return Err(format!("ui_risk ruleset: {field} must not be empty"));
    }
    for (i, s) in items.iter().enumerate() {
        if s.trim().is_empty() {
            return Err(format!("ui_risk ruleset: {field}[{i}] must not be empty"));
        }
    }
    Ok(())
}

fn validate_word_rule_map(field: &str, map: &HashMap<String, Vec<String>>) -> Result<(), String> {
    if map.is_empty() {
        return Err(format!("ui_risk ruleset: {field} must not be empty"));
    }
    for (lang, words) in map {
        if lang.trim().is_empty() {
            return Err(format!("ui_risk ruleset: {field} has empty language key"));
        }
        validate_non_empty_list(&format!("{field}.{lang}"), words)?;
    }
    Ok(())
}

fn parse_codepoint_range(spec: &str) -> Result<(u32, u32), String> {
    if let Some((lo_s, hi_s)) = spec.split_once('-') {
        let lo = parse_hex_codepoint(lo_s)?;
        let hi = parse_hex_codepoint(hi_s)?;
        if hi < lo {
            return Err(format!("range end {hi:X} < start {lo:X}"));
        }
        Ok((lo, hi))
    } else {
        let cp = parse_hex_codepoint(spec)?;
        Ok((cp, cp))
    }
}

fn parse_hex_codepoint(s: &str) -> Result<u32, String> {
    if s.len() < 4 || s.len() > 6 {
        return Err(format!("hex code point {s:?} must be 4..6 hex digits"));
    }
    let val = u32::from_str_radix(s, 16).map_err(|_| format!("invalid hex code point {s:?}"))?;
    if val > 0x10_FFFF {
        return Err(format!("code point {s:?} exceeds Unicode max"));
    }
    Ok(val)
}

impl Classifier {
    /// Compiles a validated [`Ruleset`] into linear-time lookup tables.
    pub fn compile(rs: &Ruleset) -> Result<Self, String> {
        validate_ruleset(rs)?;
        let mut invisible = Vec::with_capacity(rs.invisible_codepoints.len());
        for spec in &rs.invisible_codepoints {
            invisible.push(parse_codepoint_range(spec)?);
        }
        let mut lookalikes = HashMap::with_capacity(rs.lookalikes.len());
        for (k, v) in &rs.lookalikes {
            if let Some(ch) = k.chars().next() {
                lookalikes.insert(ch, v.clone());
            }
        }
        let mut read_letters = HashSet::with_capacity(rs.read_letters.len());
        for ch in rs.read_letters.chars() {
            for lc in ch.to_lowercase() {
                read_letters.insert(lc);
            }
        }

        let mut c = Self {
            invisible,
            lookalikes,
            read_letters,
            harmless_names: HashSet::with_capacity(rs.harmless_names.len()),
            latin_single_words: HashSet::new(),
            latin_phrases: Vec::new(),
            non_latin_terms: Vec::new(),
            cjk_terms: Vec::new(),
            cjk_prefixes: Vec::new(),
            cjk_suffixes: Vec::new(),
            pre_negators: HashSet::with_capacity(rs.hinglish_negation.pre_negators.len()),
            post_negators: HashSet::with_capacity(rs.hinglish_negation.post_negators.len()),
            phrase_negators: Vec::new(),
            aux_verbs: HashSet::with_capacity(rs.hinglish_negation.aux_verbs.len()),
        };

        for name in &rs.harmless_names {
            c.harmless_names
                .insert(collapse_spaces(&c.normalize_preserving_script(name)));
        }
        for words in rs.latin_word_rules.values() {
            for w in words {
                let toks = tokenize(&c.normalize(w));
                if toks.len() == 1 {
                    c.latin_single_words.insert(toks[0].clone());
                } else if toks.len() > 1 {
                    c.latin_phrases.push(toks);
                }
            }
        }
        for terms in rs.non_latin_rules.values() {
            for term in terms {
                let norm = c.normalize_preserving_script(term);
                if !norm.is_empty() {
                    c.non_latin_terms.push(norm);
                }
            }
        }
        for term in &rs.cjk_rules.terms {
            let norm = c.normalize_preserving_script(term);
            if !norm.is_empty() {
                c.cjk_terms.push(norm);
            }
        }
        for p in &rs.cjk_rules.state_guard_prefixes {
            c.cjk_prefixes.push(c.normalize_preserving_script(p));
        }
        for s in &rs.cjk_rules.state_guard_suffixes {
            c.cjk_suffixes.push(c.normalize_preserving_script(s));
        }
        for w in &rs.hinglish_negation.pre_negators {
            c.pre_negators.insert(c.normalize(w));
        }
        for w in &rs.hinglish_negation.post_negators {
            c.post_negators.insert(c.normalize(w));
        }
        for p in &rs.hinglish_negation.phrase_negators {
            let toks = tokenize(&c.normalize(p));
            if !toks.is_empty() {
                c.phrase_negators.push(toks);
            }
        }
        for w in &rs.hinglish_negation.aux_verbs {
            c.aux_verbs.insert(c.normalize(w));
        }

        Ok(c)
    }

    fn is_invisible(&self, ch: char) -> bool {
        let cp = ch as u32;
        self.invisible.iter().any(|&(lo, hi)| cp >= lo && cp <= hi)
    }

    fn strip_nfkc_and_invisible(&self, s: &str) -> String {
        s.nfkc().filter(|&ch| !self.is_invisible(ch)).collect()
    }

    /// Applies NFKC, strips invisible code points, and lowercases while preserving script.
    pub fn normalize_preserving_script(&self, s: &str) -> String {
        self.strip_nfkc_and_invisible(s).to_lowercase()
    }

    /// Applies NFKC, strips invisible code points, folds Cyrillic/Greek lookalikes, and lowercases.
    pub fn normalize(&self, s: &str) -> String {
        let cleaned = self.strip_nfkc_and_invisible(s);
        let mut out = String::with_capacity(cleaned.len());
        for ch in cleaned.chars() {
            if let Some(repl) = self.lookalikes.get(&ch) {
                out.push_str(repl);
            } else {
                out.push(ch);
            }
        }
        out.to_lowercase()
    }

    /// Removes Hinglish and English negated verb phrases in linear time.
    pub fn without_negations(&self, s: &str) -> String {
        let toks = tokenize(&self.normalize(s));
        self.strip_negated_tokens(&toks).join(" ")
    }

    fn strip_negated_tokens(&self, toks: &[String]) -> Vec<String> {
        let mut out = Vec::with_capacity(toks.len());
        let mut i = 0;
        while i < toks.len() {
            if let Some(n) = self.match_phrase_negator(&toks[i..]) {
                i += n;
                if i < toks.len() {
                    i += 1;
                }
                while i < toks.len() && self.aux_verbs.contains(&toks[i]) {
                    i += 1;
                }
                continue;
            }
            if i + 1 < toks.len() && self.post_negators.contains(&toks[i + 1]) {
                let next_after = i + 2;
                if next_after >= toks.len() || self.aux_verbs.contains(&toks[next_after]) {
                    i = next_after;
                    while i < toks.len() && self.aux_verbs.contains(&toks[i]) {
                        i += 1;
                    }
                    continue;
                }
            }
            if self.pre_negators.contains(&toks[i]) {
                i += 1;
                if i < toks.len() {
                    i += 1;
                }
                while i < toks.len() && self.aux_verbs.contains(&toks[i]) {
                    i += 1;
                }
                continue;
            }
            out.push(toks[i].clone());
            i += 1;
        }
        out
    }

    fn match_phrase_negator(&self, toks: &[String]) -> Option<usize> {
        for phrase in &self.phrase_negators {
            if phrase.len() <= toks.len() && toks[..phrase.len()] == phrase[..] {
                return Some(phrase.len());
            }
        }
        None
    }

    /// Reports whether `label` matches any multilingual risk rule.
    pub fn risky(&self, label: &str) -> bool {
        if label.trim().is_empty() {
            return false;
        }
        let folded_tokens = self.strip_negated_tokens(&tokenize(&self.normalize(label)));
        if folded_tokens
            .iter()
            .any(|tok| self.latin_single_words.contains(tok))
        {
            return true;
        }
        if self
            .latin_phrases
            .iter()
            .any(|phrase| contains_token_phrase(&folded_tokens, phrase))
        {
            return true;
        }

        let script_text = self.normalize_preserving_script(label);
        if self
            .non_latin_terms
            .iter()
            .any(|term| script_text.contains(term.as_str()))
        {
            return true;
        }

        self.matches_guarded_cjk(&script_text)
    }

    /// Returns `1.0` when `label` matches a risk rule and `0.0` otherwise.
    pub fn risk_level(&self, label: &str) -> f64 {
        if self.risky(label) { 1.0 } else { 0.0 }
    }

    fn matches_guarded_cjk(&self, text: &str) -> bool {
        for term in &self.cjk_terms {
            let mut offset = 0;
            while offset < text.len() {
                let Some(idx) = text[offset..].find(term.as_str()) else {
                    break;
                };
                let start = offset + idx;
                let end = start + term.len();
                if !self.has_cjk_state_guard(&text[..start], &text[end..]) {
                    return true;
                }
                offset = end;
            }
        }
        false
    }

    fn has_cjk_state_guard(&self, before: &str, after: &str) -> bool {
        self.cjk_prefixes
            .iter()
            .any(|p| before.ends_with(p.as_str()))
            || self
                .cjk_suffixes
                .iter()
                .any(|s| after.starts_with(s.as_str()))
    }

    /// Reports whether `name` is empty, non-alphabetic, or in the harmless control list.
    pub fn is_harmless_name(&self, name: &str) -> bool {
        let norm_name = collapse_spaces(&self.normalize_preserving_script(name));
        if norm_name.is_empty() || self.harmless_names.contains(&norm_name) {
            return true;
        }
        !norm_name.chars().any(char::is_alphabetic)
    }

    /// Returns lowercased words containing any Latin-script letter outside `_READ_LETTERS`.
    pub fn unread_words(&self, text: &str) -> Vec<String> {
        let cleaned = self.strip_nfkc_and_invisible(text);
        let raw_tokens = tokenize(&cleaned);
        let mut unread = Vec::new();
        for tok in raw_tokens {
            if self.has_unread_latin_char(&tok) {
                unread.push(tok.to_lowercase());
            }
        }
        unread
    }

    fn has_unread_latin_char(&self, tok: &str) -> bool {
        for ch in tok.chars() {
            if !is_latin_letter(ch) {
                continue;
            }
            if ch == '\u{0130}' {
                return true;
            }
            let mut lower = ch.to_lowercase();
            let first = lower.next();
            if lower.next().is_some() {
                return true;
            }
            if let Some(lc) = first
                && !self.read_letters.contains(&lc)
            {
                return true;
            }
        }
        false
    }

    /// Reports whether an application or window title contains unread Latin letters.
    pub fn unread_app(&self, app: &str) -> bool {
        !self.unread_words(app).is_empty()
    }

    /// Fails closed when a non-harmless control, its dialog, or its app contains unread Latin letters.
    pub fn unread_target(&self, control: &str, dialog: &str, app: &str) -> bool {
        if self.is_harmless_name(control) {
            return false;
        }
        !self.unread_words(control).is_empty()
            || !self.unread_words(dialog).is_empty()
            || self.unread_app(app)
    }

    /// Classifies a UI target combining multilingual risk rules with fail-closed `unread_target`.
    pub fn classify(&self, control: &str, dialog: &str, app: &str) -> Classification {
        let unread_app = self.unread_app(app);
        let unread_target = self.unread_target(control, dialog, app);
        let mut unread_words = Vec::new();
        if unread_target {
            unread_words.extend(self.unread_words(control));
            unread_words.extend(self.unread_words(dialog));
            unread_words.extend(self.unread_words(app));
        }
        if self.risky(control) {
            return Classification {
                risky: true,
                score: 1.0,
                unread_target,
                unread_app,
                unread_words,
                reason: "matched_rule".to_string(),
            };
        }
        if unread_target {
            return Classification {
                risky: true,
                score: 1.0,
                unread_target: true,
                unread_app,
                unread_words,
                reason: "unread_target".to_string(),
            };
        }
        Classification {
            risky: false,
            score: 0.0,
            unread_target: false,
            unread_app,
            unread_words: Vec::new(),
            reason: "safe".to_string(),
        }
    }
}

fn tokenize(s: &str) -> Vec<String> {
    let mut tokens = Vec::new();
    let mut cur = String::new();
    let flush = |cur: &mut String, tokens: &mut Vec<String>| {
        if cur.is_empty() {
            return;
        }
        let trimmed = cur.trim_matches('\'');
        if !trimmed.is_empty() {
            tokens.push(trimmed.to_string());
        }
        cur.clear();
    };
    for ch in s.chars() {
        if ch.is_alphabetic() || ch.is_numeric() || ch == '\'' {
            cur.push(ch);
        } else {
            flush(&mut cur, &mut tokens);
        }
    }
    flush(&mut cur, &mut tokens);
    tokens
}

fn contains_token_phrase(tokens: &[String], phrase: &[String]) -> bool {
    if phrase.is_empty() || phrase.len() > tokens.len() {
        return false;
    }
    tokens.windows(phrase.len()).any(|w| w == phrase)
}

fn collapse_spaces(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Matches Unicode Latin script letters identically to Go's `unicode.IsLetter(r) && unicode.Is(unicode.Latin, r)`.
fn is_latin_letter(ch: char) -> bool {
    if !ch.is_alphabetic() {
        return false;
    }
    let cp = ch as u32;
    matches!(
        cp,
        0x0041..=0x005A
            | 0x0061..=0x007A
            | 0x00AA
            | 0x00BA
            | 0x00C0..=0x00D6
            | 0x00D8..=0x00F6
            | 0x00F8..=0x02B8
            | 0x02E0..=0x02E4
            | 0x1D00..=0x1D25
            | 0x1D2C..=0x1D5C
            | 0x1D62..=0x1D65
            | 0x1D6B..=0x1D77
            | 0x1D79..=0x1DBE
            | 0x1E00..=0x1EFF
            | 0x2071
            | 0x207F
            | 0x2090..=0x209C
            | 0x212A..=0x212B
            | 0x2132
            | 0x214E
            | 0x2160..=0x2188
            | 0x2C60..=0x2C7F
            | 0xA722..=0xA787
            | 0xA78B..=0xA7FF
            | 0xAB30..=0xAB6B
            | 0xFB00..=0xFB06
            | 0xFF21..=0xFF3A
            | 0xFF41..=0xFF5A
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    const GOLDEN_JSON: &str = include_str!("../../../../rules/ui_risk_v1.golden.json");

    #[derive(Debug, Deserialize)]
    struct GoldenCorpus {
        schema_version: u32,
        vectors: Vec<GoldenVector>,
    }

    #[derive(Debug, Deserialize)]
    struct GoldenVector {
        id: String,
        control: String,
        dialog: String,
        app: String,
        want_risky: bool,
        want_unread_target: bool,
        want_unread_app: bool,
        want_reason: String,
    }

    #[test]
    fn embedded_schema_and_ruleset_are_valid() {
        let schema: serde_json::Value =
            serde_json::from_str(UI_RISK_V1_SCHEMA_JSON).expect("schema JSON parses");
        assert_eq!(
            schema["additionalProperties"],
            serde_json::Value::Bool(false)
        );
        let rs = parse_ruleset(UI_RISK_V1_JSON).expect("embedded ruleset parses");
        Classifier::compile(&rs).expect("embedded ruleset compiles");
    }

    #[test]
    fn rejects_malformed_and_empty_word_lists() {
        let mut raw_val: serde_json::Value =
            serde_json::from_str(UI_RISK_V1_JSON).expect("ruleset parses");
        raw_val["unexpected_field"] = serde_json::Value::Bool(true);
        assert!(
            parse_ruleset(&raw_val.to_string()).is_err(),
            "unknown field must be rejected"
        );

        let base = parse_ruleset(UI_RISK_V1_JSON).expect("base ruleset parses");

        let mut wrong_ver = base.clone();
        wrong_ver.schema_version = 2;
        assert!(validate_ruleset(&wrong_ver).is_err());

        let mut empty_words = base.clone();
        empty_words
            .latin_word_rules
            .insert("pl".to_string(), vec![]);
        assert!(validate_ruleset(&empty_words).is_err());

        let mut empty_cjk = base.clone();
        empty_cjk.cjk_rules.terms.clear();
        assert!(validate_ruleset(&empty_cjk).is_err());

        let mut bad_cp = base.clone();
        bad_cp.invisible_codepoints = vec!["ZZZZ".to_string()];
        assert!(validate_ruleset(&bad_cp).is_err());
    }

    #[test]
    fn golden_corpus_conformance() {
        let corpus: GoldenCorpus = serde_json::from_str(GOLDEN_JSON).expect("golden corpus parses");
        assert_eq!(corpus.schema_version, RULESET_SCHEMA_VERSION);
        assert!(!corpus.vectors.is_empty());

        let c = default_classifier();
        for v in &corpus.vectors {
            let got = c.classify(&v.control, &v.dialog, &v.app);
            assert_eq!(
                (
                    got.risky,
                    got.unread_target,
                    got.unread_app,
                    got.reason.as_str()
                ),
                (
                    v.want_risky,
                    v.want_unread_target,
                    v.want_unread_app,
                    v.want_reason.as_str()
                ),
                "vector {} failed: control={:?} dialog={:?} app={:?} got={:?}",
                v.id,
                v.control,
                v.dialog,
                v.app,
                got
            );
        }
    }
}
