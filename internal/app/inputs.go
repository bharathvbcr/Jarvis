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

// InsertSurface identifies whether an insert-input target is a browser DOM
// element or a native desktop control.
const (
	InsertSurfaceBrowser = "browser"
	InsertSurfaceNative  = "native"
)

// InsertTarget identifies the destination control for blind secret injection.
type InsertTarget struct {
	Surface     string `json:"surface,omitempty"`
	Role        string `json:"role,omitempty"`
	Name        string `json:"name,omitempty"`
	Identifier  string `json:"identifier,omitempty"`
	Window      string `json:"window,omitempty"`
	PID         uint32 `json:"pid,omitempty"`
	Origin      string `json:"origin,omitempty"`
	CSSSelector string `json:"css_selector,omitempty"`
	FrameOrigin string `json:"frame_origin,omitempty"`
	// Tenant names the reviewed profile the control belongs to. The
	// built-in injector refuses a target without one.
	Tenant string `json:"tenant,omitempty"`
}

func (t InsertTarget) hasBrowserFields() bool {
	return strings.TrimSpace(t.Origin) != "" ||
		strings.TrimSpace(t.CSSSelector) != "" ||
		strings.TrimSpace(t.FrameOrigin) != ""
}

func (t InsertTarget) hasNativeFields() bool {
	return t.PID != 0 || strings.TrimSpace(t.Window) != ""
}

func (t InsertTarget) targetSurface() string {
	switch strings.TrimSpace(t.Surface) {
	case InsertSurfaceBrowser:
		return InsertSurfaceBrowser
	case InsertSurfaceNative:
		return InsertSurfaceNative
	}
	if t.hasBrowserFields() {
		return InsertSurfaceBrowser
	}
	return InsertSurfaceNative
}

