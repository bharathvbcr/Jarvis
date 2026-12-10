package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type detachRecord struct {
	Epoch    uint64 `json:"epoch"`
	PID      uint32 `json:"pid"`
	PIDAlive bool   `json:"pid_alive"`
}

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

func readDetachRecord(t *testing.T, path string) detachRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read detach record: %v", err)
	}
	var rec detachRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal detach record: %v", err)
	}
	return rec
}

func assertProcessGone(t *testing.T, pid uint32) {
	t.Helper()
	if pid == 0 {
		t.Fatal("expected non-zero owned bank pid")
	}
	if err := syscall.Kill(int(pid), 0); err == nil {
		t.Fatalf("owned bank process %d is still alive after withBankSession returned", pid)
	}
}

func TestWithBankSessionTeardownOrderOnNormalReturnErrorAndTitleMismatch(t *testing.T) {
	cases := []struct {
		name          string
		expectedTitle string
		fnErr         error
		wantErrSubstr string
		wantFnCalled  bool
	}{
		{
			name:          "normal return",
			expectedTitle: "Diagnostic bank",
			fnErr:         nil,
			wantFnCalled:  true,
		},
		{
			name:          "callback error",
			expectedTitle: "Diagnostic bank",
			fnErr:         errors.New("callback boom"),
			wantErrSubstr: "callback boom",
			wantFnCalled:  true,
		},
		{
			name:          "title mismatch",
			expectedTitle: "Different window title",
			fnErr:         nil,
			wantErrSubstr: `mismatch: "Diagnostic bank"`,
			wantFnCalled:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detachPath := filepath.Join(t.TempDir(), "detach.json")
			t.Setenv("JARVIS_DIAGNOSTIC_DETACH_RECORD", detachPath)
			a := newBankSessionTestApp(t)
			bankDir := filepath.Join(a.cfg.Root, ".local", "bank", "session-test")

			admissionCalled := false
			fnCalled := false
			err := a.withBankSession(context.Background(), bankSessionOptions{
				RunID:         "run-teardown",
				PID:           0,
				BankDir:       bankDir,
				BankArgs:      []string{"bank-fixture"},
				ExpectedTitle: tc.expectedTitle,
				MismatchError: func(actual string) error {
					return errors.New(`mismatch: "` + actual + `"`)
				},
				OnAdmission: func(admission computer.AttachmentReadiness) {
					admissionCalled = true
					if admission.Attempts != 1 {
						t.Errorf("admission attempts = %d, want 1", admission.Attempts)
					}
				},
			}, func(_ *computer.Client, session computer.Session) error {
				fnCalled = true
				if session.ID == "" {
					t.Error("expected attached session ID")
				}
				return tc.fnErr
			})

			if tc.wantErrSubstr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErrSubstr)
			}
			if !admissionCalled {
				t.Fatal("OnAdmission was not invoked")
			}
			if fnCalled != tc.wantFnCalled {
				t.Fatalf("fnCalled = %v, want %v", fnCalled, tc.wantFnCalled)
			}

			info, statErr := os.Stat(bankDir)
			if statErr != nil {
				t.Fatalf("bank dir not created: %v", statErr)
			}
			if perm := info.Mode().Perm(); perm != 0700 {
				t.Fatalf("bank dir perm = %o, want 0700", perm)
			}

			rec := readDetachRecord(t, detachPath)
			if !rec.PIDAlive {
				t.Fatalf("bank process %d was already stopped before detach ran", rec.PID)
			}
			assertProcessGone(t, rec.PID)
		})
	}
}

