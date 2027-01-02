// Package safety exposes the pure-Rust jarvis-safety engine to Go through the
// single Gusset umbrella archive (R14) on the deterministic component opcode
// ComponentOpcode("jarvis.safety").
//
// When CGO_ENABLED=0 (or on platforms outside Gusset's Linux/macOS allowlist),
// every operation returns ErrNotLinked so callers fail closed rather than
// silently bypassing the safety gate.
package safety

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// ComponentNamespace is the Gusset component namespace registered for
// jarvis-safety inside the single umbrella archive.
const ComponentNamespace = "jarvis.safety"

// DefaultTypeChunk is the default UTF-16 code-unit chunk size for grapheme-safe
// input chunking (matching jarvis_safety::typing::TYPE_CHUNK).
const DefaultTypeChunk = 20

// ErrNotLinked is returned when the jarvis.safety engine is not linked into
// this binary (CGO_ENABLED=0 or unsupported target OS). Callers must fail
// closed on this error when enforcing the safety gate.
var ErrNotLinked = errors.New("jarvis.safety: engine is not linked into this build (CGO_ENABLED=0), so text input is refused; use a Linux or macOS build from `go run ./cmd/dev build`")

// ErrDenied is returned when a pre-dispatch safety scan denies an input.
var ErrDenied = errors.New("jarvis.safety: input denied by hard-deny rule")

// ErrSessionClosed is returned when a caller invokes RuleCheck or NoteRan on a
// closed or nil Session handle.
var ErrSessionClosed = errors.New("jarvis.safety: session is closed")

// ComponentOpcode returns the deterministic nonzero 32-bit FNV-1a opcode for
// a component namespace, matching the Rust crate's
// jarvis_safety::component_opcode.
func ComponentOpcode(namespace string) uint32 {
	var hash uint32 = 0x811c9dc5
	for i := 0; i < len(namespace); i++ {
		hash ^= uint32(namespace[i])
		hash *= 0x01000193
	}
	if hash == 0 {
		return 1
	}
	return hash
}

// ByteArray marshals and unmarshals raw bytes as a JSON array of unsigned
// integers ([0..255]) to match Rust serde's default Vec<u8> representation.
type ByteArray []byte

// MarshalJSON encodes b as a JSON array of integers.
func (b ByteArray) MarshalJSON() ([]byte, error) {
	if len(b) == 0 {
		return []byte("[]"), nil
	}
	var sb strings.Builder
	sb.Grow(len(b)*4 + 2)
	sb.WriteByte('[')
	for i, v := range b {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.Itoa(int(v)))
	}
	sb.WriteByte(']')
	return []byte(sb.String()), nil
}

// UnmarshalJSON decodes a JSON array of uint8 values into b.
func (b *ByteArray) UnmarshalJSON(data []byte) error {
	var nums []uint8
	if err := json.Unmarshal(data, &nums); err != nil {
		return err
	}
	*b = ByteArray(nums)
	return nil
}

// DenyDecision is the result of a pre-dispatch fail-closed shell deny scan.
type DenyDecision struct {
	Denied bool   `json:"denied"`
	Reason string `json:"reason,omitempty"`
}

// TargetBinding pins an application instance by (PID, process start time).
type TargetBinding struct {
	PID       uint32 `json:"pid"`
	StartTime uint64 `json:"start_time"`
}

// CaptureScope configures FullScreen or process-pinned Private capture.
type CaptureScope struct {
	Mode    string         `json:"mode"` // "full_screen" or "private"
	Display uint32         `json:"display"`
	Binding *TargetBinding `json:"binding,omitempty"`
	Name    string         `json:"name,omitempty"`
}

// WindowInfo describes a top-level OS window in global points.
type WindowInfo struct {
	Owner    TargetBinding `json:"owner"`
	Exe      string        `json:"exe,omitempty"`
	Title    string        `json:"title,omitempty"`
	Rect     [4]float64    `json:"rect"`
	OnScreen bool          `json:"on_screen"`
	Opaque   bool          `json:"opaque"`
}

