package decide

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrAuth is returned (wrapped) by a backend whose credentials were rejected or
// whose account has no credit. The Router treats the backend as unavailable for
// the rest of the process; retrying cannot help.
var ErrAuth = errors.New("decide: backend credentials rejected")

// RouterAnswer is the Router's merged result. Answer.Slots carry each slot's
// reading with Detail "backend=<name>"; SlotBackend repeats that as a map for
// callers that do not want to parse Detail.
type RouterAnswer struct {
	Answer
	// SlotBackend maps slot name to the backend whose reading it is. A slot no
	// backend was asked about has no entry.
	SlotBackend map[string]string `json:"slot_backend,omitempty"`
	// SlotAttempts records every primary backend's sanitized reading per slot
	// in the order backends were evaluated.
	SlotAttempts map[string][]SlotReading `json:"slot_attempts,omitempty"`
	// ShadowCostUSD is what the shadow backend cost; it is not part of CostUSD.
	ShadowCostUSD float64 `json:"shadow_cost_usd,omitzero"`
}

// Router asks backends in order, passing each only the slots earlier backends
// did not answer. It implements Decider.
type Router struct {
	// Shadow, when set, is asked the whole question alongside the primary
	// chain. Its answers never reach the result; they only drive OnDisagree.
	Shadow Backend
	// ShadowSample, when set, picks the questions the shadow is asked: false
	// leaves RouterAnswer.Shadow nil, as if no shadow were configured, so an
	// unsampled question is "not asked", never a failure. It is called after
	// Shadow.Serves, on the caller's goroutine, and a true return is always
	// followed by exactly one Shadow.Decide call, so it may reserve a slot that
	// the shadow releases when its call ends. A panic is contained and counts
	// as false and as a shadow error.
	ShadowSample func(Question) bool
	// OnDisagree is called once per slot where the shadow's reading differs
	// from the result's. It runs on the caller's goroutine; a panic is contained.
	OnDisagree func(task, slot string, primary, shadow SlotReading)
	// Timeout, when positive, bounds the whole Decide call in addition to ctx.
	Timeout time.Duration
	// ShadowGrace, when positive, bounds how long Route waits for the shadow
	// backend after the primary chain completes before canceling it and
	// recording Unavailable.
	ShadowGrace time.Duration

	backends       []Backend
	mu             sync.Mutex
	disabled       map[int]bool
	shadowDisabled atomic.Bool
	shadowErrors   atomic.Int64
}

var _ Decider = (*Router)(nil)

// NewRouter returns a Router over backends, asked in the order given.
func NewRouter(backends ...Backend) *Router {
	return &Router{backends: append([]Backend(nil), backends...), disabled: map[int]bool{}}
}

// ShadowErrors counts shadow calls that failed or whose answer was unusable.
func (r *Router) ShadowErrors() int64 { return r.shadowErrors.Load() }

// Backends names the chain's backends in the order they are asked. The shadow
// is not part of the chain.
func (r *Router) Backends() []string {
	out := make([]string, len(r.backends))
	for i, b := range r.backends {
		out[i] = b.Name()
	}
	return out
}

// PrimaryBackends returns a shallow copy of the primary chain's backends.
func (r *Router) PrimaryBackends() []Backend {
	return append([]Backend(nil), r.backends...)
}

// BackendByName returns the first backend in the primary chain (or Shadow)
// whose Name matches name, or nil if none matches.
func (r *Router) BackendByName(name string) Backend {
	if name == "" {
		return nil
	}
	for _, b := range r.backends {
		if b.Name() == name {
			return b
		}
	}
	if r.Shadow != nil && r.Shadow.Name() == name {
		return r.Shadow
	}
	return nil
}

// Decide implements Decider.
func (r *Router) Decide(ctx context.Context, q Question) (Answer, error) {
	ra, err := r.Route(ctx, q)
	return ra.Answer, err
}

func (r *Router) isDisabled(i int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disabled[i]
}

func (r *Router) disable(i int) {
	r.mu.Lock()
	r.disabled[i] = true
	r.mu.Unlock()
}

// call runs one backend, containing a panic as an error.
func call(ctx context.Context, b Backend, q Question) (ans Answer, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("decide: backend %q panicked", b.Name())
		}
	}()
	return b.Decide(ctx, q)
}

