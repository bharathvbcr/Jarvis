//! Pure-Rust request/response wire protocol for the `jarvis.safety` Gusset
//! component opcode.
//!
//! Frame format: JSON-encoded [`SafetyRequest`] -> JSON-encoded [`SafetyResponse`].
//! Keeping the dispatcher in pure Rust (`unsafe_code = "forbid"`) lets the
//! Gusset umbrella archive invoke [`dispatch`] and write the returned bytes
//! into a `gusset::BufferAlloc` vector with `try_reserve_exact`.

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};

use crate::deny::{DenyDecision, check_text};
use crate::frame::{Bgra, crop};
use crate::privacy::{
    AxNode, CapturePlan, CaptureScope, TargetBinding, WindowInfo, black_out, plan_capture,
    visible_parts, visible_password_manager_rects,
};
use crate::rules::{Action, Mode, Platform, RuleDecision, Rules};
use crate::typing::{TYPE_CHUNK, type_chunks};

/// Maximum number of concurrent active sessions retained in the default registry.
pub const MAX_ACTIVE_SESSIONS: usize = 1024;

/// Idle duration after which an unused session may be evicted on new opens.
pub const SESSION_IDLE_TTL: Duration = Duration::from_secs(30 * 60);

struct SessionEntry {
    rules: Rules,
    last_used: Instant,
}

/// Thread-safe registry of stateful per-session [`Rules`] instances.
pub struct SessionRegistry {
    next_id: AtomicU64,
    sessions: Mutex<HashMap<u64, SessionEntry>>,
    max_sessions: usize,
    idle_ttl: Duration,
}

impl SessionRegistry {
    /// Creates a new registry with explicit active-session cap and idle TTL.
    pub fn with_limits(max_sessions: usize, idle_ttl: Duration) -> Self {
        Self {
            next_id: AtomicU64::new(1),
            sessions: Mutex::new(HashMap::new()),
            max_sessions,
            idle_ttl,
        }
    }

    fn new_default() -> Self {
        Self::with_limits(MAX_ACTIVE_SESSIONS, SESSION_IDLE_TTL)
    }

    fn lock_sessions(
        &self,
    ) -> Result<std::sync::MutexGuard<'_, HashMap<u64, SessionEntry>>, String> {
        self.sessions
            .lock()
            .map_err(|_| "jarvis.safety: session registry lock poisoned".to_string())
    }

    /// Opens a new safety session and returns its unique non-zero ID.
    pub fn open(&self, platform: Platform, mode: Mode) -> Result<u64, String> {
        let now = Instant::now();
        let mut map = self.lock_sessions()?;
        map.retain(|_, entry| now.saturating_duration_since(entry.last_used) < self.idle_ttl);
        if map.len() >= self.max_sessions {
            return Err(format!(
                "jarvis.safety: active session limit ({}) reached",
                self.max_sessions
            ));
        }
        let mut id = self.next_id.fetch_add(1, Ordering::Relaxed);
        if id == 0 {
            id = self.next_id.fetch_add(1, Ordering::Relaxed);
        }
        map.insert(
            id,
            SessionEntry {
                rules: Rules::new(platform, mode),
                last_used: now,
            },
        );
        Ok(id)
    }

    /// Evaluates `action` against session `session_id`, failing closed if the
    /// session ID is unknown or closed.
    pub fn rule_check(&self, session_id: u64, action: &Action) -> Result<RuleDecision, String> {
        let mut map = self.lock_sessions()?;
        let entry = map
            .get_mut(&session_id)
            .ok_or_else(|| format!("jarvis.safety: unknown or closed session {session_id}"))?;
        entry.last_used = Instant::now();
        Ok(entry.rules.check(action))
    }

    /// Records that `action` ran in session `session_id` and returns the
    /// updated sorted list of held keys.
    pub fn note_ran(&self, session_id: u64, action: &Action) -> Result<Vec<String>, String> {
        let mut map = self.lock_sessions()?;
        let entry = map
            .get_mut(&session_id)
            .ok_or_else(|| format!("jarvis.safety: unknown or closed session {session_id}"))?;
        entry.last_used = Instant::now();
        entry.rules.note_ran(action);
        Ok(entry.rules.held_keys())
    }

    /// Closes and removes session `session_id`. Returns `true` if a session
    /// existed and was removed.
    pub fn close(&self, session_id: u64) -> Result<bool, String> {
        let mut map = self.lock_sessions()?;
        Ok(map.remove(&session_id).is_some())
    }

    /// Returns the current number of active sessions.
    pub fn active_count(&self) -> Result<usize, String> {
        let map = self.lock_sessions()?;
        Ok(map.len())
    }
}

