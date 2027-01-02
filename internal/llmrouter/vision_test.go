package llmrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// openAt opens the chat-completions adapter for provider against a test server.
// A hosted vendor is pointed at loopback here, which Credential would answer
// with no key, so the key is handed over directly.
func openAt(t *testing.T, provider, model, url, key string) llm.Provider {
	t.Helper()
	target, err := Target{Provider: provider, Model: model, Endpoint: url}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return newVisionAdapter(target, func() (credentials.Secret, error) {
		if key == "" {
			return credentials.Secret{}, nil
		}
		return credentials.NewSecret(key, "test"), nil
	})
}

// drain reads a stream to its end and returns the assembled response.
func drain(p llm.Provider, req llm.Request) (llm.Response, error) {
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		return llm.Response{}, err
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			return stream.Response()
		} else if err != nil {
			return llm.Response{}, err
		}
	}
}

func sse(t *testing.T, chunks ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func userText(text string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}}
}

func TestLoopbackRequestBypassesProxyAndSendsNoKey(t *testing.T) {
	// Point all proxy env vars at a guaranteed-unreachable address so any request
	// that honours proxy env vars fails immediately.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	var gotAuth string
	var gotThink any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotThink = payload["think"]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := openAt(t, Ollama, "qwen2.5-vl:7b", srv.URL, "")
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "qwen2.5-vl:7b",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "ping"}}}},
	})
	if err != nil {
		t.Fatalf("loopback request failed (proxy not bypassed?): %v", err)
	}
	defer stream.Close()

	var text strings.Builder
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			text.WriteString(ch.Text)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("stream.Response: %v", err)
	}
	if text.String() != "ok" || resp.Message.Text() != "ok" {
		t.Fatalf("got text=%q resp=%q, want ok", text.String(), resp.Message.Text())
	}
	if gotAuth != "" {
		t.Fatalf("keyless local request sent Authorization header %q, want empty", gotAuth)
	}
	if gotThink != false {
		t.Fatalf("ollama default think = %#v, want false", gotThink)
	}
}

func TestOpenAICompatVisionToolCallsAndStreaming(t *testing.T) {
	var captured map[string]any
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_abc\",\"type\":\"function\",\"function\":{\"name\":\"safe_recovery\",\"arguments\":\"{\\\"name\\\":\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Back\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-vendor-0123456789")

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:  "gpt-4.1",
		System: "system prompt",
		Messages: []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "inspect screen"},
				llm.ImageBlock{MediaType: "image/png", Data: []byte("fakepng")},
			},
		}},
		Tools: []llm.ToolSchema{{
			Name:        "safe_recovery",
			Description: "press Back",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
		}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var sawStart, sawDelta bool
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ch.Kind == llm.ChunkToolCallStart && ch.ToolName == "safe_recovery" {
			sawStart = true
		}
		if ch.Kind == llm.ChunkToolCallDelta {
			sawDelta = true
		}
	}
	if !sawStart || !sawDelta {
		t.Fatalf("expected tool call start and delta chunks, sawStart=%v sawDelta=%v", sawStart, sawDelta)
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("StopReason = %q, want tool_use", resp.StopReason)
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.OutputTokens != 30 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "safe_recovery" || string(calls[0].Arguments) != `{"name":"Back"}` {
		t.Fatalf("unexpected tool calls: %+v", calls)
	}
	if authHeader != "Bearer sk-vendor-0123456789" {
		t.Fatalf("unexpected Authorization header: %q", authHeader)
	}
	rawCaptured, _ := json.Marshal(captured)
	if !strings.Contains(string(rawCaptured), "data:image/png;base64,") {
		t.Fatalf("expected vision image data URL in payload: %s", rawCaptured)
	}
}

