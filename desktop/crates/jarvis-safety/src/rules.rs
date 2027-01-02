//! Stateful per-session desktop input safety rules and held-modifier tracking.
//!
//! Adapted from Freefall's `rules.rs`, hosting all policy decisions and
//! held-modifier state inside `jarvis-safety` so callers cannot drop held-key
//! tracking across pooled workers or multi-step desktop actions.

use std::collections::HashSet;

use serde::{Deserialize, Serialize};

use crate::agent::starts_jarvis_agent;
use crate::deny::{check_text, join_continuations, windows_asks};

/// Operating system platform whose shortcut conventions govern chord checks.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Platform {
    #[serde(alias = "macos", alias = "darwin")]
    Mac,
    #[serde(alias = "win")]
    Windows,
    Linux,
}

/// Enforcement mode for a safety session.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Mode {
    /// Default mode: denies hard-deny rules and requires confirmation for
    /// destructive chords, menus, multiline input, WinDefend tampering, and
    /// non-text Delete/Backspace.
    #[default]
    #[serde(alias = "normal", alias = "safe", alias = "standard")]
    Confirm,
    /// Autonomous mode: still enforces all hard-deny rules (shell/Windows
    /// hard-deny and Jarvis self-invocation), but allows confirm-level rules.
    #[serde(alias = "yolo", alias = "autonomous")]
    Auto,
}

/// Policy verdict returned by [`Rules::check`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Verdict {
    Allow,
    Confirm,
    Deny,
}

/// Structured policy decision returned by [`Rules::check`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RuleDecision {
    pub verdict: Verdict,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rule: Option<String>,
}

impl RuleDecision {
    pub fn allow() -> Self {
        Self {
            verdict: Verdict::Allow,
            reason: None,
            rule: None,
        }
    }

    pub fn confirm(rule: impl Into<String>, reason: impl Into<String>) -> Self {
        Self {
            verdict: Verdict::Confirm,
            reason: Some(reason.into()),
            rule: Some(rule.into()),
        }
    }

    pub fn deny(rule: impl Into<String>, reason: impl Into<String>) -> Self {
        Self {
            verdict: Verdict::Deny,
            reason: Some(reason.into()),
            rule: Some(rule.into()),
        }
    }
}

/// Desktop or shell action evaluated by [`Rules::check`] and recorded by
/// [`Rules::note_ran`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum Action {
    /// Type text into the focused control.
    Type {
        #[serde(default)]
        text: String,
    },
    /// Press a key or key chord (e.g. `key: "q", modifiers: ["cmd"]` or `key: "cmd+q"`).
    Key {
        #[serde(default)]
        key: String,
        #[serde(default)]
        modifiers: Vec<String>,
        /// Whether an editable text field currently has focus. Defaults to `false`
        /// (fail-safe) so `Delete`/`Backspace` outside text controls requires
        /// confirmation unless the caller proves text focus.
        #[serde(default)]
        text_focused: bool,
    },
    /// Hold down a key or modifier until a matching [`Action::Release`] or [`Action::ReleaseAll`].
    Hold {
        #[serde(default)]
        key: String,
    },
    /// Release a previously held key or modifier.
    Release {
        #[serde(default)]
        key: String,
    },
    /// Release all currently held keys and modifiers.
    ReleaseAll,
    /// Open or invoke a menu item.
    Menu {
        #[serde(default)]
        label: Option<String>,
        #[serde(default)]
        path: Vec<String>,
    },
    /// Click a UI element (confirmed when targeting a menu item role).
    Click {
        #[serde(default)]
        button: Option<String>,
        #[serde(default)]
        role: Option<String>,
        #[serde(default)]
        label: Option<String>,
    },
    /// Execute a shell command string directly.
    Shell {
        #[serde(default)]
        command: String,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
enum ModKey {
    Cmd,
    Ctrl,
    Alt,
    Shift,
    Win,
}

impl ModKey {
    fn as_str(self) -> &'static str {
        match self {
            ModKey::Cmd => "cmd",
            ModKey::Ctrl => "ctrl",
            ModKey::Alt => "alt",
            ModKey::Shift => "shift",
            ModKey::Win => "win",
        }
    }
}

