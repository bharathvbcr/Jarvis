package app

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	hintSchemaVersion      = 1
	maxSettleSamples       = 64
	maxRecommendedSettleMS = 3000
	maxLearnedRecoveries   = 16
	// observeRetryPauseMS is what Manvi waits between two captures of a window
	// that is still settling.
	observeRetryPauseMS = 250
)

// ErrHintsCorrupted is returned for a run-hints file that does not decode, names
// another program or no longer matches its own digest. The digest is not keyed:
// it finds damage and partial edits, not someone who recomputes it. What limits
// a forged file is that every hint is checked against the policy when it is used.
var ErrHintsCorrupted = errors.New("run hints file is corrupted")

// HintKey names the compiled program one entry was learned from. Rung numbers
// mean nothing under another digest, so an edited capability, another overlay or
// another execution tier starts afresh.
type HintKey struct {
	Application      string `json:"application"`
	Tenant           string `json:"tenant"`
	CapabilityID     string `json:"capability_id"`
	Revision         string `json:"revision"`
	CapabilitySHA256 string `json:"capability_sha256"`
	Tier             string `json:"tier,omitempty"`
}

func hintKeyFor(p *workflow.Program, tenant string) HintKey {
	c := p.Capability()
	return HintKey{
		Application:      c.Application,
		Tenant:           tenant,
		CapabilityID:     c.ID,
		Revision:         c.Revision,
		CapabilitySHA256: p.Digest(),
		Tier:             p.Tier(),
	}
}

func (k HintKey) validate() error {
	for name, v := range map[string]string{"application": k.Application, "tenant": k.Tenant, "capability_id": k.CapabilityID, "revision": k.Revision, "capability_sha256": k.CapabilitySHA256} {
		if v == "" || len(v) > 256 {
			return fmt.Errorf("invalid run hints key: %s", name)
		}
	}
	if len(k.Tier) > 256 {
		return fmt.Errorf("invalid run hints key: tier")
	}
	return nil
}

// filename is a digest, so no part of the key reaches the path.
func (k HintKey) filename() string {
	parts := []string{k.Application, k.Tenant, k.CapabilityID, k.Revision, k.CapabilitySHA256}
	if k.Tier != "" {
		parts = append(parts, k.Tier)
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:]) + ".json"
}

// TargetHints counts, for one target, the runs each compiled rung resolved in,
// and keeps where in the window's tree the control was.
type TargetHints struct {
	RungSuccesses map[int]int            `json:"rung_successes,omitempty"`
	NativePaths   map[int][]uint32       `json:"native_paths,omitempty"`
	VisualAnchor  *workflow.VisualAnchor `json:"visual_anchor,omitempty"`
	UpdatedAt     string                 `json:"updated_at,omitempty"`
}

// SettleStats holds how long a freshly opened window needed before it could be
// captured.
type SettleStats struct {
	SamplesMillis []int64 `json:"samples_millis,omitempty"`
	P50Millis     int64   `json:"p50_millis,omitempty"`
	P90Millis     int64   `json:"p90_millis,omitempty"`
	RecommendedMS int64   `json:"recommended_ms,omitempty"`
}

// LearnedRecovery is a read-only press that a person, or an assisted recovery,
// used to clear a named notice in a run that then passed verification.
type LearnedRecovery struct {
	ID           string         `json:"id"`
	Source       string         `json:"source"`
	BlockingName string         `json:"blocking_name"`
	BlockingRole string         `json:"blocking_role,omitempty"`
	ActionKind   string         `json:"action_kind"`
	Target       PolicySelector `json:"target"`
	SuccessCount int            `json:"success_count"`
	LearnedAt    string         `json:"learned_at,omitempty"`
}

// HintEntry is what is stored for one HintKey.
type HintEntry struct {
	SchemaVersion int                    `json:"schema_version"`
	Key           HintKey                `json:"key"`
	Targets       map[string]TargetHints `json:"targets,omitempty"`
	Settle        SettleStats            `json:"settle"`
	Recoveries    []LearnedRecovery      `json:"recoveries,omitempty"`
	UpdatedAt     string                 `json:"updated_at,omitempty"`
}

