package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// fakeAXClock is a deterministic manual clock for AXSettlePolicy unit tests.
type fakeAXClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeAXTimer
	created chan time.Duration
}

type fakeAXTimer struct {
	deadline time.Time
	ch       chan time.Time
	stopped  bool
}

func (t *fakeAXTimer) C() <-chan time.Time { return t.ch }
func (t *fakeAXTimer) Stop() bool {
	wasActive := !t.stopped
	t.stopped = true
	return wasActive
}

func newFakeAXClock() *fakeAXClock {
	return &fakeAXClock{
		now:     time.Unix(1_700_000_000, 0),
		created: make(chan time.Duration, 32),
	}
}

func (c *fakeAXClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeAXClock) NewTimer(d time.Duration) AXTimer {
	c.mu.Lock()
	t := &fakeAXTimer{
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	c.created <- d
	return t
}

func (c *fakeAXClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var active []*fakeAXTimer
	for _, t := range c.timers {
		if t.stopped {
			continue
		}
		if !t.deadline.After(now) {
			t.stopped = true
			t.ch <- now
			continue
		}
		active = append(active, t)
	}
	c.timers = active
	c.mu.Unlock()
}

func (c *fakeAXClock) waitTimer(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.created:
		return d
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AXSettlePolicy to arm timer")
		return 0
	}
}

func TestAXSettlePolicyFocusSettle50ms(t *testing.T) {
	clk := newFakeAXClock()
	policy := NewAXSettlePolicy(clk)
	wakeup := NewAXWakeup()

	start := clk.Now()
	type res struct {
		changed bool
		err     error
		elapsed time.Duration
	}
	done := make(chan res, 1)
	go func() {
		changed, err := policy.Wait(context.Background(), wakeup, wakeup.Seq(), "")
		done <- res{changed: changed, err: err, elapsed: clk.Now().Sub(start)}
	}()

	if d := clk.waitTimer(t); d != 50*time.Millisecond {
		t.Fatalf("initial timer = %v, want 50ms", d)
	}
	clk.Advance(10 * time.Millisecond)
	wakeup.NotifyEvent(computer.AXEvent{Kind: computer.AXEventFocusedElementChanged, Seq: 1})

	if d := clk.waitTimer(t); d != 50*time.Millisecond {
		t.Fatalf("post-focus timer = %v, want 50ms", d)
	}
	clk.Advance(50 * time.Millisecond)

	got := <-done
	if got.err != nil || !got.changed {
		t.Fatalf("Wait = (%v, %v), want (true, nil)", got.changed, got.err)
	}
	if got.elapsed != 60*time.Millisecond {
		t.Fatalf("elapsed = %v, want 60ms (10ms + 50ms quiet)", got.elapsed)
	}
}

func TestAXSettlePolicyValueSettle50ms(t *testing.T) {
	clk := newFakeAXClock()
	policy := NewAXSettlePolicy(clk)
	wakeup := NewAXWakeup()

	start := clk.Now()
	type res struct {
		changed bool
		err     error
		elapsed time.Duration
	}
	done := make(chan res, 1)
	go func() {
		changed, err := policy.Wait(context.Background(), wakeup, wakeup.Seq(), "")
		done <- res{changed: changed, err: err, elapsed: clk.Now().Sub(start)}
	}()

	_ = clk.waitTimer(t)
	clk.Advance(15 * time.Millisecond)
	wakeup.NotifyEvent(computer.AXEvent{Kind: computer.AXEventValueChanged, Seq: 1})
	if d := clk.waitTimer(t); d != 50*time.Millisecond {
		t.Fatalf("first value timer = %v, want 50ms", d)
	}

	clk.Advance(20 * time.Millisecond)
	wakeup.NotifyEvent(computer.AXEvent{Kind: computer.AXEventValueChanged, Seq: 2})
	if d := clk.waitTimer(t); d != 50*time.Millisecond {
		t.Fatalf("second value timer = %v, want 50ms", d)
	}

	clk.Advance(50 * time.Millisecond)
	got := <-done
	if got.err != nil || !got.changed {
		t.Fatalf("Wait = (%v, %v), want (true, nil)", got.changed, got.err)
	}
	if got.elapsed != 85*time.Millisecond {
		t.Fatalf("elapsed = %v, want 85ms (35ms + 50ms quiet)", got.elapsed)
	}
}

