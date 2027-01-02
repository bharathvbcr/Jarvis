//go:build cgo && (linux || darwin)

package safety

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestSessionLifecycleAndHeldModifiers(t *testing.T) {
	t.Cleanup(func() { _ = Close() })
	ctx := context.Background()

	sess, err := OpenSession(ctx, SessionConfig{
		Platform: PlatformMac,
		Mode:     ModeConfirm,
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if sess.ID() == 0 {
		t.Fatal("OpenSession returned zero ID")
	}

	// Hold cmd -> check allowed -> NoteRan retains held cmd inside Rust.
	holdCmd := Action{Kind: "hold", Key: "cmd"}
	dec, err := sess.RuleCheck(ctx, holdCmd)
	if err != nil {
		t.Fatalf("RuleCheck(hold cmd): %v", err)
	}
	if dec.Verdict != VerdictAllow {
		t.Fatalf("RuleCheck(hold cmd) = %+v, want allow", dec)
	}
	held, err := sess.NoteRan(ctx, holdCmd)
	if err != nil {
		t.Fatalf("NoteRan(hold cmd): %v", err)
	}
	if len(held) != 1 || held[0] != "cmd" {
		t.Fatalf("held = %v, want [cmd]", held)
	}

	// Typing "q" while cmd is held must return confirm.
	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "q"})
	if err != nil {
		t.Fatalf("RuleCheck(type q): %v", err)
	}
	if dec.Verdict != VerdictConfirm {
		t.Fatalf("RuleCheck(type q while cmd held) = %+v, want confirm", dec)
	}

	// Backslash-newline shell bypass and Jarvis self-invocation must deny.
	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "su\\\ndo rm -rf /"})
	if err != nil {
		t.Fatalf("RuleCheck(continuation): %v", err)
	}
	if dec.Verdict != VerdictDeny {
		t.Fatalf("RuleCheck(continuation) = %+v, want deny", dec)
	}

	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "jarvis run --yolo"})
	if err != nil {
		t.Fatalf("RuleCheck(self-invocation): %v", err)
	}
	if dec.Verdict != VerdictDeny {
		t.Fatalf("RuleCheck(self-invocation) = %+v, want deny", dec)
	}

	// Windows Defender tampering returns confirm.
	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "sc stop WinDefend"})
	if err != nil {
		t.Fatalf("RuleCheck(WinDefend): %v", err)
	}
	if dec.Verdict != VerdictConfirm {
		t.Fatalf("RuleCheck(WinDefend) = %+v, want confirm", dec)
	}

	// Release cmd -> typing "q" is allowed again.
	held, err = sess.NoteRan(ctx, Action{Kind: "release", Key: "cmd"})
	if err != nil {
		t.Fatalf("NoteRan(release cmd): %v", err)
	}
	if len(held) != 0 {
		t.Fatalf("held after release = %v, want empty", held)
	}
	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "q"})
	if err != nil {
		t.Fatalf("RuleCheck(type q after release): %v", err)
	}
	if dec.Verdict != VerdictAllow {
		t.Fatalf("RuleCheck(type q after release) = %+v, want allow", dec)
	}

	// Close session and verify idempotent close + fail-closed after close.
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	dec, err = sess.RuleCheck(ctx, Action{Kind: "type", Text: "hello"})
	if !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("RuleCheck after Close err = %v, want ErrSessionClosed", err)
	}
	if dec.Verdict != VerdictDeny {
		t.Fatalf("RuleCheck after Close verdict = %q, want deny", dec.Verdict)
	}

	// Forged/unknown session ID must fail closed on the Rust side as well.
	bogus := &Session{id: 999999999}
	dec, err = bogus.RuleCheck(ctx, Action{Kind: "type", Text: "hello"})
	if err == nil {
		t.Fatal("RuleCheck on unknown session ID unexpectedly succeeded")
	}
	if dec.Verdict != VerdictDeny {
		t.Fatalf("RuleCheck on unknown session ID verdict = %q, want deny", dec.Verdict)
	}
}

func TestConcurrentSessionsIsolateHeldModifiers(t *testing.T) {
	t.Cleanup(func() { _ = Close() })
	ctx := context.Background()

	s1, err := OpenSession(ctx, SessionConfig{Platform: PlatformMac, Mode: ModeConfirm})
	if err != nil {
		t.Fatalf("OpenSession s1: %v", err)
	}
	defer func() { _ = s1.Close(ctx) }()

	s2, err := OpenSession(ctx, SessionConfig{Platform: PlatformMac, Mode: ModeConfirm})
	if err != nil {
		t.Fatalf("OpenSession s2: %v", err)
	}
	defer func() { _ = s2.Close(ctx) }()

	if _, err := s1.NoteRan(ctx, Action{Kind: "hold", Key: "cmd"}); err != nil {
		t.Fatalf("s1.NoteRan(hold cmd): %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			dec, err := s1.RuleCheck(ctx, Action{Kind: "type", Text: "q"})
			if err != nil {
				errCh <- err
				return
			}
			if dec.Verdict != VerdictConfirm {
				errCh <- errors.New("s1 lost held cmd modifier")
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			dec, err := s2.RuleCheck(ctx, Action{Kind: "type", Text: "q"})
			if err != nil {
				errCh <- err
				return
			}
			if dec.Verdict != VerdictAllow {
				errCh <- errors.New("s2 leaked held cmd modifier from s1")
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
