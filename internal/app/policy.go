package app

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// PolicySelector is the reviewed allowlist shape for UI targets. It mirrors the
// current Selector fields (role/name/identifier/ancestor/visual) plus browser
// DOM selector rules so policy documents stay tolerant while Manvi evolves
// workflow schema in parallel.
type PolicySelector struct {
	Visual      *workflow.VisualAnchor `json:"visual,omitempty"`
	Role        string                 `json:"role,omitempty"`
	Name        string                 `json:"name,omitempty"`
	Identifier  string                 `json:"identifier,omitempty"`
	Ancestor    string                 `json:"ancestor,omitempty"`
	CSSSelector string                 `json:"css_selector,omitempty"`
	ShadowPath  []string               `json:"shadow_path,omitempty"`
	FrameOrigin string                 `json:"frame_origin,omitempty"`
}

// SubmitGatePolicy defines transport-agnostic readback and multi-step halt
// requirements enforced identically across extension and CDP/BiDi transports.
type SubmitGatePolicy struct {
	RequireReadback    bool     `json:"require_readback,omitempty"`
	HaltOnFinalSubmit  bool     `json:"halt_on_final_submit,omitempty"`
	HaltOnOriginChange bool     `json:"halt_on_origin_change,omitempty"`
	HaltOnAuthGate     bool     `json:"halt_on_auth_gate,omitempty"`
	HaltReasons        []string `json:"halt_reasons,omitempty"`
}

// WindowMatcher describes a reviewed window matching rule. At least one field
// must be set; when multiple fields are set, all specified fields must match.
type WindowMatcher struct {
	Title       string `json:"title,omitempty"`
	TitlePrefix string `json:"title_prefix,omitempty"`
	ProcessName string `json:"process_name,omitempty"`
}

func (m WindowMatcher) validate() error {
	if m.Title == "" && m.TitlePrefix == "" && m.ProcessName == "" {
		return errors.New("window matcher requires title, title_prefix, or process_name")
	}
	if m.Title != "" && m.TitlePrefix != "" {
		return errors.New("window matcher cannot specify both title and title_prefix")
	}
	return nil
}

