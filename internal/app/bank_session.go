package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type bankSessionOptions struct {
	RunID               string
	PID                 uint32
	BankDir             string
	BankArgs            []string
	ReadOnlyTargets     []computer.Selector
	ExpectedTitle       string
	MismatchError       func(actualTitle string) error
	OnAdmission         func(computer.AttachmentReadiness)
	DetachSession       func(attached computer.Session) computer.Session
	IgnoreCleanupErrors bool
}

func (a *App) withBankSession(ctx context.Context, opts bankSessionOptions, fn func(client *computer.Client, session computer.Session) error) (retErr error) {
	client, err := a.broker()
	if err != nil {
		return err
	}
	pid := opts.PID
	var bank *ownedBank
	if pid == 0 {
		if err = os.MkdirAll(opts.BankDir, 0700); err != nil {
			return err
		}
		bank, err = startOwnedBank(ctx, a.cfg.Bank, opts.BankArgs...)
		if err != nil {
			return err
		}
		pid = uint32(bank.cmd.Process.Pid)
		defer func() {
			stopErr := bank.stop()
			if !opts.IgnoreCleanupErrors {
				retErr = errors.Join(retErr, stopErr)
			}
		}()
	}
	// No deadline of Jarvis's own: AttachFocusedReady bounds itself (25 s) and
	// lets an attempt in flight finish, where a shorter deadline here would cut
	// it off and retire the broker for a slow window instead of reporting it.
	session, admission, err := client.AttachFocusedReady(ctx, opts.RunID, pid, opts.ReadOnlyTargets)
	if opts.OnAdmission != nil {
		opts.OnAdmission(admission)
	}
	if err != nil {
		err = bank.admissionError(err)
		return errors.Join(err, a.discardBroker(client))
	}
	defer func() {
		s := session
		if opts.DetachSession != nil {
			if resolved := opts.DetachSession(session); resolved.ID != "" {
				s = resolved
			}
		}
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, detachErr := client.Control(c, s, "detach"); detachErr != nil && !opts.IgnoreCleanupErrors && retErr == nil {
			retErr = detachErr
		}
	}()
	if session.Window.Title != opts.ExpectedTitle {
		if opts.MismatchError != nil {
			return opts.MismatchError(session.Window.Title)
		}
		return fmt.Errorf("attached window %q does not match expected title %q", session.Window.Title, opts.ExpectedTitle)
	}
	return fn(client, session)
}
