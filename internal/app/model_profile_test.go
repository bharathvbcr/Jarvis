package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestDefaultModelProfile(t *testing.T) {
	root := t.TempDir()
	prof, err := LoadModelProfile(root)
	if err != nil {
		t.Fatalf("LoadModelProfile: %v", err)
	}
	if prof.Planner.Provider != ProviderGemini || prof.Planner.Model != DiscoveryModel {
		t.Fatalf("default planner = %s:%s, want %s:%s", prof.Planner.Provider, prof.Planner.Model, ProviderGemini, DiscoveryModel)
	}
	backends := prof.Decider.EffectiveBackends()
	if len(backends) != 1 {
		t.Fatalf("default decider backends = %d, want 1", len(backends))
	}
	b := backends[0]
	if b.Kind != DeciderKindLLM || b.Provider != ProviderGemini || b.Model != DiscoveryModel {
		t.Fatalf("default decider[0] = %+v, want llm gemini:%s", b, DiscoveryModel)
	}
	refs := prof.ReferencedProviders()
	if len(refs) != 1 || refs[0] != ProviderGemini {
		t.Fatalf("ReferencedProviders = %v, want [gemini]", refs)
	}
}

func TestSaveAndLoadModelProfileWithShorthand(t *testing.T) {
	root := t.TempDir()
	in := ModelProfile{
		Planner: PlannerConfig{
			Provider:    "anthropic:claude-opus-5-6",
			DailyCapUSD: 10,
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "local-qwen",
					Kind:     DeciderKindLLM,
					Provider: "local:qwen2.5-vl",
					Endpoint: "http://127.0.0.1:11434/v1",
				},
			},
			Shadow: &DeciderBackendConfig{
				Name:        "openrouter-shadow",
				Kind:        DeciderKindJev,
				Provider:    ProviderOpenRouter,
				Model:       "google/gemini-2.5-flash",
				Endpoint:    "https://openrouter.ai/api/v1",
				DailyCapUSD: 1.50,
			},
		},
	}
	if _, err := SaveModelProfile(root, in); err != nil {
		t.Fatalf("SaveModelProfile: %v", err)
	}
	got, err := LoadModelProfile(root)
	if err != nil {
		t.Fatalf("LoadModelProfile: %v", err)
	}
	if got.Planner.Provider != ProviderAnthropic || got.Planner.Model != "claude-opus-5-6" {
		t.Fatalf("planner = %s:%s, want anthropic:claude-opus-5-6", got.Planner.Provider, got.Planner.Model)
	}
	if got.Decider.Backends[0].Provider != ProviderLocal || got.Decider.Backends[0].Model != "qwen2.5-vl" {
		t.Fatalf("decider[0] = %+v, want local:qwen2.5-vl", got.Decider.Backends[0])
	}
	if got.Decider.Shadow == nil || got.Decider.Shadow.Provider != ProviderOpenRouter || got.Decider.Shadow.Wire != DeciderWireSystemOne {
		t.Fatalf("shadow = %+v, want openrouter systemone", got.Decider.Shadow)
	}
	refs := got.ReferencedProviders()
	wantRefs := []string{ProviderAnthropic, ProviderLocal, ProviderOpenRouter}
	if strings.Join(refs, ",") != strings.Join(wantRefs, ",") {
		t.Fatalf("ReferencedProviders = %v, want %v", refs, wantRefs)
	}
	sum := got.Summary()
	if sum.PlannerProvider != ProviderAnthropic || len(sum.DeciderBackends) != 1 || sum.DeciderBackends[0] != "local:qwen2.5-vl" || sum.ShadowBackend != "openrouter:google/gemini-2.5-flash" {
		t.Fatalf("Summary = %+v", sum)
	}
}

func TestCrossProviderResumeFailsClosed(t *testing.T) {
	// Session with provider reasoning block from anthropic.
	withReasoning := session.NewLog()
	if _, err := withReasoning.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "internal chain of thought", Signature: "sig-abc"},
				llm.TextBlock{Text: "done"},
			},
			Provenance: &llm.AssistantProvenance{Provider: ProviderAnthropic, Model: "claude-opus-5-6"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-provider resume must fail closed.
	if err := checkCrossProviderResume(withReasoning, ProviderGemini); err == nil {
		t.Fatal("checkCrossProviderResume(anthropic -> gemini) = nil, want fail-closed error")
	} else if !strings.Contains(err.Error(), "non-portable") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Same-provider resume must succeed.
	if err := checkCrossProviderResume(withReasoning, ProviderAnthropic); err != nil {
		t.Fatalf("checkCrossProviderResume(anthropic -> anthropic) = %v, want nil", err)
	}

	// Session without reasoning/replay blocks is portable.
	portable := session.NewLog()
	if _, err := portable.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: "plain answer"}},
			Provenance: &llm.AssistantProvenance{Provider: ProviderAnthropic, Model: "claude-opus-5-6"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkCrossProviderResume(portable, ProviderGemini); err != nil {
		t.Fatalf("checkCrossProviderResume(portable) = %v, want nil", err)
	}
}

