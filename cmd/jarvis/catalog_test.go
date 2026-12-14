package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

func createTestSigningKeyPair(t *testing.T, keyDir string) (ed25519.PublicKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(keyDir, "approver.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return pub, keyPath
}

func writeTestApproversStore(t *testing.T, root string, keys map[string]ed25519.PublicKey) string {
	t.Helper()
	encoded := make(map[string]string, len(keys))
	for id, pub := range keys {
		encoded[id] = base64.StdEncoding.EncodeToString(pub)
	}
	raw, err := json.MarshalIndent(app.ApproverTrustStore{
		SchemaVersion: app.ApproverStoreSchemaVersion,
		Keys:          encoded,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".local", "approvers.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCatalogSignPromoteHistoryEndToEndHeadless(t *testing.T) {
	root := t.TempDir()
	keyDir := t.TempDir()
	capSrc := filepath.Join(sourceRoot(t), "examples", "balance.json")
	rawCap, err := os.ReadFile(capSrc)
	if err != nil {
		t.Fatal(err)
	}
	capPath := filepath.Join(root, "balance.json")
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Register capability with `jarvis compile --register`.
	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"compile", "--root", root, "--capability", capPath, "--register"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("compile --register failed: %v (stderr=%s)", err, stderr.String())
	}

	// 2. Bare `jarvis catalog` still lists entries unchanged.
	stdout.Reset()
	stderr.Reset()
	if err := runArgs([]string{"catalog", "--root", root}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("bare catalog failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "bank.balance") {
		t.Fatalf("bare catalog output missing bank.balance: %s", stdout.String())
	}

	// 3. Configure trusted approver key outside agent signing path.
	pub, keyPath := createTestSigningKeyPair(t, keyDir)
	writeTestApproversStore(t, root, map[string]ed25519.PublicKey{"release-approver": pub})

	// 4. Reviewer signs capability revision offline with `jarvis catalog sign`.
	tokenPath := filepath.Join(t.TempDir(), "approval.json")
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{
		"catalog", "sign",
		"--root", root,
		"--capability", capPath,
		"--key", keyPath,
		"--key-id", "release-approver",
		"--ttl", "24h",
		"--out", tokenPath,
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("catalog sign failed: %v (stderr=%s)", err, stderr.String())
	}
	var signOut struct {
		CapabilityID string `json:"capability_id"`
		Revision     string `json:"revision"`
		SHA256       string `json:"sha256"`
		KeyID        string `json:"key_id"`
		TokenSHA256  string `json:"token_sha256"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &signOut); err != nil {
		t.Fatalf("decode catalog sign output: %v (%s)", err, stdout.String())
	}
	if signOut.CapabilityID != "bank.balance" || signOut.Revision != "1" || signOut.KeyID != "release-approver" || len(signOut.SHA256) != 64 || len(signOut.TokenSHA256) != 64 {
		t.Fatalf("unexpected catalog sign summary: %+v", signOut)
	}

	// 5. Headless pipeline (non-TTY stdin) promotes with `--approval-token`.
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{
		"catalog", "promote",
		"--root", root,
		"--id", "bank.balance",
		"--revision", "1",
		"--approval-token", tokenPath,
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("catalog promote failed: %v (stderr=%s)", err, stderr.String())
	}
	var promoted app.Promotion
	if err := json.Unmarshal(stdout.Bytes(), &promoted); err != nil {
		t.Fatalf("decode catalog promote output: %v (%s)", err, stdout.String())
	}
	if promoted.ApproverKeyID != "release-approver" || promoted.TokenSHA256 != signOut.TokenSHA256 || promoted.PromotedBy != "" {
		t.Fatalf("unexpected promotion record: %+v", promoted)
	}

	// 6. Unattended replay gate now passes.
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.RequireApprovedForUnattended(capPath); err != nil {
		t.Fatalf("RequireApprovedForUnattended refused signed promotion: %v", err)
	}

	// 7. `jarvis catalog history --id bank.balance` outputs audit metadata.
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{"catalog", "history", "--root", root, "--id", "bank.balance"}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("catalog history failed: %v (stderr=%s)", err, stderr.String())
	}
	var history []app.Promotion
	if err := json.Unmarshal(stdout.Bytes(), &history); err != nil {
		t.Fatalf("decode catalog history output: %v (%s)", err, stdout.String())
	}
	if len(history) != 1 || history[0].ApproverKeyID != "release-approver" || history[0].TokenSHA256 != signOut.TokenSHA256 {
		t.Fatalf("unexpected catalog history: %+v", history)
	}
}

func TestCatalogPromoteHeadlessRefusalsExit3(t *testing.T) {
	root := t.TempDir()
	keyDir := t.TempDir()
	capSrc := filepath.Join(sourceRoot(t), "examples", "balance.json")
	rawCap, err := os.ReadFile(capSrc)
	if err != nil {
		t.Fatal(err)
	}
	capPath := filepath.Join(root, "balance.json")
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"compile", "--root", root, "--capability", capPath, "--register"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	pub, keyPath := createTestSigningKeyPair(t, keyDir)
	writeTestApproversStore(t, root, map[string]ed25519.PublicKey{"reviewer-1": pub})

	// Case 1: Headless non-TTY promote without --approval-token exits 3 with structured JSON error.
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{"catalog", "promote", "--root", root, "--id", "bank.balance", "--revision", "1"}, strings.NewReader("y\n"), &stdout, &stderr)
	if exitCode(err) != exitRefused {
		t.Fatalf("non-TTY without token: exit=%d (%v), want %d", exitCode(err), err, exitRefused)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on refusal, got %q", stdout.String())
	}
	var errPayload approvalErrorPayload
	if err := json.Unmarshal(stderr.Bytes(), &errPayload); err != nil {
		t.Fatalf("expected structured JSON error on stderr, got %q (%v)", stderr.String(), err)
	}
	if errPayload.Error.Code != errApprovalRefused || errPayload.Error.Reason != "token_required" {
		t.Fatalf("unexpected error payload: %+v", errPayload)
	}

	// Case 2: Tampered token (1 byte modified) exits 3 and leaves catalog/promotions untouched.
	tokenPath := filepath.Join(t.TempDir(), "approval.json")
	stdout.Reset()
	stderr.Reset()
	if err := runArgs([]string{"catalog", "sign", "--root", root, "--capability", capPath, "--key", keyPath, "--key-id", "reviewer-1", "--out", tokenPath}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	rawTok, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(rawTok, []byte(`"revision": "1"`), []byte(`"revision": "2"`), 1)
	tamperedPath := filepath.Join(t.TempDir(), "tampered.json")
	if err := os.WriteFile(tamperedPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{"catalog", "promote", "--root", root, "--id", "bank.balance", "--revision", "1", "--approval-token", tamperedPath}, strings.NewReader(""), &stdout, &stderr)
	if exitCode(err) != exitRefused {
		t.Fatalf("tampered token: exit=%d (%v), want %d", exitCode(err), err, exitRefused)
	}
	if err := json.Unmarshal(stderr.Bytes(), &errPayload); err != nil {
		t.Fatalf("expected structured JSON error on stderr, got %q (%v)", stderr.String(), err)
	}
	if errPayload.Error.Reason != "invalid_signature" {
		t.Fatalf("reason = %q, want invalid_signature", errPayload.Error.Reason)
	}

	// Verify catalog is still unapproved and promotion history file was never created.
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.RequireApprovedForUnattended(capPath); err == nil {
		t.Fatal("catalog entry was approved despite failed promotions")
	}
	if _, err := os.Stat(filepath.Join(root, ".local", "promotions", "bank.balance.json")); !os.IsNotExist(err) {
		t.Fatalf("promotion history should not exist: %v", err)
	}
}

func TestCatalogPromoteInteractiveTTYFallback(t *testing.T) {
	root := t.TempDir()
	capSrc := filepath.Join(sourceRoot(t), "examples", "balance.json")
	rawCap, err := os.ReadFile(capSrc)
	if err != nil {
		t.Fatal(err)
	}
	capPath := filepath.Join(root, "balance.json")
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"compile", "--root", root, "--capability", capPath, "--register"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}

	origTTY := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { stdinIsTerminal = origTTY })

	// Declining at TTY exits 3 without promoting.
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{"catalog", "promote", "--root", root, "--id", "bank.balance", "--revision", "1"}, strings.NewReader("n\n"), &stdout, &stderr)
	if exitCode(err) != exitRefused {
		t.Fatalf("TTY decline: exit=%d (%v), want %d", exitCode(err), err, exitRefused)
	}

	// Confirming at TTY promotes and leaves promoted_by empty.
	stdout.Reset()
	stderr.Reset()
	err = runArgs([]string{"catalog", "promote", "--root", root, "--id", "bank.balance", "--revision", "1"}, strings.NewReader("yes\n"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("TTY confirm failed: %v (stderr=%s)", err, stderr.String())
	}
	var rec app.Promotion
	if err := json.Unmarshal(stdout.Bytes(), &rec); err != nil {
		t.Fatalf("decode TTY promote output: %v", err)
	}
	if rec.PromotedBy != "" || rec.ApproverKeyID != "" {
		t.Fatalf("unexpected interactive promotion record: %+v", rec)
	}
}
