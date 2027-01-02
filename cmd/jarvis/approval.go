package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

// openApprovalTTY opens an interactive terminal stream for human insert-input
// approval prompts. Tests may replace it to simulate an attached terminal.
var openApprovalTTY = defaultOpenApprovalTTY

func defaultOpenApprovalTTY(stderr io.Writer) (io.ReadWriteCloser, error) {
	f, ok := stderr.(*os.File)
	if !ok || !isTerminal(f) {
		return nil, errors.New("no interactive human approval terminal is attached")
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open approval terminal: %w", err)
	}
	if !isTerminal(tty) {
		_ = tty.Close()
		return nil, errors.New("approval device is not an interactive terminal")
	}
	return tty, nil
}

// wireHostApprovalGate configures the production insert-input approval gate on
// a. When an interactive human terminal is attached, it installs a prompt gate
// that presents only non-secret InsertApprovalRequest metadata. When running
// headless/non-interactively, it installs a fail-closed gate so caller-supplied
// approved booleans are rejected and default-mode agents stay refused.
func wireHostApprovalGate(a *app.App, stderr io.Writer) {
	tty, err := openApprovalTTY(stderr)
	if err != nil {
		a.SetFailClosedInsertApprovalGate(err.Error())
		return
	}
	_ = tty.Close()
	a.SetInsertApprovalGate(newTerminalApprovalGate(func() (io.ReadWriteCloser, error) {
		return openApprovalTTY(stderr)
	}))
}

func formatInsertApprovalPrompt(req app.InsertApprovalRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n[jarvis] Approval required for blind secret injection:\n")
	fmt.Fprintf(&b, "  application: %s\n", req.Application)
	fmt.Fprintf(&b, "  key:         %s\n", req.Key)
	fmt.Fprintf(&b, "  tenant:      %s\n", req.Target.Tenant)
	if req.Target.ExpectedOrigin != "" || req.Target.CSSSelector != "" {
		fmt.Fprintf(&b, "  origin:      %s\n", req.Target.ExpectedOrigin)
		fmt.Fprintf(&b, "  selector:    %s\n", req.Target.CSSSelector)
		if len(req.Target.ShadowPath) > 0 {
			fmt.Fprintf(&b, "  shadow_path: %s\n", strings.Join(req.Target.ShadowPath, " > "))
		}
		if req.Target.FrameOrigin != "" {
			fmt.Fprintf(&b, "  frame:       %s\n", req.Target.FrameOrigin)
		}
	} else {
		if req.Target.PID != 0 {
			fmt.Fprintf(&b, "  pid:         %d\n", req.Target.PID)
		}
		if req.Target.Role != "" {
			fmt.Fprintf(&b, "  role:        %s\n", req.Target.Role)
		}
		if req.Target.Name != "" {
			fmt.Fprintf(&b, "  name:        %s\n", req.Target.Name)
		}
		if req.Target.Identifier != "" {
			fmt.Fprintf(&b, "  identifier:  %s\n", req.Target.Identifier)
		}
		if req.Target.Window != "" {
			fmt.Fprintf(&b, "  window:      %s\n", req.Target.Window)
		}
	}
	b.WriteString("Approve blind secret injection? [y/N]: ")
	return b.String()
}

func newTerminalApprovalGate(open func() (io.ReadWriteCloser, error)) app.InsertApprovalGate {
	var promptMu sync.Mutex
	return func(ctx context.Context, req app.InsertApprovalRequest) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		promptMu.Lock()
		defer promptMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		tty, err := open()
		if err != nil {
			return false, err
		}
		var closeOnce sync.Once
		closeTTY := func() { closeOnce.Do(func() { _ = tty.Close() }) }
		defer closeTTY()

		stop := context.AfterFunc(ctx, closeTTY)
		defer stop()

		if _, err := io.WriteString(tty, formatInsertApprovalPrompt(req)); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		type answer struct {
			line string
			err  error
		}
		ch := make(chan answer, 1)
		go func() {
			line, readErr := bufio.NewReader(tty).ReadString('\n')
			ch <- answer{line: line, err: readErr}
		}()
		select {
		case <-ctx.Done():
			closeTTY()
			return false, ctx.Err()
		case ans := <-ch:
			if ans.err != nil && !errors.Is(ans.err, io.EOF) {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return false, ans.err
			}
			reply := strings.ToLower(strings.TrimSpace(ans.line))
			return reply == "y" || reply == "yes", nil
		}
	}
}
