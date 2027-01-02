//! Stateless desktop and shell safety rule engine.
//!
//! Adapted from Freefall's `gate/src/rules.rs` for pooled, stateless Gusset
//! execution: callers supply `platform`, `command`, `held_keys`, `focused`,
//! and `mode` on every call so no mutable session state is retained across
//! worker handles.

use std::collections::BTreeSet;

use serde::{Deserialize, Serialize};

use crate::agent::starts_jarvis_agent;
use crate::deny::{
    DEFENDER_REASON, ESCAPED_REASON, ansi_c_spells_command, deny_search, join_continuations,
    normalize_for_deny, runs_downloaded_file, windows_asks, windows_search,
};

/// Target desktop platform for shortcut and shell rule evaluation.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Platform {
    Macos,
    Windows,
    Linux,
}

impl Platform {
    pub fn parse(s: &str) -> Option<Platform> {
        match s.to_ascii_lowercase().as_str() {
            "macos" | "darwin" => Some(Platform::Macos),
            "windows" => Some(Platform::Windows),
            "linux" => Some(Platform::Linux),
            _ => None,
        }
    }

    /// Host OS default when a caller omits platform.
    pub fn host() -> Platform {
        if cfg!(target_os = "windows") {
            Platform::Windows
        } else if cfg!(target_os = "linux") {
            Platform::Linux
        } else {
            Platform::Macos
        }
    }
}

/// One desktop command evaluated by the stateless rule engine.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Command {
    pub verb: String,
    /// `type`, `el_type`, and `menu`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
    /// `press`: the keys pressed together.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub keys: Option<Vec<String>>,
    /// `hold` and `release`: one key, `mouse`, or `all`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    /// `hold`: whether the held key is a modifier.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub modifier: Option<bool>,
}

/// Policy verdict returned by the rule engine.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Action {
    Allow,
    Confirm,
    Deny,
}

impl Action {
    pub fn as_str(self) -> &'static str {
        match self {
            Action::Allow => "allow",
            Action::Confirm => "confirm",
            Action::Deny => "deny",
        }
    }
}

/// Decision returned by [`evaluate`] and [`Rules::rule_check`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Verdict {
    pub action: Action,
    #[serde(default)]
    pub reason: String,
}

impl Verdict {
    pub fn allow() -> Verdict {
        Verdict {
            action: Action::Allow,
            reason: String::new(),
        }
    }

    pub fn new(action: Action, reason: impl Into<String>) -> Verdict {
        Verdict {
            action,
            reason: reason.into(),
        }
    }
}

// Move to Trash, Empty Trash, delete immediately: deleting files.
const CONFIRM_COMBOS: &[&[&str]] = &[
    &["cmd", "delete"],
    &["cmd", "shift", "delete"],
    &["cmd", "option", "delete"],
];
// Windows / Linux: Shift+Delete deletes files without the Recycle Bin.
const WINDOWS_CONFIRM_COMBOS: &[&[&str]] = &[&["shift", "forwarddelete"]];
// Quitting an app and closing a window or tab can lose unsaved work: these ask
// even when confirmations are off. Any superset chord asks too (e.g. cmd+shift+q).
const CLOSE_COMBOS: &[&[&str]] = &[&["cmd", "q"], &["cmd", "w"]];
// Windows and Linux: Alt+F4 closes the window or app, Ctrl+F4 and Ctrl+W close
// a tab or document, Ctrl+Q quits.
const WINDOWS_CLOSE_COMBOS: &[&[&str]] = &[
    &["option", "f4"],
    &["control", "f4"],
    &["control", "w"],
    &["control", "q"],
];
pub const CLOSE_REASON: &str = "quits or closes";
// Send shortcuts: Cmd+Return, Cmd+Shift+D; Windows/Linux: Ctrl+Return, Alt+S.
const SEND_COMBOS: &[&[&str]] = &[&["cmd", "return"], &["cmd", "shift", "d"]];
const WINDOWS_SEND_COMBOS: &[&[&str]] = &[&["control", "return"], &["option", "s"]];
// Windows only (the Win key is `cmd`): Win+R opens Run, Win+L locks the PC.
const WINDOWS_SYSTEM_COMBOS: &[&[&str]] = &[&["cmd", "r"], &["cmd", "l"]];
pub const SYSTEM_REASON: &str = "opens Run or locks the PC";

