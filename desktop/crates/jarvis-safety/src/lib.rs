//! Pure-Rust safety-gate library for Jarvis.
//!
//! Provides four hardened, `unsafe_code = "forbid"` components:
//! - [`agent`]: Jarvis self-invocation guard and shell continuation joining.
//! - [`deny`]: Bounded-backtrack, fail-closed shell deny scanner with linear-time
//!   ANSI-C quote short-circuiting and shell/Windows obfuscation normalization.
//! - [`rules`]: Stateful per-session desktop input rule evaluator (chords,
//!   held-modifier tracking, menu confirmation, multiline confirmation, and
//!   non-text Delete guards).
//! - [`typing`]: Grapheme-cluster-safe UTF-16 input chunker (`TYPE_CHUNK = 20`).
//! - [`frame`]: Non-panicking `Result`-returning pixel buffer readback, cropping,
//!   and blackout helpers.
//! - [`privacy`]: Process-pinned (`TargetBinding`) capture planner and pre-encode
//!   masking for password-manager windows and unfocused web password fields.
//! - [`protocol`]: Wire protocol, stateful session registry, and pure-Rust
//!   dispatcher for the `jarvis.safety` Gusset component opcode.

pub mod agent;
pub mod deny;
pub mod frame;
pub mod privacy;
pub mod protocol;
pub mod pypatterns;
pub mod rules;
pub mod typing;

/// Component namespace. Gusset has no namespace registry; Jarvis derives the
/// opcode from this name on both sides of the boundary.
pub const COMPONENT_NAMESPACE: &str = "jarvis.safety";

/// Deterministic nonzero engine opcode derived from a component namespace.
///
/// Uses 32-bit FNV-1a and maps `0` to `1`. The Go side computes the
/// same value in `safety.ComponentOpcode`.
pub const fn component_opcode(namespace: &str) -> u32 {
    let bytes = namespace.as_bytes();
    let mut hash: u32 = 0x811c_9dc5;
    let mut i = 0;
    while i < bytes.len() {
        hash ^= bytes[i] as u32;
        hash = hash.wrapping_mul(0x0100_0193);
        i += 1;
    }
    if hash == 0 { 1 } else { hash }
}

/// Deterministic Gusset opcode for [`COMPONENT_NAMESPACE`] (`"jarvis.safety"`).
pub const COMPONENT_OPCODE: u32 = component_opcode(COMPONENT_NAMESPACE);