func TestAXSettlePolicySheetAndWindowOpeningGrace250ms(t *testing.T) {
	for _, kind := range []string{computer.AXEventSheetCreated, computer.AXEventWindowCreated} {
		t.Run(kind, func(t *testing.T) {
			clk := newFakeAXClock()
			policy := NewAXSettlePolicy(clk)
			wakeup := NewAXWakeup()

			start := clk.Now()
			type res struct {
				changed bool
				err     error
				elapsed time.Duration
			}
			done := make(chan res, 1)
			go func() {
				changed, err := policy.Wait(context.Background(), wakeup, wakeup.Seq(), "")
				done <- res{changed: changed, err: err, elapsed: clk.Now().Sub(start)}
			}()

			_ = clk.waitTimer(t)
			clk.Advance(20 * time.Millisecond)
			wakeup.NotifyEvent(computer.AXEvent{Kind: kind, Seq: 1})
			if d := clk.waitTimer(t); d != 250*time.Millisecond {
				t.Fatalf("grace timer = %v, want 250ms", d)
			}

			// A follow-up focus event must not shrink the remaining 250ms grace window.
			clk.Advance(20 * time.Millisecond)
			wakeup.NotifyEvent(computer.AXEvent{Kind: computer.AXEventFocusedElementChanged, Seq: 2})
			if d := clk.waitTimer(t); d != 230*time.Millisecond {
				t.Fatalf("remaining grace timer = %v, want 230ms", d)
			}

			clk.Advance(230 * time.Millisecond)
			got := <-done
			if got.err != nil || !got.changed {
				t.Fatalf("Wait = (%v, %v), want (true, nil)", got.changed, got.err)
			}
			if got.elapsed != 270*time.Millisecond {
				t.Fatalf("elapsed = %v, want 270ms (20ms + 250ms grace)", got.elapsed)
			}
		})
	}
}

func TestAXSettlePolicyMaxTimeout350ms(t *testing.T) {
	clk := newFakeAXClock()
	policy := NewAXSettlePolicy(clk)
	wakeup := NewAXWakeup()

	start := clk.Now()
	type res struct {
		changed bool
		err     error
		elapsed time.Duration
	}
	done := make(chan res, 1)
	go func() {
		changed, err := policy.Wait(context.Background(), wakeup, wakeup.Seq(), "")
		done <- res{changed: changed, err: err, elapsed: clk.Now().Sub(start)}
	}()

	_ = clk.waitTimer(t)
	// Keep the quiet window alive until t=150ms, then emit sheet_created
	// (150ms + 250ms = 400ms > 350ms max cap).
	for _, step := range []struct {
		advance time.Duration
		seq     uint64
		kind    string
		want    time.Duration
	}{
		{40 * time.Millisecond, 1, computer.AXEventValueChanged, 50 * time.Millisecond},
		{40 * time.Millisecond, 2, computer.AXEventValueChanged, 50 * time.Millisecond},
		{40 * time.Millisecond, 3, computer.AXEventValueChanged, 50 * time.Millisecond},
		{30 * time.Millisecond, 4, computer.AXEventSheetCreated, 200 * time.Millisecond},
	} {
		clk.Advance(step.advance)
		wakeup.NotifyEvent(computer.AXEvent{Kind: step.kind, Seq: step.seq})
		if d := clk.waitTimer(t); d != step.want {
			t.Fatalf("after %s (seq=%d): timer = %v, want %v", step.kind, step.seq, d, step.want)
		}
	}
	clk.Advance(200 * time.Millisecond)

	got := <-done
	if got.err != nil || !got.changed {
		t.Fatalf("Wait = (%v, %v), want (true, nil)", got.changed, got.err)
	}
	if got.elapsed != 350*time.Millisecond {
		t.Fatalf("elapsed = %v, want 350ms cap", got.elapsed)
	}
}