// AxNode is minimal accessibility metadata for password-field masking.
type AxNode struct {
	Role     string         `json:"role"`
	Secure   bool           `json:"secure,omitempty"`
	Focused  bool           `json:"focused,omitempty"`
	Owner    *TargetBinding `json:"owner,omitempty"`
	Rect     [4]float64     `json:"rect"`
	Children []AxNode       `json:"children,omitempty"`
}

// CapturePlan describes the capture region and pre-grab hidden rects.
type CapturePlan struct {
	Region               [4]float64   `json:"region"`
	Keep                 [][4]float64 `json:"keep,omitempty"`
	Windows              *uint32      `json:"windows,omitempty"`
	Hide                 [][4]float64 `json:"hide"`
	TargetPID            *uint32      `json:"target_pid,omitempty"`
	HidePasswordManagers bool         `json:"hide_password_managers"`
}

// PrivacyPlanRequest asks jarvis-safety to compute pre-encode blackout rects
// covering pre-grab + post-grab password-manager windows and focused/unfocused
// web password fields.
type PrivacyPlanRequest struct {
	Scope                CaptureScope `json:"scope"`
	DisplayBounds        [4]float64   `json:"display_bounds"`
	WindowsBefore        []WindowInfo `json:"windows_before"`
	WindowsAfter         []WindowInfo `json:"windows_after,omitempty"`
	AxNodes              []AxNode     `json:"ax_nodes,omitempty"`
	HidePasswordManagers bool         `json:"hide_password_managers"`
}

// PrivacyPlanResponse returns the CapturePlan and final union of hide rects.
type PrivacyPlanResponse struct {
	Plan      CapturePlan  `json:"plan"`
	HideRects [][4]float64 `json:"hide_rects"`
}

// MaskFrameRequest asks jarvis-safety to black out hide rects on raw packed pixels.
type MaskFrameRequest struct {
	Width    uint32       `json:"width"`
	Height   uint32       `json:"height"`
	Channels int          `json:"channels"`
	Region   [4]float64   `json:"region"`
	Hide     [][4]float64 `json:"hide"`
	// Keep, when non-nil, blacks out everything outside these rects as well
	// (CapturePlan.Keep in Private mode). An empty non-nil Keep masks the
	// whole frame.
	Keep   [][4]float64 `json:"keep,omitempty"`
	Pixels ByteArray    `json:"pixels"`
}

// ReadbackCropRequest asks jarvis-safety to unpack a padded BGRA staging
// texture and crop a subregion without panicking.
type ReadbackCropRequest struct {
	Width    uint32     `json:"width"`
	Height   uint32     `json:"height"`
	RowPitch int        `json:"row_pitch"`
	Origin   [2]float64 `json:"origin"`
	Region   [4]float64 `json:"region"`
	Src      ByteArray  `json:"src"`
}

// ReadbackCropResponse holds the unpacked, cropped BGRA frame.
type ReadbackCropResponse struct {
	Width  uint32    `json:"width"`
	Height uint32    `json:"height"`
	Data   ByteArray `json:"data"`
}

// Platform identifies the desktop OS shortcut table for a safety session.
type Platform string

const (
	PlatformMac     Platform = "mac"
	PlatformWindows Platform = "windows"
	PlatformLinux   Platform = "linux"
)

// Mode controls whether confirm-level rules prompt or auto-allow.
// Hard-deny rules (shell/Windows deny and Jarvis self-invocation) are always
// enforced in every mode.
type Mode string

const (
	ModeConfirm Mode = "confirm"
	ModeAuto    Mode = "auto"
)

// Verdict is the policy outcome of a session RuleCheck call.
type Verdict string

const (
	VerdictAllow   Verdict = "allow"
	VerdictConfirm Verdict = "confirm"
	VerdictDeny    Verdict = "deny"
)

// RuleDecision is the structured policy decision returned by Session.RuleCheck.
type RuleDecision struct {
	Verdict Verdict `json:"verdict"`
	Reason  string  `json:"reason,omitempty"`
	Rule    string  `json:"rule,omitempty"`
}

