package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeDoctorStub(t *testing.T, dir, name, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stubs are not supported on Windows")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", name, err)
	}
	return path
}

func newHealthyDoctorStubs(t *testing.T) (dir, brokerPath, bankPath, verifierPath string) {
	t.Helper()
	dir = t.TempDir()
	brokerPath = writeDoctorStub(t, dir, "manvi-desktop", `#!/bin/sh
if [ "$1" = "probe" ]; then
  printf '%s\n' '{"id":"probe","ok":true,"result":{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}}'
  exit 0
fi
exit 1
`)
	bankPath = writeDoctorStub(t, dir, "jarvis-bank", `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '%s\n' '{"ok":true,"id":"jarvis-bank","component":"jarvis-bank","version":"0.1.0","schema_version":1}'
  exit 0
fi
exit 1
`)
	verifierPath = writeDoctorStub(t, dir, "dcverify", `#!/bin/sh
if [ "$1" = "health" ]; then
  printf '%s\n' '{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.2.5","verifier":"dc-verify","schema_version":2,"evidence_schema_versions":[1]}'
  exit 0
fi
exit 1
`)
	return dir, brokerPath, bankPath, verifierPath
}

func newDoctorTestApp(t *testing.T, cfg Config) *App {
	t.Helper()
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestAppDoctorValidatesCompanionBinaryHandshakes(t *testing.T) {
	dir, brokerPath, bankPath, verifierPath := newHealthyDoctorStubs(t)
	root := t.TempDir()

	t.Run("accepts all valid companion binaries", func(t *testing.T) {
		a := newDoctorTestApp(t, Config{Root: root, Broker: brokerPath, Bank: bankPath, Verifier: verifierPath})

		d := a.Doctor(context.Background())
		for _, name := range []string{"broker", "bank", "verifier"} {
			if !d.Binaries[name] {
				t.Fatalf("expected binary %s=true, got binaries=%+v errors=%+v", name, d.Binaries, d.BinaryErrors)
			}
		}
		if len(d.BinaryErrors) != 0 {
			t.Fatalf("expected no binary errors, got %+v", d.BinaryErrors)
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusPass {
			t.Fatalf("expected binaries check pass, got %+v", binCheck)
		}
	})

	t.Run("rejects plain regular file that is not an executable handshake binary", func(t *testing.T) {
		plainFile := filepath.Join(dir, "plain-verifier")
		if err := os.WriteFile(plainFile, []byte("not a binary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		a := newDoctorTestApp(t, Config{Root: root, Broker: brokerPath, Bank: bankPath, Verifier: plainFile})

		d := a.Doctor(context.Background())
		if d.Binaries["verifier"] {
			t.Fatalf("expected plain regular file verifier to be rejected")
		}
		if d.Ready {
			t.Fatalf("expected Ready=false when verifier is a plain regular file")
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, plainFile) {
			t.Fatalf("expected binaries check fail citing %s, got %+v", plainFile, binCheck)
		}
	})

	t.Run("rejects stale verifier schema_version", func(t *testing.T) {
		staleVerifier := writeDoctorStub(t, dir, "dcverify-stale", `#!/bin/sh
if [ "$1" = "health" ]; then
  printf '%s\n' '{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.1.0","verifier":"dc-verify","schema_version":1,"evidence_schema_versions":[1]}'
  exit 0
fi
exit 1
`)
		a := newDoctorTestApp(t, Config{Root: root, Broker: brokerPath, Bank: bankPath, Verifier: staleVerifier})

		d := a.Doctor(context.Background())
		if d.Binaries["verifier"] || d.Ready {
			t.Fatalf("expected stale verifier to fail: binaries=%+v ready=%v", d.Binaries, d.Ready)
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "schema_version=1 (expected 2)") || !strings.Contains(binCheck.Detail, staleVerifier) {
			t.Fatalf("unexpected binaries check for stale verifier: %+v", binCheck)
		}
	})

	t.Run("rejects mixed-schema verifier missing expected evidence schema version", func(t *testing.T) {
		mixedVerifier := writeDoctorStub(t, dir, "dcverify-mixed", `#!/bin/sh
if [ "$1" = "health" ]; then
  printf '%s\n' '{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.2.5","verifier":"dc-verify","schema_version":2,"evidence_schema_versions":[99]}'
  exit 0
fi
exit 1
`)
		a := newDoctorTestApp(t, Config{Root: root, Broker: brokerPath, Bank: bankPath, Verifier: mixedVerifier})

		d := a.Doctor(context.Background())
		if d.Binaries["verifier"] || d.Ready {
			t.Fatalf("expected mixed verifier to fail: binaries=%+v ready=%v", d.Binaries, d.Ready)
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "evidence_schema_versions=[99] (expected 1)") {
			t.Fatalf("unexpected binaries check for mixed verifier: %+v", binCheck)
		}
	})

	t.Run("rejects stale broker protocol_version", func(t *testing.T) {
		staleBroker := writeDoctorStub(t, dir, "manvi-desktop-stale", `#!/bin/sh
if [ "$1" = "probe" ]; then
  printf '%s\n' '{"id":"probe","ok":true,"result":{"protocol_version":99,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}}'
  exit 0
fi
exit 1
`)
		a := newDoctorTestApp(t, Config{Root: root, Broker: staleBroker, Bank: bankPath, Verifier: verifierPath})

		d := a.Doctor(context.Background())
		if d.Binaries["broker"] || d.Ready {
			t.Fatalf("expected stale broker to fail: binaries=%+v ready=%v", d.Binaries, d.Ready)
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "protocol_version=99 (expected 1)") || !strings.Contains(binCheck.Detail, staleBroker) {
			t.Fatalf("unexpected binaries check for stale broker: %+v", binCheck)
		}
	})

	t.Run("rejects stale bank schema_version", func(t *testing.T) {
		staleBank := writeDoctorStub(t, dir, "jarvis-bank-stale", `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '%s\n' '{"ok":true,"id":"jarvis-bank","component":"jarvis-bank","version":"0.0.1","schema_version":2}'
  exit 0
fi
exit 1
`)
		a := newDoctorTestApp(t, Config{Root: root, Broker: brokerPath, Bank: staleBank, Verifier: verifierPath})

		d := a.Doctor(context.Background())
		if d.Binaries["bank"] || d.Ready {
			t.Fatalf("expected stale bank to fail: binaries=%+v ready=%v", d.Binaries, d.Ready)
		}
		binCheck := checkByID(t, d.Checks, "binaries")
		if binCheck.Status != DiagnosticStatusFail || !strings.Contains(binCheck.Detail, "schema_version=2 (expected 1)") || !strings.Contains(binCheck.Detail, staleBank) {
			t.Fatalf("unexpected binaries check for stale bank: %+v", binCheck)
		}
	})
}

func TestDoctorVerifierConstantsMatchCanonicalManifestWhenPresent(t *testing.T) {
	manifestPath := filepath.Join("..", "..", "..", "DevCouncil", "protocols", "schema-versions", "v1.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Skipf("sibling canonical manifest not present at %s: %v", manifestPath, err)
	}
	var manifest struct {
		DCVerify struct {
			SchemaVersion         int `json:"schema_version"`
			EvidenceSchemaVersion int `json:"evidence_schema_version"`
		} `json:"dc_verify"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse %s: %v", manifestPath, err)
	}
	if expectedVerifierSchemaVersion != manifest.DCVerify.SchemaVersion {
		t.Errorf("expectedVerifierSchemaVersion=%d, manifest=%d", expectedVerifierSchemaVersion, manifest.DCVerify.SchemaVersion)
	}
	if expectedVerifierEvidenceSchemaVersion != manifest.DCVerify.EvidenceSchemaVersion {
		t.Errorf("expectedVerifierEvidenceSchemaVersion=%d, manifest=%d", expectedVerifierEvidenceSchemaVersion, manifest.DCVerify.EvidenceSchemaVersion)
	}
}
