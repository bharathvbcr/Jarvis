//go:build !cgo || (!linux && !darwin)

package safety

import "context"

// Linked reports whether the jarvis.safety Rust engine is linked into this
// build.
func Linked() bool { return false }

// Close is a no-op when the engine is not linked.
func Close() error { return nil }

// DenyScan fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func DenyScan(_ context.Context, _ string) (DenyDecision, error) {
	return DenyDecision{Denied: true, Reason: ErrNotLinked.Error()}, ErrNotLinked
}

// CheckText fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func CheckText(_ context.Context, _ string) error {
	return ErrNotLinked
}

// TypeChunks fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func TypeChunks(_ context.Context, _ string, _ int) ([]string, error) {
	return nil, ErrNotLinked
}

// PrivacyPlan fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func PrivacyPlan(_ context.Context, _ PrivacyPlanRequest) (PrivacyPlanResponse, error) {
	return PrivacyPlanResponse{}, ErrNotLinked
}

// MaskFrame fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func MaskFrame(_ context.Context, _ MaskFrameRequest) ([]byte, error) {
	return nil, ErrNotLinked
}

// ReadbackCrop fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func ReadbackCrop(_ context.Context, _ ReadbackCropRequest) (ReadbackCropResponse, error) {
	return ReadbackCropResponse{}, ErrNotLinked
}

// SelfTest returns ErrNotLinked when CGO_ENABLED=0 omits the engine.
func SelfTest(_ context.Context) error {
	return ErrNotLinked
}

// OpenSession fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func OpenSession(_ context.Context, _ SessionConfig) (*Session, error) {
	return nil, ErrNotLinked
}

// RuleCheck fails closed with VerdictDeny and ErrNotLinked when CGO_ENABLED=0 omits the engine.
func (*Session) RuleCheck(_ context.Context, _ Action) (RuleDecision, error) {
	return RuleDecision{Verdict: VerdictDeny, Reason: ErrNotLinked.Error()}, ErrNotLinked
}

// NoteRan fails closed with ErrNotLinked when CGO_ENABLED=0 omits the engine.
func (*Session) NoteRan(_ context.Context, _ Action) ([]string, error) {
	return nil, ErrNotLinked
}

// Close returns ErrNotLinked when CGO_ENABLED=0 omits the engine.
func (*Session) Close(_ context.Context) error {
	return ErrNotLinked
}
