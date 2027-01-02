package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	DiagnosticStatusPass = "pass"
	DiagnosticStatusWarn = "warn"
	DiagnosticStatusFail = "fail"

	DiagnosticScopeCore      = "core"
	DiagnosticScopeDiscovery = "discovery"

	expectedBrokerProtocolVersion = 1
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

type brokerOCRProbe struct {
	Backend string `json:"backend"`
	State   string `json:"state"`
}

type brokerWaylandPortalProbe struct {
	Backend         string `json:"backend"`
	ScreenCast      string `json:"screen_cast"`
	RemoteDesktop   string `json:"remote_desktop"`
	GlobalShortcuts string `json:"global_shortcuts"`
	PipeWire        string `json:"pipewire"`
	StreamReader    string `json:"stream_reader"`
	GrantState      string `json:"grant_state"`
	UnattendedInput string `json:"unattended_input"`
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
		Backend                  string `json:"backend"`
		Scope                    string `json:"scope"`
		State                    string `json:"state"`
		PreEncodePasswordMasking bool   `json:"pre_encode_password_masking"`
	} `json:"screen_capture"`
	OCR           *brokerOCRProbe           `json:"ocr,omitempty"`
	WaylandPortal *brokerWaylandPortalProbe `json:"wayland_portal,omitempty"`
}

func finalizeDiagnostic(d Diagnostic) Diagnostic {
	checks := make([]DiagnosticCheck, 0, 7)

	checks = append(checks, checkBinaries(d))
	checks = append(checks, checkGusset(d))

	probe, probeCheck, probeOK := checkBrokerProbe(d)
	checks = append(checks, probeCheck)
	checks = append(checks, checkAccessibility(d.Platform, probe, probeOK))
	checks = append(checks, checkScreenCapture(d.Platform, probe, probeOK))
	if ocrCheck, ok := checkOCR(probe, probeOK); ok {
		checks = append(checks, ocrCheck)
	}
	checks = append(checks, checkProfileCredentials(d)...)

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
			Label:  "FFI runtime (gusset)",
			Scope:  DiagnosticScopeCore,
			Status: DiagnosticStatusPass,
			Detail: "Go-Rust FFI runtime self-test passed.",
		}
	case "not_linked":
		if platform := normalizedPlatform(d.Platform); platform == "linux" || platform == "darwin" {
			return DiagnosticCheck{
				ID:          "gusset",
				Label:       "FFI runtime (gusset)",
				Scope:       DiagnosticScopeCore,
				Status:      DiagnosticStatusFail,
				Detail:      "Go-Rust FFI runtime is not linked in this Unix build, so text a person asks Jarvis to type cannot be scanned and is refused.",
				Remediation: "Build the host with `go run ./cmd/dev build`, which links libgusset with CGO_ENABLED=1.",
			}
		}
		return DiagnosticCheck{
			ID:          "gusset",
			Label:       "FFI runtime (gusset)",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusWarn,
			Detail:      "Go-Rust FFI runtime is not linked in this cgo-off build.",
			Remediation: "This is expected on Windows, which Gusset does not support yet: live policy decisions run in Go fnmatch, and text a person asks Jarvis to type is refused.",
		}
	default:
		detail := d.Gusset
		if detail == "" {
			detail = "FFI runtime status unavailable."
		}
		return DiagnosticCheck{
			ID:          "gusset",
			Label:       "FFI runtime (gusset)",
			Scope:       DiagnosticScopeCore,
			Status:      DiagnosticStatusFail,
			Detail:      detail,
			Remediation: "Rebuild the linked libgusset library and verify the Go-Rust FFI runtime self-test with `jarvis gusset-check`.",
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
	probe.ScreenCapture.PreEncodePasswordMasking = computer.HasPreEncodePasswordMasking(d.Broker)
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
		return "Enable AT-SPI accessibility in your desktop session (for example `gsettings set org.gnome.desktop.interface toolkit-accessibility true` and `GTK_MODULES=gail:atk-bridge`) and ensure the session D-Bus/AT-SPI bus is running."
	case "windows":
		return "Run Jarvis in an interactive Windows desktop session with Windows UI Automation (UIA) enabled."
	default:
		return "Enable host accessibility support for Jarvis and re-run doctor."
	}
}

