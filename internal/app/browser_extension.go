package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// JarvisNativeHostID is the native messaging host identifier paired with
// JARVIS_NATIVE_HOST in vani/extension/src/nativehost.ts.
const JarvisNativeHostID = "dev.vbcr.jarvis_bridge"

const maxNativeMessageBytes = 1 << 20 // 1 MiB Chrome/Safari native messaging cap

// ExtensionMessenger sends one JSON command to the Vani browser extension and
// returns its JSON reply. Implementations may use native messaging stdio pipes
// or an in-process test harness.
type ExtensionMessenger interface {
	Send(ctx context.Context, payload []byte) ([]byte, error)
	Close() error
}

// NativeMessagingPipe implements Chrome/Safari 4-byte little-endian
// length-prefixed JSON framing over a reader/writer pair.
type NativeMessagingPipe struct {
	mu sync.Mutex
	r  io.Reader
	w  io.Writer
	c  io.Closer
	// broken is set once a request failed; guarded by mu.
	broken bool
}

// NewNativeMessagingPipe wraps a native-messaging stdio stream pair.
func NewNativeMessagingPipe(r io.Reader, w io.Writer, closer io.Closer) *NativeMessagingPipe {
	return &NativeMessagingPipe{r: r, w: w, c: closer}
}

// WriteNativeMessage encodes one length-prefixed JSON frame.
func WriteNativeMessage(w io.Writer, payload []byte) error {
	if len(payload) == 0 || len(payload) > maxNativeMessageBytes {
		return fmt.Errorf("native message size %d out of bounds", len(payload))
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadNativeMessage decodes one length-prefixed JSON frame.
func ReadNativeMessage(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > maxNativeMessageBytes {
		return nil, fmt.Errorf("native message reply size %d out of bounds", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (p *NativeMessagingPipe) Send(ctx context.Context, payload []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken {
		return nil, errors.New("native messaging pipe is closed after an earlier failure")
	}
	// Replies carry no identity, so a reply that arrives after its request was
	// abandoned would answer the next one. Closing is the only safe way to stop.
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer stop()
	reply, err := p.exchange(payload)
	if err != nil {
		p.broken = true
		_ = p.Close()
		return nil, errors.Join(ctx.Err(), err)
	}
	return reply, nil
}

func (p *NativeMessagingPipe) exchange(payload []byte) ([]byte, error) {
	if err := WriteNativeMessage(p.w, payload); err != nil {
		return nil, err
	}
	return ReadNativeMessage(p.r)
}

func (p *NativeMessagingPipe) Close() error {
	if p.c != nil {
		return p.c.Close()
	}
	return nil
}

// ExtensionBrowserAdapter bridges Jarvis's BrowserDOMAdapter contract to Vani's
// Chrome/Safari extension runtime over native messaging.
//
// It is the client half only. No Vani release Jarvis pins ships the
// dev.vbcr.jarvis_bridge host, and Jarvis registers none, so nothing constructs
// this outside tests and an interactive session is refused with
// ErrExtensionTransportUnavailable.
type ExtensionBrowserAdapter struct {
	messenger ExtensionMessenger
	hostID    string
}

// NewExtensionBrowserAdapter constructs an interactive extension transport.
func NewExtensionBrowserAdapter(messenger ExtensionMessenger) (*ExtensionBrowserAdapter, error) {
	if messenger == nil {
		return nil, errors.New("extension messenger is required")
	}
	return &ExtensionBrowserAdapter{
		messenger: messenger,
		hostID:    JarvisNativeHostID,
	}, nil
}

func (a *ExtensionBrowserAdapter) Transport() BrowserTransportKind { return TransportExtension }

func (a *ExtensionBrowserAdapter) call(ctx context.Context, req any, out any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	reply, err := a.messenger.Send(ctx, raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(reply, out)
}

func (a *ExtensionBrowserAdapter) CurrentURL(ctx context.Context) (string, error) {
	var res struct {
		URL string `json:"url"`
	}
	if err := a.call(ctx, map[string]any{"op": "current_target"}, &res); err != nil {
		return "", err
	}
	if res.URL == "" {
		return "", errors.New("extension bridge returned empty URL")
	}
	return res.URL, nil
}

func (a *ExtensionBrowserAdapter) CurrentOrigin(ctx context.Context) (string, error) {
	u, err := a.CurrentURL(ctx)
	if err != nil {
		return "", err
	}
	return CanonicalOrigin(u)
}

func (a *ExtensionBrowserAdapter) QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	wire := struct {
		Op             string      `json:"op"`
		ExpectedOrigin string      `json:"expected_origin"`
		Selector       DOMSelector `json:"selector"`
		Budget         DOMBudget   `json:"budget"`
	}{
		Op:             "dom_query",
		ExpectedOrigin: req.ExpectedOrigin,
		Selector:       req.Selector,
		Budget:         req.Budget.Clamped(),
	}
	var out DOMQueryResult
	err := a.call(ctx, wire, &out)
	return out, err
}

func (a *ExtensionBrowserAdapter) WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	wire := struct {
		Op             string      `json:"op"`
		ExpectedOrigin string      `json:"expected_origin"`
		Selector       DOMSelector `json:"selector"`
		Value          string      `json:"value"`
		VerifyReadback bool        `json:"verify_readback"`
		Budget         DOMBudget   `json:"budget"`
	}{
		Op:             "dom_write",
		ExpectedOrigin: req.ExpectedOrigin,
		Selector:       req.Selector,
		Value:          req.Value,
		VerifyReadback: req.VerifyReadback,
		Budget:         req.Budget.Clamped(),
	}
	var out DOMWriteResult
	err := a.call(ctx, wire, &out)
	return out, err
}

func (a *ExtensionBrowserAdapter) WriteFile(ctx context.Context, req DOMFileWriteRequest) (DOMWriteResult, error) {
	wire := struct {
		Op             string      `json:"op"`
		ExpectedOrigin string      `json:"expected_origin"`
		Selector       DOMSelector `json:"selector"`
		Files          []string    `json:"files"`
		VerifyReadback bool        `json:"verify_readback"`
		Budget         DOMBudget   `json:"budget"`
	}{
		Op:             "dom_write_file",
		ExpectedOrigin: req.ExpectedOrigin,
		Selector:       req.Selector,
		Files:          req.Files,
		VerifyReadback: req.VerifyReadback,
		Budget:         req.Budget.Clamped(),
	}
	var out DOMWriteResult
	err := a.call(ctx, wire, &out)
	return out, err
}

func (a *ExtensionBrowserAdapter) VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error) {
	wire := map[string]any{
		"op":              "dom_readback",
		"expected_origin": expectedOrigin,
	}
	var out ReadbackResult
	err := a.call(ctx, wire, &out)
	return out, err
}

func (a *ExtensionBrowserAdapter) EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error) {
	wire := map[string]any{
		"op":              "flow_state",
		"expected_origin": expectedOrigin,
	}
	var out FlowStateSnapshot
	err := a.call(ctx, wire, &out)
	if out.Transport == "" {
		out.Transport = TransportExtension
	}
	return out, err
}

func (a *ExtensionBrowserAdapter) Close() error {
	return a.messenger.Close()
}
