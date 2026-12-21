package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	DiagnosticStatusPass = "pass"
	DiagnosticStatusWarn = "warn"
	DiagnosticStatusFail = "fail"

	DiagnosticScopeCore      = "core"
	DiagnosticScopeDiscovery = "discovery"

	// Canonical schema versions mirrored from DevCouncil/protocols/schema-versions/v1.json
	// and the native broker/bank contracts.
	expectedVerifierSchemaVersion         = 2
	expectedVerifierEvidenceSchemaVersion = 1
	expectedBrokerProtocolVersion         = 1
	expectedBankSchemaVersion             = 1

	doctorProbeTimeout  = 5 * time.Second
	doctorProbeMaxBytes = 64 * 1024
)

// DiagnosticCheck is one structured readiness check reported by App.Doctor.
type DiagnosticCheck struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Scope       string `json:"scope"`
	Status      string `json:"status"`
	Detail      string `json:"detail"`
	Remediation string `json:"remediation,omitempty"`
}

type brokerProbePayload struct {
	ProtocolVersion *int   `json:"protocol_version,omitempty"`
	Platform        string `json:"platform"`
	Session         string `json:"session"`
	Accessibility   struct {
		Backend             string `json:"backend"`
		State               string `json:"state"`
		AccessKitActivation string `json:"accesskit_activation"`
	} `json:"accessibility"`
	ScreenCapture struct {
		Backend string `json:"backend"`
		Scope   string `json:"scope"`
		State   string `json:"state"`
	} `json:"screen_capture"`
}

func finalizeDiagnostic(d Diagnostic) Diagnostic {
	checks := make([]DiagnosticCheck, 0, 6)

	checks = append(checks, checkBinaries(d))
	checks = append(checks, checkGusset(d))

	probe, probeCheck, probeOK := checkBrokerProbe(d)
	checks = append(checks, probeCheck)
	checks = append(checks, checkAccessibility(d.Platform, probe, probeOK))
	checks = append(checks, checkScreenCapture(d.Platform, probe, probeOK))
	checks = append(checks, checkGeminiCredential(d))

	ready := true
	for _, c := range checks {
		if c.Scope == DiagnosticScopeCore && c.Status == DiagnosticStatusFail {
			ready = false
			break
		}
	}
	d.Ready = ready
	d.Checks = checks
	return d
}

func checkBinaries(d Diagnostic) DiagnosticCheck {
	required := []string{"broker", "bank", "verifier"}
	var missing []string
	var details []string
	for _, name := range required {
		if !d.Binaries[name] {
			missing = append(missing, name)
			if reason := strings.TrimSpace(d.BinaryErrors[name]); reason != "" {
				details = append(details, fmt.Sprintf("%s: %s", name, reason))
			}
		}
	}
	if len(missing) == 0 {
		return DiagnosticCheck{
			ID:     "binaries",
			Label:  "Native binaries",
			Scope:  DiagnosticScopeCore,
			Status: DiagnosticStatusPass,
			Detail: "broker, bank, and verifier binaries passed version/schema handshakes.",
		}
	}
	detail := fmt.Sprintf("Missing binaries: %s.", strings.Join(missing, ", "))
	if len(details) > 0 {
		detail = fmt.Sprintf("Incompatible or missing binaries (%s): %s", strings.Join(missing, ", "), strings.Join(details, "; "))
	}
	return DiagnosticCheck{
		ID:          "binaries",
		Label:       "Native binaries",
		Scope:       DiagnosticScopeCore,
		Status:      DiagnosticStatusFail,
		Detail:      detail,
		Remediation: "Rebuild or update the companion binaries from the repository root with `go run ./cmd/dev build`.",
	}
}

type doctorLimitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *doctorLimitedBuffer) Write(p []byte) (int, error) {
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func runDoctorBinaryProbe(ctx context.Context, path string, args ...string) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, path, args...)
	cmd.Dir = os.TempDir()
	stdout := &doctorLimitedBuffer{max: doctorProbeMaxBytes}
	stderr := &doctorLimitedBuffer{max: doctorProbeMaxBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err != nil {
		detail := strings.TrimSpace(stderr.buf.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.buf.String())
		}
		if detail != "" {
			return nil, fmt.Errorf("%s %s failed (%v): %s", path, strings.Join(args, " "), err, detail)
		}
		return nil, fmt.Errorf("%s %s failed: %v", path, strings.Join(args, " "), err)
	}
	return bytes.TrimSpace(stdout.buf.Bytes()), nil
}

