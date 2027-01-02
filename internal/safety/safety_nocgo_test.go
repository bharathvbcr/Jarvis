//go:build !cgo || (!linux && !darwin)

package safety

import (
	"context"
	"errors"
	"testing"
)

func TestSessionFailsClosedWhenNotLinked(t *testing.T) {
	ctx := context.Background()
	if Linked() {
		t.Fatal("Linked() = true in nocgo build")
	}

	sess, err := OpenSession(ctx, SessionConfig{
		Platform: PlatformMac,
		Mode:     ModeConfirm,
	})
	if !errors.Is(err, ErrNotLinked) {
		t.Fatalf("OpenSession err = %v, want ErrNotLinked", err)
	}
	if sess != nil {
		t.Fatalf("OpenSession returned non-nil session: %+v", sess)
	}

	var zero Session
	dec, err := zero.RuleCheck(ctx, Action{Kind: "type", Text: "echo hello"})
	if !errors.Is(err, ErrNotLinked) {
		t.Fatalf("RuleCheck err = %v, want ErrNotLinked", err)
	}
	if dec.Verdict != VerdictDeny {
		t.Fatalf("RuleCheck verdict = %q, want %q (fail-closed)", dec.Verdict, VerdictDeny)
	}

	if _, err := zero.NoteRan(ctx, Action{Kind: "hold", Key: "cmd"}); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("NoteRan err = %v, want ErrNotLinked", err)
	}
	if err := zero.Close(ctx); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("Close err = %v, want ErrNotLinked", err)
	}
}
