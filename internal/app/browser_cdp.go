package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/childenv"
)

const maxCDPFrameBytes = 16 << 20

// ValidateLoopbackEndpoint ensures a CDP or WebDriver BiDi debugging URL only
// targets the local loopback interface (localhost, 127.0.0.0/8, or ::1).
func ValidateLoopbackEndpoint(rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return errors.New("browser debug endpoint is empty")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid browser debug endpoint: %w", err)
	}
	switch u.Scheme {
	case "ws", "wss", "http", "https":
	default:
		return fmt.Errorf("unsupported browser debug endpoint scheme %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("browser debug endpoint must not contain userinfo")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("browser debug endpoint missing host")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("browser debug endpoint host %q is not a loopback address", host)
	}
	return nil
}

// loopbackWSConn is a minimal RFC 6455 text WebSocket client restricted to
// loopback endpoints so CDP and WebDriver BiDi run with zero external deps.
type loopbackWSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
	rmu  sync.Mutex
}

// dialLoopback connects and then checks who answered: "localhost" is only a name.
func dialLoopback(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
		_ = conn.Close()
		return nil, fmt.Errorf("browser debug endpoint %q resolved to a non-loopback address", addr)
	}
	return conn, nil
}

func dialLoopbackWS(ctx context.Context, rawURL string) (*loopbackWSConn, error) {
	if err := ValidateLoopbackEndpoint(rawURL); err != nil {
		return nil, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("loopback websocket requires ws:// scheme, got %q", u.Scheme)
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "80")
	}
	conn, err := dialLoopback(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqPath, u.Host, key,
	)
	if _, err := io.WriteString(conn, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade rejected: %s", resp.Status)
	}
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	wantAccept := base64.StdEncoding.EncodeToString(h[:])
	if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
		_ = conn.Close()
		return nil, errors.New("websocket accept header mismatch")
	}
	if !stop() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	return &loopbackWSConn{conn: conn, br: br}, nil
}

func (c *loopbackWSConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	idx := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4

	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr[:idx]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func (c *loopbackWSConn) readText() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	var msg bytes.Buffer
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0f
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7f)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > maxCDPFrameBytes || uint64(msg.Len())+plen > maxCDPFrameBytes {
			return nil, errors.New("websocket frame exceeds maximum size")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, plen)
		if plen > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		switch opcode {
		case 0x8: // close
			return nil, io.EOF
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2, 0x0:
			msg.Write(payload)
			if fin {
				return msg.Bytes(), nil
			}
		}
	}
}

func (c *loopbackWSConn) close() error {
	_ = c.writeFrame(0x8, nil)
	return c.conn.Close()
}

// shadowHookScript mirrors vani/extension/src/shadow-hook.ts: it captures
// closed shadow roots in a closure-private WeakMap without exposing them on
// Element instances, enabling closed Shadow DOM piercing in headless Chromium
// without installing any browser extension.
const shadowHookScript = `(() => {
  if (globalThis.__jarvisShadowInstalled) return;
  const roots = new WeakMap();
  const orig = Element.prototype.attachShadow;
  if (typeof orig === "function") {
    try {
      Element.prototype.attachShadow = function(init) {
        const sr = orig.call(this, init);
        if (sr) roots.set(this, sr);
        return sr;
      };
    } catch (_) {}
  }
  const trackedWrites = new Map();
  Object.defineProperty(globalThis, "__jarvisShadowInstalled", { value: true, enumerable: false });
  Object.defineProperty(globalThis, "__jarvisShadowRootOf", {
    value: (el) => {
      if (!el || typeof el !== "object") return null;
      if (el.shadowRoot) return el.shadowRoot;
      return roots.get(el) || null;
    },
    enumerable: false,
  });
  Object.defineProperty(globalThis, "__jarvisTrackedWrites", {
    value: trackedWrites,
    enumerable: false,
  });
})();`

// selectorFilterScript is the one reading of role, name and identifier, shared
// by query and write so both mean the same element.
const selectorFilterScript = `  const elName = (el) => el.getAttribute("aria-label") || el.getAttribute("name") || el.getAttribute("placeholder") || el.getAttribute("id") || (el.textContent || "").trim().slice(0, 80);
  const matchesFilters = (el, sel) => {
    if (sel.role) {
      const r = el.getAttribute("role") || el.localName;
      if (r !== sel.role) return false;
    }
    if (sel.identifier) {
      const id = el.getAttribute("id") || el.getAttribute("data-automation-id") || "";
      if (id !== sel.identifier) return false;
    }
    if (sel.name && elName(el) !== sel.name) return false;
    return true;
  };`

// CDPBrowserAdapter implements BrowserDOMAdapter over loopback-only Chrome
// DevTools Protocol (CDP) or WebDriver BiDi for managed/headless Chromium.
type CDPBrowserAdapter struct {
	transport BrowserTransportKind
	ws        *loopbackWSConn
	nextID    atomic.Int64
	callMu    sync.Mutex
	cmd       *exec.Cmd
	userData  string
	bidiCtx   string
	// broken is set once a call failed mid-frame; guarded by callMu.
	broken bool
}

