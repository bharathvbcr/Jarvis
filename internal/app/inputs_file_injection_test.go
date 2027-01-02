package app

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func sampleResumePDF() (workflow.Value, []byte) {
	pdf := []byte("%PDF-1.7\n%SECRET-RESUME-MARKER-88421\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	val := workflow.Value{
		Type: "file",
		File: workflow.FileAttachment{
			Filename: "Ada Lovelace Resume 2026.pdf",
			MIMEType: "application/pdf",
			Size:     int64(len(pdf)),
			SHA256:   hex.EncodeToString(sum[:]),
			Data:     base64.StdEncoding.EncodeToString(pdf),
		},
	}
	return val, pdf
}

func countStagedTempDirs(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "jarvis-file-stage-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// TestResumePDFEndToEndHeadlessChromiumInjection verifies end-to-end blind file
// injection of resume_pdf into a real headless Chromium <input type="file">
// control via jarvis.inputs.insert-input and confirms staged file cleanup.
func TestResumePDFEndToEndHeadlessChromiumInjection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	adapter, err := LaunchHeadlessChromiumCDP(ctx, "")
	if err != nil {
		t.Skipf("headless Chromium unavailable: %v", err)
	}
	defer adapter.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><body>
<form>
  <input type="file" id="resume-upload" name="resume_pdf" aria-label="Resume Upload">
</form>
<pre id="uploaded-name"></pre>
<pre id="uploaded-content"></pre>
<script>
const input = document.getElementById("resume-upload");
input.addEventListener("change", async () => {
  if (!input.files || input.files.length === 0) return;
  const f = input.files[0];
  document.getElementById("uploaded-name").textContent = f.name;
  document.getElementById("uploaded-content").textContent = await f.text();
});
</script>
</body></html>`)
	}))
	defer srv.Close()

	pageURL := srv.URL + "/apply"
	origin, err := CanonicalOrigin(pageURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Navigate(ctx, pageURL); err != nil {
		t.Fatalf("Navigate failed: %v", err)
	}

	root := t.TempDir()
	installVaniInputs(t, root)
	writeJSONFile := func(rel string, v any) {
		t.Helper()
		raw, merr := json.Marshal(v)
		if merr != nil {
			t.Fatal(merr)
		}
		if werr := os.WriteFile(filepath.Join(root, rel), raw, 0o600); werr != nil {
			t.Fatal(werr)
		}
	}
	writeJSONFile("policies/portal-web.json", PolicyDocument{
		SchemaVersion:      1,
		Application:        "portal-web",
		AllowedOrigins:     []string{origin},
		AllowedURLPaths:    []string{"/apply"},
		AllowedTransports:  []string{"cdp"},
		EditableFields:     []PolicySelector{{CSSSelector: "#resume-upload"}},
		SensitiveTargets:   []PolicySelector{{CSSSelector: "#resume-upload"}},
		PermittedStepKinds: []string{computer.ActionKindSetFile},
		PermittedEffects:   []string{"read"},
	})
	writeJSONFile("profiles/portal-web.json", Profile{
		SchemaVersion:     1,
		Tenant:            "portal-web",
		Application:       "portal-web",
		Kind:              ProfileKindBrowser,
		InputsApplication: InputsApplication,
		Platforms:         []string{runtime.GOOS},
	})

	a, err := New(ctx, Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetBrowserAdapter(adapter)

	val, pdf := sampleResumePDF()
	if err := a.inputsPut(ctx, InputsApplication, "resume_pdf", val); err != nil {
		t.Fatalf("inputsPut(resume_pdf) failed: %v", err)
	}

	beforeStages := countStagedTempDirs(t)
	res, err := a.inputsInsertInput(ctx, inputsInsertRequest{
		Application: InputsApplication,
		Key:         "resume_pdf",
		Target: InsertTarget{
			Surface:     InsertSurfaceBrowser,
			Tenant:      "portal-web",
			Origin:      origin,
			CSSSelector: "#resume-upload",
		},
	})
	if err != nil {
		t.Fatalf("inputsInsertInput(browser resume_pdf) failed: %v", err)
	}
	if !res.Injected {
		t.Fatalf("expected Injected=true, got %+v", res)
	}

	// Verify no staged temporary directories remain after injection.
	afterStages := countStagedTempDirs(t)
	if len(afterStages) != len(beforeStages) {
		t.Fatalf("staged temp dirs leaked after injection: before=%v after=%v", beforeStages, afterStages)
	}

	// Verify Chromium received the exact PDF bytes on <input type="file">.
	var uploaded struct {
		Count   int    `json:"count"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, evalErr := adapter.evalJSON(ctx, `(() => {
			const el = document.getElementById("resume-upload");
			return {
				count: el && el.files ? el.files.length : 0,
				name: document.getElementById("uploaded-name").textContent || "",
				content: document.getElementById("uploaded-content").textContent || "",
			};
		})()`)
		if evalErr != nil {
			t.Fatalf("evalJSON verification failed: %v", evalErr)
		}
		if err := json.Unmarshal(raw, &uploaded); err != nil {
			t.Fatalf("unmarshal verification failed: %v", err)
		}
		if uploaded.Count == 1 && uploaded.Content != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for file input change event: %+v", uploaded)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if uploaded.Content != string(pdf) {
		t.Fatalf("uploaded content mismatch: got %q, want %q", uploaded.Content, string(pdf))
	}
	if uploaded.Name != "Ada_Lovelace_Resume_2026.pdf" {
		t.Fatalf("unexpected sanitized upload filename: %q", uploaded.Name)
	}

	// Verify audit log never leaks PDF bytes, base64, or temp paths.
	logBytes, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	for _, forbidden := range []string{
		"SECRET-RESUME-MARKER-88421",
		base64.StdEncoding.EncodeToString(pdf),
		"jarvis-file-stage-",
		"Ada_Lovelace_Resume_2026.pdf",
	} {
		if strings.Contains(logStr, forbidden) {
			t.Fatalf("serve.log leaked %q:\n%s", forbidden, logStr)
		}
	}
}

