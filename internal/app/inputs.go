package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// maxInputsStoreBytes bounds one application's store file, blobs excluded.
const maxInputsStoreBytes = 1 << 20

// parameterName is the capability parameter spelling workflow.Compile accepts.
var parameterName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,95}$`)

// passwordCSSSelector matches CSS attribute selectors targeting password inputs
// (for example input[type="password"], [type='password'], [type=password]).
var passwordCSSSelector = regexp.MustCompile(`(?i)\[\s*type\s*(?:[*^$|~]?=)\s*["']?password["']?\s*\]`)

// InsertTarget identifies the destination control for blind secret injection.
// A target addresses either a native desktop control (tenant, pid, role, name,
// identifier, window) or a browser DOM input (tenant, expected_origin,
// css_selector, shadow_path, frame_origin).
type InsertTarget struct {
	Role       string `json:"role,omitempty"`
	Name       string `json:"name,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	Window     string `json:"window,omitempty"`
	PID        uint32 `json:"pid,omitempty"`
	// Tenant names the reviewed desktop or browser profile the control belongs
	// to. The built-in injector refuses a target without one.
	Tenant string `json:"tenant,omitempty"`
	// Browser target fields.
	ExpectedOrigin string   `json:"expected_origin,omitempty"`
	CSSSelector    string   `json:"css_selector,omitempty"`
	ShadowPath     []string `json:"shadow_path,omitempty"`
	FrameOrigin    string   `json:"frame_origin,omitempty"`
}

func (t InsertTarget) isBrowser() bool {
	return strings.TrimSpace(t.ExpectedOrigin) != "" ||
		strings.TrimSpace(t.CSSSelector) != "" ||
		len(t.ShadowPath) > 0 ||
		strings.TrimSpace(t.FrameOrigin) != ""
}

func (t InsertTarget) domSelector() DOMSelector {
	return DOMSelector{
		CSSSelector: t.CSSSelector,
		ShadowPath:  append([]string(nil), t.ShadowPath...),
		FrameOrigin: t.FrameOrigin,
		Role:        t.Role,
		Name:        t.Name,
		Identifier:  t.Identifier,
	}
}

func isPasswordCSSSelector(css string) bool {
	return passwordCSSSelector.MatchString(css)
}

func (t InsertTarget) validate() error {
	if strings.EqualFold(strings.TrimSpace(t.Role), "password") {
		return errors.New("insert-input refuses password targets")
	}
	if t.isBrowser() {
		if t.PID != 0 || strings.TrimSpace(t.Window) != "" {
			return errors.New("insert-input target cannot mix desktop and browser fields")
		}
		if len(t.Tenant) > 128 || len(t.Role) > 128 || len(t.Name) > 512 || len(t.Identifier) > 512 {
			return errors.New("insert-input browser target exceeds field length bounds")
		}
		if strings.TrimSpace(t.ExpectedOrigin) == "" {
			return errors.New("insert-input browser target requires expected_origin")
		}
		if err := validateStrictOrigin(t.ExpectedOrigin); err != nil {
			return fmt.Errorf("insert-input browser target expected_origin: %w", err)
		}
		if strings.TrimSpace(t.CSSSelector) == "" || len(t.CSSSelector) > 1024 {
			return errors.New("insert-input browser target requires a bounded css_selector")
		}
		if isPasswordCSSSelector(t.CSSSelector) {
			return errors.New("insert-input refuses password targets")
		}
		if len(t.ShadowPath) > ComposedMaxDepth {
			return fmt.Errorf("insert-input browser target shadow_path exceeds maximum depth %d", ComposedMaxDepth)
		}
		for _, host := range t.ShadowPath {
			if strings.TrimSpace(host) == "" || len(host) > 512 {
				return errors.New("insert-input browser target shadow_path entries must be non-empty and bounded")
			}
		}
		if t.FrameOrigin != "" {
			if err := validateStrictOrigin(t.FrameOrigin); err != nil {
				return fmt.Errorf("insert-input browser target frame_origin: %w", err)
			}
		}
		return nil
	}
	if (strings.TrimSpace(t.Name) == "" && strings.TrimSpace(t.Identifier) == "") ||
		len(t.Name) > 512 || len(t.Identifier) > 512 || len(t.Role) > 128 || len(t.Window) > 512 || len(t.Tenant) > 128 {
		return errors.New("insert-input target requires a bounded name or identifier")
	}
	return nil
}

// InsertApprovalRequest carries only non-secret metadata to an approval gate.
type InsertApprovalRequest struct {
	Application string       `json:"application"`
	Key         string       `json:"key"`
	Target      InsertTarget `json:"target"`
}

// InsertApprovalGate approves or denies a default-mode insert-input request.
type InsertApprovalGate func(ctx context.Context, req InsertApprovalRequest) (bool, error)

// InputInjector verifies a target control and injects resolved vault values
// directly into the target without returning secrets to the caller.
type InputInjector interface {
	VerifyTarget(ctx context.Context, target InsertTarget) error
	InjectText(ctx context.Context, target InsertTarget, text string) error
	InjectFile(ctx context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error
}

var (
	_ InputInjector = brokerInputInjector{}
	_ InputInjector = browserInputInjector{}
	_ InputInjector = compositeInputInjector{}
)

// BrowserAdapterFactory resolves a BrowserDOMAdapter for a reviewed browser
// insert-input target under policy. Interactive sessions must use the extension
// bridge and never silently fall back to CDP.
type BrowserAdapterFactory func(ctx context.Context, policy PolicyDocument, target InsertTarget) (BrowserDOMAdapter, error)

// SetInsertApprovalGate installs an interactive human approval gate for
// default-mode insert-input. Passing nil clears the gate.
func (a *App) SetInsertApprovalGate(gate InsertApprovalGate) {
	a.mu.Lock()
	a.approvalGate = gate
	a.interactiveGate = gate != nil
	a.mu.Unlock()
}

// SetFailClosedInsertApprovalGate installs a non-interactive fail-closed gate
// for headless hosts so caller-supplied approved booleans are rejected and
// default-mode agents remain refused until an interactive human gate is active.
func (a *App) SetFailClosedInsertApprovalGate(reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "no interactive approval host is attached"
	}
	a.mu.Lock()
	a.approvalGate = func(_ context.Context, _ InsertApprovalRequest) (bool, error) {
		return false, errors.New(reason)
	}
	a.interactiveGate = false
	a.mu.Unlock()
}

// HasInteractiveApprovalGate reports whether an interactive human approval gate
// is currently active on this App.
func (a *App) HasInteractiveApprovalGate() bool {
	a.mu.Lock()
	active := a.approvalGate != nil && a.interactiveGate
	a.mu.Unlock()
	return active
}

// SetInputInjector installs a target verifier and injector for insert-input.
func (a *App) SetInputInjector(inj InputInjector) {
	a.mu.Lock()
	a.inputInjector = inj
	a.mu.Unlock()
}

// SetBrowserAdapterFactory installs a factory for browser insert-input targets.
func (a *App) SetBrowserAdapterFactory(fn BrowserAdapterFactory) {
	a.mu.Lock()
	a.browserAdapterFactory = fn
	a.mu.Unlock()
}

// inputsPolicy is the reviewed catalog for an inputs application. It has no
// window or desktop allowlist, so it cannot be the bank policy and the bank
// policy cannot be decoded as one.
type inputsPolicy struct {
	SchemaVersion int                  `json:"schema_version"`
	Application   string               `json:"application"`
	Parameters    []workflow.Parameter `json:"parameters"`
}

type inputsBinding struct {
	Profile     Profile
	Policy      inputsPolicy
	PolicyBytes []byte
}

type inputsDocument struct {
	SchemaVersion int                       `json:"schema_version"`
	Application   string                    `json:"application"`
	Values        map[string]workflow.Value `json:"values"`
}

type inputsPutRequest struct {
	Application string         `json:"application"`
	Key         string         `json:"key"`
	Value       workflow.Value `json:"value"`
}

type inputsKeyRequest struct {
	Application string `json:"application"`
	Key         string `json:"key"`
}

type inputsListRequest struct {
	Application string `json:"application"`
}

type inputsInsertRequest struct {
	Application string       `json:"application"`
	Key         string       `json:"key"`
	Target      InsertTarget `json:"target"`
	Approved    bool         `json:"approved,omitempty"`
}

type inputsInsertResult struct {
	Injected bool         `json:"injected"`
	Key      string       `json:"key"`
	Target   InsertTarget `json:"target"`
}

type inputsProfileInfo struct {
	Application string               `json:"application"`
	Tenant      string               `json:"tenant"`
	Parameters  []workflow.Parameter `json:"parameters"`
}

// An inputs profile is identified by kind "inputs". It is not north or south,
// it has no window, and its policy file is policies/<application>.json decoded
// as an inputs catalog rather than the bank allowlist.
func (a *App) inputsProfile(application string) (inputsBinding, error) {
	var out inputsBinding
	if err := validInputsApplication(application); err != nil {
		return out, err
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "profiles", application+".json"), 1<<20)
	if err != nil {
		return out, err
	}
	var p Profile
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return out, err
	}
	if p.SchemaVersion != 1 || p.Application != application || p.Tenant != application {
		return out, errors.New("inputs profile identity mismatch")
	}
	if p.Kind != ProfileKindInputs {
		return out, errors.New("inputs loader requires kind inputs")
	}
	if p.Tenant == "north" || p.Tenant == "south" {
		return out, errors.New("inputs profile is not a bank tenant")
	}
	if p.WindowTitle != "" || p.WindowMatcher != nil || p.InputsApplication != "" || len(p.ReadOnlyTargets) != 0 || p.Overlay != "" || len(p.Overlays) != 0 {
		return out, errors.New("inputs profile has no window, broker target, or discovery overlay")
	}
	if p.Policy == "" {
		p.Policy = p.Application
	}
	if p.Policy != p.Application || p.Policy == BankApplication {
		return out, errors.New("inputs profile cannot reuse the bank policy")
	}
	policy, policyBytes, err := a.loadInputsPolicy(p.Policy)
	if err != nil {
		return out, err
	}
	if err = validateParameterList(p.Parameters, true); err != nil {
		return out, err
	}
	if err = validateParameterList(policy.Parameters, true); err != nil {
		return out, err
	}
	if !sameParameters(p.Parameters, policy.Parameters) {
		return out, errors.New("inputs profile widens the reviewed parameter catalog")
	}
	out = inputsBinding{Profile: p, Policy: policy, PolicyBytes: policyBytes}
	return out, nil
}

func validInputsApplication(id string) error {
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, `\`) || strings.Contains(id, "..") || !parameterName.MatchString(id) {
		return errors.New("invalid inputs application")
	}
	if id == BankApplication {
		return errors.New("inputs application cannot be jarvis-bank")
	}
	return nil
}

func (a *App) loadInputsPolicy(application string) (inputsPolicy, []byte, error) {
	var p inputsPolicy
	if err := validInputsApplication(application); err != nil {
		return p, nil, err
	}
	raw, err := readBounded(filepath.Join(a.cfg.Root, "policies", application+".json"), 1<<20)
	if err != nil {
		return p, nil, err
	}
	// The bank document has windows and targets. Strict decoding refuses those
	// fields, so this loader cannot accept policies/jarvis-bank.json.
	if err = workflow.DecodeStrict(raw, &p); err != nil {
		return p, nil, fmt.Errorf("inputs policy refused: %w", err)
	}
	if p.SchemaVersion != 1 || p.Application != application {
		return p, nil, errors.New("inputs policy identity mismatch")
	}
	return p, raw, nil
}

func validateParameterList(params []workflow.Parameter, inputsCatalog bool) error {
	if inputsCatalog && len(params) == 0 {
		return errors.New("inputs profile declares no parameters")
	}
	seen := map[string]bool{}
	for _, p := range params {
		if !parameterName.MatchString(p.Name) || seen[p.Name] {
			return fmt.Errorf("invalid parameter %q", p.Name)
		}
		seen[p.Name] = true
		switch p.Type {
		case "string", "integer", "boolean", "money", "object", "array", "file":
		default:
			return fmt.Errorf("parameter %s has unsupported type %q", p.Name, p.Type)
		}
		if p.Type != "file" && (p.MIMEType != "" || p.MaxBytes != 0) {
			return fmt.Errorf("parameter %s only allows mime_type and max_bytes on file parameters", p.Name)
		}
		if p.Type == "file" {
			if p.MIMEType != "" && !workflow.AllowedFileMIMEType(p.MIMEType) {
				return fmt.Errorf("parameter %s has unsupported mime_type %q", p.Name, p.MIMEType)
			}
			if p.MaxBytes < 0 || p.MaxBytes > workflow.MaxFileAttachmentBytes {
				return fmt.Errorf("parameter %s max_bytes exceeds limit", p.Name)
			}
		}
		if !inputsCatalog {
			continue
		}
		if !p.Sensitive {
			return fmt.Errorf("inputs parameter %s must be sensitive", p.Name)
		}
		switch p.Type {
		case "string", "object", "array", "file":
		default:
			return fmt.Errorf("inputs parameter %s must be a sensitive string, object, array, or file", p.Name)
		}
		if p.Name == "member_id" || p.Name == "subaccount_name" {
			return fmt.Errorf("inputs profile reuses bank parameter %s", p.Name)
		}
	}
	return nil
}

func sameParameters(a, b []workflow.Parameter) bool {
	if len(a) != len(b) {
		return false
	}
	got := make(map[string]workflow.Parameter, len(a))
	for _, p := range a {
		got[p.Name] = p
	}
	for _, p := range b {
		if got[p.Name] != p {
			return false
		}
	}
	return true
}

// sensitiveInputs admits only names the profile declares. Sensitivity is the
// profile's flag, not a fixed member_id/subaccount_name pair.
func sensitiveInputs(profile Profile, inputs map[string]workflow.Value) ([]workflow.Parameter, error) {
	declared := make(map[string]workflow.Parameter, len(profile.Parameters))
	for _, p := range profile.Parameters {
		if _, dup := declared[p.Name]; dup || p.Name == "" {
			return nil, errors.New("profile declares an invalid parameter")
		}
		declared[p.Name] = p
	}
	for name, value := range inputs {
		param, ok := declared[name]
		if !ok {
			return nil, errors.New("unknown parameter")
		}
		if value.Type != param.Type {
			return nil, fmt.Errorf("parameter %s has type %s", name, value.Type)
		}
		if err := value.Validate(); err != nil {
			return nil, err
		}
	}
	out := make([]workflow.Parameter, 0, len(inputs))
	for _, param := range profile.Parameters {
		if _, ok := inputs[param.Name]; !ok {
			continue
		}
		out = append(out, workflow.Parameter{Name: param.Name, Type: param.Type, Sensitive: param.Sensitive})
	}
	return out, nil
}

// validateTaskInputs checks the inputs of a task before a capability is chosen.
// A name the profile does not declare is allowed here, because a distilled
// capability can declare parameters of its own; the matched capability then has
// to accept it, and until then its value counts as sensitive.
func validateTaskInputs(profile Profile, inputs map[string]workflow.Value) error {
	declared := map[string]workflow.Parameter{}
	for _, p := range profile.Parameters {
		declared[p.Name] = p
	}
	for name, value := range inputs {
		if err := value.Validate(); err != nil {
			return err
		}
		if p, ok := declared[name]; ok && value.Type != p.Type {
			return fmt.Errorf("parameter %s has type %s", name, value.Type)
		}
	}
	return nil
}

func validateWorkHistoryArray(raw workflow.JSONData) error {
	var rows []map[string]any
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return errors.New("work_history must be a JSON array of objects")
	}
	if len(rows) == 0 {
		return errors.New("work_history must contain at least one entry")
	}
	for _, row := range rows {
		if len(row) == 0 {
			return errors.New("work_history entries must be non-empty objects")
		}
	}
	return nil
}

func (a *App) inputsBlobPath(digest string) (string, error) {
	if !isLowerHex64(digest) {
		return "", errors.New("invalid inputs blob digest")
	}
	return filepath.Join(a.cfg.Root, ".local", "inputs", "blobs", digest), nil
}

func (a *App) writeInputsBlob(digest string, data []byte) error {
	path, err := a.inputsBlobPath(digest)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("inputs blob path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeAtomic(path, data)
}

func (a *App) readInputsBlob(meta workflow.FileAttachment) ([]byte, error) {
	if meta.Size <= 0 || meta.Size > workflow.MaxFileAttachmentBytes {
		return nil, errors.New("inputs file blob metadata size out of bounds")
	}
	path, err := a.inputsBlobPath(meta.SHA256)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("inputs file blob is missing")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("inputs file blob is not a regular file")
	}
	raw, err := readBounded(path, workflow.MaxFileAttachmentBytes)
	if err != nil {
		return nil, errors.New("inputs file blob could not be read")
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != meta.Size || hex.EncodeToString(sum[:]) != meta.SHA256 {
		return nil, errors.New("inputs file blob integrity check failed")
	}
	return raw, nil
}

// removeUnusedBlob deletes a stored file once no application's store names it.
// Blobs are named by content, so two applications can share one. A store that
// cannot be read may still name it, and then the blob stays. The caller holds
// inputsMu.
func (a *App) removeUnusedBlob(digest string) {
	path, err := a.inputsBlobPath(digest)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(filepath.Join(a.cfg.Root, ".local", "inputs"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		application, isStore := strings.CutSuffix(entry.Name(), ".json")
		if !isStore {
			continue
		}
		doc, err := a.readInputsStore(application)
		if err != nil {
			return
		}
		for _, v := range doc.Values {
			if v.Type == "file" && v.File.SHA256 == digest {
				return
			}
		}
	}
	_ = os.Remove(path)
}

func (a *App) inputsPut(ctx context.Context, application, key string, value workflow.Value) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	binding, err := a.inputsProfile(application)
	if err != nil {
		return err
	}
	param, ok := parameterByName(binding.Profile.Parameters, key)
	if !ok || value.Type != param.Type || !param.Sensitive {
		return errors.New("unknown inputs parameter")
	}
	if err = value.Validate(); err != nil {
		return err
	}
	var blobDigest string
	var blobBytes []byte
	storedValue := value
	switch param.Type {
	case "string":
		if strings.TrimSpace(value.Text) == "" {
			return errors.New("inputs value is empty")
		}
	case "object", "array":
		if value.JSON == "" {
			return errors.New("inputs value is empty")
		}
		if key == "work_history" {
			if err = validateWorkHistoryArray(value.JSON); err != nil {
				return err
			}
		}
	case "file":
		if value.File.Data == "" {
			return errors.New("inputs file value requires base64 data")
		}
		if param.MIMEType != "" && value.File.MIMEType != param.MIMEType {
			return fmt.Errorf("inputs file mime_type must be %s", param.MIMEType)
		}
		raw, digest, decErr := value.File.DecodeBytes()
		if decErr != nil {
			return decErr
		}
		if param.MaxBytes > 0 && int64(len(raw)) > param.MaxBytes {
			return fmt.Errorf("inputs file exceeds %d byte limit", param.MaxBytes)
		}
		blobDigest = digest
		blobBytes = raw
		storedValue = workflow.Value{
			Type: "file",
			File: workflow.FileAttachment{
				Filename: value.File.Filename,
				MIMEType: value.File.MIMEType,
				Size:     int64(len(raw)),
				SHA256:   digest,
			},
		}
	default:
		return errors.New("unsupported inputs parameter type")
	}
	a.inputsMu.Lock()
	defer a.inputsMu.Unlock()
	if err = ctx.Err(); err != nil {
		return err
	}
	doc, err := a.readInputsStore(application)
	if errors.Is(err, os.ErrNotExist) {
		doc = inputsDocument{SchemaVersion: 1, Application: application, Values: map[string]workflow.Value{}}
		err = nil
	}
	if err != nil {
		return err
	}
	if err = doc.matches(application, binding.Profile.Parameters); err != nil {
		return err
	}
	var prevDigest string
	if prev, exists := doc.Values[key]; exists && prev.Type == "file" {
		prevDigest = prev.File.SHA256
	}
	if param.Type == "file" {
		if err = a.writeInputsBlob(blobDigest, blobBytes); err != nil {
			return err
		}
	}
	line := inputsLogLine("put", application, key, a.actor(ctx))
	if doc.Values == nil {
		doc.Values = map[string]workflow.Value{}
	}
	doc.Values[key] = storedValue
	if err = a.writeInputsStore(application, doc); err != nil {
		if blobDigest != "" {
			a.removeUnusedBlob(blobDigest)
		}
		return err
	}
	if prevDigest != "" && prevDigest != blobDigest {
		a.removeUnusedBlob(prevDigest)
	}
	return a.appendInputsLog(line)
}

func (a *App) resolveStoredInputLocked(application, key string, binding inputsBinding) (workflow.Value, []byte, error) {
	doc, err := a.readInputsStore(application)
	if errors.Is(err, os.ErrNotExist) {
		return workflow.Value{}, nil, errors.New("inputs value is not stored")
	}
	if err != nil {
		return workflow.Value{}, nil, err
	}
	if err = doc.matches(application, binding.Profile.Parameters); err != nil {
		return workflow.Value{}, nil, err
	}
	value, ok := doc.Values[key]
	if !ok {
		return workflow.Value{}, nil, errors.New("inputs value is not stored")
	}
	switch value.Type {
	case "string":
		if value.Text == "" {
			return workflow.Value{}, nil, errors.New("inputs value is not stored")
		}
		return value, nil, nil
	case "object", "array":
		if value.JSON == "" {
			return workflow.Value{}, nil, errors.New("inputs value is not stored")
		}
		return value, nil, nil
	case "file":
		blob, err := a.readInputsBlob(value.File)
		if err != nil {
			return workflow.Value{}, nil, err
		}
		return value, blob, nil
	default:
		return workflow.Value{}, nil, errors.New("inputs value is not stored")
	}
}

func (a *App) inputsGet(ctx context.Context, application, key string) (workflow.Value, error) {
	if err := ctx.Err(); err != nil {
		return workflow.Value{}, err
	}
	binding, err := a.inputsProfile(application)
	if err != nil {
		return workflow.Value{}, err
	}
	if _, ok := parameterByName(binding.Profile.Parameters, key); !ok {
		return workflow.Value{}, errors.New("unknown inputs parameter")
	}
	a.inputsMu.Lock()
	defer a.inputsMu.Unlock()
	if err = ctx.Err(); err != nil {
		return workflow.Value{}, err
	}
	value, blob, err := a.resolveStoredInputLocked(application, key, binding)
	if err != nil {
		return workflow.Value{}, err
	}
	if value.Type == "file" {
		value.File.Data = base64.StdEncoding.EncodeToString(blob)
	}
	if err = a.appendInputsLog(inputsLogLine("get", application, key, a.actor(ctx))); err != nil {
		return workflow.Value{}, err
	}
	return value, nil
}

func scrubInsertError(err error, secretText string, blob []byte) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if secretText != "" && strings.Contains(msg, secretText) {
		msg = strings.ReplaceAll(msg, secretText, "[redacted]")
	}
	if len(blob) > 0 {
		if b64 := base64.StdEncoding.EncodeToString(blob); b64 != "" && strings.Contains(msg, b64) {
			msg = strings.ReplaceAll(msg, b64, "[redacted]")
		}
		if rawStr := string(blob); rawStr != "" && strings.Contains(msg, rawStr) {
			msg = strings.ReplaceAll(msg, rawStr, "[redacted]")
		}
	}
	return errors.New(msg)
}

func (a *App) inputsInsertInput(ctx context.Context, req inputsInsertRequest) (inputsInsertResult, error) {
	var zero inputsInsertResult
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	binding, err := a.inputsProfile(req.Application)
	if err != nil {
		return zero, err
	}
	param, ok := parameterByName(binding.Profile.Parameters, req.Key)
	if !ok {
		return zero, errors.New("unknown inputs parameter")
	}
	if err = req.Target.validate(); err != nil {
		return zero, err
	}
	a.mu.Lock()
	gate := a.approvalGate
	injector := a.inputInjector
	a.mu.Unlock()
	// Yolo mode waives approvals. In every other mode, an installed approval gate
	// decides using metadata only and rejects caller-supplied approved=true.
	// Agents can never supply approved=true even when no gate is installed.
	if !a.actsForAgent(a.requestOperator(ctx)) {
		if gate != nil {
			if req.Approved {
				return zero, errors.New("insert-input rejects caller-supplied approved flag when an approval gate is installed")
			}
			approved, gateErr := gate(ctx, InsertApprovalRequest{
				Application: req.Application,
				Key:         req.Key,
				Target:      req.Target,
			})
			if gateErr != nil {
				return zero, errors.New("insert-input approval failed")
			}
			if !approved {
				return zero, errors.New("insert-input approval denied")
			}
		} else if a.fromAgent(ctx) || !req.Approved {
			return zero, errors.New("approval required for insert-input")
		}
	}
	if injector == nil {
		injector = compositeInputInjector{
			desktop: brokerInputInjector{app: a, application: req.Application, param: param},
			browser: browserInputInjector{app: a, application: req.Application, param: param},
		}
	}
	a.inputsMu.Lock()
	if err = ctx.Err(); err != nil {
		a.inputsMu.Unlock()
		return zero, err
	}
	value, blob, err := a.resolveStoredInputLocked(req.Application, req.Key, binding)
	a.inputsMu.Unlock()
	if err != nil {
		return zero, err
	}
	scrub := func(err error) error {
		err = scrubInsertError(err, value.Display(), blob)
		switch value.Type {
		case "string":
			err = scrubInsertError(err, value.Text, nil)
		case "object", "array":
			err = scrubInsertError(err, string(value.JSON), nil)
		}
		return err
	}
	if err = injector.VerifyTarget(ctx, req.Target); err != nil {
		return zero, scrub(err)
	}
	// Logged before the value leaves: a failed injection may still have typed it.
	a.inputsMu.Lock()
	err = a.appendInputsLog(inputsLogLine("insert-input", req.Application, req.Key, a.actor(ctx)))
	a.inputsMu.Unlock()
	if err != nil {
		return zero, err
	}
	switch value.Type {
	case "string":
		err = injector.InjectText(ctx, req.Target, value.Text)
	case "object", "array":
		err = injector.InjectText(ctx, req.Target, string(value.JSON))
	case "file":
		err = injector.InjectFile(ctx, req.Target, value.File, blob)
	default:
		err = errors.New("unsupported inputs value type")
	}
	if err != nil {
		return zero, scrub(err)
	}
	return inputsInsertResult{
		Injected: true,
		Key:      req.Key,
		Target:   req.Target,
	}, nil
}

// brokerInputInjector types a stored value through the native broker. Where a
// value may go is decided by reviewed files, not by the request: the target must
// be an editable field of a desktop profile that draws on the same catalog.
// Otherwise an agent could send a secret to any window it can read, which is the
// disclosure jarvis.inputs.get is refused for.
type brokerInputInjector struct {
	app         *App
	application string
	param       workflow.Parameter
}

func (b brokerInputInjector) binding(target InsertTarget) (tenantBinding, error) {
	if target.PID == 0 || target.Tenant == "" {
		return tenantBinding{}, errors.New("insert-input requires a target pid and the tenant of a reviewed desktop profile")
	}
	binding, err := b.app.profile(target.Tenant)
	if err != nil {
		return tenantBinding{}, err
	}
	bound, ok := parameterByName(binding.Profile.Parameters, b.param.Name)
	if b.app.inputsCatalogOf(binding.Profile) != b.application || !ok || bound != b.param {
		return tenantBinding{}, fmt.Errorf("desktop profile %q does not draw on inputs application %q", target.Tenant, b.application)
	}
	selector := workflow.Selector{Role: target.Role, Name: target.Name, Identifier: target.Identifier}
	if !binding.Policy.AllowsStepKind("set_value") || !binding.Policy.AllowsEffect("read") ||
		!binding.Policy.AllowsEditable(selector) || !profileAllowsReadLadder(binding.Profile, selector) {
		return tenantBinding{}, errors.New("target control is not a reviewed editable field")
	}
	// A capture masks only the policy's sensitive targets. Any other field would
	// show the value to the next observation.
	if !slices.ContainsFunc(binding.Policy.SensitiveTargets, func(s PolicySelector) bool {
		return (s.Role != "" || s.Name != "" || s.Identifier != "") && (s.Role == "" || s.Role == target.Role) &&
			(s.Name == "" || s.Name == target.Name) && (s.Identifier == "" || s.Identifier == target.Identifier)
	}) {
		return tenantBinding{}, errors.New("target control is not in the policy's sensitive_targets, so a capture would show the value")
	}
	return binding, nil
}

// inputsCatalogOf names the inputs application a desktop profile's parameters
// come from, or "".
func (a *App) inputsCatalogOf(p Profile) string {
	if p.InputsApplication != "" {
		return p.InputsApplication
	}
	if v, ok := a.adapterFor(p.Application).(*VaniDesktopAdapter); ok {
		return v.catalog()
	}
	return ""
}

func (b brokerInputInjector) matchNode(obs computer.Observation, target InsertTarget) (computer.Node, error) {
	if target.Window != "" && obs.Surface.Title != target.Window {
		return computer.Node{}, errors.New("target window does not match expected title")
	}
	var matches []computer.Node
	for _, n := range obs.Nodes {
		if target.Role != "" && !strings.EqualFold(n.Role, target.Role) {
			continue
		}
		if target.Name != "" && n.Name != target.Name {
			continue
		}
		if target.Identifier != "" && (n.Identifier == nil || *n.Identifier != target.Identifier) {
			continue
		}
		matches = append(matches, n)
	}
	if len(matches) != 1 {
		return computer.Node{}, fmt.Errorf("target verification matched %d controls, want 1", len(matches))
	}
	node := matches[0]
	if strings.EqualFold(node.Role, "password") {
		return computer.Node{}, errors.New("insert-input refuses password controls")
	}
	if !node.Enabled || !node.Editable {
		return computer.Node{}, errors.New("target control is not enabled and editable")
	}
	return node, nil
}

// withTarget opens a session on the reviewed window, finds the one matching
// control in a fresh observation and hands it to use, which may be nil.
func (b brokerInputInjector) withTarget(ctx context.Context, target InsertTarget, use func(*computer.Client, computer.Session, string, computer.Node) error) (err error) {
	binding, err := b.binding(target)
	if err != nil {
		return err
	}
	runID, err := identifier()
	if err != nil {
		return err
	}
	// Typing into a window is input like a run's, so it needs the desktop too.
	if err = b.app.acquireDesktop(runID); err != nil {
		return err
	}
	defer b.app.releaseDesktop(runID)
	as, err := b.app.openAppSession(ctx, appSessionOptions{
		RunID:           runID,
		Application:     binding.Profile.Application,
		Tenant:          target.Tenant,
		PID:             target.PID,
		ReadOnlyTargets: binding.Profile.ReadOnlyTargets,
		WindowMatcher:   binding.Profile.windowMatcher(),
		Sandbox:         binding.Policy.CompileSandboxManifest(),
	})
	if err != nil {
		return err
	}
	defer as.close(&err, nil)
	obs, err := as.client.Observe(ctx, as.session)
	if err != nil {
		return err
	}
	node, err := b.matchNode(obs, target)
	if err != nil || use == nil {
		return err
	}
	return use(as.client, as.session, obs.ID, node)
}

func (b brokerInputInjector) VerifyTarget(ctx context.Context, target InsertTarget) error {
	return b.withTarget(ctx, target, nil)
}

// InjectText finds the control again rather than trusting VerifyTarget, whose
// session is over.
func (b brokerInputInjector) InjectText(ctx context.Context, target InsertTarget, text string) error {
	return b.withTarget(ctx, target, func(client *computer.Client, session computer.Session, observationID string, node computer.Node) error {
		actionID, err := identifier()
		if err != nil {
			return err
		}
		receipt, err := client.Act(ctx, session, computer.Action{
			ActionID:      actionID,
			ObservationID: observationID,
			TargetID:      node.ID,
			Kind:          "set_value",
			Effect:        "read",
			Text:          &text,
			Sensitive:     true,
		})
		if err != nil {
			return err
		}
		if receipt.Delivery != "sent" {
			return fmt.Errorf("insert-input was not confirmed (delivery %q)", receipt.Delivery)
		}
		return nil
	})
}

func (b brokerInputInjector) InjectFile(_ context.Context, _ InsertTarget, _ workflow.FileAttachment, _ []byte) error {
	return errors.New("file target injection requires a configured file injector")
}

// compositeInputInjector routes desktop targets to brokerInputInjector and
// browser targets to browserInputInjector (PolicyGatedBrowserBridge).
type compositeInputInjector struct {
	desktop InputInjector
	browser InputInjector
}

func (c compositeInputInjector) route(target InsertTarget) InputInjector {
	if target.isBrowser() {
		return c.browser
	}
	return c.desktop
}

func (c compositeInputInjector) VerifyTarget(ctx context.Context, target InsertTarget) error {
	return c.route(target).VerifyTarget(ctx, target)
}

func (c compositeInputInjector) InjectText(ctx context.Context, target InsertTarget, text string) error {
	return c.route(target).InjectText(ctx, target, text)
}

func (c compositeInputInjector) InjectFile(ctx context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error {
	return c.route(target).InjectFile(ctx, target, file, content)
}

// browserInputInjector verifies and fills reviewed browser DOM inputs through
// PolicyGatedBrowserBridge with origin, URL path, transport, selector, and
// readback verification.
type browserInputInjector struct {
	app         *App
	application string
	param       workflow.Parameter
}

func (b browserInputInjector) binding(target InsertTarget) (tenantBinding, error) {
	if target.Tenant == "" || target.ExpectedOrigin == "" || target.CSSSelector == "" {
		return tenantBinding{}, errors.New("insert-input browser target requires tenant, expected_origin, and css_selector")
	}
	if strings.EqualFold(strings.TrimSpace(target.Role), "password") || isPasswordCSSSelector(target.CSSSelector) {
		return tenantBinding{}, errors.New("insert-input refuses password targets")
	}
	binding, err := b.app.profile(target.Tenant)
	if err != nil {
		return tenantBinding{}, err
	}
	bound, ok := parameterByName(binding.Profile.Parameters, b.param.Name)
	if b.app.inputsCatalogOf(binding.Profile) != b.application || !ok || bound != b.param {
		return tenantBinding{}, fmt.Errorf("browser profile %q does not draw on inputs application %q", target.Tenant, b.application)
	}
	if !binding.Policy.AllowsStepKind("set_value") || !binding.Policy.AllowsEffect("read") {
		return tenantBinding{}, errors.New("browser policy does not permit set_value read injection")
	}
	if !binding.Policy.AllowsOrigin(target.ExpectedOrigin) {
		return tenantBinding{}, fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, target.ExpectedOrigin)
	}
	domSel := target.domSelector()
	if !binding.Policy.AllowsDOMSelector(domSel, true) {
		return tenantBinding{}, fmt.Errorf("%w: %q", ErrSelectorDisallowedByPolicy, target.CSSSelector)
	}
	want := PolicySelector{
		Role:        domSel.Role,
		Name:        domSel.Name,
		Identifier:  domSel.Identifier,
		CSSSelector: domSel.CSSSelector,
		ShadowPath:  domSel.ShadowPath,
		FrameOrigin: domSel.FrameOrigin,
	}
	if !binding.Policy.containsSelector(binding.Policy.SensitiveTargets, want) {
		return tenantBinding{}, errors.New("browser target selector is not in the policy's sensitive_targets")
	}
	return binding, nil
}

func (b browserInputInjector) openBridge(ctx context.Context, policy PolicyDocument, target InsertTarget) (*PolicyGatedBrowserBridge, func() error, error) {
	b.app.mu.Lock()
	factory := b.app.browserAdapterFactory
	b.app.mu.Unlock()
	if factory == nil {
		// Interactive browser sessions require the extension bridge and must
		// never silently fall back to unauthenticated CDP.
		_, err := SelectBrowserTransport(TransportSelectionRequest{
			Mode:               SessionModeInteractive,
			TargetOrigin:       target.ExpectedOrigin,
			ExtensionAvailable: false,
			CDPAvailable:       false,
		}, policy)
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, ErrExtensionTransportUnavailable
	}
	adapter, err := factory(ctx, policy, target)
	if err != nil {
		return nil, nil, err
	}
	if adapter == nil {
		return nil, nil, ErrExtensionTransportUnavailable
	}
	bridge, err := NewPolicyGatedBrowserBridge(policy, adapter)
	if err != nil {
		_ = adapter.Close()
		return nil, nil, err
	}
	return bridge, adapter.Close, nil
}

func (b browserInputInjector) withTarget(ctx context.Context, target InsertTarget, use func(*PolicyGatedBrowserBridge, DOMNode) error) error {
	binding, err := b.binding(target)
	if err != nil {
		return err
	}
	bridge, closeAdapter, err := b.openBridge(ctx, binding.Policy, target)
	if err != nil {
		return err
	}
	defer func() { _ = closeAdapter() }()
	res, err := bridge.QueryDOM(ctx, DOMQueryRequest{
		ExpectedOrigin: target.ExpectedOrigin,
		Selector:       target.domSelector(),
		Budget:         DefaultDOMBudget(),
	})
	if err != nil {
		return err
	}
	if len(res.Nodes) != 1 {
		return fmt.Errorf("browser target verification matched %d controls, want 1", len(res.Nodes))
	}
	node := res.Nodes[0]
	if strings.EqualFold(node.Role, "password") || strings.EqualFold(node.Tag, "password") {
		return errors.New("insert-input refuses password controls")
	}
	if node.Disabled || !node.Editable {
		return errors.New("browser target control is not enabled and editable")
	}
	if use == nil {
		return nil
	}
	return use(bridge, node)
}

func (b browserInputInjector) VerifyTarget(ctx context.Context, target InsertTarget) error {
	return b.withTarget(ctx, target, nil)
}

func (b browserInputInjector) InjectText(ctx context.Context, target InsertTarget, text string) error {
	return b.withTarget(ctx, target, func(bridge *PolicyGatedBrowserBridge, _ DOMNode) error {
		_, err := bridge.WriteDOM(ctx, DOMWriteRequest{
			ExpectedOrigin: target.ExpectedOrigin,
			Selector:       target.domSelector(),
			Value:          text,
			VerifyReadback: true,
			Budget:         DefaultDOMBudget(),
		})
		return err
	})
}

func (b browserInputInjector) InjectFile(_ context.Context, _ InsertTarget, _ workflow.FileAttachment, _ []byte) error {
	return errors.New("browser file target injection is not supported")
}

func (a *App) inputsList(ctx context.Context, application string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	binding, err := a.inputsProfile(application)
	if err != nil {
		return nil, err
	}
	a.inputsMu.Lock()
	defer a.inputsMu.Unlock()
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	doc, err := a.readInputsStore(application)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err = doc.matches(application, binding.Profile.Parameters); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(doc.Values))
	for name := range doc.Values {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	if err = a.appendInputsLog(inputsLogLine("list-keys", application, "", a.actor(ctx))); err != nil {
		return nil, err
	}
	return keys, nil
}

func (a *App) inputsDelete(ctx context.Context, application, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	binding, err := a.inputsProfile(application)
	if err != nil {
		return false, err
	}
	if _, ok := parameterByName(binding.Profile.Parameters, key); !ok {
		return false, errors.New("unknown inputs parameter")
	}
	a.inputsMu.Lock()
	defer a.inputsMu.Unlock()
	if err = ctx.Err(); err != nil {
		return false, err
	}
	doc, err := a.readInputsStore(application)
	if errors.Is(err, os.ErrNotExist) {
		if err = a.appendInputsLog(inputsLogLine("delete", application, key, a.actor(ctx))); err != nil {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = doc.matches(application, binding.Profile.Parameters); err != nil {
		return false, err
	}
	prev, existed := doc.Values[key]
	if existed {
		delete(doc.Values, key)
		if err = a.writeInputsStore(application, doc); err != nil {
			return false, err
		}
		if prev.Type == "file" {
			a.removeUnusedBlob(prev.File.SHA256)
		}
	}
	if err = a.appendInputsLog(inputsLogLine("delete", application, key, a.actor(ctx))); err != nil {
		return false, err
	}
	return existed, nil
}

func (a *App) inputsProfiles(ctx context.Context) ([]inputsProfileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(a.cfg.Root, "profiles"))
	if errors.Is(err, os.ErrNotExist) {
		return []inputsProfileInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]inputsProfileInfo, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		application := strings.TrimSuffix(name, ".json")
		binding, err := a.inputsProfile(application)
		if err != nil {
			continue
		}
		params := append([]workflow.Parameter(nil), binding.Profile.Parameters...)
		out = append(out, inputsProfileInfo{
			Application: binding.Profile.Application,
			Tenant:      binding.Profile.Tenant,
			Parameters:  params,
		})
	}
	slices.SortFunc(out, func(a, b inputsProfileInfo) int { return strings.Compare(a.Application, b.Application) })
	return out, nil
}

func parameterByName(params []workflow.Parameter, name string) (workflow.Parameter, bool) {
	for _, p := range params {
		if p.Name == name {
			return p, true
		}
	}
	return workflow.Parameter{}, false
}

func (d inputsDocument) matches(application string, catalog []workflow.Parameter) error {
	if d.SchemaVersion != 1 || d.Application != application {
		return errors.New("inputs store identity mismatch")
	}
	for name, value := range d.Values {
		param, ok := parameterByName(catalog, name)
		if !ok || value.Type != param.Type || !param.Sensitive {
			return errors.New("inputs store contains a parameter outside the catalog")
		}
		if err := value.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) inputsStorePath(application string) string {
	return filepath.Join(a.cfg.Root, ".local", "inputs", application+".json")
}

func (a *App) readInputsStore(application string) (inputsDocument, error) {
	var doc inputsDocument
	raw, err := readBounded(a.inputsStorePath(application), maxInputsStoreBytes)
	if err != nil {
		return doc, err
	}
	if err = workflow.DecodeStrict(raw, &doc); err != nil {
		return doc, err
	}
	return doc, nil
}

func (a *App) writeInputsStore(application string, doc inputsDocument) error {
	doc.SchemaVersion = 1
	doc.Application = application
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	// Half the read limit: the file is written indented. A store over the limit
	// could never be read, or repaired, again.
	if len(raw) > maxInputsStoreBytes/2 {
		return errors.New("inputs store is full")
	}
	return writeJSON(a.inputsStorePath(application), doc)
}

// inputsLogLine is the serve log entry for one operation. A stored value never
// enters the line: removing it afterwards by search-and-replace fails when
// stored values overlap each other or the fixed text, so the line is built from
// the catalog-validated application and key plus a fixed marker for the value.
// actor names who an audit line is for: "agent" for a yolo-mode operator,
// "person" otherwise, so an agent's inputs.put is attributable after the fact.
func (a *App) actor(ctx context.Context) string {
	if operator := a.requestOperator(ctx); operator != "" {
		return operator
	}
	return "person"
}

func inputsLogLine(op, application, key, actor string) string {
	line := fmt.Sprintf("ts=%s op=%s actor=%s application=%s key=%s", time.Now().UTC().Format(time.RFC3339), op, actor, application, key)
	if op != "list-keys" {
		line += " value=[redacted]"
	}
	return line
}

func (a *App) appendInputsLog(line string) error {
	dir := filepath.Join(a.cfg.Root, ".local", "inputs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "serve.log")
	backup := filepath.Join(dir, "serve.log.1")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("inputs serve log is not a regular file")
		}
		if info.Size() > 1<<20 {
			if binfo, berr := os.Lstat(backup); berr == nil {
				if !binfo.Mode().IsRegular() {
					return errors.New("inputs serve log backup is not a regular file")
				}
			} else if !errors.Is(berr, os.ErrNotExist) {
				return berr
			}
			if err = os.Rename(path, backup); err != nil {
				return err
			}
			binfo, berr := os.Lstat(backup)
			if berr != nil {
				return berr
			}
			if !binfo.Mode().IsRegular() {
				return errors.New("inputs serve log backup is not a regular file")
			}
			if err = os.Chmod(backup, 0600); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if finfo, err := f.Stat(); err != nil {
		return err
	} else if !finfo.Mode().IsRegular() {
		return errors.New("inputs serve log is not a regular file")
	}
	if err = f.Chmod(0600); err != nil {
		return err
	}
	if _, err = f.WriteString(line + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

func (a *App) configureInputs(register opRegistrar) error {
	ops := map[string]serve.Handler{
		"jarvis.inputs.put": handler(func(ctx context.Context, p inputsPutRequest) (struct {
			Stored bool `json:"stored"`
		}, error) {
			err := a.inputsPut(ctx, p.Application, p.Key, p.Value)
			return struct {
				Stored bool `json:"stored"`
			}{err == nil}, err
		}),
		"jarvis.inputs.delete": handler(func(ctx context.Context, p inputsKeyRequest) (struct {
			Deleted bool `json:"deleted"`
		}, error) {
			deleted, err := a.inputsDelete(ctx, p.Application, p.Key)
			return struct {
				Deleted bool `json:"deleted"`
			}{deleted}, err
		}),
		"jarvis.inputs.list-keys": handler(func(ctx context.Context, p inputsListRequest) (struct {
			Keys []string `json:"keys"`
		}, error) {
			keys, err := a.inputsList(ctx, p.Application)
			return struct {
				Keys []string `json:"keys"`
			}{keys}, err
		}),
		"jarvis.inputs.profiles": handler(func(ctx context.Context, _ empty) (struct {
			Profiles []inputsProfileInfo `json:"profiles"`
		}, error) {
			profiles, err := a.inputsProfiles(ctx)
			return struct {
				Profiles []inputsProfileInfo `json:"profiles"`
			}{profiles}, err
		}),
		"jarvis.inputs.get": handler(func(ctx context.Context, p inputsKeyRequest) (struct {
			Key   string         `json:"key"`
			Value workflow.Value `json:"value"`
		}, error) {
			value, err := a.inputsGet(ctx, p.Application, p.Key)
			return struct {
				Key   string         `json:"key"`
				Value workflow.Value `json:"value"`
			}{p.Key, value}, err
		}),
		"jarvis.inputs.insert-input": handler(func(ctx context.Context, p inputsInsertRequest) (inputsInsertResult, error) {
			return a.inputsInsertInput(ctx, p)
		}),
	}
	for name, h := range ops {
		if err := register(name, h); err != nil {
			return err
		}
	}
	return nil
}
