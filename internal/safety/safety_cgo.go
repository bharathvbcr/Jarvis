//go:build cgo && (linux || darwin)

package safety

/*
#cgo noescape jarvis_safety_gusset_init
#cgo nocallback jarvis_safety_gusset_init
int jarvis_safety_gusset_init(void);
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bharathvbcr/gusset"
)

var (
	handleMu   sync.Mutex
	registered bool
	shared     *gusset.Handle
)

// Linked reports whether the jarvis.safety Rust engine is linked into this
// build.
func Linked() bool { return true }

func ensureRegisteredLocked() error {
	if registered {
		return nil
	}
	if rc := C.jarvis_safety_gusset_init(); rc != 0 {
		return fmt.Errorf("jarvis.safety: failed to register Gusset opcode (rc=%d)", int(rc))
	}
	registered = true
	return nil
}

func getHandle() (*gusset.Handle, error) {
	handleMu.Lock()
	defer handleMu.Unlock()
	if err := ensureRegisteredLocked(); err != nil {
		return nil, err
	}
	if shared != nil {
		return shared, nil
	}
	h, err := gusset.Open(
		gusset.WithOpcode(ComponentOpcode(ComponentNamespace)),
		gusset.WithPoolSize(2),
	)
	if err != nil {
		return nil, fmt.Errorf("jarvis.safety: open gusset handle: %w", err)
	}
	shared = h
	return shared, nil
}

// Close releases the shared Gusset handle held by this package, if open.
func Close() error {
	handleMu.Lock()
	h := shared
	shared = nil
	handleMu.Unlock()
	if h == nil {
		return nil
	}
	return h.Close()
}

const maxInlinePayload = 4096

func call(ctx context.Context, req requestEnvelope) (responseEnvelope, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return responseEnvelope{}, fmt.Errorf("jarvis.safety: marshal request: %w", err)
	}
	h, err := getHandle()
	if err != nil {
		return responseEnvelope{}, err
	}
	var raw []byte
	if len(payload) <= maxInlinePayload {
		raw, err = h.Call(ctx, payload)
		if err != nil {
			return responseEnvelope{}, fmt.Errorf("jarvis.safety: gusset call: %w", err)
		}
	} else {
		inBuf, err := h.NewBuffer(len(payload))
		if err != nil {
			return responseEnvelope{}, fmt.Errorf("jarvis.safety: alloc input buffer: %w", err)
		}
		defer func() { _ = inBuf.Free() }()
		copy(inBuf.Bytes(), payload)
		outBuf, err := h.CallBuffer(ctx, inBuf)
		if err != nil {
			return responseEnvelope{}, fmt.Errorf("jarvis.safety: gusset call buffer: %w", err)
		}
		defer func() { _ = outBuf.Free() }()
		raw = outBuf.Bytes()
	}
	var resp responseEnvelope
	if err := json.Unmarshal(raw, &resp); err != nil {
		return responseEnvelope{}, fmt.Errorf("jarvis.safety: unmarshal response: %w", err)
	}
	return resp, nil
}

// DenyScan evaluates text against jarvis-safety's fail-closed shell and
// Windows/PowerShell hard-deny scanner.
func DenyScan(ctx context.Context, text string) (DenyDecision, error) {
	resp, err := call(ctx, requestEnvelope{
		Op:   "deny_scan",
		Text: &text,
	})
	if err != nil {
		return DenyDecision{Denied: true, Reason: err.Error()}, err
	}
	if resp.Kind != "deny_scan" || resp.Denied == nil {
		return DenyDecision{Denied: true, Reason: "unexpected response"}, fmt.Errorf("jarvis.safety: response kind %q carries no deny decision", resp.Kind)
	}
	return DenyDecision{
		Denied: *resp.Denied,
		Reason: resp.Reason,
	}, nil
}

// CheckText runs DenyScan and returns ErrDenied (wrapping the reason) when the
// text is denied or any engine error occurs (fail-closed).
func CheckText(ctx context.Context, text string) error {
	dec, err := DenyScan(ctx, text)
	if err != nil {
		return err
	}
	if dec.Denied {
		return formatDenyError(dec.Reason)
	}
	return nil
}

// TypeChunks splits text into grapheme-safe chunks bounded by limit UTF-16
// code units (defaults to DefaultTypeChunk when limit <= 0).
func TypeChunks(ctx context.Context, text string, limit int) ([]string, error) {
	req := requestEnvelope{
		Op:   "type_chunks",
		Text: &text,
	}
	if limit > 0 {
		req.Limit = &limit
	}
	resp, err := call(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Kind != "type_chunks" {
		return nil, fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	return resp.Chunks, nil
}

// PrivacyPlan computes the capture plan and final union of pre-grab vaults,
// post-grab vaults, and focused/unfocused web password fields.
func PrivacyPlan(ctx context.Context, req PrivacyPlanRequest) (PrivacyPlanResponse, error) {
	hide := req.HidePasswordManagers
	scope := req.Scope
	bounds := req.DisplayBounds
	resp, err := call(ctx, requestEnvelope{
		Op:                   "privacy_plan",
		Scope:                &scope,
		DisplayBounds:        &bounds,
		WindowsBefore:        req.WindowsBefore,
		WindowsAfter:         req.WindowsAfter,
		AxNodes:              req.AxNodes,
		HidePasswordManagers: &hide,
	})
	if err != nil {
		return PrivacyPlanResponse{}, err
	}
	if resp.Kind != "privacy_plan" || resp.Plan == nil {
		return PrivacyPlanResponse{}, fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	return PrivacyPlanResponse{
		Plan:      *resp.Plan,
		HideRects: resp.HideRects,
	}, nil
}

// MaskFrame blacks out hide rectangles on raw packed RGB/RGBA/BGRA pixel bytes
// before image encoding.
func MaskFrame(ctx context.Context, req MaskFrameRequest) ([]byte, error) {
	region := req.Region
	hide := req.Hide
	if hide == nil {
		hide = [][4]float64{}
	}
	var keep *[][4]float64
	if req.Keep != nil {
		keep = &req.Keep
	}
	resp, err := call(ctx, requestEnvelope{
		Op:       "mask_frame",
		Width:    req.Width,
		Height:   req.Height,
		Channels: req.Channels,
		Region:   &region,
		Hide:     &hide,
		Keep:     keep,
		Pixels:   req.Pixels,
	})
	if err != nil {
		return nil, err
	}
	if resp.Kind != "mask_frame" {
		return nil, fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	if len(resp.Pixels) != len(req.Pixels) {
		return nil, fmt.Errorf("jarvis.safety: masked frame has %d bytes, want %d", len(resp.Pixels), len(req.Pixels))
	}
	return []byte(resp.Pixels), nil
}

// ReadbackCrop unpacks a padded BGRA staging texture and crops a subregion,
// returning a typed error rather than panicking on short buffers or bad bounds.
func ReadbackCrop(ctx context.Context, req ReadbackCropRequest) (ReadbackCropResponse, error) {
	origin := req.Origin
	region := req.Region
	resp, err := call(ctx, requestEnvelope{
		Op:       "readback_crop",
		Width:    req.Width,
		Height:   req.Height,
		RowPitch: req.RowPitch,
		Origin:   &origin,
		Region:   &region,
		Src:      req.Src,
	})
	if err != nil {
		return ReadbackCropResponse{}, err
	}
	if resp.Kind != "readback_crop" {
		return ReadbackCropResponse{}, fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	return ReadbackCropResponse{
		Width:  resp.Width,
		Height: resp.Height,
		Data:   resp.Data,
	}, nil
}

// OpenSession creates a stateful safety session inside the jarvis-safety Rust
// crate for the given platform and mode.
func OpenSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	resp, err := call(ctx, requestEnvelope{
		Op:       "session_open",
		Platform: cfg.Platform,
		Mode:     cfg.Mode,
	})
	if err != nil {
		return nil, err
	}
	if resp.Kind != "session_open" || resp.SessionID == 0 {
		return nil, fmt.Errorf("jarvis.safety: unexpected session_open response (kind=%q, id=%d)", resp.Kind, resp.SessionID)
	}
	return &Session{id: resp.SessionID}, nil
}

// RuleCheck evaluates action against this session's Rules inside Rust without
// mutating held-modifier state. Fails closed with VerdictDeny on any error or
// if the session is closed.
func (s *Session) RuleCheck(ctx context.Context, action Action) (RuleDecision, error) {
	if s == nil {
		return RuleDecision{Verdict: VerdictDeny, Reason: ErrSessionClosed.Error()}, ErrSessionClosed
	}
	s.mu.Lock()
	closed := s.closed
	id := s.id
	s.mu.Unlock()
	if closed || id == 0 {
		return RuleDecision{Verdict: VerdictDeny, Reason: ErrSessionClosed.Error()}, ErrSessionClosed
	}
	resp, err := call(ctx, requestEnvelope{
		Op:        "session_rule_check",
		SessionID: &id,
		Action:    &action,
	})
	if err != nil {
		return RuleDecision{Verdict: VerdictDeny, Reason: err.Error()}, err
	}
	if resp.Kind != "session_rule_check" || resp.Decision == nil {
		err := fmt.Errorf("jarvis.safety: response kind %q carries no rule decision", resp.Kind)
		return RuleDecision{Verdict: VerdictDeny, Reason: err.Error()}, err
	}
	return *resp.Decision, nil
}

// NoteRan records that an allowed action executed so Rust updates the session's
// held-modifier set, returning the updated sorted held keys.
func (s *Session) NoteRan(ctx context.Context, action Action) ([]string, error) {
	if s == nil {
		return nil, ErrSessionClosed
	}
	s.mu.Lock()
	closed := s.closed
	id := s.id
	s.mu.Unlock()
	if closed || id == 0 {
		return nil, ErrSessionClosed
	}
	resp, err := call(ctx, requestEnvelope{
		Op:        "session_note_ran",
		SessionID: &id,
		Action:    &action,
	})
	if err != nil {
		return nil, err
	}
	if resp.Kind != "session_note_ran" {
		return nil, fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	return resp.Held, nil
}

// Close releases the stateful session inside Rust. Subsequent calls to Close
// are no-ops; subsequent calls to RuleCheck fail closed with ErrSessionClosed.
func (s *Session) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	id := s.id
	s.mu.Unlock()
	if id == 0 {
		return nil
	}
	resp, err := call(ctx, requestEnvelope{
		Op:        "session_close",
		SessionID: &id,
	})
	if err != nil {
		return err
	}
	if resp.Kind != "session_close" {
		return fmt.Errorf("jarvis.safety: unexpected response kind %q", resp.Kind)
	}
	return nil
}

// SelfTest exercises the jarvis.safety Gusset component opcode end-to-end:
// fail-closed deny scanning, grapheme chunking, pre-encode privacy planning
// and pixel blackout, and non-panicking readback error handling.
func SelfTest(ctx context.Context) error {
	defer func() { _ = Close() }()

	// 1. Fail-closed shell deny scanner: destructive command denied, benign allowed.
	dec, err := DenyScan(ctx, "rm -rf /")
	if err != nil {
		return fmt.Errorf("deny_scan destructive: %w", err)
	}
	if !dec.Denied {
		return errors.New("deny_scan failed to deny 'rm -rf /'")
	}
	dec, err = DenyScan(ctx, "echo hello world")
	if err != nil {
		return fmt.Errorf("deny_scan benign: %w", err)
	}
	if dec.Denied {
		return fmt.Errorf("deny_scan unexpectedly denied benign text: %s", dec.Reason)
	}

	// 2. Grapheme-safe UTF-16 chunking keeps ZWJ emoji and flag pairs intact.
	sample := "e\u0301👨\u200d👩\u200d👧\u200d👦🇺🇸"
	chunks, err := TypeChunks(ctx, sample, DefaultTypeChunk)
	if err != nil {
		return fmt.Errorf("type_chunks: %w", err)
	}
	if strings.Join(chunks, "") != sample || len(chunks) != 1 {
		return fmt.Errorf("type_chunks split grapheme clusters: got %q", chunks)
	}

	// 3. Privacy planner masks password managers + unfocused web password fields.
	planResp, err := PrivacyPlan(ctx, PrivacyPlanRequest{
		Scope:         CaptureScope{Mode: "full_screen", Display: 0},
		DisplayBounds: [4]float64{0, 0, 100, 100},
		WindowsBefore: []WindowInfo{
			{
				Owner:    TargetBinding{PID: 42, StartTime: 1000},
				Exe:      "1Password",
				Title:    "1Password",
				Rect:     [4]float64{10, 10, 20, 20},
				OnScreen: true,
				Opaque:   true,
			},
		},
		AxNodes: []AxNode{
			{
				Role:    "AXTextField",
				Secure:  true,
				Focused: false,
				Rect:    [4]float64{50, 50, 10, 10},
			},
		},
		HidePasswordManagers: true,
	})
	if err != nil {
		return fmt.Errorf("privacy_plan: %w", err)
	}
	if len(planResp.HideRects) < 2 {
		return fmt.Errorf("privacy_plan expected >= 2 hide rects, got %d", len(planResp.HideRects))
	}

	// 4. Pixel blackout zeroes RGB and preserves alpha=255.
	pixels := make([]byte, 4*4*4)
	for i := range pixels {
		pixels[i] = 200
	}
	masked, err := MaskFrame(ctx, MaskFrameRequest{
		Width:    4,
		Height:   4,
		Channels: 4,
		Region:   [4]float64{0, 0, 4, 4},
		Hide:     [][4]float64{{0, 0, 2, 2}},
		Pixels:   ByteArray(pixels),
	})
	if err != nil {
		return fmt.Errorf("mask_frame: %w", err)
	}
	if masked[0] != 0 || masked[1] != 0 || masked[2] != 0 || masked[3] != 255 {
		return fmt.Errorf("mask_frame pixel (0,0) = %v, want [0 0 0 255]", masked[:4])
	}

	// 5. Short staging readback returns a structured error, never panics.
	_, err = ReadbackCrop(ctx, ReadbackCropRequest{
		Width:    4,
		Height:   4,
		RowPitch: 16,
		Origin:   [2]float64{0, 0},
		Region:   [4]float64{0, 0, 2, 2},
		Src:      ByteArray{1, 2, 3},
	})
	if err == nil {
		return errors.New("readback_crop unexpectedly accepted truncated staging buffer")
	}
	return nil
}
