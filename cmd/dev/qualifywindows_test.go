package main

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDefaultWindowsQualifyArgs(t *testing.T) {
	got := defaultWindowsQualifyArgs(nil)
	want := []string{"--n", "20", "--tenants", "north,south", "--scenario", "balance"}
	if !slices.Equal(got, want) {
		t.Fatalf("defaultWindowsQualifyArgs(nil) = %v, want %v", got, want)
	}
	for _, scenario := range []string{"denial", "overlay", "missing-control", "duplicate-control"} {
		custom := []string{"--n", "1", "--tenants", "north,south", "--scenario", scenario}
		if got := defaultWindowsQualifyArgs(custom); !slices.Equal(got, custom) {
			t.Fatalf("defaultWindowsQualifyArgs(%s) = %v, want %v", scenario, got, custom)
		}
	}
}

func TestResolveWindowsBrokerArg(t *testing.T) {
	if got := resolveWindowsBrokerArg("/repo", nil); got != filepath.Join("/repo", "build", "manvi-desktop.exe") {
		t.Fatalf("default broker = %q", got)
	}
	if got := resolveWindowsBrokerArg("/repo", []string{"--broker", "C:\\custom\\broker.exe"}); got != "C:\\custom\\broker.exe" {
		t.Fatalf("flag broker = %q", got)
	}
	if got := resolveWindowsBrokerArg("/repo", []string{"--broker=C:\\eq\\broker.exe"}); got != "C:\\eq\\broker.exe" {
		t.Fatalf("eq broker = %q", got)
	}
}

func TestValidateWindowsProbeOutput(t *testing.T) {
	validHook := `{"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"wgc_d3d11","state":"not_tested"},"external_input":{"implementation":"win32_ll_hook","state":"available","continuous":true}}`
	probe, err := validateWindowsProbeOutput([]byte(validHook))
	if err != nil {
		t.Fatalf("validHook failed: %v", err)
	}
	if !probe.ExternalInput.Continuous || probe.ExternalInput.Implementation != "win32_ll_hook" {
		t.Fatalf("unexpected probe: %+v", probe)
	}

	validFallback := `{"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"gdi_print_window","state":"not_tested"},"external_input":{"implementation":"bounded_last_input_tick","state":"available","continuous":false}}`
	if _, err := validateWindowsProbeOutput([]byte(validFallback)); err != nil {
		t.Fatalf("validFallback failed: %v", err)
	}

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"bad json", `{not-json`, "parse windows broker probe JSON"},
		{"wrong platform", `{"platform":"linux"}`, "expected platform=windows"},
		{"uia unavailable", `{"platform":"windows","accessibility":{"backend":"uia","state":"unavailable"},"screen_capture":{"backend":"wgc_d3d11"},"external_input":{"state":"available"}}`, "UI Automation unavailable"},
		{"unknown capture", `{"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"unknown"},"external_input":{"state":"available"}}`, "unexpected Windows capture backend"},
		{"guard unavailable", `{"platform":"windows","accessibility":{"backend":"uia","state":"available"},"screen_capture":{"backend":"wgc_d3d11"},"external_input":{"implementation":"bounded_last_input_tick","state":"unavailable"}}`, "external-input guard unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateWindowsProbeOutput([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRunQualifyWindowsRefusesNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks non-Windows refusal")
	}
	err := runQualifyWindows(context.Background(), t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "qualify-windows requires Windows") {
		t.Fatalf("expected non-Windows refusal, got: %v", err)
	}
}
