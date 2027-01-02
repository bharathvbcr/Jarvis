package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// lineCommandTool carries the commands a model wrote as text lines. The planner
// runs each line while the answer is still streaming and the agent loop then
// collects the stored result through this tool, so a line is journalled, scrubbed
// and answered like any other tool call and never runs twice.
const lineCommandTool = "line_command"

const lineCommandSchema = `{"type":"object","properties":{"line":{"type":"string","maxLength":65536},"n":{"type":"integer","minimum":0}},"required":["line"],"additionalProperties":false}`

// maxLineWait bounds one "wait" line.
const maxLineWait = 5 * time.Second

type lineCommandArgs struct {
	Line string `json:"line"`
	N    int    `json:"n"`
}

// linePlanner is the discovery model as the agent loop sees it. It forwards the
// inner provider's stream unchanged and, before each following chunk, runs the
// command lines completed so far. When the stream ends it adds one line_command
// call per executed line to the settled message.
type linePlanner struct {
	inner llm.Provider
	exec  *discoveryExecutor
	clean func(string) string
	// idPrefix keeps call IDs apart from those of the run whose session this one
	// resumes: its history is replayed to the same model.
	idPrefix string

	mu       sync.Mutex
	sequence int
	// shown is the capture the model had been given when it was last asked. Its
	// pixel coordinates mean nothing on any other.
	shown            *computer.Observation
	results          map[llm.CallID]tools.Result
	finished         bool
	narrationRetries int
	handover         *PlannerHandover
}

var (
	_ llm.ContextCapabilityProvider  = (*linePlanner)(nil)
	_ llm.ReasoningReplayer          = (*linePlanner)(nil)
	_ llm.TextOnlyToolHistory        = (*linePlanner)(nil)
	_ llm.RequestTextOnlyToolHistory = (*linePlanner)(nil)
	_ llm.RuntimeContextProber       = (*linePlanner)(nil)
)

func newLinePlanner(inner llm.Provider, exec *discoveryExecutor, clean func(string) string) *linePlanner {
	run := sha256.Sum256([]byte(exec.session.RunID))
	return &linePlanner{inner: inner, exec: exec, clean: clean, idPrefix: fmt.Sprintf("line-%x-", run[:4]), results: map[llm.CallID]tools.Result{}}
}

func (p *linePlanner) Name() string { return p.inner.Name() }
func (p *linePlanner) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}
func (p *linePlanner) CapabilityContext(ctx context.Context, model string) (llm.Capability, bool) {
	return llm.CapabilityFor(ctx, p.inner, model)
}
func (p *linePlanner) ReplayableOn(from, to string) bool {
	if r, ok := p.inner.(llm.ReasoningReplayer); ok {
		return r.ReplayableOn(from, to)
	}
	return from == to
}
func (p *linePlanner) HostedFrame(req llm.Request) string { return llm.HostedFrameOf(p.inner, req) }
func (p *linePlanner) RequiresTextOnlyToolHistory(ctx context.Context, model string) bool {
	return llm.RequiresTextOnlyToolHistory(ctx, p.inner, model)
}
func (p *linePlanner) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req llm.Request) bool {
	return llm.RequiresTextOnlyToolHistoryForRequest(ctx, p.inner, req)
}
func (p *linePlanner) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if prober, ok := p.inner.(llm.RuntimeContextProber); ok {
		return prober.ProbeRuntimeContext(ctx, model)
	}
	return 0, false
}

// handleLine answers a line_command call: with the stored result of a line that
// already ran, or by running the line when the model called the tool itself.
func (p *linePlanner) handleLine(ctx context.Context, call tools.Call) tools.Result {
	p.mu.Lock()
	result, ok := p.results[call.ID]
	delete(p.results, call.ID)
	p.mu.Unlock()
	if ok {
		return result
	}
	var args lineCommandArgs
	if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
		return tools.Result{Text: p.clean(err.Error()), IsError: true}
	}
	if strings.ContainsAny(args.Line, "\r\n") {
		return tools.Result{Text: "line_command takes exactly one line", IsError: true}
	}
	parser := p.newParser()
	lines := append(parser.feedLines(args.Line+"\n"), parser.flushLines()...)
	if len(lines) != 1 {
		return tools.Result{Text: "line_command needs one command: observe, step, publish, click, wait", IsError: true}
	}
	return p.runLine(ctx, lines[0]).Result
}

