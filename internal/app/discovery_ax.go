package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// AXUpdateSource is an optional hook a computer.Desktop may implement to push
// accessibility updates as they happen.
type AXUpdateSource interface {
	SubscribeAX(ctx context.Context) (<-chan computer.Observation, error)
}

// AXEventSource is an optional hook a computer.Desktop may implement to stream
// lightweight native accessibility events with notification kind metadata.
type AXEventSource interface {
	SubscribeAXEvents(ctx context.Context, s computer.Session) (<-chan computer.AXEvent, error)
}

const (
	// DefaultAXQuietWindow is the quiet period required after a normal focus or
	// value change before settling.
	DefaultAXQuietWindow = 50 * time.Millisecond
	// DefaultAXSheetGraceWindow is the extended grace period honored when a sheet
	// or window opens so dialog animations finish before capture.
	DefaultAXSheetGraceWindow = 250 * time.Millisecond
	// DefaultAXMaxWait caps total post-action settle wait even for chatty apps.
	DefaultAXMaxWait = 350 * time.Millisecond

	axWakeupEventRingCap = 64
)

type axEventRecord struct {
	seq  uint64
	kind string
}

// AXTimer abstracts time.Timer for deterministic AXSettlePolicy tests.
type AXTimer interface {
	C() <-chan time.Time
	Stop() bool
}

// AXClock abstracts wall-clock reads and timers for AXSettlePolicy.
type AXClock interface {
	Now() time.Time
	NewTimer(d time.Duration) AXTimer
}

type realAXTimer struct{ t *time.Timer }

func (r realAXTimer) C() <-chan time.Time { return r.t.C }
func (r realAXTimer) Stop() bool          { return r.t.Stop() }

type realAXClock struct{}

func (realAXClock) Now() time.Time                   { return time.Now() }
func (realAXClock) NewTimer(d time.Duration) AXTimer { return realAXTimer{t: time.NewTimer(d)} }

// AXSettlePolicy evaluates event-driven post-action UI settle windows using
// native AXObserver notifications (50ms quiet window, 250ms sheet/window grace,
// 350ms max cap).
type AXSettlePolicy struct {
	QuietWindow      time.Duration
	SheetGraceWindow time.Duration
	MaxWait          time.Duration
	Clock            AXClock
}

// NewAXSettlePolicy returns an AXSettlePolicy with default timing windows and
// the provided clock (or the system clock when clock is nil).
func NewAXSettlePolicy(clock AXClock) *AXSettlePolicy {
	if clock == nil {
		clock = realAXClock{}
	}
	return &AXSettlePolicy{
		QuietWindow:      DefaultAXQuietWindow,
		SheetGraceWindow: DefaultAXSheetGraceWindow,
		MaxWait:          DefaultAXMaxWait,
		Clock:            clock,
	}
}

func (p *AXSettlePolicy) effective() (quiet, sheetGrace, maxWait time.Duration, clock AXClock) {
	quiet = DefaultAXQuietWindow
	sheetGrace = DefaultAXSheetGraceWindow
	maxWait = DefaultAXMaxWait
	clock = realAXClock{}
	if p == nil {
		return
	}
	if p.QuietWindow > 0 {
		quiet = p.QuietWindow
	}
	if p.SheetGraceWindow > 0 {
		sheetGrace = p.SheetGraceWindow
	}
	if p.MaxWait > 0 {
		maxWait = p.MaxWait
	}
	if p.Clock != nil {
		clock = p.Clock
	}
	return
}

func clampTime(t, maxTime time.Time) time.Time {
	if t.After(maxTime) {
		return maxTime
	}
	return t
}

func isOpeningAXEvent(kind string) bool {
	return kind == computer.AXEventSheetCreated || kind == computer.AXEventWindowCreated
}