// Matches reports whether w satisfies every criterion declared by m.
func (m WindowMatcher) Matches(w computer.Window) bool {
	if m.Title == "" && m.TitlePrefix == "" && m.ProcessName == "" {
		return false
	}
	if m.Title != "" && w.Title != m.Title {
		return false
	}
	if m.TitlePrefix != "" && !strings.HasPrefix(w.Title, m.TitlePrefix) {
		return false
	}
	if m.ProcessName != "" {
		if w.ProcessIdentity == "" {
			return false
		}
		if w.ProcessIdentity != m.ProcessName {
			if strings.ContainsAny(m.ProcessName, `/\`) || filepath.Base(w.ProcessIdentity) != m.ProcessName {
				return false
			}
		}
	}
	return true
}

// allows reports whether every window matching want is also guaranteed to match
// this reviewed policy matcher (i.e., want does not widen m).
func (m WindowMatcher) allows(want WindowMatcher) bool {
	if m.validate() != nil || want.validate() != nil {
		return false
	}
	if m.Title != "" && want.Title != m.Title {
		return false
	}
	if m.TitlePrefix != "" {
		titleMatches := want.Title != "" && strings.HasPrefix(want.Title, m.TitlePrefix)
		prefixMatches := want.TitlePrefix != "" && strings.HasPrefix(want.TitlePrefix, m.TitlePrefix)
		if !titleMatches && !prefixMatches {
			return false
		}
	}
	if m.ProcessName != "" && want.ProcessName != m.ProcessName {
		return false
	}
	return true
}

func (m WindowMatcher) describe() string {
	parts := make([]string, 0, 2)
	if m.Title != "" {
		parts = append(parts, fmt.Sprintf("title=%q", m.Title))
	}
	if m.TitlePrefix != "" {
		parts = append(parts, fmt.Sprintf("title_prefix=%q", m.TitlePrefix))
	}
	if m.ProcessName != "" {
		parts = append(parts, fmt.Sprintf("process_name=%q", m.ProcessName))
	}
	if len(parts) == 0 {
		return "<empty window matcher>"
	}
	return strings.Join(parts, ", ")
}

// NetworkEgressRule describes one allowed outbound network endpoint for a
// sandboxed script when network_mode is "allowlist".
type NetworkEgressRule struct {
	Host   string `json:"host"`
	Port   uint16 `json:"port,omitempty"`
	Scheme string `json:"scheme,omitempty"`
}

// SandboxPolicy declares reviewed OS sandbox capabilities for native broker
// script actions (run_command, run_script, eval_browser_script).
type SandboxPolicy struct {
	ReadPaths       []string            `json:"read_paths,omitempty"`
	WritePaths      []string            `json:"write_paths,omitempty"`
	AllowedBinaries []string            `json:"allowed_binaries,omitempty"`
	NetworkMode     string              `json:"network_mode,omitempty"`
	NetworkEgress   []NetworkEgressRule `json:"network_egress,omitempty"`
	DeniedPaths     []string            `json:"denied_paths,omitempty"`
	AllowedOrigins  []string            `json:"allowed_origins,omitempty"`
	MaxTimeoutMS    uint64              `json:"max_timeout_ms,omitempty"`
	MaxOutputBytes  int                 `json:"max_output_bytes,omitempty"`
}

// SandboxManifest is the wire shape serialized into desktop-core's Attach
// payload. Field names match native/crates/desktop-core/src/lib.rs with
// deny_unknown_fields intact.
type SandboxManifest struct {
	ReadPaths       []string            `json:"read_paths,omitempty"`
	WritePaths      []string            `json:"write_paths,omitempty"`
	AllowedBinaries []string            `json:"allowed_binaries,omitempty"`
	NetworkMode     string              `json:"network_mode,omitempty"`
	NetworkEgress   []NetworkEgressRule `json:"network_egress,omitempty"`
	DeniedPaths     []string            `json:"denied_paths,omitempty"`
	MaxTimeoutMS    uint64              `json:"max_timeout_ms,omitempty"`
	MaxOutputBytes  int                 `json:"max_output_bytes,omitempty"`
}

const (
	maxSandboxEntries     = 128
	maxSandboxTimeoutMS   = 60_000
	defaultSandboxTimeout = 5_000
	maxSandboxOutputBytes = 8_192
)

var defaultDeniedSandboxSegments = []string{
	".local",
	".devcouncil",
	".ssh",
	".aws",
	".gnupg",
	".kube",
	".netrc",
	".npmrc",
	".pypirc",
	".git-credentials",
	".env",
}

// PolicyDocument is the reviewed application allowlist. Profiles and overlays
// may only narrow it — never widen windows, origins, targets, kinds, effects,
// transports, script_policy entries, or the unattended_change flag.
type PolicyDocument struct {
	SchemaVersion      int               `json:"schema_version"`
	Application        string            `json:"application"`
	Windows            []string          `json:"windows,omitempty"`
	WindowMatchers     []WindowMatcher   `json:"window_matchers,omitempty"`
	AllowedOrigins     []string          `json:"allowed_origins,omitempty"`
	AllowedURLPaths    []string          `json:"allowed_url_paths,omitempty"`
	AllowedTransports  []string          `json:"allowed_transports,omitempty"`
	SubmitGates        *SubmitGatePolicy `json:"submit_gates,omitempty"`
	EditableFields     []PolicySelector  `json:"editable_fields"`
	ReadOnlyTargets    []PolicySelector  `json:"read_only_targets"`
	PermittedStepKinds []string          `json:"permitted_step_kinds"`
	PermittedEffects   []string          `json:"permitted_effects"`
	SensitiveTargets   []PolicySelector  `json:"sensitive_targets"`
	UnattendedChange   bool              `json:"unattended_change"`
	Sandbox            *SandboxPolicy    `json:"sandbox,omitempty"`
	ScriptPolicy       *ScriptPolicy     `json:"script_policy,omitempty"`
}

// PolicySHA256 returns the SHA-256 hex digest of the reviewed policy bytes.
// Callers must hash the exact on-disk document admitted into a run.
func PolicySHA256(raw []byte) string { return digest(raw) }

func (a *App) loadPolicy(application string) (PolicyDocument, []byte, string, error) {
	var p PolicyDocument
	if application == "" || strings.Contains(application, "/") || strings.Contains(application, `\`) || strings.Contains(application, "..") {
		return p, nil, "", errors.New("invalid policy application id")
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "policies", application+".json"), 1<<20)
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

// maxBrowserURLBytes bounds a page URL. Real ones carry long queries, so this is
// far above the bound on a reviewed origin.
const maxBrowserURLBytes = 16 << 10

// CanonicalOrigin parses and validates an http(s) origin or URL and returns its
// canonical scheme://host[:port] origin without path, query, or fragment.
func CanonicalOrigin(raw string) (string, error) {
	if raw == "" || len(raw) > maxBrowserURLBytes || strings.ContainsAny(raw, " \t\r\n") {
		return "", errors.New("origin must be non-empty and bounded")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid origin %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("origin %q must use http or https", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("origin %q must not contain userinfo", raw)
	}
	if u.Host == "" || u.Hostname() == "" || strings.Contains(u.Hostname(), "*") {
		return "", fmt.Errorf("origin %q requires a concrete host", raw)
	}
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && strings.HasSuffix(host, ":443")) ||
		(u.Scheme == "http" && strings.HasSuffix(host, ":80")) {
		host = u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		host = strings.ToLower(host)
	}
	return u.Scheme + "://" + host, nil
}

func validateStrictOrigin(raw string) error {
	if len(raw) > 256 {
		return errors.New("origin must be non-empty and bounded")
	}
	canon, err := CanonicalOrigin(raw)
	if err != nil {
		return err
	}
	if raw != canon {
		return fmt.Errorf("origin %q must be canonical %q without path, query, or trailing slash", raw, canon)
	}
	return nil
}

func (p PolicyDocument) validate() error {
	if (p.SchemaVersion != 1 && p.SchemaVersion != 2) || p.Application == "" {
		return errors.New("policy identity is invalid")
	}
	if p.ScriptPolicy != nil {
		if p.SchemaVersion != 2 {
			return errors.New("script_policy requires schema_version 2")
		}
		if p.Sandbox != nil {
			return errors.New("policy cannot declare both sandbox and script_policy: host-plane steps run outside the sandbox")
		}
		if err := p.ScriptPolicy.validate(); err != nil {
			return fmt.Errorf("policy script_policy: %w", err)
		}
	}
	if len(p.Windows) == 0 && len(p.WindowMatchers) == 0 && len(p.AllowedOrigins) == 0 {
		return errors.New("policy requires at least one window title, window matcher, or allowed origin")
	}
	seenWindow := map[string]bool{}
	for _, w := range p.Windows {
		if w == "" || seenWindow[w] {
			return errors.New("policy windows must be non-empty and unique")
		}
		seenWindow[w] = true
	}
	seenMatcher := map[WindowMatcher]bool{}
	for _, m := range p.WindowMatchers {
		if err := m.validate(); err != nil {
			return fmt.Errorf("policy window_matchers: %w", err)
		}
		if seenMatcher[m] {
			return errors.New("policy window_matchers must be unique")
		}
		seenMatcher[m] = true
	}
	seenOrigin := map[string]bool{}
	for _, o := range p.AllowedOrigins {
		if err := validateStrictOrigin(o); err != nil {
			return fmt.Errorf("policy allowed_origins: %w", err)
		}
		if seenOrigin[o] {
			return fmt.Errorf("policy allowed_origins contains duplicate %q", o)
		}
		seenOrigin[o] = true
	}
	seenPath := map[string]bool{}
	for _, pathPrefix := range p.AllowedURLPaths {
		if pathPrefix == "" || !strings.HasPrefix(pathPrefix, "/") || strings.Contains(pathPrefix, "..") || seenPath[pathPrefix] {
			return fmt.Errorf("policy allowed_url_paths entry %q must be a unique normalized path starting with /", pathPrefix)
		}
		seenPath[pathPrefix] = true
	}
	seenTransport := map[string]bool{}
	for _, tr := range p.AllowedTransports {
		if tr != string(TransportExtension) && tr != string(TransportCDP) && tr != string(TransportBiDi) {
			return fmt.Errorf("policy permits unsupported browser transport %q", tr)
		}
		if seenTransport[tr] {
			return fmt.Errorf("policy allowed_transports contains duplicate %q", tr)
		}
		seenTransport[tr] = true
	}
	if p.SubmitGates != nil {
		for _, reason := range p.SubmitGates.HaltReasons {
			if !ValidFlowHaltReason(FlowHaltReason(reason)) {
				return fmt.Errorf("policy submit_gates contains unsupported halt reason %q", reason)
			}
		}
	}
	if len(p.PermittedStepKinds) == 0 || len(p.PermittedEffects) == 0 {
		return errors.New("policy requires permitted step kinds and effects")
	}
	for _, kind := range p.PermittedStepKinds {
		if kind == "" {
			return errors.New("policy permitted_step_kinds contains an empty value")
		}
	}
	for _, effect := range p.PermittedEffects {
		if effect != "read" && effect != "change" {
			return fmt.Errorf("policy permits unsupported effect %q", effect)
		}
	}
	for _, field := range []struct {
		name string
		list []PolicySelector
	}{
		{"editable_fields", p.EditableFields},
		{"read_only_targets", p.ReadOnlyTargets},
		{"sensitive_targets", p.SensitiveTargets},
	} {
		for _, s := range field.list {
			if err := s.validate(); err != nil {
				return fmt.Errorf("policy %s: %w", field.name, err)
			}
		}
	}
	if p.Sandbox != nil {
		if err := p.Sandbox.validate(); err != nil {
			return fmt.Errorf("policy sandbox: %w", err)
		}
	}
	return nil
}

func pathHasTraversal(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func pathHitsDefaultDenied(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		for _, denied := range defaultDeniedSandboxSegments {
			if strings.EqualFold(nativeSegment(seg), denied) {
				return true
			}
		}
	}
	return false
}

func validateSandboxPathEntry(p, label string, rejectDefaultDenied, requireAbs bool) error {
	if strings.TrimSpace(p) == "" || len(p) > maxSandboxOutputBytes || strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("%s must be nonempty, bounded, and contain no NUL", label)
	}
	if requireAbs && !filepath.IsAbs(p) {
		return fmt.Errorf("%s must be an absolute path", label)
	}
	if pathHasTraversal(p) {
		return fmt.Errorf("%s must not contain path traversal segments", label)
	}
	if rejectDefaultDenied && pathHitsDefaultDenied(p) {
		return fmt.Errorf("%s targets a default-denied state or credential path", label)
	}
	return nil
}

func (s SandboxPolicy) validate() error {
	if len(s.ReadPaths) > maxSandboxEntries ||
		len(s.WritePaths) > maxSandboxEntries ||
		len(s.AllowedBinaries) > maxSandboxEntries ||
		len(s.NetworkEgress) > maxSandboxEntries ||
		len(s.DeniedPaths) > maxSandboxEntries ||
		len(s.AllowedOrigins) > maxSandboxEntries {
		return errors.New("sandbox policy exceeds entry limit")
	}
	for _, p := range s.ReadPaths {
		if err := validateSandboxPathEntry(p, "read_paths", true, true); err != nil {
			return err
		}
	}
	for _, p := range s.WritePaths {
		if err := validateSandboxPathEntry(p, "write_paths", true, true); err != nil {
			return err
		}
	}
	for _, p := range s.DeniedPaths {
		if err := validateSandboxPathEntry(p, "denied_paths", false, true); err != nil {
			return err
		}
	}
	for _, b := range s.AllowedBinaries {
		if err := validateSandboxPathEntry(b, "allowed_binaries", true, false); err != nil {
			return err
		}
	}
	mode := s.NetworkMode
	if mode == "" {
		mode = "deny_all"
	}
	switch mode {
	case "deny_all":
		if len(s.NetworkEgress) > 0 {
			return errors.New("network_egress requires network_mode=allowlist")
		}
	case "allowlist":
		if len(s.NetworkEgress) == 0 {
			return errors.New("network_mode=allowlist requires at least one network_egress rule")
		}
		for _, rule := range s.NetworkEgress {
			if strings.TrimSpace(rule.Host) == "" || strings.ContainsAny(rule.Host, " \t\r\n\x00") {
				return errors.New("network_egress host must be nonempty without whitespace or NUL")
			}
			if rule.Scheme != "" && rule.Scheme != "http" && rule.Scheme != "https" {
				return fmt.Errorf("unsupported network_egress scheme %q", rule.Scheme)
			}
		}
	default:
		return fmt.Errorf("unsupported network_mode %q", s.NetworkMode)
	}
	if s.MaxTimeoutMS > maxSandboxTimeoutMS {
		return errors.New("max_timeout_ms exceeds 60000")
	}
	if s.MaxOutputBytes < 0 || s.MaxOutputBytes > maxSandboxOutputBytes {
		return errors.New("max_output_bytes exceeds 8192")
	}
	return nil
}

// CompileSandboxManifest translates the reviewed PolicyDocument sandbox rules
// into the wire SandboxManifest sent to desktop-core on broker Attach.
func (p PolicyDocument) CompileSandboxManifest() *SandboxManifest {
	if p.Sandbox == nil {
		return nil
	}
	mode := p.Sandbox.NetworkMode
	if mode == "" {
		mode = "deny_all"
	}
	timeout := p.Sandbox.MaxTimeoutMS
	if timeout == 0 {
		timeout = defaultSandboxTimeout
	}
	outputLimit := p.Sandbox.MaxOutputBytes
	if outputLimit == 0 {
		outputLimit = maxSandboxOutputBytes
	}
	m := &SandboxManifest{
		ReadPaths:       append([]string(nil), p.Sandbox.ReadPaths...),
		WritePaths:      append([]string(nil), p.Sandbox.WritePaths...),
		AllowedBinaries: append([]string(nil), p.Sandbox.AllowedBinaries...),
		NetworkMode:     mode,
		NetworkEgress:   append([]NetworkEgressRule(nil), p.Sandbox.NetworkEgress...),
		DeniedPaths:     append([]string(nil), p.Sandbox.DeniedPaths...),
		MaxTimeoutMS:    timeout,
		MaxOutputBytes:  outputLimit,
	}
	return m
}

func (s PolicySelector) validate() error {
	if s.Name == "" && s.Identifier == "" && s.Visual == nil && s.CSSSelector == "" {
		return errors.New("selector needs a name, identifier, visual anchor, or css_selector")
	}
	if len(s.CSSSelector) > 1024 {
		return errors.New("css_selector exceeds maximum length")
	}
	if len(s.ShadowPath) > ComposedMaxDepth {
		return fmt.Errorf("shadow_path exceeds maximum depth %d", ComposedMaxDepth)
	}
	for _, host := range s.ShadowPath {
		if host == "" || len(host) > 512 {
			return errors.New("shadow_path entries must be non-empty and bounded")
		}
	}
	if s.FrameOrigin != "" {
		if err := validateStrictOrigin(s.FrameOrigin); err != nil {
			return fmt.Errorf("selector frame_origin: %w", err)
		}
	}
	if s.Visual != nil {
		if err := s.Visual.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (s PolicySelector) equal(other PolicySelector) bool {
	if s.Role != other.Role ||
		s.Name != other.Name ||
		s.Identifier != other.Identifier ||
		s.Ancestor != other.Ancestor ||
		s.CSSSelector != other.CSSSelector ||
		s.FrameOrigin != other.FrameOrigin ||
		!slices.Equal(s.ShadowPath, other.ShadowPath) {
		return false
	}
	return visualEqual(s.Visual, other.Visual)
}

// visualEqual treats geometry as part of the allowlist identity. The digest
// only names the template; a larger search region or a different click point
// is a different selector.
func visualEqual(a, b *workflow.VisualAnchor) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s PolicySelector) label() string {
	if s.Name != "" {
		return s.Name
	}
	if s.Identifier != "" {
		return s.Identifier
	}
	if s.CSSSelector != "" {
		return s.CSSSelector
	}
	if s.Visual != nil {
		return "visual:" + s.Visual.SHA256
	}
	return s.Role
}

func (s PolicySelector) toComputer() computer.Selector {
	return computer.Selector{Visual: s.Visual, Role: s.Role, Name: s.Name, Identifier: s.Identifier, AncestorName: s.Ancestor}
}

func policySelectorFromComputer(s computer.Selector) PolicySelector {
	return PolicySelector{Visual: s.Visual, Role: s.Role, Name: s.Name, Identifier: s.Identifier, Ancestor: s.AncestorName}
}

func policySelectorFromWorkflow(s workflow.Selector) PolicySelector {
	primary := s.Primary()
	ps := PolicySelector{Visual: primary.Visual, Role: primary.Role, Name: primary.Name, Identifier: primary.Identifier, Ancestor: primary.Ancestor}
	if primary.Backend != nil && primary.Backend.Locator != "" {
		ps.CSSSelector = primary.Backend.Locator
	}
	return ps
}

func (s PolicySelector) equalSemantic(other PolicySelector) bool {
	if s.Role != other.Role ||
		s.Name != other.Name ||
		s.Identifier != other.Identifier ||
		s.Ancestor != other.Ancestor {
		return false
	}
	return visualEqual(s.Visual, other.Visual)
}

func (p PolicyDocument) containsBrowserSemanticSelector(list []PolicySelector, want PolicySelector) bool {
	if len(p.AllowedOrigins) == 0 || want.CSSSelector != "" || (want.Name == "" && want.Identifier == "") {
		return false
	}
	for _, allowed := range list {
		if allowed.equalSemantic(want) {
			return true
		}
	}
	return false
}

func (p PolicyDocument) containsSelector(list []PolicySelector, want PolicySelector) bool {
	for _, allowed := range list {
		if allowed.equal(want) {
			return true
		}
	}
	return false
}

// AllowsWindow admits a desktop target by reviewed window title only. A browser
// page chooses its own window title, so a title that reads like an allowed origin
// proves nothing; origins are checked with AllowsOrigin on the page's real URL.
func (p PolicyDocument) AllowsWindow(title string) bool {
	return p.AllowsWindowMatcher(WindowMatcher{Title: title})
}

func (p PolicyDocument) AllowsWindowMatcher(want WindowMatcher) bool {
	if want.validate() != nil {
		return false
	}
	for _, w := range p.Windows {
		if (WindowMatcher{Title: w}).allows(want) {
			return true
		}
	}
	for _, m := range p.WindowMatchers {
		if m.allows(want) {
			return true
		}
	}
	return false
}

// AllowsOrigin reports whether rawOriginOrURL resolves to an http(s) origin
// explicitly listed in AllowedOrigins (default-deny).
func (p PolicyDocument) AllowsOrigin(rawOriginOrURL string) bool {
	if len(p.AllowedOrigins) == 0 {
		return false
	}
	canon, err := CanonicalOrigin(rawOriginOrURL)
	if err != nil {
		return false
	}
	return slices.Contains(p.AllowedOrigins, canon)
}

// AllowsURL verifies both the canonical origin and any configured AllowedURLPaths
// prefix filters (default-deny on origin mismatch or path outside allowlist).
func (p PolicyDocument) AllowsURL(rawURL string) bool {
	if !p.AllowsOrigin(rawURL) {
		return false
	}
	if len(p.AllowedURLPaths) == 0 {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	// A server may resolve dot segments, encoded ones included, and end up
	// outside the prefix that was matched.
	for _, seg := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return false
		}
	}
	for _, allowed := range p.AllowedURLPaths {
		if allowed == "/" {
			return true
		}
		if path == allowed || strings.HasPrefix(path, strings.TrimRight(allowed, "/")+"/") {
			return true
		}
	}
	return false
}

// AllowsDOMSelector checks whether a browser DOM selector is admitted under
// either EditableFields (when requireEditable is true) or ReadOnlyTargets /
// EditableFields (when requireEditable is false).
func (p PolicyDocument) AllowsDOMSelector(sel DOMSelector, requireEditable bool) bool {
	want := PolicySelector{
		Role:        sel.Role,
		Name:        sel.Name,
		Identifier:  sel.Identifier,
		CSSSelector: sel.CSSSelector,
		ShadowPath:  sel.ShadowPath,
		FrameOrigin: sel.FrameOrigin,
	}
	if want.FrameOrigin != "" && !p.AllowsOrigin(want.FrameOrigin) {
		return false
	}
	if requireEditable {
		return p.containsSelector(p.EditableFields, want)
	}
	return p.containsSelector(p.ReadOnlyTargets, want) || p.containsSelector(p.EditableFields, want)
}

// AllowsTransport reports whether the policy permits the given browser transport.
// When AllowedTransports is empty, browser policies with AllowedOrigins admit
// neither transport unless explicitly listed (default-deny).
func (p PolicyDocument) AllowsTransport(transport BrowserTransportKind) bool {
	if len(p.AllowedTransports) == 0 {
		return false
	}
	return slices.Contains(p.AllowedTransports, string(transport))
}

// RequiresReadback reports whether controlled-input write readback verification
// is required before advancing or submitting. Defaults to true for browser policies.
func (p PolicyDocument) RequiresReadback() bool {
	if p.SubmitGates == nil {
		return len(p.AllowedOrigins) > 0
	}
	return p.SubmitGates.RequireReadback
}

// ShouldHaltReason reports whether a FlowHaltReason must halt execution under
// the policy's submit gates. Final submit, origin change, and MFA/CAPTCHA halt
// by default whenever unattended_change is false or the gate is enabled.
func (p PolicyDocument) ShouldHaltReason(reason FlowHaltReason) bool {
	if reason == "" {
		return false
	}
	if p.SubmitGates != nil {
		if slices.Contains(p.SubmitGates.HaltReasons, string(reason)) {
			return true
		}
		if reason == HaltFinalSubmit && p.SubmitGates.HaltOnFinalSubmit {
			return true
		}
		if reason == HaltOriginChanged && p.SubmitGates.HaltOnOriginChange {
			return true
		}
		if reason == HaltMFAOrCaptcha && p.SubmitGates.HaltOnAuthGate {
			return true
		}
	}
	switch reason {
	case HaltOriginChanged, HaltMFAOrCaptcha:
		return true
	case HaltFinalSubmit:
		return !p.UnattendedChange
	default:
		return false
	}
}

func (p PolicyDocument) AllowsReadOnly(s computer.Selector) bool {
	want := policySelectorFromComputer(s)
	return p.containsSelector(p.ReadOnlyTargets, want) || p.containsBrowserSemanticSelector(p.ReadOnlyTargets, want)
}

func (p PolicyDocument) AllowsEditable(s workflow.Selector) bool {
	want := policySelectorFromWorkflow(s)
	return p.containsSelector(p.EditableFields, want) || p.containsBrowserSemanticSelector(p.EditableFields, want)
}

func (p PolicyDocument) AllowsStepKind(kind string) bool {
	return slices.Contains(p.PermittedStepKinds, kind)
}

func (p PolicyDocument) AllowsEffect(effect string) bool {
	return slices.Contains(p.PermittedEffects, effect)
}

func (p PolicyDocument) SensitiveComputerSelectors() []computer.Selector {
	out := make([]computer.Selector, 0, len(p.SensitiveTargets))
	for _, s := range p.SensitiveTargets {
		out = append(out, s.toComputer())
	}
	return out
}