// NewCDPBrowserAdapter connects to an existing loopback CDP WebSocket endpoint
// and installs the closed-Shadow-DOM piercing hook for subsequent navigations.
func NewCDPBrowserAdapter(ctx context.Context, wsURL string) (*CDPBrowserAdapter, error) {
	if err := ValidateLoopbackEndpoint(wsURL); err != nil {
		return nil, err
	}
	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	a := &CDPBrowserAdapter{
		transport: TransportCDP,
		ws:        ws,
	}
	if _, err := a.cdpCall(ctx, "Page.enable", nil); err != nil {
		_ = ws.close()
		return nil, err
	}
	if _, err := a.cdpCall(ctx, "Runtime.enable", nil); err != nil {
		_ = ws.close()
		return nil, err
	}
	if _, err := a.cdpCall(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": shadowHookScript,
	}); err != nil {
		_ = ws.close()
		return nil, err
	}
	_, _ = a.evalJSON(ctx, shadowHookScript)
	return a, nil
}

// NewBiDiBrowserAdapter connects to a loopback WebDriver BiDi WebSocket endpoint
// and maps DOM piercing and readback onto BrowserDOMAdapter. The endpoint must
// belong to a session that already exists, as the webSocketUrl of a WebDriver
// session does; Jarvis itself launches Chromium only over CDP.
func NewBiDiBrowserAdapter(ctx context.Context, wsURL, browsingContext string) (*CDPBrowserAdapter, error) {
	if err := ValidateLoopbackEndpoint(wsURL); err != nil {
		return nil, err
	}
	ws, err := dialLoopbackWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	a := &CDPBrowserAdapter{
		transport: TransportBiDi,
		ws:        ws,
		bidiCtx:   browsingContext,
	}
	if _, err := a.cdpCall(ctx, "script.addPreloadScript", map[string]any{
		"functionDeclaration": "() => { " + shadowHookScript + " }",
	}); err != nil {
		_ = ws.close()
		return nil, err
	}
	return a, nil
}

// LaunchHeadlessChromiumCDP starts a managed headless Chromium process with
// zero browser extensions installed, bound strictly to 127.0.0.1, and returns
// a connected CDPBrowserAdapter.
func LaunchHeadlessChromiumCDP(ctx context.Context, chromeBinary string) (*CDPBrowserAdapter, error) {
	if chromeBinary == "" {
		for _, candidate := range []string{
			"/usr/bin/google-chrome",
			"/usr/bin/google-chrome-stable",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		} {
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				chromeBinary = candidate
				break
			}
		}
	}
	if chromeBinary == "" {
		return nil, errors.New("headless chromium binary not found")
	}
	userData, err := os.MkdirTemp("", "jarvis-cdp-*")
	if err != nil {
		return nil, err
	}
	// Chromium's own sandbox stays on. It refuses to run as root without
	// --no-sandbox, and that refusal is the answer: this browser loads pages
	// Jarvis does not control.
	cmd := exec.Command(
		chromeBinary,
		"--headless=new",
		"--disable-gpu",
		"--disable-extensions",
		"--disable-default-apps",
		"--disable-sync",
		"--no-first-run",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir="+userData,
		"about:blank",
	)
	cmd.Env = childenv.Inherit()
	a := &CDPBrowserAdapter{transport: TransportCDP, cmd: cmd, userData: userData}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(userData))
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(err, os.RemoveAll(userData))
	}
	if err := a.connectLaunched(ctx, stderr); err != nil {
		_ = a.Close()
		return nil, err
	}
	return a, nil
}

// connectLaunched waits for the launched browser to name its endpoint and
// attaches to its first page.
func (a *CDPBrowserAdapter) connectLaunched(ctx context.Context, stderr io.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	endpoint := make(chan string, 1)
	go func() {
		defer close(endpoint)
		// Drained to the end, so a talkative browser never blocks on the pipe.
		br, found := bufio.NewReader(stderr), false
		for {
			line, err := br.ReadString('\n')
			if _, wsURL, ok := strings.Cut(line, "DevTools listening on "); ok && !found {
				found = true
				endpoint <- strings.TrimSpace(wsURL)
			}
			if err != nil {
				return
			}
		}
	}()
	var browserWS string
	select {
	case wsURL, ok := <-endpoint:
		if !ok {
			return errors.New("headless Chromium exited before opening its DevTools endpoint (it refuses to run as root)")
		}
		browserWS = wsURL
	case <-ctx.Done():
		return fmt.Errorf("waiting for the headless Chromium DevTools endpoint: %w", ctx.Err())
	}
	if err := ValidateLoopbackEndpoint(browserWS); err != nil {
		return err
	}
	u, err := url.Parse(browserWS)
	if err != nil {
		return err
	}
	pageWS, err := discoverPageWS(ctx, "http://"+u.Host+"/json")
	if err != nil {
		return err
	}
	attached, err := NewCDPBrowserAdapter(ctx, pageWS)
	if err != nil {
		return err
	}
	a.ws = attached.ws
	a.nextID.Store(attached.nextID.Load())
	return nil
}

