package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type spyInjector struct {
	verified      []InsertTarget
	injectedTexts []struct {
		target InsertTarget
		text   string
	}
	injectedFiles []struct {
		target  InsertTarget
		file    workflow.FileAttachment
		content []byte
	}
	verifyErr error
	injectErr error
}

func (s *spyInjector) VerifyTarget(_ context.Context, target InsertTarget) error {
	s.verified = append(s.verified, target)
	return s.verifyErr
}

func (s *spyInjector) InjectText(_ context.Context, target InsertTarget, text string) error {
	if s.injectErr != nil {
		return s.injectErr
	}
	s.injectedTexts = append(s.injectedTexts, struct {
		target InsertTarget
		text   string
	}{target, text})
	return nil
}

func (s *spyInjector) InjectFile(_ context.Context, target InsertTarget, file workflow.FileAttachment, content []byte) error {
	if s.injectErr != nil {
		return s.injectErr
	}
	s.injectedFiles = append(s.injectedFiles, struct {
		target  InsertTarget
		file    workflow.FileAttachment
		content []byte
	}{target, file, append([]byte(nil), content...)})
	return nil
}

func TestInputsTypedVaultWorkHistoryAndResumePDF(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	workJSON := `[{"company":"Acme Corp","title":"Staff Engineer","start":"2022-01","end":"2025-06"}]`
	putWork := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "work_history",
		"value": map[string]any{
			"type": "array",
			"json": json.RawMessage(workJSON),
		},
	})
	if !putWork.OK || strings.Contains(string(putWork.Result), "Acme Corp") {
		t.Fatalf("put work_history = %+v %s", putWork, putWork.Result)
	}

	pdfBytes := []byte("%PDF-1.7\n% secret-resume-marker-7741\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	sum := sha256.Sum256(pdfBytes)
	digest := hex.EncodeToString(sum[:])
	encodedPDF := base64.StdEncoding.EncodeToString(pdfBytes)

	putResume := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "resume_pdf",
		"value": map[string]any{
			"type": "file",
			"file": map[string]any{
				"filename":  "resume.pdf",
				"mime_type": "application/pdf",
				"size":      len(pdfBytes),
				"sha256":    digest,
				"data":      encodedPDF,
			},
		},
	})
	if !putResume.OK || strings.Contains(string(putResume.Result), "secret-resume-marker") {
		t.Fatalf("put resume_pdf = %+v %s", putResume, putResume.Result)
	}

	// Verify list-keys exposes only key metadata, never values or file bytes.
	listed := inputsCall(t, a, "jarvis.inputs.list-keys", map[string]string{"application": InputsApplication})
	if !listed.OK {
		t.Fatalf("list-keys = %+v", listed)
	}
	if strings.Contains(string(listed.Result), "Acme Corp") || strings.Contains(string(listed.Result), "secret-resume-marker") {
		t.Fatalf("list-keys leaked secret: %s", listed.Result)
	}
	if string(listed.Result) != `{"keys":["resume_pdf","work_history"]}` {
		t.Fatalf("list-keys = %s", listed.Result)
	}

	// Verify the JSON store holds only file metadata (no inline base64 data) and blob exists with SHA-256 name.
	storeRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "vani.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(storeRaw), encodedPDF) || strings.Contains(string(storeRaw), "secret-resume-marker") {
		t.Fatalf("vani.json stored inline file bytes: %s", storeRaw)
	}
	blobPath := filepath.Join(root, ".local", "inputs", "blobs", digest)
	blobRaw, err := os.ReadFile(blobPath)
	if err != nil || !bytes.Equal(blobRaw, pdfBytes) {
		t.Fatalf("blob read = %q, %v", blobRaw, err)
	}

	// Reject disallowed MIME type and bad work_history shape.
	badMIME := inputsCall(t, a, "jarvis.inputs.put", map[string]any{
		"application": InputsApplication,
		"key":         "resume_pdf",
		"value": map[string]any{
			"type": "file",
			"file": map[string]any{
				"filename":  "evil.sh",
				"mime_type": "text/plain",
				"data":      base64.StdEncoding.EncodeToString([]byte("echo hi")),
			},
		},
	})
	if badMIME.OK {
		t.Fatalf("accepted disallowed MIME type: %+v", badMIME)
	}

	// Tampering with the blob on disk fails SHA-256 integrity verification.
	if err := os.WriteFile(blobPath, []byte("%PDF-1.7\ntampered\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tampered := inputsCall(t, a, "jarvis.inputs.get", map[string]string{"application": InputsApplication, "key": "resume_pdf"})
	if tampered.OK || !strings.Contains(tampered.Error.Message, "integrity") {
		t.Fatalf("tampered blob did not fail integrity check: %+v", tampered)
	}
}

func TestInsertInputApprovalGateYoloAndNoSecretLeak(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	const secret = "alice-secret-email-9912@example.com"
	pdfBytes := []byte("%PDF-1.7\n% secret-pdf-body-5511\n%%EOF\n")
	sum := sha256.Sum256(pdfBytes)
	digest := hex.EncodeToString(sum[:])

	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if err := a.inputsPut(context.Background(), InputsApplication, "email", workflow.Value{Type: "string", Text: secret}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputsPut(context.Background(), InputsApplication, "resume_pdf", workflow.Value{
		Type: "file",
		File: workflow.FileAttachment{
			Filename: "resume.pdf",
			MIMEType: "application/pdf",
			Size:     int64(len(pdfBytes)),
			SHA256:   digest,
			Data:     base64.StdEncoding.EncodeToString(pdfBytes),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Agent classification: insert-input is refused in default mode, admitted in yolo mode.
	//    inputs.get stays E_AGENT_REFUSED in BOTH default and yolo modes.
	wantCode(t, a.AdmitAgent("jarvis.inputs.insert-input", nil, false, AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgent("jarvis.inputs.insert-input", nil, false, AgentModeYolo), "")
	wantCode(t, a.AdmitAgent("jarvis.inputs.get", nil, false, AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgent("jarvis.inputs.get", nil, false, AgentModeYolo), ErrAgentRefused)

	// 2. Default mode without approval gate or approved flag refuses.
	inj := &spyInjector{}
	a.SetInputInjector(inj)
	target := InsertTarget{Role: "text_field", Name: "Email Address", Identifier: "email-input"}
	unapproved := inputsCall(t, a, "jarvis.inputs.insert-input", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"target":      target,
	})
	if unapproved.OK || len(inj.injectedTexts) != 0 {
		t.Fatalf("unapproved insert-input succeeded: %+v", unapproved)
	}

	// 3. Default mode with approval gate: gate receives metadata only; after approval, target is verified & filled;
	//    response returns only {injected:true, key, target} with zero secret text.
	var gateReq InsertApprovalRequest
	a.SetInsertApprovalGate(func(_ context.Context, req InsertApprovalRequest) (bool, error) {
		gateReq = req
		return true, nil
	})
	resp := inputsCall(t, a, "jarvis.inputs.insert-input", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"target":      target,
	})
	if !resp.OK {
		t.Fatalf("approved insert-input failed: %+v", resp)
	}
	if gateReq.Key != "email" || gateReq.Application != InputsApplication || gateReq.Target != target {
		t.Fatalf("gate received unexpected metadata: %+v", gateReq)
	}
	if strings.Contains(string(resp.Result), secret) {
		t.Fatalf("insert-input response leaked secret: %s", resp.Result)
	}
	var res inputsInsertResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Injected || res.Key != "email" || res.Target != target {
		t.Fatalf("unexpected insert-input result: %+v", res)
	}
	if len(inj.injectedTexts) != 1 || inj.injectedTexts[0].text != secret {
		t.Fatalf("injector did not receive secret directly: %+v", inj.injectedTexts)
	}

	// 4. File injection via insert-input resolves blob inside daemon and leaks no bytes.
	fileTarget := InsertTarget{Role: "file_input", Name: "Resume Upload", Identifier: "resume-upload"}
	fileResp := inputsCall(t, a, "jarvis.inputs.insert-input", map[string]any{
		"application": InputsApplication,
		"key":         "resume_pdf",
		"target":      fileTarget,
	})
	if !fileResp.OK || strings.Contains(string(fileResp.Result), "secret-pdf-body") {
		t.Fatalf("file insert-input = %+v %s", fileResp, fileResp.Result)
	}
	if len(inj.injectedFiles) != 1 || !bytes.Equal(inj.injectedFiles[0].content, pdfBytes) {
		t.Fatalf("file injector did not receive verified PDF bytes")
	}

	// 5. Injector error that accidentally includes the secret is scrubbed before returning.
	inj.injectErr = errors.New("failed to set " + secret)
	errResp := inputsCall(t, a, "jarvis.inputs.insert-input", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"target":      target,
	})
	if errResp.OK || strings.Contains(errResp.Error.Message, secret) {
		t.Fatalf("error leaked secret: %+v", errResp)
	}

	// 6. Yolo-mode App (OperatorAgent) bypasses approval gate and logs actor=agent.
	yoloApp, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer yoloApp.Close()
	yoloInj := &spyInjector{}
	yoloApp.SetInputInjector(yoloInj)
	yoloResp := inputsCall(t, yoloApp, "jarvis.inputs.insert-input", map[string]any{
		"application": InputsApplication,
		"key":         "email",
		"target":      target,
	})
	if !yoloResp.OK || len(yoloInj.injectedTexts) != 1 || yoloInj.injectedTexts[0].text != secret {
		t.Fatalf("yolo insert-input failed: %+v", yoloResp)
	}

	// 7. Audit log has zero secrets and records op=insert-input for both person and agent.
	logRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logRaw)
	if strings.Contains(logStr, secret) || strings.Contains(logStr, "secret-pdf-body") {
		t.Fatalf("serve.log leaked secret:\n%s", logStr)
	}
	if !strings.Contains(logStr, "op=insert-input actor=person application=vani key=email value=[redacted]") {
		t.Fatalf("serve.log missing person insert-input entry:\n%s", logStr)
	}
	if !strings.Contains(logStr, "op=insert-input actor=agent application=vani key=email value=[redacted]") {
		t.Fatalf("serve.log missing agent insert-input entry:\n%s", logStr)
	}
}

// The built-in injector lets reviewed files, not the request, decide where a
// stored value may be typed.
func TestBrokerInjectorTypesOnlyIntoReviewedEditableFields(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)
	root := t.TempDir()
	installVaniInputs(t, root)
	write := func(name string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, application := range []string{VaniDesktopApplication, "unrelated"} {
		write("policies/"+application+".json", PolicyDocument{
			SchemaVersion:      1,
			Application:        application,
			Windows:            []string{"Diagnostic bank"},
			ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Balance"}, {Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
			EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
			SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Email"}},
			PermittedStepKinds: []string{"set_value"},
			PermittedEffects:   []string{"read"},
		})
		profile := Profile{
			SchemaVersion: 1, Tenant: application, Application: application,
			Platforms: []string{runtime.GOOS}, WindowTitle: "Diagnostic bank",
			ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Balance"}, {Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
		}
		if application == "unrelated" {
			profile.Parameters = []workflow.Parameter{{Name: "email", Type: "string", Sensitive: true}}
		}
		write("profiles/"+application+".json", profile)
	}
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const secret = "ada-secret-4471@example.com"
	if err := a.inputsPut(context.Background(), InputsApplication, "email", workflow.Value{Type: "string", Text: secret}); err != nil {
		t.Fatal(err)
	}
	insert := func(target InsertTarget) error {
		_, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{Application: InputsApplication, Key: "email", Target: target})
		return err
	}
	good := InsertTarget{Tenant: VaniDesktopApplication, PID: 4242, Role: "text_field", Name: "Email"}
	for name, change := range map[string]func(*InsertTarget){
		"no pid":              func(t *InsertTarget) { t.PID = 0 },
		"no tenant":           func(t *InsertTarget) { t.Tenant = "" },
		"unknown tenant":      func(t *InsertTarget) { t.Tenant = "nobody" },
		"inputs tenant":       func(t *InsertTarget) { t.Tenant = InputsApplication },
		"other catalog":       func(t *InsertTarget) { t.Tenant = "unrelated" },
		"unreviewed field":    func(t *InsertTarget) { t.Name = "Member ID" },
		"read-only field":     func(t *InsertTarget) { t.Name = "Balance" },
		"not sensitive":       func(t *InsertTarget) { t.Name = "Search" },
		"field without role":  func(t *InsertTarget) { t.Role = "" },
		"other window":        func(t *InsertTarget) { t.Window = "Notes" },
		"password role field": func(t *InsertTarget) { t.Role = "password" },
	} {
		target := good
		change(&target)
		if err := insert(target); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: err = %v, want a refusal without the value", name, err)
		}
	}
	if _, err := os.Stat(actLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused target was acted on: %v", err)
	}
	if err := insert(good); err != nil {
		t.Fatal(err)
	}
	var action computer.Action
	raw, err := os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	// A finished insert gives the desktop back, and one must not start beside a run.
	if err := a.acquireDesktop("someone-else"); err != nil {
		t.Fatal(err)
	}
	if err := insert(good); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("typed into a window while a run owned the desktop: %v", err)
	}
	a.releaseDesktop("someone-else")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_DELIVERY", "unknown")
	if err := a.discardBroker(a.client); err != nil {
		t.Fatal(err)
	}
	if err := insert(good); err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("an unconfirmed delivery was reported as injected: %v", err)
	}
	if action.Kind != "set_value" || action.Effect != "read" || action.TargetID != "email" || action.Text == nil || *action.Text != secret || !action.Sensitive {
		t.Fatalf("action = kind %s target %s sensitive %v", action.Kind, action.TargetID, action.Sensitive)
	}
}

