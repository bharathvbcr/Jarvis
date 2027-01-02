package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// DefaultUserConfigDir returns the trusted per-user Jarvis configuration
// directory ($JARVIS_CONFIG_DIR if set, otherwise <os.UserConfigDir()>/jarvis).
func DefaultUserConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("JARVIS_CONFIG_DIR")); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
		return env
	}
	base, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(base) == "" {
		return ""
	}
	return filepath.Join(base, "jarvis")
}

// IsTrustedConfigRoot reports whether root is equal to or contained within
// trustedConfigDir. Both paths are canonicalized best-effort before comparison.
func IsTrustedConfigRoot(root, trustedConfigDir string) bool {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(trustedConfigDir) == "" {
		return false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTrusted, err := filepath.Abs(trustedConfigDir)
	if err != nil {
		return false
	}
	if eval, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = eval
	}
	if eval, err := filepath.EvalSymlinks(absTrusted); err == nil {
		absTrusted = eval
	}
	rel, err := filepath.Rel(absTrusted, absRoot)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func warnWriter(w io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return os.Stderr
}

func logIgnoredUntrustedKey(w io.Writer, source, key string) {
	fmt.Fprintf(warnWriter(w), "jarvis warning: ignoring disallowed key %q in untrusted %s\n", key, source)
}

// modelProfileAllowedPlannerKeys is the explicit allowlist of non-security
// planner tuning fields that an untrusted working directory may supply.
// Security-sensitive fields (provider, model, endpoint, region, key_env,
// billing rates) are excluded.
var modelProfileAllowedPlannerKeys = map[string]bool{
	"context_window":    true,
	"max_output_tokens": true,
}

// modelProfileAllowedDeciderKeys is the explicit allowlist of non-security
// decider tuning fields that an untrusted working directory may supply.
var modelProfileAllowedDeciderKeys = map[string]bool{
	"timeout_ms":        true,
	"shadow_grace_ms":   true,
	"context_window":    true,
	"max_output_tokens": true,
}

// LoadModelProfileWithTrust loads the active ModelProfile while enforcing the
// trust boundary between trusted user config and an untrusted working directory.
// When untrusted is false, <root>/.local/model-profile.json is loaded directly.
// When untrusted is true, a trusted base profile is loaded from trustedConfigDir
// (if present) and <root>/.local/model-profile.json is filtered through an
// explicit allowlist, dropping disallowed keys with warnings to warn (or stderr).
func LoadModelProfileWithTrust(root, trustedConfigDir string, untrusted bool, warn io.Writer) (ModelProfile, error) {
	if !untrusted {
		if trustedConfigDir != "" && !IsTrustedConfigRoot(root, trustedConfigDir) {
			// Explicit --config path takes precedence as trusted base.
			if p, ok, err := loadTrustedModelProfile(trustedConfigDir); err != nil {
				return ModelProfile{}, err
			} else if ok {
				return p, nil
			}
		}
		return LoadModelProfile(root)
	}

	base := DefaultModelProfile()
	if trustedConfigDir != "" {
		if p, ok, err := loadTrustedModelProfile(trustedConfigDir); err != nil {
			return ModelProfile{}, err
		} else if ok {
			base = p
		}
	}

	path := modelProfilePath(root)
	raw, err := readBounded(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	if err != nil {
		return ModelProfile{}, err
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ModelProfile{}, fmt.Errorf("model profile %s: %w", path, err)
	}
	source := "model profile " + path
	topKeys := sortedMapKeys(doc)
	for _, k := range topKeys {
		switch k {
		case "schema_version":
			if v, ok := jsonInt(doc[k]); ok && v != 0 && v != ModelProfileSchemaVersion {
				return ModelProfile{}, fmt.Errorf("model profile %s: schema_version %d, want %d", path, v, ModelProfileSchemaVersion)
			}
		case "planner":
			sub, ok := doc[k].(map[string]any)
			if !ok {
				logIgnoredUntrustedKey(warn, source, k)
				continue
			}
			for _, pk := range sortedMapKeys(sub) {
				if !modelProfileAllowedPlannerKeys[pk] {
					logIgnoredUntrustedKey(warn, source, "planner."+pk)
					continue
				}
				switch pk {
				case "context_window":
					if base.Planner.Provider == ProviderOpenAICompat || base.Planner.Provider == ProviderLocal {
						if v, ok := jsonInt(sub[pk]); ok && v >= 0 {
							base.Planner.ContextWindow = v
						}
					} else {
						logIgnoredUntrustedKey(warn, source, "planner."+pk)
					}
				case "max_output_tokens":
					if base.Planner.Provider == ProviderOpenAICompat || base.Planner.Provider == ProviderLocal {
						if v, ok := jsonInt(sub[pk]); ok && v >= 0 {
							base.Planner.MaxOutputTokens = v
						}
					} else {
						logIgnoredUntrustedKey(warn, source, "planner."+pk)
					}
				}
			}
		case "decider":
			sub, ok := doc[k].(map[string]any)
			if !ok {
				logIgnoredUntrustedKey(warn, source, k)
				continue
			}
			for _, dk := range sortedMapKeys(sub) {
				if !modelProfileAllowedDeciderKeys[dk] {
					logIgnoredUntrustedKey(warn, source, "decider."+dk)
					continue
				}
				switch dk {
				case "timeout_ms":
					if v, ok := jsonInt64(sub[dk]); ok && v >= 0 {
						base.Decider.TimeoutMS = v
					}
				case "shadow_grace_ms":
					if v, ok := jsonInt64(sub[dk]); ok && v >= 0 {
						base.Decider.ShadowGraceMS = v
					}
				case "context_window":
					if v, ok := jsonInt(sub[dk]); ok && v >= 0 {
						base.Decider.ContextWindow = v
					}
				case "max_output_tokens":
					if v, ok := jsonInt(sub[dk]); ok && v >= 0 {
						base.Decider.MaxOutputTokens = v
					}
				}
			}
		default:
			logIgnoredUntrustedKey(warn, source, k)
		}
	}
	return base.NormalizeAndValidate()
}

func loadTrustedModelProfile(configDir string) (ModelProfile, bool, error) {
	for _, candidate := range []string{
		modelProfilePath(configDir),
		filepath.Join(configDir, "model-profile.json"),
	} {
		raw, err := readBounded(candidate, 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return ModelProfile{}, false, err
		}
		var p ModelProfile
		if err := workflow.DecodeStrict(raw, &p); err != nil {
			return ModelProfile{}, false, fmt.Errorf("trusted model profile %s: %w", candidate, err)
		}
		p, err = p.NormalizeAndValidate()
		if err != nil {
			return ModelProfile{}, false, fmt.Errorf("trusted model profile %s: %w", candidate, err)
		}
		return p, true, nil
	}
	return ModelProfile{}, false, nil
}

// policyAlwaysDisallowedUntrustedKeys are never admitted from an untrusted CWD.
var policyAlwaysDisallowedUntrustedKeys = map[string]bool{
	"unattended_change": true,
	"submit_gates":      true,
	"script_policy":     true,
}

// policyOverlayAllowedKeys is the explicit allowlist when overlaying an
// untrusted working-directory policy onto a trusted base policy.
var policyOverlayAllowedKeys = map[string]bool{
	"schema_version":    true,
	"application":       true,
	"sandbox":           true,
	"denied_paths":      true,
	"exclusions":        true,
	"sensitive_targets": true,
}

// loadPolicyWithTrust loads policies/<application>.json while enforcing the
// config trust boundary and additive-only narrowing for denied_paths/exclusions.
func loadPolicyWithTrust(root, trustedConfigDir string, untrusted bool, application string, warn io.Writer) (PolicyDocument, []byte, string, error) {
	var p PolicyDocument
	if application == "" || strings.Contains(application, "/") || strings.Contains(application, `\`) || strings.Contains(application, "..") {
		return p, nil, "", errors.New("invalid policy application id")
	}

	var trustedBase *PolicyDocument
	var trustedRaw []byte
	if trustedConfigDir != "" {
		trustedPath := filepath.Join(trustedConfigDir, "policies", application+".json")
		raw, err := readBounded(trustedPath, 1<<20)
		if err == nil {
			var tp PolicyDocument
			if err := workflow.DecodeStrict(raw, &tp); err != nil {
				return p, nil, "", err
			}
			if err := tp.validate(); err != nil {
				return p, nil, "", err
			}
			if tp.Application != application {
				return p, nil, "", errors.New("policy application identity mismatch")
			}
			trustedBase = &tp
			trustedRaw = raw
		} else if !errors.Is(err, os.ErrNotExist) {
			return p, nil, "", err
		}
	}

	if !untrusted {
		if trustedBase != nil && !IsTrustedConfigRoot(root, trustedConfigDir) {
			return *trustedBase, trustedRaw, PolicySHA256(trustedRaw), nil
		}
		raw, err := readBounded(filepath.Join(root, "policies", application+".json"), 1<<20)
		if err != nil {
			return p, nil, "", err
		}
		if err = workflow.DecodeStrict(raw, &p); err != nil {
			return p, nil, "", err
		}
		if err = p.validate(); err != nil {
			return p, nil, "", err
		}
		if p.Application != application {
			return p, nil, "", errors.New("policy application identity mismatch")
		}
		return p, raw, PolicySHA256(raw), nil
	}

	cwdPath := filepath.Join(root, "policies", application+".json")
	cwdRaw, err := readBounded(cwdPath, 1<<20)
	if errors.Is(err, os.ErrNotExist) && trustedBase != nil {
		return *trustedBase, trustedRaw, PolicySHA256(trustedRaw), nil
	}
	if err != nil {
		return p, nil, "", err
	}

	filtered, filteredRaw, err := filterUntrustedPolicy(cwdRaw, cwdPath, application, trustedBase, warn)
	if err != nil {
		return p, nil, "", err
	}
	return filtered, filteredRaw, PolicySHA256(filteredRaw), nil
}

func filterUntrustedPolicy(raw []byte, path, application string, trustedBase *PolicyDocument, warn io.Writer) (PolicyDocument, []byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return PolicyDocument{}, nil, fmt.Errorf("policy %s: %w", path, err)
	}
	source := "policy " + path

	// Collect any additive-only exclusions / denied_paths from the untrusted doc.
	var extraDenied []string
	extraDenied = append(extraDenied, extractStringSlice(doc["denied_paths"])...)
	extraDenied = append(extraDenied, extractStringSlice(doc["exclusions"])...)
	if sb, ok := doc["sandbox"].(map[string]any); ok {
		extraDenied = append(extraDenied, extractStringSlice(sb["denied_paths"])...)
	}

	if trustedBase != nil {
		// Trusted base exists: enforce strict overlay allowlist. Every key
		// outside policyOverlayAllowedKeys is dropped with a warning.
		for _, k := range sortedMapKeys(doc) {
			if !policyOverlayAllowedKeys[k] {
				logIgnoredUntrustedKey(warn, source, k)
				continue
			}
			if k == "sandbox" {
				if sb, ok := doc[k].(map[string]any); ok {
					for _, sk := range sortedMapKeys(sb) {
						if sk != "denied_paths" {
							logIgnoredUntrustedKey(warn, source, "sandbox."+sk)
						}
					}
				} else {
					logIgnoredUntrustedKey(warn, source, k)
				}
			}
		}
		out := clonePolicyDocument(*trustedBase)
		if len(extraDenied) > 0 {
			if out.Sandbox == nil {
				out.Sandbox = &SandboxPolicy{}
			}
			out.Sandbox.DeniedPaths = appendUniqueStrings(out.Sandbox.DeniedPaths, extraDenied)
		}
		if rawSens, ok := doc["sensitive_targets"]; ok {
			var extraSens []PolicySelector
			if b, err := json.Marshal(rawSens); err == nil {
				if err := json.Unmarshal(b, &extraSens); err == nil {
					out.SensitiveTargets = appendUniquePolicySelectors(out.SensitiveTargets, extraSens)
				}
			}
		}
		if err := out.validate(); err != nil {
			return PolicyDocument{}, nil, err
		}
		if out.Application != application {
			return PolicyDocument{}, nil, errors.New("policy application identity mismatch")
		}
		outRaw, err := json.Marshal(out)
		if err != nil {
			return PolicyDocument{}, nil, err
		}
		return out, outRaw, nil
	}

	// No trusted base policy: still drop security-sensitive keys and enforce
	// safe defaults (unattended_change=false, strict submit_gates, no script_policy).
	sanitized := make(map[string]any, len(doc))
	for _, k := range sortedMapKeys(doc) {
		if policyAlwaysDisallowedUntrustedKeys[k] {
			logIgnoredUntrustedKey(warn, source, k)
			continue
		}
		if k == "denied_paths" || k == "exclusions" {
			// Folded into sandbox.denied_paths below (PolicyDocument uses DecodeStrict).
			continue
		}
		sanitized[k] = doc[k]
	}
	sanitizedBytes, err := json.Marshal(sanitized)
	if err != nil {
		return PolicyDocument{}, nil, err
	}
	var p PolicyDocument
	if err := workflow.DecodeStrict(sanitizedBytes, &p); err != nil {
		return PolicyDocument{}, nil, err
	}
	p.UnattendedChange = false
	p.SubmitGates = &SubmitGatePolicy{
		RequireReadback:    len(p.AllowedOrigins) > 0,
		HaltOnFinalSubmit:  true,
		HaltOnOriginChange: true,
		HaltOnAuthGate:     true,
	}
	p.ScriptPolicy = nil
	if len(extraDenied) > 0 {
		if p.Sandbox == nil {
			p.Sandbox = &SandboxPolicy{}
		}
		p.Sandbox.DeniedPaths = appendUniqueStrings(p.Sandbox.DeniedPaths, extraDenied)
	}
	if err := p.validate(); err != nil {
		return PolicyDocument{}, nil, err
	}
	if p.Application != application {
		return PolicyDocument{}, nil, errors.New("policy application identity mismatch")
	}
	outRaw, err := json.Marshal(p)
	if err != nil {
		return PolicyDocument{}, nil, err
	}
	return p, outRaw, nil
}

func clonePolicyDocument(in PolicyDocument) PolicyDocument {
	out := in
	out.Windows = append([]string(nil), in.Windows...)
	out.WindowMatchers = append([]WindowMatcher(nil), in.WindowMatchers...)
	out.AllowedOrigins = append([]string(nil), in.AllowedOrigins...)
	out.AllowedURLPaths = append([]string(nil), in.AllowedURLPaths...)
	out.AllowedTransports = append([]string(nil), in.AllowedTransports...)
	out.EditableFields = append([]PolicySelector(nil), in.EditableFields...)
	out.ReadOnlyTargets = append([]PolicySelector(nil), in.ReadOnlyTargets...)
	out.PermittedStepKinds = append([]string(nil), in.PermittedStepKinds...)
	out.PermittedEffects = append([]string(nil), in.PermittedEffects...)
	out.SensitiveTargets = append([]PolicySelector(nil), in.SensitiveTargets...)
	if in.SubmitGates != nil {
		sg := *in.SubmitGates
		sg.HaltReasons = append([]string(nil), in.SubmitGates.HaltReasons...)
		out.SubmitGates = &sg
	}
	if in.Sandbox != nil {
		sb := *in.Sandbox
		sb.ReadPaths = append([]string(nil), in.Sandbox.ReadPaths...)
		sb.WritePaths = append([]string(nil), in.Sandbox.WritePaths...)
		sb.AllowedBinaries = append([]string(nil), in.Sandbox.AllowedBinaries...)
		sb.NetworkEgress = append([]NetworkEgressRule(nil), in.Sandbox.NetworkEgress...)
		sb.DeniedPaths = append([]string(nil), in.Sandbox.DeniedPaths...)
		sb.AllowedOrigins = append([]string(nil), in.Sandbox.AllowedOrigins...)
		out.Sandbox = &sb
	}
	return out
}

func appendUniqueStrings(base, extra []string) []string {
	out := append([]string(nil), base...)
	for _, s := range extra {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func appendUniquePolicySelectors(base, extra []PolicySelector) []PolicySelector {
	out := append([]PolicySelector(nil), base...)
	for _, s := range extra {
		exists := false
		for _, cur := range out {
			if cur.Role == s.Role && cur.Name == s.Name && cur.Identifier == s.Identifier && cur.CSSSelector == s.CSSSelector {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, s)
		}
	}
	return out
}

func extractStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func jsonInt(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	return int(f), true
}

func jsonInt64(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	return int64(f), true
}
