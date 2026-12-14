package app

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// PromotionTokenSchemaVersion is the current schema version for signed
	// human promotion approval tokens.
	PromotionTokenSchemaVersion = 1
	// ApproverStoreSchemaVersion is the current schema version for the
	// trusted approver public-key store.
	ApproverStoreSchemaVersion = 1

	promotionTokenDomain = "jarvis-promotion-token-v1\n"
	maxSigningKeyBytes   = 64 << 10
	maxTokenBytes        = 64 << 10
	maxTrustStoreBytes   = 1 << 20
)

// PromotionToken is a versioned, offline Ed25519-signed approval authorizing
// headless promotion of one specific capability revision and digest.
type PromotionToken struct {
	SchemaVersion int    `json:"schema_version"`
	CapabilityID  string `json:"capability_id"`
	Revision      string `json:"revision"`
	SHA256        string `json:"sha256"`
	IssuedAt      string `json:"issued_at"`
	ExpiresAt     string `json:"expires_at"`
	KeyID         string `json:"key_id"`
	Signature     string `json:"signature"`
}

// ApproverTrustStore maps trusted approver key IDs to Ed25519 public keys
// (standard base64-encoded 32-byte raw keys or PEM-encoded PKIX public keys).
type ApproverTrustStore struct {
	SchemaVersion int               `json:"schema_version"`
	Keys          map[string]string `json:"keys"`
}

type promotionTokenPayload struct {
	SchemaVersion int    `json:"schema_version"`
	CapabilityID  string `json:"capability_id"`
	Revision      string `json:"revision"`
	SHA256        string `json:"sha256"`
	IssuedAt      string `json:"issued_at"`
	ExpiresAt     string `json:"expires_at"`
	KeyID         string `json:"key_id"`
}

// TokenVerificationError reports that a promotion token or trust store failed
// cryptographic or policy verification. Callers map this to exit code 3.
type TokenVerificationError struct {
	Reason string
	Err    error
}

func (e *TokenVerificationError) Error() string {
	if e.Err == nil {
		return e.Reason
	}
	return fmt.Sprintf("%s: %v", e.Reason, e.Err)
}

func (e *TokenVerificationError) Unwrap() error { return e.Err }

func verifyErr(reason string, err error) error {
	return &TokenVerificationError{Reason: reason, Err: err}
}

func canonicalTokenPayload(p promotionTokenPayload) ([]byte, error) {
	encoded, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(promotionTokenDomain)+len(encoded))
	out = append(out, promotionTokenDomain...)
	out = append(out, encoded...)
	return out, nil
}

// DefaultKeyID derives a stable key identifier from an Ed25519 public key.
func DefaultKeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "ed25519:" + hex.EncodeToString(sum[:8])
}

// DefaultApproversPath returns the default workspace trusted-approvers path.
func (a *App) DefaultApproversPath() string {
	return filepath.Join(a.cfg.Root, ".local", "approvers.json")
}

// LoadSigningKey reads an Ed25519 private signing key from keyPath.
// On Unix systems it requires strict permissions (no group/other bits, e.g. 0600).
// It also refuses keys stored inside <workspaceRoot>/.local where same-user
// agent processes can read workspace state.
func LoadSigningKey(keyPath, workspaceRoot string) (ed25519.PrivateKey, error) {
	if strings.TrimSpace(keyPath) == "" {
		return nil, errors.New("signing key path is required")
	}
	absKey, err := filepath.Abs(keyPath)
	if err != nil {
		return nil, fmt.Errorf("resolve signing key path: %w", err)
	}
	if workspaceRoot != "" {
		if err := refuseKeyInsideLocal(absKey, workspaceRoot); err != nil {
			return nil, err
		}
	}
	info, err := os.Stat(absKey)
	if err != nil {
		return nil, fmt.Errorf("stat signing key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("signing key must be a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("signing key %s has permissions %04o; require 0600 or stricter (no group/other access)", keyPath, info.Mode().Perm())
	}
	raw, err := readBounded(absKey, maxSigningKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("read signing key: %w", err)
	}
	return parseEd25519PrivateKey(raw)
}

func refuseKeyInsideLocal(absKey, workspaceRoot string) error {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve workspace root: %w", err)
	}
	if isUnderLocal(absKey, absRoot) {
		return errors.New("private signing keys must not be stored inside the workspace .local/ directory")
	}
	resolvedRoot, rootErr := filepath.EvalSymlinks(absRoot)
	resolvedKey, keyErr := filepath.EvalSymlinks(absKey)
	if rootErr == nil && keyErr == nil && isUnderLocal(resolvedKey, resolvedRoot) {
		return errors.New("private signing keys must not be stored inside the workspace .local/ directory")
	}
	return nil
}