func TestBrokerInjectorRefusesFilesAndBareTargets(t *testing.T) {
	inj := brokerInputInjector{}
	if err := inj.InjectFile(context.Background(), InsertTarget{}, workflow.FileAttachment{}, nil); err == nil {
		t.Fatal("the broker has no file injection, so it must refuse")
	}
	if err := inj.VerifyTarget(context.Background(), InsertTarget{Name: "Email"}); err == nil {
		t.Fatal("a target without a pid and tenant was accepted")
	}
}

// Blobs are named by content, so deleting one application's copy must not
// remove a file another application still names.
func TestInputsBlobSurvivesWhileAnotherApplicationNamesIt(t *testing.T) {
	root := t.TempDir()
	installVaniInputs(t, root)
	for _, dir := range []string{"profiles", "policies"} {
		raw, err := os.ReadFile(filepath.Join(root, dir, "vani.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "acme.json"), bytes.ReplaceAll(raw, []byte(`"vani"`), []byte(`"acme"`)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	pdf := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	value := workflow.Value{Type: "file", File: workflow.FileAttachment{
		Filename: "resume.pdf", MIMEType: "application/pdf", Size: int64(len(pdf)),
		SHA256: hex.EncodeToString(sum[:]), Data: base64.StdEncoding.EncodeToString(pdf),
	}}
	ctx := context.Background()
	for _, application := range []string{"vani", "acme"} {
		if err := a.inputsPut(ctx, application, "resume_pdf", value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.inputsDelete(ctx, "vani", "resume_pdf"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.inputsGet(ctx, "acme", "resume_pdf"); err != nil {
		t.Fatalf("acme lost its file: %v", err)
	}
	if _, err := a.inputsDelete(ctx, "acme", "resume_pdf"); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(filepath.Join(root, ".local", "inputs", "blobs")); err != nil || len(left) != 0 {
		t.Fatalf("blobs left behind: %v, %v", left, err)
	}
}

func TestBrokerInjectorInjectsFileIntoReviewedSensitiveTarget(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	actLog := filepath.Join(t.TempDir(), "act.json")
	fileCheck := filepath.Join(t.TempDir(), "file-check.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_FILE_CHECK", fileCheck)
	root := t.TempDir()
	installVaniInputs(t, root)
	write := func(name string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writePolicy := func(stepKinds []string, sensitive []PolicySelector) {
		write("policies/"+VaniDesktopApplication+".json", PolicyDocument{
			SchemaVersion:      1,
			Application:        VaniDesktopApplication,
			Windows:            []string{"Diagnostic bank"},
			ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
			EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
			SensitiveTargets:   sensitive,
			PermittedStepKinds: stepKinds,
			PermittedEffects:   []string{"read"},
		})
	}
	write("profiles/"+VaniDesktopApplication+".json", Profile{
		SchemaVersion:   1,
		Tenant:          VaniDesktopApplication,
		Application:     VaniDesktopApplication,
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "Diagnostic bank",
		ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Email"}, {Role: "text_field", Name: "Search"}},
	})
	// Policy without set_file must refuse file injection.
	writePolicy([]string{"set_value"}, []PolicySelector{{Role: "text_field", Name: "Email"}})
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	pdf := []byte("%PDF-1.7\n%secret-resume-marker-7741\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	value := workflow.Value{Type: "file", File: workflow.FileAttachment{
		Filename: "ada-resume.pdf",
		MIMEType: "application/pdf",
		Size:     int64(len(pdf)),
		SHA256:   hex.EncodeToString(sum[:]),
		Data:     base64.StdEncoding.EncodeToString(pdf),
	}}
	if err := a.inputsPut(context.Background(), InputsApplication, "resume_pdf", value); err != nil {
		t.Fatal(err)
	}
	good := InsertTarget{Tenant: VaniDesktopApplication, PID: 4242, Role: "text_field", Name: "Email"}
	if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	}); err == nil {
		t.Fatal("InjectFile succeeded when policy omitted set_file")
	}

	// Policy with set_file but without the target in sensitive_targets must refuse.
	writePolicy([]string{"set_value", "set_file"}, []PolicySelector{{Role: "text_field", Name: "Search"}})
	if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	}); err == nil {
		t.Fatal("InjectFile succeeded when target was omitted from sensitive_targets")
	}
	if _, err := os.Stat(actLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused file target was acted on: %v", err)
	}

	// Policy permitting set_file and marking the target sensitive succeeds.
	writePolicy([]string{"set_value", "set_file"}, []PolicySelector{{Role: "text_field", Name: "Email"}})
	res, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	})
	if err != nil {
		t.Fatalf("InjectFile failed: %v", err)
	}
	if !res.Injected {
		t.Fatal("expected Injected == true")
	}
	var action computer.Action
	rawAct, err := os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawAct, &action); err != nil {
		t.Fatal(err)
	}
	if action.Kind != "set_file" || action.Effect != "read" || !action.Sensitive || action.FilePath == nil || *action.FilePath == "" {
		t.Fatalf("unexpected set_file action: %+v", action)
	}
	// Staged file must have been 0600 with exact PDF bytes during Act.
	var check struct {
		Mode uint32 `json:"mode"`
		Data []byte `json:"data"`
	}
	rawCheck, err := os.ReadFile(fileCheck)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawCheck, &check); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && check.Mode != 0o600 {
		t.Fatalf("staged file mode = %#o, want 0600", check.Mode)
	}
	if !bytes.Equal(check.Data, pdf) {
		t.Fatalf("staged file bytes mismatch: got %q", check.Data)
	}
	// Staged temp file and staging directory must be unlinked after InjectFile returns.
	if _, err := os.Stat(*action.FilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged file was not deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(*action.FilePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory was not deleted: %v", err)
	}
}

