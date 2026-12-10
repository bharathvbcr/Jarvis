package main

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

func healthyDiagnostic() app.Diagnostic {
	return app.Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Broker:           json.RawMessage(`{"protocol_version":1,"platform":"macos","accessibility":{"state":"granted"},"screen_capture":{"state":"granted","backend":"screencapturekit","scope":"window"}}`),
		GeminiConfigured: false,
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Qualification:    "not_tested",
		Gusset:           "ok",
	}
}

func TestDoctorReadyEvaluatesCorePrerequisites(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*app.Diagnostic)
		want   bool
	}{
		{
			name:   "healthy macOS without gemini",
			mutate: func(*app.Diagnostic) {},
			want:   true,
		},
		{
			name: "healthy linux probe shape",
			mutate: func(d *app.Diagnostic) {
				d.Platform = "linux"
				d.Gusset = "not_linked"
				d.Broker = json.RawMessage(`{"accessibility":{"backend":"atspi","state":"enabled"},"architecture":"aarch64","platform":"linux","protocol_version":1,"qualification":"not_tested","screen_capture":{"backend":"x11_get_image","scope":"unoccluded_window","state":"available"},"session":"x11"}`)
			},
			want: true,
		},
		{
			name: "healthy windows probe shape",
			mutate: func(d *app.Diagnostic) {
				d.Platform = "windows"
				d.Gusset = "not_linked"
				d.Broker = json.RawMessage(`{"accessibility":{"backend":"uia","state":"available"},"platform":"windows","screen_capture":{"backend":"gdi_print_window","scope":"window","state":"not_tested"}}`)
			},
			want: true,
		},
		{
			name: "missing broker binary",
			mutate: func(d *app.Diagnostic) {
				d.Binaries["broker"] = false
			},
			want: false,
		},
		{
			name: "missing verifier binary key",
			mutate: func(d *app.Diagnostic) {
				delete(d.Binaries, "verifier")
			},
			want: false,
		},
		{
			name: "gusset failed",
			mutate: func(d *app.Diagnostic) {
				d.Gusset = "failed: engine panic"
			},
			want: false,
		},
		{
			name: "doctor error populated",
			mutate: func(d *app.Diagnostic) {
				d.Error = "broker executable not found"
			},
			want: false,
		},
		{
			name: "missing broker payload",
			mutate: func(d *app.Diagnostic) {
				d.Broker = nil
			},
			want: false,
		},
		{
			name: "malformed broker payload",
			mutate: func(d *app.Diagnostic) {
				d.Broker = json.RawMessage(`{invalid`)
			},
			want: false,
		},
		{
			name: "macos accessibility denied",
			mutate: func(d *app.Diagnostic) {
				d.Broker = json.RawMessage(`{"accessibility":{"state":"denied"},"screen_capture":{"state":"granted"}}`)
			},
			want: false,
		},
		{
			name: "macos screen capture denied",
			mutate: func(d *app.Diagnostic) {
				d.Broker = json.RawMessage(`{"accessibility":{"state":"granted"},"screen_capture":{"state":"denied"}}`)
			},
			want: false,
		},
		{
			name: "linux accessibility disabled",
			mutate: func(d *app.Diagnostic) {
				d.Platform = "linux"
				d.Broker = json.RawMessage(`{"accessibility":{"backend":"atspi","state":"disabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`)
			},
			want: false,
		},
		{
			name: "linux screen capture unavailable",
			mutate: func(d *app.Diagnostic) {
				d.Platform = "linux"
				d.Broker = json.RawMessage(`{"accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"unavailable"}}`)
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := healthyDiagnostic()
			tc.mutate(&d)
			if got := doctorReady(d); got != tc.want {
				t.Fatalf("doctorReady() = %v, want %v (diagnostic=%+v)", got, tc.want, d)
			}
		})
	}
}

func TestRunDoctorPrintsJSONAndExitsFailedWhenPrerequisitesMissing(t *testing.T) {
	root := t.TempDir()
	original := os.Args
	os.Args = []string{"jarvis", "doctor", "--root", root}
	t.Cleanup(func() { os.Args = original })

	raw, err := captureStdout(t, run)
	var exitErr *exitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *exitError from jarvis doctor with missing binaries, got %v", err)
	}
	if exitErr.code != exitFailed {
		t.Fatalf("exit code = %d, want %d", exitErr.code, exitFailed)
	}
	if exitErr.Error() != "" {
		t.Fatalf("expected silent exitError (detail already on stdout), got %q", exitErr.Error())
	}

	var report map[string]json.RawMessage
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("doctor stdout is not valid JSON: %v\nraw=%s", err, string(raw))
	}
	for _, key := range []string{"platform", "architecture", "binaries", "gemini_configured", "qualification", "gusset", "log"} {
		if _, ok := report[key]; !ok {
			t.Errorf("doctor JSON output missing %q: %s", key, string(raw))
		}
	}
}