// TestBrokerInjectorNativeFileInjectionContract verifies native desktop file
// injection dispatches computer.Action{Kind: "set_file", Sensitive: true} when
// CapabilityFileInjection is negotiated, cleans up the staged file, and fails
// closed without staging when the capability is absent.
func TestBrokerInjectorNativeFileInjectionContract(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")

	root := t.TempDir()
	installVaniInputs(t, root)
	writeJSONFile := func(rel string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSONFile("policies/"+VaniDesktopApplication+".json", PolicyDocument{
		SchemaVersion:      1,
		Application:        VaniDesktopApplication,
		Windows:            []string{"Diagnostic bank"},
		ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Email"}},
		EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}},
		SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Email"}},
		PermittedStepKinds: []string{"set_value", computer.ActionKindSetFile},
		PermittedEffects:   []string{"read"},
	})
	writeJSONFile("profiles/"+VaniDesktopApplication+".json", Profile{
		SchemaVersion:   1,
		Tenant:          VaniDesktopApplication,
		Application:     VaniDesktopApplication,
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "Diagnostic bank",
		ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Email"}},
	})

	ctx := context.Background()
	val, pdf := sampleResumePDF()
	target := InsertTarget{
		Surface: InsertSurfaceNative,
		Tenant:  VaniDesktopApplication,
		PID:     4242,
		Role:    "text_field",
		Name:    "Email",
	}

	t.Run("fails closed when broker does not advertise file.inject", func(t *testing.T) {
		actLog := filepath.Join(t.TempDir(), "act.json")
		t.Setenv("JARVIS_DIAGNOSTIC_CAPABILITIES", "screen.delta")
		t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)
		a, err := New(ctx, Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if err := a.inputsPut(ctx, InputsApplication, "resume_pdf", val); err != nil {
			t.Fatal(err)
		}
		before := countStagedTempDirs(t)
		_, err = a.inputsInsertInput(ctx, inputsInsertRequest{
			Application: InputsApplication,
			Key:         "resume_pdf",
			Target:      target,
		})
		if err == nil || !strings.Contains(err.Error(), "file injection capability") {
			t.Fatalf("expected capability refusal, got %v", err)
		}
		if _, statErr := os.Stat(actLog); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("broker act was called despite missing file.inject capability: %v", statErr)
		}
		if after := countStagedTempDirs(t); len(after) != len(before) {
			t.Fatalf("staged files created or leaked when capability absent: %v", after)
		}
	})

	t.Run("dispatches set_file with Sensitive=true and cleans up staged file", func(t *testing.T) {
		actLog := filepath.Join(t.TempDir(), "act.json")
		checkLog := filepath.Join(t.TempDir(), "check.json")
		t.Setenv("JARVIS_DIAGNOSTIC_CAPABILITIES", "screen.delta,file.inject")
		t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)
		t.Setenv("JARVIS_DIAGNOSTIC_FILE_CHECK_LOG", checkLog)
		a, err := New(ctx, Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if err := a.inputsPut(ctx, InputsApplication, "resume_pdf", val); err != nil {
			t.Fatal(err)
		}
		res, err := a.inputsInsertInput(ctx, inputsInsertRequest{
			Application: InputsApplication,
			Key:         "resume_pdf",
			Target:      target,
		})
		if err != nil || !res.Injected {
			t.Fatalf("native file injection failed: res=%+v err=%v", res, err)
		}
		var action computer.Action
		rawAct, err := os.ReadFile(actLog)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawAct, &action); err != nil {
			t.Fatal(err)
		}
		if action.Kind != computer.ActionKindSetFile || !action.Sensitive || action.Effect != "read" || action.FilePath == nil || *action.FilePath == "" {
			t.Fatalf("unexpected native set_file action: %+v", action)
		}
		// Verify staged file had private permissions during act and is now deleted.
		var check struct {
			Path     string `json:"path"`
			FileMode string `json:"file_mode"`
			DirMode  string `json:"dir_mode"`
			Size     int    `json:"size"`
		}
		rawCheck, err := os.ReadFile(checkLog)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawCheck, &check); err != nil {
			t.Fatal(err)
		}
		if check.FileMode != "0600" || check.DirMode != "0700" || check.Size != len(pdf) {
			t.Fatalf("unexpected staged file check during act: %+v", check)
		}
		if _, err := os.Stat(*action.FilePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged file survived after native InjectFile: %v", err)
		}
		if _, err := os.Stat(filepath.Dir(*action.FilePath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged temp dir survived after native InjectFile: %v", err)
		}
	})

	t.Run("scrubs raw bytes, base64, staged filename, and temp path on native error", func(t *testing.T) {
		t.Setenv("JARVIS_DIAGNOSTIC_CAPABILITIES", "screen.delta,file.inject")
		t.Setenv("JARVIS_DIAGNOSTIC_ACT_FAIL_LEAK", "1")
		a, err := New(ctx, Config{Root: root, Broker: os.Args[0], Operator: OperatorAgent})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if err := a.inputsPut(ctx, InputsApplication, "resume_pdf", val); err != nil {
			t.Fatal(err)
		}
		_, err = a.inputsInsertInput(ctx, inputsInsertRequest{
			Application: InputsApplication,
			Key:         "resume_pdf",
			Target:      target,
		})
		if err == nil {
			t.Fatal("expected native broker failure")
		}
		msg := err.Error()
		for _, forbidden := range []string{
			"SECRET-RESUME-MARKER-88421",
			base64.StdEncoding.EncodeToString(pdf),
			"jarvis-file-stage-",
			"Ada_Lovelace_Resume_2026.pdf",
			val.File.Filename,
		} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("native error leaked %q: %s", forbidden, msg)
			}
		}
	})
}

