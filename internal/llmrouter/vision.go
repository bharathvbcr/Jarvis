package llmrouter

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// visionAdapter speaks OpenAI Chat Completions with image input. Manvi's
// transport supplies the retries, the admission gate, the proxy-free loopback
// client and the refusal of cross-origin redirects.
type visionAdapter struct {
	target                Target
	client                *transport.Client
	cacheHintsUnsupported atomic.Bool
}

const (
	visionDefaultMaxTokens = 4096
	// Reasoning counts against max_tokens, so a request that turns it on needs
	// room for the answer as well.
	reasoningHeadroom = 4096
	maxToolCalls      = 128
)

func newVisionAdapter(t Target, resolve func() (credentials.Secret, error)) *visionAdapter {
	if t.ContextWindow <= 0 {
		t.ContextWindow = defaultContextWindow
	}
	if t.MaxOutputTokens <= 0 {
		t.MaxOutputTokens = min(defaultMaxOutputTokens, t.ContextWindow)
	}
	client := transport.New(t.Provider, t.Endpoint, func() (http.Header, error) {
		h := http.Header{}
		h.Set("Accept", "text/event-stream")
		if t.Provider == OpenRouter {
			h.Set("X-Title", "Jarvis")
		}
		secret, err := resolve()
		if err != nil {
			return nil, err
		}
		key, err := secret.Reveal()
		if err != nil {
			return nil, err
		}
		if key != "" {
			h.Set("Authorization", "Bearer "+key)
		}
		return h, nil
	})
	// Repeating a prompt a local server is still working through only makes it
	// slower.
	client.NoRetryHeaderTimeout = IsLoopbackEndpoint(t.Endpoint)
	client.RequestIDHeader = "x-request-id"
	return &visionAdapter{target: t, client: client}
}

func (a *visionAdapter) Name() string               { return a.target.Provider }
func (a *visionAdapter) AttemptGateSupported() bool { return true }

// ReplayableOn is false: this wire has nowhere to put earlier reasoning.
func (a *visionAdapter) ReplayableOn(string, string) bool { return false }

func (a *visionAdapter) RejectionUnbilled(status int) bool {
	return RejectionUnbilled(a.target.Provider, status)
}

// RejectionUnbilled answers only for vendors that document these statuses as a
// refusal before the model ran. Any other server keeps the reservation.
func RejectionUnbilled(provider string, status int) bool {
	switch provider {
	case OpenAI, OpenRouter, XAI:
	default:
		return false
	}
	switch status {
	case 400, 401, 402, 403, 404, 413, 422, 429:
		return true
	}
	return false
}

func (a *visionAdapter) Capability(model string) (llm.Capability, bool) {
	if model != a.target.Model {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider: a.target.Provider, Model: model,
		ContextWindow: a.target.ContextWindow, MaxOutputTokens: a.target.MaxOutputTokens,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true, SupportsReasoning: true,
		EffortLevels: []string{"low", "medium", "high"},
	}, true
}

// AppliedMaxTokens is the most output any attempt of req may ask for, including
// the OpenRouter retry that turns reasoning on.
func (a *visionAdapter) AppliedMaxTokens(req llm.Request) int {
	n := a.outputTokens(req)
	if a.target.Provider == OpenRouter {
		n += reasoningHeadroom
	}
	return n
}

func (a *visionAdapter) outputTokens(req llm.Request) int {
	n := req.MaxTokens
	if n <= 0 {
		n = visionDefaultMaxTokens
	}
	return min(n, a.target.MaxOutputTokens)
}

type visionRequest struct {
	Model               string          `json:"model"`
	Messages            []visionMessage `json:"messages"`
	Tools               []visionTool    `json:"tools,omitempty"`
	ToolChoice          string          `json:"tool_choice,omitempty"`
	Stream              bool            `json:"stream"`
	StreamOptions       map[string]bool `json:"stream_options"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                []string        `json:"stop,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	Reasoning           map[string]any  `json:"reasoning,omitempty"`
	Think               *bool           `json:"think,omitempty"`
	PromptCacheKey      string          `json:"prompt_cache_key,omitempty"`
}

type visionMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content"`
	ToolCalls  []visionCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type visionCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type visionTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func (a *visionAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if capability, ok := a.Capability(req.Model); !ok {
		return nil, fmt.Errorf("%s: this adapter was opened for model %q, not %q", a.target.Provider, a.target.Model, req.Model)
	} else if req.Effort != "" && !capability.SupportsReasoning {
		return nil, fmt.Errorf("%s: reasoning effort is not supported", a.target.Provider)
	}
	body, usedCacheHints, err := a.encode(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", a.target.Provider, err)
	}
	resp, err := a.client.Post(ctx, "/chat/completions", body)
	if err != nil && usedCacheHints && cacheHintsRejected(err) {
		// Strict OpenAI-compatible servers may reject unknown cache fields with
		// HTTP 400 or 422. Disable cache hints for this adapter and retry once.
		a.cacheHintsUnsupported.Store(true)
		body, _, err = a.encode(req)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.target.Provider, err)
		}
		resp, err = a.client.Post(ctx, "/chat/completions", body)
	}
	if err != nil && a.target.Provider == OpenRouter && req.Effort == "" && reasoningMandatory(err) {
		// Some OpenRouter models cannot run without reasoning. Ask again with
		// the least of it and room for the answer.
		body.Reasoning = map[string]any{"effort": "low"}
		body.MaxTokens = a.AppliedMaxTokens(req)
		resp, err = a.client.Post(ctx, "/chat/completions", body)
	}
	if err != nil {
		return nil, err
	}
	idle := transport.DefaultHostedStallTimeout
	if IsLoopbackEndpoint(a.target.Endpoint) {
		idle = transport.DefaultFirstTokenTimeout
	}
	applied := max(body.MaxTokens, body.MaxCompletionTokens)
	return &visionStream{
		ctx: ctx, name: a.target.Provider, model: req.Model, applied: applied,
		sse:      transport.NewSSEWithLimits(resp.Body, "[DONE]", transport.FirstTokenBudget(idle), idle, nil).WithContext(ctx),
		idPrefix: req.CallIDPrefix + randomID(),
	}, nil
}

func randomID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

func reasoningMandatory(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) || te.Status != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(te.Body), "reasoning")
}

func cacheHintsRejected(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.Status != http.StatusBadRequest && te.Status != http.StatusUnprocessableEntity {
		return false
	}
	body := strings.ToLower(te.Body)
	return strings.Contains(body, "prompt_cache_key") || strings.Contains(body, "cache_control")
}

func ephemeralCacheControl() map[string]any {
	return map[string]any{"type": "ephemeral"}
}

// applyOpenRouterCacheControl attaches ephemeral cache_control breakpoints to
// the system message and the leading prefix block of the first user message.
func applyOpenRouterCacheControl(messages []visionMessage, prefixBlocks int) bool {
	if prefixBlocks <= 0 {
		return false
	}
	attached := false
	markedSystem := false
	markedUser := false
	for i := range messages {
		if !markedSystem && messages[i].Role == "system" {
			switch content := messages[i].Content.(type) {
			case string:
				if strings.TrimSpace(content) != "" {
					part := textPart(content)
					part["cache_control"] = ephemeralCacheControl()
					messages[i].Content = []map[string]any{part}
					attached = true
					markedSystem = true
				}
			case []map[string]any:
				if len(content) > 0 {
					content[len(content)-1]["cache_control"] = ephemeralCacheControl()
					attached = true
					markedSystem = true
				}
			}
			continue
		}
		if !markedUser && messages[i].Role == "user" {
			switch content := messages[i].Content.(type) {
			case string:
				if content != "" {
					part := textPart(content)
					part["cache_control"] = ephemeralCacheControl()
					messages[i].Content = []map[string]any{part}
					attached = true
					markedUser = true
				}
			case []map[string]any:
				if len(content) > 0 {
					idx := min(prefixBlocks, len(content)) - 1
					content[idx]["cache_control"] = ephemeralCacheControl()
					attached = true
					markedUser = true
				}
			}
		}
		if markedSystem && markedUser {
			break
		}
	}
	return attached
}