fn global_registry() -> &'static SessionRegistry {
    static REGISTRY: OnceLock<SessionRegistry> = OnceLock::new();
    REGISTRY.get_or_init(SessionRegistry::new_default)
}

/// Request envelope dispatched over the `jarvis.safety` Gusset opcode.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum SafetyRequest {
    /// Scan text against POSIX and Windows fail-closed hard-deny rules.
    DenyScan { text: String },
    /// Split text into grapheme-safe UTF-16 chunks (`limit` defaults to `TYPE_CHUNK`).
    TypeChunks {
        text: String,
        #[serde(default)]
        limit: Option<usize>,
    },
    /// Compute pre-grab + post-grab password-manager and unfocused web password
    /// field masking rectangles.
    PrivacyPlan {
        scope: CaptureScope,
        display_bounds: [f64; 4],
        #[serde(default)]
        windows_before: Vec<WindowInfo>,
        #[serde(default)]
        windows_after: Vec<WindowInfo>,
        #[serde(default)]
        ax_nodes: Vec<AxNode>,
        #[serde(default = "default_true")]
        hide_password_managers: bool,
    },
    /// Mask `hide` rectangles on a raw packed pixel buffer (`channels` = 3 or 4).
    /// With `keep` (Private mode), everything outside those rectangles is masked
    /// as well; an empty `keep` masks the whole frame.
    MaskFrame {
        width: u32,
        height: u32,
        channels: usize,
        region: [f64; 4],
        hide: Vec<[f64; 4]>,
        #[serde(default)]
        keep: Option<Vec<[f64; 4]>>,
        pixels: Vec<u8>,
    },
    /// Non-panicking BGRA staging readback + optional crop.
    ReadbackCrop {
        width: u32,
        height: u32,
        row_pitch: usize,
        origin: [f64; 2],
        region: [f64; 4],
        src: Vec<u8>,
    },
    /// Open a stateful safety session owning `platform`, `mode`, and `held` keys.
    SessionOpen {
        platform: Platform,
        #[serde(default)]
        mode: Mode,
    },
    /// Evaluate an action against an open safety session (fails closed if unknown/closed).
    SessionRuleCheck { session_id: u64, action: Action },
    /// Record that an allowed action executed so held-modifier state updates.
    SessionNoteRan { session_id: u64, action: Action },
    /// Close and release a stateful safety session.
    SessionClose { session_id: u64 },
}

/// Refuses NaN and infinite geometry. The rectangle helpers skip such rects,
/// which for a mask would mean leaving the pixels visible.
fn finite(what: &str, rects: impl IntoIterator<Item = [f64; 4]>) -> Result<(), String> {
    if rects.into_iter().flatten().all(f64::is_finite) {
        return Ok(());
    }
    Err(format!("jarvis.safety: {what} has non-finite geometry"))
}

/// Refuses a region that maps no pixels, for which `black_out` masks nothing.
fn usable_region(what: &str, region: [f64; 4]) -> Result<(), String> {
    finite(what, [region])?;
    if region[2] <= 0.0 || region[3] <= 0.0 {
        return Err(format!("jarvis.safety: {what} is empty"));
    }
    Ok(())
}