func errDetail(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrAuth):
		return "auth"
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return "deadline"
	default:
		return "error"
	}
}

func cleanCost(c float64) float64 {
	if math.IsNaN(c) || math.IsInf(c, 0) || c < 0 {
		return 0
	}
	return c
}

// sanitize enforces the Reading contract on a backend's claim: an Answered
// value must be one of the slot's options (Rule 7), calibration must carry at
// most one backend pointer with finite [0, 1] scores and in-option conformal
// members, and nothing else carries a value or calibration.
func sanitize(s Slot, rd SlotReading, present bool) SlotReading {
	if !present {
		return SlotReading{Reading: Failed, Detail: "missing_slot"}
	}
	switch rd.Reading {
	case Answered:
		if checkValue(s, rd.Value) != nil {
			return SlotReading{Reading: Failed, Detail: "invalid_value"}
		}
		if rd.Lappi != nil && rd.Jev != nil {
			return SlotReading{Reading: Failed, Detail: "invalid_calibration"}
		}
		out := SlotReading{
			Reading: Answered,
			Value:   rd.Value,
			Detail:  rd.Detail,
		}
		if rd.Lappi != nil {
			if math.IsNaN(rd.Lappi.Score) || math.IsInf(rd.Lappi.Score, 0) || rd.Lappi.Score < 0 || rd.Lappi.Score > 1 {
				return SlotReading{Reading: Failed, Detail: "invalid_calibration"}
			}
			for _, m := range rd.Lappi.ConformalSet {
				if checkValue(s, m) != nil {
					return SlotReading{Reading: Failed, Detail: "invalid_calibration"}
				}
			}
			var clonedSet []string
			if rd.Lappi.ConformalSet != nil {
				clonedSet = append([]string(nil), rd.Lappi.ConformalSet...)
			}
			out.Lappi = &LappiCalib{
				Score:        rd.Lappi.Score,
				ConformalSet: clonedSet,
			}
		}
		if rd.Jev != nil {
			if math.IsNaN(rd.Jev.Probability) || math.IsInf(rd.Jev.Probability, 0) || rd.Jev.Probability < 0 || rd.Jev.Probability > 1 {
				return SlotReading{Reading: Failed, Detail: "invalid_calibration"}
			}
			out.Jev = &JevCalib{Probability: rd.Jev.Probability}
		}
		return out
	case NotAsked:
		return SlotReading{Reading: NotAsked, NotAskedReason: rd.NotAskedReason, Detail: rd.Detail}
	case Abstained, Refused, Failed, Unavailable:
		return SlotReading{Reading: rd.Reading, Detail: rd.Detail}
	default:
		return SlotReading{Reading: Failed, Detail: "unknown_reading"}
	}
}

type shadowResult struct {
	ans Answer
	err error
}

// authDisabler is an optional interface implemented by backends (such as jev)
// that disable themselves upon ErrAuth before returning to Router.Route.
type authDisabler interface {
	AuthDisabled() bool
}

type backendUnwrapper interface {
	Unwrap() Backend
}

const maxBackendUnwrapDepth = 16