func (a *visionAdapter) encode(req llm.Request) (*visionRequest, bool, error) {
	out := &visionRequest{
		Model: req.Model, Stream: true, StreamOptions: map[string]bool{"include_usage": true},
		Temperature: req.Temperature, TopP: req.TopP, Stop: req.Stop,
	}
	n := a.outputTokens(req)
	switch a.target.Provider {
	case OpenAI:
		// OpenAI's reasoning models refuse max_tokens, and the older ones accept
		// the newer name.
		out.MaxCompletionTokens = n
		out.ReasoningEffort = req.Effort
	case OpenRouter:
		out.MaxTokens = n
		out.Reasoning = map[string]any{"exclude": true}
		if req.Effort != "" {
			out.MaxTokens = n + reasoningHeadroom
			out.Reasoning = map[string]any{"effort": req.Effort}
		}
	case Ollama:
		out.MaxTokens = n
		think := req.Effort != ""
		out.Think = &think
	default:
		out.MaxTokens = n
		out.ReasoningEffort = req.Effort
	}
	if strings.TrimSpace(req.System) != "" {
		out.Messages = append(out.Messages, visionMessage{Role: "system", Content: req.System})
	}
	for i, m := range req.Messages {
		msgs, err := encodeVisionMessage(m)
		if err != nil {
			return nil, false, fmt.Errorf("message %d: %w", i, err)
		}
		out.Messages = append(out.Messages, msgs...)
	}
	usedCacheHints := false
	if !req.OneShot && !a.cacheHintsUnsupported.Load() {
		if key := strings.TrimSpace(req.PromptCacheKey); key != "" {
			out.PromptCacheKey = key
			usedCacheHints = true
		}
		if a.target.Provider == OpenRouter && req.CachePrefixBlocks > 0 {
			if applyOpenRouterCacheControl(out.Messages, req.CachePrefixBlocks) {
				usedCacheHints = true
			}
		}
	}
	for _, t := range req.Tools {
		var tool visionTool
		tool.Type = "function"
		tool.Function.Name, tool.Function.Description = t.Name, t.Description
		tool.Function.Parameters = t.InputSchema
		if len(bytes.TrimSpace(t.InputSchema)) == 0 {
			tool.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		} else if !json.Valid(t.InputSchema) {
			return nil, false, fmt.Errorf("tool %q has an invalid input schema", t.Name)
		}
		out.Tools = append(out.Tools, tool)
	}
	if req.NoToolCalls && len(out.Tools) > 0 {
		out.ToolChoice = "none"
	}
	return out, usedCacheHints, nil
}

func textPart(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

func imagePart(b llm.ImageBlock) (map[string]any, error) {
	switch b.MediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return nil, fmt.Errorf("unsupported image type %q", b.MediaType)
	}
	if len(b.Data) == 0 {
		return nil, errors.New("image has no data")
	}
	url := "data:" + b.MediaType + ";base64," + base64.StdEncoding.EncodeToString(b.Data)
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}, nil
}

// encodeVisionMessage converts one message. A block the wire cannot carry is an
// error, never dropped: a model that was not shown the screen would still answer.
func encodeVisionMessage(m llm.Message) ([]visionMessage, error) {
	switch m.Role {
	case llm.RoleSystem:
		return []visionMessage{{Role: "system", Content: m.Text()}}, nil
	case llm.RoleAssistant:
		out := visionMessage{Role: "assistant"}
		var text strings.Builder
		for _, block := range m.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				text.WriteString(b.Text)
			case llm.ToolCallBlock:
				call := visionCall{ID: string(b.ID), Type: "function"}
				call.Function.Name, call.Function.Arguments = b.Name, string(b.Arguments)
				if strings.TrimSpace(call.Function.Arguments) == "" {
					call.Function.Arguments = "{}"
				}
				out.ToolCalls = append(out.ToolCalls, call)
			default:
				return nil, fmt.Errorf("%s blocks cannot be sent on this wire", block.Kind())
			}
		}
		if text.Len() > 0 || len(out.ToolCalls) == 0 {
			out.Content = text.String()
		}
		return []visionMessage{out}, nil
	case llm.RoleUser:
		var results []visionMessage
		var parts []map[string]any
		for _, block := range m.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				parts = append(parts, textPart(b.Text))
			case llm.ImageBlock:
				p, err := imagePart(b)
				if err != nil {
					return nil, err
				}
				parts = append(parts, p)
			case llm.ToolResultBlock:
				var text strings.Builder
				for _, inner := range b.Content {
					switch ib := inner.(type) {
					case llm.TextBlock:
						text.WriteString(ib.Text)
					case llm.ImageBlock:
						// A tool message holds text only, and every tool message
						// must directly follow the calls it answers, so images go
						// in one user message after all of them.
						p, err := imagePart(ib)
						if err != nil {
							return nil, err
						}
						parts = append(parts, textPart("Image returned by tool call "+string(b.ToolCallID)+":"), p)
					default:
						return nil, fmt.Errorf("%s blocks cannot be sent in a tool result", inner.Kind())
					}
				}
				content := text.String()
				if b.IsError {
					content = transport.FormatToolError(content)
				}
				results = append(results, visionMessage{Role: "tool", ToolCallID: string(b.ToolCallID), Content: content})
			default:
				return nil, fmt.Errorf("%s blocks cannot be sent on this wire", block.Kind())
			}
		}
		if len(parts) == 1 && parts[0]["type"] == "text" {
			results = append(results, visionMessage{Role: "user", Content: parts[0]["text"]})
		} else if len(parts) > 0 {
			results = append(results, visionMessage{Role: "user", Content: parts})
		}
		return results, nil
	default:
		return nil, fmt.Errorf("unsupported role %q", m.Role)
	}
}