pub const MODIFIER_KEYS: &[&str] = &["cmd", "control", "option", "shift", "fn"];
pub const CHORD_MODIFIERS: &[&str] = &["cmd", "control", "option"];
pub const TEXT_VERBS: &[&str] = &["type", "el_type"];

/// Characters that type as Return: LF, CR, ETX (U+0003), VT, FF, FS/GS/RS,
/// NEL (U+0085), LS (U+2028), PS (U+2029).
pub const LINE_BREAKS: &[char] = &[
    '\n', '\r', '\x03', '\x0b', '\x0c', '\x1c', '\x1d', '\x1e', '\u{85}', '\u{2028}', '\u{2029}',
];

/// Returns `true` if `text` contains any `LINE_BREAKS` character.
pub fn has_line_break(text: &str) -> bool {
    text.chars().any(|c| LINE_BREAKS.contains(&c))
}

/// Folds right-hand modifiers (`rightcmd` -> `cmd`) and common key aliases.
pub(crate) fn unside(k: &str) -> String {
    let lower = k.trim().to_ascii_lowercase();
    let stripped = match lower.strip_prefix("right") {
        Some(rest) if lower != "right" => rest,
        _ => match lower.strip_prefix("left") {
            Some(rest) if lower != "left" => rest,
            _ => lower.as_str(),
        },
    };
    match stripped {
        "ctrl" => "control".into(),
        "alt" => "option".into(),
        "win" | "super" | "meta" | "command" => "cmd".into(),
        "enter" => "return".into(),
        other => other.into(),
    }
}

/// Maps a typed character to the key name used in chord tables.
pub fn typed_key(ch: char) -> String {
    if LINE_BREAKS.contains(&ch) {
        return "return".into();
    }
    match ch {
        ' ' => "space".into(),
        '\t' => "tab".into(),
        _ => ch.to_lowercase().to_string(),
    }
}

fn subset(combo: &[&str], keys: &BTreeSet<String>) -> bool {
    combo.iter().all(|k| keys.contains(*k))
}

/// Roles that represent text inputs across macOS AX, Windows UIA, and Linux AT-SPI.
pub const TEXT_INPUT_ROLES: &[&str] = &[
    "AXTextField",
    "AXTextArea",
    "AXSearchField",
    "AXComboBox",
    "AXSecureTextField",
    "field",
    "combobox",
    "document",
    "password",
];

pub const DELETE_KEYS: &[&str] = &["delete", "forwarddelete"];
pub const DELETE_REASON: &str = "where Delete may delete what is selected";

/// Focused UI element metadata used by [`deletes_selection`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Focused {
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub subrole: String,
    #[serde(default)]
    pub secure: bool,
    #[serde(default)]
    pub describe: String,
}

impl Focused {
    /// Returns `true` when this focused element is a text input where Delete
    /// erases text rather than deleting a selected item.
    pub fn text_input(&self) -> bool {
        let both = format!("{} {}", self.role, self.subrole).to_lowercase();
        TEXT_INPUT_ROLES.contains(&self.role.as_str())
            || both.contains("secure")
            || both.contains("password")
            || self.secure
    }
}

/// Returns a confirmation reason when `keys` (including held keys) presses
/// Delete or Forward Delete while keyboard focus is unknown or outside a text
/// input.
pub fn deletes_selection(keys: &BTreeSet<String>, focus: &[Focused]) -> Option<String> {
    if !keys.iter().any(|k| DELETE_KEYS.contains(&k.as_str())) {
        return None;
    }
    if focus.is_empty() {
        return Some(format!("the focused element is unknown, {DELETE_REASON}"));
    }
    focus.iter().find(|el| !el.text_input()).map(|el| {
        let desc = if el.describe.is_empty() {
            if el.role.is_empty() {
                "unknown"
            } else {
                el.role.as_str()
            }
        } else {
            el.describe.as_str()
        };
        format!("the focused element is {desc}, {DELETE_REASON}")
    })
}