func discoverPageWS(ctx context.Context, listURL string) (string, error) {
	if err := ValidateLoopbackEndpoint(listURL); err != nil {
		return "", err
	}
	transport := &http.Transport{Proxy: nil, DialContext: dialLoopback}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for range 20 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err == nil {
			var targets []struct {
				Type                 string `json:"type"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets)
			_ = resp.Body.Close()
			if decErr == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", errors.New("no page target found on headless Chromium")
}

func (a *CDPBrowserAdapter) Transport() BrowserTransportKind { return a.transport }

func (a *CDPBrowserAdapter) cdpCall(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	a.callMu.Lock()
	defer a.callMu.Unlock()
	id := a.nextID.Add(1)
	req := map[string]any{
		"id":     id,
		"method": method,
	}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.broken {
		return nil, fmt.Errorf("%s connection is closed after an earlier failure", a.transport)
	}
	// Cancellation interrupts the socket. The stream may then be cut inside a
	// frame, so the connection is not used again.
	stop := context.AfterFunc(ctx, func() { _ = a.ws.conn.SetDeadline(time.Unix(1, 0)) })
	fail := func(err error) (json.RawMessage, error) {
		stop()
		a.broken = true
		_ = a.ws.conn.Close()
		return nil, errors.Join(ctx.Err(), err)
	}
	defer func() {
		if !stop() && !a.broken {
			a.broken = true
			_ = a.ws.conn.Close()
		}
	}()
	if err := a.ws.writeFrame(0x1, raw); err != nil {
		return fail(err)
	}
	for {
		frame, err := a.ws.readText()
		if err != nil {
			return fail(err)
		}
		var env struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			// CDP sends an object; BiDi sends a code string beside a message.
			Error   json.RawMessage `json:"error"`
			Message string          `json:"message"`
		}
		if err := json.Unmarshal(frame, &env); err != nil {
			return fail(fmt.Errorf("unreadable %s message: %w", a.transport, err))
		}
		if env.ID != id {
			// Skip asynchronous CDP/BiDi events.
			continue
		}
		if len(env.Error) > 0 && string(env.Error) != "null" {
			return nil, fmt.Errorf("%s %s failed: %s %s", a.transport, method, env.Error, env.Message)
		}
		return env.Result, nil
	}
}

func (a *CDPBrowserAdapter) evalJSON(ctx context.Context, expr string) (json.RawMessage, error) {
	if a.transport == TransportBiDi {
		res, err := a.cdpCall(ctx, "script.evaluate", map[string]any{
			"expression":      "JSON.stringify(" + expr + ")",
			"target":          map[string]any{"context": a.bidiCtx},
			"awaitPromise":    true,
			"resultOwnership": "none",
		})
		if err != nil {
			return nil, err
		}
		var bidiResp struct {
			Type   string `json:"type"`
			Result struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"result"`
		}
		if err := json.Unmarshal(res, &bidiResp); err != nil {
			return nil, err
		}
		if bidiResp.Type != "success" || bidiResp.Result.Type != "string" {
			return nil, errors.New("bidi evaluation did not return a value")
		}
		return json.RawMessage(bidiResp.Result.Value), nil
	}

	res, err := a.cdpCall(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}
	var cdpResp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &cdpResp); err != nil {
		return nil, err
	}
	if cdpResp.ExceptionDetails != nil {
		return nil, fmt.Errorf("cdp evaluation exception: %s", cdpResp.ExceptionDetails.Text)
	}
	return cdpResp.Result.Value, nil
}