func isUnderLocal(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return strings.EqualFold(first, ".local")
}

func parseEd25519PrivateKey(raw []byte) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, errors.New("signing key file is empty")
	}
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS#8 signing key: %w", err)
		}
		priv, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("signing key must be Ed25519")
		}
		return priv, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("decode Ed25519 signing key: %w", err)
	}
	switch len(decoded) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(decoded), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(decoded), nil
	default:
		return nil, fmt.Errorf("unexpected Ed25519 private key length %d", len(decoded))
	}
}

// ParseApproverPublicKey parses an Ed25519 public key from PEM PKIX or
// standard base64-encoded 32-byte raw format.
func ParseApproverPublicKey(encoded string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, errors.New("empty public key")
	}
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKIX public key: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("public key must be Ed25519")
		}
		return pub, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("decode base64 public key: %w", err)
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("unexpected Ed25519 public key length %d", len(decoded))
	}
	return ed25519.PublicKey(decoded), nil
}

// LoadApproverTrustStore reads and strictly validates a trusted approvers file.
func LoadApproverTrustStore(path string) (map[string]ed25519.PublicKey, error) {
	raw, err := readBounded(path, maxTrustStoreBytes)
	if err != nil {
		return nil, verifyErr("trust_store_unreadable", err)
	}
	var store ApproverTrustStore
	if err := workflow.DecodeStrict(raw, &store); err != nil {
		return nil, verifyErr("trust_store_invalid", err)
	}
	if store.SchemaVersion != ApproverStoreSchemaVersion {
		return nil, verifyErr("trust_store_invalid", fmt.Errorf("unsupported approvers schema_version %d", store.SchemaVersion))
	}
	if len(store.Keys) == 0 {
		return nil, verifyErr("trust_store_empty", errors.New("approvers trust store contains no keys"))
	}
	out := make(map[string]ed25519.PublicKey, len(store.Keys))
	for id, encoded := range store.Keys {
		if strings.TrimSpace(id) == "" {
			return nil, verifyErr("trust_store_invalid", errors.New("approvers trust store contains empty key_id"))
		}
		pub, err := ParseApproverPublicKey(encoded)
		if err != nil {
			return nil, verifyErr("trust_store_invalid", fmt.Errorf("key %q: %w", id, err))
		}
		out[id] = pub
	}
	return out, nil
}