func sameBackend(a, b Backend) bool {
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta == nil || ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func findAuthDisabler(b Backend) (authDisabler, bool) {
	cur := b
	for hops := 0; cur != nil; hops++ {
		if ad, ok := cur.(authDisabler); ok {
			return ad, true
		}
		if hops >= maxBackendUnwrapDepth {
			return nil, false
		}
		u, ok := cur.(backendUnwrapper)
		if !ok {
			return nil, false
		}
		next := u.Unwrap()
		if next == nil || sameBackend(cur, next) {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

// Route is Decide with the per-slot backend map.
func (r *Router) Route(ctx context.Context, q Question) (RouterAnswer, error) {
	if err := ValidateQuestion(q); err != nil {
		return RouterAnswer{}, err
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}

	var (
		shadowCh       chan shadowResult
		shadowCancel   context.CancelFunc
		shadowAuthSkip bool
	)
	if r.Shadow != nil {
		shadowDisabled := r.shadowDisabled.Load()
		if !shadowDisabled {
			if ad, ok := findAuthDisabler(r.Shadow); ok && ad.AuthDisabled() {
				r.shadowDisabled.Store(true)
				shadowDisabled = true
			}
		}
		if shadowDisabled {
			if r.sampled(q) {
				shadowAuthSkip = true
			}
		} else if r.Shadow.Serves(q.Task) && r.sampled(q) {
			var shadowCtx context.Context
			shadowCtx, shadowCancel = context.WithCancel(ctx)
			defer shadowCancel()
			shadowCh = make(chan shadowResult, 1)
			go func() {
				a, err := call(shadowCtx, r.Shadow, q)
				shadowCh <- shadowResult{a, err}
			}()
		}
	}

	final := make(map[string]SlotReading, len(q.Slots))
	owner := make(map[string]string, len(q.Slots))
	attempts := make(map[string][]SlotReading, len(q.Slots))
	recordAttempt := func(slot string, rd SlotReading, backendName string) {
		tagged := rd
		if backendName != "" {
			if tagged.Detail != "" {
				tagged.Detail += ";"
			}
			tagged.Detail += "backend=" + backendName
		}
		attempts[slot] = append(attempts[slot], tagged)
	}
	pending := append([]Slot(nil), q.Slots...)
	var cost float64
	var answeredBy []string

	for i, b := range r.backends {
		if len(pending) == 0 || ctx.Err() != nil {
			break
		}
		unserved := !b.Serves(q.Task)
		disabled := r.isDisabled(i)
		if !disabled {
			if ad, ok := findAuthDisabler(b); ok && ad.AuthDisabled() {
				r.disable(i)
				disabled = true
			}
		}
		if unserved || disabled {
			// An auth-disabled backend is a transient outage even when it also
			// reports Serves=false (a rejected key turns Serves off): auth wins.
			reason := ReasonAuth
			if unserved && !disabled {
				reason = ReasonNotServed
			}
			for _, s := range pending {
				rd := SlotReading{Reading: NotAsked, NotAskedReason: reason, Detail: string(reason)}
				recordAttempt(s.Name, rd, b.Name())
				if prev, has := final[s.Name]; !has || (prev.Reading == NotAsked && prev.IsStructuralNotAsked() && !IsStructuralNotAskedReason(string(reason))) {
					final[s.Name] = rd
					owner[s.Name] = b.Name()
				}
			}
			continue
		}
		sub := q
		sub.Slots = pending
		ans, err := call(ctx, b, sub)
		cost += cleanCost(ans.CostUSD)
		if err != nil {
			if errors.Is(err, ErrAuth) {
				r.disable(i)
			}
			d := errDetail(ctx, err)
			for _, s := range pending {
				rd := SlotReading{Reading: Unavailable, Detail: d}
				recordAttempt(s.Name, rd, b.Name())
				final[s.Name] = rd
				owner[s.Name] = b.Name()
			}
			continue
		}
		var still []Slot
		got := false
		for _, s := range pending {
			rd, present := ans.Slots[s.Name]
			rd = sanitize(s, rd, present)
			recordAttempt(s.Name, rd, b.Name())
			// A backend that declined to ask (NotAsked) must not overwrite a
			// more informative earlier reading, and a later NotAsked must not
			// mask an earlier transient NotAsked (such as budget or auth).
			if prev, has := final[s.Name]; has && rd.Reading == NotAsked && (prev.Reading != NotAsked || !prev.IsStructuralNotAsked()) {
				still = append(still, s)
				continue
			}
			final[s.Name] = rd
			owner[s.Name] = b.Name()
			if rd.Reading == Answered {
				got = true
				continue
			}
			still = append(still, s)
		}
		if got {
			answeredBy = append(answeredBy, b.Name())
		}
		pending = still
	}

	for _, s := range pending {
		switch prev, has := final[s.Name]; {
		case !has:
			final[s.Name] = SlotReading{Reading: NotAsked, NotAskedReason: ReasonNoBackend, Detail: string(ReasonNoBackend)}
			if ctx.Err() != nil {
				final[s.Name] = SlotReading{Reading: Unavailable, Detail: "deadline"}
			}
		case prev.Reading == NotAsked && ctx.Err() != nil:
			final[s.Name] = SlotReading{Reading: Unavailable, Detail: "deadline"}
			delete(owner, s.Name)
		}
	}

	out := RouterAnswer{
		Answer:       Answer{Backend: "router", Slots: final, CostUSD: cost},
		SlotBackend:  owner,
		SlotAttempts: attempts,
	}
	if len(answeredBy) > 0 {
		out.Backend = strings.Join(answeredBy, "+")
	}
	for name, rd := range final {
		if b, ok := owner[name]; ok {
			if rd.Detail != "" {
				rd.Detail += ";"
			}
			rd.Detail += "backend=" + b
			final[name] = rd
		}
	}

	if shadowCh != nil {
		r.compareShadow(ctx, q, &out, shadowCh, shadowCancel)
	} else if shadowAuthSkip {
		m := make(map[string]SlotReading, len(q.Slots))
		for _, s := range q.Slots {
			m[s.Name] = SlotReading{Reading: NotAsked, NotAskedReason: ReasonAuth, Detail: string(ReasonAuth) + ";backend=" + r.Shadow.Name()}
		}
		out.Shadow = m
	}
	return out, nil
}

// shadowUnavailable records a shadow that was asked and gave no usable answer:
// every slot reads Unavailable with the error class, tagged like any shadow
// reading. A caller that counts how often the shadow was asked then sees the
// failures instead of only the answers.
func (r *Router) shadowUnavailable(q Question, detail string) map[string]SlotReading {
	m := make(map[string]SlotReading, len(q.Slots))
	for _, s := range q.Slots {
		m[s.Name] = SlotReading{Reading: Unavailable, Detail: detail + ";backend=" + r.Shadow.Name()}
	}
	return m
}

func (r *Router) compareShadow(ctx context.Context, q Question, out *RouterAnswer, ch chan shadowResult, cancelShadow context.CancelFunc) {
	defer cancelShadow()
	var res shadowResult
	if r.ShadowGrace > 0 {
		select {
		case res = <-ch:
		default:
			timer := time.NewTimer(r.ShadowGrace)
			defer timer.Stop()
			select {
			case res = <-ch:
			case <-timer.C:
				r.shadowErrors.Add(1)
				cancelShadow()
				out.Shadow = r.shadowUnavailable(q, "deadline")
				return
			case <-ctx.Done():
				r.shadowErrors.Add(1)
				cancelShadow()
				out.Shadow = r.shadowUnavailable(q, errDetail(ctx, ctx.Err()))
				return
			}
		}
	} else {
		select {
		case res = <-ch:
		case <-ctx.Done():
			r.shadowErrors.Add(1)
			out.Shadow = r.shadowUnavailable(q, errDetail(ctx, ctx.Err()))
			return
		}
	}
	out.ShadowCostUSD = cleanCost(res.ans.CostUSD)
	if res.err != nil {
		if errors.Is(res.err, ErrAuth) {
			r.shadowDisabled.Store(true)
		}
		r.shadowErrors.Add(1)
		out.Shadow = r.shadowUnavailable(q, errDetail(ctx, res.err))
		return
	}
	out.Shadow = make(map[string]SlotReading, len(q.Slots))
	for _, s := range q.Slots {
		rd, present := res.ans.Slots[s.Name]
		if !present {
			r.shadowErrors.Add(1)
		}
		sh := sanitize(s, rd, present)
		primary := out.Slots[s.Name]
		// Only a shadow that read the slot can disagree with the result; a
		// refused, failed or unavailable one is an outage, not an opinion.
		read := sh.Reading == Answered || sh.Reading == Abstained
		disagree := read && (sh.Reading != primary.Reading || sh.Value != primary.Value)
		// Tag the shadow's reading like a chain reading, so a caller that
		// records it knows which backend it measures.
		if sh.Detail != "" {
			sh.Detail += ";"
		}
		sh.Detail += "backend=" + r.Shadow.Name()
		out.Shadow[s.Name] = sh
		if !disagree {
			continue
		}
		if r.OnDisagree != nil {
			r.fire(q.Task, s.Name, primary, sh)
		}
	}
}

// sampled reports whether ShadowSample (nil: every question) picks q.
func (r *Router) sampled(q Question) (ok bool) {
	if r.ShadowSample == nil {
		return true
	}
	defer func() {
		if recover() != nil {
			r.shadowErrors.Add(1)
			ok = false
		}
	}()
	return r.ShadowSample(q)
}

func (r *Router) fire(task, slot string, primary, shadow SlotReading) {
	defer func() {
		if recover() != nil {
			r.shadowErrors.Add(1)
		}
	}()
	r.OnDisagree(task, slot, primary, shadow)
}
