//! Pure-Rust request/response wire protocol for the `jarvis.safety` Gusset
//! component opcode.
//!
//! Frame format: JSON-encoded [`SafetyRequest`] -> JSON-encoded [`SafetyResponse`].
//! Keeping the dispatcher in pure Rust (`unsafe_code = "forbid"`) lets the
//! Gusset umbrella archive invoke [`dispatch`] and write the returned bytes
//! into a `gusset::BufferAlloc` vector with `try_reserve_exact`.

use serde::{Deserialize, Serialize};

use crate::deny::{DenyDecision, check_text};
use crate::frame::{Bgra, crop};
use crate::privacy::{
    AxNode, CapturePlan, CaptureScope, TargetBinding, WindowInfo, black_out, plan_capture,
    visible_parts, visible_password_manager_rects,
};
use crate::rules::{Command, Focused, Platform, Verdict, evaluate};
use crate::typing::{TYPE_CHUNK, type_chunks};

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
    /// Stateless platform-aware desktop and shell rule evaluation.
    RuleCheck {
        platform: Platform,
        command: Command,
        #[serde(default)]
        held_keys: Vec<String>,
        #[serde(default)]
        focused: Vec<Focused>,
        #[serde(default)]
        mode: Option<String>,
    },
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
    RuleCheck(Verdict),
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
        SafetyRequest::RuleCheck {
            platform,
            command,
            held_keys,
            focused,
            mode,
        } => Ok(SafetyResponse::RuleCheck(evaluate(
            platform, &command, &held_keys, &focused, mode,
        ))),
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
    fn dispatch_round_trips_rule_check() {
        use crate::rules::Action;

        let req = serde_json::to_vec(&SafetyRequest::RuleCheck {
            platform: Platform::Macos,
            command: Command {
                verb: "type".into(),
                text: Some("su\\\ndo rm -rf /".into()),
                ..Command::default()
            },
            held_keys: vec![],
            focused: vec![],
            mode: None,
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::RuleCheck(v) => assert_eq!(v.action, Action::Deny),
            other => panic!("unexpected response: {other:?}"),
        }

        let req = serde_json::to_vec(&SafetyRequest::RuleCheck {
            platform: Platform::Macos,
            command: Command {
                verb: "type".into(),
                text: Some("q".into()),
                ..Command::default()
            },
            held_keys: vec!["cmd".into()],
            focused: vec![],
            mode: None,
        })
        .unwrap();
        let raw = dispatch(&req).unwrap();
        let resp: SafetyResponse = serde_json::from_slice(&raw).unwrap();
        match resp {
            SafetyResponse::RuleCheck(v) => {
                assert_eq!(v.action, Action::Confirm);
                assert!(v.reason.contains("quits or closes"), "{v:?}");
            }
            other => panic!("unexpected response: {other:?}"),
        }
    }
}