func probeDoctorBinary(ctx context.Context, name, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%s binary path is not configured", name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s binary not found at %s: %v", name, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s binary at %s is not a regular file", name, path)
	}
	switch name {
	case "verifier":
		return probeVerifierBinary(ctx, path)
	case "broker":
		return probeBrokerBinary(ctx, path)
	case "bank":
		return probeBankBinary(ctx, path)
	default:
		return fmt.Errorf("unknown binary %q at %s", name, path)
	}
}

func probeVerifierBinary(ctx context.Context, path string) error {
	raw, err := runDoctorBinaryProbe(ctx, path, "health")
	if err != nil {
		return err
	}
	var payload struct {
		OK                     bool   `json:"ok"`
		ID                     string `json:"id"`
		Component              string `json:"component"`
		Verifier               string `json:"verifier"`
		SchemaVersion          *int   `json:"schema_version"`
		EvidenceSchemaVersions []int  `json:"evidence_schema_versions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("verifier at %s returned non-JSON health output: %v", path, err)
	}
	if !payload.OK {
		return fmt.Errorf("verifier at %s reported ok=false", path)
	}
	if payload.Component != "dc-verify" && payload.ID != "dcverify" && payload.Verifier != "dc-verify" {
		return fmt.Errorf("verifier at %s has unexpected identity (component=%q id=%q verifier=%q, expected dc-verify)", path, payload.Component, payload.ID, payload.Verifier)
	}
	var mismatches []string
	if payload.SchemaVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("schema_version=<missing> (expected %d)", expectedVerifierSchemaVersion))
	} else if *payload.SchemaVersion != expectedVerifierSchemaVersion {
		mismatches = append(mismatches, fmt.Sprintf("schema_version=%d (expected %d)", *payload.SchemaVersion, expectedVerifierSchemaVersion))
	}
	if !slices.Contains(payload.EvidenceSchemaVersions, expectedVerifierEvidenceSchemaVersion) {
		mismatches = append(mismatches, fmt.Sprintf("evidence_schema_versions=%v (expected %d)", payload.EvidenceSchemaVersions, expectedVerifierEvidenceSchemaVersion))
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("verifier at %s failed schema handshake: %s", path, strings.Join(mismatches, "; "))
	}
	return nil
}

func probeBrokerBinary(ctx context.Context, path string) error {
	raw, err := runDoctorBinaryProbe(ctx, path, "probe")
	if err != nil {
		return err
	}
	var envelope struct {
		OK              *bool           `json:"ok"`
		Result          json.RawMessage `json:"result"`
		ProtocolVersion *int            `json:"protocol_version"`
		Platform        string          `json:"platform"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("broker at %s returned non-JSON probe output: %v", path, err)
	}
	if envelope.OK != nil && !*envelope.OK {
		return fmt.Errorf("broker at %s reported ok=false", path)
	}
	protoVersion := envelope.ProtocolVersion
	platform := envelope.Platform
	if len(envelope.Result) > 0 {
		var result struct {
			ProtocolVersion *int   `json:"protocol_version"`
			Platform        string `json:"platform"`
		}
		if err := json.Unmarshal(envelope.Result, &result); err != nil {
			return fmt.Errorf("broker at %s returned invalid probe result JSON: %v", path, err)
		}
		protoVersion = result.ProtocolVersion
		platform = result.Platform
	}
	var mismatches []string
	if protoVersion == nil {
		mismatches = append(mismatches, fmt.Sprintf("protocol_version=<missing> (expected %d)", expectedBrokerProtocolVersion))
	} else if *protoVersion != expectedBrokerProtocolVersion {
		mismatches = append(mismatches, fmt.Sprintf("protocol_version=%d (expected %d)", *protoVersion, expectedBrokerProtocolVersion))
	}
	if strings.TrimSpace(platform) == "" {
		mismatches = append(mismatches, "platform=<missing>")
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("broker at %s failed protocol handshake: %s", path, strings.Join(mismatches, "; "))
	}
	return nil
}