func TestBrokerInjectorInjectFileScrubsErrorsAndDeletesTempFileOnFailureAndCancel(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)
	root := t.TempDir()
	installVaniInputs(t, root)
	write := func(name string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("policies/"+VaniDesktopApplication+".json", PolicyDocument{
		SchemaVersion:      1,
		Application:        VaniDesktopApplication,
		Windows:            []string{"Diagnostic bank"},
		ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Email"}},
		EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}},
		SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Email"}},
		PermittedStepKinds: []string{"set_file"},
		PermittedEffects:   []string{"read"},
	})
	write("profiles/"+VaniDesktopApplication+".json", Profile{
		SchemaVersion:   1,
		Tenant:          VaniDesktopApplication,
		Application:     VaniDesktopApplication,
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "Diagnostic bank",
		ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Email"}},
	})
	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	pdf := []byte("%PDF-1.7\n%ultra-secret-resume-bytes-9918\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	value := workflow.Value{Type: "file", File: workflow.FileAttachment{
		Filename: "secret-resume-9918.pdf",
		MIMEType: "application/pdf",
		Size:     int64(len(pdf)),
		SHA256:   hex.EncodeToString(sum[:]),
		Data:     base64.StdEncoding.EncodeToString(pdf),
	}}
	if err := a.inputsPut(context.Background(), InputsApplication, "resume_pdf", value); err != nil {
		t.Fatal(err)
	}
	good := InsertTarget{Tenant: VaniDesktopApplication, PID: 4242, Role: "text_field", Name: "Email"}

	// 1. Broker error echoing the staged path and file bytes must be scrubbed and temp file deleted.
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_FAIL_WITH_PATH", "1")
	_, err = a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	})
	if err == nil {
		t.Fatal("expected broker error")
	}
	var action computer.Action
	rawAct, readErr := os.ReadFile(actLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := json.Unmarshal(rawAct, &action); err != nil {
		t.Fatal(err)
	}
	if action.FilePath == nil {
		t.Fatal("expected staged FilePath in act log")
	}
	for _, forbidden := range []string{*action.FilePath, filepath.Dir(*action.FilePath), "secret-resume-9918.pdf", "ultra-secret-resume-bytes-9918"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("error leaked %q: %v", forbidden, err)
		}
	}
	if _, statErr := os.Stat(*action.FilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staged file survived broker error: %v", statErr)
	}

	// 2. Unconfirmed delivery must return an error and unlink the temp file.
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_FAIL_WITH_PATH", "")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_DELIVERY", "unknown")
	if err := a.discardBroker(a.client); err != nil {
		t.Fatal(err)
	}
	_, err = a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	})
	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("expected unconfirmed delivery error, got %v", err)
	}
	rawAct, _ = os.ReadFile(actLog)
	_ = json.Unmarshal(rawAct, &action)
	if _, statErr := os.Stat(*action.FilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staged file survived unconfirmed delivery: %v", statErr)
	}

	// 3. Context timeout during slow broker Act must delete the staged temp file.
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_DELIVERY", "sent")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_DELAY_MS", "2000")
	if err := a.discardBroker(a.client); err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = a.inputsInsertInput(cancelCtx, inputsInsertRequest{
		Application: InputsApplication, Key: "resume_pdf", Target: good,
	})
	if err == nil {
		t.Fatal("expected context timeout error")
	}
	rawAct, _ = os.ReadFile(actLog)
	_ = json.Unmarshal(rawAct, &action)
	if action.FilePath != nil {
		if _, statErr := os.Stat(*action.FilePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("staged file survived timeout/cancellation: %v", statErr)
		}
		if strings.Contains(err.Error(), *action.FilePath) {
			t.Fatalf("timeout error leaked staged path: %v", err)
		}
	}
}
