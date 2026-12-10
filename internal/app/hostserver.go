package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	// ProtocolVersionV1 is the legacy request-response protocol.
	ProtocolVersionV1 = 1
	// ProtocolVersionV2 adds bidirectional per-request cancellation and
	// server-pushed structured notification frames (job.status, diagnostic.log).
	ProtocolVersionV2 = 2

	// ErrCancelled is returned when an in-flight request was cancelled by the host.
	ErrCancelled = "E_CANCELLED"

	maxHostLineBytes = 8 << 20
	maxConcurrentOps = 32
)

// HostServer wraps the Jarvis host plane with bidirectional per-request
// cancellation and server-pushed structured notification frames while staying
// backward-compatible with protocol v1 clients and Manvi built-in operations.
type HostServer struct {
	app        *App
	opts       serve.Options
	handlers   map[string]serve.Handler
	allOps     []string
	configErr  error

	outMu      sync.Mutex
	out        *bufio.Writer
	writeErr   error

	inFlightMu sync.Mutex
	inFlight   map[string]context.CancelFunc

	eventsOn   atomic.Bool
	sem        chan struct{}
}

type mapRegistrar map[string]serve.Handler

func (m mapRegistrar) Register(name string, h serve.Handler) error {
	if _, exists := m[name]; exists {
		return fmt.Errorf("duplicate operation %q", name)
	}
	m[name] = h
	return nil
}

// NewHostServer builds a bidirectional host-plane server for a.
func NewHostServer(w io.Writer, a *App, opts serve.Options) *HostServer {
	s := &HostServer{
		app:      a,
		opts:     opts,
		handlers: map[string]serve.Handler{},
		out:      bufio.NewWriter(w),
		inFlight: map[string]context.CancelFunc{},
		sem:      make(chan struct{}, maxConcurrentOps),
	}
	if a == nil {
		s.configErr = errors.New("nil Jarvis app")
		return s
	}
	if err := a.registerAll(mapRegistrar(s.handlers)); err != nil {
		s.configErr = err
		return s
	}
	ops := make([]string, 0, len(s.handlers)+2)
	ops = append(ops, serve.OpHello, "cancel")
	for name := range s.handlers {
		ops = append(ops, name)
	}
	sort.Strings(ops)
	s.allOps = ops
	return s
}

// RegisterTestHandler registers an extra handler on HostServer before Serve is
// called (intended for unit/integration testing of per-request cancellation).
func (s *HostServer) RegisterTestHandler(name string, h serve.Handler) {
	s.handlers[name] = h
	s.allOps = append(s.allOps, name)
	sort.Strings(s.allOps)
}

func (s *HostServer) writeFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if _, err := s.out.Write(append(b, '\n')); err != nil {
		s.writeErr = err
		return err
	}
	if err := s.out.Flush(); err != nil {
		s.writeErr = err
		return err
	}
	return nil
}

// EmitEvent pushes a structured notification frame when protocol v2 is active.
func (s *HostServer) EmitEvent(ev Event) {
	if !s.eventsOn.Load() {
		return
	}
	_ = s.writeFrame(ev)
}

func (s *HostServer) cancelInFlight(id string) bool {
	if id == "" {
		return false
	}
	s.inFlightMu.Lock()
	cancel := s.inFlight[id]
	s.inFlightMu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

type incomingLine struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params"`
}

type helloRequest struct {
	Protocol    int    `json:"protocol"`
	MaxProtocol int    `json:"max_protocol,omitempty"`
	Host        string `json:"host,omitempty"`
}

type cancelRequest struct {
	ID string `json:"id"`
}

// Serve reads NDJSON requests and cancel frames from r until EOF or ctx
// cancellation, writing correlated responses and (when v2 is negotiated)
// server-pushed events to the output writer.
func (s *HostServer) Serve(ctx context.Context, r io.Reader) error {
	if s.configErr != nil {
		return fmt.Errorf("configure host server: %w", s.configErr)
	}
	s.app.SetEventSink(s.EmitEvent)
	defer s.app.SetEventSink(nil)

	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()

	var wg sync.WaitGroup
	defer func() {
		serveCancel()
		wg.Wait()
		s.outMu.Lock()
		_ = s.out.Flush()
		s.outMu.Unlock()
	}()

	reader := bufio.NewReaderSize(r, 64<<10)
	type readResult struct {
		line []byte
		err  error
	}
	lines := make(chan readResult)
	go func() {
		defer close(lines)
		for {
			line, err := readBoundedHostLine(reader, maxHostLineBytes)
			select {
			case lines <- readResult{line: line, err: err}:
			case <-serveCtx.Done():
				return
			}
			if err != nil {
				if errors.Is(err, errHostLineTooLarge) {
					continue
				}
				return
			}
		}
	}()

	for {
		var line []byte
		var readErr error
		select {
		case <-serveCtx.Done():
			return nil
		case rr, ok := <-lines:
			if !ok {
				return nil
			}
			line, readErr = rr.line, rr.err
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			if errors.Is(readErr, errHostLineTooLarge) {
				_ = s.writeFrame(serve.Response{
					OK:    false,
					Error: &serve.Error{Code: serve.ErrTooLarge, Message: "request exceeds maximum line size"},
				})
				continue
			}
			return readErr
		}
		if len(line) == 0 {
			continue
		}

		var frame incomingLine
		if err := json.Unmarshal(line, &frame); err != nil {
			_ = s.writeFrame(serve.Response{
				OK:    false,
				Error: &serve.Error{Code: serve.ErrBadRequest, Message: "malformed JSON request"},
			})
			continue
		}

		// Fire-and-forget protocol cancel frame: {"type":"cancel","id":"<req_id>"}
		if frame.Type == "cancel" {
			s.cancelInFlight(frame.ID)
			continue
		}

		if frame.ID == "" {
			_ = s.writeFrame(serve.Response{
				OK:    false,
				Error: &serve.Error{Code: serve.ErrBadRequest, Message: "request id is required"},
			})
			continue
		}

		// Inline control operations: hello and cancel RPC never block behind slow ops.
		if frame.Op == serve.OpHello {
			s.handleHello(frame)
			continue
		}
		if frame.Op == "cancel" {
			s.handleCancelRPC(frame)
			continue
		}

		h, ok := s.handlers[frame.Op]
		if !ok {
			_ = s.writeFrame(serve.Response{
				ID:    frame.ID,
				OK:    false,
				Error: &serve.Error{Code: serve.ErrBadRequest, Message: fmt.Sprintf("unknown operation %q", frame.Op)},
			})
			continue
		}

		select {
		case s.sem <- struct{}{}:
		default:
			_ = s.writeFrame(serve.Response{
				ID:    frame.ID,
				OK:    false,
				Error: &serve.Error{Code: serve.ErrBusy, Message: "too many concurrent requests", Retryable: true},
			})
			continue
		}

		reqCtx, reqCancel := context.WithCancel(serveCtx)
		s.inFlightMu.Lock()
		if _, dup := s.inFlight[frame.ID]; dup {
			s.inFlightMu.Unlock()
			reqCancel()
			<-s.sem
			_ = s.writeFrame(serve.Response{
				ID:    frame.ID,
				OK:    false,
				Error: &serve.Error{Code: serve.ErrBadRequest, Message: "duplicate in-flight request id"},
			})
			continue
		}
		s.inFlight[frame.ID] = reqCancel
		s.inFlightMu.Unlock()

		wg.Add(1)
		go func(id string, params json.RawMessage, handler serve.Handler) {
			defer wg.Done()
			defer func() {
				reqCancel()
				s.inFlightMu.Lock()
				delete(s.inFlight, id)
				s.inFlightMu.Unlock()
				<-s.sem
			}()
			resp := s.invokeHandler(reqCtx, id, handler, params)
			_ = s.writeFrame(resp)
		}(frame.ID, frame.Params, h)
	}
}