// SignPromotionToken creates a signed approval token for a compiled capability.
func SignPromotionToken(capID, revision, capSHA256, keyID string, priv ed25519.PrivateKey, ttl time.Duration, now time.Time) (PromotionToken, error) {
	if capID == "" || strings.ContainsAny(capID, "/\\") || capID == ".." {
		return PromotionToken{}, errors.New("invalid capability_id")
	}
	if strings.TrimSpace(revision) == "" {
		return PromotionToken{}, errors.New("revision is required")
	}
	if len(capSHA256) != 64 {
		return PromotionToken{}, errors.New("sha256 must be a 64-character hex digest")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return PromotionToken{}, errors.New("invalid Ed25519 private key")
	}
	if ttl <= 0 {
		return PromotionToken{}, errors.New("ttl must be positive")
	}
	pub := priv.Public().(ed25519.PublicKey)
	if strings.TrimSpace(keyID) == "" {
		keyID = DefaultKeyID(pub)
	}
	issued := now.UTC()
	expires := issued.Add(ttl)
	payload := promotionTokenPayload{
		SchemaVersion: PromotionTokenSchemaVersion,
		CapabilityID:  capID,
		Revision:      revision,
		SHA256:        capSHA256,
		IssuedAt:      issued.Format(time.RFC3339Nano),
		ExpiresAt:     expires.Format(time.RFC3339Nano),
		KeyID:         keyID,
	}
	msg, err := canonicalTokenPayload(payload)
	if err != nil {
		return PromotionToken{}, err
	}
	sig := ed25519.Sign(priv, msg)
	return PromotionToken{
		SchemaVersion: payload.SchemaVersion,
		CapabilityID:  payload.CapabilityID,
		Revision:      payload.Revision,
		SHA256:        payload.SHA256,
		IssuedAt:      payload.IssuedAt,
		ExpiresAt:     payload.ExpiresAt,
		KeyID:         payload.KeyID,
		Signature:     base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// MarshalPromotionToken encodes a PromotionToken as indented JSON with a
// trailing newline and returns both the encoded bytes and their SHA-256 digest.
func MarshalPromotionToken(tok PromotionToken) ([]byte, string, error) {
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return nil, "", err
	}
	data = append(data, '\n')
	return data, digest(data), nil
}

// WritePromotionToken atomically writes a signed approval token to path and
// returns the SHA-256 digest of the written token bytes.
func WritePromotionToken(path string, tok PromotionToken) (string, error) {
	data, sha, err := MarshalPromotionToken(tok)
	if err != nil {
		return "", err
	}
	if err := writeAtomic(path, data); err != nil {
		return "", err
	}
	return sha, nil
}

// VerifyPromotionToken strictly decodes and cryptographically verifies raw
// token bytes against expected catalog entry metadata and trusted keys.
// On success it returns the decoded token and the SHA-256 digest of raw.
func VerifyPromotionToken(raw []byte, expectedID, expectedRevision, expectedSHA256 string, trustedKeys map[string]ed25519.PublicKey, now time.Time) (PromotionToken, string, error) {
	var tok PromotionToken
	if err := workflow.DecodeStrict(raw, &tok); err != nil {
		return PromotionToken{}, "", verifyErr("token_malformed", err)
	}
	if tok.SchemaVersion != PromotionTokenSchemaVersion {
		return PromotionToken{}, "", verifyErr("token_unsupported_schema", fmt.Errorf("unsupported schema_version %d", tok.SchemaVersion))
	}
	if tok.CapabilityID == "" || tok.Revision == "" || tok.SHA256 == "" || tok.KeyID == "" || tok.Signature == "" {
		return PromotionToken{}, "", verifyErr("token_missing_fields", errors.New("approval token is missing required fields"))
	}
	issuedAt, err := time.Parse(time.RFC3339Nano, tok.IssuedAt)
	if err != nil {
		return PromotionToken{}, "", verifyErr("token_invalid_timestamp", fmt.Errorf("invalid issued_at: %w", err))
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, tok.ExpiresAt)
	if err != nil {
		return PromotionToken{}, "", verifyErr("token_invalid_timestamp", fmt.Errorf("invalid expires_at: %w", err))
	}
	if !expiresAt.After(issuedAt) {
		return PromotionToken{}, "", verifyErr("token_invalid_timestamp", errors.New("expires_at must be after issued_at"))
	}
	if !now.UTC().Before(expiresAt) {
		return PromotionToken{}, "", verifyErr("token_expired", fmt.Errorf("approval token expired at %s", tok.ExpiresAt))
	}
	pub, ok := trustedKeys[tok.KeyID]
	if !ok {
		return PromotionToken{}, "", verifyErr("untrusted_key", fmt.Errorf("key_id %q is not in the trusted approvers store", tok.KeyID))
	}
	sig, err := base64.StdEncoding.DecodeString(tok.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return PromotionToken{}, "", verifyErr("invalid_signature", errors.New("approval token signature is not a valid Ed25519 signature"))
	}
	msg, err := canonicalTokenPayload(promotionTokenPayload{
		SchemaVersion: tok.SchemaVersion,
		CapabilityID:  tok.CapabilityID,
		Revision:      tok.Revision,
		SHA256:        tok.SHA256,
		IssuedAt:      tok.IssuedAt,
		ExpiresAt:     tok.ExpiresAt,
		KeyID:         tok.KeyID,
	})
	if err != nil {
		return PromotionToken{}, "", verifyErr("token_malformed", err)
	}
	if !ed25519.Verify(pub, msg, sig) {
		return PromotionToken{}, "", verifyErr("invalid_signature", errors.New("approval token signature verification failed"))
	}
	if tok.CapabilityID != expectedID {
		return PromotionToken{}, "", verifyErr("capability_id_mismatch", fmt.Errorf("token capability_id %q does not match %q", tok.CapabilityID, expectedID))
	}
	if tok.Revision != expectedRevision {
		return PromotionToken{}, "", verifyErr("revision_mismatch", fmt.Errorf("token revision %q does not match %q", tok.Revision, expectedRevision))
	}
	if tok.SHA256 != expectedSHA256 {
		return PromotionToken{}, "", verifyErr("digest_mismatch", fmt.Errorf("token sha256 %s does not match registered catalog entry %s", tok.SHA256, expectedSHA256))
	}
	return tok, digest(raw), nil
}

// FindCatalogEntry returns the registered catalog entry matching id and revision.
func (a *App) FindCatalogEntry(id, revision string) (catalog.Entry, error) {
	if id == "" || strings.ContainsAny(id, "/\\") || id == ".." {
		return catalog.Entry{}, errors.New("invalid catalog ID")
	}
	entries, err := a.Catalog().List()
	if err != nil {
		return catalog.Entry{}, err
	}
	for _, e := range entries {
		if e.ID == id && e.Revision == revision {
			return e, nil
		}
	}
	return catalog.Entry{}, errors.New("unknown revision")
}

// PromoteCatalogWithToken verifies an offline human-signed approval token
// against the workspace trust store and registered catalog entry, promotes
// the entry, and atomically appends a human-authorized promotion record.
// Any verification failure returns a *TokenVerificationError without modifying
// the catalog or .local/promotions/<id>.json.
func (a *App) PromoteCatalogWithToken(id, revision, tokenPath, approversPath string) (Promotion, error) {
	if strings.TrimSpace(tokenPath) == "" {
		return Promotion{}, verifyErr("token_required", errors.New("approval token path is required"))
	}
	rawToken, err := readBounded(tokenPath, maxTokenBytes)
	if err != nil {
		return Promotion{}, verifyErr("token_unreadable", err)
	}
	if strings.TrimSpace(approversPath) == "" {
		approversPath = a.DefaultApproversPath()
	}
	trustedKeys, err := LoadApproverTrustStore(approversPath)
	if err != nil {
		return Promotion{}, err
	}
	entry, err := a.FindCatalogEntry(id, revision)
	if err != nil {
		return Promotion{}, verifyErr("unknown_revision", fmt.Errorf("catalog entry %s revision %s: %w", id, revision, err))
	}
	tok, tokenSHA, err := VerifyPromotionToken(rawToken, entry.ID, entry.Revision, entry.SHA256, trustedKeys, time.Now())
	if err != nil {
		return Promotion{}, err
	}
	return a.recordPromotion(entry, "", tok.KeyID, tokenSHA)
}

// PromoteCatalogInteractive promotes a registered catalog entry after
// interactive human confirmation at a terminal, leaving promoted_by empty.
func (a *App) PromoteCatalogInteractive(id, revision string) (Promotion, error) {
	entry, err := a.FindCatalogEntry(id, revision)
	if err != nil {
		return Promotion{}, err
	}
	return a.recordPromotion(entry, "", "", "")
}

func (a *App) recordPromotion(entry catalog.Entry, promotedBy, approverKeyID, tokenSHA string) (Promotion, error) {
	if err := a.Catalog().Promote(entry.ID, entry.Revision, entry.SHA256); err != nil {
		return Promotion{}, err
	}
	history, err := a.history(entry.ID)
	if err != nil {
		return Promotion{}, err
	}
	record := Promotion{
		ID:            entry.ID,
		Revision:      entry.Revision,
		SHA256:        entry.SHA256,
		PromotedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		PromotedBy:    promotedBy,
		ApproverKeyID: approverKeyID,
		TokenSHA256:   tokenSHA,
	}
	history = append(history, record)
	if err := writeJSON(filepath.Join(a.cfg.Root, ".local", "promotions", entry.ID+".json"), history); err != nil {
		return Promotion{}, err
	}
	return record, nil
}
