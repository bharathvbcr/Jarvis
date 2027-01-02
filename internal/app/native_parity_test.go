package app

import (
	"context"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type spyModeObserver struct {
	calledMode  computer.ObservationMode
	modeCalls   int
	basicCalls  int
	observation computer.Observation
}

func (s *spyModeObserver) Observe(_ context.Context, _ computer.Session) (computer.Observation, error) {
	s.basicCalls++
	return s.observation, nil
}

func (s *spyModeObserver) ObserveMode(_ context.Context, _ computer.Session, mode computer.ObservationMode) (computer.Observation, error) {
	s.modeCalls++
	s.calledMode = mode
	return s.observation, nil
}

type spyBasicObserver struct {
	basicCalls  int
	observation computer.Observation
}

func (s *spyBasicObserver) Observe(_ context.Context, _ computer.Session) (computer.Observation, error) {
	s.basicCalls++
	return s.observation, nil
}

func TestObserveSemanticPrefersObserveModeAndFallsBack(t *testing.T) {
	mo := &spyModeObserver{observation: computer.Observation{ID: "sem-1", Mode: computer.ObservationModeSemantic}}
	got, err := observeSemantic(context.Background(), mo, computer.Session{ID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if mo.modeCalls != 1 || mo.basicCalls != 0 || mo.calledMode != computer.ObservationModeSemantic || got.ID != "sem-1" {
		t.Fatalf("observeSemantic with modeObserver: calls=(%d,%d) mode=%q obs=%+v", mo.modeCalls, mo.basicCalls, mo.calledMode, got)
	}

	bo := &spyBasicObserver{observation: computer.Observation{ID: "basic-1"}}
	got, err = observeSemantic(context.Background(), bo, computer.Session{ID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if bo.basicCalls != 1 || got.ID != "basic-1" {
		t.Fatalf("observeSemantic fallback: calls=%d obs=%+v", bo.basicCalls, got)
	}
}

func TestDriftAndVerifyTargetInvokeObserveModeSemantic(t *testing.T) {
	t.Run("drift", func(t *testing.T) {
		obsLog := filepath.Join(t.TempDir(), "drift-observe.log")
		t.Setenv("JARVIS_DIAGNOSTIC_OBSERVE_LOG", obsLog)
		a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		report, err := a.Drift(ctx, "capability.json", "browser-portal", 1)
		if err != nil {
			t.Fatalf("Drift failed: %v", err)
		}
		if len(report.Targets) != 1 || !report.Targets[0].Found {
			t.Fatalf("unexpected drift report: %+v", report)
		}
		raw, err := os.ReadFile(obsLog)
		if err != nil {
			t.Fatalf("read observe log: %v", err)
		}
		if !strings.Contains(string(raw), `"mode":"semantic"`) {
			t.Fatalf("Drift did not request semantic observation; wire payload = %s", raw)
		}
	})

	t.Run("verify_target", func(t *testing.T) {
		obsLog := filepath.Join(t.TempDir(), "verify-observe.log")
		t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
		t.Setenv("JARVIS_DIAGNOSTIC_EDITABLE", "1")
		t.Setenv("JARVIS_DIAGNOSTIC_OBSERVE_LOG", obsLog)

		root := t.TempDir()
		installVaniInputs(t, root)
		writeJSON := func(rel string, v any) {
			t.Helper()
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, rel), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeJSON("policies/"+VaniDesktopApplication+".json", PolicyDocument{
			SchemaVersion:      1,
			Application:        VaniDesktopApplication,
			WindowMatchers:     []WindowMatcher{{TitlePrefix: "Diagnostic"}},
			ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Email"}},
			EditableFields:     []PolicySelector{{Role: "text_field", Name: "Email"}},
			SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Email"}},
			PermittedStepKinds: []string{"set_value"},
			PermittedEffects:   []string{"read"},
		})
		writeJSON("profiles/vani-desktop.json", Profile{
			SchemaVersion:   1,
			Tenant:          "vani-desktop",
			Application:     VaniDesktopApplication,
			Policy:          VaniDesktopApplication,
			Platforms:       []string{runtime.GOOS},
			WindowMatcher:   &WindowMatcher{TitlePrefix: "Diagnostic"},
			ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Email"}},
		})

		a, err := New(context.Background(), Config{
			Root:     root,
			Broker:   os.Args[0],
			Verifier: filepath.Join(root, "absent-verifier"),
			Bank:     filepath.Join(root, "missing-bank"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		inj := brokerInputInjector{
			app:         a,
			application: InputsApplication,
			param:       workflow.Parameter{Name: "email", Type: "string", Sensitive: true},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = inj.VerifyTarget(ctx, InsertTarget{
			Tenant: "vani-desktop",
			PID:    1,
			Role:   "text_field",
			Name:   "Email",
		})
		if err != nil {
			t.Fatalf("VerifyTarget failed: %v", err)
		}
		raw, err := os.ReadFile(obsLog)
		if err != nil {
			t.Fatalf("read observe log: %v", err)
		}
		if !strings.Contains(string(raw), `"mode":"semantic"`) {
			t.Fatalf("VerifyTarget did not request semantic observation; wire payload = %s", raw)
		}
	})
}

func TestLumaFrameGateSkipsUnchangedDeltaWithoutDecodingPixels(t *testing.T) {
	gate := newLumaFrameGate()
	frame1 := makeTestPNG(t, 64, 64, color.RGBA{80, 90, 100, 255}, nil, color.RGBA{})
	obs1 := computer.Observation{
		ID:       "obs-1",
		Epoch:    1,
		Complete: true,
		Surface:  computer.OSWindowSurface(computer.Window{Title: "Canvas App"}),
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   frame1,
			Width:    64,
			Height:   64,
		},
	}
	res1, diff1 := formatDiscoveryObservationResult(obs1, gate)
	if res1.IsError || !diff1.Changed || len(res1.Content) != 2 {
		t.Fatalf("first observation unexpected: isErr=%v diff=%+v blocks=%d", res1.IsError, diff1, len(res1.Content))
	}

	// Unchanged delta referencing obs-1 must skip base64/PNG decoding entirely.
	// Using invalid base64 proves capture.PNG was not called.
	obs2 := computer.Observation{
		ID:                     "obs-2",
		Epoch:                  1,
		Complete:               true,
		Unchanged:              true,
		DeltaFromObservationID: "obs-1",
		Surface:                obs1.Surface,
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   "!!!not-valid-base64!!!",
			Width:    64,
			Height:   64,
		},
	}
	res2, diff2 := formatDiscoveryObservationResult(obs2, gate)
	if res2.IsError || diff2.Changed || len(res2.Content) != 1 {
		t.Fatalf("unchanged delta observation unexpected: isErr=%v text=%q diff=%+v blocks=%d", res2.IsError, res2.Text, diff2, len(res2.Content))
	}
	txt2 := res2.Content[0].(llm.TextBlock).Text
	if !strings.Contains(txt2, "frame_status=unchanged") {
		t.Fatalf("unchanged delta text missing frame_status=unchanged: %q", txt2)
	}
	if gate.skipCount() != 1 {
		t.Fatalf("skipCount = %d, want 1", gate.skipCount())
	}

	// Mismatched DeltaFromObservationID must NOT hit the fast path.
	obsMismatch := obs2
	obsMismatch.ID = "obs-3"
	obsMismatch.DeltaFromObservationID = "obs-unknown"
	resMismatch, _ := formatDiscoveryObservationResult(obsMismatch, gate)
	if !resMismatch.IsError {
		t.Fatalf("expected mismatching DeltaFromObservationID to attempt PNG decode and error on invalid base64")
	}
}

func TestAXElementFingerprintIgnoresOCRTextNodes(t *testing.T) {
	axNodes := []computer.Node{
		{ID: "n1", Role: "button", Name: "Submit", Enabled: true},
		{ID: "n2", Role: "text_field", Name: "Amount", Enabled: true, Editable: true},
	}
	withOCR := append(append([]computer.Node(nil), axNodes...),
		computer.Node{ID: "ocr-1", Role: "static_text", Name: "Canvas Total: $42.00", Source: "ocr_text", Enabled: true},
		computer.Node{ID: "ocr-2", Role: "static_text", Name: "Click Here", Source: "ocr_text", Enabled: true},
	)

	fpPlain := AXElementFingerprint(axNodes)
	fpWithOCR := AXElementFingerprint(withOCR)
	if fpPlain == "" {
		t.Fatal("expected non-empty fingerprint for AX nodes")
	}
	if fpPlain != fpWithOCR {
		t.Fatalf("AXElementFingerprint changed with ocr_text nodes: plain=%s withOCR=%s", fpPlain, fpWithOCR)
	}
	if fpOnlyOCR := AXElementFingerprint([]computer.Node{{ID: "ocr-1", Role: "static_text", Name: "Hello", Source: "ocr_text"}}); fpOnlyOCR != "" {
		t.Fatalf("expected empty fingerprint for ocr_text-only nodes, got %q", fpOnlyOCR)
	}
}

func TestSummarizeSanitizedContextPreservesNodeSourceAndOCRError(t *testing.T) {
	obs := computer.Observation{
		ID:       "obs-ocr",
		Complete: true,
		Surface:  computer.OSWindowSurface(computer.Window{Title: "Canvas"}),
		OCRError: "tesseract binary not found",
		Nodes: []computer.Node{
			{ID: "n1", Role: "button", Name: "OK", Enabled: true},
			{ID: "ocr-1", Role: "static_text", Name: "Detected Label", Enabled: true, Source: "ocr_text"},
		},
	}
	raw := summarizeSanitizedContext("click label", &obs)
	var parsed struct {
		OCRError string `json:"ocr_error"`
		Nodes    []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal summarized context: %v", err)
	}
	if parsed.OCRError != "tesseract binary not found" {
		t.Fatalf("ocr_error = %q, want %q", parsed.OCRError, obs.OCRError)
	}
	if len(parsed.Nodes) != 2 || parsed.Nodes[0].Source != "" || parsed.Nodes[1].Source != "ocr_text" {
		t.Fatalf("unexpected summarized nodes: %+v", parsed.Nodes)
	}

	// Verify formatDiscoveryObservationResult and BuildDriftReport also record OCRError.
	res, _ := formatDiscoveryObservationResult(obs, newLumaFrameGate())
	txt := res.Content[0].(llm.TextBlock).Text
	if !strings.Contains(txt, `ocr_error="tesseract binary not found"`) {
		t.Fatalf("discovery observation text missing ocr_error: %q", txt)
	}

	capRaw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(capRaw)
	if err != nil {
		t.Fatal(err)
	}
	driftReport := BuildDriftReport(p, "north", "", "Canvas", obs)
	if driftReport.OCRError != "tesseract binary not found" {
		t.Fatalf("DriftReport.OCRError = %q, want %q", driftReport.OCRError, obs.OCRError)
	}
}
