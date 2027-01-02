package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScrubNamedAuthSchemesAndUnknownAuthorization(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"Bearer", "Bearer eyJhbGciOiJIUzI1NiJ9.payload123456.sig123456", "payload123456"},
		{"Basic", "Basic dXNlcjpzdXBlcnNlY3JldHBhc3N3b3Jk", "dXNlcjpzdXBlcnNlY3JldHBhc3N3b3Jk"},
		{"Token", "Token abcdef1234567890abcdef", "abcdef1234567890abcdef"},
		{"ApiKey", "ApiKey secret_api_key_value_987654", "secret_api_key_value_987654"},
		{"Api-Key", "Api-Key secret_api_key_value_112233", "secret_api_key_value_112233"},
		{"Digest", `Digest username="alice", realm="api", nonce="abc12345", response="deadbeef"`, "deadbeef"},
		{"HOBA", "HOBA SG9iYVRva2VuVmFsdWUxMjM0NTY=", "SG9iYVRva2VuVmFsdWUxMjM0NTY="},
		{"Mutual", "Mutual TXV0dWFsVG9rZW5WYWx1ZTEyMzQ1Ng==", "TXV0dWFsVG9rZW5WYWx1ZTEyMzQ1Ng=="},
		{"Negotiate", "Negotiate TlRMTVNTUAABAAAAB4IIogAAAAAAAAAAAAAAAAAAAAAGAbEdAAAADw==", "TlRMTVNTUAABAAAAB4IIog"},
		{"OAuth", "OAuth oauth_consumer_key=mykey123,oauth_signature=supersecret99", "supersecret99"},
		{"SCRAM-SHA-1", "SCRAM-SHA-1 sid=abc,data=c2VjcmV0c2NyYW0x", "c2VjcmV0c2NyYW0x"},
		{"SCRAM-SHA-256", "SCRAM-SHA-256 sid=abc,data=c2VjcmV0c2NyYW0yNTY=", "c2VjcmV0c2NyYW0yNTY="},
		{"AWS4-HMAC-SHA256", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260101/us-east-1/s3/aws4_request, Signature=abcdef123456", "abcdef123456"},
		{"DPoP", "DPoP eyJ0eXAiOiJkcG9wK2p3dCJ9.eyJodG0iOiJQT1NUIn0.sigvalue123456", "sigvalue123456"},
		{"Unknown Authorization header", "Authorization: CustomGatewayScheme super-secret-value-42", "super-secret-value-42"},
		{"Proxy-Authorization header", "Proxy-Authorization: ProprietaryAuth topsecret999", "topsecret999"},
		{"x-api-key header", "x-api-key: my-provider-key-987654", "my-provider-key-987654"},
		{"x-goog-api-key header", "x-goog-api-key: google-echoed-key-12345", "google-echoed-key-12345"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ContainsSecret(tc.input) {
				t.Errorf("ContainsSecret(%q) = false, want true", tc.input)
			}
			got := Scrub(tc.input, nil)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("Scrub(%q) leaked %q in %q", tc.input, tc.secret, got)
			}
			if !strings.Contains(got, Placeholder) {
				t.Fatalf("Scrub(%q) = %q, expected %q", tc.input, got, Placeholder)
			}
			if ContainsSecret(got) {
				t.Errorf("ContainsSecret after Scrub(%q) = true for %q", tc.input, got)
			}
		})
	}
}