func (s *HostServer) handleHello(frame incomingLine) {
	var p helloRequest
	raw := frame.Params
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		_ = s.writeFrame(serve.Response{
			ID:    frame.ID,
			OK:    false,
			Error: &serve.Error{Code: serve.ErrBadRequest, Message: "invalid hello params"},
		})
		return
	}
	negotiated := ProtocolVersionV1
	if p.Protocol == ProtocolVersionV2 || p.MaxProtocol >= ProtocolVersionV2 {
		negotiated = ProtocolVersionV2
		s.eventsOn.Store(true)
	} else if p.Protocol != ProtocolVersionV1 {
		_ = s.writeFrame(serve.Response{
			ID:    frame.ID,
			OK:    false,
			Error: &serve.Error{Code: serve.ErrBadRequest, Message: fmt.Sprintf("unsupported protocol version %d", p.Protocol)},
		})
		return
	}
	posture := string(s.opts.Posture)
	if posture == "" {
		posture = string(serve.PostureHost)
	}
	res := serve.HelloResult{
		Protocol: negotiated,
		Ops:      append([]string(nil), s.allOps...),
		Posture:  posture,
	}
	b, err := json.Marshal(res)
	if err != nil {
		_ = s.writeFrame(serve.Response{
			ID:    frame.ID,
			OK:    false,
			Error: &serve.Error{Code: serve.ErrInternal, Message: "failed to encode hello result"},
		})
		return
	}
	_ = s.writeFrame(serve.Response{ID: frame.ID, OK: true, Result: b})
}

func (s *HostServer) handleCancelRPC(frame incomingLine) {
	var p cancelRequest
	raw := frame.Params
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := workflow.DecodeStrict(raw, &p); err != nil || p.ID == "" {
		_ = s.writeFrame(serve.Response{
			ID:    frame.ID,
			OK:    false,
			Error: &serve.Error{Code: serve.ErrBadRequest, Message: "cancel requires non-empty id"},
		})
		return
	}
	cancelled := s.cancelInFlight(p.ID)
	b, _ := json.Marshal(struct {
		Cancelled bool `json:"cancelled"`
	}{Cancelled: cancelled})
	_ = s.writeFrame(serve.Response{ID: frame.ID, OK: true, Result: b})
}

func (s *HostServer) invokeHandler(ctx context.Context, id string, h serve.Handler, params json.RawMessage) (resp serve.Response) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.app.EmitDiagnostic("error", fmt.Sprintf("handler panicked for request %s", id))
			resp = serve.Response{
				ID:    id,
				OK:    false,
				Error: &serve.Error{Code: serve.ErrInternal, Message: "internal handler panic"},
			}
		}
	}()
	val, apiErr := h(ctx, params)
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return serve.Response{
			ID:    id,
			OK:    false,
			Error: &serve.Error{Code: ErrCancelled, Message: "request cancelled"},
		}
	}
	if apiErr != nil {
		return serve.Response{ID: id, OK: false, Error: apiErr}
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return serve.Response{
			ID:    id,
			OK:    false,
			Error: &serve.Error{Code: serve.ErrInternal, Message: "failed to encode handler response"},
		}
	}
	return serve.Response{ID: id, OK: true, Result: raw}
}

var errHostLineTooLarge = errors.New("request line exceeds limit")

func readBoundedHostLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
		if len(line)+len(frag) > limit {
			for isPrefix {
				_, isPrefix, err = r.ReadLine()
				if err != nil {
					break
				}
			}
			return nil, errHostLineTooLarge
		}
		line = append(line, frag...)
		if !isPrefix {
			return line, nil
		}
	}
}