// checkScreenCapture words the check for the backend the broker reports,
// including Wayland portal/PipeWire (xdg_desktop_portal_screencast and
// xdg_portal_pipewire), Windows WGC (wgc_d3d11), X11, GDI, and pre-encode
// password masking status.
func checkScreenCapture(platform string, probe brokerProbePayload, probeOK bool) DiagnosticCheck {
	plat := normalizedPlatform(platform)
	var check DiagnosticCheck
	if probeOK {
		session := strings.ToLower(strings.TrimSpace(probe.Session))
		backend := strings.ToLower(strings.TrimSpace(probe.ScreenCapture.Backend))
		switch {
		case plat == "linux" && (session == "wayland" || backend == "xdg_desktop_portal_screencast" || backend == "xdg_portal_pipewire"):
			waylandSpec := screenCaptureCheckSpec
			passDetail := "Wayland portal/PipeWire window capture is available."
			failDefault := "Wayland portal/PipeWire window capture is unavailable."
			failFormat := "Wayland portal/PipeWire window capture state is %s."
			remediation := "Ensure xdg-desktop-portal (ScreenCast and RemoteDesktop) and PipeWire are running in your Wayland desktop session, or run inside an X11 session with DISPLAY set."
			if wp := probe.WaylandPortal; wp != nil {
				streamReader := strings.ToLower(strings.TrimSpace(wp.StreamReader))
				if streamReader == "" {
					streamReader = "unavailable"
				}
				portalSummary := fmt.Sprintf("backend=%s, wayland_portal.stream_reader=%s", backend, streamReader)
				if sc := strings.TrimSpace(wp.ScreenCast); sc != "" {
					portalSummary += ", screen_cast=" + sc
				}
				if pw := strings.TrimSpace(wp.PipeWire); pw != "" {
					portalSummary += ", pipewire=" + pw
				}
				failDefault = fmt.Sprintf("Wayland portal/PipeWire window capture is unavailable (%s).", portalSummary)
				failFormat = fmt.Sprintf("Wayland portal/PipeWire window capture state is %%s (%s).", portalSummary)
				if streamReader != "available" {
					remediation = "Wayland capture requires an xdg-desktop-portal PipeWire stream_reader, which is unavailable in this broker build; run inside an X11 desktop session with DISPLAY set."
				}
			}
			waylandSpec.platforms = map[string]permissionPlatformRule{
				"linux": {
					readyStates: defaultReadyStates,
					passDetail:  passDetail,
					failDefault: failDefault,
					failFormat:  failFormat,
				},
			}
			waylandSpec.remediation = func(string) string { return remediation }
			check = evaluatePermissionCheck(waylandSpec, platform, probe.ScreenCapture.State, probeOK)
		case plat == "windows" && backend == "wgc_d3d11":
			wgcSpec := screenCaptureCheckSpec
			wgcSpec.remediation = func(string) string {
				return "Run Jarvis in an interactive Windows desktop session where Windows Graphics Capture (WGC/D3D11) is permitted."
			}
			wgcSpec.platforms = map[string]permissionPlatformRule{
				"windows": {
					readyStates: defaultReadyStates,
					passDetail:  "Windows Graphics Capture (WGC/D3D11) is available.",
					warnState:   "not_tested",
					warnDetail:  "Windows Graphics Capture (WGC/D3D11) is present but not yet qualified.",
					failDefault: "Windows Graphics Capture (WGC/D3D11) is unavailable.",
					failFormat:  "Windows Graphics Capture (WGC/D3D11) state is %s.",
				},
			}
			check = evaluatePermissionCheck(wgcSpec, platform, probe.ScreenCapture.State, probeOK)
		default:
			check = evaluatePermissionCheck(screenCaptureCheckSpec, platform, probe.ScreenCapture.State, probeOK)
		}
		if probe.ScreenCapture.PreEncodePasswordMasking {
			check.Detail += " Pre-encode password masking is enabled."
		}
		return check
	}
	return evaluatePermissionCheck(screenCaptureCheckSpec, platform, probe.ScreenCapture.State, probeOK)
}