func TestScrubSignedURLsUserPassAndVendorTokens(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"AWS signed URL", "https://bucket.s3.amazonaws.com/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE&X-Amz-Signature=deadbeefcafebabe1234", "deadbeefcafebabe1234"},
		{"GCS signed URL", "https://storage.googleapis.com/b/o?X-Goog-Signature=0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef"},
		{"Azure SAS URL", "https://acct.blob.core.windows.net/c/b?sv=2022-11-02&sig=AbCdEfGhIjKlMnOpQrStUvWxYz", "AbCdEfGhIjKlMnOpQrStUvWxYz"},
		{"Query api_key", "https://api.example.com/v1/chat?api_key=secretvalue12345&model=fast", "secretvalue12345"},
		{"user:pass URL", "https://alice:s3cr3tP@ss@proxy.internal:8080/path", "s3cr3tP"},
		{"Google AIza", "error using " + "AIza" + "SyAbCdEfGhIjKlMnOpQrStUvWxYz", "AIza" + "SyAbCdEfGhIjKlMnOpQrStUvWxYz"},
		{"OpenAI sk-proj", "bad key " + "sk-proj-" + "AbCdEfGhIjKlMnOpQrStUvWx1234", "sk-proj-" + "AbCdEfGhIjKlMnOpQrStUvWx1234"},
		{"Anthropic sk-ant", "bad key " + "sk-ant-" + "api03-AbCdEfGhIjKlMnOpQrSt", "sk-ant-" + "api03-AbCdEfGhIjKlMnOpQrSt"},
		{"OpenRouter sk-or", "bad key " + "sk-or-v1-" + "0123456789abcdef0123456789abcdef", "sk-or-v1-" + "0123456789abcdef0123456789abcdef"},
		{"xAI token", "bad key " + "xai-" + "AbCdEfGhIjKlMnOpQrStUvWx1234", "xai-" + "AbCdEfGhIjKlMnOpQrStUvWx1234"},
		{"GitHub PAT", "token " + "ghp_" + "AbCdEfGhIjKlMnOpQrStUvWxYz1234567890", "ghp_" + "AbCdEfGhIjKlMnOpQrStUvWxYz1234567890"},
		{"AWS AKIA", "key " + "AKIA" + "IOSFODNN7EXAMPLE failed", "AKIA" + "IOSFODNN7EXAMPLE"},
		{"Slack token", "slack " + "xox" + "b-123456789012-123456789012-AbCdEfGhIjKlMnOp", "xox" + "b-123456789012"},
		{"PEM key", "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQ==\n-----END " + "PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQ=="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ContainsSecret(tc.input) {
				t.Errorf("ContainsSecret(%q) = false, want true", tc.input)
			}
			got := Scrub(tc.input, nil)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("Scrub leaked %q in %q", tc.secret, got)
			}
		})
	}
}

func TestScrubWatchedVariants(t *testing.T) {
	secret := "  my+secret/token=9876543210  "
	trimmed := strings.TrimSpace(secret)
	cases := []struct {
		name  string
		input string
	}{
		{"exact", "echo: " + secret},
		{"trimmed", "echo: " + trimmed},
		{"query escaped", "url: ?v=my%2Bsecret%2Ftoken%3D9876543210"},
		{"path escaped", "url: /my+secret%2Ftoken=9876543210"},
		{"truncated prefix", "prefix: " + trimmed[:8] + "..."},
		{"truncated suffix", "suffix: ..." + trimmed[len(trimmed)-8:]},
		{"elided ascii", "elided: " + trimmed[:4] + "..." + trimmed[len(trimmed)-4:]},
		{"elided unicode", "elided: " + trimmed[:4] + "\u2026" + trimmed[len(trimmed)-4:]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Scrub(tc.input, []string{secret})
			if !strings.Contains(got, Placeholder) {
				t.Fatalf("Scrub(%q) = %q, expected %q", tc.input, got, Placeholder)
			}
			if strings.Contains(got, trimmed[:8]) || strings.Contains(got, trimmed[len(trimmed)-8:]) {
				t.Fatalf("Scrub(%q) leaked fragment in %q", tc.input, got)
			}
		})
	}
}

func TestScrubPreservesValidJSONAndRequestIDs(t *testing.T) {
	raw := `{"headers":{"Authorization":"CustomScheme secret-token-999","x-api-key":"key-abc-123456","x-request-id":"550e8400-e29b-41d4-a716-446655440000"},"request_id":"req_01JXYZ1234567890abcdef","url":"https://user:pass123@example.com/v1?sig=deadbeef&ok=1"}`
	got := Scrub(raw, nil)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("Scrub corrupted valid JSON: %v\noutput: %s", err, got)
	}
	if decoded["request_id"] != "req_01JXYZ1234567890abcdef" {
		t.Fatalf("request_id corrupted: got %v", decoded["request_id"])
	}
	headers := decoded["headers"].(map[string]any)
	if headers["x-request-id"] != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("x-request-id corrupted: got %v", headers["x-request-id"])
	}
	if headers["Authorization"] != Placeholder {
		t.Fatalf("Authorization = %v, want %q", headers["Authorization"], Placeholder)
	}
	if headers["x-api-key"] != Placeholder {
		t.Fatalf("x-api-key = %v, want %q", headers["x-api-key"], Placeholder)
	}
	if strings.Contains(got, "pass123") || strings.Contains(got, "deadbeef") {
		t.Fatalf("credentials leaked in JSON output: %s", got)
	}
}

func TestScrubErrorBoundsLargePayloads(t *testing.T) {
	huge := "Authorization: Bearer secret1234567890 " + strings.Repeat("a", MaxScanBytes+1024)
	got := ScrubError(huge, nil)
	if !strings.HasSuffix(got, "...[truncated]") {
		t.Fatalf("expected truncated suffix on oversized error")
	}
	if strings.Contains(got, "secret1234567890") {
		t.Fatalf("secret leaked in ScrubError")
	}
	if len(got) > MaxScanBytes+64 {
		t.Fatalf("ScrubError length = %d, want <= %d", len(got), MaxScanBytes+64)
	}
}