func TestOpenRouterReasoningHeadroomAndMandatoryFallback(t *testing.T) {
	var attempts atomic.Int32
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"Reasoning is mandatory for this model and cannot be excluded"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking...\"}},{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := openAt(t, OpenRouter, "deepseek/deepseek-r1", srv.URL, "sk-proxy-0123456789")

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:     "deepseek/deepseek-r1",
		MaxTokens: 2048,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("OpenRouter fallback failed: %v", err)
	}
	defer stream.Close()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (mandatory-reasoning fallback)", attempts.Load())
	}
	if maxTok, _ := payloads[1]["max_tokens"].(float64); int(maxTok) < 2048+reasoningHeadroom {
		t.Fatalf("fallback max_tokens = %v, want reasoning headroom >= %d", maxTok, 2048+reasoningHeadroom)
	}
	if resp.Message.Text() != "done" {
		t.Fatalf("resp text = %q, want done", resp.Message.Text())
	}
}

// A connection that closes early is a failure: acting on the half that arrived
// would run a tool call the model had not finished.
func TestTruncatedStreamIsAFailure(t *testing.T) {
	srv := sse(t, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"safe_recovery","arguments":"{\"name\":\"Back\"}"}}]}}]}`)
	if resp, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")}); err == nil {
		t.Fatalf("truncated stream accepted: %+v", resp)
	}
}

func TestStreamErrorChunkIsAFailure(t *testing.T) {
	srv := sse(t, `{"error":{"message":"overloaded"}}`, `[DONE]`)
	if _, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")}); err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err = %v", err)
	}
}

// Some local servers put every call at index 0, or give none at all.
func TestToolCallsWithReusedOrMissingIndex(t *testing.T) {
	for name, chunks := range map[string][]string{
		"reused": {
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"one","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"two","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`,
		},
		"missing": {
			`{"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"one","arguments":"{}"}},{"id":"b","function":{"name":"two","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := sse(t, append(chunks, "[DONE]")...)
			resp, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")})
			if err != nil {
				t.Fatal(err)
			}
			calls := resp.Message.ToolCalls()
			if len(calls) != 2 || calls[0].Name != "one" || calls[1].Name != "two" || string(calls[1].Arguments) != `{"x":1}` {
				t.Fatalf("calls = %+v", calls)
			}
		})
	}
}

// The screenshot a tool returned must reach the model, in a place this wire
// allows: after every tool message, never between them.
func TestToolResultImagesFollowAllToolMessages(t *testing.T) {
	result := func(id string) llm.ContentBlock {
		return llm.ToolResultBlock{ToolCallID: llm.CallID(id), Content: llm.Content{
			llm.TextBlock{Text: "screen " + id}, llm.ImageBlock{MediaType: "image/png", Data: []byte("png")},
		}}
	}
	msgs, err := encodeVisionMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{result("a"), result("b")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || msgs[0].Role != "tool" || msgs[1].Role != "tool" || msgs[2].Role != "user" {
		t.Fatalf("messages = %+v", msgs)
	}
	if raw, _ := json.Marshal(msgs[2]); strings.Count(string(raw), "data:image/png;base64,") != 2 {
		t.Fatalf("images lost: %s", raw)
	}
	if _, err := encodeVisionMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ImageBlock{MediaType: "image/bmp", Data: []byte("x")}}}); err == nil {
		t.Fatal("an image this wire cannot carry was accepted")
	}
}

func TestVisionPromptCacheKeySerialization(t *testing.T) {
	providers := []string{OpenAI, XAI, OpenRouter, OpenAICompat, Local, Ollama, LMStudio, VLLM}
	for _, prov := range providers {
		t.Run(prov, func(t *testing.T) {
			var captured map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := openAt(t, prov, "test-model", srv.URL, "")
			_, err := drain(adapter, llm.Request{
				Model:             "test-model",
				System:            "system instructions",
				Messages:          userText("hello"),
				PromptCacheKey:    "jarvis:discovery:v3:north:bank:drive:abcd",
				CachePrefixBlocks: 1,
			})
			if err != nil {
				t.Fatalf("drain: %v", err)
			}
			if got, _ := captured["prompt_cache_key"].(string); got != "jarvis:discovery:v3:north:bank:drive:abcd" {
				t.Fatalf("prompt_cache_key = %q, want %q", got, "jarvis:discovery:v3:north:bank:drive:abcd")
			}
			raw, _ := json.Marshal(captured)
			hasCacheControl := strings.Contains(string(raw), `"cache_control"`)
			if prov == OpenRouter && !hasCacheControl {
				t.Fatalf("openrouter expected cache_control breakpoints in payload: %s", raw)
			}
			if prov != OpenRouter && hasCacheControl {
				t.Fatalf("%s unexpectedly emitted cache_control in payload: %s", prov, raw)
			}
		})
	}
}

func TestOpenRouterCacheControlBreakpoints(t *testing.T) {
	t.Run("single_text_user_message", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&captured)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		adapter := openAt(t, OpenRouter, "anthropic/claude-sonnet-4", srv.URL, "sk-or-test-key")
		_, err := drain(adapter, llm.Request{
			Model:  "anthropic/claude-sonnet-4",
			System: "system instructions",
			Messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "first turn"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "reply"}}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "second turn"}}},
			},
			PromptCacheKey:    "cache-key-or",
			CachePrefixBlocks: 1,
		})
		if err != nil {
			t.Fatalf("drain: %v", err)
		}

		msgs, ok := captured["messages"].([]any)
		if !ok || len(msgs) != 4 {
			t.Fatalf("messages = %#v, want 4 messages", captured["messages"])
		}
		// System message should have ephemeral cache_control on its text part.
		sysMsg := msgs[0].(map[string]any)
		sysParts, ok := sysMsg["content"].([]any)
		if !ok || len(sysParts) != 1 {
			t.Fatalf("system content = %#v, want 1-part slice", sysMsg["content"])
		}
		sysCC, _ := sysParts[0].(map[string]any)["cache_control"].(map[string]any)
		if sysCC["type"] != "ephemeral" {
			t.Fatalf("system cache_control = %#v, want ephemeral", sysCC)
		}

		// First user message should have ephemeral cache_control on its leading block.
		u1Msg := msgs[1].(map[string]any)
		u1Parts, ok := u1Msg["content"].([]any)
		if !ok || len(u1Parts) != 1 {
			t.Fatalf("first user content = %#v, want 1-part slice", u1Msg["content"])
		}
		u1CC, _ := u1Parts[0].(map[string]any)["cache_control"].(map[string]any)
		if u1CC["type"] != "ephemeral" {
			t.Fatalf("first user cache_control = %#v, want ephemeral", u1CC)
		}

		// Second user message should remain a plain string without cache_control.
		u2Msg := msgs[3].(map[string]any)
		if s, ok := u2Msg["content"].(string); !ok || s != "second turn" {
			t.Fatalf("second user content = %#v, want plain string %q", u2Msg["content"], "second turn")
		}
	})

	t.Run("multi_block_user_message_prefix", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&captured)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		adapter := openAt(t, OpenRouter, "anthropic/claude-sonnet-4", srv.URL, "sk-or-test-key")
		_, err := drain(adapter, llm.Request{
			Model:  "anthropic/claude-sonnet-4",
			System: "system instructions",
			Messages: []llm.Message{{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "shared prefix 1"},
					llm.TextBlock{Text: "shared prefix 2"},
					llm.TextBlock{Text: "turn suffix"},
				},
			}},
			CachePrefixBlocks: 2,
		})
		if err != nil {
			t.Fatalf("drain: %v", err)
		}

		msgs := captured["messages"].([]any)
		u1Parts := msgs[1].(map[string]any)["content"].([]any)
		if len(u1Parts) != 3 {
			t.Fatalf("first user parts len = %d, want 3", len(u1Parts))
		}
		if _, has := u1Parts[0].(map[string]any)["cache_control"]; has {
			t.Fatalf("block 0 unexpectedly marked with cache_control")
		}
		if cc, _ := u1Parts[1].(map[string]any)["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
			t.Fatalf("block 1 cache_control = %#v, want ephemeral", cc)
		}
		if _, has := u1Parts[2].(map[string]any)["cache_control"]; has {
			t.Fatalf("block 2 unexpectedly marked with cache_control")
		}
	})
}

func TestVisionOneShotSuppressesCacheHints(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := openAt(t, OpenRouter, "anthropic/claude-sonnet-4", srv.URL, "sk-or-test-key")
	_, err := drain(adapter, llm.Request{
		Model:             "anthropic/claude-sonnet-4",
		System:            "system instructions",
		Messages:          userText("one-shot prompt"),
		PromptCacheKey:    "should-not-be-sent",
		CachePrefixBlocks: 1,
		OneShot:           true,
	})
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if _, exists := captured["prompt_cache_key"]; exists {
		t.Fatalf("OneShot request emitted prompt_cache_key: %#v", captured["prompt_cache_key"])
	}
	raw, _ := json.Marshal(captured)
	if strings.Contains(string(raw), `"cache_control"`) {
		t.Fatalf("OneShot request emitted cache_control: %s", raw)
	}
}

func TestVisionCacheHintsStickyFallbackOn400And422(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		status   int
		errBody  string
	}{
		{
			name:     "400_prompt_cache_key",
			provider: OpenAICompat,
			status:   http.StatusBadRequest,
			errBody:  `{"error":{"message":"Unknown parameter: 'prompt_cache_key'"}}`,
		},
		{
			name:     "422_prompt_cache_key",
			provider: VLLM,
			status:   http.StatusUnprocessableEntity,
			errBody:  `{"detail":[{"loc":["body","prompt_cache_key"],"msg":"Extra inputs are not permitted"}]}`,
		},
		{
			name:     "400_cache_control_openrouter",
			provider: OpenRouter,
			status:   http.StatusBadRequest,
			errBody:  `{"error":{"message":"Unsupported field cache_control in content block"}}`,
		},
		{
			name:     "422_cache_control_openrouter",
			provider: OpenRouter,
			status:   http.StatusUnprocessableEntity,
			errBody:  `{"detail":[{"loc":["body","messages",0,"content",0,"cache_control"],"msg":"Extra inputs are not permitted"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var payloads []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				payloads = append(payloads, string(raw))
				n := attempts.Add(1)
				if n == 1 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.errBody)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := openAt(t, tc.provider, "test-model", srv.URL, "")
			req := llm.Request{
				Model:             "test-model",
				System:            "system instructions",
				Messages:          userText("hello"),
				PromptCacheKey:    "cache-key-1",
				CachePrefixBlocks: 1,
			}

			// First call: attempt 1 sends cache hints and gets rejected; attempt 2 strips them and succeeds.
			resp, err := drain(adapter, req)
			if err != nil {
				t.Fatalf("first call failed: %v", err)
			}
			if resp.Message.Text() != "ok" {
				t.Fatalf("first call text = %q, want ok", resp.Message.Text())
			}
			if attempts.Load() != 2 {
				t.Fatalf("first call attempts = %d, want 2", attempts.Load())
			}
			if !strings.Contains(payloads[0], `"prompt_cache_key"`) {
				t.Fatalf("attempt 1 missing prompt_cache_key: %s", payloads[0])
			}
			if strings.Contains(payloads[1], `"prompt_cache_key"`) || strings.Contains(payloads[1], `"cache_control"`) {
				t.Fatalf("attempt 2 did not strip cache hints: %s", payloads[1])
			}

			// Second call on the same adapter: sticky fallback omits cache hints immediately (1 attempt).
			resp2, err := drain(adapter, req)
			if err != nil {
				t.Fatalf("second call failed: %v", err)
			}
			if resp2.Message.Text() != "ok" {
				t.Fatalf("second call text = %q, want ok", resp2.Message.Text())
			}
			if attempts.Load() != 3 {
				t.Fatalf("total attempts = %d, want 3 (sticky fallback should not retry)", attempts.Load())
			}
			if strings.Contains(payloads[2], `"prompt_cache_key"`) || strings.Contains(payloads[2], `"cache_control"`) {
				t.Fatalf("subsequent call still emitted cache hints: %s", payloads[2])
			}
		})
	}
}

