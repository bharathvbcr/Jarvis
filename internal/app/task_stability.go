package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

// stabilityRankScore computes a [0, 1] ranking score from catalog.Stability
// for ordering eligible router candidates.
func stabilityRankScore(st *catalog.Stability) float64 {
	if st == nil || st.Runs <= 0 {
		return 0.0
	}
	// Confidence factor ramps smoothly toward 1.0 as runs increase.
	confidence := float64(st.Runs) / float64(st.Runs+2)
	base := 0.70*st.SuccessRate + 0.30*st.FirstAttemptRate
	penalty := math.Min(0.25, 0.05*st.RecoveriesPerRun+0.03*st.MeanRungIndex)
	score := (base - penalty) * confidence
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// ApplyQualifyStability applies a qualify campaign report JSON to the registered
// catalog entry matching capabilityPath (calling catalog.Store.ApplyQualifyReport)
// and syncs the resulting Stability into task memory.
func (a *App) ApplyQualifyStability(capabilityPath string, reportJSON []byte) (catalog.Stability, error) {
	p, err := a.Compile(capabilityPath)
	if err != nil {
		return catalog.Stability{}, err
	}
	entry, err := findByDigest(a.Catalog(), p.Digest())
	if err != nil {
		return catalog.Stability{}, err
	}
	unlock, err := a.lockStability()
	if err != nil {
		return catalog.Stability{}, err
	}
	defer unlock()
	st, err := a.Catalog().ApplyQualifyReport(entry.ID, entry.Revision, entry.SHA256, reportJSON)
	if err != nil && !errors.Is(err, catalog.ErrPublishedUnsynced) {
		return catalog.Stability{}, err
	}
	return st, errors.Join(err, a.taskMemory.UpdateStability(entry.ID, entry.Revision, entry.SHA256, st))
}

// lockStability takes the figures of every capability for one read, fold and
// write, in this process and against others: a workbench and a qualification can
// share a checkout.
func (a *App) lockStability() (unlock func(), err error) {
	a.stabilityMu.Lock()
	release, err := lockLocalState(filepath.Join(filepath.Dir(a.taskMemory.path), "stability.lock"))
	if err != nil {
		a.stabilityMu.Unlock()
		return nil, err
	}
	return func() { release(); a.stabilityMu.Unlock() }, nil
}

// RecordReplayTelemetry folds a single live replay run outcome into the
// capability's Stability metrics in both catalog.Store (via SetStability when a
// current pointer exists) and the local task-memory store.
func (a *App) RecordReplayTelemetry(p *workflow.Program, succeeded bool, firstAttempt bool, recoveries int, rungIndexes []int) (catalog.Stability, error) {
	if p == nil {
		return catalog.Stability{}, errors.New("compiled program required")
	}
	c := p.Capability()
	sha := p.Digest()

	unlock, err := a.lockStability()
	if err != nil {
		return catalog.Stability{}, err
	}
	defer unlock()
	prior := a.storedStability(c.ID, c.Revision, sha)
	next := foldStability(prior, succeeded, firstAttempt, recoveries, rungIndexes)
	// The catalog keeps stability only on its current pointer, so for a draft or
	// an older revision this refuses and task memory holds the figures.
	_ = a.Catalog().SetStability(c.ID, c.Revision, sha, next)
	if err := a.taskMemory.UpdateStability(c.ID, c.Revision, sha, next); err != nil {
		return next, err
	}
	return next, nil
}

func foldStability(prior *catalog.Stability, succeeded bool, firstAttempt bool, recoveries int, rungIndexes []int) catalog.Stability {
	var prevRuns int
	var prevSuccesses, prevFirst, prevRecoveries, prevMeanRung float64
	if prior != nil && prior.Runs > 0 {
		prevRuns = prior.Runs
		prevSuccesses = prior.SuccessRate * float64(prevRuns)
		prevFirst = prior.FirstAttemptRate * float64(prevRuns)
		prevRecoveries = prior.RecoveriesPerRun * float64(prevRuns)
		prevMeanRung = prior.MeanRungIndex
	}
	runs := prevRuns + 1
	succ := prevSuccesses
	if succeeded {
		succ += 1
	}
	first := prevFirst
	if succeeded && firstAttempt {
		first += 1
	}
	rec := prevRecoveries + float64(max(0, recoveries))
	meanRung := prevMeanRung
	if len(rungIndexes) > 0 {
		var sum float64
		for _, idx := range rungIndexes {
			if idx > 0 {
				sum += float64(idx)
			}
		}
		runMean := sum / float64(len(rungIndexes))
		meanRung = (prevMeanRung*float64(prevRuns) + runMean) / float64(runs)
	}
	return catalog.Stability{
		SuccessRate:      clamp01(succ / float64(runs)),
		FirstAttemptRate: clamp01(first / float64(runs)),
		MeanRungIndex:    math.Max(0, meanRung),
		RecoveriesPerRun: math.Max(0, rec/float64(runs)),
		Runs:             runs,
		Source:           "live_replay",
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// RetryCounts counts the captures and the inputs a run had to repeat.
func RetryCounts(records []computer.Record) (observations, inputs int) {
	for _, record := range records {
		event := record.Event
		if event == nil {
			continue
		}
		if event.Kind == "observe_failed" {
			observations++
		}
		if event.Kind == "receipt" && event.Delivery == "not_sent" &&
			(event.FailureCode == string(workflow.FailureWindowChanged) || event.FailureCode == string(workflow.FailureStateChanged)) {
			inputs++
		}
	}
	return observations, inputs
}

// RungCounts lists the compiled ladder rung each captured target resolved on, and
// counts the recoveries, declared or learned, that were started.
func RungCounts(records []computer.Record) (rungs []int, recoveries int) {
	started := map[string]bool{}
	for _, record := range records {
		if e := record.Event; e != nil && e.Kind == "observed" && e.Observation.Complete && e.Observation.Matches == 1 && e.Observation.Target != "" {
			rungs = append(rungs, compiledRung(record))
		}
		if record.Kind == "action_started" && record.RecoveryID != "" {
			started[record.ActionID] = true
		}
	}
	return rungs, len(started)
}

// replaySucceeded reports a run that ended in a declared outcome and passed
// independent verification. A business outcome such as "member not found"
// (Concluded) is an answer, not a failure.
func replaySucceeded(view RunView) bool {
	return view.Error == "" &&
		(view.State.Phase == workflow.Completed || view.State.Phase == workflow.Concluded) &&
		view.Report != nil && view.Report.Verdict == "passed"
}

// replayDrifted reports a run whose current step never found exactly one
// matching control. The engine pauses such a run for a person, so the evidence
// is the unbroken run of complete captures that matched none or several, as
// many as the capability allows, with nothing dispatched after them.
func replayDrifted(view RunView) bool {
	if view.State.Phase != workflow.Paused && view.State.Phase != workflow.Cancelled {
		return false
	}
	need := max(view.Capability.Limits.ObservationAttempts, 1)
	misses, action := 0, ""
	for i := len(view.Records) - 1; i >= 0 && misses < need; i-- {
		event := view.Records[i].Event
		if event == nil {
			continue
		}
		switch event.Kind {
		case "observed":
			if !event.Observation.Complete || event.Observation.Matches == 1 {
				return false
			}
			if action != "" && event.ActionID != action {
				return false
			}
			action = event.ActionID
			misses++
		case "receipt", "approve", "deny":
			return false
		}
	}
	return misses >= need
}

// recordReplayOutcome folds a finished replay into the stability of its
// capability. A run a person stopped, or that never ran to a result, says
// nothing about the capability and is not counted.
func (a *App) recordReplayOutcome(p *workflow.Program, view RunView) {
	if a.replayOutcomeHook != nil {
		a.replayOutcomeHook(p, view)
	}
	succeeded := replaySucceeded(view)
	switch view.State.Phase {
	case workflow.Completed, workflow.Concluded, workflow.Failed, workflow.Unknown:
	default:
		if !replayDrifted(view) {
			return
		}
	}
	if !succeeded && view.Report != nil && view.Report.Verdict == "passed" {
		return // the run passed; what failed came after it
	}
	observations, inputs := RetryCounts(view.Records)
	rungs, recoveries := RungCounts(view.Records)
	declared := 0
	for _, n := range view.State.RecoveryCounts {
		declared += n
	}
	recoveries = max(recoveries, declared)
	// Telemetry is advisory. A store that cannot be written leaves the older
	// figures, and unattended replay reads only what was stored.
	_, _ = a.RecordReplayTelemetry(p, succeeded, view.FallbackReason == "" && observations == 0 && inputs == 0 && recoveries == 0, recoveries, rungs)
}

// storedStability reads the figures of one exact capability revision from the
// catalog, or from task memory for a revision the catalog has no pointer to.
func (a *App) storedStability(id, revision, sha string) *catalog.Stability {
	if entry, err := a.Catalog().Get(id, revision); err == nil && entry.SHA256 == sha && entry.Stability != nil {
		st := *entry.Stability
		return &st
	}
	entries, err := a.taskMemory.Entries()
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.CapabilityID == id && e.Revision == revision && e.CapabilitySHA256 == sha && e.Stability != nil {
			st := *e.Stability
			return &st
		}
	}
	return nil
}

type autoVersionCatalogStore interface {
	PutAutoVersion(p *workflow.Program) (catalog.Entry, bool, error)
}

// putCatalogAutoVersion publishes a compiled capability with content-digest
// deduplication and automatic numeric revision incrementing. When linked
// against a Manvi catalog.Store implementing PutAutoVersion it delegates
// directly; the pinned Manvi does not have it, so it allocates the revision
// itself from Store.List and Store.Put. Put never overwrites a revision, so if
// another process takes the number first the publish is refused and retried with
// the next one.
func (a *App) putCatalogAutoVersion(p *workflow.Program) (catalog.Entry, bool, error) {
	if p == nil {
		return catalog.Entry{}, false, errors.New("compiled capability required")
	}
	store := a.Catalog()
	if av, ok := any(store).(autoVersionCatalogStore); ok {
		return av.PutAutoVersion(p)
	}
	a.publishMu.Lock()
	defer a.publishMu.Unlock()
	return putCatalogAutoVersionFallback(store, p)
}

func capabilityContentDigest(c workflow.Capability) (string, error) {
	c.Revision = ""
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func putCatalogAutoVersionFallback(store catalog.Store, p *workflow.Program) (catalog.Entry, bool, error) {
	var entry catalog.Entry
	var dedup bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		entry, dedup, err = putNextRevision(store, p)
		if err == nil || errors.Is(err, catalog.ErrPublishedUnsynced) {
			break
		}
	}
	return entry, dedup, err
}

func putNextRevision(store catalog.Store, p *workflow.Program) (catalog.Entry, bool, error) {
	c := p.Capability()
	wantDigest, err := capabilityContentDigest(c)
	if err != nil {
		return catalog.Entry{}, false, err
	}
	entries, listErr := store.List()
	var partial *catalog.PartialListError
	if listErr != nil && !errors.As(listErr, &partial) {
		return catalog.Entry{}, false, listErr
	}
	existingNames := map[string]bool{}
	maxNumericRev := 0
	for _, e := range entries {
		if e.ID != c.ID {
			continue
		}
		existingNames[strings.ToLower(e.Revision)] = true
		if n, convErr := strconv.Atoi(e.Revision); convErr == nil && n > maxNumericRev {
			maxNumericRev = n
		}
		raw, readErr := readBounded(e.Path, workflow.MaxArtifactBytes)
		if readErr != nil {
			continue
		}
		existingProg, compErr := workflow.Compile(raw)
		if compErr != nil {
			continue
		}
		gotDigest, digErr := capabilityContentDigest(existingProg.Capability())
		if digErr == nil && gotDigest == wantDigest {
			return e, true, nil
		}
	}
	targetRev := c.Revision
	if targetRev == "" || strings.EqualFold(targetRev, "current") || existingNames[strings.ToLower(targetRev)] {
		next := maxNumericRev + 1
		for existingNames[strings.ToLower(strconv.Itoa(next))] {
			next++
		}
		targetRev = strconv.Itoa(next)
	}
	publishProg := p
	if targetRev != c.Revision {
		updated := c
		updated.Revision = targetRev
		raw, marshalErr := json.MarshalIndent(updated, "", "  ")
		if marshalErr != nil {
			return catalog.Entry{}, false, marshalErr
		}
		publishProg, err = workflow.Compile(raw)
		if err != nil {
			return catalog.Entry{}, false, err
		}
	}
	entry, err := store.Put(publishProg)
	return entry, false, err
}

// stopOnDrift cancels a run that nobody asked to supervise once it pauses
// because a control is missing or ambiguous. The returned func ends the watch.
func stopOnDrift(e *runEntry) (stop func()) {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(taskRunPoll)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-e.done:
				return
			case <-ticker.C:
			}
			e.mu.Lock()
			run := e.run
			e.mu.Unlock()
			if run == nil {
				continue
			}
			if state := run.Snapshot(); state.Phase == workflow.Paused && state.Cause == workflow.FailureAmbiguousTarget {
				e.cancel()
				return
			}
		}
	}()
	return func() { close(done) }
}

// rememberDrift marks an approved revision whose replay lost one of its
// controls, so the same task is not routed to it again, and reports whether the
// run ended that way.
func (a *App) rememberDrift(req DiscoveryRequest, profile Profile, e *runEntry, entry catalog.Entry) bool {
	e.mu.Lock()
	drifted := replayDrifted(e.view)
	capability := e.view.Capability
	e.mu.Unlock()
	if !drifted {
		return false
	}
	// Without the mark the next task is routed here again and fails the same way.
	_ = a.taskMemory.SetDrifted(TaskMemoryEntry{
		Tenant:           req.Tenant,
		Application:      profile.Application,
		TaskDescriptions: []string{capability.Description},
		CapabilityID:     entry.ID,
		Revision:         entry.Revision,
		CapabilitySHA256: entry.SHA256,
		CapabilityPath:   entry.Path,
		Parameters:       capability.Parameters,
		ReadOnly:         true,
	}, true)
	return true
}