type leakingFileAdapter struct {
	origin string
	url    string
	blob   []byte
}

func (l *leakingFileAdapter) Transport() BrowserTransportKind               { return TransportCDP }
func (l *leakingFileAdapter) CurrentOrigin(context.Context) (string, error) { return l.origin, nil }
func (l *leakingFileAdapter) CurrentURL(context.Context) (string, error)    { return l.url, nil }
func (l *leakingFileAdapter) QueryDOM(context.Context, DOMQueryRequest) (DOMQueryResult, error) {
	return DOMQueryResult{
		Origin: l.origin,
		URL:    l.url,
		Nodes:  []DOMNode{{ID: "resume-upload", Tag: "input", Editable: true}},
	}, nil
}
func (l *leakingFileAdapter) WriteDOM(context.Context, DOMWriteRequest) (DOMWriteResult, error) {
	return DOMWriteResult{}, errors.New("unused")
}
func (l *leakingFileAdapter) WriteFile(_ context.Context, req DOMFileWriteRequest) (DOMWriteResult, error) {
	p := req.Files[0]
	return DOMWriteResult{}, fmt.Errorf("browser write failed path=%s dir=%s file=%s raw=%s b64=%s",
		p, filepath.Dir(p), filepath.Base(p), string(l.blob), base64.StdEncoding.EncodeToString(l.blob))
}
func (l *leakingFileAdapter) VerifyReadback(context.Context, string) (ReadbackResult, error) {
	return ReadbackResult{}, nil
}
func (l *leakingFileAdapter) EvaluateFlowState(context.Context, string) (FlowStateSnapshot, error) {
	return FlowStateSnapshot{}, nil
}
func (l *leakingFileAdapter) Close() error { return nil }