func (p *linePlanner) newParser() *LineParser {
	parser := NewLineParser(LineParserConfig{CoordMode: CoordModePixels})
	if o := p.shownObservation(); o != nil && o.Screenshot != nil {
		parser.SetViewport(int(o.Screenshot.Width), int(o.Screenshot.Height))
	}
	return parser
}

func (p *linePlanner) shownObservation() *computer.Observation {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.shown
}

// runLine maps one line onto a discovery tool.
func (p *linePlanner) runLine(ctx context.Context, line parsedLine) discoveryToolResult {
	if line.Err != nil {
		return toolError("%s", p.clean(line.Err.Error()))
	}
	run := func(name string, arguments json.RawMessage) discoveryToolResult {
		p.exec.progress(func(pr *DiscoveryProgress) { pr.ActiveTool = name })
		result := p.exec.execute(ctx, name, arguments)
		p.exec.progress(func(pr *DiscoveryProgress) { pr.ActiveTool = "" })
		return result
	}
	cmd := line.Command
	switch cmd.Kind {
	case "observe":
		return run("desktop_observe", nil)
	case "step":
		_, payload := splitVerb(cmd.Raw)
		return run("desktop_step", json.RawMessage(payload))
	case "publish":
		_, payload := splitVerb(cmd.Raw)
		return run("capability_publish", json.RawMessage(payload))
	case "click":
		// The point names a control on the screen the model saw. The step then
		// has to find that control, by name, on the screen as it is now.
		name, role, err := controlAt(p.shownObservation(), cmd.X, cmd.Y)
		if err != nil {
			return toolError("%s", p.clean(err.Error()))
		}
		arguments, err := json.Marshal(discoveryStepArgs{Kind: "press", Name: name, Rationale: "control under the clicked screenshot point", Stability: "visual", Strategies: []workflow.Selector{{Role: role, Name: name}}})
		if err != nil {
			return toolError("%s", p.clean(err.Error()))
		}
		return run("desktop_step", arguments)
	case "wait":
		timer := time.NewTimer(min(time.Duration(cmd.WaitMS)*time.Millisecond, maxLineWait))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return toolError("%s", ctx.Err())
		case <-timer.C:
		}
		return run("desktop_observe", nil)
	default:
		// These act on a raw point or on literal text. The policy admits named
		// controls and input references only.
		return toolError("%s is not available; use step with a named control and an input reference", cmd.Kind)
	}
}

// controlAt names the smallest enabled control under a screenshot point. The
// name must be unique on the screen, because the step resolves it again.
func controlAt(o *computer.Observation, x, y float64) (name, role string, err error) {
	if o == nil {
		return "", "", errors.New("no screen has been shown to you yet: observe, read the result, then click a point on it")
	}
	w, ok := o.Surface.EffectiveBounds()
	if !ok || o.Screenshot == nil || o.Screenshot.Width == 0 || o.Screenshot.Height == 0 || w.Width <= 0 || w.Height <= 0 {
		return "", "", errors.New("the last observation has no usable geometry; name the control in a step")
	}
	wx := w.X + x*w.Width/float64(o.Screenshot.Width)
	wy := w.Y + y*w.Height/float64(o.Screenshot.Height)
	best := -1
	area := 0.0
	for i, n := range o.Nodes {
		b := n.Bounds
		if !n.Enabled || n.Name == "" || n.Role != "button" || b == nil || b.Width <= 0 || b.Height <= 0 ||
			wx < b.X || wy < b.Y || wx >= b.X+b.Width || wy >= b.Y+b.Height {
			continue
		}
		switch a := b.Width * b.Height; {
		case best < 0 || a < area:
			best, area = i, a
		case a == area:
			return "", "", errors.New("more than one control is at that point; name the control in a step")
		}
	}
	if best < 0 {
		return "", "", errors.New("no enabled button is at that point")
	}
	hit := o.Nodes[best]
	if err := requireUniqueEnabledNode(o, hit.Role, hit.Name, false); err != nil {
		return "", "", err
	}
	return hit.Name, hit.Role, nil
}

func (p *linePlanner) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	shown := p.exec.shownObservation()
	p.mu.Lock()
	finished := p.finished
	p.shown = shown
	p.mu.Unlock()
	if finished {
		// The model already ended the task with "done" after publishing.
		return &settledStream{message: llm.Message{
			Role:       llm.RoleAssistant,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: "done"}},
			Provenance: &llm.AssistantProvenance{Provider: p.Name(), Model: req.Model},
		}}, nil
	}
	streamCtx, cancel := context.WithCancel(ctx)
	p.exec.clocks.noteRequest(time.Now())
	inner, err := p.inner.Stream(streamCtx, req)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &linePlannerStream{
		planner: p,
		ctx:     ctx,
		cancel:  cancel,
		inner:   inner,
		chunks:  make(chan pumpedChunk, 1024),
		pumped:  make(chan struct{}),
		parser:  p.newParser(),
		commits: p.exec.commits(),
	}
	go s.pump(streamCtx)
	return s, nil
}