/// Stateless rule evaluator configured for a single request's `platform` and `mode`.
#[derive(Debug, Clone)]
pub struct Rules {
    pub platform: Platform,
    /// `"mutating"` (default) or `"off"` (non-close confirmations become allow;
    /// hard denies and close shortcuts still enforce).
    pub mode: String,
}

impl Rules {
    pub fn new(platform: Platform) -> Rules {
        Rules {
            platform,
            mode: "mutating".into(),
        }
    }

    pub fn with_mode(platform: Platform, mode: Option<String>) -> Rules {
        let mode = match mode {
            Some(m) if !m.trim().is_empty() => m.trim().to_ascii_lowercase(),
            _ => "mutating".into(),
        };
        Rules { platform, mode }
    }

    fn pc(&self) -> bool {
        self.platform != Platform::Macos
    }

    fn confirm_combos(&self) -> impl Iterator<Item = &'static [&'static str]> {
        let pc: &[&[&str]] = if self.pc() {
            WINDOWS_CONFIRM_COMBOS
        } else {
            &[]
        };
        CONFIRM_COMBOS.iter().chain(pc).copied()
    }

    fn close_combos(&self) -> impl Iterator<Item = &'static [&'static str]> {
        let pc: &[&[&str]] = if self.pc() { WINDOWS_CLOSE_COMBOS } else { &[] };
        CLOSE_COMBOS.iter().chain(pc).copied()
    }

    fn send_combos(&self) -> &'static [&'static [&'static str]] {
        if self.pc() {
            WINDOWS_SEND_COMBOS
        } else {
            SEND_COMBOS
        }
    }

    fn system_combos(&self) -> &'static [&'static [&'static str]] {
        if self.platform == Platform::Windows {
            WINDOWS_SYSTEM_COMBOS
        } else {
            &[]
        }
    }

    fn key_name(&self, k: &str) -> String {
        let k = unside(k);
        if k == "forwarddelete" && self.platform == Platform::Macos {
            "delete".into()
        } else {
            k
        }
    }

    /// Normalized keys currently held down (excluding `"mouse"`).
    pub fn held_keys(&self, held: &[String]) -> BTreeSet<String> {
        let mut out: BTreeSet<String> = held.iter().map(|k| self.key_name(k)).collect();
        out.remove("mouse");
        out
    }

    /// Keys put down together by `cmd`, merged with `held`.
    pub fn keys_down(&self, cmd: &Command, held: &[String]) -> BTreeSet<String> {
        let mut keys: BTreeSet<String> = match cmd.verb.as_str() {
            "press" => cmd.keys.iter().flatten().cloned().collect(),
            "hold" if cmd.key.as_deref() != Some("mouse") => cmd.key.iter().cloned().collect(),
            _ => return BTreeSet::new(),
        };
        keys.extend(self.held_keys(held));
        keys.iter().map(|k| self.key_name(k)).collect()
    }

    fn combo(&self, keys: &BTreeSet<String>) -> Option<Verdict> {
        let combo = keys
            .iter()
            .map(String::as_str)
            .collect::<Vec<_>>()
            .join("+");
        if self.confirm_combos().any(|c| subset(c, keys)) {
            return Some(Verdict::new(Action::Confirm, format!("deletes: {combo}")));
        }
        if self.close_combos().any(|c| subset(c, keys)) {
            return Some(Verdict::new(
                Action::Confirm,
                format!("{CLOSE_REASON}: {combo}"),
            ));
        }
        if self.send_combos().iter().any(|c| subset(c, keys)) {
            return Some(Verdict::new(Action::Confirm, format!("sends: {combo}")));
        }
        if self.system_combos().iter().any(|c| subset(c, keys)) {
            return Some(Verdict::new(
                Action::Confirm,
                format!("{SYSTEM_REASON}: {combo}"),
            ));
        }
        None
    }

    /// Evaluates hard-deny shell/Windows rules, Jarvis self-invocation rules,
    /// Windows Defender confirmation rules, and ANSI-C escape confirmation rules
    /// on typed text.
    pub fn text_rules(&self, text: &str) -> Option<Verdict> {
        let joined = match join_continuations(text) {
            Some(joined) => joined,
            None => return Some(Verdict::new(Action::Deny, "dangerous shell text")),
        };
        let joined_diff = joined != text;
        let plain = normalize_for_deny(text);
        let posix_denied = deny_search(&plain).unwrap_or(true) || runs_downloaded_file(&plain);
        let joined_posix_denied = joined_diff && {
            let joined_plain = normalize_for_deny(&joined);
            deny_search(&joined_plain).unwrap_or(true) || runs_downloaded_file(&joined_plain)
        };
        let win_denied = self.platform == Platform::Windows
            && (windows_search(text).unwrap_or(true)
                || (joined_diff && windows_search(&joined).unwrap_or(true)));
        if posix_denied || joined_posix_denied || win_denied {
            return Some(Verdict::new(Action::Deny, "dangerous shell text"));
        }
        let agent = starts_jarvis_agent(text);
        if agent == Some(Action::Deny) {
            return Some(Verdict::new(
                Action::Deny,
                "starts another Jarvis agent with its checks off",
            ));
        }
        if self.platform == Platform::Windows
            && (windows_asks(text) || (joined_diff && windows_asks(&joined)))
        {
            return Some(Verdict::new(Action::Confirm, DEFENDER_REASON));
        }
        match agent {
            Some(_) => Some(Verdict::new(Action::Confirm, "starts another Jarvis agent")),
            None if ansi_c_spells_command(text) => {
                Some(Verdict::new(Action::Confirm, ESCAPED_REASON))
            }
            None => None,
        }
    }

    /// Evaluates hard-deny and always-confirm rules for `cmd` under `held`.
    pub fn rule_check(&self, cmd: &Command, held: &[String]) -> Option<Verdict> {
        if cmd.verb == "menu" {
            return Some(Verdict::new(
                Action::Confirm,
                format!("menu: {}", cmd.text.as_deref().unwrap_or("")),
            ));
        }
        if TEXT_VERBS.contains(&cmd.verb.as_str()) {
            let text = cmd.text.as_deref().unwrap_or("");
            if let Some(v) = self.text_rules(text) {
                return Some(v);
            }
            if has_line_break(text) {
                return Some(Verdict::new(
                    Action::Confirm,
                    "multiline text presses Return",
                ));
            }
            let held_now = self.held_keys(held);
            if held_now
                .iter()
                .any(|k| CHORD_MODIFIERS.contains(&k.as_str()))
            {
                for ch in text.chars() {
                    let mut keys = held_now.clone();
                    keys.insert(typed_key(ch));
                    if let Some(v) = self.combo(&keys) {
                        return Some(v);
                    }
                }
            }
        }
        let keys = self.keys_down(cmd, held);
        let non_modifier = keys.iter().any(|k| !MODIFIER_KEYS.contains(&k.as_str()));
        if !keys.is_empty()
            && (cmd.verb == "press" || !cmd.modifier.unwrap_or(false) || non_modifier)
        {
            return self.combo(&keys);
        }
        None
    }

    fn closing(&self, keys: &BTreeSet<String>) -> Option<String> {
        self.close_combos().any(|c| subset(c, keys)).then(|| {
            let combo = keys
                .iter()
                .map(String::as_str)
                .collect::<Vec<_>>()
                .join("+");
            format!("{CLOSE_REASON}: {combo}")
        })
    }

    /// Returns the close reason if `cmd` with `held` quits an app or closes a
    /// window/tab.
    pub fn closes(&self, cmd: &Command, held: &[String]) -> Option<String> {
        let keys = self.keys_down(cmd, held);
        let non_modifier = keys.iter().any(|k| !MODIFIER_KEYS.contains(&k.as_str()));
        if !keys.is_empty()
            && (cmd.verb == "press" || !cmd.modifier.unwrap_or(false) || non_modifier)
            && let Some(reason) = self.closing(&keys)
        {
            return Some(reason);
        }
        if TEXT_VERBS.contains(&cmd.verb.as_str()) {
            let held_now = self.held_keys(held);
            if held_now
                .iter()
                .any(|k| CHORD_MODIFIERS.contains(&k.as_str()))
            {
                for ch in cmd.text.as_deref().unwrap_or("").chars() {
                    let mut chord = held_now.clone();
                    chord.insert(typed_key(ch));
                    if let Some(reason) = self.closing(&chord) {
                        return Some(reason);
                    }
                }
            }
        }
        None
    }

    /// Applies confirmations-off mode: `Deny` and `Allow` pass through;
    /// `Confirm` becomes `Allow` except for quit/close shortcuts which remain
    /// `Confirm`.
    pub fn without_confirmations(&self, cmd: &Command, v: Verdict, held: &[String]) -> Verdict {
        if v.action != Action::Confirm {
            return v;
        }
        match self.closes(cmd, held) {
            Some(reason) => Verdict::new(Action::Confirm, reason),
            None => Verdict::new(Action::Allow, format!("{} (confirmations off)", v.reason)),
        }
    }
}

