package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

// stdinIsTerminal reports whether r is backed by a terminal character device.
// Tests may override it to exercise interactive TTY confirmation without a PTY.
var stdinIsTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && isTerminal(f)
}

type approvalErrorPayload struct {
	Error approvalErrorDetail `json:"error"`
}

type approvalErrorDetail struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

const errApprovalRefused = "E_APPROVAL_REFUSED"

func writeApprovalRefusal(stderr io.Writer, reason, message string) error {
	_ = writeJSON(stderr, approvalErrorPayload{
		Error: approvalErrorDetail{
			Code:    errApprovalRefused,
			Reason:  reason,
			Message: message,
		},
	})
	return &exitError{code: exitRefused}
}

func runCatalogSign(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*catalogSignFlags)
	if strings.TrimSpace(opts.capability) == "" {
		return &exitError{code: exitUsage, err: errors.New("--capability is required")}
	}
	if strings.TrimSpace(opts.key) == "" {
		return &exitError{code: exitUsage, err: errors.New("--key is required")}
	}
	if opts.ttl <= 0 {
		return &exitError{code: exitUsage, err: errors.New("--ttl must be positive")}
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	priv, err := app.LoadSigningKey(opts.key, absRoot)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, os.Stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	p, err := a.Compile(opts.capability)
	if err != nil {
		return err
	}
	capMeta := p.Capability()
	tok, err := app.SignPromotionToken(capMeta.ID, capMeta.Revision, p.Digest(), opts.keyID, priv, opts.ttl, time.Now())
	if err != nil {
		return err
	}
	if opts.out != "" {
		outPath := resolve(opts.out)
		tokenSHA, err := app.WritePromotionToken(outPath, tok)
		if err != nil {
			return err
		}
		return writeJSON(stdout, struct {
			CapabilityID string `json:"capability_id"`
			Revision     string `json:"revision"`
			SHA256       string `json:"sha256"`
			KeyID        string `json:"key_id"`
			IssuedAt     string `json:"issued_at"`
			ExpiresAt    string `json:"expires_at"`
			TokenSHA256  string `json:"token_sha256"`
			Out          string `json:"out"`
		}{
			CapabilityID: tok.CapabilityID,
			Revision:     tok.Revision,
			SHA256:       tok.SHA256,
			KeyID:        tok.KeyID,
			IssuedAt:     tok.IssuedAt,
			ExpiresAt:    tok.ExpiresAt,
			TokenSHA256:  tokenSHA,
			Out:          outPath,
		})
	}
	return writeJSON(stdout, tok)
}

func runCatalogPromote(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*catalogPromoteFlags)
	if strings.TrimSpace(opts.id) == "" {
		return &exitError{code: exitUsage, err: errors.New("--id is required")}
	}
	if strings.TrimSpace(opts.revision) == "" {
		return &exitError{code: exitUsage, err: errors.New("--revision is required")}
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	// A promotion made in yolo mode is recorded as the agent's, as it is over the
	// host plane, and does not admit an unattended replay.
	mode, err := resolveAgentMode(false)
	if err != nil {
		return &exitError{code: exitUsage, err: err}
	}
	cfg := opts.appConfig(absRoot, stderr)
	cfg.Operator = operatorFor(mode)
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	defer a.Close()

	if strings.TrimSpace(opts.approvalToken) != "" {
		tokenPath := resolve(opts.approvalToken)
		approversPath := ""
		if strings.TrimSpace(opts.approvers) != "" {
			approversPath = resolve(opts.approvers)
		}
		record, err := a.PromoteCatalogWithToken(opts.id, opts.revision, tokenPath, approversPath)
		if err != nil {
			var verifyErr *app.TokenVerificationError
			if errors.As(err, &verifyErr) {
				return writeApprovalRefusal(stderr, verifyErr.Reason, verifyErr.Error())
			}
			return err
		}
		return writeJSON(stdout, record)
	}

	if !stdinIsTerminal(stdin) {
		return writeApprovalRefusal(
			stderr,
			"token_required",
			"headless catalog promotion requires --approval-token; interactive promotion requires a terminal",
		)
	}

	entry, err := a.FindCatalogEntry(opts.id, opts.revision)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Promote %s revision %s (sha256 %s) for unattended replay? [y/N]: ", entry.ID, entry.Revision, entry.SHA256)
	line, readErr := bufio.NewReader(stdin).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return readErr
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		return writeApprovalRefusal(stderr, "promotion_declined", "interactive catalog promotion was declined")
	}
	record, err := a.PromoteCatalogInteractive(entry.ID, entry.Revision)
	if err != nil {
		return err
	}
	return writeJSON(stdout, record)
}

func runCatalogHistory(ctx context.Context, rawOpts any, _ []string, _ io.Reader, stdout, stderr io.Writer) error {
	opts := rawOpts.(*catalogHistoryFlags)
	if strings.TrimSpace(opts.id) == "" {
		return &exitError{code: exitUsage, err: errors.New("--id is required")}
	}
	absRoot, _, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, opts.appConfig(absRoot, stderr))
	if err != nil {
		return err
	}
	defer a.Close()
	history, err := a.CatalogHistory(opts.id)
	if err != nil {
		return err
	}
	return writeJSON(stdout, history)
}
