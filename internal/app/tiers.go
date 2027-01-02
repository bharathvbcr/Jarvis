package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	tierUI         = "ui"
	tierOffDesktop = "off_desktop"

	maxTierHealth             = 256
	maxTierLatencies          = 32
	minTierReliabilitySamples = 3
	// A tier that failed is tried last for this long per failure in a row, so an
	// outage does not demote it for good.
	tierCooldown    = 5 * time.Minute
	maxTierCooldown = time.Hour
)

// tierPlan is one execution tier of a capability, ready to run. A capability
// without tiers has one plan, named after its kind.
type tierPlan struct {
	name    string
	kind    string
	program *workflow.Program
}

// planTiers lists the tiers a run may use, best first. pin names the only one.
// uiOnly leaves out tiers that never open the application, which a seeded bank
// fault or variant would not reach.
func (a *App) planTiers(p *workflow.Program, tenant, pin string, uiOnly bool) ([]tierPlan, error) {
	declared := p.Capability().Tiers
	var plans []tierPlan
	if len(declared) == 0 {
		if pin != "" {
			return nil, fmt.Errorf("capability %s declares no execution tiers", p.Capability().ID)
		}
		kind := tierUI
		if !p.HasUISteps() {
			kind = tierOffDesktop
		}
		plans = append(plans, tierPlan{name: kind, kind: kind, program: p})
	}
	for _, t := range declared {
		if pin != "" && t.Name != pin {
			continue
		}
		program, err := p.SelectTier(t.Name)
		if err != nil {
			return nil, err
		}
		plans = append(plans, tierPlan{name: t.Name, kind: t.Kind, program: program})
	}
	if pin != "" && len(plans) == 0 {
		return nil, fmt.Errorf("unknown execution tier %q", pin)
	}
	if uiOnly {
		plans = slices.DeleteFunc(plans, func(t tierPlan) bool { return !t.program.HasUISteps() })
		if len(plans) == 0 {
			return nil, errors.New("a seeded fault or variant needs an execution tier that uses the application")
		}
	}
	if len(plans) > 1 {
		// Without the record the declared order stands; it is only advice.
		health, _ := a.taskMemory.TierHealth(tenant, p.Digest())
		rankTiers(plans, health, time.Now())
	}
	return plans, nil
}