func (t InsertTarget) validate() error {
	surface := strings.TrimSpace(t.Surface)
	if surface != "" && surface != InsertSurfaceBrowser && surface != InsertSurfaceNative {
		return fmt.Errorf("unsupported insert-input surface %q", t.Surface)
	}
	hasBrowser := t.hasBrowserFields()
	hasNative := t.hasNativeFields()
	if hasBrowser && hasNative {
		return errors.New("insert-input target cannot mix browser and native surface fields")
	}
	if surface == InsertSurfaceBrowser && hasNative {
		return errors.New("browser insert-input target cannot specify native pid or window")
	}
	if surface == InsertSurfaceNative && hasBrowser {
		return errors.New("native insert-input target cannot specify browser origin or selector fields")
	}
	if (strings.TrimSpace(t.Name) == "" && strings.TrimSpace(t.Identifier) == "" && strings.TrimSpace(t.CSSSelector) == "") ||
		len(t.Name) > 512 || len(t.Identifier) > 512 || len(t.Role) > 128 || len(t.Window) > 512 || len(t.Tenant) > 128 ||
		len(t.Origin) > 256 || len(t.CSSSelector) > 1024 || len(t.FrameOrigin) > 256 {
		return errors.New("insert-input target requires a bounded name, identifier, or css_selector")
	}
	if strings.EqualFold(strings.TrimSpace(t.Role), "password") {
		return errors.New("insert-input refuses password targets")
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

var _ InputInjector = brokerInputInjector{}

// SetInsertApprovalGate installs an approval gate for default-mode insert-input.
func (a *App) SetInsertApprovalGate(gate InsertApprovalGate) {
	a.mu.Lock()
	a.approvalGate = gate
	a.mu.Unlock()
}

// SetInputInjector installs a target verifier and injector for insert-input.
func (a *App) SetInputInjector(inj InputInjector) {
	a.mu.Lock()
	a.inputInjector = inj
	a.mu.Unlock()
}

// SetBrowserAdapter installs the BrowserDOMAdapter used for browser-surface
// blind file injection.
func (a *App) SetBrowserAdapter(adapter BrowserDOMAdapter) {
	a.mu.Lock()
	a.browserAdapter = adapter
	a.mu.Unlock()
}

func (a *App) getBrowserAdapter() BrowserDOMAdapter {
	a.mu.Lock()
	adapter := a.browserAdapter
	a.mu.Unlock()
	return adapter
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

func scrubInsertError(err error, secretText string, blob []byte, extras ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	tokens := make([]string, 0, 4+len(extras))
	if secretText != "" {
		tokens = append(tokens, secretText)
	}
	if len(blob) > 0 {
		if b64 := base64.StdEncoding.EncodeToString(blob); b64 != "" {
			tokens = append(tokens, b64)
		}
		if rawB64 := base64.RawStdEncoding.EncodeToString(blob); rawB64 != "" {
			tokens = append(tokens, rawB64)
		}
		if rawStr := string(blob); rawStr != "" {
			tokens = append(tokens, rawStr)
		}
	}
	for _, extra := range extras {
		if extra != "" {
			tokens = append(tokens, extra)
		}
	}
	// Replace longest tokens first so full staged paths are redacted before
	// shorter directory or filename substrings.
	slices.SortFunc(tokens, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	for _, tok := range tokens {
		if tok != "" && strings.Contains(msg, tok) {
			msg = strings.ReplaceAll(msg, tok, "[redacted]")
		}
	}
	return errors.New(msg)
}

type stagedFile struct {
	Dir      string
	Path     string
	Filename string
}

func (s stagedFile) Cleanup() {
	if s.Path != "" {
		_ = os.Remove(s.Path)
	}
	if s.Dir != "" {
		_ = os.RemoveAll(s.Dir)
	}
}

func sanitizeUploadFilename(rawName, mimeType string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(rawName), `\`, "/")
	base := filepath.Base(normalized)
	if base == "." || base == "/" || base == ".." {
		base = ""
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	clean := strings.TrimLeft(b.String(), ".")
	if len(clean) > 128 {
		ext := filepath.Ext(clean)
		if len(ext) > 16 {
			ext = ""
		}
		clean = clean[:128-len(ext)] + ext
	}
	if clean == "" || clean == "." || clean == ".." {
		if mimeType == "application/pdf" {
			return "upload.pdf"
		}
		return "upload.bin"
	}
	return clean
}

// stageEphemeralFile materializes vault file bytes into a private 0700 temp
// directory with a 0600 file and sanitized filename. Callers must defer
// staged.Cleanup() immediately upon success.
func stageEphemeralFile(file workflow.FileAttachment, content []byte) (stagedFile, error) {
	dir, err := os.MkdirTemp("", "jarvis-file-stage-*")
	if err != nil {
		return stagedFile{}, errors.New("failed to create private staging directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to lock staging directory permissions")
	}
	filename := sanitizeUploadFilename(file.Filename, file.MIMEType)
	path := filepath.Join(dir, filename)
	if filepath.Dir(path) != dir {
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("staged upload filename escaped staging directory")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to create private staged file")
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to lock staged file permissions")
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to write staged file")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to sync staged file")
	}
	if err := f.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return stagedFile{}, errors.New("failed to close staged file")
	}
	return stagedFile{Dir: dir, Path: path, Filename: filename}, nil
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
	// An agent reaches this handler only in yolo mode, which waives approvals. It
	// cannot supply one: approved is a person's word and is ignored for an agent.
	if !a.actsForAgent(a.requestOperator(ctx)) {
		if gate != nil {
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
		} else if !req.Approved {
			return zero, errors.New("approval required for insert-input")
		}
	}
	if injector == nil {
		injector = brokerInputInjector{app: a, application: req.Application, param: param}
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
	if err = injector.VerifyTarget(ctx, req.Target); err != nil {
		return zero, scrubInsertError(err, value.Display(), blob, value.File.Filename)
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
		return zero, scrubInsertError(err, value.Display(), blob, value.File.Filename)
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

func (b brokerInputInjector) requiredStepKind() string {
	if b.param.Type == "file" {
		return computer.ActionKindSetFile
	}
	return "set_value"
}

func (b brokerInputInjector) binding(target InsertTarget) (tenantBinding, error) {
	return b.nativeBinding(target, "set_value")
}

func (b brokerInputInjector) nativeBinding(target InsertTarget, stepKind string) (tenantBinding, error) {
	if b.app == nil || target.PID == 0 || target.Tenant == "" {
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
	if len(binding.Policy.Windows) == 0 && len(binding.Policy.WindowMatchers) == 0 {
		return tenantBinding{}, errors.New("reviewed policy does not permit native desktop targets")
	}
	if target.Window != "" && !binding.Policy.AllowsWindow(target.Window) {
		return tenantBinding{}, errors.New("target window is outside reviewed policy")
	}
	selector := workflow.Selector{Role: target.Role, Name: target.Name, Identifier: target.Identifier}
	if !binding.Policy.AllowsStepKind(stepKind) || !binding.Policy.AllowsEffect("read") ||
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

func (b brokerInputInjector) browserBinding(target InsertTarget, stepKind string) (tenantBinding, string, DOMSelector, error) {
	if b.app == nil || target.Tenant == "" || strings.TrimSpace(target.Origin) == "" {
		return tenantBinding{}, "", DOMSelector{}, errors.New("browser insert-input requires a target tenant and origin")
	}
	origin, err := CanonicalOrigin(target.Origin)
	if err != nil {
		return tenantBinding{}, "", DOMSelector{}, err
	}
	binding, err := b.app.browserProfile(target.Tenant)
	if err != nil {
		return tenantBinding{}, "", DOMSelector{}, err
	}
	bound, ok := parameterByName(binding.Profile.Parameters, b.param.Name)
	if b.app.inputsCatalogOf(binding.Profile) != b.application || !ok || bound != b.param {
		return tenantBinding{}, "", DOMSelector{}, fmt.Errorf("browser profile %q does not draw on inputs application %q", target.Tenant, b.application)
	}
	if len(binding.Policy.AllowedOrigins) == 0 {
		return tenantBinding{}, "", DOMSelector{}, errors.New("reviewed policy does not permit browser targets")
	}
	if !binding.Policy.AllowsOrigin(origin) {
		return tenantBinding{}, "", DOMSelector{}, fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, origin)
	}
	if !binding.Policy.AllowsStepKind(stepKind) || !binding.Policy.AllowsEffect("read") {
		return tenantBinding{}, "", DOMSelector{}, fmt.Errorf("reviewed policy does not permit step kind %q", stepKind)
	}
	domSel := DOMSelector{
		CSSSelector: target.CSSSelector,
		FrameOrigin: target.FrameOrigin,
		Role:        target.Role,
		Name:        target.Name,
		Identifier:  target.Identifier,
	}
	if !binding.Policy.AllowsDOMSelector(domSel, true) {
		return tenantBinding{}, "", DOMSelector{}, errors.New("browser target selector is not a reviewed editable field")
	}
	if !slices.ContainsFunc(binding.Policy.SensitiveTargets, func(s PolicySelector) bool {
		if s.CSSSelector == "" && s.Role == "" && s.Name == "" && s.Identifier == "" {
			return false
		}
		if s.CSSSelector != "" && s.CSSSelector != domSel.CSSSelector {
			return false
		}
		if len(s.ShadowPath) > 0 && !slices.Equal(s.ShadowPath, domSel.ShadowPath) {
			return false
		}
		if s.FrameOrigin != "" && s.FrameOrigin != domSel.FrameOrigin {
			return false
		}
		if s.Role != "" && s.Role != domSel.Role {
			return false
		}
		if s.Name != "" && s.Name != domSel.Name {
			return false
		}
		if s.Identifier != "" && s.Identifier != domSel.Identifier {
			return false
		}
		return true
	}) {
		return tenantBinding{}, "", DOMSelector{}, errors.New("browser target control is not in the policy's sensitive_targets")
	}
	return binding, origin, domSel, nil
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
	return b.withNativeTarget(ctx, target, "set_value", use)
}

func (b brokerInputInjector) withNativeTarget(ctx context.Context, target InsertTarget, stepKind string, use func(*computer.Client, computer.Session, string, computer.Node) error) (err error) {
	binding, err := b.nativeBinding(target, stepKind)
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
	if err := target.validate(); err != nil {
		return err
	}
	stepKind := b.requiredStepKind()
	if target.targetSurface() == InsertSurfaceBrowser {
		binding, origin, domSel, err := b.browserBinding(target, stepKind)
		if err != nil {
			return err
		}
		adapter := b.app.getBrowserAdapter()
		if adapter == nil {
			return errors.New("browser file injection requires a configured browser adapter")
		}
		bridge, err := NewPolicyGatedBrowserBridge(binding.Policy, adapter)
		if err != nil {
			return err
		}
		res, err := bridge.QueryDOM(ctx, DOMQueryRequest{
			ExpectedOrigin: origin,
			Selector:       domSel,
			Budget:         DefaultDOMBudget(),
		})
		if err != nil {
			return err
		}
		if res.Truncated || len(res.Nodes) != 1 {
			return fmt.Errorf("browser target verification matched %d controls, want 1", len(res.Nodes))
		}
		if res.Nodes[0].Disabled {
			return errors.New("browser target control is disabled")
		}
		return nil
	}
	return b.withNativeTarget(ctx, target, stepKind, func(_ *computer.Client, session computer.Session, _ string, _ computer.Node) error {
		if stepKind == computer.ActionKindSetFile && !session.HasCapability(computer.CapabilityFileInjection) {
			return errors.New("native broker session does not advertise file injection capability")
		}
		return nil
	})
}

// InjectText finds the control again rather than trusting VerifyTarget, whose
// session is over.
func (b brokerInputInjector) InjectText(ctx context.Context, target InsertTarget, text string) error {
	if target.targetSurface() == InsertSurfaceBrowser {
		return errors.New("text injection on browser targets is not supported by brokerInputInjector")
	}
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

// InjectFile routes blind file injection strictly by target surface: web
// targets go through PolicyGatedBrowserBridge.WriteFile and native desktop
// targets go through Manvi computer.Action{Kind: "set_file", Sensitive: true}
// when the session negotiates CapabilityFileInjection. Policy checks and
// capability checks complete before any vault bytes are staged to disk.
func (b brokerInputInjector) InjectFile(ctx context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error {
	if err := target.validate(); err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	switch target.targetSurface() {
	case InsertSurfaceBrowser:
		return b.injectFileBrowser(ctx, target, file, content)
	case InsertSurfaceNative:
		return b.injectFileNative(ctx, target, file, content)
	default:
		return errors.New("unsupported file injection target surface")
	}
}

func (b brokerInputInjector) injectFileBrowser(ctx context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error {
	binding, origin, domSel, err := b.browserBinding(target, computer.ActionKindSetFile)
	if err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	adapter := b.app.getBrowserAdapter()
	if adapter == nil {
		return errors.New("browser file injection requires a configured browser adapter")
	}
	bridge, err := NewPolicyGatedBrowserBridge(binding.Policy, adapter)
	if err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	// Verify live origin/URL before staging any bytes to disk.
	if _, err := bridge.checkCurrentTarget(ctx, origin); err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	stage, err := stageEphemeralFile(file, content)
	if err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	defer stage.Cleanup()

	_, err = bridge.WriteFile(ctx, DOMFileWriteRequest{
		ExpectedOrigin: origin,
		Selector:       domSel,
		Files:          []string{stage.Path},
		VerifyReadback: true,
		Budget:         DefaultDOMBudget(),
	})
	if err != nil {
		return scrubInsertError(err, "", content, stage.Path, stage.Dir, stage.Filename, file.Filename)
	}
	return nil
}

func (b brokerInputInjector) injectFileNative(ctx context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error {
	err := b.withNativeTarget(ctx, target, computer.ActionKindSetFile, func(client *computer.Client, session computer.Session, observationID string, node computer.Node) error {
		if !session.HasCapability(computer.CapabilityFileInjection) {
			return errors.New("native broker session does not advertise file injection capability")
		}
		stage, err := stageEphemeralFile(file, content)
		if err != nil {
			return scrubInsertError(err, "", content, file.Filename)
		}
		defer stage.Cleanup()

		actionID, err := identifier()
		if err != nil {
			return scrubInsertError(err, "", content, stage.Path, stage.Dir, stage.Filename, file.Filename)
		}
		filePath := stage.Path
		receipt, err := client.Act(ctx, session, computer.Action{
			ActionID:      actionID,
			ObservationID: observationID,
			TargetID:      node.ID,
			Kind:          computer.ActionKindSetFile,
			Effect:        "read",
			FilePath:      &filePath,
			Sensitive:     true,
		})
		if err != nil {
			return scrubInsertError(err, "", content, stage.Path, stage.Dir, stage.Filename, file.Filename)
		}
		if receipt.Delivery != "sent" {
			return scrubInsertError(fmt.Errorf("insert-input was not confirmed (delivery %q)", receipt.Delivery), "", content, stage.Path, stage.Dir, stage.Filename, file.Filename)
		}
		return nil
	})
	if err != nil {
		return scrubInsertError(err, "", content, file.Filename)
	}
	return nil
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
