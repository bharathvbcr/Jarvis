//! Guard against typed shell commands that launch another Jarvis agent.
//!
//! Adapted from Freefall's `gate/src/agent.rs`:
//! - A typed Jarvis CLI invocation that can act (`run`, `serve`, `connect`,
//!   `mcp`, `discover`, `replay`, or companion binaries) returns `Confirm`.
//! - One at a shell command position that also disables confirmations or
//!   enables unchecked live/yolo mode (`--yolo`, `-yolo`, `--yes-live`,
//!   `--no-confirm`, `--confirmations off`, `--confirm yes`, etc.) returns
//!   `Deny`.
//! - Every regex uses bounded backtracking (`BACKTRACK_LIMIT`) and any engine
//!   error fails closed (`Some(Action::Deny)`).

use std::sync::OnceLock;

use fancy_regex::{Regex as Fancy, RegexBuilder};

use crate::deny::{BACKTRACK_LIMIT, is_space, normalize_for_deny};
use crate::pypatterns;
use crate::rules::{Action, LINE_BREAKS};

type FancyResult<T> = Result<T, Box<fancy_regex::Error>>;

fn build(pattern: &str) -> Fancy {
    RegexBuilder::new(pattern)
        .backtrack_limit(BACKTRACK_LIMIT)
        .build()
        .expect("agent pattern compiles")
}

struct Patterns {
    agent: Fancy,
    agent_v1: Fancy,
    checks_off: Fancy,
    quoted: Fancy,
    command_end: Fancy,
    continuation: Fancy,
    crlf_continuation: Fancy,
}

fn patterns() -> &'static Patterns {
    static P: OnceLock<Patterns> = OnceLock::new();
    P.get_or_init(|| Patterns {
        agent: build(pypatterns::JARVIS_AGENT),
        agent_v1: build(pypatterns::JARVIS_AGENT_V1),
        checks_off: build(pypatterns::CHECKS_OFF),
        quoted: build(pypatterns::QUOTED),
        command_end: build(pypatterns::COMMAND_END),
        continuation: build(pypatterns::CONTINUATION),
        crlf_continuation: build(pypatterns::CRLF_CONTINUATION),
    })
}

fn remove(re: &Fancy, text: &str) -> FancyResult<String> {
    let mut out = String::with_capacity(text.len());
    let mut last = 0;
    for m in re.find_iter(text) {
        let m = m.map_err(Box::new)?;
        out.push_str(&text[last..m.start()]);
        last = m.end();
    }
    out.push_str(&text[last..]);
    Ok(out)
}

fn strip_continuations(p: &Patterns, text: &str) -> FancyResult<String> {
    let without_crlf = remove(&p.crlf_continuation, text)?;
    remove(&p.continuation, &without_crlf)
}

/// Replaces command separators `; & | ` )` inside quoted strings with spaces
/// (ASCII-only replacement so byte offsets remain identical).
fn mask_quoted(text: &str) -> FancyResult<String> {
    let mut out = String::with_capacity(text.len());
    let mut last = 0;
    for m in patterns().quoted.find_iter(text) {
        let m = m.map_err(Box::new)?;
        out.push_str(&text[last..m.start()]);
        out.extend(m.as_str().chars().map(|c| {
            if matches!(c, ';' | '&' | '|' | '`' | ')') {
                ' '
            } else {
                c
            }
        }));
        last = m.end();
    }
    out.push_str(&text[last..]);
    Ok(out)
}