type visionStream struct {
	ctx      context.Context
	sse      *transport.SSE
	name     string
	model    string
	idPrefix string
	applied  int

	pending   []llm.Chunk
	text      strings.Builder
	reasoning strings.Builder
	calls     []*visionCallState
	size      int
	stop      llm.StopReason
	finished  bool
	usage     llm.Usage
	done      bool
	failure   error
}

type visionCallState struct {
	index   int
	id      string
	name    string
	args    strings.Builder
	started bool
}

type visionToolDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type visionChunk struct {
	Choices []struct {
		Delta struct {
			Content          string            `json:"content"`
			Reasoning        string            `json:"reasoning"`
			ReasoningContent string            `json:"reasoning_content"`
			ToolCalls        []visionToolDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (s *visionStream) Next() (llm.Chunk, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			s.failure = err
			return llm.Chunk{}, err
		}
		if len(s.pending) > 0 {
			c := s.pending[0]
			s.pending = s.pending[1:]
			return c, nil
		}
		if s.failure != nil {
			return llm.Chunk{}, s.failure
		}
		if s.done {
			return llm.Chunk{}, io.EOF
		}
		event, err := s.sse.Next()
		if errors.Is(err, io.EOF) {
			// A connection that simply closed is not a finished answer; settling
			// it would run whatever tool call happened to have arrived.
			if !s.finished && !s.sse.Terminated() {
				s.failure = transport.TruncatedStream(s.name, "finish_reason or [DONE]")
				return llm.Chunk{}, s.failure
			}
			s.done = true
			return llm.Chunk{}, io.EOF
		}
		if err != nil {
			s.failure = err
			return llm.Chunk{}, err
		}
		s.apply(event.Data)
	}
}

func (s *visionStream) apply(data []byte) {
	var c visionChunk
	if err := json.Unmarshal(data, &c); err != nil {
		s.failure = fmt.Errorf("%s: undecodable stream chunk", s.name)
		return
	}
	if raw := bytes.TrimSpace(c.Error); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		message := string(raw)
		var object struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &object) == nil && object.Message != "" {
			message = object.Message
		} else {
			_ = json.Unmarshal(raw, &message)
		}
		s.failure = transport.StreamFailure(s.name, llm.TruncateForMessage(message), 0, false)
		return
	}
	if c.Usage != nil {
		s.usage.InputTokens, s.usage.OutputTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
		if d := c.Usage.PromptTokensDetails; d != nil {
			s.usage.CacheReadTokens = d.CachedTokens
		}
		if d := c.Usage.CompletionTokensDetails; d != nil {
			s.usage.ReasoningTokens = d.ReasoningTokens
		}
	}
	for _, choice := range c.Choices {
		if choice.FinishReason != "" {
			s.stop, s.finished = visionStop(choice.FinishReason), true
		}
		d := choice.Delta
		if d.ReasoningContent != "" {
			d.Reasoning = d.ReasoningContent
		}
		if d.Reasoning != "" {
			s.reasoning.WriteString(d.Reasoning)
			s.size += len(d.Reasoning)
			s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: 0, Text: d.Reasoning})
		}
		if d.Content != "" {
			s.text.WriteString(d.Content)
			s.size += len(d.Content)
			s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkText, BlockIndex: 1, Text: d.Content})
		}
		for _, t := range d.ToolCalls {
			s.applyCall(t)
		}
	}
	if s.failure == nil && s.size > transport.MaxDecodedResponseBytes {
		s.failure = fmt.Errorf("%s: the response exceeded the %d-byte decode limit", s.name, transport.MaxDecodedResponseBytes)
	}
}

// callFor finds the call a fragment belongs to. Servers differ: some omit the
// index, and some reuse index 0 for a second call with a new id.
func (s *visionStream) callFor(t visionToolDelta) *visionCallState {
	var last *visionCallState
	if t.Index == nil {
		if n := len(s.calls); n > 0 {
			last = s.calls[n-1]
		}
	} else {
		for i := len(s.calls) - 1; i >= 0; i-- {
			if s.calls[i].index == *t.Index {
				last = s.calls[i]
				break
			}
		}
	}
	if last != nil && (t.ID == "" || last.id == "" || t.ID == last.id) {
		return last
	}
	if len(s.calls) >= maxToolCalls {
		return nil
	}
	call := &visionCallState{index: len(s.calls)}
	if t.Index != nil {
		call.index = *t.Index
	}
	s.calls = append(s.calls, call)
	return call
}