func probeBankBinary(ctx context.Context, path string) error {
	raw, err := runDoctorBinaryProbe(ctx, path, "--version")
	if err != nil {
		return err
	}
	var payload struct {
		OK            bool   `json:"ok"`
		ID            string `json:"id"`
		Component     string `json:"component"`
		SchemaVersion *int   `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("bank at %s returned non-JSON --version output: %v", path, err)
	}
	if !payload.OK {
		return fmt.Errorf("bank at %s reported ok=false", path)
	}
	if payload.Component != "jarvis-bank" && payload.ID != "jarvis-bank" {
		return fmt.Errorf("bank at %s has unexpected identity (component=%q id=%q, expected jarvis-bank)", path, payload.Component, payload.ID)
	}
	if payload.SchemaVersion == nil {
		return fmt.Errorf("bank at %s failed schema handshake: schema_version=<missing> (expected %d)", path, expectedBankSchemaVersion)
	}
	if *payload.SchemaVersion != expectedBankSchemaVersion {
		return fmt.Errorf("bank at %s failed schema handshake: schema_version=%d (expected %d)", path, *payload.SchemaVersion, expectedBankSchemaVersion)
	}
	return nil
}

func checkGusset(d Diagnostic) DiagnosticCheck {
	switch d.Gusset {
	case "ok":
		return DiagnosticCheck{
			ID:     "gusset",
			Label:  "Policy engine (gusset)",
			Scope:  DiagnosticScopeCore,
			Status: DiagnosticStatusPass,
			Detail: "In-process policy engine self-test passed.",
		}
	case "not_linked":
		return DiagnosticCheck{
			ID:          "gusset",
			Label:       "Policy engine (gusset)",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusWarn,
			Detail:      "In-process policy engine is not linked in this cgo-off build.",
			Remediation: "This is expected for standard cgo-off builds. Build with CGO_ENABLED=1 and libgusset to enable the in-process engine.",
		}
	default:
		detail := d.Gusset
		if detail == "" {
			detail = "Policy engine status unavailable."
		}
		return DiagnosticCheck{
			ID:          "gusset",
			Label:       "Policy engine (gusset)",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      detail,
			Remediation: "Rebuild the linked libgusset library and verify it with `jarvis gusset-check`.",
		}
	}
}

func checkBrokerProbe(d Diagnostic) (brokerProbePayload, DiagnosticCheck, bool) {
	if d.Error != "" {
		return brokerProbePayload{}, DiagnosticCheck{
			ID:          "broker_probe",
			Label:       "Native broker probe",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      d.Error,
			Remediation: brokerProbeRemediation(d),
		}, false
	}
	if len(d.Broker) == 0 {
		return brokerProbePayload{}, DiagnosticCheck{
			ID:          "broker_probe",
			Label:       "Native broker probe",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      "Native broker probe returned no payload.",
			Remediation: brokerProbeRemediation(d),
		}, false
	}
	var probe brokerProbePayload
	if err := json.Unmarshal(d.Broker, &probe); err != nil {
		return brokerProbePayload{}, DiagnosticCheck{
			ID:          "broker_probe",
			Label:       "Native broker probe",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      fmt.Sprintf("Native broker probe returned invalid JSON: %v", err),
			Remediation: "Rebuild the native broker binary with `go run ./cmd/dev build`.",
		}, false
	}
	if probe.ProtocolVersion != nil && *probe.ProtocolVersion != expectedBrokerProtocolVersion {
		return brokerProbePayload{}, DiagnosticCheck{
			ID:          "broker_probe",
			Label:       "Native broker probe",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      fmt.Sprintf("Native broker protocol_version=%d (expected %d).", *probe.ProtocolVersion, expectedBrokerProtocolVersion),
			Remediation: "Rebuild the native broker binary with `go run ./cmd/dev build`.",
		}, false
	}
	return probe, DiagnosticCheck{
		ID:     "broker_probe",
		Label:  "Native broker probe",
		Scope:  DiagnosticScopeCore,
		Status: DiagnosticStatusPass,
		Detail: "Native broker responded to probe.",
	}, true
}

func brokerProbeRemediation(d Diagnostic) string {
	if !d.Binaries["broker"] {
		return "Build the native broker binary first with `go run ./cmd/dev build`."
	}
	switch normalizedPlatform(d.Platform) {
	case "darwin":
		return "Ensure the native broker binary is executable and signed/permitted to run on macOS, then click Re-check."
	case "linux":
		return "Ensure an X11 desktop session is running with DISPLAY set and the native broker binary is executable."
	case "windows":
		return "Ensure the native broker executable is present and runnable in an interactive Windows desktop session."
	default:
		return "Ensure the native broker binary is built and executable on this host."
	}
}

type permissionPlatformRule struct {
	readyStates      []string
	passDetail       string
	passFormat       string
	warnState        string
	warnDetail       string
	failDefault      string
	failDefaultState string
	failFormat       string
}

type permissionCheckSpec struct {
	id              string
	label           string
	probeFailDetail string
	remediation     func(platform string) string
	platforms       map[string]permissionPlatformRule
	fallback        permissionPlatformRule
}

var (
	macOSReadyStates   = []string{"granted"}
	defaultReadyStates = []string{"granted", "enabled", "available"}

	accessibilityCheckSpec = permissionCheckSpec{
		id:              "accessibility",
		label:           "Accessibility",
		probeFailDetail: "Accessibility status could not be checked because the broker probe failed.",
		remediation:     accessibilityRemediation,
		platforms: map[string]permissionPlatformRule{
			"darwin": {
				readyStates:      macOSReadyStates,
				passDetail:       "macOS Accessibility permission is granted.",
				failDefault:      "macOS Accessibility permission is denied.",
				failDefaultState: "denied",
				failFormat:       "macOS Accessibility permission state is %q.",
			},
			"linux": {
				readyStates: defaultReadyStates,
				passDetail:  "AT-SPI desktop accessibility is enabled.",
				failDefault: "AT-SPI desktop accessibility is unavailable.",
				failFormat:  "AT-SPI desktop accessibility is %s.",
			},
			"windows": {
				readyStates: defaultReadyStates,
				passDetail:  "Windows UI Automation accessibility is available.",
				failDefault: "Windows UI Automation accessibility is unavailable.",
				failFormat:  "Windows UI Automation state is %s.",
			},
		},
		fallback: permissionPlatformRule{
			readyStates: defaultReadyStates,
			passFormat:  "Accessibility is %s.",
			failDefault: "Accessibility permission or service is unavailable.",
			failFormat:  "Accessibility state is %s.",
		},
	}

	screenCaptureCheckSpec = permissionCheckSpec{
		id:              "screen_capture",
		label:           "Screen capture",
		probeFailDetail: "Screen capture status could not be checked because the broker probe failed.",
		remediation:     screenCaptureRemediation,
		platforms: map[string]permissionPlatformRule{
			"darwin": {
				readyStates:      macOSReadyStates,
				passDetail:       "macOS Screen Recording permission is granted.",
				failDefault:      "macOS Screen Recording permission is denied.",
				failDefaultState: "denied",
				failFormat:       "macOS Screen Recording permission state is %q.",
			},
			"linux": {
				readyStates: defaultReadyStates,
				passDetail:  "X11 window capture is available.",
				failDefault: "X11 window capture is unavailable.",
				failFormat:  "X11 window capture state is %s.",
			},
			"windows": {
				readyStates: defaultReadyStates,
				passDetail:  "Windows screen capture is available.",
				warnState:   "not_tested",
				warnDetail:  "Windows GDI window capture is present but not yet qualified.",
				failDefault: "Windows screen capture is unavailable.",
				failFormat:  "Windows screen capture state is %s.",
			},
		},
		fallback: permissionPlatformRule{
			readyStates: defaultReadyStates,
			passFormat:  "Screen capture is %s.",
			failDefault: "Screen capture is unavailable.",
			failFormat:  "Screen capture state is %s.",
		},
	}
)

func evaluatePermissionCheck(spec permissionCheckSpec, platform, rawState string, probeOK bool) DiagnosticCheck {
	plat := normalizedPlatform(platform)
	if !probeOK {
		return DiagnosticCheck{
			ID:          spec.id,
			Label:       spec.label,
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      spec.probeFailDetail,
			Remediation: spec.remediation(plat),
		}
	}

	state := strings.ToLower(strings.TrimSpace(rawState))
	rule, ok := spec.platforms[plat]
	if !ok {
		rule = spec.fallback
	}

	if slices.Contains(rule.readyStates, state) {
		detail := rule.passDetail
		if rule.passFormat != "" {
			detail = fmt.Sprintf(rule.passFormat, state)
		}
		return DiagnosticCheck{
			ID:     spec.id,
			Label:  spec.label,
			Scope:  DiagnosticScopeCore,
			Status: DiagnosticStatusPass,
			Detail: detail,
		}
	}

	if rule.warnState != "" && state == rule.warnState {
		return DiagnosticCheck{
			ID:          spec.id,
			Label:       spec.label,
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusWarn,
			Detail:      rule.warnDetail,
			Remediation: spec.remediation(plat),
		}
	}

	detail := rule.failDefault
	if state != "" && state != rule.failDefaultState {
		detail = fmt.Sprintf(rule.failFormat, state)
	}
	return DiagnosticCheck{
		ID:          spec.id,
		Label:       spec.label,
		Scope:       DiagnosticScopeCore,
		Status:      DiagnosticStatusFail,
		Detail:      detail,
		Remediation: spec.remediation(plat),
	}
}

func checkAccessibility(platform string, probe brokerProbePayload, probeOK bool) DiagnosticCheck {
	return evaluatePermissionCheck(accessibilityCheckSpec, platform, probe.Accessibility.State, probeOK)
}

func accessibilityRemediation(platform string) string {
	switch platform {
	case "darwin":
		return "Open System Settings > Privacy & Security > Accessibility and enable JarvisWorkbench.app (or your terminal for CLI runs), then click Re-check."
	case "linux":
		return "Enable AT-SPI accessibility in your X11 session (for example `gsettings set org.gnome.desktop.interface toolkit-accessibility true` and `GTK_MODULES=gail:atk-bridge`) and ensure the session D-Bus/AT-SPI bus is running."
	case "windows":
		return "Run Jarvis in an interactive Windows desktop session with UI Automation enabled."
	default:
		return "Enable host accessibility support for Jarvis and re-run doctor."
	}
}

func checkScreenCapture(platform string, probe brokerProbePayload, probeOK bool) DiagnosticCheck {
	return evaluatePermissionCheck(screenCaptureCheckSpec, platform, probe.ScreenCapture.State, probeOK)
}

func screenCaptureRemediation(platform string) string {
	switch platform {
	case "darwin":
		return "Open System Settings > Privacy & Security > Screen & System Audio Recording and enable JarvisWorkbench.app (or your terminal for CLI runs), restart the app if prompted, then click Re-check."
	case "linux":
		return "Run Jarvis inside an X11 desktop session with DISPLAY set (Wayland sessions are not supported for native window capture)."
	case "windows":
		return "Run Jarvis in an interactive Windows desktop session where window capture is permitted."
	default:
		return "Grant screen capture permissions for Jarvis and re-run doctor."
	}
}

func checkGeminiCredential(d Diagnostic) DiagnosticCheck {
	if d.GeminiConfigured {
		return DiagnosticCheck{
			ID:     "gemini_credential",
			Label:  "Gemini credential",
			Scope:  DiagnosticScopeDiscovery,
			Status: DiagnosticStatusPass,
			Detail: "Gemini credential is configured for Discovery and assisted recovery.",
		}
	}
	return DiagnosticCheck{
		ID:          "gemini_credential",
		Label:       "Gemini credential",
		Scope:       DiagnosticScopeDiscovery,
		Status:      DiagnosticStatusWarn,
		Detail:      "Gemini credential is not configured.",
		Remediation: "Set GEMINI_API_KEY in the environment or enter a session key in Diagnostics before starting Discovery.",
	}
}

func normalizedPlatform(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "darwin", "macos":
		return "darwin"
	case "linux":
		return "linux"
	case "windows":
		return "windows"
	default:
		return strings.ToLower(strings.TrimSpace(platform))
	}
}