fn finite_nodes(nodes: &[AxNode]) -> Result<(), String> {
    for node in nodes {
        finite("accessibility node", [node.rect])?;
        finite_nodes(&node.children)?;
    }
    Ok(())
}

fn default_true() -> bool {
    true
}

/// Response envelope returned over the `jarvis.safety` Gusset opcode.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SafetyResponse {
    DenyScan(DenyDecision),
    TypeChunks {
        chunks: Vec<String>,
    },
    PrivacyPlan {
        plan: CapturePlan,
        /// Final union of pre-grab vaults, post-grab vaults, and unfocused web
        /// password fields clipped to `plan.region`.
        hide_rects: Vec<[f64; 4]>,
    },
    MaskFrame {
        pixels: Vec<u8>,
    },
    ReadbackCrop {
        width: u32,
        height: u32,
        data: Vec<u8>,
    },
    SessionOpen {
        session_id: u64,
    },
    SessionRuleCheck {
        decision: RuleDecision,
    },
    SessionNoteRan {
        held: Vec<String>,
    },
    SessionClose {
        closed: bool,
    },
}

/// Dispatches a serialized [`SafetyRequest`] and returns serialized [`SafetyResponse`] bytes.
pub fn dispatch(input: &[u8]) -> Result<Vec<u8>, String> {
    let req: SafetyRequest = serde_json::from_slice(input)
        .map_err(|e| format!("jarvis.safety: invalid request: {e}"))?;
    let resp = handle(req)?;
    serde_json::to_vec(&resp).map_err(|e| format!("jarvis.safety: encode response: {e}"))
}