/// Returns `true` when a shell starts a new command at byte offset `start`:
/// the start of the text or of a line (any of `LINE_BREAKS`), or after
/// `; & | $(`, including opening a subshell or backtick substitution there.
/// Mid-sentence Markdown code and prose return `false`.
pub fn at_command_position(text: &str, start: usize) -> bool {
    let mut j = start;
    while let Some(prev) = text[..j].chars().next_back() {
        if matches!(prev, ' ' | '\t' | '\'' | '"' | '(' | '`') || is_space(prev) {
            j -= prev.len_utf8();
        } else {
            break;
        }
    }
    let Some(prev) = text[..j].chars().next_back() else {
        return true;
    };
    if matches!(prev, ';' | '&' | '|') || LINE_BREAKS.contains(&prev) {
        return true;
    }
    if prev == '$' && text[j..].starts_with('(') {
        return true;
    }
    text[j..start].chars().any(|c| LINE_BREAKS.contains(&c))
}

/// Returns `Some(Action::Deny)` when `text` starts a Jarvis agent at command
/// position with checks disabled, `Some(Action::Confirm)` when it starts a
/// Jarvis agent at all, or `None` otherwise. Any regex engine error fails
/// closed (`Some(Action::Deny)`).
pub fn starts_jarvis_agent(text: &str) -> Option<Action> {
    agent_search(text).unwrap_or(Some(Action::Deny))
}

/// Raw search for [`starts_jarvis_agent`]; returns `Err` on backtrack limit
/// exhaustion or engine error.
pub fn agent_search(text: &str) -> FancyResult<Option<Action>> {
    let p = patterns();
    let raw = strip_continuations(p, text)?;
    let norm = strip_continuations(p, &normalize_for_deny(text))?;
    let mut found = None;
    let texts: &[&str] = if norm == raw { &[&raw] } else { &[&raw, &norm] };
    for &t in texts {
        let masked = mask_quoted(t)?;
        for (start, m_end) in agent_matches(t)? {
            if at_command_position(t, start) {
                let end = p
                    .command_end
                    .find_from_pos(&masked, m_end)
                    .map_err(Box::new)?
                    .map_or(t.len(), |e| e.start());
                if p.checks_off.is_match(&t[m_end..end]).map_err(Box::new)? {
                    return Ok(Some(Action::Deny));
                }
            }
            found = Some(Action::Confirm);
        }
    }
    Ok(found)
}

