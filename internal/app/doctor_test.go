package app

import (
	"encoding/json"
	"strings"
	"testing"
)

func checkByID(t *testing.T, checks []DiagnosticCheck, id string) DiagnosticCheck {
	t.Helper()
	for _, c := range checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("missing check %q in %+v", id, checks)
	return DiagnosticCheck{}
}

func TestFinalizeDiagnosticMacOSPermissionsAndOrder(t *testing.T) {
	d := finalizeDiagnostic(Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"macos","accessibility":{"state":"denied"},"screen_capture":{"state":"denied","backend":"screencapturekit","scope":"window"}}`),
		Qualification:    "not_tested",
	})

	if d.Ready {
		t.Fatal("expected Ready=false when macOS permissions are denied")
	}

	wantOrder := []string{"binaries", "gusset", "broker_probe", "accessibility", "screen_capture", "gemini_credential"}
	if len(d.Checks) != len(wantOrder) {
		t.Fatalf("got %d checks, want %d", len(d.Checks), len(wantOrder))
	}
	for i, id := range wantOrder {
		if d.Checks[i].ID != id {
			t.Fatalf("check[%d].ID = %q, want %q", i, d.Checks[i].ID, id)
		}
	}

	if got := checkByID(t, d.Checks, "binaries"); got.Status != DiagnosticStatusPass || got.Scope != DiagnosticScopeCore {
		t.Fatalf("binaries = %+v", got)
	}
	if got := checkByID(t, d.Checks, "gusset"); got.Status != DiagnosticStatusWarn || got.Scope != DiagnosticScopeCore {
		t.Fatalf("gusset not_linked must be warn/core, got %+v", got)
	}
	if got := checkByID(t, d.Checks, "broker_probe"); got.Status != DiagnosticStatusPass || got.Scope != DiagnosticScopeCore {
		t.Fatalf("broker_probe = %+v", got)
	}
	ax := checkByID(t, d.Checks, "accessibility")
	if ax.Status != DiagnosticStatusFail || !strings.Contains(ax.Remediation, "JarvisWorkbench.app") || !strings.Contains(ax.Remediation, "Accessibility") {
		t.Fatalf("unexpected macOS accessibility check: %+v", ax)
	}
	sc := checkByID(t, d.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusFail || !strings.Contains(sc.Remediation, "JarvisWorkbench.app") || !strings.Contains(sc.Remediation, "Screen") {
		t.Fatalf("unexpected macOS screen_capture check: %+v", sc)
	}
	gem := checkByID(t, d.Checks, "gemini_credential")
	if gem.Status != DiagnosticStatusWarn || gem.Scope != DiagnosticScopeDiscovery {
		t.Fatalf("unexpected gemini_credential check: %+v", gem)
	}
}

func TestFinalizeDiagnosticMacOSReadyWithNotLinkedGussetAndNoGemini(t *testing.T) {
	d := finalizeDiagnostic(Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted"}}`),
		Qualification:    "not_tested",
	})

	if !d.Ready {
		t.Fatalf("expected Ready=true when all core checks pass or warn, got checks=%+v", d.Checks)
	}
	if got := checkByID(t, d.Checks, "gusset"); got.Status != DiagnosticStatusWarn {
		t.Fatalf("gusset = %+v, want warn", got)
	}
	if got := checkByID(t, d.Checks, "gemini_credential"); got.Status != DiagnosticStatusWarn {
		t.Fatalf("gemini_credential = %+v, want warn", got)
	}
}

func TestFinalizeDiagnosticLinuxStatesAndRemediation(t *testing.T) {
	passing := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "ok",
		GeminiConfigured: true,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
		Qualification:    "not_tested",
	})
	if !passing.Ready {
		t.Fatalf("expected linux passing diagnostic to be ready: %+v", passing.Checks)
	}
	if got := checkByID(t, passing.Checks, "gemini_credential"); got.Status != DiagnosticStatusPass {
		t.Fatalf("expected gemini pass, got %+v", got)
	}

	failing := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": false, "verifier": true},
		Gusset:           "failed: self-test panicked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"disabled"},"screen_capture":{"backend":"x11_get_image","state":"unavailable"}}`),
		Qualification:    "not_tested",
	})
	if failing.Ready {
		t.Fatal("expected failing linux diagnostic to have Ready=false")
	}
	if got := checkByID(t, failing.Checks, "binaries"); got.Status != DiagnosticStatusFail || !strings.Contains(got.Detail, "bank") {
		t.Fatalf("unexpected binaries check: %+v", got)
	}
	if got := checkByID(t, failing.Checks, "gusset"); got.Status != DiagnosticStatusFail {
		t.Fatalf("unexpected gusset check: %+v", got)
	}
	if got := checkByID(t, failing.Checks, "accessibility"); got.Status != DiagnosticStatusFail || !strings.Contains(got.Remediation, "AT-SPI") {
		t.Fatalf("unexpected linux accessibility check: %+v", got)
	}
	if got := checkByID(t, failing.Checks, "screen_capture"); got.Status != DiagnosticStatusFail || !strings.Contains(got.Remediation, "X11") {
		t.Fatalf("unexpected linux screen_capture check: %+v", got)
	}
}

func TestFinalizeDiagnosticBrokerFailureAndBackwardCompatJSON(t *testing.T) {
	d := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": false, "bank": false, "verifier": false},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Error:            "fork/exec build/manvi-desktop: no such file or directory",
		Qualification:    "not_tested",
	})
	if d.Ready {
		t.Fatal("expected Ready=false when broker fails")
	}
	for _, id := range []string{"binaries", "broker_probe", "accessibility", "screen_capture"} {
		if got := checkByID(t, d.Checks, id); got.Status != DiagnosticStatusFail {
			t.Fatalf("check %s = %+v, want fail", id, got)
		}
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"platform", "architecture", "error", "gemini_configured", "binaries", "qualification", "gusset", "ready", "checks"} {
		if _, ok := m[key]; !ok {
			t.Errorf("Diagnostic JSON missing key %q: %s", key, raw)
		}
	}
}