// TestBrokerInjectorFileRoutingGuardrailsAndScrubbing verifies:
// - no silent fallback between browser and native routes
// - policy checks (SensitiveTargets, origin/window, set_file step permission) gate before staging
// - browser error paths scrub raw bytes, base64, staged filenames, and temp dirs.
func TestBrokerInjectorFileRoutingGuardrailsAndScrubbing(t *testing.T) {
	const origin = "https://portal.example.com"
	const pageURL = origin + "/apply"
	root := t.TempDir()
	installVaniInputs(t, root)
	writeJSONFile := func(rel string, v any) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Browser-only policy WITH set_file.
	writeJSONFile("policies/browser-only.json", PolicyDocument{
		SchemaVersion:      1,
		Application:        "browser-only",
		AllowedOrigins:     []string{origin},
		AllowedURLPaths:    []string{"/apply"},
		AllowedTransports:  []string{"cdp"},
		EditableFields:     []PolicySelector{{CSSSelector: "#resume-upload"}, {CSSSelector: "#unlisted-sensitive"}},
		SensitiveTargets:   []PolicySelector{{CSSSelector: "#resume-upload"}},
		PermittedStepKinds: []string{computer.ActionKindSetFile},
		PermittedEffects:   []string{"read"},
	})
	writeJSONFile("profiles/browser-only.json", Profile{
		SchemaVersion:     1,
		Tenant:            "browser-only",
		Application:       "browser-only",
		Kind:              ProfileKindBrowser,
		InputsApplication: InputsApplication,
		Platforms:         []string{runtime.GOOS},
	})

	// Browser policy WITHOUT set_file step permission.
	writeJSONFile("policies/browser-no-file.json", PolicyDocument{
		SchemaVersion:      1,
		Application:        "browser-no-file",
		AllowedOrigins:     []string{origin},
		AllowedTransports:  []string{"cdp"},
		EditableFields:     []PolicySelector{{CSSSelector: "#resume-upload"}},
		SensitiveTargets:   []PolicySelector{{CSSSelector: "#resume-upload"}},
		PermittedStepKinds: []string{"set_value"},
		PermittedEffects:   []string{"read"},
	})
	writeJSONFile("profiles/browser-no-file.json", Profile{
		SchemaVersion:     1,
		Tenant:            "browser-no-file",
		Application:       "browser-no-file",
		Kind:              ProfileKindBrowser,
		InputsApplication: InputsApplication,
		Platforms:         []string{runtime.GOOS},
	})

	// Native-only policy (no allowed_origins).
	writeJSONFile("policies/native-only.json", PolicyDocument{
		SchemaVersion:      1,
		Application:        "native-only",
		Windows:            []string{"Diagnostic bank"},
		EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}},
		SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Email"}},
		PermittedStepKinds: []string{computer.ActionKindSetFile},
		PermittedEffects:   []string{"read"},
	})
	writeJSONFile("profiles/native-only.json", Profile{
		SchemaVersion:     1,
		Tenant:            "native-only",
		Application:       "native-only",
		InputsApplication: InputsApplication,
		Platforms:         []string{runtime.GOOS},
		WindowTitle:       "Diagnostic bank",
	})

	ctx := context.Background()
	val, pdf := sampleResumePDF()
	a, err := New(ctx, Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetBrowserAdapter(&leakingFileAdapter{origin: origin, url: pageURL, blob: pdf})
	if err := a.inputsPut(ctx, InputsApplication, "resume_pdf", val); err != nil {
		t.Fatal(err)
	}

	// Policy guardrails that must fail closed without silent fallback.
	refusals := map[string]InsertTarget{
		"browser target on native-only policy": {
			Surface: InsertSurfaceBrowser, Tenant: "native-only", Origin: origin, CSSSelector: "#resume-upload",
		},
		"native target on browser-only policy": {
			Surface: InsertSurfaceNative, Tenant: "browser-only", PID: 4242, Role: "text_field", Name: "Email",
		},
		"browser missing set_file permission": {
			Surface: InsertSurfaceBrowser, Tenant: "browser-no-file", Origin: origin, CSSSelector: "#resume-upload",
		},
		"browser target outside sensitive_targets": {
			Surface: InsertSurfaceBrowser, Tenant: "browser-only", Origin: origin, CSSSelector: "#unlisted-sensitive",
		},
		"browser target disallowed origin": {
			Surface: InsertSurfaceBrowser, Tenant: "browser-only", Origin: "https://evil.example.net", CSSSelector: "#resume-upload",
		},
		"mixed browser and native fields": {
			Tenant: "browser-only", PID: 4242, Origin: origin, CSSSelector: "#resume-upload",
		},
	}
	for name, target := range refusals {
		t.Run(name, func(t *testing.T) {
			before := countStagedTempDirs(t)
			_, err := a.inputsInsertInput(ctx, inputsInsertRequest{
				Application: InputsApplication,
				Key:         "resume_pdf",
				Target:      target,
			})
			if err == nil {
				t.Fatalf("%s: expected refusal, got nil", name)
			}
			if after := countStagedTempDirs(t); len(after) != len(before) {
				t.Fatalf("%s: staged temp dirs leaked: %v", name, after)
			}
		})
	}

	// Browser error path must scrub raw bytes, base64, staged filename, and temp dir.
	t.Run("browser error path scrubs secrets and temp paths", func(t *testing.T) {
		before := countStagedTempDirs(t)
		_, err := a.inputsInsertInput(ctx, inputsInsertRequest{
			Application: InputsApplication,
			Key:         "resume_pdf",
			Target: InsertTarget{
				Surface:     InsertSurfaceBrowser,
				Tenant:      "browser-only",
				Origin:      origin,
				CSSSelector: "#resume-upload",
			},
		})
		if err == nil {
			t.Fatal("expected leakingFileAdapter error")
		}
		msg := err.Error()
		for _, forbidden := range []string{
			"SECRET-RESUME-MARKER-88421",
			base64.StdEncoding.EncodeToString(pdf),
			"jarvis-file-stage-",
			"Ada_Lovelace_Resume_2026.pdf",
			val.File.Filename,
		} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("browser error leaked %q: %s", forbidden, msg)
			}
		}
		if after := countStagedTempDirs(t); len(after) != len(before) {
			t.Fatalf("staged temp dirs leaked after browser error: %v", after)
		}
	})
}

