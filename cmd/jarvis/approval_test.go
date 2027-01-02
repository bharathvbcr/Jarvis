package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

type fakeTTY struct {
	r      io.Reader
	w      *bytes.Buffer
	closed chan struct{}
}

func newFakeTTY(input string) *fakeTTY {
	return &fakeTTY{r: strings.NewReader(input), w: &bytes.Buffer{}, closed: make(chan struct{})}
}

func (f *fakeTTY) Read(p []byte) (int, error)  { return f.r.Read(p) }
func (f *fakeTTY) Write(p []byte) (int, error) { return f.w.Write(p) }
func (f *fakeTTY) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

type blockingTTY struct {
	w      *bytes.Buffer
	closed chan struct{}
}

func (b *blockingTTY) Read(_ []byte) (int, error) {
	<-b.closed
	return 0, io.ErrClosedPipe
}
func (b *blockingTTY) Write(p []byte) (int, error) { return b.w.Write(p) }
func (b *blockingTTY) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

func TestWireHostApprovalGateHeadlessFailsClosed(t *testing.T) {
	orig := openApprovalTTY
	t.Cleanup(func() { openApprovalTTY = orig })
	openApprovalTTY = func(_ io.Writer) (io.ReadWriteCloser, error) {
		return nil, errors.New("no tty")
	}

	a, err := app.New(context.Background(), app.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	wireHostApprovalGate(a, &bytes.Buffer{})
	if a.HasInteractiveApprovalGate() {
		t.Fatal("headless host must not report an interactive approval gate")
	}
	if err := a.AdmitAgentLive("jarvis.inputs.insert-input", nil, app.AgentModeDefault); err == nil || err.Code != app.ErrAgentRefused {
		t.Fatalf("headless default-mode agent admission = %v, want %s", err, app.ErrAgentRefused)
	}
}

func TestTerminalApprovalGateApproveDenyAndTimeout(t *testing.T) {
	req := app.InsertApprovalRequest{
		Application: "vani",
		Key:         "email",
		Target: app.InsertTarget{
			Tenant:         "vani-browser",
			ExpectedOrigin: "https://apply.vani.local",
			CSSSelector:    "input[name='email']",
		},
	}

	// 1. Approve with "y\n"; prompt contains metadata only.
	approveTTY := newFakeTTY("y\n")
	gate := newTerminalApprovalGate(func() (io.ReadWriteCloser, error) { return approveTTY, nil })
	ok, err := gate(context.Background(), req)
	if err != nil || !ok {
		t.Fatalf("approve gate = (%v, %v), want (true, nil)", ok, err)
	}
	prompt := approveTTY.w.String()
	for _, want := range []string{"application: vani", "key:         email", "tenant:      vani-browser", "origin:      https://apply.vani.local", "selector:    input[name='email']"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}

	// 2. Deny with "n\n" and empty input "\n".
	for _, answer := range []string{"n\n", "\n", "no\n"} {
		denyTTY := newFakeTTY(answer)
		gate := newTerminalApprovalGate(func() (io.ReadWriteCloser, error) { return denyTTY, nil })
		ok, err := gate(context.Background(), req)
		if err != nil || ok {
			t.Fatalf("deny gate (%q) = (%v, %v), want (false, nil)", answer, ok, err)
		}
	}

	// 3. Timeout cancels prompt and fails closed.
	blockTTY := &blockingTTY{w: &bytes.Buffer{}, closed: make(chan struct{})}
	gate = newTerminalApprovalGate(func() (io.ReadWriteCloser, error) { return blockTTY, nil })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ok, err = gate(ctx, req)
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout gate = (%v, %v), want (false, context.DeadlineExceeded)", ok, err)
	}

	// 4. wireHostApprovalGate activates interactive gate when TTY opens.
	orig := openApprovalTTY
	t.Cleanup(func() { openApprovalTTY = orig })
	openApprovalTTY = func(_ io.Writer) (io.ReadWriteCloser, error) {
		return newFakeTTY("yes\n"), nil
	}
	a, err := app.New(context.Background(), app.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	wireHostApprovalGate(a, &bytes.Buffer{})
	if !a.HasInteractiveApprovalGate() {
		t.Fatal("interactive host must report active interactive approval gate")
	}
	if err := a.AdmitAgentLive("jarvis.inputs.insert-input", nil, app.AgentModeDefault); err != nil {
		t.Fatalf("interactive default-mode agent admission = %v, want nil", err)
	}
}