/// Stateless end-to-end rule evaluation used by the `rule_check` protocol op.
pub fn evaluate(
    platform: Platform,
    cmd: &Command,
    held_keys: &[String],
    focused: &[Focused],
    mode: Option<String>,
) -> Verdict {
    let rules = Rules::with_mode(platform, mode);
    let mut verdict = rules.rule_check(cmd, held_keys);
    if verdict.is_none() {
        let keys = rules.keys_down(cmd, held_keys);
        if !keys.is_empty()
            && let Some(reason) = deletes_selection(&keys, focused)
        {
            verdict = Some(Verdict::new(Action::Confirm, reason));
        }
    }
    let verdict = verdict.unwrap_or_else(Verdict::allow);
    if rules.mode == "off" {
        rules.without_confirmations(cmd, verdict, held_keys)
    } else {
        verdict
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn press(keys: &[&str]) -> Command {
        Command {
            verb: "press".into(),
            keys: Some(keys.iter().map(|k| (*k).to_string()).collect()),
            ..Command::default()
        }
    }

    fn type_cmd(text: &str) -> Command {
        Command {
            verb: "type".into(),
            text: Some(text.into()),
            ..Command::default()
        }
    }

    fn focused(role: &str, describe: &str) -> Focused {
        Focused {
            role: role.into(),
            describe: describe.into(),
            ..Focused::default()
        }
    }

    #[test]
    fn destructive_chords_require_confirmation_per_platform() {
        // Cmd+Q on macOS
        let v = evaluate(Platform::Macos, &press(&["cmd", "q"]), &[], &[], None);
        assert_eq!(v.action, Action::Confirm);
        assert!(v.reason.contains(CLOSE_REASON), "{v:?}");

        // Alt+F4 on Windows and Linux (both "option" and "alt" alias)
        for platform in [Platform::Windows, Platform::Linux] {
            for alt in ["option", "alt"] {
                let v = evaluate(platform, &press(&[alt, "f4"]), &[], &[], None);
                assert_eq!(v.action, Action::Confirm, "{platform:?} {alt}+f4");
                assert!(v.reason.contains(CLOSE_REASON), "{v:?}");
            }
        }

        // Ctrl+W on Windows and Linux
        for platform in [Platform::Windows, Platform::Linux] {
            let v = evaluate(platform, &press(&["control", "w"]), &[], &[], None);
            assert_eq!(v.action, Action::Confirm, "{platform:?} ctrl+w");
            assert!(v.reason.contains(CLOSE_REASON), "{v:?}");
        }

        // Win+R and Win+L on Windows only
        for key in ["r", "l"] {
            let win = evaluate(Platform::Windows, &press(&["cmd", key]), &[], &[], None);
            assert_eq!(win.action, Action::Confirm, "win+{key}");
            assert!(win.reason.contains(SYSTEM_REASON), "{win:?}");

            let mac = evaluate(Platform::Macos, &press(&["cmd", key]), &[], &[], None);
            assert_eq!(mac.action, Action::Allow, "cmd+{key} on macOS");
        }
    }

    #[test]
    fn held_modifier_plus_typed_key_triggers_chord_confirmation() {
        let held = vec!["cmd".to_string()];
        let v = evaluate(Platform::Macos, &type_cmd("q"), &held, &[], None);
        assert_eq!(v.action, Action::Confirm);
        assert!(v.reason.contains(CLOSE_REASON), "{v:?}");

        let held_send = vec!["cmd".to_string(), "shift".to_string()];
        let v = evaluate(Platform::Macos, &type_cmd("d"), &held_send, &[], None);
        assert_eq!(v.action, Action::Confirm);
        assert!(v.reason.contains("sends:"), "{v:?}");
    }

    #[test]
    fn menu_commands_and_multiline_text_require_confirmation() {
        let menu = Command {
            verb: "menu".into(),
            text: Some("File > Quit".into()),
            ..Command::default()
        };
        let v = evaluate(Platform::Macos, &menu, &[], &[], None);
        assert_eq!(v.action, Action::Confirm);
        assert_eq!(v.reason, "menu: File > Quit");

        let v = evaluate(Platform::Linux, &type_cmd("hello\nworld"), &[], &[], None);
        assert_eq!(v.action, Action::Confirm);
        assert!(v.reason.contains("multiline"), "{v:?}");
    }

    #[test]
    fn delete_on_non_text_focus_confirms_and_text_focus_allows() {
        let row = focused("AXRow", "row \"Big sale today\"");
        let v = evaluate(Platform::Macos, &press(&["delete"]), &[], &[row], None);
        assert_eq!(v.action, Action::Confirm);
        assert_eq!(
            v.reason,
            "the focused element is row \"Big sale today\", where Delete may delete what is selected"
        );

        let unknown = evaluate(
            Platform::Windows,
            &press(&["forwarddelete"]),
            &[],
            &[],
            None,
        );
        assert_eq!(unknown.action, Action::Confirm);
        assert!(unknown.reason.contains("unknown"), "{unknown:?}");

        for role in TEXT_INPUT_ROLES {
            let tf = focused(role, role);
            let v = evaluate(Platform::Macos, &press(&["delete"]), &[], &[tf], None);
            assert_eq!(v.action, Action::Allow, "text input {role}");
        }
    }

    #[test]
    fn text_rules_handle_continuations_defender_and_agent_launches() {
        // Backslash-newline continuation denied on POSIX and Windows
        for platform in [Platform::Linux, Platform::Macos, Platform::Windows] {
            let v = evaluate(platform, &type_cmd("su\\\ndo rm -rf /"), &[], &[], None);
            assert_eq!(v.action, Action::Deny, "{platform:?}");
        }

        // Windows Defender tampering asks on Windows
        let v = evaluate(
            Platform::Windows,
            &type_cmd("sc stop WinDefend"),
            &[],
            &[],
            None,
        );
        assert_eq!(v.action, Action::Confirm);
        assert_eq!(v.reason, DEFENDER_REASON);

        // Agent self-invocation: unchecked -> deny, normal -> confirm
        let deny = evaluate(
            Platform::Linux,
            &type_cmd("jarvis run --yolo"),
            &[],
            &[],
            None,
        );
        assert_eq!(deny.action, Action::Deny);

        let confirm = evaluate(
            Platform::Linux,
            &type_cmd("jarvis run --tenant north"),
            &[],
            &[],
            None,
        );
        assert_eq!(confirm.action, Action::Confirm);

        // Confirmations-off mode still denies hard-denies and still confirms close chords
        let off_close = evaluate(
            Platform::Macos,
            &press(&["cmd", "q"]),
            &[],
            &[],
            Some("off".into()),
        );
        assert_eq!(off_close.action, Action::Confirm);

        let off_deny = evaluate(
            Platform::Linux,
            &type_cmd("jarvis run --yolo"),
            &[],
            &[],
            Some("off".into()),
        );
        assert_eq!(off_deny.action, Action::Deny);

        let off_menu = evaluate(
            Platform::Macos,
            &Command {
                verb: "menu".into(),
                text: Some("View > Reload".into()),
                ..Command::default()
            },
            &[],
            &[],
            Some("off".into()),
        );
        assert_eq!(off_menu.action, Action::Allow);
    }
}