// Wait blocks until the pushed accessibility stream has been quiet for
// QuietWindow (or SheetGraceWindow after a sheet_created/window_created event),
// bounded by MaxWait or ctx cancellation. Returns changed=true when at least
// one accessibility event or fingerprint change was observed since sinceSeq.
func (p *AXSettlePolicy) Wait(ctx context.Context, wakeup *AXWakeup, sinceSeq uint64, prevFingerprint string) (bool, error) {
	if wakeup == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	quiet, sheetGrace, maxWait, clock := p.effective()
	start := clock.Now()
	maxDeadline := start.Add(maxWait)
	quietDeadline := clampTime(start.Add(quiet), maxDeadline)
	var graceDeadline time.Time
	changed := false

	kinds, cursorSeq, fpChanged, ch := wakeup.eventsSince(sinceSeq, prevFingerprint)
	if len(kinds) > 0 || fpChanged {
		changed = true
		quietDeadline = clampTime(start.Add(quiet), maxDeadline)
		for _, k := range kinds {
			if isOpeningAXEvent(k) {
				g := clampTime(start.Add(sheetGrace), maxDeadline)
				if g.After(graceDeadline) {
					graceDeadline = g
				}
			}
		}
	}

	for {
		deadline := quietDeadline
		if graceDeadline.After(deadline) {
			deadline = graceDeadline
		}
		if deadline.After(maxDeadline) {
			deadline = maxDeadline
		}
		remaining := deadline.Sub(clock.Now())
		if remaining <= 0 {
			return changed, nil
		}
		timer := clock.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return changed, ctx.Err()
		case <-timer.C():
			return changed, nil
		case <-ch:
			timer.Stop()
			now := clock.Now()
			kinds, nextSeq, fpNow, nextCh := wakeup.eventsSince(cursorSeq, prevFingerprint)
			ch = nextCh
			if len(kinds) > 0 || fpNow {
				cursorSeq = nextSeq
				changed = true
				quietDeadline = clampTime(now.Add(quiet), maxDeadline)
				for _, k := range kinds {
					if isOpeningAXEvent(k) {
						g := clampTime(now.Add(sheetGrace), maxDeadline)
						if g.After(graceDeadline) {
							graceDeadline = g
						}
					}
				}
			}
		}
	}
}

// AXElementFingerprint computes a deterministic digest of the accessibility
// element table (ax.elements) without requiring screenshot pixel diffs.
// Modeled on Freefall PR #3409 and PR #109.
func AXElementFingerprint(nodes []computer.Node) string {
	if len(nodes) == 0 {
		return ""
	}
	h := sha256.New()
	sorted := make([]computer.Node, len(nodes))
	copy(sorted, nodes)
	slices.SortFunc(sorted, func(a, b computer.Node) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Role, b.Role); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	for _, n := range sorted {
		val := ""
		if n.Value != nil {
			val = *n.Value
		}
		idAttr := ""
		if n.Identifier != nil {
			idAttr = *n.Identifier
		}
		fmt.Fprintf(h, "%q|%q|%q|%q|%q|%t|%t", n.ID, n.Role, n.Name, val, idAttr, n.Enabled, n.Editable)
		if n.ToggleState != nil {
			fmt.Fprintf(h, "|toggle=%q", *n.ToggleState)
		}
		if n.Bounds != nil {
			fmt.Fprintf(h, "|%.1f,%.1f,%.1f,%.1f", n.Bounds.X, n.Bounds.Y, n.Bounds.Width, n.Bounds.Height)
		}
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AXWakeup broadcasts accessibility element-table updates to any pending
// Observe or step_done settle checks so they wake immediately instead of
// sleeping on fixed 100ms polling intervals.
type AXWakeup struct {
	mu          sync.Mutex
	latest      *computer.Observation
	lastEvent   *computer.AXEvent
	events      []axEventRecord
	fingerprint string
	seq         uint64
	notifyCh    chan struct{}
}

// NewAXWakeup constructs an empty AXWakeup hub.
func NewAXWakeup() *AXWakeup {
	return &AXWakeup{
		notifyCh: make(chan struct{}),
	}
}

func (w *AXWakeup) recordEventLocked(kind string) {
	w.seq++
	if len(w.events) >= axWakeupEventRingCap {
		copy(w.events, w.events[1:])
		w.events[len(w.events)-1] = axEventRecord{seq: w.seq, kind: kind}
	} else {
		w.events = append(w.events, axEventRecord{seq: w.seq, kind: kind})
	}
	close(w.notifyCh)
	w.notifyCh = make(chan struct{})
}

// Notify records a sanitized observation and wakes every waiter. Returns true if the AX
// element fingerprint changed relative to the previous observation.
func (w *AXWakeup) Notify(obs computer.Observation) bool {
	fp := AXElementFingerprint(obs.Nodes)
	w.mu.Lock()
	changed := w.latest == nil || fp != w.fingerprint
	cp := obs
	w.latest = &cp
	w.fingerprint = fp
	w.recordEventLocked("")
	w.mu.Unlock()
	return changed
}

// NotifyEvent records a lightweight pushed accessibility notification and wakes
// every waiter without touching the latest observation tree.
func (w *AXWakeup) NotifyEvent(ev computer.AXEvent) {
	w.mu.Lock()
	cp := ev
	w.lastEvent = &cp
	w.recordEventLocked(ev.Kind)
	w.mu.Unlock()
}

// Seq returns the monotonic notification sequence number.
func (w *AXWakeup) Seq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

// eventsSince returns the notification kinds recorded after sinceSeq, the
// current sequence number, whether the latest observation fingerprint differs
// from prevFingerprint, and the next wakeup channel.
func (w *AXWakeup) eventsSince(sinceSeq uint64, prevFingerprint string) ([]string, uint64, bool, <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var kinds []string
	for _, rec := range w.events {
		if rec.seq > sinceSeq {
			kinds = append(kinds, rec.kind)
		}
	}
	fpChanged := w.latest != nil && prevFingerprint != "" && w.fingerprint != prevFingerprint
	return kinds, w.seq, fpChanged, w.notifyCh
}

// Latest returns the most recently notified observation and its AX element
// fingerprint.
func (w *AXWakeup) Latest() (computer.Observation, string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.latest == nil {
		return computer.Observation{}, "", false
	}
	return *w.latest, w.fingerprint, true
}

// WaitForChange blocks until an AX update arrives whose element fingerprint
// differs from prevFingerprint (and satisfies predicate when non-nil), or until
// ctx is done. It never sleeps on fixed polling intervals.
func (w *AXWakeup) WaitForChange(ctx context.Context, prevFingerprint string, predicate func(computer.Observation) bool) (computer.Observation, bool, error) {
	for {
		w.mu.Lock()
		if w.latest != nil && w.fingerprint != prevFingerprint {
			obs := *w.latest
			if predicate == nil || predicate(obs) {
				w.mu.Unlock()
				return obs, true, nil
			}
		}
		ch := w.notifyCh
		w.mu.Unlock()

		select {
		case <-ctx.Done():
			return computer.Observation{}, false, ctx.Err()
		case <-ch:
		}
	}
}

// WaitNext blocks until any new Notify or NotifyEvent call arrives after the
// current sequence, or until ctx is done.
func (w *AXWakeup) WaitNext(ctx context.Context) (computer.Observation, error) {
	w.mu.Lock()
	startSeq := w.seq
	ch := w.notifyCh
	w.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return computer.Observation{}, ctx.Err()
		case <-ch:
			w.mu.Lock()
			if w.seq > startSeq {
				var obs computer.Observation
				if w.latest != nil {
					obs = *w.latest
				}
				w.mu.Unlock()
				return obs, nil
			}
			ch = w.notifyCh
			w.mu.Unlock()
		}
	}
}

