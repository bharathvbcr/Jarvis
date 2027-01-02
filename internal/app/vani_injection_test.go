package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeBrowserAdapter struct {
	transport    BrowserTransportKind
	origin       string
	url          string
	nodes        []DOMNode
	readbackHeld bool
	written      bool
	writeErr     error
	queryErr     error
	writes       []DOMWriteRequest
	queries      []DOMQueryRequest
}

func (f *fakeBrowserAdapter) Transport() BrowserTransportKind { return f.transport }
func (f *fakeBrowserAdapter) CurrentOrigin(_ context.Context) (string, error) {
	return f.origin, nil
}
func (f *fakeBrowserAdapter) CurrentURL(_ context.Context) (string, error) {
	return f.url, nil
}
func (f *fakeBrowserAdapter) QueryDOM(_ context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	f.queries = append(f.queries, req)
	if f.queryErr != nil {
		return DOMQueryResult{}, f.queryErr
	}
	return DOMQueryResult{
		Origin: f.origin,
		URL:    f.url,
		Nodes:  append([]DOMNode(nil), f.nodes...),
	}, nil
}
func (f *fakeBrowserAdapter) WriteDOM(_ context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	f.writes = append(f.writes, req)
	if f.writeErr != nil {
		return DOMWriteResult{}, f.writeErr
	}
	return DOMWriteResult{
		Origin:       f.origin,
		URL:          f.url,
		Written:      f.written,
		ReadbackHeld: f.readbackHeld,
	}, nil
}
func (f *fakeBrowserAdapter) VerifyReadback(_ context.Context, _ string) (ReadbackResult, error) {
	return ReadbackResult{Origin: f.origin, URL: f.url, AllHeld: f.readbackHeld}, nil
}
func (f *fakeBrowserAdapter) EvaluateFlowState(_ context.Context, _ string) (FlowStateSnapshot, error) {
	return FlowStateSnapshot{Transport: f.transport, Origin: f.origin, URL: f.url}, nil
}
func (f *fakeBrowserAdapter) Close() error { return nil }

func copyShippedVaniWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		"profiles/vani.json",
		"policies/vani.json",
		"profiles/vani-desktop.json",
		"policies/vani-desktop.json",
		"profiles/vani-browser.json",
		"policies/vani-browser.json",
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read shipped %s: %v", rel, err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Shipped profiles/ and policies/ in the repository root must load cleanly
// without test-only temp directories, while profiles/vani.json remains
// kind="inputs" and refused by the desktop loader.
func TestShippedVaniDesktopAndBrowserProfilesLoadFromRepoRoot(t *testing.T) {
	a, err := New(context.Background(), Config{Root: filepath.Join("..", "..")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if _, err := a.profile(InputsApplication); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("App.profile(vani) = %v, want ErrDesktopRefusesInputs", err)
	}

	desktop, err := a.profile(VaniDesktopApplication)
	if err != nil {
		t.Fatalf("App.profile(vani-desktop) failed: %v", err)
	}
	if a.inputsCatalogOf(desktop.Profile) != InputsApplication {
		t.Fatalf("vani-desktop catalog = %q, want %q", a.inputsCatalogOf(desktop.Profile), InputsApplication)
	}
	if _, ok := parameterByName(desktop.Profile.Parameters, "email"); !ok {
		t.Fatal("vani-desktop missing merged email parameter")
	}
	if _, ok := parameterByName(desktop.Profile.Parameters, "work_history"); !ok {
		t.Fatal("vani-desktop missing merged work_history parameter")
	}

	browser, err := a.profile("vani-browser")
	if err != nil {
		t.Fatalf("App.profile(vani-browser) failed: %v", err)
	}
	if a.inputsCatalogOf(browser.Profile) != InputsApplication {
		t.Fatalf("vani-browser catalog = %q, want %q", a.inputsCatalogOf(browser.Profile), InputsApplication)
	}
	if !browser.Policy.AllowsOrigin("https://apply.vani.local") {
		t.Fatal("vani-browser policy does not allow https://apply.vani.local")
	}
	if !browser.Policy.AllowsURL("https://apply.vani.local/apply/step-1") {
		t.Fatal("vani-browser policy does not allow /apply/step-1")
	}
	if browser.Policy.AllowsURL("https://apply.vani.local/admin") {
		t.Fatal("vani-browser policy admitted /admin")
	}
	if !browser.Policy.AllowsTransport(TransportExtension) || !browser.Policy.AllowsTransport(TransportCDP) || browser.Policy.AllowsTransport(TransportBiDi) {
		t.Fatalf("vani-browser transports = %v, want extension and cdp only", browser.Policy.AllowedTransports)
	}
	if !browser.Policy.RequiresReadback() {
		t.Fatal("vani-browser policy must require readback")
	}
}

// Browser targets route through compositeInputInjector -> browserInputInjector
// -> PolicyGatedBrowserBridge across both extension and CDP transports,
// enforcing origins, URL paths, transports, selector allowlists, password
// refusal, readback checks, and secret scrubbing.
func TestCompositeInjectorBrowserTargetsAcrossTransports(t *testing.T) {
	root := copyShippedVaniWorkspace(t)
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const emailSecret = "browser-secret-9182@example.com"
	const workSecret = `[{"company":"SecretCo-8812","title":"Principal"}]`
	if err := a.inputsPut(context.Background(), InputsApplication, "email", workflow.Value{Type: "string", Text: emailSecret}); err != nil {
		t.Fatal(err)
	}
	if err := a.inputsPut(context.Background(), InputsApplication, "work_history", workflow.Value{Type: "array", JSON: workflow.JSONData(workSecret)}); err != nil {
		t.Fatal(err)
	}

	var gateCalls int
	a.SetInsertApprovalGate(func(_ context.Context, _ InsertApprovalRequest) (bool, error) {
		gateCalls++
		return true, nil
	})

	emailTarget := InsertTarget{
		Tenant:         "vani-browser",
		ExpectedOrigin: "https://apply.vani.local",
		CSSSelector:    "input[name='email']",
	}
	workTarget := InsertTarget{
		Tenant:         "vani-browser",
		ExpectedOrigin: "https://apply.vani.local",
		CSSSelector:    "textarea[name='work_history']",
	}

	// 1. Without a configured browser adapter, interactive session fails closed
	//    with ErrExtensionTransportUnavailable (never falls back to CDP).
	_, err = a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication,
		Key:         "email",
		Target:      emailTarget,
	})
	if err == nil || !strings.Contains(err.Error(), ErrExtensionTransportUnavailable.Error()) {
		t.Fatalf("missing extension bridge err = %v, want %v", err, ErrExtensionTransportUnavailable)
	}

	// 2. Identical policy + readback enforcement across both extension and cdp transports.
	for _, transport := range []BrowserTransportKind{TransportExtension, TransportCDP} {
		t.Run(string(transport), func(t *testing.T) {
			adapter := &fakeBrowserAdapter{
				transport:    transport,
				origin:       "https://apply.vani.local",
				url:          "https://apply.vani.local/apply/step-1",
				nodes:        []DOMNode{{ID: "n1", Tag: "input", Role: "textbox", Editable: true, Disabled: false}},
				written:      true,
				readbackHeld: true,
			}
			a.SetBrowserAdapterFactory(func(_ context.Context, _ PolicyDocument, _ InsertTarget) (BrowserDOMAdapter, error) {
				return adapter, nil
			})

			res, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
				Application: InputsApplication,
				Key:         "email",
				Target:      emailTarget,
			})
			if err != nil {
				t.Fatalf("browser email inject (%s) failed: %v", transport, err)
			}
			if !res.Injected || len(adapter.writes) != 1 || adapter.writes[0].Value != emailSecret || !adapter.writes[0].VerifyReadback {
				t.Fatalf("unexpected write (%s): res=%+v writes=%+v", transport, res, adapter.writes)
			}

			// Structured array injection (work_history).
			adapter.nodes = []DOMNode{{ID: "n2", Tag: "textarea", Role: "textbox", Editable: true, Disabled: false}}
			res, err = a.inputsInsertInput(context.Background(), inputsInsertRequest{
				Application: InputsApplication,
				Key:         "work_history",
				Target:      workTarget,
			})
			if err != nil {
				t.Fatalf("browser work_history inject (%s) failed: %v", transport, err)
			}
			if !res.Injected || len(adapter.writes) != 2 || adapter.writes[1].Value != workSecret {
				t.Fatalf("unexpected work_history write (%s): %+v", transport, adapter.writes)
			}

			// Disallowed URL path fails closed.
			adapter.url = "https://apply.vani.local/admin/settings"
			if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
				Application: InputsApplication, Key: "email", Target: emailTarget,
			}); err == nil || !strings.Contains(err.Error(), ErrURLPathDisallowedByPolicy.Error()) {
				t.Fatalf("disallowed URL path err = %v, want %v", err, ErrURLPathDisallowedByPolicy)
			}

			// Readback failure fails closed and scrubs secret from error.
			adapter.url = "https://apply.vani.local/apply/step-1"
			adapter.readbackHeld = false
			if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
				Application: InputsApplication, Key: "email", Target: emailTarget,
			}); err == nil || !strings.Contains(err.Error(), "readback failed") {
				t.Fatalf("readback failure err = %v", err)
			}

			// Adapter error containing secret is scrubbed.
			adapter.readbackHeld = true
			adapter.writeErr = errors.New("dom write rejected value " + emailSecret)
			if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
				Application: InputsApplication, Key: "email", Target: emailTarget,
			}); err == nil || strings.Contains(err.Error(), emailSecret) {
				t.Fatalf("browser error leaked secret: %v", err)
			}
			adapter.writeErr = nil
		})
	}

	// 3. Disallowed transport (bidi), disallowed origin, unlisted selector,
	//    password CSS selector, and mixed desktop/browser fields all fail closed.
	a.SetBrowserAdapterFactory(func(_ context.Context, _ PolicyDocument, _ InsertTarget) (BrowserDOMAdapter, error) {
		return &fakeBrowserAdapter{
			transport: TransportBiDi,
			origin:    "https://apply.vani.local",
			url:       "https://apply.vani.local/apply",
			nodes:     []DOMNode{{ID: "n1", Tag: "input", Editable: true}},
			written:   true, readbackHeld: true,
		}, nil
	})
	if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "email", Target: emailTarget,
	}); err == nil || !strings.Contains(err.Error(), ErrTransportDisallowedByPolicy.Error()) {
		t.Fatalf("disallowed transport err = %v, want %v", err, ErrTransportDisallowedByPolicy)
	}

	for name, bad := range map[string]InsertTarget{
		"disallowed origin": {
			Tenant: "vani-browser", ExpectedOrigin: "https://evil.example.com", CSSSelector: "input[name='email']",
		},
		"unlisted selector": {
			Tenant: "vani-browser", ExpectedOrigin: "https://apply.vani.local", CSSSelector: "input[name='unlisted']",
		},
		"password selector double quotes": {
			Tenant: "vani-browser", ExpectedOrigin: "https://apply.vani.local", CSSSelector: `input[type="password"]`,
		},
		"password selector single quotes": {
			Tenant: "vani-browser", ExpectedOrigin: "https://apply.vani.local", CSSSelector: `input[type='PASSWORD']`,
		},
		"mixed pid and browser": {
			Tenant: "vani-browser", PID: 123, ExpectedOrigin: "https://apply.vani.local", CSSSelector: "input[name='email']",
		},
	} {
		if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
			Application: InputsApplication, Key: "email", Target: bad,
		}); err == nil || strings.Contains(err.Error(), emailSecret) {
			t.Errorf("%s: err = %v, want refusal without secret", name, err)
		}
	}

	// 4. Caller-supplied approved=true is rejected when an approval gate is installed.
	if _, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "email", Target: emailTarget, Approved: true,
	}); err == nil || !strings.Contains(err.Error(), "approved flag") {
		t.Fatalf("caller-supplied approved=true with gate err = %v", err)
	}

	// 5. Audit log has zero secrets and records op=insert-input.
	logRaw, err := os.ReadFile(filepath.Join(root, ".local", "inputs", "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logRaw)
	if strings.Contains(logStr, emailSecret) || strings.Contains(logStr, "SecretCo-8812") {
		t.Fatalf("serve.log leaked secret:\n%s", logStr)
	}
	if !strings.Contains(logStr, "op=insert-input actor=person application=vani key=email value=[redacted]") {
		t.Fatalf("serve.log missing redacted insert-input entry:\n%s", logStr)
	}
	if gateCalls == 0 {
		t.Fatal("approval gate was never invoked")
	}
}

// Desktop targets using the shipped vani-desktop profile route through
// compositeInputInjector -> brokerInputInjector and enforce policy rules.
func TestCompositeInjectorDesktopTargetWithShippedVaniDesktopProfile(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
	actLog := filepath.Join(t.TempDir(), "act.json")
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_LOG", actLog)

	root := copyShippedVaniWorkspace(t)
	// Align the shipped window matcher with the diagnostic broker's "Diagnostic bank" window.
	pRaw, err := os.ReadFile(filepath.Join(root, "policies", "vani-desktop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pol PolicyDocument
	if err := json.Unmarshal(pRaw, &pol); err != nil {
		t.Fatal(err)
	}
	pol.WindowMatchers = append(pol.WindowMatchers, WindowMatcher{TitlePrefix: "Diagnostic"})
	outPol, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "vani-desktop.json"), outPol, 0o600); err != nil {
		t.Fatal(err)
	}
	profRaw, err := os.ReadFile(filepath.Join(root, "profiles", "vani-desktop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var prof Profile
	if err := json.Unmarshal(profRaw, &prof); err != nil {
		t.Fatal(err)
	}
	prof.WindowMatcher = &WindowMatcher{TitlePrefix: "Diagnostic"}
	outProf, err := json.Marshal(prof)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-desktop.json"), outProf, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0]})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.SetInsertApprovalGate(func(_ context.Context, _ InsertApprovalRequest) (bool, error) {
		return true, nil
	})

	const secret = "desktop-shipped-5501@example.com"
	if err := a.inputsPut(context.Background(), InputsApplication, "email", workflow.Value{Type: "string", Text: secret}); err != nil {
		t.Fatal(err)
	}

	target := InsertTarget{Tenant: VaniDesktopApplication, PID: 4242, Role: "text_field", Name: "Email"}
	res, err := a.inputsInsertInput(context.Background(), inputsInsertRequest{
		Application: InputsApplication, Key: "email", Target: target,
	})
	if err != nil {
		t.Fatalf("desktop insert failed: %v", err)
	}
	if !res.Injected {
		t.Fatalf("expected injected=true, got %+v", res)
	}
	rawAct, err := os.ReadFile(actLog)
	if err != nil {
		t.Fatal(err)
	}
	var action computer.Action
	if err := json.Unmarshal(rawAct, &action); err != nil {
		t.Fatal(err)
	}
	if action.Kind != "set_value" || action.Effect != "read" || !action.Sensitive || action.Text == nil || *action.Text != secret {
		t.Fatalf("unexpected broker action: %+v", action)
	}
}
