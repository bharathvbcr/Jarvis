package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func newBankSessionTestApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_OWNED_BANK_FIXTURE", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{
		Root:   t.TempDir(),
		Broker: exe,
		Bank:   exe,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	return a
}

func TestOpenBankSessionAttachFailureDiscardsBrokerAndReportsAdmission(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_ATTACH_FAIL", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_ATTACH_DELAY_MS", "100")
	t.Setenv("JARVIS_OWNED_BANK_EXIT_FAST", "1")
	argsLog := filepath.Join(t.TempDir(), "bank-args")
	t.Setenv("JARVIS_OWNED_BANK_ARGS_LOG", argsLog)
	a := newBankSessionTestApp(t)

	var admissionCalled bool
	var gotAdmission computer.AttachmentReadiness
	bs, err := a.openBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-attach-fail",
		Tenant:        "north",
		BankDirName:   "drift-run-attach-fail",
		ExtraArgs:     []string{"--fault", "slow", "--variant", "alt"},
		ExpectedTitle: "Diagnostic bank",
		OnAdmission: func(ad computer.AttachmentReadiness) {
			admissionCalled = true
			gotAdmission = ad
		},
	})
	if bs != nil {
		t.Fatalf("expected nil bankSession on attach failure, got %+v", bs)
	}
	if err == nil {
		t.Fatal("expected attach failure error")
	}
	if !admissionCalled {
		t.Fatal("OnAdmission was not invoked on attach failure")
	}
	if gotAdmission.Attempts < 1 {
		t.Fatalf("expected at least 1 admission attempt, got %+v", gotAdmission)
	}
	// Because bank.admissionError must run before bank.stop(), a bank that
	// exited prematurely before attach enriches the returned error.
	if !strings.Contains(err.Error(), "bank exited before attachment") {
		t.Fatalf("expected admissionError enrichment before bank.stop(), got: %v", err)
	}
	a.mu.Lock()
	clientAfter := a.client
	a.mu.Unlock()
	if clientAfter != nil {
		t.Fatal("broker client was not discarded after attach failure")
	}
	// Verify bank directory name and extra args were forwarded to startOwnedBank.
	rawArgs, readErr := os.ReadFile(argsLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	argsText := string(rawArgs)
	for _, want := range []string{"--tenant\nnorth\n", filepath.Join(".local", "bank", "drift-run-attach-fail", "state.json"), "--fault\nslow\n", "--variant\nalt\n"} {
		if !strings.Contains(argsText, want) {
			t.Fatalf("bank args missing %q:\n%s", want, argsText)
		}
	}
}

func TestOpenBankSessionTitleMismatchDetachesAndReturnsCallerError(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", logPath)
	a := newBankSessionTestApp(t)

	sentinel := errors.New("custom mismatch sentinel")
	var gotActualTitle string
	bs, err := a.openBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-mismatch",
		Tenant:        "north",
		BankDirName:   "run-mismatch",
		ExpectedTitle: "Different Expected Window",
		MismatchError: func(actual string) error {
			gotActualTitle = actual
			return sentinel
		},
	})
	if bs != nil {
		t.Fatalf("expected nil bankSession on title mismatch, got %+v", bs)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("mismatch error = %v; want %v", err, sentinel)
	}
	if gotActualTitle != "Diagnostic bank" {
		t.Fatalf("MismatchError received actual title %q; want %q", gotActualTitle, "Diagnostic bank")
	}
	ops, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ops), "attach\ndetach\n") {
		t.Fatalf("expected attach followed by detach on title mismatch, got:\n%s", ops)
	}
}

func TestBankSessionCloseDetachesBeforeStoppingOwnedBank(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", logPath)
	t.Setenv("JARVIS_DIAGNOSTIC_DETACH_DELAY_MS", "80")
	a := newBankSessionTestApp(t)

	bs, err := a.openBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-order",
		Tenant:        "north",
		BankDirName:   "run-order",
		ExpectedTitle: "Diagnostic bank",
	})
	if err != nil {
		t.Fatal(err)
	}
	if bs.bank == nil || bs.bank.done == nil {
		t.Fatal("expected owned bank to be started for PID=0")
	}

	var failure error
	closeDone := make(chan struct{})
	go func() {
		bs.close(&failure, nil)
		close(closeDone)
	}()

	// Wait until the broker has received the detach request (it sleeps 80ms
	// before replying). The owned bank must still be alive while detach is in
	// flight.
	deadline := time.After(2 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "detach\n") {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for detach request")
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case <-bs.bank.done:
		t.Fatal("owned bank was stopped before detach completed")
	default:
	}

	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("bankSession.close did not finish")
	}
	if failure != nil {
		t.Fatalf("unexpected close error: %v", failure)
	}
	select {
	case <-bs.bank.done:
	default:
		t.Fatal("owned bank was still running after close returned")
	}
}