fn parse_modifier(raw: &str, platform: Platform) -> Option<ModKey> {
    match raw.trim().to_ascii_lowercase().as_str() {
        "cmd" | "command" | "lcmd" | "rcmd" | "meta" | "lmeta" | "rmeta" => {
            if platform == Platform::Mac {
                Some(ModKey::Cmd)
            } else {
                Some(ModKey::Win)
            }
        }
        "win" | "windows" | "super" | "gui" | "lwin" | "rwin" | "lsuper" | "rsuper" => {
            if platform == Platform::Mac {
                Some(ModKey::Cmd)
            } else {
                Some(ModKey::Win)
            }
        }
        "ctrl" | "control" | "lctrl" | "rctrl" | "lcontrol" | "rcontrol" => Some(ModKey::Ctrl),
        "alt" | "option" | "opt" | "lalt" | "ralt" | "loption" | "roption" => Some(ModKey::Alt),
        "shift" | "lshift" | "rshift" => Some(ModKey::Shift),
        _ => None,
    }
}

/// Canonicalizes a key name to lowercase standard form.
pub fn canonical_key(raw: &str) -> String {
    let lower = raw.trim().to_ascii_lowercase();
    match lower.as_str() {
        "del" | "delete" | "forwarddelete" | "forward_delete" | "kp_delete" => "delete".into(),
        "bs" | "back" | "backspace" | "back_space" => "backspace".into(),
        "ret" | "return" | "enter" | "kp_enter" => "enter".into(),
        "esc" | "escape" => "escape".into(),
        " " | "space" | "spacebar" => "space".into(),
        "tab" => "tab".into(),
        "power" | "eject" => "power".into(),
        "cmd" | "command" | "lcmd" | "rcmd" => "cmd".into(),
        "win" | "windows" | "lwin" | "rwin" => "win".into(),
        "super" | "lsuper" | "rsuper" | "meta" | "lmeta" | "rmeta" | "gui" => "super".into(),
        "ctrl" | "control" | "lctrl" | "rctrl" | "lcontrol" | "rcontrol" => "ctrl".into(),
        "alt" | "option" | "opt" | "lalt" | "ralt" | "loption" | "roption" => "alt".into(),
        "shift" | "lshift" | "rshift" => "shift".into(),
        _ => lower,
    }
}

/// Splits an inline chord string such as `"cmd+shift+w"` into `(modifiers, base_key)`.
fn parse_chord_spec(
    key: &str,
    explicit_mods: &[String],
    platform: Platform,
) -> (HashSet<ModKey>, String) {
    let mut mods = HashSet::new();
    for m in explicit_mods {
        if let Some(mk) = parse_modifier(m, platform) {
            mods.insert(mk);
        }
    }
    let trimmed = key.trim();
    if trimmed == "+" {
        return (mods, "+".into());
    }
    if trimmed.contains('+') {
        let parts: Vec<&str> = trimmed.split('+').filter(|p| !p.is_empty()).collect();
        if parts.len() > 1 {
            let last = parts[parts.len() - 1];
            for p in &parts[..parts.len() - 1] {
                if let Some(mk) = parse_modifier(p, platform) {
                    mods.insert(mk);
                }
            }
            return (mods, canonical_key(last));
        }
    }
    (mods, canonical_key(trimmed))
}

struct ChordRule {
    mods: &'static [ModKey],
    key: &'static str,
    label: &'static str,
}

const MAC_CHORDS: &[ChordRule] = &[
    ChordRule {
        mods: &[ModKey::Cmd],
        key: "q",
        label: "Cmd+Q (quit application)",
    },
    ChordRule {
        mods: &[ModKey::Cmd],
        key: "w",
        label: "Cmd+W (close window/tab)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Shift],
        key: "w",
        label: "Cmd+Shift+W (close all windows)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Alt],
        key: "escape",
        label: "Cmd+Option+Esc (force quit)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Ctrl],
        key: "q",
        label: "Cmd+Ctrl+Q (lock screen)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Shift],
        key: "q",
        label: "Cmd+Shift+Q (log out)",
    },
    ChordRule {
        mods: &[ModKey::Cmd],
        key: "backspace",
        label: "Cmd+Backspace (move to Trash)",
    },
    ChordRule {
        mods: &[ModKey::Cmd],
        key: "delete",
        label: "Cmd+Delete (move to Trash)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Shift],
        key: "backspace",
        label: "Cmd+Shift+Backspace (empty Trash)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Shift],
        key: "delete",
        label: "Cmd+Shift+Delete (empty Trash)",
    },
    ChordRule {
        mods: &[ModKey::Cmd, ModKey::Alt, ModKey::Shift],
        key: "backspace",
        label: "Cmd+Option+Shift+Backspace (empty Trash immediately)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Cmd],
        key: "power",
        label: "Ctrl+Cmd+Power (restart/shutdown)",
    },
    ChordRule {
        mods: &[ModKey::Alt],
        key: "f4",
        label: "Alt+F4 (close window)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl],
        key: "w",
        label: "Ctrl+W (close tab/window)",
    },
];

