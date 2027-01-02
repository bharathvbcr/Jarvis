package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestAssistProviderPassesLiveBudgetMetering(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.credentials.Set("gemini", credentials.NewSecret("test-gemini-secret-key-123456", "test"))

	backend, err := a.openDecideBackend(t.Context(), a.ModelProfile().Decider.EffectiveBackends()[0], decideRouterOptions{ToolMode: true})
	if err != nil {
		t.Fatalf("openDecideBackend: %v", err)
	}
	llmBackend, ok := backend.(*llmDecideBackend)
	if !ok {
		t.Fatalf("default decider is %T", backend)
	}
	bp, ok := llmBackend.provider.(*budget.Provider)
	if !ok {
		t.Fatalf("expected *budget.Provider, got %T", llmBackend.provider)
	}
	est, err := bp.Estimate(llm.Request{Model: llmBackend.model, MaxTokens: 2048})
	if err != nil || est <= 0 {
		t.Fatalf("assist provider failed budget metering (must not fail closed): est=%d err=%v", est, err)
	}
}

func TestAssistanceArtifactRecordsProviderModelAndPriceRevision(t *testing.T) {
	// One eligible button is pressed without a model, so offer two.
	nodes := []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}, {ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true}}
	a, e, _, _ := newAssistTestApp(t, true, nodes)

	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, _ llm.Request) (llm.Stream, error) {
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Back"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 2*time.Second, "assist to finish", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})

	raw, err := os.ReadFile(filepath.Join(e.view.EvidenceDir, "assistance.json"))
	if err != nil {
		t.Fatalf("read assistance.json: %v", err)
	}
	var artifact struct {
		Provider      string `json:"provider"`
		Model         string `json:"model"`
		PriceRevision string `json:"price_revision"`
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatalf("decode assistance.json: %v", err)
	}
	if artifact.Provider != "gemini" || artifact.Model != DiscoveryModel || artifact.PriceRevision != campaignPriceRevision {
		t.Fatalf("unexpected assistance.json metadata: %+v", artifact)
	}
}

func TestMultiProviderKeySetAndDoctorReporting(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAICOMPAT_API_KEY", "")

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"anthropic","key":"sk-ant-test-key-0123456789abcdef"}`); !r.OK {
		t.Fatalf("jarvis.key.set(anthropic) failed: %+v", r.Error)
	}
	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"openaicompat","endpoint":"https://llm.example.test/v1","key":"sk-oai-test-key-0123456789abcdef"}`); !r.OK {
		t.Fatalf("jarvis.key.set(openaicompat) failed: %+v", r.Error)
	}
	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"openaicompat","key":"sk-oai-test-key-0123456789abcdef"}`); r.OK {
		t.Fatal("a key with no host to bind it to was accepted")
	}
	diag := a.Doctor(t.Context())
	if diag.GeminiConfigured || diag.ProviderCredentials["gemini"] || diag.ProfileCredentialsReady {
		t.Fatalf("Gemini reported configured when only other keys are set: %+v", diag.ProviderCredentials)
	}
	if !slices.Contains(diag.ProvidersConfigured, "anthropic") || slices.Contains(diag.ProvidersConfigured, "gemini") {
		t.Fatalf("providers configured = %v", diag.ProvidersConfigured)
	}
	// The key answers for the host it was given for, and for no other.
	for endpoint, want := range map[string]bool{"https://llm.example.test/v1": true, "https://other.example.test/v1": false} {
		if err := a.SetModelProfile(ModelProfile{Planner: PlannerConfig{Provider: ProviderOpenAICompat, Model: "m", Endpoint: endpoint}}); err != nil {
			t.Fatal(err)
		}
		if got := a.Doctor(t.Context()).ProviderCredentials["openaicompat"]; got != want {
			t.Fatalf("openaicompat ready for %s = %v, want %v", endpoint, got, want)
		}
	}
}
