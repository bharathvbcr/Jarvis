package main

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/app"
)

type brokerProbe struct {
	Accessibility *brokerCapability `json:"accessibility"`
	ScreenCapture *brokerCapability `json:"screen_capture"`
}

type brokerCapability struct {
	State string `json:"state"`
}

var requiredDoctorBinaries = []string{"broker", "bank", "verifier"}

// doctorReady evaluates whether a Diagnostic reports all core host
// prerequisites as ready for native automation. Optional capabilities such as
// Gemini credentials do not affect readiness.
//
// Keep this evaluator aligned with DiagnosticSummary::from_value in
// desktop/crates/workbench/src/model.rs.
func doctorReady(d app.Diagnostic) bool {
	if len(d.Binaries) == 0 {
		return false
	}
	for _, name := range requiredDoctorBinaries {
		if !d.Binaries[name] {
			return false
		}
	}
	for _, present := range d.Binaries {
		if !present {
			return false
		}
	}
	if d.Gusset != "ok" && d.Gusset != "not_linked" {
		return false
	}
	if strings.TrimSpace(d.Error) != "" {
		return false
	}
	raw := bytes.TrimSpace(d.Broker)
	if len(raw) == 0 {
		return false
	}
	var probe brokerProbe
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	if probe.Accessibility == nil || !isAccessibilityStateReady(probe.Accessibility.State) {
		return false
	}
	if probe.ScreenCapture == nil || !isScreenCaptureStateReady(probe.ScreenCapture.State) {
		return false
	}
	return true
}

func isAccessibilityStateReady(state string) bool {
	switch state {
	case "granted", "enabled", "available":
		return true
	default:
		return false
	}
}

func isScreenCaptureStateReady(state string) bool {
	switch state {
	case "granted", "enabled", "available", "not_tested":
		return true
	default:
		return false
	}
}