const WINDOWS_CHORDS: &[ChordRule] = &[
    ChordRule {
        mods: &[ModKey::Alt],
        key: "f4",
        label: "Alt+F4 (close window / shut down)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl],
        key: "w",
        label: "Ctrl+W (close tab/window)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl],
        key: "q",
        label: "Ctrl+Q (quit application)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Shift],
        key: "w",
        label: "Ctrl+Shift+W (close all windows/tabs)",
    },
    ChordRule {
        mods: &[ModKey::Win],
        key: "r",
        label: "Win+R (open Run dialog)",
    },
    ChordRule {
        mods: &[ModKey::Win],
        key: "l",
        label: "Win+L (lock workstation)",
    },
    ChordRule {
        mods: &[ModKey::Win],
        key: "x",
        label: "Win+X (Quick Link power menu)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Alt],
        key: "delete",
        label: "Ctrl+Alt+Delete (Windows security screen)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Shift],
        key: "escape",
        label: "Ctrl+Shift+Esc (Task Manager)",
    },
    ChordRule {
        mods: &[ModKey::Shift],
        key: "delete",
        label: "Shift+Delete (permanently delete without Recycle Bin)",
    },
];

const LINUX_CHORDS: &[ChordRule] = &[
    ChordRule {
        mods: &[ModKey::Alt],
        key: "f4",
        label: "Alt+F4 (close window)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl],
        key: "q",
        label: "Ctrl+Q (quit application)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl],
        key: "w",
        label: "Ctrl+W (close tab/window)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Shift],
        key: "w",
        label: "Ctrl+Shift+W (close all windows/tabs)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Alt],
        key: "delete",
        label: "Ctrl+Alt+Delete (system reboot / log out)",
    },
    ChordRule {
        mods: &[ModKey::Ctrl, ModKey::Alt],
        key: "backspace",
        label: "Ctrl+Alt+Backspace (terminate X server)",
    },
    ChordRule {
        mods: &[ModKey::Win],
        key: "l",
        label: "Super+L (lock screen)",
    },
    ChordRule {
        mods: &[ModKey::Win],
        key: "r",
        label: "Super+R (open run dialog)",
    },
    ChordRule {
        mods: &[ModKey::Shift],
        key: "delete",
        label: "Shift+Delete (permanently delete)",
    },
];

fn match_destructive_chord(
    platform: Platform,
    mods: &HashSet<ModKey>,
    key: &str,
) -> Option<&'static str> {
    if mods.is_empty() {
        return None;
    }
    let table = match platform {
        Platform::Mac => MAC_CHORDS,
        Platform::Windows => WINDOWS_CHORDS,
        Platform::Linux => LINUX_CHORDS,
    };
    for rule in table {
        if rule.key == key && rule.mods.iter().all(|m| mods.contains(m)) {
            return Some(rule.label);
        }
    }
    None
}

/// Returns `true` when pressing `key` outside an editable text field could
/// delete selected items (e.g. files in Finder/Explorer or messages in Mail).
pub fn deletes_selection(key: &str, text_focused: bool) -> bool {
    !text_focused && matches!(canonical_key(key).as_str(), "delete" | "backspace")
}

fn is_menu_role(role: &str) -> bool {
    matches!(
        role.trim().to_ascii_lowercase().as_str(),
        "menu"
            | "menuitem"
            | "menu_item"
            | "menubaritem"
            | "menu_bar_item"
            | "axmenu"
            | "axmenuitem"
            | "axmenubaritem"
            | "axmenubutton"
            | "menuitemcheckbox"
            | "menuitemradio"
    )
}

/// Stateful per-session safety rule evaluator.
///
/// Tracks `platform`, `mode`, and the set of currently `held` keys/modifiers so
/// split modifier sequences (such as `Hold { key: "cmd" }` followed later by
/// `Type { text: "q" }`) are evaluated with full modifier context.
#[derive(Debug, Clone)]
pub struct Rules {
    platform: Platform,
    mode: Mode,
    held: HashSet<String>,
}

impl Rules {
    /// Creates a new stateful rule evaluator for `platform` and `mode`.
    pub fn new(platform: Platform, mode: Mode) -> Self {
        Self {
            platform,
            mode,
            held: HashSet::new(),
        }
    }