// AttachAXEventSource subscribes to an optional AXEventSource on desktop for
// session and pumps lightweight pushed AXEvents into wakeup until ctx is
// cancelled or the source closes. Returns true if a push subscription was
// established.
func AttachAXEventSource(ctx context.Context, desktop any, session computer.Session, wakeup *AXWakeup) bool {
	if wakeup == nil || session.ID == "" {
		return false
	}
	src, ok := desktop.(AXEventSource)
	if !ok {
		return false
	}
	ch, err := src.SubscribeAXEvents(ctx, session)
	if err != nil || ch == nil {
		return false
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				wakeup.NotifyEvent(ev)
			}
		}
	}()
	return true
}

// AttachAXSource subscribes to an optional AXUpdateSource on desktop and pumps
// sanitized observations into wakeup until ctx is cancelled or the source
// closes. Returns true if a push subscription was established.
func AttachAXSource(ctx context.Context, desktop any, privacy computer.PrivacyPolicy, wakeup *AXWakeup) bool {
	if wakeup == nil {
		return false
	}
	src, ok := desktop.(AXUpdateSource)
	if !ok {
		return false
	}
	ch, err := src.SubscribeAX(ctx)
	if err != nil || ch == nil {
		return false
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case raw, ok := <-ch:
				if !ok {
					return
				}
				sanitized, err := computer.Sanitize(raw, privacy)
				if err != nil {
					continue
				}
				wakeup.Notify(sanitized)
			}
		}
	}()
	return true
}

// observeWithAXWakeup captures a sanitized observation, retrying a failed
// capture twice. Between attempts it waits at most 100ms, or less when a pushed
// accessibility update arrives. A pushed update only shortens the wait: the
// result is always a fresh capture of the session, never the pushed tree.
func observeWithAXWakeup(ctx context.Context, observer reconciliationObserver, s computer.Session, privacy computer.PrivacyPolicy, wakeup *AXWakeup) (computer.Observation, error) {
	if wakeup == nil {
		wakeup = NewAXWakeup()
	}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			c, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			_, _ = wakeup.WaitNext(c)
			cancel()
		}
		if err := ctx.Err(); err != nil {
			return computer.Observation{}, err
		}
		c, cancel := context.WithTimeout(ctx, 8*time.Second)
		raw, err := observer.Observe(c, s)
		cancel()
		if err != nil {
			last = err
			continue
		}
		return computer.Sanitize(raw, privacy)
	}
	return computer.Observation{}, last
}
