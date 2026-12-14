package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func generateTestApproverKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func writePEMPrivateKey(t *testing.T, dir, name string, priv ed25519.PrivateKey, perm os.FileMode) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, block, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeApproversFile(t *testing.T, path string, keys map[string]ed25519.PublicKey) {
	t.Helper()
	encoded := make(map[string]string, len(keys))
	for id, pub := range keys {
		encoded[id] = base64.StdEncoding.EncodeToString(pub)
	}
	store := ApproverTrustStore{
		SchemaVersion: ApproverStoreSchemaVersion,
		Keys:          encoded,
	}
	if err := writeJSON(path, store); err != nil {
		t.Fatal(err)
	}
}

func registerTestCapability(t *testing.T, root string, raw []byte) (*App, string, string, string) {
	t.Helper()
	capPath := filepath.Join(root, "cap.json")
	if err := os.WriteFile(capPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.Compile(capPath)
	if err != nil {
		a.Close()
		t.Fatal(err)
	}
	e, err := a.Catalog().Put(p)
	if err != nil {
		a.Close()
		t.Fatal(err)
	}
	return a, capPath, e.ID, e.Revision
}

func TestPromoteCatalogWithTokenAndUnattendedReplay(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	a, capPath, id, rev := registerTestCapability(t, root, raw)
	defer a.Close()

	// Draft entry is initially refused for unattended replay.
	if err := a.RequireApprovedForUnattended(capPath); err == nil {
		t.Fatal("draft capability was admitted for unattended replay")
	}

	// Simulate a prior agent yolo promotion; unattended replay must still refuse it.
	agent, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	if r := serveCall(t, agent, "jarvis.catalog.promote", `{"id":"bank.balance","revision":"1"}`); !r.OK {
		t.Fatalf("agent promote: %+v", r.Error)
	}
	agent.Close()
	if err := a.RequireApprovedForUnattended(capPath); err == nil || !strings.Contains(err.Error(), "promoted by agent") {
		t.Fatalf("agent-promoted revision was admitted unattended: %v", err)
	}

	// Sign an approval token with a trusted human key stored outside .local/.
	pub, priv := generateTestApproverKey(t)
	writeApproversFile(t, a.DefaultApproversPath(), map[string]ed25519.PublicKey{"reviewer-1": pub})

	entry, err := a.FindCatalogEntry(id, rev)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := SignPromotionToken(entry.ID, entry.Revision, entry.SHA256, "reviewer-1", priv, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "approval.json")
	wantTokenSHA, err := WritePromotionToken(tokenPath, tok)
	if err != nil {
		t.Fatal(err)
	}

	rec, err := a.PromoteCatalogWithToken(id, rev, tokenPath, "")
	if err != nil {
		t.Fatalf("PromoteCatalogWithToken failed: %v", err)
	}
	if rec.PromotedBy != "" {
		t.Fatalf("PromotedBy = %q, want empty for verified human-signed promotion", rec.PromotedBy)
	}
	if rec.ApproverKeyID != "reviewer-1" {
		t.Fatalf("ApproverKeyID = %q, want reviewer-1", rec.ApproverKeyID)
	}
	if rec.TokenSHA256 != wantTokenSHA {
		t.Fatalf("TokenSHA256 = %q, want %q", rec.TokenSHA256, wantTokenSHA)
	}

	// Now unattended replay must succeed.
	if err := a.RequireApprovedForUnattended(capPath); err != nil {
		t.Fatalf("RequireApprovedForUnattended failed after signed promotion: %v", err)
	}

	// History records both the prior agent promotion and the latest signed human promotion.
	history, err := a.CatalogHistory(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 {
		t.Fatalf("history len = %d, want 2", len(history))
	}
	latest := history[len(history)-1]
	if latest.ApproverKeyID != "reviewer-1" || latest.TokenSHA256 != wantTokenSHA || latest.PromotedBy != "" {
		t.Fatalf("unexpected latest promotion record: %+v", latest)
	}
}

func TestPromoteCatalogWithTokenRejectsInvalidTokensAndLeavesStateUntouched(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		wantReason string
		prepare    func(t *testing.T, root string, entryID, entryRev, entrySHA string, pub ed25519.PublicKey, priv ed25519.PrivateKey) string
	}{
		{
			name:       "expired_token",
			wantReason: "token_expired",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, priv ed25519.PrivateKey) string {
				tok, err := SignPromotionToken(id, rev, sha, "reviewer-1", priv, time.Minute, time.Now().Add(-2*time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(t.TempDir(), "expired.json")
				if _, err := WritePromotionToken(p, tok); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:       "untrusted_key",
			wantReason: "untrusted_key",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, _ ed25519.PrivateKey) string {
				_, otherPriv := generateTestApproverKey(t)
				tok, err := SignPromotionToken(id, rev, sha, "rogue-key", otherPriv, time.Hour, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(t.TempDir(), "untrusted.json")
				if _, err := WritePromotionToken(p, tok); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:       "tampered_signature_one_byte",
			wantReason: "invalid_signature",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, priv ed25519.PrivateKey) string {
				tok, err := SignPromotionToken(id, rev, sha, "reviewer-1", priv, time.Hour, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				sigBytes, err := base64.StdEncoding.DecodeString(tok.Signature)
				if err != nil {
					t.Fatal(err)
				}
				sigBytes[0] ^= 0x01
				tok.Signature = base64.StdEncoding.EncodeToString(sigBytes)
				p := filepath.Join(t.TempDir(), "tampered-sig.json")
				if _, err := WritePromotionToken(p, tok); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:       "digest_mismatch",
			wantReason: "digest_mismatch",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, priv ed25519.PrivateKey) string {
				otherSHA := strings.Repeat("a", 64)
				if otherSHA == sha {
					otherSHA = strings.Repeat("b", 64)
				}
				tok, err := SignPromotionToken(id, rev, otherSHA, "reviewer-1", priv, time.Hour, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(t.TempDir(), "wrong-digest.json")
				if _, err := WritePromotionToken(p, tok); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:       "unknown_json_field_strict_decode",
			wantReason: "token_malformed",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, priv ed25519.PrivateKey) string {
				tok, err := SignPromotionToken(id, rev, sha, "reviewer-1", priv, time.Hour, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				b, _ := json.Marshal(tok)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				m["extra_field"] = "unexpected"
				out, _ := json.Marshal(m)
				p := filepath.Join(t.TempDir(), "unknown-field.json")
				if err := os.WriteFile(p, out, 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:       "unsupported_schema_version",
			wantReason: "token_unsupported_schema",
			prepare: func(t *testing.T, _ string, id, rev, sha string, _ ed25519.PublicKey, priv ed25519.PrivateKey) string {
				tok, err := SignPromotionToken(id, rev, sha, "reviewer-1", priv, time.Hour, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				tok.SchemaVersion = 99
				p := filepath.Join(t.TempDir(), "bad-schema.json")
				if _, err := WritePromotionToken(p, tok); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			a, capPath, id, rev := registerTestCapability(t, root, raw)
			defer a.Close()

			pub, priv := generateTestApproverKey(t)
			writeApproversFile(t, a.DefaultApproversPath(), map[string]ed25519.PublicKey{"reviewer-1": pub})

			entry, err := a.FindCatalogEntry(id, rev)
			if err != nil {
				t.Fatal(err)
			}
			tokenPath := tc.prepare(t, root, entry.ID, entry.Revision, entry.SHA256, pub, priv)

			_, err = a.PromoteCatalogWithToken(id, rev, tokenPath, "")
			if err == nil {
				t.Fatal("expected verification failure, got nil")
			}
			var verifyErr *TokenVerificationError
			if !errors.As(err, &verifyErr) {
				t.Fatalf("expected TokenVerificationError, got %T: %v", err, err)
			}
			if verifyErr.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q (%v)", verifyErr.Reason, tc.wantReason, err)
			}

			// Catalog entry must remain draft (unattended replay still refused) and
			// .local/promotions/<id>.json must not exist.
			if err := a.RequireApprovedForUnattended(capPath); err == nil {
				t.Fatal("catalog entry was promoted despite verification failure")
			}
			promoPath := filepath.Join(root, ".local", "promotions", id+".json")
			if _, statErr := os.Stat(promoPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("promotion history file touched on failure: %v", statErr)
			}
		})
	}
}

func TestLoadSigningKeyEnforcesPermissionsAndRejectsLocalDir(t *testing.T) {
	workspace := t.TempDir()
	keyDir := t.TempDir()
	_, priv := generateTestApproverKey(t)

	// Valid 0600 PEM key outside workspace .local/ succeeds.
	validPath := writePEMPrivateKey(t, keyDir, "approver.pem", priv, 0o600)
	loaded, err := LoadSigningKey(validPath, workspace)
	if err != nil {
		t.Fatalf("valid key failed: %v", err)
	}
	if !loaded.Equal(priv) {
		t.Fatal("loaded private key does not match generated key")
	}

	// Key stored inside <workspace>/.local/ is refused.
	localDir := filepath.Join(workspace, ".local", "keys")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	localKey := writePEMPrivateKey(t, localDir, "approver.pem", priv, 0o600)
	if _, err := LoadSigningKey(localKey, workspace); err == nil || !strings.Contains(err.Error(), ".local") {
		t.Fatalf("expected refusal for key inside .local/, got: %v", err)
	}

	// Permissive file mode (0644) is refused on Unix.
	if runtime.GOOS != "windows" {
		loosePath := writePEMPrivateKey(t, keyDir, "loose.pem", priv, 0o644)
		if _, err := LoadSigningKey(loosePath, workspace); err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("expected refusal for permissive key mode, got: %v", err)
		}
	}
}