// rankTiers puts tiers that are not cooling down first, then more reliable
// tiers (once enough attempts exist), then faster measured tiers across kinds,
// falling back to off-desktop < hybrid < ui, proven over untried within a kind,
// and finally declared order.
func rankTiers(plans []tierPlan, health map[string]TierHealth, now time.Time) {
	kindRank := func(kind string) int {
		switch kind {
		case tierOffDesktop:
			return 0
		case "hybrid":
			return 1
		}
		return 2
	}
	slices.SortStableFunc(plans, func(x, y tierPlan) int {
		hx, hy := health[x.name], health[y.name]
		if fx, fy := hx.coolingDown(now), hy.coolingDown(now); fx != fy {
			if fx {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(hy.reliability(), hx.reliability()); c != 0 {
			return c
		}
		px, py := hx.P50Millis(), hy.P50Millis()
		if px > 0 && py > 0 {
			if c := cmp.Compare(px, py); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(kindRank(x.kind), kindRank(y.kind)); c != 0 {
			return c
		}
		if (px > 0) != (py > 0) {
			if px > 0 {
				return -1
			}
			return 1
		}
		return 0
	})
}

// TierHealth is what earlier runs say about one execution tier of one exact
// capability revision for a tenant. It is advice for ranking, never evidence.
type TierHealth struct {
	Tenant              string  `json:"tenant,omitempty"`
	CapabilityID        string  `json:"capability_id"`
	CapabilitySHA256    string  `json:"capability_sha256"`
	Tier                string  `json:"tier"`
	Kind                string  `json:"kind"`
	Attempts            int     `json:"attempts"`
	Successes           int     `json:"successes"`
	ConsecutiveFailures int     `json:"consecutive_failures,omitempty"`
	LatenciesMillis     []int64 `json:"latencies_ms,omitempty"` // of the latest successes
	UpdatedAt           string  `json:"updated_at"`
}

// reliability is the historical success rate once enough samples exist; tiers
// below minTierReliabilitySamples keep full credit so one transient failure can
// retry after cooldown expires.
func (h TierHealth) reliability() float64 {
	if h.Attempts < minTierReliabilitySamples {
		return 1
	}
	if h.Successes <= 0 {
		return 0
	}
	if h.Successes >= h.Attempts {
		return 1
	}
	return float64(h.Successes) / float64(h.Attempts)
}

// P50Millis is the median duration of the latest successes, or 0 without one.
func (h TierHealth) P50Millis() int64 {
	n := len(h.LatenciesMillis)
	if n == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(h.LatenciesMillis))
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func (h TierHealth) coolingDown(now time.Time) bool {
	if h.ConsecutiveFailures == 0 {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, h.UpdatedAt)
	return err == nil && now.Before(at.Add(min(time.Duration(min(h.ConsecutiveFailures, 12))*tierCooldown, maxTierCooldown)))
}

// TierHealth returns the health of each tier of one capability artifact.
func (s *TaskMemoryStore) TierHealth(tenant, sha256 string) (map[string]TierHealth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	out := map[string]TierHealth{}
	for _, h := range doc.Tiers {
		if h.Tenant == tenant && h.CapabilitySHA256 == sha256 {
			out[h.Tier] = h
		}
	}
	return out, nil
}

// RecordTier folds one finished tier into its health. key carries the identity
// fields only.
func (s *TaskMemoryStore) RecordTier(key TierHealth, succeeded bool, took time.Duration) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(doc.Tiers, func(h TierHealth) bool {
		return h.Tenant == key.Tenant && h.CapabilitySHA256 == key.CapabilitySHA256 && h.Tier == key.Tier
	})
	h := key
	if i >= 0 {
		h = doc.Tiers[i]
		doc.Tiers = slices.Delete(doc.Tiers, i, i+1)
	}
	h.Attempts++
	h.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if succeeded {
		h.Successes++
		h.ConsecutiveFailures = 0
		h.LatenciesMillis = append(h.LatenciesMillis, max(took.Milliseconds(), 1))
		h.LatenciesMillis = h.LatenciesMillis[max(len(h.LatenciesMillis)-maxTierLatencies, 0):]
	} else {
		h.ConsecutiveFailures++
	}
	// Last is latest, so the bound drops what has not run for longest.
	doc.Tiers = append(doc.Tiers, h)
	doc.Tiers = doc.Tiers[max(len(doc.Tiers)-maxTierHealth, 0):]
	return s.saveLocked(doc)
}

// tierOutput is what one tier leaves behind besides the run view.
type tierOutput struct {
	recorder *Recorder
	timings  RunTimings
}

// executeTiers runs the planned tiers until one gives a verified answer. The
// next one runs only when mayFallBack allows it. In a mode that sends no input
// the first tier is the whole answer: it did nothing, so its end says nothing
// about whether it works.
func (a *App) executeTiers(ctx context.Context, e *runEntry, plans []tierPlan, binding tenantBinding, contract []byte, req StartRequest, out *tierOutput) error {
	id := e.view.RunID
	for i, tier := range plans {
		if i > 0 {
			if tier.program.HasUISteps() {
				if err := a.acquireDesktop(id); err != nil {
					return err
				}
			}
			e.startTier(tier, filepath.Join(a.cfg.Root, "evidence", "private", id+"-"+tier.name))
		}
		e.mu.Lock()
		firstRecord := len(e.view.Records)
		e.mu.Unlock()
		started := time.Now()
		*out = tierOutput{}
		err := a.executeTier(ctx, e, tier.program, binding, contract, req, out)
		e.mu.Lock()
		view := e.view
		e.mu.Unlock()
		view.Records = view.Records[firstRecord:]
		if err != nil {
			view.Error = err.Error()
		}
		succeeded := replaySucceeded(view)
		if tier.program.Tier() != "" {
			a.recordTier(tier, req, view, succeeded, time.Since(started))
		}
		if succeeded || i+1 == len(plans) || ctx.Err() != nil || !req.Mode.AllowsInput() || !mayFallBack(tier.program, view) {
			return err
		}
		e.mu.Lock()
		e.view.FallbackReason = strings.TrimPrefix(e.view.FallbackReason+"; "+fmt.Sprintf("tier %s (%s): %s", tier.name, tier.kind, replayFailureReason(view, err)), "; ")
		e.mu.Unlock()
	}
	return nil
}

// startTier turns the entry to the next tier. Each has its own sealed bundle in
// dir, and the records of the tiers before it stay in the view with their frames.
func (e *runEntry) startTier(tier tierPlan, dir string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ended := &runEntry{view: RunView{RunID: e.view.RunID, EvidenceDir: e.view.EvidenceDir}, frameIndex: e.frameIndex, frameIndexScanned: e.frameIndexScanned}
	e.earlierTiers = append([]*runEntry{ended}, e.earlierTiers...)
	e.run = nil
	e.program = tier.program
	e.frameIndex, e.frameIndexScanned = nil, false
	e.view.Capability = tier.program.Capability()
	e.view.ExecutionTier = tier.name
	e.view.State = workflow.State{Phase: "admitted"}
	e.view.Observation, e.view.Report = nil, nil
	e.view.EvidenceDir = dir
}

func (a *App) recordTier(tier tierPlan, req StartRequest, view RunView, succeeded bool, took time.Duration) {
	if !req.Mode.AllowsInput() || seededRun(req) || view.State.Phase == workflow.Cancelled || view.State.Phase == workflow.Paused {
		return // what a person stopped, a seeded fault broke or no input reached says nothing about the tier
	}
	if !succeeded && req.Mode == computer.ModeBackground {
		return // the mode refuses steps that other modes allow
	}
	_ = a.taskMemory.RecordTier(TierHealth{
		Tenant:           req.Tenant,
		CapabilityID:     tier.program.Capability().ID,
		CapabilitySHA256: tier.program.Digest(),
		Tier:             tier.name,
		Kind:             tier.kind,
	}, succeeded, took)
}

func seededRun(req StartRequest) bool {
	return (req.Fault != "" && req.Fault != "none") || (req.Variant != "" && req.Variant != "none")
}

// mayFallBack reports whether another tier may do the same task after p ended
// as view. A person's refusal or cancellation is final, and so is an outcome
// nobody knows. Once a change may have reached its target, a second way to make
// it could make it twice.
func mayFallBack(p *workflow.Program, view RunView) bool {
	switch view.State.Phase {
	case workflow.Failed, workflow.Completed, workflow.Concluded:
	case "admitted": // the tier never started
		return len(view.Records) == 0
	default:
		return false
	}
	reads := map[string]bool{}
	for _, step := range p.Capability().Steps {
		reads[step.ID] = !stepMayChange(step, nil)
	}
	for _, record := range view.Records {
		event := record.Event
		if record.Kind == "human_action" {
			return false
		}
		if event == nil || event.Delivery == "not_sent" {
			continue
		}
		switch event.Kind {
		case "receipt", "script_completed", "script_failed", "human_unknown":
			// An action that is not a known read counts as a change.
			step, _, _ := strings.Cut(strings.TrimPrefix(event.ActionID, view.RunID+":"), ":")
			if !reads[step] {
				return false
			}
		}
	}
	return true
}

func mayChange(steps []workflow.Step) bool {
	return slices.ContainsFunc(steps, func(s workflow.Step) bool { return s.Kind != "conclude" && stepMayChange(s, nil) })
}

// acquireDesktop claims the interactive desktop for a run that was admitted
// without it.
func (a *App) acquireDesktop(runID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active != "" && a.active != runID {
		return errors.New("interactive desktop already owned by run " + a.active)
	}
	a.active = runID
	return nil
}

// releaseDesktop gives up what acquireDesktop claimed.
func (a *App) releaseDesktop(runID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active == runID {
		a.active = ""
	}
}

// desktopOnly reports whether c is one straight program of application steps, which
// is all a discovery can run: it has no script runner and picks no tier.
func desktopOnly(c workflow.Capability) bool {
	return len(c.Tiers) == 0 && !slices.ContainsFunc(c.Steps, func(s workflow.Step) bool {
		return s.IsScript() || workflow.IsOffDesktopStepKind(s.Kind)
	})
}

// headlessSession is the identity of a tier that has no window.
func headlessSession(runID string, mode computer.SessionMode) computer.Session {
	return computer.Session{ID: runID + ":headless", RunID: runID, Epoch: 1, Mode: mode}
}

// evictFinishedRun forgets the finished run nobody asked about for longest. Its
// evidence stays on disk. The caller holds a.mu.
func (a *App) evictFinishedRun() bool {
	oldest := ""
	for id, e := range a.runs {
		if e == nil || e.done == nil || a.active == id {
			continue
		}
		select {
		case <-e.done:
		default:
			continue
		}
		if oldest == "" || e.lastUsed.Before(a.runs[oldest].lastUsed) {
			oldest = id
		}
	}
	if oldest == "" {
		return false
	}
	delete(a.runs, oldest)
	delete(a.sessions, oldest)
	return true
}