func TestWithBankSessionAdmissionFailureDiscardsBrokerAndReportsEarlyExit(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_FAIL_ATTACH", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_ATTACH_DELAY_MS", "50")
	a := newBankSessionTestApp(t)
	bankDir := filepath.Join(a.cfg.Root, ".local", "bank", "admission-fail")

	admissionCalled := false
	fnCalled := false
	err := a.withBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-admit-fail",
		PID:           0,
		BankDir:       bankDir,
		BankArgs:      []string{"bank-fixture-exit"},
		ExpectedTitle: "Diagnostic bank",
		OnAdmission: func(admission computer.AttachmentReadiness) {
			admissionCalled = true
			if admission.Attempts < 1 {
				t.Errorf("expected at least 1 admission attempt, got %+v", admission)
			}
		},
	}, func(*computer.Client, computer.Session) error {
		fnCalled = true
		return nil
	})

	if err == nil {
		t.Fatal("expected admission error, got nil")
	}
	if !strings.Contains(err.Error(), "forced attach failure") {
		t.Fatalf("missing attach failure in error: %v", err)
	}
	if !strings.Contains(err.Error(), "bank exited before attachment") {
		t.Fatalf("missing bank.admissionError detail: %v", err)
	}
	if !admissionCalled {
		t.Fatal("OnAdmission must be called even when attachment fails")
	}
	if fnCalled {
		t.Fatal("callback must not run when attachment fails")
	}

	a.mu.Lock()
	clientAfter := a.client
	a.mu.Unlock()
	if clientAfter != nil {
		t.Fatal("discardBroker did not clear a.client after admission failure")
	}
}

func TestWithBankSessionDetachUsesResolvedEpoch(t *testing.T) {
	detachPath := filepath.Join(t.TempDir(), "detach.json")
	t.Setenv("JARVIS_DIAGNOSTIC_DETACH_RECORD", detachPath)
	a := newBankSessionTestApp(t)

	err := a.withBankSession(context.Background(), bankSessionOptions{
		RunID:         "run-epoch",
		PID:           1,
		ExpectedTitle: "Diagnostic bank",
		DetachSession: func(attached computer.Session) computer.Session {
			attached.Epoch = 42
			return attached
		},
	}, func(*computer.Client, computer.Session) error {
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rec := readDetachRecord(t, detachPath)
	if rec.Epoch != 42 {
		t.Fatalf("detach epoch = %d, want 42", rec.Epoch)
	}
}

func TestWithBankSessionCleanupErrorPolicies(t *testing.T) {
	t.Run("propagate detach error when callback succeeds", func(t *testing.T) {
		t.Setenv("JARVIS_DIAGNOSTIC_FAIL_DETACH", "1")
		a := newBankSessionTestApp(t)

		err := a.withBankSession(context.Background(), bankSessionOptions{
			RunID:               "run-detach-err",
			PID:                 1,
			ExpectedTitle:       "Diagnostic bank",
			IgnoreCleanupErrors: false,
		}, func(*computer.Client, computer.Session) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "forced detach failure") {
			t.Fatalf("error = %v, want forced detach failure", err)
		}
	})

	t.Run("preserve callback error over detach error", func(t *testing.T) {
		t.Setenv("JARVIS_DIAGNOSTIC_FAIL_DETACH", "1")
		a := newBankSessionTestApp(t)
		fnErr := errors.New("primary workflow failure")

		err := a.withBankSession(context.Background(), bankSessionOptions{
			RunID:               "run-fn-err",
			PID:                 1,
			ExpectedTitle:       "Diagnostic bank",
			IgnoreCleanupErrors: false,
		}, func(*computer.Client, computer.Session) error {
			return fnErr
		})
		if !errors.Is(err, fnErr) {
			t.Fatalf("error = %v, want %v", err, fnErr)
		}
		if strings.Contains(err.Error(), "forced detach failure") {
			t.Fatalf("detach error should not overwrite or join onto non-nil callback error: %v", err)
		}
	})

	t.Run("suppress detach error when IgnoreCleanupErrors is true", func(t *testing.T) {
		t.Setenv("JARVIS_DIAGNOSTIC_FAIL_DETACH", "1")
		a := newBankSessionTestApp(t)

		err := a.withBankSession(context.Background(), bankSessionOptions{
			RunID:               "run-ignore-cleanup",
			PID:                 1,
			ExpectedTitle:       "Diagnostic bank",
			IgnoreCleanupErrors: true,
		}, func(*computer.Client, computer.Session) error {
			return nil
		})
		if err != nil {
			t.Fatalf("expected nil error when IgnoreCleanupErrors is true, got %v", err)
		}
	})
}