func TestBankSessionCloseResolvesLatestEpochAndFallsBack(t *testing.T) {
	epochLog := filepath.Join(t.TempDir(), "epochs")
	t.Setenv("JARVIS_DIAGNOSTIC_DETACH_EPOCH_LOG", epochLog)
	a := newBankSessionTestApp(t)

	// Case 1: resolver returns a session with updated epoch (7).
	bs1, err := a.openBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-epoch-resolved",
		Tenant:        "north",
		PID:           1,
		ExpectedTitle: "Diagnostic bank",
	})
	if err != nil {
		t.Fatal(err)
	}
	var failure1 error
	bs1.close(&failure1, func() computer.Session {
		s := bs1.session
		s.Epoch = 7
		return s
	})
	if failure1 != nil {
		t.Fatalf("unexpected close error (resolved): %v", failure1)
	}

	// Case 2: resolver returns empty session (ID == ""); falls back to initial session (epoch 1).
	bs2, err := a.openBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-epoch-fallback",
		Tenant:        "north",
		PID:           1,
		ExpectedTitle: "Diagnostic bank",
	})
	if err != nil {
		t.Fatal(err)
	}
	var failure2 error
	bs2.close(&failure2, func() computer.Session {
		return computer.Session{}
	})
	if failure2 != nil {
		t.Fatalf("unexpected close error (fallback): %v", failure2)
	}

	raw, err := os.ReadFile(epochLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "7\n1\n" {
		t.Fatalf("detach epochs = %q; want %q", string(raw), "7\n1\n")
	}
}

func TestBankSessionCloseErrorSemantics(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_DETACH_FAIL", "1")
	a := newBankSessionTestApp(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	newFailingOwnedBank := func(t *testing.T) *ownedBank {
		t.Helper()
		b, err := startOwnedBank(context.Background(), exe, "bank-fixture")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if b.cmd != nil && b.cmd.Process != nil {
				_ = b.cmd.Process.Kill()
			}
			select {
			case <-b.done:
			case <-time.After(2 * time.Second):
			}
		})
		// Orphan wrapper without exit signal makes stop() kill the process and
		// return an error ("owned bank has no exit signal").
		return &ownedBank{cmd: b.cmd}
	}

	t.Run("propagate detach when failure is nil and join stop error", func(t *testing.T) {
		bs, err := a.openBankSession(context.Background(), bankSessionOptions{
			RunID:         "run-err-nil",
			Tenant:        "north",
			PID:           1,
			ExpectedTitle: "Diagnostic bank",
		})
		if err != nil {
			t.Fatal(err)
		}
		bs.bank = newFailingOwnedBank(t)

		var failure error
		bs.close(&failure, nil)
		if failure == nil {
			t.Fatal("expected detach and stop errors")
		}
		if !strings.Contains(failure.Error(), "fixture detach failure") {
			t.Fatalf("missing detach error: %v", failure)
		}
		if !strings.Contains(failure.Error(), "owned bank has no exit signal") {
			t.Fatalf("missing stop error: %v", failure)
		}
	})

	t.Run("preserve existing failure on detach error and still join stop error", func(t *testing.T) {
		bs, err := a.openBankSession(context.Background(), bankSessionOptions{
			RunID:         "run-err-existing",
			Tenant:        "north",
			PID:           1,
			ExpectedTitle: "Diagnostic bank",
		})
		if err != nil {
			t.Fatal(err)
		}
		bs.bank = newFailingOwnedBank(t)

		primary := errors.New("primary workflow error")
		failure := primary
		bs.close(&failure, nil)
		if !errors.Is(failure, primary) {
			t.Fatalf("lost primary error: %v", failure)
		}
		if strings.Contains(failure.Error(), "fixture detach failure") {
			t.Fatalf("detach error should not overwrite or join when failure is non-nil: %v", failure)
		}
		if !strings.Contains(failure.Error(), "owned bank has no exit signal") {
			t.Fatalf("stop error was not joined into existing failure: %v", failure)
		}
	})

	t.Run("ignoreCleanupErrors suppresses detach and stop errors", func(t *testing.T) {
		bs, err := a.openBankSession(context.Background(), bankSessionOptions{
			RunID:               "run-err-ignored",
			Tenant:              "north",
			PID:                 1,
			ExpectedTitle:       "Diagnostic bank",
			IgnoreCleanupErrors: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		bs.bank = newFailingOwnedBank(t)

		var failure error
		bs.close(&failure, nil)
		if failure != nil {
			t.Fatalf("expected cleanup errors to be ignored, got: %v", failure)
		}
	})
}