/// Executes a typed [`SafetyRequest`].
pub fn handle(req: SafetyRequest) -> Result<SafetyResponse, String> {
    match req {
        SafetyRequest::DenyScan { text } => Ok(SafetyResponse::DenyScan(check_text(&text))),
        SafetyRequest::TypeChunks { text, limit } => Ok(SafetyResponse::TypeChunks {
            chunks: type_chunks(&text, limit.unwrap_or(TYPE_CHUNK)),
        }),
        SafetyRequest::PrivacyPlan {
            scope,
            display_bounds,
            windows_before,
            windows_after,
            ax_nodes,
            hide_password_managers,
        } => {
            usable_region("display", display_bounds)?;
            finite(
                "window",
                windows_before.iter().chain(&windows_after).map(|w| w.rect),
            )?;
            finite_nodes(&ax_nodes)?;
            let plan = plan_capture(
                &scope,
                display_bounds,
                &windows_before,
                hide_password_managers,
            )
            .map_err(|r| format!("jarvis.safety: capture refused: {r:?}"))?;
            let binding: Option<TargetBinding> = scope.binding();
            let target_pid = plan.target_pid;
            let hide_rects = plan.hidden_after_grab_with_fields(
                || visible_password_manager_rects(&windows_after, target_pid),
                &ax_nodes,
                binding,
            );
            Ok(SafetyResponse::PrivacyPlan { plan, hide_rects })
        }
        SafetyRequest::MaskFrame {
            width,
            height,
            channels,
            region,
            hide,
            keep,
            mut pixels,
        } => {
            if channels != 3 && channels != 4 {
                return Err(format!(
                    "jarvis.safety: unsupported channel count {channels} (want 3 or 4)"
                ));
            }
            let expected = (width as usize)
                .checked_mul(height as usize)
                .and_then(|n| n.checked_mul(channels))
                .ok_or_else(|| "jarvis.safety: frame size overflow".to_string())?;
            if pixels.len() != expected {
                return Err(format!(
                    "jarvis.safety: pixel buffer length {} != expected {}",
                    pixels.len(),
                    expected
                ));
            }
            usable_region("mask region", region)?;
            finite("hide rect", hide.iter().copied())?;
            if let Some(keep) = &keep {
                finite("keep rect", keep.iter().copied())?;
                // Everything of the region that no kept window covers.
                let outside = visible_parts(region, keep);
                black_out(&mut pixels, width, height, channels, region, &outside);
            }
            black_out(&mut pixels, width, height, channels, region, &hide);
            Ok(SafetyResponse::MaskFrame { pixels })
        }
        SafetyRequest::ReadbackCrop {
            width,
            height,
            row_pitch,
            origin,
            region,
            src,
        } => {
            let frame = Bgra::from_rows(width, height, row_pitch, &src)
                .map_err(|e| format!("jarvis.safety: {e}"))?;
            let cropped =
                crop(&frame, origin, region).map_err(|e| format!("jarvis.safety: {e}"))?;
            Ok(SafetyResponse::ReadbackCrop {
                width: cropped.width,
                height: cropped.height,
                data: cropped.data,
            })
        }
        SafetyRequest::SessionOpen { platform, mode } => {
            let session_id = global_registry().open(platform, mode)?;
            Ok(SafetyResponse::SessionOpen { session_id })
        }
        SafetyRequest::SessionRuleCheck { session_id, action } => {
            let decision = global_registry().rule_check(session_id, &action)?;
            Ok(SafetyResponse::SessionRuleCheck { decision })
        }
        SafetyRequest::SessionNoteRan { session_id, action } => {
            let held = global_registry().note_ran(session_id, &action)?;
            Ok(SafetyResponse::SessionNoteRan { held })
        }
        SafetyRequest::SessionClose { session_id } => {
            let closed = global_registry().close(session_id)?;
            Ok(SafetyResponse::SessionClose { closed })
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn dispatch_round_trips_deny_and_chunks() {
        let req = serde_json::to_vec(&SafetyRequest::DenyScan {
            text: "rm -rf /".into(),
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::DenyScan(d) => assert!(d.denied),
            other => panic!("unexpected response: {other:?}"),
        }

        let req = serde_json::to_vec(&SafetyRequest::TypeChunks {
            text: format!("{}e\u{0301}", "a".repeat(19)),
            limit: None,
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::TypeChunks { chunks } => {
                assert_eq!(chunks.len(), 2);
                assert_eq!(chunks[1], "e\u{0301}");
            }
            other => panic!("unexpected response: {other:?}"),
        }
    }

    #[test]
    fn dispatch_returns_structured_error_on_short_frame() {
        let req = serde_json::to_vec(&SafetyRequest::ReadbackCrop {
            width: 4,
            height: 4,
            row_pitch: 16,
            origin: [0.0, 0.0],
            region: [0.0, 0.0, 4.0, 4.0],
            src: vec![0u8; 8],
        })
        .unwrap();
        let err = dispatch(&req).unwrap_err();
        assert!(err.contains("short texture readback"), "{err}");
    }

    fn mask(
        region: [f64; 4],
        hide: Vec<[f64; 4]>,
        keep: Option<Vec<[f64; 4]>>,
    ) -> Result<Vec<u8>, String> {
        let req = SafetyRequest::MaskFrame {
            width: 4,
            height: 1,
            channels: 4,
            region,
            hide,
            keep,
            pixels: vec![200; 16],
        };
        match handle(req)? {
            SafetyResponse::MaskFrame { pixels } => Ok(pixels),
            other => panic!("unexpected response: {other:?}"),
        }
    }

    #[test]
    fn mask_frame_blacks_out_everything_outside_the_kept_windows() {
        let pixels = mask(
            [0.0, 0.0, 4.0, 1.0],
            vec![[1.0, 0.0, 1.0, 1.0]],
            Some(vec![[0.0, 0.0, 2.0, 1.0]]),
        )
        .unwrap();
        assert_eq!(pixels[0], 200, "kept pixel");
        for x in 1..4 {
            assert_eq!(&pixels[x * 4..x * 4 + 4], [0, 0, 0, 255], "pixel {x}");
        }
        let pixels = mask([0.0, 0.0, 4.0, 1.0], vec![], Some(vec![])).unwrap();
        assert!(pixels.chunks(4).all(|p| p == [0, 0, 0, 255]));
    }

    #[test]
    fn mask_frame_refuses_geometry_it_cannot_mask() {
        let full = [0.0, 0.0, 4.0, 1.0];
        assert!(mask(full, vec![], None).is_ok());
        for region in [
            [0.0, 0.0, 0.0, 1.0],
            [0.0, 0.0, 4.0, -1.0],
            [f64::NAN, 0.0, 4.0, 1.0],
        ] {
            assert!(mask(region, vec![full], None).is_err(), "{region:?}");
        }
        assert!(mask(full, vec![[0.0, 0.0, f64::INFINITY, 1.0]], None).is_err());
        assert!(mask(full, vec![], Some(vec![[f64::NAN; 4]])).is_err());
    }

    #[test]
    fn privacy_plan_refuses_a_password_field_without_a_position() {
        let request = |rect| SafetyRequest::PrivacyPlan {
            scope: CaptureScope::FullScreen { display: 0 },
            display_bounds: [0.0, 0.0, 10.0, 10.0],
            windows_before: vec![],
            windows_after: vec![],
            ax_nodes: vec![AxNode {
                children: vec![AxNode {
                    secure: true,
                    rect,
                    ..AxNode::default()
                }],
                ..AxNode::default()
            }],
            hide_password_managers: true,
        };
        assert!(handle(request([1.0, 1.0, 2.0, 2.0])).is_ok());
        assert!(handle(request([f64::NAN, 1.0, 2.0, 2.0])).is_err());
    }

    #[test]
    fn session_lifecycle_tracks_held_modifiers_and_fails_closed_after_close() {
        let open_req = serde_json::to_vec(&SafetyRequest::SessionOpen {
            platform: Platform::Mac,
            mode: Mode::Confirm,
        })
        .unwrap();
        let session_id = match serde_json::from_slice(&dispatch(&open_req).unwrap()).unwrap() {
            SafetyResponse::SessionOpen { session_id } => session_id,
            other => panic!("unexpected response: {other:?}"),
        };

        // Hold cmd -> check allowed -> note_ran records held key.
        let hold_cmd = Action::Hold { key: "cmd".into() };
        match handle(SafetyRequest::SessionRuleCheck {
            session_id,
            action: hold_cmd.clone(),
        })
        .unwrap()
        {
            SafetyResponse::SessionRuleCheck { decision } => {
                assert_eq!(decision.verdict, crate::rules::Verdict::Allow);
            }
            other => panic!("unexpected response: {other:?}"),
        }
        match handle(SafetyRequest::SessionNoteRan {
            session_id,
            action: hold_cmd,
        })
        .unwrap()
        {
            SafetyResponse::SessionNoteRan { held } => assert_eq!(held, vec!["cmd"]),
            other => panic!("unexpected response: {other:?}"),
        }

        // Typing 'q' while cmd is held returns confirm.
        match handle(SafetyRequest::SessionRuleCheck {
            session_id,
            action: Action::Type { text: "q".into() },
        })
        .unwrap()
        {
            SafetyResponse::SessionRuleCheck { decision } => {
                assert_eq!(decision.verdict, crate::rules::Verdict::Confirm);
            }
            other => panic!("unexpected response: {other:?}"),
        }

        // Close session cleanly.
        match handle(SafetyRequest::SessionClose { session_id }).unwrap() {
            SafetyResponse::SessionClose { closed } => assert!(closed),
            other => panic!("unexpected response: {other:?}"),
        }

        // Closed session fails closed on subsequent rule_check and note_ran.
        let err = handle(SafetyRequest::SessionRuleCheck {
            session_id,
            action: Action::Type {
                text: "hello".into(),
            },
        })
        .unwrap_err();
        assert!(err.contains("unknown or closed session"), "{err}");

        let err = handle(SafetyRequest::SessionRuleCheck {
            session_id: 999_999_999,
            action: Action::Type {
                text: "hello".into(),
            },
        })
        .unwrap_err();
        assert!(err.contains("unknown or closed session"), "{err}");
    }

    #[test]
    fn concurrent_sessions_isolate_held_modifier_state() {
        let s1 = match handle(SafetyRequest::SessionOpen {
            platform: Platform::Mac,
            mode: Mode::Confirm,
        })
        .unwrap()
        {
            SafetyResponse::SessionOpen { session_id } => session_id,
            other => panic!("unexpected response: {other:?}"),
        };
        let s2 = match handle(SafetyRequest::SessionOpen {
            platform: Platform::Mac,
            mode: Mode::Confirm,
        })
        .unwrap()
        {
            SafetyResponse::SessionOpen { session_id } => session_id,
            other => panic!("unexpected response: {other:?}"),
        };

        let t1 = std::thread::spawn(move || {
            handle(SafetyRequest::SessionNoteRan {
                session_id: s1,
                action: Action::Hold { key: "cmd".into() },
            })
            .unwrap();
            for _ in 0..50 {
                match handle(SafetyRequest::SessionRuleCheck {
                    session_id: s1,
                    action: Action::Type { text: "q".into() },
                })
                .unwrap()
                {
                    SafetyResponse::SessionRuleCheck { decision } => {
                        assert_eq!(decision.verdict, crate::rules::Verdict::Confirm);
                    }
                    other => panic!("unexpected response: {other:?}"),
                }
            }
            handle(SafetyRequest::SessionClose { session_id: s1 }).unwrap();
        });

        let t2 = std::thread::spawn(move || {
            for _ in 0..50 {
                match handle(SafetyRequest::SessionRuleCheck {
                    session_id: s2,
                    action: Action::Type { text: "q".into() },
                })
                .unwrap()
                {
                    SafetyResponse::SessionRuleCheck { decision } => {
                        assert_eq!(decision.verdict, crate::rules::Verdict::Allow);
                    }
                    other => panic!("unexpected response: {other:?}"),
                }
            }
            handle(SafetyRequest::SessionClose { session_id: s2 }).unwrap();
        });

        t1.join().unwrap();
        t2.join().unwrap();
    }

    #[test]
    fn session_registry_bounds_capacity_and_evicts_idle_sessions() {
        let reg = SessionRegistry::with_limits(2, Duration::from_secs(60));
        let a = reg.open(Platform::Linux, Mode::Confirm).unwrap();
        let b = reg.open(Platform::Linux, Mode::Confirm).unwrap();
        assert_eq!(reg.active_count().unwrap(), 2);

        let err = reg.open(Platform::Linux, Mode::Confirm).unwrap_err();
        assert!(err.contains("active session limit"), "{err}");

        assert!(reg.close(a).unwrap());
        assert!(!reg.close(a).unwrap());
        let c = reg.open(Platform::Linux, Mode::Confirm).unwrap();
        assert_eq!(reg.active_count().unwrap(), 2);
        assert!(reg.close(b).unwrap());
        assert!(reg.close(c).unwrap());
        assert_eq!(reg.active_count().unwrap(), 0);

        // Zero TTL evicts idle sessions immediately on the next open.
        let expiring = SessionRegistry::with_limits(1, Duration::ZERO);
        let old = expiring.open(Platform::Mac, Mode::Confirm).unwrap();
        let fresh = expiring.open(Platform::Mac, Mode::Confirm).unwrap();
        assert_ne!(old, fresh);
        assert!(
            expiring
                .rule_check(old, &Action::Type { text: "hi".into() })
                .is_err()
        );
    }
}