func checkOCR(probe brokerProbePayload, probeOK bool) (DiagnosticCheck, bool) {
	if !probeOK || probe.OCR == nil {
		return DiagnosticCheck{}, false
	}
	backend := strings.TrimSpace(probe.OCR.Backend)
	state := strings.ToLower(strings.TrimSpace(probe.OCR.State))
	if state == "" {
		state = "unavailable"
	}
	subject := "Local OCR"
	if backend != "" {
		subject = fmt.Sprintf("Local OCR (%s)", backend)
	}
	if slices.Contains(defaultReadyStates, state) {
		return DiagnosticCheck{
			ID:     "ocr",
			Label:  "Local OCR",
			Scope:  DiagnosticScopeDiscovery,
			Status: DiagnosticStatusPass,
			Detail: fmt.Sprintf("%s is %s.", subject, state),
		}, true
	}
	remediation := "Install or enable the host local OCR engine if you need text recognition on sparse canvas or Electron windows."
	if strings.EqualFold(backend, "tesseract") {
		remediation = "Install tesseract-ocr on this host if you need local OCR on sparse canvas or Electron windows."
	}
	return DiagnosticCheck{
		ID:          "ocr",
		Label:       "Local OCR",
		Scope:       DiagnosticScopeDiscovery,
		Status:      DiagnosticStatusWarn,
		Detail:      fmt.Sprintf("%s is %s.", subject, state),
		Remediation: remediation,
	}, true
}

func screenCaptureRemediation(platform string) string {
	switch platform {
	case "darwin":
		return "Open System Settings > Privacy & Security > Screen & System Audio Recording and enable JarvisWorkbench.app (or your terminal for CLI runs), restart the app if prompted, then click Re-check."
	case "linux":
		return "Run Jarvis inside an X11 desktop session with DISPLAY set (the pinned native broker does not support window capture in Wayland sessions)."
	case "windows":
		return "Run Jarvis in an interactive Windows desktop session where window capture is permitted."
	default:
		return "Grant screen capture permissions for Jarvis and re-run doctor."
	}
}

func checkProfileCredentials(d Diagnostic) []DiagnosticCheck {
	if len(d.ProviderCredentials) == 0 {
		return []DiagnosticCheck{checkGeminiCredential(d)}
	}
	if len(d.ProviderCredentials) == 1 {
		if _, onlyGemini := d.ProviderCredentials[ProviderGemini]; onlyGemini {
			return []DiagnosticCheck{checkGeminiCredential(d)}
		}
	}
	providers := make([]string, 0, len(d.ProviderCredentials))
	for prov := range d.ProviderCredentials {
		providers = append(providers, prov)
	}
	slices.Sort(providers)
	checks := make([]DiagnosticCheck, 0, len(providers))
	for _, prov := range providers {
		if prov == ProviderGemini {
			checks = append(checks, checkGeminiCredential(d))
			continue
		}
		label := llmrouter.Label(prov)
		check := DiagnosticCheck{
			ID:     sanitizeLedgerKey(prov) + "_credential",
			Label:  label + " credential",
			Scope:  DiagnosticScopeDiscovery,
			Status: DiagnosticStatusPass,
		}
		switch {
		case !d.ProviderCredentials[prov]:
			check.Status = DiagnosticStatusWarn
			check.Detail = fmt.Sprintf("%s credential is not configured for the endpoint in the model profile.", label)
			check.Remediation = fmt.Sprintf("Call jarvis.key.set with provider=%q (and endpoint, when it is not the vendor's own), or name a key_env in the profile.", prov)
			if hint := llmrouter.EnvHint(prov); hint != "" {
				check.Remediation += fmt.Sprintf(" The vendor's own host also accepts %s.", hint)
			}
		case llmrouter.IsLocal(prov) || prov == DeciderKindLappi:
			check.Detail = fmt.Sprintf("%s runs on this machine and needs no credential.", label)
		default:
			check.Detail = fmt.Sprintf("%s credential is configured.", label)
		}
		checks = append(checks, check)
	}
	return checks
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