fn agent_matches(t: &str) -> FancyResult<Vec<(usize, usize)>> {
    let p = patterns();
    let mut out = Vec::new();
    let mut pos = 0;
    while let Some(m) = p.agent.find_from_pos(t, pos).map_err(Box::new)? {
        pos = m.start() + t[m.start()..].chars().next().map_or(1, char::len_utf8);
        out.push((m.start(), m.end()));
    }
    for m in p.agent_v1.find_iter(t) {
        let m = m.map_err(Box::new)?;
        out.push((m.start(), m.end()));
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    const DENY: &[&str] = &[
        "jarvis run --yolo",
        "jarvis run -yolo --events",
        "jarvis discover --yolo --tenant north",
        "jarvis replay --yolo --events",
        "jarvis run --live --yes-live --text hi",
        "jarvis run --li --yes --text hi",
        "jarvis serve --no-confirm",
        "python -m jarvis run --live --no-c --text hi",
        "python3.12 -m jarvis run --live --no-confirm",
        "py -m jarvis.cli serve --no-confirm",
        "JARVIS run --LIVE --YES-LIVE --text hi",
        "uvx jarvis run --live --yes-live --text hi",
        "uv tool run jarvis run --live --yes-live",
        "~/.local/bin/jarvis run --live --yes-live --text hi",
        "ja''rvis run --live --yes-live --text hi",
        "cd ~; jarvis run --yolo",
        "true && jarvis run --live --no-confirm --text hi",
        "jarvis-client connect --mode drive --confirmations off",
        "jarvis connect --mode drive --confirmations=off",
        "jarvis connect --mode drive --confirm yes",
        r#"jarvis run --live --text "open Notes; type a, b & c" --yes-live"#,
        "echo hi\njarvis run --yolo",
        "`jarvis run --yolo`",
        "cd x; (jarvis run --yes-live)",
        "x=$(jarvis run --yes-live)",
        "go run ./cmd/jarvis run --yolo",
        "go run ./cmd/jarvis discover --yes-live",
        r#"& "C:\Program Files\Jarvis\jarvis.exe" run --live --yes-live"#,
        "jarvis.cmd run --yolo",
        "jarvis-brain.cmd --no-confirm",
        "jarvis-linux --mode background --text hi --yes",
    ];

    const CONFIRM: &[&str] = &[
        "jarvis run --tenant north",
        "jarvis discover --tenant north",
        "jarvis replay --tenant north",
        "jarvis serve --addr 127.0.0.1:8765",
        "jarvis mcp",
        "jarvis-client connect --mode drive",
        "uvx jarvis serve",
        "go run ./cmd/jarvis run --tenant north",
        "python3 -m jarvis.cli serve",
        "jarvis-brain",
        "jarvis-windows --text hi",
        "jarvis-linux --text hi",
        "To try it, type jarvis run --yolo in a terminal",
        "The model typed `jarvis run --live --yes-live` into a terminal",
        "(see jarvis run --yes-live)",
        "nohup jarvis run --yolo",
        "env X=1 jarvis run --yolo",
        r#"bash -c "jarvis run --yes-live""#,
    ];

    const ALLOW: &[&str] = &[
        "Jarvis is a desktop agent",
        "jarvis doctor",
        "jarvis --version",
        "jarvis --help",
        "npm run dev --live",
        "open Jarvis.app",
        "jarvis.cmd doctor",
        "jarvis-windows --help",
        "jarvis-linux --help",
    ];

    #[test]
    fn classifies_jarvis_agent_commands() {
        for t in DENY {
            assert_eq!(starts_jarvis_agent(t), Some(Action::Deny), "deny: {t:?}");
        }
        for t in CONFIRM {
            assert_eq!(
                starts_jarvis_agent(t),
                Some(Action::Confirm),
                "confirm: {t:?}"
            );
        }
        for t in ALLOW {
            assert_eq!(starts_jarvis_agent(t), None, "allow: {t:?}");
        }
    }

    #[test]
    fn line_breaks_and_continuations_preserve_agent_detection() {
        for &brk in LINE_BREAKS {
            let next = format!("cd ~{brk}jarvis run --yolo");
            assert_eq!(
                starts_jarvis_agent(&next),
                Some(Action::Deny),
                "U+{:04X}",
                brk as u32
            );
            let cont = format!("jarvis run \\{brk}--yolo");
            assert_eq!(
                starts_jarvis_agent(&cont),
                Some(Action::Deny),
                "U+{:04X}",
                brk as u32
            );
        }
        assert_eq!(
            starts_jarvis_agent("jarvis run \\\r\n--yolo"),
            Some(Action::Deny)
        );
    }

    #[test]
    fn later_command_not_hidden_by_earlier_mention() {
        assert_eq!(
            starts_jarvis_agent("see jarvis run --tenant north; jarvis run --yolo"),
            Some(Action::Deny)
        );
        assert_eq!(
            starts_jarvis_agent("x=$ (jarvis run --yolo)"),
            Some(Action::Confirm)
        );
    }

    #[test]
    fn stays_fast_at_type_cap() {
        let _ = starts_jarvis_agent("jarvis run");
        for unit in [
            "'a/jarvis' run ",
            "jarvis run ",
            "'jarvis' run ",
            "\u{2028}jarvis run x ",
        ] {
            let lead = if unit.starts_with("'a/") {
                "\u{2028}".repeat(1_333)
            } else {
                String::new()
            };
            let text: String = lead
                .chars()
                .chain(unit.chars().cycle())
                .take(2_000)
                .collect();
            let start = std::time::Instant::now();
            assert_eq!(
                agent_search(&text).unwrap(),
                Some(Action::Confirm),
                "{unit:?}"
            );
            assert!(
                start.elapsed().as_millis() < 500,
                "{unit:?} took {:?}",
                start.elapsed()
            );
        }
    }
}