type pumpedChunk struct {
	chunk llm.Chunk
	err   error
}

// linePlannerStream is one model answer. The pump keeps reading the network
// while a line runs, because a step can wait minutes for a human and a provider
// drops a connection nobody reads.
type linePlannerStream struct {
	planner *linePlanner
	ctx     context.Context
	cancel  context.CancelFunc
	inner   llm.Stream
	chunks  chan pumpedChunk
	pumped  chan struct{}
	parser  *LineParser
	commits int

	pending []parsedLine
	calls   []llm.ContentBlock
	skip    string
	done    bool
	err     error
	eof     bool
	// answer and answerErr are the inner stream's settled response.
	answer    llm.Response
	answerErr error
	closed    sync.Once
	closeEr   error
}

func (s *linePlannerStream) pump(ctx context.Context) {
	defer close(s.pumped)
	for {
		chunk, err := s.inner.Next()
		select {
		case s.chunks <- pumpedChunk{chunk, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *linePlannerStream) Next() (llm.Chunk, error) {
	if s.err != nil {
		return llm.Chunk{}, s.err
	}
	// The chunk that completed these lines is already in the session log.
	if err := s.runPending(); err != nil {
		return llm.Chunk{}, s.fail(err)
	}
	if s.eof {
		return llm.Chunk{}, io.EOF
	}
	var next pumpedChunk
	select {
	case next = <-s.chunks:
	case <-s.ctx.Done():
		return llm.Chunk{}, s.fail(s.ctx.Err())
	}
	switch {
	case errors.Is(next.err, io.EOF):
		s.eof = true
		<-s.pumped
		s.answer, s.answerErr = s.inner.Response()
		s.flushLast()
		return s.Next()
	case next.err != nil:
		return llm.Chunk{}, s.fail(next.err)
	}
	if next.chunk.Kind == llm.ChunkText {
		s.pending = append(s.pending, s.parser.feedLines(next.chunk.Text)...)
	}
	return next.chunk, nil
}

// flushLast queues a last line that has no newline. Only the model's own end of
// the answer completes one: an answer cut off at the token limit, refused or
// failed may stop inside a command that still parses, such as "click 41 2".
func (s *linePlannerStream) flushLast() {
	lines := s.parser.flushLines()
	stop := s.answer.StopReason
	ended := s.answerErr == nil && (stop == llm.StopEndTurn || stop == llm.StopToolUse) &&
		!llm.HitOutputCap(stop, s.answer.Usage.OutputTokens, s.answer.MaxTokensApplied)
	if !ended {
		for i := range lines {
			lines[i].Err = errors.New("not run: the answer ended before this line did; send it again as a whole line")
		}
	}
	s.pending = append(s.pending, lines...)
}

func (s *linePlannerStream) runPending() error {
	for len(s.pending) > 0 {
		line := s.pending[0]
		s.pending = s.pending[1:]
		if s.done {
			continue
		}
		if line.Err == nil && line.Command.Kind == "done" {
			s.done = true
			continue
		}
		if err := s.ctx.Err(); err != nil {
			return err
		}
		var result discoveryToolResult
		if s.skip != "" {
			result = toolError("not run: %s", s.skip)
		} else {
			result = s.planner.runLine(s.ctx, line)
			switch {
			case result.IsError:
				s.skip = "an earlier command in this answer failed"
			case result.Replan:
				s.skip = "the screen changed unexpectedly after an earlier command; plan again"
			}
		}
		if err := s.store(line, result); err != nil {
			return err
		}
	}
	return s.ctx.Err()
}

func (s *linePlannerStream) store(line parsedLine, result discoveryToolResult) error {
	p := s.planner
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence++
	arguments, err := json.Marshal(lineCommandArgs{Line: p.clean(line.Raw), N: p.sequence})
	if err != nil {
		return err
	}
	id := llm.CallID(fmt.Sprintf("%s%04d", p.idPrefix, p.sequence))
	p.results[id] = result.Result
	s.calls = append(s.calls, llm.ToolCallBlock{ID: id, Name: lineCommandTool, Arguments: arguments})
	return nil
}

// fail settles the stream on err. Before any step ran, a dropped connection is
// reported as a retryable stream failure and the loop asks again. After one ran,
// the same request must not be sent twice: the failure is made final and the
// screen is only observed.
func (s *linePlannerStream) fail(err error) error {
	p := s.planner
	if s.err != nil {
		return s.err
	}
	s.forget()
	switch {
	case s.ctx.Err() != nil:
		s.err = s.ctx.Err()
	case p.exec.commits() != s.commits:
		reason := p.clean(fmt.Sprintf("model stream dropped after %d executed command(s); not replayed: %v", p.exec.commits()-s.commits, err))
		// A new error, not a wrapped one: the loop would retry the cause.
		s.err = errors.New(reason)
		if recErr := p.exec.dropAfterCommit(s.ctx, reason); recErr != nil {
			s.err = errors.New(reason + "; " + p.clean(recErr.Error()))
		}
	case !retryableStreamFailure(err) && isStreamDropError(err):
		s.err = transport.StreamFailure(p.Name(), p.clean(err.Error()), 0, true)
	default:
		s.err = err
	}
	return s.err
}

// forget drops the stored results of an answer the loop will never dispatch. The
// model never gets the frames in them either.
func (s *linePlannerStream) forget() {
	p := s.planner
	p.mu.Lock()
	for _, c := range s.calls {
		if call, ok := c.(llm.ToolCallBlock); ok {
			delete(p.results, call.ID)
		}
	}
	shown := p.shown
	p.mu.Unlock()
	s.calls = nil
	p.exec.undeliver(shown)
}

// Handover returns a copy of the recorded zero-call handover, if any.
func (p *linePlanner) Handover() *PlannerHandover {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handover == nil {
		return nil
	}
	cp := *p.handover
	return &cp
}

func (s *linePlannerStream) Response() (llm.Response, error) {
	if s.err != nil || !s.eof {
		return llm.Response{}, errors.Join(errors.New("model stream has not ended"), s.err)
	}
	response, err := s.answer, s.answerErr
	if err != nil {
		return llm.Response{Usage: response.Usage}, s.fail(err)
	}
	if s.done && s.planner.exec.isSettled() {
		s.planner.mu.Lock()
		s.planner.finished = true
		s.planner.mu.Unlock()
	}
	// Lines ran first, so their calls go before any native tool call.
	var content, native []llm.ContentBlock
	for _, block := range response.Message.Content {
		if block.Kind() == llm.KindToolCall {
			native = append(native, block)
		} else {
			content = append(content, block)
		}
	}
	if len(s.calls) == 0 && len(native) == 0 {
		return s.classifyZeroCallResponse(response)
	}
	s.planner.mu.Lock()
	s.planner.narrationRetries = 0
	s.planner.mu.Unlock()
	if len(s.calls) == 0 {
		return response, nil
	}
	response.Message.Content = append(append(content, s.calls...), native...)
	if response.StopReason != llm.StopMaxTokens {
		response.StopReason = llm.StopToolUse
	}
	return response, nil
}

func (s *linePlannerStream) classifyZeroCallResponse(response llm.Response) (llm.Response, error) {
	p := s.planner
	if s.done || (p.exec != nil && p.exec.isSettled()) || response.StopReason == llm.StopMaxTokens {
		return response, nil
	}
	var parts []string
	for _, block := range response.Message.Content {
		if tb, ok := block.(llm.TextBlock); ok {
			parts = append(parts, tb.Text)
		}
	}
	rawText := strings.TrimSpace(strings.Join(parts, "\n"))
	cleanText := rawText
	if p.clean != nil {
		cleanText = p.clean(rawText)
	}
	class := ClassifySayTurn(rawText)

	recordEvent := func(kind, stage, reason string) {
		if p.exec != nil && p.exec.record != nil {
			_ = p.exec.record(computer.Record{
				Kind:   kind,
				Stage:  stage,
				Actor:  "discovery",
				Epoch:  p.exec.session.Epoch,
				Reason: reason,
			})
		}
	}

	switch class {
	case SayTurnNarration:
		p.mu.Lock()
		if p.narrationRetries == 0 {
			p.narrationRetries = 1
			p.sequence++
			seq := p.sequence
			id := llm.CallID(fmt.Sprintf("%s%04d", p.idPrefix, seq))
			p.results[id] = tools.Result{Text: narrationRetryFeedback, IsError: true}
			p.mu.Unlock()
			arguments, err := json.Marshal(lineCommandArgs{Line: "[narration_retry]", N: seq})
			if err != nil {
				return llm.Response{}, err
			}
			recordEvent("planner_narration_retry", "discovery_planner", narrationRetryFeedback)
			response.Message.Content = append(response.Message.Content, llm.ToolCallBlock{
				ID:        id,
				Name:      lineCommandTool,
				Arguments: arguments,
			})
			response.StopReason = llm.StopToolUse
			return response, nil
		}
		retries := p.narrationRetries
		p.handover = &PlannerHandover{
			Kind:             HandoverAsked,
			Class:            class,
			Text:             cleanText,
			NarrationRetries: retries,
		}
		p.mu.Unlock()
		recordEvent("planner_handover", string(HandoverAsked), cleanText)
		response.StopReason = llm.StopEndTurn
		return response, nil

	case SayTurnConfirmation:
		// Never let a planner confirmation ask bypass PolicyDocument.ShouldHaltReason.
		requiresGate := true
		if p.exec != nil {
			pol := p.exec.binding.Policy
			requiresGate = pol.ShouldHaltReason(HaltFinalSubmit) || !pol.UnattendedChange
		}
		p.mu.Lock()
		p.handover = &PlannerHandover{
			Kind:               HandoverConfirmation,
			Class:              class,
			Text:               cleanText,
			RequiresSubmitGate: requiresGate,
			NarrationRetries:   p.narrationRetries,
		}
		p.mu.Unlock()
		recordEvent("planner_handover", string(HandoverConfirmation), cleanText)
		response.StopReason = llm.StopEndTurn
		return response, nil

	case SayTurnClarifyingQuestion, SayTurnRefusal:
		p.mu.Lock()
		p.handover = &PlannerHandover{
			Kind:             HandoverAsked,
			Class:            class,
			Text:             cleanText,
			NarrationRetries: p.narrationRetries,
		}
		p.mu.Unlock()
		recordEvent("planner_handover", string(HandoverAsked), cleanText)
		response.StopReason = llm.StopEndTurn
		return response, nil

	default:
		p.mu.Lock()
		if p.narrationRetries > 0 {
			p.handover = &PlannerHandover{
				Kind:             HandoverAsked,
				Class:            class,
				Text:             cleanText,
				NarrationRetries: p.narrationRetries,
			}
			p.mu.Unlock()
			recordEvent("planner_handover", string(HandoverAsked), cleanText)
			response.StopReason = llm.StopEndTurn
			return response, nil
		}
		p.mu.Unlock()
		return response, nil
	}
}

func (s *linePlannerStream) UsageSoFar() (llm.Usage, bool) {
	select {
	case <-s.pumped:
	default:
		return llm.Usage{}, false
	}
	if r, ok := s.inner.(llm.UsageReporter); ok {
		return r.UsageSoFar()
	}
	return llm.Usage{}, false
}

func (s *linePlannerStream) Close() error {
	s.closed.Do(func() {
		s.cancel()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-s.pumped:
			s.closeEr = s.inner.Close()
		case <-timer.C:
			// Closing under a concurrent Next is not part of the stream
			// contract, so the pump's end closes it.
			go func() { <-s.pumped; _ = s.inner.Close() }()
			s.closeEr = errors.New("model stream did not stop")
		}
	})
	return s.closeEr
}

// settledStream is an answer that needed no model call.
type settledStream struct{ message llm.Message }

func (s *settledStream) Next() (llm.Chunk, error) { return llm.Chunk{}, io.EOF }
func (s *settledStream) Response() (llm.Response, error) {
	return llm.Response{Message: s.message, StopReason: llm.StopEndTurn}, nil
}
func (s *settledStream) Close() error { return nil }

// retryableStreamFailure reports a failure the agent loop already retries.
func retryableStreamFailure(err error) bool {
	var stalled *transport.ErrStalled
	if errors.As(err, &stalled) {
		return true
	}
	var te *transport.Error
	return errors.As(err, &te) && te.InStream() && te.Retryable()
}

// isStreamDropError classifies an abrupt TLS or network end of a stream.
// Cancellation, deadlines and a provider's own typed refusal are never drops.
func isStreamDropError(err error) bool {
	var te *transport.Error
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &te) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	var tlsErr tls.RecordHeaderError
	if errors.As(err, &netErr) || errors.As(err, &tlsErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"unexpected eof", "connection reset", "broken pipe", "tls:", "bad record mac", "use of closed network connection", "http2: response body closed", "stream error:"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