func (s *visionStream) applyCall(t visionToolDelta) {
	call := s.callFor(t)
	if call == nil {
		s.failure = fmt.Errorf("%s: the response made more than %d tool calls", s.name, maxToolCalls)
		return
	}
	block := 2
	for i, c := range s.calls {
		if c == call {
			block += i
		}
	}
	if call.id == "" {
		call.id = t.ID
	}
	if name := t.Function.Name; name != "" && name != call.name {
		if call.args.Len() > 0 && call.name != "" {
			s.failure = fmt.Errorf("%s: a tool call changed its name after its arguments began", s.name)
			return
		}
		call.name += name
	}
	args := string(t.Function.Arguments)
	if bytes.Equal(bytes.TrimSpace(t.Function.Arguments), []byte("null")) {
		args = ""
	} else if strings.HasPrefix(args, `"`) {
		// Normally a JSON string; some local servers send the object itself.
		if json.Unmarshal(t.Function.Arguments, &args) != nil {
			s.failure = fmt.Errorf("%s: undecodable tool arguments", s.name)
			return
		}
	}
	s.size += len(t.ID) + len(t.Function.Name) + len(args)
	call.args.WriteString(args)
	if call.name == "" {
		return
	}
	if !call.started {
		if call.id == "" {
			call.id = fmt.Sprintf("%s_%d", s.idPrefix, block-2)
		}
		call.started = true
		s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkToolCallStart, BlockIndex: block, ToolCallID: llm.CallID(call.id), ToolName: call.name})
	}
	if args != "" {
		s.pending = append(s.pending, llm.Chunk{Kind: llm.ChunkToolCallDelta, BlockIndex: block, ToolCallID: llm.CallID(call.id), ToolName: call.name, ArgumentsRaw: args})
	}
}

func (s *visionStream) Response() (llm.Response, error) {
	if s.failure != nil {
		return llm.Response{}, s.failure
	}
	if !s.done {
		return llm.Response{}, fmt.Errorf("%s: Response called before the stream was exhausted", s.name)
	}
	stop := s.stop
	if stop == "" {
		stop = llm.StopOther
	}
	settleAs := stop
	if llm.HitOutputCap(stop, s.usage.OutputTokens, s.applied) {
		settleAs = llm.StopMaxTokens
	}
	msg := llm.Message{Role: llm.RoleAssistant, Provenance: &llm.AssistantProvenance{Provider: s.name, Model: s.model}}
	if s.reasoning.Len() > 0 {
		msg.Content = append(msg.Content, llm.ReasoningBlock{Text: s.reasoning.String()})
	}
	if s.text.Len() > 0 {
		msg.Content = append(msg.Content, llm.TextBlock{Text: s.text.String()})
	}
	ids := make([]llm.CallID, len(s.calls))
	settled := make([]llm.CallSettlement, len(s.calls))
	for i, call := range s.calls {
		ids[i] = llm.CallID(call.id)
		settled[i] = llm.SettleCall(llm.CallEvidence{ID: ids[i], Name: call.name, Arguments: call.args.String(), Framing: llm.FramingNone, Stop: settleAs})
	}
	llm.RefuseDuplicateIDs(ids, settled)
	var malformed []llm.MalformedCall
	complete := 0
	for i, call := range s.calls {
		if settled[i].Verdict != llm.CallComplete {
			malformed = append(malformed, llm.MalformedCall{ID: ids[i], Name: call.name, Reason: settled[i].Reason})
			continue
		}
		complete++
		msg.Content = append(msg.Content, llm.ToolCallBlock{ID: ids[i], Name: call.name, Arguments: settled[i].Arguments})
	}
	if complete > 0 && (stop == llm.StopEndTurn || stop == llm.StopOther) {
		stop = llm.StopToolUse
	}
	return llm.Response{Message: msg, StopReason: stop, Usage: s.usage, Malformed: malformed, MaxTokensApplied: s.applied}, nil
}

func (s *visionStream) Close() error { return s.sse.Close() }

func (s *visionStream) UsageSoFar() (llm.Usage, bool) { return s.usage, s.usage.InputTokens > 0 }

func visionStop(reason string) llm.StopReason {
	switch reason {
	case "stop", "end_turn":
		return llm.StopEndTurn
	case "tool_calls", "function_call":
		return llm.StopToolUse
	case "length":
		return llm.StopMaxTokens
	case "content_filter":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}
