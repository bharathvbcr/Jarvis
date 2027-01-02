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
	if got := checkByID(t, d.Checks, "gusset"); got.Status != DiagnosticStatusFail || got.Scope != DiagnosticScopeCore || got.Label != "FFI runtime (gusset)" {
		t.Fatalf("gusset not_linked on darwin must be fail/core, got %+v", got)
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

func TestFinalizeDiagnosticNotLinkedGussetByPlatform(t *testing.T) {
	darwinNotLinked := finalizeDiagnostic(Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted"}}`),
		Qualification:    "not_tested",
	})
	if darwinNotLinked.Ready {
		t.Fatalf("expected Ready=false on darwin when gusset is not_linked, got checks=%+v", darwinNotLinked.Checks)
	}
	if got := checkByID(t, darwinNotLinked.Checks, "gusset"); got.Status != DiagnosticStatusFail {
		t.Fatalf("darwin gusset = %+v, want fail", got)
	}

	linuxNotLinked := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: true,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
		Qualification:    "not_tested",
	})
	if linuxNotLinked.Ready {
		t.Fatalf("expected Ready=false on linux when gusset is not_linked, got checks=%+v", linuxNotLinked.Checks)
	}
	if got := checkByID(t, linuxNotLinked.Checks, "gusset"); got.Status != DiagnosticStatusFail {
		t.Fatalf("linux gusset = %+v, want fail", got)
	}

	windowsNotLinked := finalizeDiagnostic(Diagnostic{
		Platform:         "windows",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"windows","accessibility":{"state":"available"},"screen_capture":{"state":"available"}}`),
		Qualification:    "not_tested",
	})
	if !windowsNotLinked.Ready {
		t.Fatalf("expected Ready=true on windows when gusset is not_linked, got checks=%+v", windowsNotLinked.Checks)
	}
	if got := checkByID(t, windowsNotLinked.Checks, "gusset"); got.Status != DiagnosticStatusWarn {
		t.Fatalf("windows gusset = %+v, want warn", got)
	}

	darwinReadyNoGemini := finalizeDiagnostic(Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "ok",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted"}}`),
		Qualification:    "not_tested",
	})
	if !darwinReadyNoGemini.Ready {
		t.Fatalf("expected Ready=true on darwin when gusset is ok and only discovery check warns, got checks=%+v", darwinReadyNoGemini.Checks)
	}
	if got := checkByID(t, darwinReadyNoGemini.Checks, "gusset"); got.Status != DiagnosticStatusPass {
		t.Fatalf("darwin gusset = %+v, want pass", got)
	}
	if got := checkByID(t, darwinReadyNoGemini.Checks, "gemini_credential"); got.Status != DiagnosticStatusWarn {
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

func TestPermissionChecksWindowsAndFallbackPlatforms(t *testing.T) {
	tests := []struct {
		name              string
		platform          string
		probeOK           bool
		accessibility     string
		screenCapture     string
		wantAXStatus      string
		wantAXDetail      string
		wantAXRemediation string
		wantSCStatus      string
		wantSCDetail      string
		wantSCRemediation string
	}{
		{
			name:          "windows ready states",
			platform:      "windows",
			probeOK:       true,
			accessibility: " available ",
			screenCapture: "GRANTED",
			wantAXStatus:  DiagnosticStatusPass,
			wantAXDetail:  "Windows UI Automation accessibility is available.",
			wantSCStatus:  DiagnosticStatusPass,
			wantSCDetail:  "Windows screen capture is available.",
		},
		{
			name:              "windows screen capture not_tested warns while accessibility fails",
			platform:          "Windows",
			probeOK:           true,
			accessibility:     "not_tested",
			screenCapture:     " not_tested ",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Windows UI Automation state is not_tested.",
			wantAXRemediation: accessibilityRemediation("windows"),
			wantSCStatus:      DiagnosticStatusWarn,
			wantSCDetail:      "Windows GDI window capture is present but not yet qualified.",
			wantSCRemediation: screenCaptureRemediation("windows"),
		},
		{
			name:              "windows empty states use default unavailable detail",
			platform:          "windows",
			probeOK:           true,
			accessibility:     "",
			screenCapture:     "   ",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Windows UI Automation accessibility is unavailable.",
			wantAXRemediation: accessibilityRemediation("windows"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "Windows screen capture is unavailable.",
			wantSCRemediation: screenCaptureRemediation("windows"),
		},
		{
			name:              "windows non-empty failure states format detail",
			platform:          "windows",
			probeOK:           true,
			accessibility:     "blocked",
			screenCapture:     "denied",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Windows UI Automation state is blocked.",
			wantAXRemediation: accessibilityRemediation("windows"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "Windows screen capture state is denied.",
			wantSCRemediation: screenCaptureRemediation("windows"),
		},
		{
			name:              "windows broker probe failure",
			platform:          "windows",
			probeOK:           false,
			accessibility:     "available",
			screenCapture:     "available",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Accessibility status could not be checked because the broker probe failed.",
			wantAXRemediation: accessibilityRemediation("windows"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "Screen capture status could not be checked because the broker probe failed.",
			wantSCRemediation: screenCaptureRemediation("windows"),
		},
		{
			name:          "unknown platform ready states format dynamic detail",
			platform:      "freebsd",
			probeOK:       true,
			accessibility: "enabled",
			screenCapture: "available",
			wantAXStatus:  DiagnosticStatusPass,
			wantAXDetail:  "Accessibility is enabled.",
			wantSCStatus:  DiagnosticStatusPass,
			wantSCDetail:  "Screen capture is available.",
		},
		{
			name:              "unknown platform empty states use default unavailable detail",
			platform:          "freebsd",
			probeOK:           true,
			accessibility:     "",
			screenCapture:     "",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Accessibility permission or service is unavailable.",
			wantAXRemediation: accessibilityRemediation("freebsd"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "Screen capture is unavailable.",
			wantSCRemediation: screenCaptureRemediation("freebsd"),
		},
		{
			name:              "unknown platform non-empty failure states format detail",
			platform:          "plan9",
			probeOK:           true,
			accessibility:     "restricted",
			screenCapture:     "unsupported",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "Accessibility state is restricted.",
			wantAXRemediation: accessibilityRemediation("plan9"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "Screen capture state is unsupported.",
			wantSCRemediation: screenCaptureRemediation("plan9"),
		},
		{
			name:              "macos accepts only granted and quotes other failure states",
			platform:          "macos",
			probeOK:           true,
			accessibility:     "enabled",
			screenCapture:     "available",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      `macOS Accessibility permission state is "enabled".`,
			wantAXRemediation: accessibilityRemediation("darwin"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      `macOS Screen Recording permission state is "available".`,
			wantSCRemediation: screenCaptureRemediation("darwin"),
		},
		{
			name:              "linux non-empty failure states preserve distinct detail formats",
			platform:          "linux",
			probeOK:           true,
			accessibility:     "disabled",
			screenCapture:     "wayland",
			wantAXStatus:      DiagnosticStatusFail,
			wantAXDetail:      "AT-SPI desktop accessibility is disabled.",
			wantAXRemediation: accessibilityRemediation("linux"),
			wantSCStatus:      DiagnosticStatusFail,
			wantSCDetail:      "X11 window capture state is wayland.",
			wantSCRemediation: screenCaptureRemediation("linux"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var probe brokerProbePayload
			probe.Accessibility.State = tc.accessibility
			probe.ScreenCapture.State = tc.screenCapture

			ax := checkAccessibility(tc.platform, probe, tc.probeOK)
			if ax.ID != "accessibility" || ax.Label != "Accessibility" || ax.Scope != DiagnosticScopeCore {
				t.Fatalf("unexpected accessibility metadata: %+v", ax)
			}
			if ax.Status != tc.wantAXStatus || ax.Detail != tc.wantAXDetail || ax.Remediation != tc.wantAXRemediation {
				t.Errorf("checkAccessibility(%q, %q, %v) = %+v, want status=%q detail=%q remediation=%q",
					tc.platform, tc.accessibility, tc.probeOK, ax, tc.wantAXStatus, tc.wantAXDetail, tc.wantAXRemediation)
			}

			sc := checkScreenCapture(tc.platform, probe, tc.probeOK)
			if sc.ID != "screen_capture" || sc.Label != "Screen capture" || sc.Scope != DiagnosticScopeCore {
				t.Fatalf("unexpected screen_capture metadata: %+v", sc)
			}
			if sc.Status != tc.wantSCStatus || sc.Detail != tc.wantSCDetail || sc.Remediation != tc.wantSCRemediation {
				t.Errorf("checkScreenCapture(%q, %q, %v) = %+v, want status=%q detail=%q remediation=%q",
					tc.platform, tc.screenCapture, tc.probeOK, sc, tc.wantSCStatus, tc.wantSCDetail, tc.wantSCRemediation)
			}
		})
	}
}

func TestFinalizeDiagnosticWindowsNotTestedScreenCaptureStaysReady(t *testing.T) {
	d := finalizeDiagnostic(Diagnostic{
		Platform:         "windows",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"windows","accessibility":{"state":"available"},"screen_capture":{"state":"not_tested"}}`),
		Qualification:    "not_tested",
	})

	if !d.Ready {
		t.Fatalf("expected Ready=true when Windows screen_capture is warn (not_tested), got checks=%+v", d.Checks)
	}
	ax := checkByID(t, d.Checks, "accessibility")
	if ax.Status != DiagnosticStatusPass {
		t.Fatalf("accessibility = %+v, want pass", ax)
	}
	sc := checkByID(t, d.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusWarn || sc.Detail != "Windows GDI window capture is present but not yet qualified." {
		t.Fatalf("screen_capture = %+v, want warn with Windows GDI detail", sc)
	}
}

func TestCheckGussetLabelsAndDetails(t *testing.T) {
	tests := []struct {
		name       string
		gusset     string
		wantStatus string
		wantDetail string
	}{
		{
			name:       "ok",
			gusset:     "ok",
			wantStatus: DiagnosticStatusPass,
			wantDetail: "Go-Rust FFI runtime self-test passed.",
		},
		{
			name:       "not_linked",
			gusset:     "not_linked",
			wantStatus: DiagnosticStatusWarn,
			wantDetail: "Go-Rust FFI runtime is not linked in this cgo-off build.",
		},
		{
			name:       "empty",
			gusset:     "",
			wantStatus: DiagnosticStatusFail,
			wantDetail: "FFI runtime status unavailable.",
		},
		{
			name:       "failure_preserves_raw_error",
			gusset:     "failed: self-test panicked",
			wantStatus: DiagnosticStatusFail,
			wantDetail: "failed: self-test panicked",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := checkGusset(Diagnostic{Gusset: tc.gusset})
			if got.ID != "gusset" {
				t.Errorf("ID = %q, want %q", got.ID, "gusset")
			}
			if got.Label != "FFI runtime (gusset)" {
				t.Errorf("Label = %q, want %q", got.Label, "FFI runtime (gusset)")
			}
			if got.Scope != DiagnosticScopeCore {
				t.Errorf("Scope = %q, want %q", got.Scope, DiagnosticScopeCore)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", got.Status, tc.wantStatus)
			}
			if got.Detail != tc.wantDetail {
				t.Errorf("Detail = %q, want %q", got.Detail, tc.wantDetail)
			}
			for _, field := range []string{got.Label, got.Detail, got.Remediation} {
				if strings.Contains(strings.ToLower(field), "policy engine") {
					t.Errorf("checkGusset(%q) must not mention policy engine, got %q", tc.gusset, field)
				}
			}
		})
	}
}

func TestFinalizeDiagnosticLinuxWaylandReadyAndFailure(t *testing.T) {
	passing := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "ok",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"wayland","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"xdg_portal_pipewire","scope":"private_window","state":"available"}}`),
		Qualification:    "not_tested",
	})
	if !passing.Ready {
		t.Fatalf("expected wayland passing diagnostic to be ready: %+v", passing.Checks)
	}
	sc := checkByID(t, passing.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusPass || !strings.Contains(sc.Detail, "Wayland portal/PipeWire") {
		t.Fatalf("unexpected wayland screen_capture check: %+v", sc)
	}

	failing := finalizeDiagnostic(Diagnostic{
		Platform:         "linux",
		Architecture:     "amd64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "ok",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"wayland","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"xdg_portal_pipewire","scope":"private_window","state":"unavailable"}}`),
		Qualification:    "not_tested",
	})
	if failing.Ready {
		t.Fatal("expected failing wayland diagnostic to have Ready=false")
	}
	scFail := checkByID(t, failing.Checks, "screen_capture")
	if scFail.Status != DiagnosticStatusFail || !strings.Contains(scFail.Remediation, "xdg-desktop-portal") || !strings.Contains(scFail.Remediation, "PipeWire") {
		t.Fatalf("unexpected wayland screen_capture failure check: %+v", scFail)
	}
}

func TestFinalizeDiagnosticWindowsWGCAndUIAReadyAndFailure(t *testing.T) {
	passing := finalizeDiagnostic(Diagnostic{
		Platform:         "windows",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"wgc_d3d11","scope":"window","state":"available"}}`),
		Qualification:    "not_tested",
	})
	if !passing.Ready {
		t.Fatalf("expected windows WGC/UIA passing diagnostic to be ready: %+v", passing.Checks)
	}
	ax := checkByID(t, passing.Checks, "accessibility")
	if ax.Status != DiagnosticStatusPass {
		t.Fatalf("accessibility = %+v, want pass", ax)
	}
	sc := checkByID(t, passing.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusPass || !strings.Contains(sc.Detail, "WGC/D3D11") {
		t.Fatalf("unexpected windows WGC screen_capture check: %+v", sc)
	}

	failing := finalizeDiagnostic(Diagnostic{
		Platform:         "windows",
		Architecture:     "arm64",
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:           "not_linked",
		GeminiConfigured: false,
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"wgc_d3d11","scope":"window","state":"unavailable"}}`),
		Qualification:    "not_tested",
	})
	if failing.Ready {
		t.Fatal("expected failing windows WGC diagnostic to have Ready=false")
	}
	scFail := checkByID(t, failing.Checks, "screen_capture")
	if scFail.Status != DiagnosticStatusFail || !strings.Contains(scFail.Detail, "WGC/D3D11") || !strings.Contains(scFail.Remediation, "WGC/D3D11") {
		t.Fatalf("unexpected windows WGC screen_capture failure check: %+v", scFail)
	}
}

// The pinned broker answers a Wayland session with session "x11" and an
// unavailable x11_get_image backend. Doctor must not turn that into readiness
// or point at a portal backend the broker does not have.
func TestFinalizeDiagnosticPinnedX11BrokerOnWaylandIsNotReady(t *testing.T) {
	diag := finalizeDiagnostic(Diagnostic{
		Platform:      "linux",
		Architecture:  "amd64",
		Binaries:      map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:        "ok",
		Broker:        json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","scope":"unoccluded_window","state":"unavailable"}}`),
		Qualification: "not_tested",
	})
	if diag.Ready {
		t.Fatal("doctor reported ready on a Wayland session the pinned broker refuses")
	}
	sc := checkByID(t, diag.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusFail || !strings.Contains(sc.Remediation, "does not support window capture in Wayland") {
		t.Fatalf("screen_capture = %+v", sc)
	}
}

func TestFinalizeDiagnosticWaylandScreencastPortalDetails(t *testing.T) {
	failing := finalizeDiagnostic(Diagnostic{
		Platform:      "linux",
		Architecture:  "amd64",
		Binaries:      map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:        "ok",
		Broker:        json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"wayland","wayland_portal":{"backend":"xdg_desktop_portal","screen_cast":"available","remote_desktop":"available","global_shortcuts":"unavailable","pipewire":"available","stream_reader":"unavailable","grant_state":"no_grant","unattended_input":"refused_without_grant"},"accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"xdg_desktop_portal_screencast","scope":"private_window","state":"unavailable"}}`),
		Qualification: "not_tested",
	})
	if failing.Ready {
		t.Fatal("expected Wayland with unavailable xdg_desktop_portal_screencast to have Ready=false")
	}
	sc := checkByID(t, failing.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusFail {
		t.Fatalf("screen_capture status = %q, want fail", sc.Status)
	}
	for _, want := range []string{"xdg_desktop_portal_screencast", "wayland_portal.stream_reader=unavailable", "screen_cast=available", "pipewire=available"} {
		if !strings.Contains(sc.Detail, want) {
			t.Errorf("screen_capture detail %q missing %q", sc.Detail, want)
		}
	}
	if !strings.Contains(sc.Remediation, "stream_reader") || !strings.Contains(sc.Remediation, "X11") {
		t.Errorf("unexpected Wayland remediation: %q", sc.Remediation)
	}

	passing := finalizeDiagnostic(Diagnostic{
		Platform:      "linux",
		Architecture:  "amd64",
		Binaries:      map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:        "ok",
		Broker:        json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"wayland","wayland_portal":{"backend":"xdg_desktop_portal","screen_cast":"available","pipewire":"available","stream_reader":"available"},"accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"xdg_desktop_portal_screencast","scope":"private_window","state":"available","pre_encode_password_masking":true}}`),
		Qualification: "not_tested",
	})
	if !passing.Ready {
		t.Fatalf("expected available xdg_desktop_portal_screencast to be ready: %+v", passing.Checks)
	}
	scPass := checkByID(t, passing.Checks, "screen_capture")
	if scPass.Status != DiagnosticStatusPass || !strings.Contains(scPass.Detail, "Pre-encode password masking is enabled.") {
		t.Fatalf("unexpected passing Wayland screen_capture check: %+v", scPass)
	}
}

func TestFinalizeDiagnosticWindowsWGCPreEncodeMaskingAndOCR(t *testing.T) {
	diag := finalizeDiagnostic(Diagnostic{
		Platform:      "windows",
		Architecture:  "amd64",
		Binaries:      map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:        "not_linked",
		Broker:        json.RawMessage(`{"protocol_version":1,"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"wgc_d3d11","scope":"window","state":"not_tested","pre_encode_password_masking":true},"ocr":{"backend":"windows_media_ocr","state":"available"}}`),
		Qualification: "not_tested",
	})
	if !diag.Ready {
		t.Fatalf("expected Windows WGC not_tested + OCR available to be ready: %+v", diag.Checks)
	}
	sc := checkByID(t, diag.Checks, "screen_capture")
	if sc.Status != DiagnosticStatusWarn || !strings.Contains(sc.Detail, "WGC/D3D11") || !strings.Contains(sc.Detail, "Pre-encode password masking is enabled.") {
		t.Fatalf("unexpected Windows WGC screen_capture check: %+v", sc)
	}
	ocr := checkByID(t, diag.Checks, "ocr")
	if ocr.Status != DiagnosticStatusPass || ocr.Scope != DiagnosticScopeDiscovery || !strings.Contains(ocr.Detail, "windows_media_ocr") {
		t.Fatalf("unexpected OCR pass check: %+v", ocr)
	}

	linuxUnavailableOCR := finalizeDiagnostic(Diagnostic{
		Platform:      "linux",
		Architecture:  "amd64",
		Binaries:      map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:        "ok",
		Broker:        json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","scope":"unoccluded_window","state":"available","pre_encode_password_masking":true},"ocr":{"backend":"tesseract","state":"unavailable"}}`),
		Qualification: "not_tested",
	})
	if !linuxUnavailableOCR.Ready {
		t.Fatalf("unavailable OCR must not block core Ready=true: %+v", linuxUnavailableOCR.Checks)
	}
	ocrWarn := checkByID(t, linuxUnavailableOCR.Checks, "ocr")
	if ocrWarn.Status != DiagnosticStatusWarn || ocrWarn.Scope != DiagnosticScopeDiscovery || !strings.Contains(ocrWarn.Detail, "tesseract") || !strings.Contains(ocrWarn.Remediation, "tesseract-ocr") {
		t.Fatalf("unexpected OCR warn check: %+v", ocrWarn)
	}
}