func TestKeySetMultiProviderAndDoctor(t *testing.T) {
	// Ensure ambient env keys do not pollute this test.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	prof := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderAnthropic,
			Model:    "claude-opus-5-6",
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "openrouter-primary",
					Kind:     DeciderKindJev,
					Provider: ProviderOpenRouter,
					Model:    "google/gemini-2.5-flash",
					Endpoint: "https://openrouter.ai/api/v1",
				},
			},
		},
	}
	a, err := New(context.Background(), Config{Root: t.TempDir(), ModelProfile: &prof})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	// Before setting keys, Doctor should report both missing.
	docBefore := a.Doctor(context.Background())
	if docBefore.ProfileCredentialsReady {
		t.Fatalf("ProfileCredentialsReady = true before key.set, want false")
	}
	if len(docBefore.ProviderCredentials) != 2 {
		t.Fatalf("ProviderCredentials len = %d, want 2: %+v", len(docBefore.ProviderCredentials), docBefore.ProviderCredentials)
	}

	// Set anthropic and openrouter keys via jarvis.key.set over serve.
	callKeySet := func(params map[string]string) serve.Response {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		input, send := io.Pipe()
		output, receive := io.Pipe()
		defer input.Close()
		defer send.Close()
		defer output.Close()
		defer receive.Close()
		server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
		go func() { _ = server.Serve(ctx, input) }()
		replies := make(chan serve.Response, 2)
		go func() {
			dec := json.NewDecoder(output)
			for {
				var r serve.Response
				if dec.Decode(&r) != nil {
					return
				}
				replies <- r
			}
		}()
		rawParams, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			enc := json.NewEncoder(send)
			for _, req := range []serve.Request{
				{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"model-profile-test"}`)},
				{ID: "key", Op: "jarvis.key.set", Params: rawParams},
			} {
				if enc.Encode(req) != nil {
					return
				}
			}
		}()
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case resp := <-replies:
				if resp.ID == "hello" {
					continue
				}
				return resp
			case <-timer.C:
				t.Fatal("jarvis.key.set timed out")
			}
		}
	}

	respA := callKeySet(map[string]string{"provider": "anthropic", "key": "sk-ant-test-0123456789"})
	if !respA.OK || !strings.Contains(string(respA.Result), `"provider":"anthropic"`) {
		t.Fatalf("key.set anthropic = %+v", respA)
	}
	respOR := callKeySet(map[string]string{"provider": "openrouter", "key": "sk-or-test-0123456789"})
	if !respOR.OK || !strings.Contains(string(respOR.Result), `"provider":"openrouter"`) {
		t.Fatalf("key.set openrouter = %+v", respOR)
	}

	// Unknown provider must fail.
	respBad := callKeySet(map[string]string{"provider": "bogus", "key": "sk-bogus"})
	if respBad.OK {
		t.Fatalf("key.set bogus = %+v, want error", respBad)
	}

	// After setting both keys, Doctor should report all profile credentials ready.
	docAfter := a.Doctor(context.Background())
	if !docAfter.ProfileCredentialsReady {
		t.Fatalf("ProfileCredentialsReady = false after key.set, creds = %+v", docAfter.ProviderCredentials)
	}
	seenCheck := map[string]bool{}
	for _, c := range docAfter.Checks {
		if c.ID == "anthropic_credential" || c.ID == "openrouter_credential" {
			seenCheck[c.ID] = c.Status == "pass"
		}
	}
	if !seenCheck["anthropic_credential"] || !seenCheck["openrouter_credential"] {
		t.Fatalf("doctor checks missing ok for anthropic/openrouter: %+v", docAfter.Checks)
	}
}

func TestIndependentPlannerAndDeciderResolution(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	prof := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderAnthropic,
			Model:    "claude-opus-5-6",
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "local-qwen",
					Kind:     DeciderKindLLM,
					Provider: ProviderLocal,
					Model:    "qwen2.5-vl",
					Endpoint: "http://127.0.0.1:11434/v1",
				},
			},
		},
	}
	a, err := New(context.Background(), Config{Root: t.TempDir(), ModelProfile: &prof})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	// Decider is local (no key required), so the decider must be ready
	// even though planner's Anthropic key is not configured.
	if ok, reason := a.deciderReady(AssistOptions{}); !ok {
		t.Fatalf("deciderReady() = false (%s) for local decider, want true", reason)
	}
	opened, err := a.openDecideRouter(context.Background(), a.ModelProfile().Decider, decideRouterOptions{ToolMode: true})
	if err != nil {
		t.Fatalf("openDecideRouter: %v", err)
	}
	primaries := opened.Router.PrimaryBackends()
	if len(primaries) != 1 {
		t.Fatalf("assist router backends = %+v, want 1", primaries)
	}
	meta, ok := primaries[0].(decideBackendMeta)
	if !ok || meta.Provider() != ProviderLocal || meta.Model() != "qwen2.5-vl" {
		t.Fatalf("assist router backend = %+v, want local:qwen2.5-vl", primaries[0])
	}
	// Planner profile remains independently anthropic:claude-opus-5-6.
	gotProf := a.ModelProfile()
	if gotProf.Planner.Provider != ProviderAnthropic || gotProf.Planner.Model != "claude-opus-5-6" {
		t.Fatalf("planner = %s:%s, want anthropic:claude-opus-5-6", gotProf.Planner.Provider, gotProf.Planner.Model)
	}

	// Ensure os.Stat check didn't unexpectedly create profile file unless saved.
	if _, err := os.Stat(modelProfilePath(a.cfg.Root)); !os.IsNotExist(err) {
		t.Fatalf("unexpected model-profile.json created: %v", err)
	}
}
