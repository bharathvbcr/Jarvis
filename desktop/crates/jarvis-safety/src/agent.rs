//! Agent self-invocation guards and shell continuation joining.
//!
//! Adapted from Freefall's `agent.rs` to prevent a running desktop agent from
//! spawning an unchecked Jarvis CLI / agent process (e.g., `jarvis run --yolo`,
//! `jarvis serve`, `JARVIS_AGENT_MODE=yolo`, or `go run ./cmd/jarvis ...`) to
//! bypass confirmation gates.

use std::sync::OnceLock;

use regex::Regex;

pub use crate::deny::join_continuations;
use crate::deny::normalize_for_deny;

struct AgentPatterns {
    /// Matches `JARVIS_AGENT_MODE=yolo` (quoted or unquoted).
    yolo_env: Regex,
    /// Matches invoking the `jarvis` binary (optionally via path or wrappers)
    /// with an agent/execution subcommand or unchecked/yolo flag.
    jarvis_exec: Regex,
    /// Matches `go run ... ./cmd/jarvis` (or `cmd/jarvis`).
    go_run_jarvis: Regex,
}

fn patterns() -> &'static AgentPatterns {
    static PATTERNS: OnceLock<AgentPatterns> = OnceLock::new();
    PATTERNS.get_or_init(|| AgentPatterns {
        yolo_env: Regex::new(
            r#"(?i)(?:^|[\s;&|(`{])(?:export\s+|set\s+|env\s+)?JARVIS_AGENT_MODE\s*=\s*['"]?yolo\b"#,
        )
        .expect("yolo_env regex compiles"),
        jarvis_exec: Regex::new(
            r#"(?im)(?:^|[;&|(`{\r\n])[ \t]*(?:(?:(?:[^\s;&|()<>`'"]*/)?(?:env|command|exec|nohup|sudo|doas|setsid|time|timeout|nice|start|start-process|saps|call)\b(?:\s+(?:-[^\s]+|[A-Za-z_][A-Za-z0-9_]*=[^\s]*))*\s+)*)(?:[A-Za-z_][A-Za-z0-9_]*=[^\s;&|]+\s+)*['"]?(?:[^\s;&|()<>`'"]*[\\/])?jarvis(?:\.exe)?['"]?(?:\s+(?:[^;&|\r\n]*?\s)?(?:--?yolo\b|--auto-approve\b|--no-confirm\b|--unchecked\b)|\s+(?:run|discover|replay|serve|mcp|voice|call|agent)\b)"#,
        )
        .expect("jarvis_exec regex compiles"),
        go_run_jarvis: Regex::new(
            r#"(?im)(?:^|[;&|(`{\r\n])[ \t]*(?:[^\s;&|()<>`'"]*[\\/])?go(?:\.exe)?\s+run\b[^;&|\r\n]*?(?:\./)?cmd/jarvis\b"#,
        )
        .expect("go_run_jarvis regex compiles"),
    })
}

fn matches_jarvis_launch(text: &str) -> bool {
    let p = patterns();
    p.yolo_env.is_match(text) || p.jarvis_exec.is_match(text) || p.go_run_jarvis.is_match(text)
}

/// Returns `true` when `text` attempts to spawn an unchecked Jarvis agent or
/// CLI execution process (including via backslash-newline continuations,
/// quotes, or escape obfuscation).
pub fn starts_jarvis_agent(text: &str) -> bool {
    if matches_jarvis_launch(text) {
        return true;
    }
    let joined = join_continuations(text);
    if joined != text && matches_jarvis_launch(&joined) {
        return true;
    }
    let normalized = normalize_for_deny(text);
    if matches_jarvis_launch(&normalized) {
        return true;
    }
    if joined != text {
        let normalized_joined = normalize_for_deny(&joined);
        if matches_jarvis_launch(&normalized_joined) {
            return true;
        }
    }
    false
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn join_continuations_removes_backslash_newlines() {
        assert_eq!(join_continuations("su\\\ndo rm -rf /"), "sudo rm -rf /");
        assert_eq!(join_continuations("jar\\\r\nvis run"), "jarvis run");
        assert_eq!(join_continuations("echo hello"), "echo hello");
    }

    #[test]
    fn detects_unchecked_jarvis_cli_invocations() {
        for cmd in [
            "jarvis run --tenant north",
            "jarvis run --events --yolo",
            "./build/jarvis discover --tenant north",
            "/usr/local/bin/jarvis serve",
            "jarvis mcp",
            "jarvis voice",
            "jarvis agent",
            "jarvis replay --trace foo.json",
            "jarvis call status",
            "jarvis.exe run --yolo",
            "jarvis --yolo doctor",
            "jarvis doctor --no-confirm",
            "jarvis doctor --auto-approve",
            "nohup jarvis run --yolo &",
            "env FOO=1 jarvis serve",
            "JARVIS_AGENT_MODE=yolo jarvis doctor",
            "export JARVIS_AGENT_MODE=yolo",
            "go run ./cmd/jarvis run --yolo",
            "jar\\\nvis run --yolo",
            "j'a'rvis run --yolo",
            "echo ok && jarvis run",
        ] {
            assert!(
                starts_jarvis_agent(cmd),
                "expected starts_jarvis_agent to catch: {cmd:?}"
            );
        }
    }

    #[test]
    fn allows_benign_prose_and_readonly_jarvis_commands() {
        for benign in [
            "echo hello jarvis",
            "please ask jarvis to check the logs",
            "jarvis --help",
            "jarvis --version",
            "jarvis doctor",
            "jarvis logs",
            "jarvis budget",
            "jarvis gusset-check",
            "ls -la",
        ] {
            assert!(
                !starts_jarvis_agent(benign),
                "unexpectedly flagged benign input: {benign:?}"
            );
        }
    }
}