// TestHelperAXBrokerProcess is an in-binary fake native broker used by the
// integration tests below to exercise the real computer.Client over stdio.
func TestHelperAXBrokerProcess(t *testing.T) {
	if os.Getenv("JARVIS_TEST_AX_BROKER") != "1" {
		return
	}
	unsupported := os.Getenv("JARVIS_TEST_AX_UNSUPPORTED") == "1"
	failFirstObserve := os.Getenv("JARVIS_TEST_AX_FAIL_FIRST_OBSERVE") == "1"

	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 100, 80)))
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	var writeMu sync.Mutex
	writeJSON := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(raw, '\n'))
		writeMu.Unlock()
	}

	var obsSeq uint64
	var evSeq uint64
	balance := "$0.00"

	pushAX := func(sessionID string, epoch uint64, pid uint32, kind string) {
		evSeq++
		payload, _ := json.Marshal(computer.AXEvent{
			SessionID:   sessionID,
			Epoch:       epoch,
			PID:         pid,
			Kind:        kind,
			Seq:         evSeq,
			TimestampMS: uint64(time.Now().UnixMilli()),
		})
		writeJSON(map[string]any{
			"event":   computer.BrokerEventAX,
			"payload": json.RawMessage(payload),
		})
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var req struct {
			ID        string          `json:"id"`
			Op        string          `json:"op"`
			SessionID string          `json:"session_id"`
			RunID     string          `json:"run_id"`
			Epoch     uint64          `json:"epoch"`
			Payload   json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		switch req.Op {
		case "attach":
			writeJSON(map[string]any{
				"id": req.ID,
				"ok": true,
				"result": map[string]any{
					"session_id": "sess-broker-1",
					"epoch":      1,
					"mode":       "drive",
					"window": map[string]any{
						"pid":              4242,
						"window_id":        99,
						"title":            "Jarvis Bank — North Cooperative",
						"process_identity": "bank-demo",
						"bounds":           map[string]any{"x": 0, "y": 0, "width": 100, "height": 80},
						"foreground":       true,
						"scale":            1,
					},
				},
			})
		case "subscribe_ax":
			if unsupported {
				writeJSON(map[string]any{
					"id": req.ID,
					"ok": false,
					"error": map[string]any{
						"code":     "unsupported_platform",
						"message":  "AXObserver push notifications are only supported on macOS",
						"delivery": "not_sent",
					},
				})
				continue
			}
			writeJSON(map[string]any{
				"id":     req.ID,
				"ok":     true,
				"result": map[string]any{"subscribed": true, "pid": 4242},
			})
		case "unsubscribe_ax":
			writeJSON(map[string]any{
				"id":     req.ID,
				"ok":     true,
				"result": map[string]any{"subscribed": false},
			})
		case "observe":
			obsSeq++
			if failFirstObserve && obsSeq == 1 {
				writeJSON(map[string]any{
					"id": req.ID,
					"ok": false,
					"error": map[string]any{
						"code":     "observation_inconsistent",
						"message":  "window transitioning",
						"delivery": "not_sent",
					},
				})
				go func(sid string, ep uint64) {
					time.Sleep(5 * time.Millisecond)
					pushAX(sid, ep, 4242, computer.AXEventFocusedElementChanged)
				}(req.SessionID, req.Epoch)
				continue
			}
			now := uint64(time.Now().UnixMilli())
			writeJSON(map[string]any{
				"id": req.ID,
				"ok": true,
				"result": map[string]any{
					"observation_id": fmt.Sprintf("obs-%d", obsSeq),
					"epoch":          req.Epoch,
					"captured_at_ms": now,
					"tree_at_ms":     now,
					"complete":       true,
					"surface": map[string]any{
						"kind":             "os_window",
						"pid":              4242,
						"window_id":        99,
						"title":            "Jarvis Bank — North Cooperative",
						"process_identity": "bank-demo",
						"bounds":           map[string]any{"x": 0, "y": 0, "width": 100, "height": 80},
						"foreground":       true,
						"scale":            1,
					},
					"nodes": []map[string]any{
						{
							"id": "n-search", "role": "button", "name": "Search",
							"bounds":  map[string]any{"x": 0, "y": 20, "width": 100, "height": 15},
							"enabled": true, "editable": false, "actions": []string{"press"},
							"handle": map[string]any{"kind": "os_path", "path": []uint32{0}},
						},
						{
							"id": "n-balance", "role": "text_field", "name": "Balance", "value": balance,
							"bounds":  map[string]any{"x": 0, "y": 40, "width": 100, "height": 15},
							"enabled": true, "editable": false, "actions": []string{},
							"handle": map[string]any{"kind": "os_path", "path": []uint32{1}},
						},
					},
					"screenshot": map[string]any{
						"mime_type": "image/png",
						"base64":    pngB64,
						"width":     100,
						"height":    80,
					},
				},
			})
		case "resolve":
			writeJSON(map[string]any{
				"id": req.ID,
				"ok": true,
				"result": map[string]any{
					"target_id": "n-search",
					"node": map[string]any{
						"id": "n-search", "role": "button", "name": "Search",
						"bounds":  map[string]any{"x": 0, "y": 20, "width": 100, "height": 15},
						"enabled": true, "editable": false, "actions": []string{"press"},
						"handle": map[string]any{"kind": "os_path", "path": []uint32{0}},
					},
				},
			})
		case "approve":
			writeJSON(map[string]any{
				"id":     req.ID,
				"ok":     true,
				"result": map[string]any{"approval_id": "approval-1"},
			})
		case "act":
			var a computer.Action
			_ = json.Unmarshal(req.Payload, &a)
			balance = "$42.50"
			writeJSON(map[string]any{
				"id": req.ID,
				"ok": true,
				"result": map[string]any{
					"action_id":        a.ActionID,
					"delivery":         "sent",
					"dispatched_at_ms": uint64(time.Now().UnixMilli()),
					"verified":         true,
				},
			})
			go func(sid string, ep uint64) {
				time.Sleep(5 * time.Millisecond)
				pushAX(sid, ep, 4242, computer.AXEventValueChanged)
			}(req.SessionID, req.Epoch)
		case "detach":
			writeJSON(map[string]any{
				"id":     req.ID,
				"ok":     true,
				"result": map[string]any{"epoch": req.Epoch + 1},
			})
		default:
			writeJSON(map[string]any{
				"id":     req.ID,
				"ok":     true,
				"result": map[string]any{},
			})
		}
	}
	os.Exit(0)
}

