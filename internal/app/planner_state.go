package app

import (
	"encoding/json"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// plannerStateStrippedKeys lists client/operator consent and gate-only metadata
// keys that must never reach the planner prompt. Consent and execution gates
// are controlled exclusively by trusted configuration and policy.
var plannerStateStrippedKeys = map[string]bool{
	"drive_consent":     true,
	"unattended":        true,
	"unattended_change": true,
	"ax_focus":          true,
	"focus_metadata":    true,
	"gate_focus":        true,
	"operator":          true,
	"yolo":              true,
}

// FilterPlannerStateHints recursively removes consent flags (drive_consent,
// unattended, unattended_change, yolo, operator) and gate-only focus metadata
// (ax_focus, focus_metadata, gate_focus) from client/operator state hints
// before they are serialized into a planner prompt.
func FilterPlannerStateHints(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		if plannerStateStrippedKeys[strings.ToLower(strings.TrimSpace(k))] {
			continue
		}
		filtered := filterPlannerStateValue(v)
		if filtered == nil {
			continue
		}
		out[k] = filtered
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func filterPlannerStateValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return FilterPlannerStateHints(x)
	case []any:
		if len(x) == 0 {
			return nil
		}
		out := make([]any, 0, len(x))
		for _, item := range x {
			if f := filterPlannerStateValue(item); f != nil {
				out = append(out, f)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return v
	}
}

// FormatPlannerStateHints filters, serializes, and scrubs client state hints
// for inclusion in a planner prompt. Returns "" when no planner-visible hints
// remain after stripping consent and gate-only metadata.
func FormatPlannerStateHints(raw map[string]any, clean func(string) string) string {
	filtered := FilterPlannerStateHints(raw)
	if len(filtered) == 0 {
		return ""
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return ""
	}
	text := string(encoded)
	if clean != nil {
		text = clean(text)
	}
	return "\nState hints (untrusted context): " + text
}

type plannerPromptInput struct {
	Task        string
	ParamNames  []string
	Hints       []catalogRouteMatch
	Advisory    string
	Mode        computer.SessionMode
	Memory      string
	ClientState map[string]any
	Clean       func(string) string
}

// buildDiscoveryPrompt centralizes planner prompt assembly so all client and
// operator state passes through FilterPlannerStateHints before serialization.
func buildDiscoveryPrompt(in plannerPromptInput) string {
	clean := in.Clean
	if clean == nil {
		clean = func(s string) string { return redactWatched(s, nil) }
	}
	prompt := clean(discoveryInitialPrompt(in.Task, in.ParamNames, in.Hints))
	prompt += in.Advisory
	prompt += discoveryModePrompt(in.Mode)
	prompt += FormatPlannerStateHints(in.ClientState, clean)
	if in.Memory != "" {
		prompt += "\n\n" + in.Memory
	}
	return prompt
}