type hintEnvelope struct {
	SchemaVersion int       `json:"schema_version"`
	Entry         HintEntry `json:"entry"`
	Digest        string    `json:"digest"`
}

// HintStore keeps, per exact compiled program and tenant, what earlier runs
// measured and later runs may use: which reviewed rung resolves, how long the
// window takes to settle, which notice a reviewed read-only press clears.
//
// It is neither of the other two stores. The SQLite memory (App.MemoryStore) is
// redacted history that people and prompts read, and it never steers a run; task
// memory (TaskMemoryStore) chooses a capability or tier for a task. Hints change
// how one program runs, so each run seals the snapshot it used in its evidence.
type HintStore struct {
	Root string
	mu   sync.Mutex
}

func NewHintStore(root string) *HintStore {
	return &HintStore{Root: filepath.Join(root, ".local", "run-hints")}
}

func (s *HintStore) pathFor(key HintKey) string { return filepath.Join(s.Root, key.filename()) }

func hintEntryDigest(entry HintEntry) (string, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return "", err
	}
	return digest(raw), nil
}

// Load reads the entry for key and checks its digest. Without a file it returns
// an empty entry and an empty digest.
func (s *HintStore) Load(key HintKey) (HintEntry, string, bool, error) {
	if err := key.validate(); err != nil {
		return HintEntry{}, "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(key)
}

func (s *HintStore) loadLocked(key HintKey) (HintEntry, string, bool, error) {
	path := s.pathFor(key)
	corrupted := func(why any) (HintEntry, string, bool, error) {
		return HintEntry{}, "", false, fmt.Errorf("%w (delete %s to start afresh): %v", ErrHintsCorrupted, path, why)
	}
	raw, err := readBounded(path, workflow.MaxArtifactBytes)
	if errors.Is(err, os.ErrNotExist) {
		return HintEntry{SchemaVersion: hintSchemaVersion, Key: key, Targets: map[string]TargetHints{}}, "", false, nil
	}
	if err != nil {
		return corrupted(err)
	}
	var env hintEnvelope
	if err := workflow.DecodeStrict(raw, &env); err != nil {
		return corrupted(err)
	}
	if env.SchemaVersion != hintSchemaVersion || env.Entry.SchemaVersion != hintSchemaVersion {
		return corrupted("unsupported schema version")
	}
	if env.Entry.Key != key {
		return corrupted("key mismatch")
	}
	if want, err := hintEntryDigest(env.Entry); err != nil || env.Digest != want {
		return corrupted("digest mismatch")
	}
	if env.Entry.Targets == nil {
		env.Entry.Targets = map[string]TargetHints{}
	}
	return env.Entry, env.Digest, true, nil
}

// update folds one change into the entry for key, against other processes too.
func (s *HintStore) update(key HintKey, fold func(entry *HintEntry, now string)) (string, error) {
	if err := key.validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := lockLocalState(filepath.Join(s.Root, "hints.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	entry, _, _, err := s.loadLocked(key)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	fold(&entry, now)
	entry.UpdatedAt = now
	d, err := hintEntryDigest(entry)
	if err != nil {
		return "", err
	}
	return d, writeJSON(s.pathFor(key), hintEnvelope{SchemaVersion: hintSchemaVersion, Entry: entry, Digest: d})
}

// learnedOrder is the compiled rungs, those that resolved most often first.
func (t TargetHints) learnedOrder(rungs int) []int {
	order := make([]int, rungs)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(t.RungSuccesses[b], t.RungSuccesses[a]) })
	return order
}

// learnedPathRung is the reviewed rung that resolved most often, narrowed to
// where the control was. It keeps the reviewed role and name, so it can tell two
// controls of one name apart and can never reach a control the reviewed rung
// would not match.
func (t TargetHints) learnedPathRung(compiled []workflow.Selector) (workflow.Selector, bool) {
	for _, i := range t.learnedOrder(len(compiled)) {
		path, rung := t.NativePaths[i], compiled[i]
		if len(path) == 0 {
			continue
		}
		if rung.Visual != nil || rung.Backend != nil || len(rung.NativePath) > 0 || (rung.Name == "" && rung.Identifier == "") {
			return workflow.Selector{}, false
		}
		return workflow.Selector{Role: rung.Role, Name: rung.Name, Identifier: rung.Identifier, Ancestor: rung.Ancestor, NativePath: slices.Clone(path)}, true
	}
	return workflow.Selector{}, false
}

// BuildHints turns an entry into what Manvi may use in a run of p. A hint never
// widens what was reviewed: rungs are reordered or narrowed, a recovery is a
// read-only press the policy allows, and a visual anchor, which Manvi tries only
// for a click that still needs approval, comes from a person.
func BuildHints(entry HintEntry, digest string, p *workflow.Program, policy PolicyDocument) *computer.RuntimeHints {
	if p == nil {
		return nil
	}
	c := p.Capability()
	hints := &computer.RuntimeHints{
		MemoryDigest:        digest,
		StartupSettleMillis: boundedRecommendedSettle(entry.Settle.RecommendedMS, c.Limits),
		TargetOrder:         map[string][]int{},
		FallbackSelectors:   map[string][]workflow.Selector{},
	}
	for name, selector := range c.Targets {
		t, ok := entry.Targets[name]
		if !ok {
			continue
		}
		compiled := selector.Ladder()
		if len(compiled) > 1 && len(t.RungSuccesses) > 0 {
			hints.TargetOrder[name] = t.learnedOrder(len(compiled))
		}
		if rung, ok := t.learnedPathRung(compiled); ok {
			hints.FallbackSelectors[name] = append(hints.FallbackSelectors[name], rung)
		}
		if v := t.VisualAnchor; v != nil && v.Validate() == nil && !slices.ContainsFunc(compiled, func(r workflow.Selector) bool { return r.Visual != nil && r.Visual.SHA256 == v.SHA256 }) {
			anchor := *v
			hints.FallbackSelectors[name] = append(hints.FallbackSelectors[name], workflow.Selector{Visual: &anchor})
		}
	}
	for _, r := range entry.Recoveries {
		if !learnableRecovery(r.ActionKind, r.BlockingName, r.Target, policy) {
			continue
		}
		hints.AutoRecoveries = append(hints.AutoRecoveries, computer.RuntimeRecoveryRule{
			ID:           r.ID,
			BlockingName: r.BlockingName,
			BlockingRole: r.BlockingRole,
			ActionKind:   r.ActionKind,
			Target:       r.Target.toComputer(),
			Max:          2,
		})
	}
	if hints.StartupSettleMillis == 0 && len(hints.TargetOrder) == 0 && len(hints.FallbackSelectors) == 0 && len(hints.AutoRecoveries) == 0 {
		return nil
	}
	return hints
}

// learnableRecovery reports whether a press may be repeated without asking: a
// button the policy reviews as read-only, tied to a named notice. Without the
// notice the rule would fire at any step that finds nothing to act on.
func learnableRecovery(kind, blocking string, target PolicySelector, policy PolicyDocument) bool {
	return (kind == "press" || kind == "click") && blocking != "" && target.Role == "button" && target.Name != "" && policy.AllowsReadOnly(target.toComputer())
}

func boundedRecommendedSettle(ms int64, limits workflow.Limits) int64 {
	ceiling := int64(maxRecommendedSettleMS)
	if limits.ActiveSeconds > 0 {
		ceiling = min(ceiling, int64(limits.ActiveSeconds)*1000/4)
	}
	return min(max(ms, 0), ceiling)
}

// RecoveryCandidate is a press made while a run was paused, kept until the run
// is verified.
type RecoveryCandidate struct {
	Source       string
	BlockingName string
	BlockingRole string
	ActionKind   string
	Target       PolicySelector
}

// HintUpdate is what one run measured. Rungs are compiled indexes.
type HintUpdate struct {
	// Verified is set for a run that ended in a declared outcome and passed
	// independent verification. Only its rungs and recoveries are learned.
	Verified     bool
	SettleMillis int64
	Rungs        map[string]int
	NativePaths  map[string][]uint32
	Recoveries   []RecoveryCandidate
}

// Record folds one run into the entry for key.
func (s *HintStore) Record(key HintKey, p *workflow.Program, policy PolicyDocument, u HintUpdate) (string, error) {
	c := p.Capability()
	return s.update(key, func(entry *HintEntry, now string) {
		entry.Settle.add(u.SettleMillis, c.Limits)
		if !u.Verified {
			return
		}
		for name, rung := range u.Rungs {
			target, ok := c.Targets[name]
			// A rung past the ladder is a hint itself, not a reviewed rung.
			if !ok || rung < 0 || rung >= len(target.Ladder()) {
				continue
			}
			t := entry.Targets[name]
			t.hit(rung, u.NativePaths[name], now)
			entry.Targets[name] = t
		}
		for _, r := range u.Recoveries {
			if learnableRecovery(r.ActionKind, r.BlockingName, r.Target, policy) {
				entry.learnRecovery(r, now)
			}
		}
	})
}

func (t *TargetHints) hit(rung int, path []uint32, now string) {
	if t.RungSuccesses == nil {
		t.RungSuccesses = map[int]int{}
	}
	t.RungSuccesses[rung]++
	if len(path) > 0 {
		if t.NativePaths == nil {
			t.NativePaths = map[int][]uint32{}
		}
		t.NativePaths[rung] = slices.Clone(path)
	}
	t.UpdatedAt = now
}

func (s *SettleStats) add(sampleMS int64, limits workflow.Limits) {
	if sampleMS <= 0 {
		return
	}
	s.SamplesMillis = append(s.SamplesMillis, sampleMS)
	if extra := len(s.SamplesMillis) - maxSettleSamples; extra > 0 {
		s.SamplesMillis = slices.Clone(s.SamplesMillis[extra:])
	}
	sorted := slices.Sorted(slices.Values(s.SamplesMillis))
	rank := func(p float64) int64 { return sorted[max(int(math.Ceil(p*float64(len(sorted))))-1, 0)] }
	s.P50Millis, s.P90Millis = rank(0.50), rank(0.90)
	s.RecommendedMS = boundedRecommendedSettle(s.P90Millis, limits)
}

// settleSample is the settle time one opening of the window shows. waited is
// what the hints already waited. A first capture that succeeds says only that the
// window needed no more than that, so it asks for a little less next time;
// counting the wait itself as need would raise it with every run.
func settleSample(elapsed, waited time.Duration, retries int) int64 {
	if retries == 0 {
		return waited.Milliseconds() * 3 / 4
	}
	return max(elapsed.Milliseconds(), int64(retries)*observeRetryPauseMS)
}

func (entry *HintEntry) learnRecovery(cand RecoveryCandidate, now string) {
	raw, _ := json.Marshal([]any{cand.ActionKind, cand.BlockingName, cand.BlockingRole, cand.Target})
	id := "learned_" + digest(raw)[:16]
	if i := slices.IndexFunc(entry.Recoveries, func(r LearnedRecovery) bool { return r.ID == id }); i >= 0 {
		entry.Recoveries[i].SuccessCount++
		entry.Recoveries[i].LearnedAt = now
		return
	}
	if len(entry.Recoveries) >= maxLearnedRecoveries {
		return
	}
	entry.Recoveries = append(entry.Recoveries, LearnedRecovery{
		ID:           id,
		Source:       cand.Source,
		BlockingName: cand.BlockingName,
		BlockingRole: cand.BlockingRole,
		ActionKind:   cand.ActionKind,
		Target:       cand.Target,
		SuccessCount: 1,
		LearnedAt:    now,
	})
}

// RecordDrift folds a read-only drift check into the entry for key.
func (s *HintStore) RecordDrift(key HintKey, report DriftReport, settleMS int64, limits workflow.Limits) (string, error) {
	return s.update(key, func(entry *HintEntry, now string) {
		for _, d := range report.Targets {
			if !d.Found || d.Ambiguous || d.StrategyIndex < 0 {
				continue
			}
			t := entry.Targets[d.Target]
			t.hit(d.StrategyIndex, d.NodeNativePath, now)
			entry.Targets[d.Target] = t
		}
		entry.Settle.add(settleMS, limits)
	})
}

// RecordVisualAnchor keeps an anchor a person made for target.
func (s *HintStore) RecordVisualAnchor(key HintKey, target string, anchor workflow.VisualAnchor) (string, error) {
	if target == "" {
		return "", errors.New("a target name is required to keep a visual anchor")
	}
	if err := anchor.Validate(); err != nil {
		return "", err
	}
	return s.update(key, func(entry *HintEntry, now string) {
		t := entry.Targets[target]
		t.VisualAnchor, t.UpdatedAt = &anchor, now
		entry.Targets[target] = t
	})
}

// runLearning gathers what one run shows for later runs. runEntry.mu guards it.
type runLearning struct {
	started    time.Time
	waited     time.Duration
	firstFrame time.Time
	retries    int
	rungs      map[string]int
	paths      map[string][]uint32
	recoveries []RecoveryCandidate
}

// compiledRung is the rung of the compiled ladder a tried position stands for.
func compiledRung(record computer.Record) int {
	if record.Event != nil {
		if rung := record.Event.Observation.LadderRung; rung != nil {
			return *rung
		}
		return record.Event.Observation.StrategyIndex
	}
	if i := record.StrategyIndex; i >= 0 && i < len(record.LadderOrder) {
		return record.LadderOrder[i]
	}
	return record.StrategyIndex
}

func (l *runLearning) observe(record computer.Record) {
	if o := record.Observation; record.Kind == "observation" && o != nil && o.Complete {
		if l.firstFrame.IsZero() {
			l.firstFrame = time.Now()
		}
		if record.Target != "" && len(record.NativePath) > 0 {
			if l.paths == nil {
				l.paths = map[string][]uint32{}
			}
			l.paths[record.Target] = slices.Clone(record.NativePath)
		}
	}
	if record.Kind != "event" || record.Event == nil {
		return
	}
	switch o := record.Event.Observation; {
	case record.Event.Kind == "observe_failed" && l.firstFrame.IsZero():
		l.retries++
	case record.Event.Kind == "observed" && o.Complete && o.Matches == 1 && o.Target != "":
		if l.rungs == nil {
			l.rungs = map[string]int{}
		}
		l.rungs[o.Target] = compiledRung(record)
	}
}

func (l *runLearning) update(verified bool) HintUpdate {
	u := HintUpdate{Verified: verified, Rungs: maps.Clone(l.rungs), NativePaths: maps.Clone(l.paths), Recoveries: slices.Clone(l.recoveries)}
	if !l.firstFrame.IsZero() {
		u.SettleMillis = settleSample(l.firstFrame.Sub(l.started), l.waited, l.retries)
	}
	return u
}

// noteRecovery remembers a press that cleared what paused the run. An agent's
// press teaches nothing: it would then be repeated in runs a person attends.
func (a *App) noteRecovery(e *runEntry, source, kind string, target PolicySelector, o *computer.Observation) {
	if a.actsForAgent(a.runOperator(e)) {
		return
	}
	blocking, role := blockingNotice(o, target)
	if blocking == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.learning.recoveries = append(e.learning.recoveries, RecoveryCandidate{Source: source, BlockingName: blocking, BlockingRole: role, ActionKind: kind, Target: target})
}

// blockingNotice finds the notice that a press on pressed cleared: the nearest
// thing around the control that is a notice by its role or its name, or else the
// one text beside the control that says so. What the tree does not tie to the
// control is not the notice, whatever it is called, and then nothing is learned:
// the recovery would run in a later run because an unrelated link was on screen.
func blockingNotice(o *computer.Observation, pressed PolicySelector) (name, role string) {
	if o == nil {
		return "", ""
	}
	byID := make(map[string]computer.Node, len(o.Nodes))
	var control computer.Node
	found := 0
	for _, n := range o.Nodes {
		byID[n.ID] = n
		if n.Role == pressed.Role && n.Name == pressed.Name {
			control = n
			found++
		}
	}
	if found != 1 {
		return "", ""
	}
	for at, left := control, len(o.Nodes); at.Parent != nil && left > 0; left-- {
		parent, ok := byID[*at.Parent]
		if !ok {
			break
		}
		if role := strings.ToLower(parent.Role); parent.Name != "" && role != "window" && role != "application" && (saysNotice(role) || saysNotice(parent.Name)) {
			return parent.Name, parent.Role
		}
		at = parent
	}
	var beside []computer.Node
	for _, n := range o.Nodes {
		if n.ID != control.ID && samePointee(n.Parent, control.Parent) && !n.Editable && len(n.Actions) == 0 &&
			n.Name != "" && (saysNotice(n.Role) || strings.Contains(strings.ToLower(n.Role), "text") && saysNotice(n.Name)) {
			beside = append(beside, n)
		}
	}
	if len(beside) != 1 {
		return "", ""
	}
	return beside[0].Name, beside[0].Role
}

func saysNotice(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc([]string{"notice", "alert", "dialog", "modal", "banner"}, func(word string) bool { return strings.Contains(text, word) })
}

func samePointee(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// readOnlyAllowlist is the policy's read-only targets, for assisted recovery.
func (p PolicyDocument) readOnlyAllowlist() []computer.Selector {
	var out []computer.Selector
	for _, s := range p.ReadOnlyTargets {
		out = append(out, s.toComputer())
	}
	return out
}

// RequireValidHintsForUnattended refuses a capability whose run hints, for any
// tier, are damaged. An attended run goes on without them instead.
func (a *App) RequireValidHintsForUnattended(capabilityPath, tenant string) error {
	binding, err := a.profile(tenant)
	if err != nil {
		return err
	}
	p, _, err := a.compileForBinding(capabilityPath, binding, false)
	if err != nil {
		return err
	}
	plans, err := a.planTiers(p, tenant, "", false)
	if err != nil {
		return err
	}
	for _, tier := range plans {
		if _, _, _, err := a.hints.Load(hintKeyFor(tier.program, tenant)); err != nil {
			return fmt.Errorf("unattended replay: %w", err)
		}
	}
	return nil
}

// ExportHintsOverlay writes what a tenant's runs learned as an overlay for
// review: reviewed rungs in the order that resolves, and a rung narrowed to where
// the control was. It must pass the checks a profile's own overlay passes, so a
// target whose rungs the policy does not name is left out.
func (a *App) ExportHintsOverlay(capabilityPath, tenant string) (workflow.Overlay, []byte, error) {
	fail := func(err error) (workflow.Overlay, []byte, error) { return workflow.Overlay{}, nil, err }
	binding, err := a.profile(tenant)
	if err != nil {
		return fail(err)
	}
	p, binding, err := a.compileForBinding(capabilityPath, binding, false)
	if err != nil {
		return fail(err)
	}
	c := p.Capability()
	type hintSource struct {
		program *workflow.Program
		entry   HintEntry
	}
	var sources []hintSource
	if len(c.Tiers) == 0 {
		entry, _, exists, err := a.hints.Load(hintKeyFor(p, tenant))
		if err != nil {
			return fail(err)
		}
		if exists {
			sources = append(sources, hintSource{program: p, entry: entry})
		}
	} else {
		if entry, _, exists, err := a.hints.Load(hintKeyFor(p, tenant)); err != nil {
			return fail(err)
		} else if exists {
			sources = append(sources, hintSource{program: p, entry: entry})
		}
		for _, t := range c.Tiers {
			tp, err := p.SelectTier(t.Name)
			if err != nil {
				return fail(err)
			}
			entry, _, exists, err := a.hints.Load(hintKeyFor(tp, tenant))
			if err != nil {
				return fail(err)
			}
			if exists {
				sources = append(sources, hintSource{program: tp, entry: entry})
			}
		}
	}
	if len(sources) == 0 {
		return fail(fmt.Errorf("no run hints for tenant %q and capability %s@%s as it is now", tenant, c.ID, c.Revision))
	}
	// If two declarations of the same target name have different base selectors
	// across top-level and tier targets, exporting that target into a flat
	// workflow.Overlay.Targets map would overwrite one tier's selector with
	// another's in workflow.ApplyOverlay. Mark such targets ambiguous and skip.
	ambiguous := map[string]bool{}
	declared := map[string]workflow.Selector{}
	recordDeclared := func(targets map[string]workflow.Selector) {
		for name, sel := range targets {
			if prev, ok := declared[name]; ok {
				if !selectorsEqual(prev, sel) {
					ambiguous[name] = true
				}
			} else {
				declared[name] = sel
			}
		}
	}
	recordDeclared(c.Targets)
	for _, t := range c.Tiers {
		recordDeclared(t.Targets)
	}
	// The entry was learned with the tenant's overlay applied, so that is kept.
	overlay := workflow.Overlay{SchemaVersion: workflow.SchemaVersion, CapabilityID: c.ID, Revision: c.Revision, Tenant: tenant}
	if binding.Overlay != nil {
		overlay = *binding.Overlay
	}
	overlay.Targets = maps.Clone(overlay.Targets)
	if overlay.Targets == nil {
		overlay.Targets = map[string]workflow.Selector{}
	}
	candidates := map[string]workflow.Selector{}
	for _, src := range sources {
		for name, selector := range src.program.Capability().Targets {
			if ambiguous[name] {
				continue
			}
			t, ok := src.entry.Targets[name]
			if !ok {
				continue
			}
			compiled := selector.Ladder()
			order := t.learnedOrder(len(compiled))
			rungs := make([]workflow.Selector, 0, len(compiled)+1)
			for _, i := range order {
				rungs = append(rungs, compiled[i].Clone())
			}
			narrowed, ok := t.learnedPathRung(compiled)
			if ok {
				rungs = append(rungs, narrowed)
			}
			if !ok && slices.IsSorted(order) {
				continue
			}
			learned := workflow.Selector{Strategies: rungs, Rationale: cmp.Or(selector.Rationale, "learned from verified runs of tenant "+tenant), Stability: cmp.Or(selector.Stability, "semantic")}
			if assertOverlayWithinPolicy(workflow.Overlay{Targets: map[string]workflow.Selector{name: learned}}, binding.Policy) != nil {
				continue
			}
			if prev, seen := candidates[name]; seen {
				if !selectorsEqual(prev, learned) {
					delete(candidates, name)
					ambiguous[name] = true
				}
				continue
			}
			candidates[name] = learned
		}
	}
	adapted := 0
	for name, learned := range candidates {
		overlay.Targets[name] = learned
		adapted++
	}
	if adapted == 0 {
		return fail(errors.New("the run hints hold nothing an overlay within the policy could change"))
	}
	raw, err := json.MarshalIndent(overlay, "", "  ")
	if err != nil {
		return fail(err)
	}
	raw = append(raw, '\n')
	base, err := readBounded(a.resolve(capabilityPath), workflow.MaxArtifactBytes)
	if err != nil {
		return fail(err)
	}
	compiled, err := workflow.CompileWithOverlay(base, raw)
	if err != nil {
		return fail(fmt.Errorf("exported overlay: %w", err))
	}
	if err := assertOverlayWithinPolicy(overlay, binding.Policy); err != nil {
		return fail(err)
	}
	if err := validateProgram(compiled, binding.Profile, binding.Policy, false); err != nil {
		return fail(fmt.Errorf("exported overlay: %w", err))
	}
	return overlay, raw, nil
}

func selectorsEqual(a, b workflow.Selector) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ra, rb)
}