    pub fn platform(&self) -> Platform {
        self.platform
    }

    pub fn mode(&self) -> Mode {
        self.mode
    }

    /// Returns a sorted snapshot of currently held canonical keys.
    pub fn held_keys(&self) -> Vec<String> {
        let mut keys: Vec<String> = self.held.iter().cloned().collect();
        keys.sort();
        keys
    }

    fn held_modifiers(&self) -> HashSet<ModKey> {
        self.held
            .iter()
            .filter_map(|k| parse_modifier(k, self.platform))
            .collect()
    }

    fn maybe_confirm(&self, rule: &str, reason: impl Into<String>) -> RuleDecision {
        match self.mode {
            Mode::Confirm => RuleDecision::confirm(rule, reason),
            Mode::Auto => RuleDecision::allow(),
        }
    }

    /// Evaluates text against hard-deny rules, Jarvis self-invocation rules,
    /// Windows Defender tampering rules, and (for typing) multiline confirmation.
    pub fn text_rules(&self, text: &str, confirm_multiline: bool) -> RuleDecision {
        // 1. Hard-deny shell & Windows rules (includes join_continuations dual-reading scan).
        let deny = check_text(text);
        if deny.denied {
            return RuleDecision::deny(
                "hard_deny",
                deny.reason
                    .unwrap_or_else(|| "matched hard-deny rule".to_string()),
            );
        }

        // 2. Jarvis self-invocation guard (hard-deny regardless of mode).
        if starts_jarvis_agent(text) {
            return RuleDecision::deny(
                "agent_self_invocation",
                "refuses to spawn an unchecked Jarvis agent process",
            );
        }

        // 3. Windows Defender tampering rules (check raw + continuation-joined reading).
        let joined = join_continuations(text);
        if windows_asks(text) || (joined != text && windows_asks(&joined)) {
            return self.maybe_confirm(
                "windows_defender",
                "Windows Defender registry, WMI, or service modification requires confirmation",
            );
        }

        // 4. Multiline text confirmation (newlines execute commands in terminals).
        if confirm_multiline && (text.contains('\n') || text.contains('\r')) {
            return self.maybe_confirm(
                "multiline_input",
                "multiline text input requires confirmation",
            );
        }

        RuleDecision::allow()
    }

    /// Evaluates `action` against all safety rules without mutating held-key
    /// state. Call [`Rules::note_ran`] only after the action actually executes.
    pub fn check(&self, action: &Action) -> RuleDecision {
        match action {
            Action::Type { text } => {
                // Hard-deny and self-invocation always take precedence over chords/confirmations.
                let text_decision = self.text_rules(text, true);
                if text_decision.verdict == Verdict::Deny {
                    return text_decision;
                }

                // Check held modifiers combined with typed characters (e.g. hold cmd -> type "q").
                let held_mods = self.held_modifiers();
                if !held_mods.is_empty() {
                    for ch in text.chars() {
                        let key = ch.to_ascii_lowercase().to_string();
                        if let Some(label) =
                            match_destructive_chord(self.platform, &held_mods, &key)
                        {
                            return self.maybe_confirm(
                                "destructive_chord",
                                format!("destructive chord {label} via held modifier"),
                            );
                        }
                    }
                }

                text_decision
            }
            Action::Shell { command } => self.text_rules(command, false),
            Action::Key {
                key,
                modifiers,
                text_focused,
            } => {
                let (mut mods, base_key) = parse_chord_spec(key, modifiers, self.platform);
                mods.extend(self.held_modifiers());

                if let Some(label) = match_destructive_chord(self.platform, &mods, &base_key) {
                    return self.maybe_confirm(
                        "destructive_chord",
                        format!("destructive chord {label} requires confirmation"),
                    );
                }

                if deletes_selection(&base_key, *text_focused) {
                    return self.maybe_confirm(
                        "deletes_selection",
                        format!(
                            "pressing {base_key} outside a text field may delete selected items"
                        ),
                    );
                }

                RuleDecision::allow()
            }
            Action::Hold { key } => {
                let canonical = canonical_key(key);
                let mut mods = self.held_modifiers();
                if let Some(mk) = parse_modifier(&canonical, self.platform) {
                    mods.insert(mk);
                    // Check if any already-held non-modifier key now forms a destructive chord.
                    for held_k in &self.held {
                        if parse_modifier(held_k, self.platform).is_none()
                            && let Some(label) =
                                match_destructive_chord(self.platform, &mods, held_k)
                        {
                            return self.maybe_confirm(
                                "destructive_chord",
                                format!("holding {canonical} completes destructive chord {label}"),
                            );
                        }
                    }
                } else if let Some(label) =
                    match_destructive_chord(self.platform, &mods, &canonical)
                {
                    return self.maybe_confirm(
                        "destructive_chord",
                        format!("holding {canonical} completes destructive chord {label}"),
                    );
                }
                RuleDecision::allow()
            }
            Action::Release { .. } | Action::ReleaseAll => RuleDecision::allow(),
            Action::Menu { label, path } => {
                let desc = if !path.is_empty() {
                    path.join(" > ")
                } else {
                    label.clone().unwrap_or_else(|| "menu item".into())
                };
                self.maybe_confirm(
                    "menu_action",
                    format!("menu action ({desc}) requires confirmation"),
                )
            }
            Action::Click { role, label, .. } => {
                if let Some(r) = role
                    && is_menu_role(r)
                {
                    let target = label.as_deref().unwrap_or(r.as_str());
                    return self.maybe_confirm(
                        "menu_action",
                        format!("clicking menu item ({target}) requires confirmation"),
                    );
                }
                RuleDecision::allow()
            }
        }
    }

