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

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// AXUpdateSource is an optional hook a computer.Desktop may implement to push
// accessibility element-table updates as they happen. The pinned
// computer.Client does not implement it, so with the native broker no push
// subscription exists and captures use the bounded waits below.
type AXUpdateSource interface {
	SubscribeAX(ctx context.Context) (<-chan computer.Observation, error)
}

// AXElementFingerprint computes a deterministic digest of the accessibility
// element table (ax.elements) without requiring screenshot pixel diffs.
// Recognized OCR text nodes (Source == "ocr_text") are excluded so local OCR
// additions or churn never invalidate accessibility fingerprints.
// Modeled on Freefall PR #3409 and PR #109.
func AXElementFingerprint(nodes []computer.Node) string {
	axNodes := capture.AccessibilityNodes(nodes)
	if len(axNodes) == 0 {
		return ""
	}
	h := sha256.New()
	sorted := make([]computer.Node, len(axNodes))
	copy(sorted, axNodes)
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

// Notify records a sanitized observation and wakes every waiter. Returns true if the AX
// element fingerprint changed relative to the previous observation.
func (w *AXWakeup) Notify(obs computer.Observation) bool {
	fp := AXElementFingerprint(obs.Nodes)
	w.mu.Lock()
	changed := w.latest == nil || fp != w.fingerprint
	cp := obs
	w.latest = &cp
	w.fingerprint = fp
	w.seq++
	close(w.notifyCh)
	w.notifyCh = make(chan struct{})
	w.mu.Unlock()
	return changed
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

// WaitNext blocks until any new Notify call arrives after the current sequence,
// or until ctx is done.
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
			if w.seq > startSeq && w.latest != nil {
				obs := *w.latest
				w.mu.Unlock()
				return obs, nil
			}
			ch = w.notifyCh
			w.mu.Unlock()
		}
	}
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
