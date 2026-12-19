package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

func writeExecutableStub(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func passingProbeJSONForGOOS() string {
	switch runtime.GOOS {
	case "darwin":
		return `{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted"}}`
	case "windows":
		return `{"protocol_version":1,"platform":"windows","accessibility":{"state":"available"},"screen_capture":{"state":"available"}}`
	default:
		return `{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`
	}
}

func TestRunDoctorFailsExitCodeWhenCoreChecksFailAndWritesJSON(t *testing.T) {
	dir := t.TempDir()
	originalArgs := os.Args
	os.Args = []string{"jarvis", "doctor", "--root", dir}
	t.Cleanup(func() { os.Args = originalArgs })

	raw, err := captureStdout(t, run)
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitFailed {
		t.Fatalf("expected exitError(code=%d), got err=%v out=%s", exitFailed, err, string(raw))
	}

	var report doctorReport
	if unmarshalErr := json.Unmarshal(raw, &report); unmarshalErr != nil {
		t.Fatalf("doctor stdout is not valid JSON: %v\n%s", unmarshalErr, string(raw))
	}
	if report.Ready {
		t.Fatalf("expected report.Ready=false, got %+v", report)
	}
	if len(report.Checks) != 6 {
		t.Fatalf("expected 6 checks, got %d", len(report.Checks))
	}
}

func TestRunDoctorPassesWhenCoreChecksPassAndHonorsRequireGemini(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub broker")
	}
	dir := t.TempDir()
	brokerPath := filepath.Join(dir, "broker-stub")
	bankPath := filepath.Join(dir, "bank-stub")
	verifierPath := filepath.Join(dir, "verifier-stub")
	compatPath := filepath.Join(dir, "dc-compat-stub")

	probe := passingProbeJSONForGOOS()
	brokerScript := "#!/bin/sh\nwhile IFS= read -r line; do\n  id=$(printf '%s' \"$line\" | sed -n 's/.*\"id\":\"\\([^\"]*\\)\".*/\\1/p')\n  printf '{\"id\":\"%s\",\"ok\":true,\"result\":%s}\\n' \"$id\" '" + probe + "'\ndone\n"
	writeExecutableStub(t, brokerPath, brokerScript)
	writeExecutableStub(t, bankPath, "#!/bin/sh\nexit 0\n")
	writeExecutableStub(t, verifierPath, "#!/bin/sh\nexit 0\n")
	compatScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
cat >/dev/null
printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"broker","path":"%s","ok":true,"status":"compatible","expected":{"protocol_version":1},"reported":{"protocol_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"bank","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":1},"reported":{"schema_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"verifier","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":2,"evidence_schema_versions":[1]},"reported":{"schema_version":2,"evidence_schema_versions":[1]},"mismatches":[],"missing_fields":[],"detail":"ok"}]}\n'
`, app.CompatProtocolVersion, app.CompatManifestDigest, app.CompatProtocolVersion, app.CompatManifestDigest, brokerPath, bankPath, verifierPath)
	writeExecutableStub(t, compatPath, compatScript)

	t.Setenv(app.EnvCompatBinary, compatPath)
	t.Setenv("GEMINI_API_KEY", "")
	originalArgs := os.Args
	t.Cleanup(func() { os.Args = originalArgs })

	// 1. Without --require-gemini, missing Gemini credential still exits 0 when core checks pass.
	os.Args = []string{
		"jarvis", "doctor",
		"--root", dir,
		"--broker", brokerPath,
		"--bank", bankPath,
		"--verifier", verifierPath,
	}
	raw, err := captureStdout(t, run)
	if err != nil {
		t.Fatalf("expected doctor to succeed without --require-gemini, got err=%v out=%s", err, string(raw))
	}
	var report doctorReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, string(raw))
	}
	if !report.Ready || report.GeminiConfigured {
		t.Fatalf("unexpected report: ready=%v gemini=%v checks=%+v", report.Ready, report.GeminiConfigured, report.Checks)
	}

	// 2. With --require-gemini and no GEMINI_API_KEY, doctor writes JSON and exits 1.
	os.Args = []string{
		"jarvis", "doctor",
		"--root", dir,
		"--broker", brokerPath,
		"--bank", bankPath,
		"--verifier", verifierPath,
		"--require-gemini",
	}
	raw, err = captureStdout(t, run)
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitFailed {
		t.Fatalf("expected exitError(code=%d) with --require-gemini, got err=%v out=%s", exitFailed, err, string(raw))
	}
	var gatedReport doctorReport
	if err := json.Unmarshal(raw, &gatedReport); err != nil {
		t.Fatalf("invalid JSON with --require-gemini: %v\n%s", err, string(raw))
	}
	if gatedReport.GeminiConfigured {
		t.Fatalf("expected gemini_configured=false, got true")
	}

	// 3. With --require-gemini and GEMINI_API_KEY set, doctor exits 0.
	t.Setenv("GEMINI_API_KEY", "test-gemini-key-1234567890")
	raw, err = captureStdout(t, run)
	if err != nil {
		t.Fatalf("expected doctor --require-gemini to pass with GEMINI_API_KEY, got err=%v out=%s", err, string(raw))
	}
	var configuredReport doctorReport
	if err := json.Unmarshal(raw, &configuredReport); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, string(raw))
	}
	if !configuredReport.Ready || !configuredReport.GeminiConfigured {
		t.Fatalf("unexpected configured report: ready=%v gemini=%v", configuredReport.Ready, configuredReport.GeminiConfigured)
	}
}

func TestRequireGeminiRejectedOnOtherCommands(t *testing.T) {
	originalArgs := os.Args
	os.Args = []string{"jarvis", "catalog", "--root", t.TempDir(), "--require-gemini"}
	t.Cleanup(func() { os.Args = originalArgs })

	err := run()
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != exitUsage {
		t.Fatalf("expected exitUsage for --require-gemini on catalog, got %v", err)
	}
}