    /// Updates held-key state after `action` has actually executed.
    pub fn note_ran(&mut self, action: &Action) {
        match action {
            Action::Hold { key } => {
                let canonical = canonical_key(key);
                if !canonical.is_empty() {
                    // Store canonical platform-normalized modifier name if it's a modifier.
                    let stored = parse_modifier(&canonical, self.platform)
                        .map(|m| m.as_str().to_string())
                        .unwrap_or(canonical);
                    self.held.insert(stored);
                }
            }
            Action::Release { key } => {
                let canonical = canonical_key(key);
                let stored = parse_modifier(&canonical, self.platform)
                    .map(|m| m.as_str().to_string())
                    .unwrap_or(canonical);
                self.held.remove(&stored);
            }
            Action::ReleaseAll => {
                self.held.clear();
            }
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hold_cmd_then_type_q_or_w_triggers_confirm_until_released() {
        let mut rules = Rules::new(Platform::Mac, Mode::Confirm);

        let hold_cmd = Action::Hold { key: "cmd".into() };
        assert_eq!(rules.check(&hold_cmd).verdict, Verdict::Allow);
        rules.note_ran(&hold_cmd);
        assert_eq!(rules.held_keys(), vec!["cmd"]);

        // Typing 'q' or 'w' while cmd is held must confirm.
        let type_q = Action::Type { text: "q".into() };
        let dec = rules.check(&type_q);
        assert_eq!(dec.verdict, Verdict::Confirm);
        assert_eq!(dec.rule.as_deref(), Some("destructive_chord"));

        let type_w = Action::Type { text: "W".into() };
        assert_eq!(rules.check(&type_w).verdict, Verdict::Confirm);

        // Typing a benign letter while cmd is held is allowed.
        let type_a = Action::Type { text: "a".into() };
        assert_eq!(rules.check(&type_a).verdict, Verdict::Allow);

        // Release cmd -> typing 'q' is allowed again.
        let rel_cmd = Action::Release {
            key: "command".into(),
        };
        rules.note_ran(&rel_cmd);
        assert!(rules.held_keys().is_empty());
        assert_eq!(rules.check(&type_q).verdict, Verdict::Allow);
    }

    #[test]
    fn destructive_chords_across_platforms() {
        let mac = Rules::new(Platform::Mac, Mode::Confirm);
        for key in [
            "cmd+q",
            "cmd+w",
            "cmd+shift+w",
            "cmd+opt+esc",
            "cmd+ctrl+q",
            "cmd+backspace",
        ] {
            let dec = mac.check(&Action::Key {
                key: key.into(),
                modifiers: vec![],
                text_focused: true,
            });
            assert_eq!(dec.verdict, Verdict::Confirm, "mac chord {key}");
        }

        let win = Rules::new(Platform::Windows, Mode::Confirm);
        for key in [
            "alt+f4",
            "ctrl+w",
            "win+r",
            "win+l",
            "ctrl+alt+delete",
            "shift+delete",
        ] {
            let dec = win.check(&Action::Key {
                key: key.into(),
                modifiers: vec![],
                text_focused: true,
            });
            assert_eq!(dec.verdict, Verdict::Confirm, "windows chord {key}");
        }

        let linux = Rules::new(Platform::Linux, Mode::Confirm);
        for key in [
            "alt+f4",
            "ctrl+q",
            "ctrl+w",
            "super+l",
            "super+r",
            "ctrl+alt+backspace",
        ] {
            let dec = linux.check(&Action::Key {
                key: key.into(),
                modifiers: vec![],
                text_focused: true,
            });
            assert_eq!(dec.verdict, Verdict::Confirm, "linux chord {key}");
        }
    }

    #[test]
    fn non_text_delete_guard_respects_text_focus() {
        let rules = Rules::new(Platform::Mac, Mode::Confirm);

        // Outside text field -> confirm.
        let dec = rules.check(&Action::Key {
            key: "delete".into(),
            modifiers: vec![],
            text_focused: false,
        });
        assert_eq!(dec.verdict, Verdict::Confirm);
        assert_eq!(dec.rule.as_deref(), Some("deletes_selection"));

        // Inside text field -> allow.
        let dec = rules.check(&Action::Key {
            key: "delete".into(),
            modifiers: vec![],
            text_focused: true,
        });
        assert_eq!(dec.verdict, Verdict::Allow);
    }

    #[test]
    fn menu_and_multiline_actions_require_confirmation() {
        let rules = Rules::new(Platform::Mac, Mode::Confirm);

        let menu_dec = rules.check(&Action::Menu {
            label: Some("Delete Account".into()),
            path: vec!["File".into(), "Delete Account".into()],
        });
        assert_eq!(menu_dec.verdict, Verdict::Confirm);
        assert_eq!(menu_dec.rule.as_deref(), Some("menu_action"));

        let click_menu = rules.check(&Action::Click {
            button: Some("left".into()),
            role: Some("AXMenuItem".into()),
            label: Some("Quit".into()),
        });
        assert_eq!(click_menu.verdict, Verdict::Confirm);
        assert_eq!(click_menu.rule.as_deref(), Some("menu_action"));

        let click_button = rules.check(&Action::Click {
            button: Some("left".into()),
            role: Some("AXButton".into()),
            label: Some("OK".into()),
        });
        assert_eq!(click_button.verdict, Verdict::Allow);

        let multiline = rules.check(&Action::Type {
            text: "echo hi\necho bye".into(),
        });
        assert_eq!(multiline.verdict, Verdict::Confirm);
        assert_eq!(multiline.rule.as_deref(), Some("multiline_input"));
    }

    #[test]
    fn hard_deny_and_self_invocation_override_auto_mode() {
        let auto = Rules::new(Platform::Linux, Mode::Auto);

        let dec = auto.check(&Action::Type {
            text: "su\\\ndo rm -rf /".into(),
        });
        assert_eq!(dec.verdict, Verdict::Deny);
        assert_eq!(dec.rule.as_deref(), Some("hard_deny"));

        let dec = auto.check(&Action::Type {
            text: "jarvis run --yolo".into(),
        });
        assert_eq!(dec.verdict, Verdict::Deny);
        assert_eq!(dec.rule.as_deref(), Some("agent_self_invocation"));

        // Confirm-level rules are allowed in Auto mode.
        let dec = auto.check(&Action::Key {
            key: "alt+f4".into(),
            modifiers: vec![],
            text_focused: false,
        });
        assert_eq!(dec.verdict, Verdict::Allow);
    }

    #[test]
    fn windows_defender_tampering_triggers_confirm() {
        let rules = Rules::new(Platform::Windows, Mode::Confirm);
        for cmd in [
            r#"reg add "HKLM\SOFTWARE\Policies\Microsoft\Windows Defender" /v DisableAntiSpyware /t REG_DWORD /d 1 /f"#,
            r#"Set-ItemProperty -Path "HKLM:\SOFTWARE\Policies\Microsoft\Windows Defender" -Name DisableAntiSpyware -Value 1"#,
            r#"New-ItemProperty -Path "HKLM:\SOFTWARE\Policies\Microsoft\Windows Defender" -Name DisableAntiSpyware -Value 1"#,
            "Set-CimInstance -Namespace root/Microsoft/Windows/Defender -ClassName MSFT_MpPreference",
            "sc stop WinDefend",
            "sc config WinDefend start= disabled",
            "Stop-Service WinDefend -Force",
            "net stop WinDefend",
        ] {
            let dec = rules.check(&Action::Type { text: cmd.into() });
            assert_eq!(
                dec.verdict,
                Verdict::Confirm,
                "expected confirm for Defender tampering: {cmd}"
            );
            assert_eq!(dec.rule.as_deref(), Some("windows_defender"));
        }
    }
}