type fakeNativeMessenger struct {
	mu    sync.Mutex
	sent  []map[string]any
	reply map[string]any
}

func (f *fakeNativeMessenger) Send(_ context.Context, msg []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.sent = append(f.sent, m)
	f.mu.Unlock()
	return json.Marshal(f.reply)
}

func (f *fakeNativeMessenger) Close() error { return nil }

func TestExtensionBrowserAdapterWriteFileWireContract(t *testing.T) {
	msg := &fakeNativeMessenger{
		reply: map[string]any{
			"origin":        "https://portal.example.com",
			"url":           "https://portal.example.com/apply",
			"written":       true,
			"readback_held": true,
			"checks":        []map[string]any{{"label": "Resume", "held": true}},
		},
	}
	adapter, err := NewExtensionBrowserAdapter(msg)
	if err != nil {
		t.Fatalf("NewExtensionBrowserAdapter failed: %v", err)
	}
	res, err := adapter.WriteFile(context.Background(), DOMFileWriteRequest{
		ExpectedOrigin: "https://portal.example.com",
		Selector:       DOMSelector{CSSSelector: "#resume-upload"},
		Files:          []string{"/tmp/stage/resume.pdf"},
		VerifyReadback: true,
	})
	if err != nil {
		t.Fatalf("ExtensionBrowserAdapter.WriteFile failed: %v", err)
	}
	if !res.Written || !res.ReadbackHeld {
		t.Fatalf("unexpected write result: %+v", res)
	}
	if len(msg.sent) != 1 || msg.sent[0]["op"] != "dom_write_file" {
		t.Fatalf("expected op=dom_write_file, got %+v", msg.sent)
	}
}

