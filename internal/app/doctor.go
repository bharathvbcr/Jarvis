package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	DiagnosticStatusPass = "pass"
	DiagnosticStatusWarn = "warn"
	DiagnosticStatusFail = "fail"

	DiagnosticScopeCore      = "core"
	DiagnosticScopeDiscovery = "discovery"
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
	Platform      string `json:"platform"`
	Session       string `json:"session"`
	Accessibility struct {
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
	if d.CompatError != "" {
		return DiagnosticCheck{
			ID:          "binaries",
			Label:       "Native binaries",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      fmt.Sprintf("Compatibility verifier failed closed: %s", d.CompatError),
			Remediation: "Install or update `dc-compat` from the matching DevCouncil release, then re-run doctor.",
		}
	}
	required := []string{"broker", "bank", "verifier"}
	if len(d.BinaryCompat) > 0 {
		var issues []string
		var remediations []string
		for _, name := range required {
			res, ok := d.BinaryCompat[name]
			if !ok {
				issues = append(issues, fmt.Sprintf("%s: no compatibility result returned", name))
				continue
			}
			if !res.OK {
				msg := fmt.Sprintf("%s (%s): %s", name, res.Status, res.Detail)
				for _, m := range res.Mismatches {
					msg += fmt.Sprintf(" [%s: expected=%v reported=%v]", m.Field, m.Expected, m.Reported)
				}
				issues = append(issues, msg)
				if res.Remediation != "" && !slices.Contains(remediations, res.Remediation) {
					remediations = append(remediations, res.Remediation)
				}
			}
		}
		if len(issues) > 0 {
			remediation := strings.Join(remediations, " ")
			if remediation == "" {
				remediation = "Rebuild the incompatible binaries from the Jarvis repository root with `go run ./cmd/dev build`."
			}
			return DiagnosticCheck{
				ID:          "binaries",
				Label:       "Native binaries",
				Scope:       DiagnosticScopeCore,
				Status:      DiagnosticStatusFail,
				Detail:      strings.Join(issues, "; "),
				Remediation: remediation,
			}
		}
	}
	var missing []string
	for _, name := range required {
		if !d.Binaries[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return DiagnosticCheck{
			ID:     "binaries",
			Label:  "Native binaries",
			Scope:  DiagnosticScopeCore,
			Status: DiagnosticStatusPass,
			Detail: "broker, bank, and verifier binaries are present and schema-compatible.",
		}
	}
	return DiagnosticCheck{
		ID:          "binaries",
		Label:       "Native binaries",
		Scope:       DiagnosticScopeCore,
		Status:      DiagnosticStatusFail,
		Detail:      fmt.Sprintf("Missing binaries: %s.", strings.Join(missing, ", ")),
		Remediation: "Build the missing binaries from the Jarvis repository root with `go run ./cmd/dev build`.",
	}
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