func TestVisionUnrelated400DoesNotDisableCacheHints(t *testing.T) {
	var attempts atomic.Int32
	var payloads []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		payloads = append(payloads, string(raw))
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"invalid temperature value"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := openAt(t, OpenRouter, "test-model", srv.URL, "sk-or-test-key")
	req := llm.Request{
		Model:             "test-model",
		System:            "system instructions",
		Messages:          userText("hello"),
		PromptCacheKey:    "cache-key-keep",
		CachePrefixBlocks: 1,
	}

	if _, err := drain(adapter, req); err == nil {
		t.Fatal("expected unrelated 400 error to fail without retry")
	}
	if attempts.Load() != 1 {
		t.Fatalf("unrelated 400 attempts = %d, want 1", attempts.Load())
	}

	// Subsequent call must still include both prompt_cache_key and cache_control.
	if _, err := drain(adapter, req); err != nil {
		t.Fatalf("second call failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("total attempts = %d, want 2", attempts.Load())
	}
	if !strings.Contains(payloads[1], `"prompt_cache_key"`) || !strings.Contains(payloads[1], `"cache_control"`) {
		t.Fatalf("unrelated 400 disabled cache hints: %s", payloads[1])
	}
}

func TestVisionCacheHintsFallbackRetriesAtMostOnce(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"error":{"message":"prompt_cache_key rejected"}}`)
	}))
	defer srv.Close()

	adapter := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-test-key")
	_, err := drain(adapter, llm.Request{
		Model:          "gpt-4.1",
		Messages:       userText("hello"),
		PromptCacheKey: "cache-key-1",
	})
	if err == nil {
		t.Fatal("expected error when both initial and fallback attempts fail")
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (at most one retry per Stream call)", attempts.Load())
	}
}

func TestVisionCacheHintsFallbackRefundsBudgetReservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		status   int
		errBody  string
	}{
		{
			name:     "openai_400_refund",
			provider: OpenAI,
			model:    "gpt-4.1",
			status:   http.StatusBadRequest,
			errBody:  `{"error":{"message":"Unknown parameter: prompt_cache_key"}}`,
		},
		{
			name:     "openrouter_422_refund",
			provider: OpenRouter,
			model:    "anthropic/claude-sonnet-4",
			status:   http.StatusUnprocessableEntity,
			errBody:  `{"error":{"message":"Unsupported field cache_control"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) == 1 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.errBody)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			ledger := testLedger(t)
			target, err := Target{Provider: tc.provider, Model: tc.model, Endpoint: srv.URL}.Normalize()
			if err != nil {
				t.Fatalf("Normalize: %v", err)
			}
			inner := newVisionAdapter(target, func() (credentials.Secret, error) {
				return credentials.NewSecret("sk-test-key-0123456789", "test"), nil
			})
			prices := PriceOf(target).Prices
			priced := &pricedProvider{inner: inner, prices: prices}
			metered := &budget.Provider{
				Inner:       priced,
				Ledger:      ledger,
				PricePolicy: budget.FixedPricePolicy(prices),
			}

			resp, err := drain(metered, llm.Request{
				Model:             tc.model,
				System:            "system instructions",
				Messages:          userText("hello"),
				PromptCacheKey:    "cache-key-budget",
				CachePrefixBlocks: 1,
			})
			if err != nil {
				t.Fatalf("drain: %v", err)
			}
			if resp.Message.Text() != "ok" {
				t.Fatalf("resp text = %q, want ok", resp.Message.Text())
			}
			if attempts.Load() != 2 {
				t.Fatalf("attempts = %d, want 2", attempts.Load())
			}

			snap, err := ledger.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("ledger.Snapshot: %v", err)
			}
			if snap.RefusedAttempts != 1 {
				t.Fatalf("RefusedAttempts = %d, want 1 (rejected 400/422 should be refunded)", snap.RefusedAttempts)
			}
			if snap.Settled != 1 {
				t.Fatalf("Settled = %d, want 1", snap.Settled)
			}
			if snap.RetainedAttempts != 0 || snap.RetainedNanoUSD != 0 {
				t.Fatalf("RetainedAttempts=%d RetainedNanoUSD=%d, want 0 (no leaked reservation)", snap.RetainedAttempts, snap.RetainedNanoUSD)
			}
			if len(snap.InFlight) != 0 {
				t.Fatalf("InFlight = %+v, want empty", snap.InFlight)
			}
		})
	}
}