func TestBiDiBrowserAdapterWriteFileWireContract(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var methods []string
	var setFilesParams map[string]any
	var mu sync.Mutex

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := make([]byte, 4096)
		n, err := conn.Read(br)
		if err != nil {
			return
		}
		var wsKey string
		for _, line := range strings.Split(string(br[:n]), "\r\n") {
			if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
				wsKey = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
			}
		}
		h := sha1.Sum([]byte(wsKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(h[:])
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")

		ws := &loopbackWSConn{conn: conn, br: nil}
		_ = ws
		// Minimal server-side frame reader/writer for loopbackWSConn client.
		readClientFrame := func() ([]byte, error) {
			var hdr [2]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				return nil, err
			}
			plen := uint64(hdr[1] & 0x7f)
			switch plen {
			case 126:
				var ext [2]byte
				if _, err := io.ReadFull(conn, ext[:]); err != nil {
					return nil, err
				}
				plen = uint64(binary.BigEndian.Uint16(ext[:]))
			case 127:
				var ext [8]byte
				if _, err := io.ReadFull(conn, ext[:]); err != nil {
					return nil, err
				}
				plen = binary.BigEndian.Uint64(ext[:])
			}
			var mask [4]byte
			if _, err := io.ReadFull(conn, mask[:]); err != nil {
				return nil, err
			}
			payload := make([]byte, plen)
			if _, err := io.ReadFull(conn, payload); err != nil {
				return nil, err
			}
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
			return payload, nil
		}
		writeServerFrame := func(payload []byte) error {
			var hdr []byte
			hdr = append(hdr, 0x81)
			n := len(payload)
			switch {
			case n < 126:
				hdr = append(hdr, byte(n))
			case n <= 65535:
				hdr = append(hdr, 126, byte(n>>8), byte(n))
			default:
				var ext [8]byte
				binary.BigEndian.PutUint64(ext[:], uint64(n))
				hdr = append(hdr, 127)
				hdr = append(hdr, ext[:]...)
			}
			if _, err := conn.Write(hdr); err != nil {
				return err
			}
			_, err := conn.Write(payload)
			return err
		}

		for {
			raw, err := readClientFrame()
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			mu.Lock()
			methods = append(methods, req.Method)
			if req.Method == "input.setFiles" {
				setFilesParams = req.Params
			}
			mu.Unlock()

			var res any
			switch req.Method {
			case "script.addPreloadScript", "input.setFiles", "script.disown":
				res = map[string]any{}
			case "script.evaluate":
				res = map[string]any{
					"type": "success",
					"result": map[string]any{
						"type":     "node",
						"sharedId": "node-shared-42",
						"handle":   "handle-42",
					},
				}
			case "script.callFunction":
				outBytes, _ := json.Marshal(DOMWriteResult{
					Origin:       "https://portal.example.com",
					URL:          "https://portal.example.com/apply",
					Written:      true,
					ReadbackHeld: true,
					Checks:       []ReadbackCheck{{Label: "resume-upload", Held: true}},
				})
				res = map[string]any{
					"type": "success",
					"result": map[string]any{
						"type":  "string",
						"value": string(outBytes),
					},
				}
			}
			reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
			if writeServerFrame(reply) != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	adapter, err := NewBiDiBrowserAdapter(ctx, "ws://"+ln.Addr().String()+"/session", "ctx-1")
	if err != nil {
		t.Fatalf("NewBiDiBrowserAdapter failed: %v", err)
	}
	defer adapter.Close()

	res, err := adapter.WriteFile(ctx, DOMFileWriteRequest{
		ExpectedOrigin: "https://portal.example.com",
		Selector:       DOMSelector{CSSSelector: "#resume-upload"},
		Files:          []string{"/tmp/stage/resume.pdf"},
		VerifyReadback: true,
	})
	if err != nil {
		t.Fatalf("BiDi WriteFile failed: %v", err)
	}
	if !res.Written || !res.ReadbackHeld {
		t.Fatalf("unexpected BiDi WriteFile result: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if setFilesParams == nil || setFilesParams["context"] != "ctx-1" {
		t.Fatalf("expected input.setFiles with context=ctx-1, got %+v", setFilesParams)
	}
	elem, _ := setFilesParams["element"].(map[string]any)
	if elem["sharedId"] != "node-shared-42" {
		t.Fatalf("expected sharedId=node-shared-42, got %+v", setFilesParams)
	}
	if !bytes.Contains([]byte(strings.Join(methods, ",")), []byte("input.setFiles")) {
		t.Fatalf("missing input.setFiles in BiDi call sequence: %v", methods)
	}
}