func startTestAXBrokerClient(t *testing.T, extraEnv ...string) (*computer.Client, computer.Session) {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "fake-broker.sh")
	var envExports bytes.Buffer
	envExports.WriteString("export JARVIS_TEST_AX_BROKER=1\n")
	for _, kv := range extraEnv {
		fmt.Fprintf(&envExports, "export %s\n", kv)
	}
	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestHelperAXBrokerProcess$\n", envExports.String(), os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client, err := computer.Start(ctx, wrapper)
	if err != nil {
		t.Fatalf("computer.Start: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	sess, err := client.Attach(ctx, "run-ax-1", 4242, nil)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	return client, sess
}

func TestComputerClientAXWakeupAndRunCompiledSettle(t *testing.T) {
	client, sess := startTestAXBrokerClient(t, "JARVIS_TEST_AX_FAIL_FIRST_OBSERVE=1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := t.TempDir()
	evidenceDir := filepath.Join(root, "evidence")
	binding := testBankBinding(t)
	contract, err := defaultDiscoveryContract()
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := newDiscoveryRecorder(evidenceDir, binding, contract, sess, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Finish(computer.RunResult{}, nil) })

	privacy := computer.PrivacyPolicy{PID: sess.Window.PID, WindowID: sess.Window.ID}
	entry := &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		session:   sess,
		view:      RunView{RunID: sess.RunID, EvidenceDir: evidenceDir, DiscoveryProgress: &DiscoveryProgress{}},
	}
	exec := &discoveryExecutor{
		desktop:    client,
		session:    sess,
		privacy:    privacy,
		binding:    binding,
		unattended: true,
		task:       "click search",
		clean:      func(s string) string { return s },
		entry:      entry,
		recorder:   recorder,
		record:     recorder.Record,
		frameGate:  newLumaFrameGate(),
		clocks:     &discoveryClocks{},
		targets:    map[string]workflow.Selector{},
	}

	// 1. startAXWakeup must establish a live subscription with x.axPushed == true.
	exec.startAXWakeup(ctx)
	if !exec.axPushed {
		t.Fatal("expected x.axPushed == true with updated computer.Client")
	}

	// 2. observeWithAXWakeup must wake early on the pushed ax_event instead of
	//    sleeping for the full 100ms retry timeout.
	t0 := time.Now()
	obs, err := observeWithAXWakeup(ctx, client, sess, privacy, exec.wakeup)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("observeWithAXWakeup: %v", err)
	}
	if obs.ID == "" {
		t.Fatal("expected non-empty observation after retry wakeup")
	}
	if elapsed >= 90*time.Millisecond {
		t.Fatalf("observeWithAXWakeup took %v; expected early wakeup (< 90ms) from pushed AX event", elapsed)
	}
	exec.last = &obs

	// 3. runCompiled must run post-action AXSettlePolicy and trigger a fresh capture.
	beforeObsID := obs.ID
	res := exec.runStep(ctx, discoveryStepArgs{
		Kind:       "click",
		Name:       "search",
		Rationale:  "click search button",
		Strategies: []workflow.Selector{{Role: "button", Name: "Search"}},
	})
	if res.IsError {
		t.Fatalf("runStep failed: %s", res.Text)
	}
	if exec.last == nil || exec.last.ID == beforeObsID {
		t.Fatalf("expected fresh post-settle capture after runCompiled, got obs=%+v", exec.last)
	}
	var gotBalance string
	for _, n := range exec.last.Nodes {
		if n.ID == "n-balance" && n.Value != nil {
			gotBalance = *n.Value
		}
	}
	if gotBalance != "$42.50" {
		t.Fatalf("post-settle balance = %q, want $42.50", gotBalance)
	}
}

func TestComputerClientUnsupportedPlatformFallsBackCleanly(t *testing.T) {
	client, sess := startTestAXBrokerClient(t, "JARVIS_TEST_AX_UNSUPPORTED=1")

	exec := &discoveryExecutor{
		desktop: client,
		session: sess,
		privacy: computer.PrivacyPolicy{PID: sess.Window.PID, WindowID: sess.Window.ID},
	}
	exec.startAXWakeup(context.Background())
	if exec.axPushed {
		t.Fatal("expected x.axPushed == false when broker returns unsupported_platform")
	}

	// Verify SubscribeAXEvents returns the structured BrokerError and broker stays usable.
	_, err := client.SubscribeAXEvents(context.Background(), sess)
	var brokerErr *computer.BrokerError
	if !errors.As(err, &brokerErr) || brokerErr.Code != "unsupported_platform" {
		t.Fatalf("SubscribeAXEvents err = %v, want BrokerError unsupported_platform", err)
	}
	if _, err := client.Observe(context.Background(), sess); err != nil {
		t.Fatalf("Observe failed after unsupported_platform subscribe_ax: %v", err)
	}
}