// SessionConfig configures a stateful Rust safety session.
type SessionConfig struct {
	Platform Platform `json:"platform"`
	Mode     Mode     `json:"mode,omitempty"`
}

// Action describes a desktop or shell action evaluated by Session.RuleCheck
// and recorded by Session.NoteRan.
type Action struct {
	Kind        string   `json:"kind"` // "type", "key", "hold", "release", "release_all", "menu", "click", "shell"
	Text        string   `json:"text,omitempty"`
	Key         string   `json:"key,omitempty"`
	Modifiers   []string `json:"modifiers,omitempty"`
	TextFocused bool     `json:"text_focused,omitempty"`
	Label       string   `json:"label,omitempty"`
	Path        []string `json:"path,omitempty"`
	Button      string   `json:"button,omitempty"`
	Role        string   `json:"role,omitempty"`
	Command     string   `json:"command,omitempty"`
}

// Session is a handle to a stateful per-session Rules instance hosted inside
// the jarvis-safety Rust crate. It retains platform, mode, and held-modifier
// state across pooled Gusset worker calls until Close is called.
type Session struct {
	mu     sync.Mutex
	id     uint64
	closed bool
}

// ID returns the Rust session identifier (0 if nil).
func (s *Session) ID() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

// requestEnvelope matches jarvis_safety::protocol::SafetyRequest. Text, Hide
// and Keep are pointers so that an empty value is sent and only an operation
// that does not use the field leaves it out.
type requestEnvelope struct {
	Op                   string        `json:"op"`
	Text                 *string       `json:"text,omitempty"`
	Limit                *int          `json:"limit,omitempty"`
	Scope                *CaptureScope `json:"scope,omitempty"`
	DisplayBounds        *[4]float64   `json:"display_bounds,omitempty"`
	WindowsBefore        []WindowInfo  `json:"windows_before,omitempty"`
	WindowsAfter         []WindowInfo  `json:"windows_after,omitempty"`
	AxNodes              []AxNode      `json:"ax_nodes,omitempty"`
	HidePasswordManagers *bool         `json:"hide_password_managers,omitempty"`
	Width                uint32        `json:"width,omitempty"`
	Height               uint32        `json:"height,omitempty"`
	Channels             int           `json:"channels,omitempty"`
	Region               *[4]float64   `json:"region,omitempty"`
	Hide                 *[][4]float64 `json:"hide,omitempty"`
	Keep                 *[][4]float64 `json:"keep,omitempty"`
	Pixels               ByteArray     `json:"pixels,omitempty"`
	RowPitch             int           `json:"row_pitch,omitempty"`
	Origin               *[2]float64   `json:"origin,omitempty"`
	Src                  ByteArray     `json:"src,omitempty"`
	Platform             Platform      `json:"platform,omitempty"`
	Mode                 Mode          `json:"mode,omitempty"`
	SessionID            *uint64       `json:"session_id,omitempty"`
	Action               *Action       `json:"action,omitempty"`
}

// responseEnvelope matches jarvis_safety::protocol::SafetyResponse. Denied is
// a pointer: a deny_scan answer without it is an error, not an "allowed".
type responseEnvelope struct {
	Kind      string        `json:"kind"`
	Denied    *bool         `json:"denied,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	Chunks    []string      `json:"chunks,omitempty"`
	Plan      *CapturePlan  `json:"plan,omitempty"`
	HideRects [][4]float64  `json:"hide_rects,omitempty"`
	Pixels    ByteArray     `json:"pixels,omitempty"`
	Width     uint32        `json:"width,omitempty"`
	Height    uint32        `json:"height,omitempty"`
	Data      ByteArray     `json:"data,omitempty"`
	SessionID uint64        `json:"session_id,omitempty"`
	Decision  *RuleDecision `json:"decision,omitempty"`
	Held      []string      `json:"held,omitempty"`
	Closed    *bool         `json:"closed,omitempty"`
}

func formatDenyError(reason string) error {
	if reason == "" {
		return ErrDenied
	}
	return fmt.Errorf("%w: %s", ErrDenied, reason)
}
