package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeJarvisStub(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDoctorRefusesStaleCompanionBinariesDespiteRegularFiles verifies that
// App.Doctor() no longer treats os.Stat regular files as compatible and
// refuses stale broker, bank, and verifier binaries reported by dc-compat.
func TestDoctorRefusesStaleCompanionBinariesDespiteRegularFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	dir := t.TempDir()
	broker := writeJarvisStub(t, dir, "manvi-desktop", `exit 0`)
	bank := writeJarvisStub(t, dir, "jarvis-bank", `exit 0`)
	verifier := writeJarvisStub(t, dir, "dcverify", `exit 0`)

	compatStub := writeJarvisStub(t, dir, "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
cat >/dev/null
printf '{"ok":false,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"broker","path":"%s","ok":false,"status":"stale","expected":{"protocol_version":1},"reported":{"protocol_version":0},"mismatches":[{"field":"protocol_version","expected":1,"reported":0}],"missing_fields":[],"detail":"manvi-desktop incompatible: protocol_version reported 0 (expected 1)","remediation":"Rebuild manvi-desktop."},{"name":"bank","path":"%s","ok":false,"status":"stale","expected":{"schema_version":1},"reported":{"schema_version":0},"mismatches":[{"field":"schema_version","expected":1,"reported":0}],"missing_fields":[],"detail":"bank incompatible: schema_version reported 0 (expected 1)","remediation":"Rebuild jarvis-bank."},{"name":"verifier","path":"%s","ok":false,"status":"mixed_schema","expected":{"schema_version":2,"evidence_schema_versions":[1]},"reported":{"schema_version":2,"evidence_schema_versions":[0]},"mismatches":[{"field":"evidence_schema_versions","expected":[1],"reported":[0]}],"missing_fields":[],"detail":"dcverify incompatible: evidence_schema_versions reported [0] (expected [1])","remediation":"Rebuild dcverify."}]}\n'
`, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, broker, bank, verifier))

	t.Setenv(envCompatBinary, compatStub)

	a, err := New(t.Context(), Config{
		Root:     dir,
		Broker:   broker,
		Bank:     bank,
		Verifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	diag := a.Doctor(t.Context())
	if diag.Ready {
		t.Fatal("expected Ready=false when companion binaries are stale")
	}
	for _, name := range []string{"broker", "bank", "verifier"} {
		if diag.Binaries[name] {
			t.Errorf("expected Binaries[%q]=false for stale binary", name)
		}
	}
	binCheck := checkByID(t, diag.Checks, "binaries")
	if binCheck.Status != DiagnosticStatusFail {
		t.Fatalf("expected binaries check fail, got %+v", binCheck)
	}
	for _, want := range []string{
		"protocol_version: expected=1 reported=0",
		"schema_version: expected=1 reported=0",
		"evidence_schema_versions: expected=[1] reported=[0]",
	} {
		if !strings.Contains(binCheck.Detail, want) {
			t.Errorf("binaries check detail missing %q: %s", want, binCheck.Detail)
		}
	}
}

// TestDoctorRefusesStaleAndMissingCompatVerifier verifies that App.Doctor()
// fails closed when dc-compat reports a mismatched manifest_digest or is missing.
func TestDoctorRefusesStaleAndMissingCompatVerifier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}

	t.Run("stale_manifest_digest", func(t *testing.T) {
		dir := t.TempDir()
		broker := writeJarvisStub(t, dir, "manvi-desktop", `exit 0`)
		bank := writeJarvisStub(t, dir, "jarvis-bank", `exit 0`)
		verifier := writeJarvisStub(t, dir, "dcverify", `exit 0`)
		staleCompat := writeJarvisStub(t, dir, "dc-compat", fmt.Sprintf(`
printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.4","protocol_version":%d,"manifest_digest":"deadbeef"}\n'
`, compatProtocolVersion))
		t.Setenv(envCompatBinary, staleCompat)

		a, err := New(t.Context(), Config{Root: dir, Broker: broker, Bank: bank, Verifier: verifier})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		diag := a.Doctor(t.Context())
		if diag.Ready {
			t.Fatal("expected Ready=false when dc-compat manifest_digest is stale")
		}
		if !strings.Contains(diag.CompatError, "stale `dc-compat` verifier") {
			t.Fatalf("unexpected CompatError: %q", diag.CompatError)
		}
		binCheck := checkByID(t, diag.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "stale `dc-compat` verifier") {
			t.Fatalf("unexpected binaries check: %+v", binCheck)
		}
	})

	t.Run("missing_verifier", func(t *testing.T) {
		dir := t.TempDir()
		broker := writeJarvisStub(t, dir, "manvi-desktop", `exit 0`)
		bank := writeJarvisStub(t, dir, "jarvis-bank", `exit 0`)
		verifier := writeJarvisStub(t, dir, "dcverify", `exit 0`)
		t.Setenv(envCompatBinary, "")
		t.Setenv("PATH", t.TempDir())

		a, err := New(t.Context(), Config{Root: dir, Broker: broker, Bank: bank, Verifier: verifier})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		diag := a.Doctor(t.Context())
		if diag.Ready {
			t.Fatal("expected Ready=false when dc-compat is missing")
		}
		binCheck := checkByID(t, diag.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "dc-compat") {
			t.Fatalf("unexpected binaries check: %+v", binCheck)
		}
	})
}

// TestDoctorAcceptsCompatibleBinariesViaSharedVerifier verifies the happy path
// when dc-compat matches the pinned manifest digest and all binaries pass.
func TestDoctorAcceptsCompatibleBinariesViaSharedVerifier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs require unix")
	}
	dir := t.TempDir()
	broker := writeJarvisStub(t, dir, "manvi-desktop", `exit 0`)
	bank := writeJarvisStub(t, dir, "jarvis-bank", `exit 0`)
	verifier := writeJarvisStub(t, dir, "dcverify", `exit 0`)
	compatStub := writeJarvisStub(t, dir, "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
cat >/dev/null
printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"broker","path":"%s","ok":true,"status":"compatible","expected":{"protocol_version":1},"reported":{"protocol_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"bank","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":1},"reported":{"schema_version":1},"mismatches":[],"missing_fields":[],"detail":"ok"},{"name":"verifier","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":2,"evidence_schema_versions":[1]},"reported":{"schema_version":2,"evidence_schema_versions":[1]},"mismatches":[],"missing_fields":[],"detail":"ok"}]}\n'
`, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, broker, bank, verifier))
	t.Setenv(envCompatBinary, compatStub)

	a, err := New(t.Context(), Config{Root: dir, Broker: broker, Bank: bank, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	diag := a.Doctor(t.Context())
	if diag.CompatError != "" {
		t.Fatalf("unexpected CompatError: %q", diag.CompatError)
	}
	for _, name := range []string{"broker", "bank", "verifier"} {
		if !diag.Binaries[name] {
			t.Errorf("expected Binaries[%q]=true", name)
		}
	}
	binCheck := checkByID(t, diag.Checks, "binaries")
	if binCheck.Status != DiagnosticStatusPass {
		t.Fatalf("expected binaries check pass, got %+v", binCheck)
	}
}