// Navigate navigates the headless Chromium page and waits for readyState.
func (a *CDPBrowserAdapter) Navigate(ctx context.Context, targetURL string) error {
	if a.transport == TransportBiDi {
		_, err := a.cdpCall(ctx, "browsingContext.navigate", map[string]any{
			"context": a.bidiCtx,
			"url":     targetURL,
			"wait":    "complete",
		})
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := a.cdpCall(ctx, "Page.navigate", map[string]any{"url": targetURL})
	if err != nil {
		return err
	}
	// The reply arrives once the new document is committed, or with the reason
	// it was not. A redirect may have changed the URL; the bridge checks that.
	var committed struct {
		ErrorText string `json:"errorText"`
	}
	if err := json.Unmarshal(res, &committed); err != nil {
		return err
	}
	if committed.ErrorText != "" {
		return fmt.Errorf("page did not load: %s", committed.ErrorText)
	}
	for {
		raw, err := a.evalJSON(ctx, `document.readyState`)
		if err == nil {
			var ready string
			if json.Unmarshal(raw, &ready) == nil && (ready == "interactive" || ready == "complete") {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("page did not finish loading: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// CaptureScreenshot returns PNG bytes of the current page for qualification evidence.
func (a *CDPBrowserAdapter) CaptureScreenshot(ctx context.Context) ([]byte, error) {
	method, params := "Page.captureScreenshot", map[string]any{"format": "png"}
	if a.transport == TransportBiDi {
		method, params = "browsingContext.captureScreenshot", map[string]any{"context": a.bidiCtx}
	}
	res, err := a.cdpCall(ctx, method, params)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data)
}

// CurrentURL asks the browser, not the page, which document the top frame holds.
func (a *CDPBrowserAdapter) CurrentURL(ctx context.Context) (string, error) {
	if a.transport == TransportBiDi {
		res, err := a.cdpCall(ctx, "browsingContext.getTree", map[string]any{"root": a.bidiCtx, "maxDepth": 0})
		if err != nil {
			return "", err
		}
		var tree struct {
			Contexts []struct {
				URL string `json:"url"`
			} `json:"contexts"`
		}
		if err := json.Unmarshal(res, &tree); err != nil {
			return "", err
		}
		if len(tree.Contexts) != 1 || tree.Contexts[0].URL == "" {
			return "", errors.New("bidi browsing context has no URL")
		}
		return tree.Contexts[0].URL, nil
	}
	res, err := a.cdpCall(ctx, "Page.getFrameTree", nil)
	if err != nil {
		return "", err
	}
	var tree struct {
		FrameTree struct {
			Frame struct {
				URL string `json:"url"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := json.Unmarshal(res, &tree); err != nil {
		return "", err
	}
	if tree.FrameTree.Frame.URL == "" {
		return "", errors.New("cdp page has no URL")
	}
	return tree.FrameTree.Frame.URL, nil
}

// checkFrame refuses a selector for a frame this adapter cannot reach. Without
// it the selector would silently be looked up in the top frame instead.
func checkFrame(sel DOMSelector, expectedOrigin string) error {
	if (sel.FrameID != nil && *sel.FrameID != 0) || (sel.FrameOrigin != "" && sel.FrameOrigin != expectedOrigin) {
		return ErrUnsupportedFrame
	}
	return nil
}

func (a *CDPBrowserAdapter) CurrentOrigin(ctx context.Context) (string, error) {
	u, err := a.CurrentURL(ctx)
	if err != nil {
		return "", err
	}
	return CanonicalOrigin(u)
}

func (a *CDPBrowserAdapter) QueryDOM(ctx context.Context, req DOMQueryRequest) (DOMQueryResult, error) {
	if err := checkFrame(req.Selector, req.ExpectedOrigin); err != nil {
		return DOMQueryResult{}, err
	}
	req.Budget = req.Budget.Clamped()
	payload, err := json.Marshal(req)
	if err != nil {
		return DOMQueryResult{}, err
	}
	expr := fmt.Sprintf(`((req) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== req.expected_origin) {
    return { origin, url, nodes: [], scanned_nodes: 0, truncated: false, halt_reason: "origin_changed" };
  }
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const maxDepth = Math.min(4, Math.max(1, req.budget.max_depth || 4));
  const maxNodes = Math.min(15000, Math.max(1, req.budget.max_nodes || 15000));
  const maxMs = Math.min(200, Math.max(1, req.budget.max_ms || 200));
  const t0 = performance.now();
  let scanned = 0;
  let truncated = false;
  const found = [];

%s
  const sel = req.selector || {};
  const css = sel.css_selector || "*";
  if (Array.isArray(sel.shadow_path) && sel.shadow_path.length > 0) {
    let roots = [{ node: document, depth: 0, closed: false }];
    for (const hostSel of sel.shadow_path) {
      const next = [];
      for (const r of roots) {
        if (scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; break; }
        for (const host of r.node.querySelectorAll(hostSel)) {
          if (++scanned > maxNodes) { truncated = true; break; }
          const sr = shadowOf(host);
          if (sr) next.push({ node: sr, depth: r.depth + 1, closed: r.closed || !host.shadowRoot });
        }
      }
      roots = next;
    }
    for (const r of roots) {
      for (const el of r.node.querySelectorAll(css)) {
        if (++scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; break; }
        if (matchesFilters(el, sel)) found.push({ el, depth: r.depth, closed: r.closed });
      }
    }
  } else {
    const seen = new Set();
    const visit = (root, depth, closed) => {
      if (truncated || seen.has(root) || depth > maxDepth) return;
      seen.add(root);
      let matches = [];
      try { matches = Array.from(root.querySelectorAll(css)); } catch (_) {}
      for (const el of matches) {
        if (++scanned > maxNodes || performance.now() - t0 > maxMs) { truncated = true; return; }
        if (matchesFilters(el, sel)) found.push({ el, depth, closed });
      }
      if (depth >= maxDepth) return;
      for (const el of root.querySelectorAll("*")) {
        if (++scanned > maxNodes || ((scanned & 255) === 0 && performance.now() - t0 > maxMs)) { truncated = true; return; }
        const sr = shadowOf(el);
        if (sr) visit(sr, depth + 1, closed || !el.shadowRoot);
      }
    };
    visit(document, 0, false);
  }

  const nodes = found.map((item, idx) => {
    const el = item.el;
    const tag = (el.localName || el.tagName || "").toLowerCase();
    const editable = ((tag === "input" || tag === "textarea" || tag === "select") && !el.disabled && !el.readOnly) || Boolean(el.isContentEditable);
    const val = typeof el.value === "string" ? el.value : (el.isContentEditable ? (el.textContent || "") : undefined);
    const node = {
      id: el.id || ("node-0-" + idx),
      tag,
      role: el.getAttribute("role") || tag,
      name: elName(el),
      shadow_depth: item.depth,
      in_closed_shadow: item.closed,
      frame_id: 0,
      frame_origin: origin,
      editable,
      disabled: Boolean(el.disabled),
    };
    if (val !== undefined) node.value = val;
    return node;
  });
  return { origin, url, nodes, scanned_nodes: scanned, truncated };
})(%s)`, selectorFilterScript, string(payload))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return DOMQueryResult{}, err
	}
	var out DOMQueryResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return DOMQueryResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) WriteDOM(ctx context.Context, req DOMWriteRequest) (DOMWriteResult, error) {
	if err := checkFrame(req.Selector, req.ExpectedOrigin); err != nil {
		return DOMWriteResult{}, err
	}
	req.Budget = req.Budget.Clamped()
	payload, err := json.Marshal(req)
	if err != nil {
		return DOMWriteResult{}, err
	}
	expr := fmt.Sprintf(`((req) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== req.expected_origin) {
    return { origin, url, written: false, readback_held: false, halt_reason: "origin_changed" };
  }
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const maxDepth = Math.min(4, Math.max(1, req.budget.max_depth || 4));
  const maxNodes = Math.min(15000, Math.max(1, req.budget.max_nodes || 15000));
  const maxMs = Math.min(200, Math.max(1, req.budget.max_ms || 200));
  const t0 = performance.now();
%s
  const sel = req.selector || {};
  const css = sel.css_selector || "*";
  const found = [];
  let scanned = 0;
  // An incomplete scan cannot show that the one match found is the only one.
  let truncated = false;
  const spend = () => {
    if (++scanned > maxNodes || performance.now() - t0 > maxMs) truncated = true;
    return !truncated;
  };
  const collect = (root) => {
    for (const el of root.querySelectorAll(css)) {
      if (!spend()) return;
      if (matchesFilters(el, sel)) found.push(el);
    }
  };

  if (Array.isArray(sel.shadow_path) && sel.shadow_path.length > 0) {
    let roots = [document];
    for (const hostSel of sel.shadow_path) {
      const next = [];
      for (const r of roots) {
        for (const host of r.querySelectorAll(hostSel)) {
          if (!spend()) break;
          const sr = shadowOf(host);
          if (sr) next.push(sr);
        }
      }
      roots = next;
    }
    for (const r of roots) collect(r);
  } else {
    const seen = new Set();
    const visit = (root, depth) => {
      if (seen.has(root) || depth > maxDepth || truncated) return;
      seen.add(root);
      collect(root);
      if (depth >= maxDepth) return;
      for (const el of root.querySelectorAll("*")) {
        if (!spend()) return;
        const sr = shadowOf(el);
        if (sr) visit(sr, depth + 1);
      }
    };
    visit(document, 0);
  }

  if (truncated || found.length !== 1) {
    return { origin, url, written: false, readback_held: false, halt_reason: "fill_error" };
  }
  const el = found[0];
  const tag = (el.localName || el.tagName || "").toLowerCase();
  const editable = ((tag === "input" || tag === "textarea" || tag === "select") && !el.disabled && !el.readOnly) || Boolean(el.isContentEditable);
  if (!editable) {
    return { origin, url, written: false, readback_held: false, halt_reason: "fill_error" };
  }
  const proto = tag === "textarea" ? HTMLTextAreaElement.prototype : tag === "select" ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
  const desc = Object.getOwnPropertyDescriptor(proto, "value");
  if (desc && typeof desc.set === "function" && !el.isContentEditable) {
    desc.set.call(el, req.value);
  } else if ("value" in el && !el.isContentEditable) {
    el.value = req.value;
  } else if (el.isContentEditable) {
    el.textContent = req.value;
  }
  el.dispatchEvent(new Event("input", { bubbles: true }));
  el.dispatchEvent(new Event("change", { bubbles: true }));

  const label = el.getAttribute("aria-label") || el.getAttribute("name") || el.id || css;
  const actual = typeof el.value === "string" ? el.value : (el.textContent || "");
  if (globalThis.__jarvisTrackedWrites) {
    globalThis.__jarvisTrackedWrites.set(el, { label, expected: req.value });
  }
  const held = !req.verify_readback || actual === req.value;
  const out = {
    origin,
    url,
    written: true,
    readback_held: held,
    checks: [{ label, held, expected_value: req.value, actual_value: actual }],
  };
  if (!held) out.halt_reason = "fill_error";
  return out;
})(%s)`, selectorFilterScript, string(payload))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return DOMWriteResult{}, err
	}
	var out DOMWriteResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return DOMWriteResult{}, err
	}
	return out, nil
}

func fileInputLocatorExpr(req DOMFileWriteRequest) (string, error) {
	locatorPayload, err := json.Marshal(struct {
		ExpectedOrigin string      `json:"expected_origin"`
		Selector       DOMSelector `json:"selector"`
		Budget         DOMBudget   `json:"budget"`
	}{
		ExpectedOrigin: req.ExpectedOrigin,
		Selector:       req.Selector,
		Budget:         req.Budget.Clamped(),
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`((req) => {
  if (location.origin !== req.expected_origin) return null;
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const maxDepth = Math.min(4, Math.max(1, req.budget.max_depth || 4));
  const maxNodes = Math.min(15000, Math.max(1, req.budget.max_nodes || 15000));
  const maxMs = Math.min(200, Math.max(1, req.budget.max_ms || 200));
  const t0 = performance.now();
%s
  const sel = req.selector || {};
  const css = sel.css_selector || 'input[type="file"]';
  const found = [];
  let scanned = 0;
  let truncated = false;
  const spend = () => {
    if (++scanned > maxNodes || performance.now() - t0 > maxMs) truncated = true;
    return !truncated;
  };
  const collect = (root) => {
    for (const el of root.querySelectorAll(css)) {
      if (!spend()) return;
      if (matchesFilters(el, sel)) found.push(el);
    }
  };
  if (Array.isArray(sel.shadow_path) && sel.shadow_path.length > 0) {
    let roots = [document];
    for (const hostSel of sel.shadow_path) {
      const next = [];
      for (const r of roots) {
        for (const host of r.querySelectorAll(hostSel)) {
          if (!spend()) break;
          const sr = shadowOf(host);
          if (sr) next.push(sr);
        }
      }
      roots = next;
    }
    for (const r of roots) collect(r);
  } else {
    const seen = new Set();
    const visit = (root, depth) => {
      if (seen.has(root) || depth > maxDepth || truncated) return;
      seen.add(root);
      collect(root);
      if (depth >= maxDepth) return;
      for (const el of root.querySelectorAll("*")) {
        if (!spend()) return;
        const sr = shadowOf(el);
        if (sr) visit(sr, depth + 1);
      }
    };
    visit(document, 0);
  }
  if (truncated || found.length !== 1) return null;
  const el = found[0];
  const tag = (el.localName || el.tagName || "").toLowerCase();
  const inputType = (el.getAttribute("type") || el.type || "").toLowerCase();
  if (tag !== "input" || inputType !== "file" || el.disabled) return null;
  return el;
})(%s)`, selectorFilterScript, string(locatorPayload)), nil
}

func (a *CDPBrowserAdapter) writeFileNotFound(ctx context.Context, expectedOrigin string) (DOMWriteResult, error) {
	curURL, err := a.CurrentURL(ctx)
	if err != nil {
		return DOMWriteResult{}, err
	}
	curOrigin, _ := CanonicalOrigin(curURL)
	halt := HaltFillError
	if curOrigin != expectedOrigin {
		halt = HaltOriginChanged
	}
	return DOMWriteResult{
		Origin:       curOrigin,
		URL:          curURL,
		Written:      false,
		ReadbackHeld: false,
		HaltReason:   halt,
	}, nil
}

func (a *CDPBrowserAdapter) WriteFile(ctx context.Context, req DOMFileWriteRequest) (DOMWriteResult, error) {
	if err := checkFrame(req.Selector, req.ExpectedOrigin); err != nil {
		return DOMWriteResult{}, err
	}
	if len(req.Files) == 0 {
		return DOMWriteResult{}, errors.New("browser file write requires at least one file path")
	}
	req.Budget = req.Budget.Clamped()
	locateExpr, err := fileInputLocatorExpr(req)
	if err != nil {
		return DOMWriteResult{}, err
	}
	if a.transport == TransportBiDi {
		return a.writeFileBiDi(ctx, req, locateExpr)
	}
	return a.writeFileCDP(ctx, req, locateExpr)
}

func (a *CDPBrowserAdapter) writeFileCDP(ctx context.Context, req DOMFileWriteRequest, locateExpr string) (DOMWriteResult, error) {
	res, err := a.cdpCall(ctx, "Runtime.evaluate", map[string]any{
		"expression":    locateExpr,
		"returnByValue": false,
		"awaitPromise":  false,
	})
	if err != nil {
		return DOMWriteResult{}, err
	}
	var evalResp struct {
		Result struct {
			Type     string `json:"type"`
			Subtype  string `json:"subtype"`
			ObjectID string `json:"objectId"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &evalResp); err != nil {
		return DOMWriteResult{}, err
	}
	if evalResp.ExceptionDetails != nil {
		return DOMWriteResult{}, fmt.Errorf("cdp file locator exception: %s", evalResp.ExceptionDetails.Text)
	}
	objectID := evalResp.Result.ObjectID
	if objectID == "" || evalResp.Result.Subtype == "null" {
		return a.writeFileNotFound(ctx, req.ExpectedOrigin)
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = a.cdpCall(releaseCtx, "Runtime.releaseObject", map[string]any{"objectId": objectID})
	}()

	if _, err := a.cdpCall(ctx, "DOM.enable", nil); err != nil {
		return DOMWriteResult{}, err
	}
	if _, err := a.cdpCall(ctx, "DOM.setFileInputFiles", map[string]any{
		"objectId": objectID,
		"files":    req.Files,
	}); err != nil {
		return DOMWriteResult{}, err
	}

	verifyRes, err := a.cdpCall(ctx, "Runtime.callFunctionOn", map[string]any{
		"objectId": objectID,
		"functionDeclaration": `function(expectedCount, expectedOrigin, verifyReadback) {
  const origin = location.origin;
  const url = location.href;
  const label = this.getAttribute("aria-label") || this.getAttribute("name") || this.id || "file_input";
  const count = this.files ? this.files.length : 0;
  const held = !verifyReadback || count === expectedCount;
  const out = {
    origin,
    url,
    written: count > 0,
    readback_held: held,
    checks: [{ label, held }],
  };
  if (origin !== expectedOrigin) {
    out.written = false;
    out.readback_held = false;
    out.halt_reason = "origin_changed";
  } else if (!out.written || !held) {
    out.halt_reason = "fill_error";
  }
  return out;
}`,
		"arguments": []map[string]any{
			{"value": len(req.Files)},
			{"value": req.ExpectedOrigin},
			{"value": req.VerifyReadback},
		},
		"returnByValue": true,
	})
	if err != nil {
		return DOMWriteResult{}, err
	}
	var callResp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(verifyRes, &callResp); err != nil {
		return DOMWriteResult{}, err
	}
	if callResp.ExceptionDetails != nil {
		return DOMWriteResult{}, fmt.Errorf("cdp file readback exception: %s", callResp.ExceptionDetails.Text)
	}
	var out DOMWriteResult
	if err := json.Unmarshal(callResp.Result.Value, &out); err != nil {
		return DOMWriteResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) writeFileBiDi(ctx context.Context, req DOMFileWriteRequest, locateExpr string) (DOMWriteResult, error) {
	res, err := a.cdpCall(ctx, "script.evaluate", map[string]any{
		"expression":      locateExpr,
		"target":          map[string]any{"context": a.bidiCtx},
		"awaitPromise":    false,
		"resultOwnership": "root",
	})
	if err != nil {
		return DOMWriteResult{}, err
	}
	var evalResp struct {
		Type   string `json:"type"`
		Result struct {
			Type     string `json:"type"`
			SharedID string `json:"sharedId"`
			Handle   string `json:"handle"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res, &evalResp); err != nil {
		return DOMWriteResult{}, err
	}
	if evalResp.Type != "success" || evalResp.Result.SharedID == "" {
		return a.writeFileNotFound(ctx, req.ExpectedOrigin)
	}
	sharedID := evalResp.Result.SharedID
	if evalResp.Result.Handle != "" {
		handle := evalResp.Result.Handle
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_, _ = a.cdpCall(releaseCtx, "script.disown", map[string]any{
				"handles": []string{handle},
				"target":  map[string]any{"context": a.bidiCtx},
			})
		}()
	}

	if _, err := a.cdpCall(ctx, "input.setFiles", map[string]any{
		"context": a.bidiCtx,
		"element": map[string]any{"sharedId": sharedID},
		"files":   req.Files,
	}); err != nil {
		return DOMWriteResult{}, err
	}

	verifyRes, err := a.cdpCall(ctx, "script.callFunction", map[string]any{
		"functionDeclaration": `function(expectedCount, expectedOrigin, verifyReadback) {
  const origin = location.origin;
  const url = location.href;
  const label = this.getAttribute("aria-label") || this.getAttribute("name") || this.id || "file_input";
  const count = this.files ? this.files.length : 0;
  const held = !verifyReadback || count === expectedCount;
  const out = {
    origin,
    url,
    written: count > 0,
    readback_held: held,
    checks: [{ label, held }],
  };
  if (origin !== expectedOrigin) {
    out.written = false;
    out.readback_held = false;
    out.halt_reason = "origin_changed";
  } else if (!out.written || !held) {
    out.halt_reason = "fill_error";
  }
  return JSON.stringify(out);
}`,
		"target": map[string]any{"context": a.bidiCtx},
		"this":   map[string]any{"sharedId": sharedID},
		"arguments": []map[string]any{
			{"type": "number", "value": len(req.Files)},
			{"type": "string", "value": req.ExpectedOrigin},
			{"type": "boolean", "value": req.VerifyReadback},
		},
		"awaitPromise":    false,
		"resultOwnership": "none",
	})
	if err != nil {
		return DOMWriteResult{}, err
	}
	var callResp struct {
		Type   string `json:"type"`
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(verifyRes, &callResp); err != nil {
		return DOMWriteResult{}, err
	}
	if callResp.Type != "success" || callResp.Result.Type != "string" {
		return DOMWriteResult{}, errors.New("bidi file readback did not return a value")
	}
	var out DOMWriteResult
	if err := json.Unmarshal([]byte(callResp.Result.Value), &out); err != nil {
		return DOMWriteResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) VerifyReadback(ctx context.Context, expectedOrigin string) (ReadbackResult, error) {
	originJSON, err := json.Marshal(expectedOrigin)
	if err != nil {
		return ReadbackResult{}, err
	}
	expr := fmt.Sprintf(`((expectedOrigin) => {
  const origin = location.origin;
  const url = location.href;
  if (origin !== expectedOrigin) {
    return { origin, url, all_held: false, checks: [], halt_reason: "origin_changed" };
  }
  const checks = [];
  const tracked = globalThis.__jarvisTrackedWrites;
  if (tracked && typeof tracked.forEach === "function") {
    tracked.forEach((meta, el) => {
      const actual = typeof el.value === "string" ? el.value : (el.textContent || "");
      checks.push({
        label: meta.label,
        held: actual === meta.expected,
        expected_value: meta.expected,
        actual_value: actual,
      });
    });
  }
  const allHeld = checks.every(c => c.held);
  const out = { origin, url, all_held: allHeld, checks };
  if (!allHeld) out.halt_reason = "fill_error";
  return out;
})(%s)`, string(originJSON))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return ReadbackResult{}, err
	}
	var out ReadbackResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return ReadbackResult{}, err
	}
	return out, nil
}

func (a *CDPBrowserAdapter) EvaluateFlowState(ctx context.Context, expectedOrigin string) (FlowStateSnapshot, error) {
	originJSON, err := json.Marshal(expectedOrigin)
	if err != nil {
		return FlowStateSnapshot{}, err
	}
	expr := fmt.Sprintf(`((expectedOrigin) => {
  const origin = location.origin;
  const url = location.href;
  const shadowOf = globalThis.__jarvisShadowRootOf || ((el) => el && el.shadowRoot || null);
  const roots = [];
  const seen = new Set();
  let scanned = 0;
  const visit = (root, depth) => {
    if (seen.has(root) || depth > 4) return;
    seen.add(root);
    roots.push(root);
    if (depth >= 4) return;
    for (const el of root.querySelectorAll("*")) {
      if (++scanned > 15000) throw new Error("flow scan exceeded its node budget");
      const sr = shadowOf(el);
      if (sr) visit(sr, depth + 1);
    }
  };
  visit(document, 0);

  let hasFinalSubmit = false;
  let advanceCount = 0;
  let advanceLabel = "";
  let authGate = "";
  let validationError = "";
  let hasFields = false;
  for (const r of roots) {
    if (r.querySelector("input, textarea, select")) hasFields = true;
    for (const btn of r.querySelectorAll("button, input[type='submit']")) {
      if (btn.disabled) continue;
      const txt = (btn.textContent || btn.value || btn.getAttribute("aria-label") || "").trim().toLowerCase();
      if (/^submit(\s+application|\s+order|\s+form)?$/.test(txt) || btn.getAttribute("data-final-submit") === "true") {
        hasFinalSubmit = true;
      } else if (/^(next|continue|save and continue)$/.test(txt)) {
        advanceCount++;
        advanceLabel = (btn.textContent || btn.value || "Next").trim();
      }
    }
    if (!authGate && r.querySelector("[data-captcha], .g-recaptcha, iframe[src*='captcha'], [data-mfa]")) {
      authGate = r.querySelector("[data-mfa]") ? "mfa" : "captcha";
    }
    if (!validationError) {
      const errEl = r.querySelector("[role='alert'], .validation-error");
      if (errEl && (errEl.textContent || "").trim()) {
        validationError = (errEl.textContent || "").trim().slice(0, 120);
      }
    }
  }

  const frame = {
    frame_id: 0,
    origin,
    missed_count: 0,
    file_missing: false,
    validation_error: validationError || undefined,
    auth_gate: authGate || undefined,
    has_final_submit: hasFinalSubmit,
    advance_count: advanceCount,
    advance_label: advanceLabel || undefined,
    step_signature: url.slice(0, 512),
    has_fields: hasFields,
  };
  let haltReason = "";
  let haltDetail = "";
  if (origin !== expectedOrigin) {
    haltReason = "origin_changed";
    haltDetail = "Stopped: tab navigated to a different site.";
  } else if (authGate) {
    haltReason = "mfa_or_captcha";
    haltDetail = "Stopped: verification or CAPTCHA requires manual action.";
  } else if (validationError) {
    haltReason = "validation_error";
    haltDetail = "Stopped: " + validationError;
  } else if (hasFinalSubmit) {
    haltReason = "final_submit";
    haltDetail = "Reached final Submit step. Review and submit manually.";
  }
  return {
    transport: "cdp",
    origin,
    url,
    step_count: 0,
    max_steps: 12,
    frames: [frame],
    halt_reason: haltReason || undefined,
    halt_detail: haltDetail || undefined,
  };
})(%s)`, string(originJSON))

	raw, err := a.evalJSON(ctx, expr)
	if err != nil {
		return FlowStateSnapshot{}, err
	}
	var out FlowStateSnapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		return FlowStateSnapshot{}, err
	}
	out.Transport = a.transport
	return out, nil
}

func (a *CDPBrowserAdapter) Close() error {
	var err error
	if a.ws != nil {
		err = a.ws.close()
	}
	if a.cmd != nil && a.cmd.Process != nil {
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
	}
	if a.userData != "" {
		// Chromium's helper processes may still be writing for a moment.
		var rmErr error
		for range 20 {
			if rmErr = os.RemoveAll(a.userData); rmErr == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		err = errors.Join(err, rmErr)
	}
	return err
}
