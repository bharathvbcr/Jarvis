package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Jarvis/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	taskMemorySchemaVersion = 1
	maxTaskMemoryBytes      = 16 << 20
	// taskMemoryLockTimeout bounds the wait for another process's write.
	taskMemoryLockTimeout           = 5 * time.Second
	maxTrajectoriesStored           = 256
	maxDescriptionsPerEntry         = 32
	defaultTrajectoryHintLimit      = 3
	defaultTrajectoryPromptMaxBytes = 2048
)

// UIFingerprint captures non-sensitive structural metadata of the target window
// (window title + sorted unique control role/name labels) to improve routing
// precision without storing raw field values or screenshots.
type UIFingerprint struct {
	WindowTitle   string   `json:"window_title,omitempty"`
	ControlLabels []string `json:"control_labels,omitempty"`
	Digest        string   `json:"digest,omitempty"`
}

// FingerprintFromObservation computes a scrubbed structural UI fingerprint from
// a desktop observation. Control values are deliberately excluded.
func FingerprintFromObservation(obs *computer.Observation, clean func(string) string) UIFingerprint {
	if obs == nil {
		return UIFingerprint{}
	}
	scrub := clean
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	title := strings.TrimSpace(scrub(obs.Surface.Title))
	labelSet := map[string]struct{}{}
	for _, n := range obs.Nodes {
		role := strings.TrimSpace(strings.ToLower(n.Role))
		name := strings.TrimSpace(scrub(n.Name))
		if name == "" {
			continue
		}
		label := role + ":" + name
		labelSet[label] = struct{}{}
	}
	labels := make([]string, 0, len(labelSet))
	for l := range labelSet {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	fp := UIFingerprint{
		WindowTitle:   title,
		ControlLabels: labels,
	}
	fp.Digest = fingerprintDigest(fp)
	return fp
}

// FingerprintFromCapability derives a structural UI fingerprint from a compiled
// capability's declared target selectors and tenant window title.
func FingerprintFromCapability(windowTitle string, cap workflow.Capability) UIFingerprint {
	labelSet := map[string]struct{}{}
	for _, sel := range cap.Targets {
		for _, rung := range sel.Ladder() {
			name := strings.TrimSpace(rung.Name)
			if name == "" {
				continue
			}
			role := strings.TrimSpace(strings.ToLower(rung.Role))
			labelSet[role+":"+name] = struct{}{}
		}
	}
	labels := make([]string, 0, len(labelSet))
	for l := range labelSet {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	fp := UIFingerprint{
		WindowTitle:   strings.TrimSpace(windowTitle),
		ControlLabels: labels,
	}
	fp.Digest = fingerprintDigest(fp)
	return fp
}

func fingerprintDigest(fp UIFingerprint) string {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(fp.WindowTitle)))
	h.Write([]byte{0})
	for _, l := range fp.ControlLabels {
		h.Write([]byte(strings.ToLower(l)))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TaskMemoryEntry indexes one verified or distilled capability revision for
// exact and semantic routing. Sensitive input values are never stored here.
type TaskMemoryEntry struct {
	Tenant            string               `json:"tenant"`
	Application       string               `json:"application"`
	IntentHash        string               `json:"intent_hash"`
	TaskDescriptions  []string             `json:"task_descriptions"`
	CapabilityID      string               `json:"capability_id"`
	Revision          string               `json:"revision"`
	CapabilitySHA256  string               `json:"capability_sha256"`
	CapabilityPath    string               `json:"capability_path"`
	Parameters        []workflow.Parameter `json:"parameters,omitempty"`
	ReadOnly          bool                 `json:"read_only"`
	WindowFingerprint UIFingerprint        `json:"window_fingerprint,omitempty"`
	Stability         *catalog.Stability   `json:"stability,omitempty"`
	// DriftedAt is set when a replay of this revision last failed to find one of
	// its controls, and cleared when one succeeds. Routing tries such a revision
	// only after the others.
	DriftedAt string `json:"drifted_at,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// TrajectoryRecord persists a scrubbed discovery or replay step trace so the
// asynchronous distiller can generalize non-sensitive inputs across runs.
type TrajectoryRecord struct {
	RunID             string                       `json:"run_id"`
	Tenant            string                       `json:"tenant"`
	Application       string                       `json:"application"`
	IntentHash        string                       `json:"intent_hash"`
	Task              string                       `json:"task"`
	Mode              string                       `json:"mode"` // "discovery" or "replay"
	Succeeded         bool                         `json:"succeeded"`
	FailureReason     string                       `json:"failure_reason,omitempty"`
	CapabilityID      string                       `json:"capability_id,omitempty"`
	Revision          string                       `json:"revision,omitempty"`
	Parameters        []workflow.Parameter         `json:"parameters,omitempty"`
	Targets           map[string]workflow.Selector `json:"targets,omitempty"`
	Steps             []workflow.Step              `json:"steps,omitempty"`
	NonSensitiveVals  map[string]string            `json:"non_sensitive_values,omitempty"`
	WindowFingerprint UIFingerprint                `json:"window_fingerprint,omitempty"`
	RecordedAt        string                       `json:"recorded_at"`
}

type taskMemoryDoc struct {
	SchemaVersion int                `json:"schema_version"`
	Entries       []TaskMemoryEntry  `json:"entries"`
	Trajectories  []TrajectoryRecord `json:"trajectories"`
	Tiers         []TierHealth       `json:"tiers,omitempty"`
}

// TaskMemoryStore persists task routing metadata and scrubbed trajectories
// under <root>/.local/task-memory/store.json.
type TaskMemoryStore struct {
	mu   sync.Mutex
	path string
}

func newTaskMemoryStore(root string) *TaskMemoryStore {
	return &TaskMemoryStore{
		path: filepath.Join(root, ".local", "task-memory", "store.json"),
	}
}

// TaskMemoryPath returns the on-disk path of the persistent task-memory store.
func (a *App) TaskMemoryPath() string {
	return a.taskMemory.path
}

// IntentHash computes the canonical Stage-1 exact match key for (tenant, application, task).
func IntentHash(tenant, application, task string) string {
	h := sha256.New()
	h.Write([]byte(normalizeIntentText(tenant)))
	h.Write([]byte{0})
	h.Write([]byte(normalizeIntentText(application)))
	h.Write([]byte{0})
	h.Write([]byte(normalizeIntentText(task)))
	return hex.EncodeToString(h.Sum(nil))
}

// buildTaskScrubber constructs a scrubber combining credential secrets and all
// input values not declared safe, so no secret ever enters task memory or semantic indexes.
func (a *App) buildTaskScrubber(profile Profile, inputs map[string]workflow.Value) func(string) string {
	scrubber := a.newScrubber()
	watched := sensitiveInputValues(profile, inputs)
	return func(text string) string {
		return redactWatched(scrubber.Clean(text), watched)
	}
}

// sensitiveInputValues lists every input value the profile does not declare
// non-sensitive. An undeclared name gets no benefit of the doubt.
func sensitiveInputValues(profile Profile, inputs map[string]workflow.Value) []string {
	safe := map[string]bool{}
	for _, p := range profile.Parameters {
		safe[p.Name] = !p.Sensitive
	}
	var watched []string
	for name, value := range inputs {
		if !safe[name] && value.Text != "" {
			watched = append(watched, value.Text)
		}
	}
	return watched
}

func cloneFingerprint(fp UIFingerprint) UIFingerprint {
	fp.ControlLabels = slices.Clone(fp.ControlLabels)
	return fp
}

func (e TaskMemoryEntry) clone() TaskMemoryEntry {
	e.TaskDescriptions = slices.Clone(e.TaskDescriptions)
	e.Parameters = slices.Clone(e.Parameters)
	e.WindowFingerprint = cloneFingerprint(e.WindowFingerprint)
	if e.Stability != nil {
		st := *e.Stability
		e.Stability = &st
	}
	return e
}

// scrubJSON returns v with every string in it cleaned, keys included. A value
// that does not survive the round trip is dropped, never stored unscrubbed.
func scrubJSON[T any](v T, clean func(string) string) T {
	var zero T
	raw, err := json.Marshal(v)
	if err != nil {
		return zero
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return zero
	}
	var walk func(any) any
	walk = func(node any) any {
		switch n := node.(type) {
		case string:
			return clean(n)
		case []any:
			for i := range n {
				n[i] = walk(n[i])
			}
			return n
		case map[string]any:
			out := make(map[string]any, len(n))
			for k, child := range n {
				out[clean(k)] = walk(child)
			}
			return out
		}
		return node
	}
	if raw, err = json.Marshal(walk(tree)); err != nil {
		return zero
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero
	}
	return out
}

// lock takes the store for one read, change and write, in this process and
// against others. Reads need neither: the file is replaced whole.
func (s *TaskMemoryStore) lock() (unlock func(), err error) {
	s.mu.Lock()
	release, err := lockLocalState(s.path + ".lock")
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return func() { release(); s.mu.Unlock() }, nil
}

// lockLocalState takes a cross-process lock on one advisory file under .local.
// A platform without such locks keeps the lock within the process.
func lockLocalState(path string) (unlock func(), err error) {
	ctx, cancel := context.WithTimeout(context.Background(), taskMemoryLockTimeout)
	defer cancel()
	unlock, err = filelock.Lock(ctx, path)
	if errors.Is(err, filelock.ErrUnsupported) {
		return func() {}, nil
	}
	return unlock, err
}

func (s *TaskMemoryStore) loadLocked() (taskMemoryDoc, error) {
	// A store from before saves were bounded can be larger; the next save trims it.
	raw, err := readBounded(s.path, 8*maxTaskMemoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return taskMemoryDoc{SchemaVersion: taskMemorySchemaVersion}, nil
	}
	if err != nil {
		return taskMemoryDoc{}, err
	}
	var doc taskMemoryDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return taskMemoryDoc{}, err
	}
	if doc.SchemaVersion != taskMemorySchemaVersion {
		return taskMemoryDoc{}, fmt.Errorf("task memory has unsupported schema version %d", doc.SchemaVersion)
	}
	return doc, nil
}

func (s *TaskMemoryStore) saveLocked(doc taskMemoryDoc) error {
	doc.SchemaVersion = taskMemorySchemaVersion
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if len(data) >= maxTaskMemoryBytes {
		if doc, err = trimTaskMemory(doc); err != nil {
			return err
		}
	}
	return writeJSON(s.path, doc)
}

// trimTaskMemory keeps the most recent records that fit: capabilities first,
// since routing needs them, then traces.
func trimTaskMemory(doc taskMemoryDoc) (taskMemoryDoc, error) {
	room := maxTaskMemoryBytes - 4096 // for the document around the records
	size := func(v any) (int, error) {
		// Records sit two levels deep, so each line is indented by four more.
		raw, err := json.MarshalIndent(v, "    ", "  ")
		return len(raw) + 6, err
	}
	tiers, err := size(doc.Tiers) // few and small
	if err != nil {
		return doc, err
	}
	room -= tiers
	newest := slices.Clone(doc.Entries)
	slices.SortStableFunc(newest, func(a, b TaskMemoryEntry) int { return strings.Compare(b.UpdatedAt, a.UpdatedAt) })
	doc.Entries = nil
	for _, e := range newest {
		n, err := size(e)
		if err != nil {
			return doc, err
		}
		if n <= room {
			room -= n
			doc.Entries = append(doc.Entries, e)
		}
	}
	slices.Reverse(doc.Entries)
	recent := doc.Trajectories
	doc.Trajectories = nil
	for _, rec := range slices.Backward(recent) {
		n, err := size(rec)
		if err != nil {
			return doc, err
		}
		if n <= room {
			room -= n
			doc.Trajectories = append(doc.Trajectories, rec)
		}
	}
	slices.Reverse(doc.Trajectories)
	return doc, nil
}

// Entries reads all indexed task-memory entries.
func (s *TaskMemoryStore) Entries() ([]TaskMemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	return doc.Entries, nil
}

// Trajectories reads all persisted trajectory records.
func (s *TaskMemoryStore) Trajectories() ([]TrajectoryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	return doc.Trajectories, nil
}

// UpsertEntry indexes or updates a capability entry in task memory.
// All task descriptions and window labels are scrubbed via clean before storage.
func (s *TaskMemoryStore) UpsertEntry(entry TaskMemoryEntry, clean func(string) string) error {
	if clean == nil {
		clean = func(v string) string { return v }
	}
	entry = entry.clone()
	entry.Tenant = strings.TrimSpace(entry.Tenant)
	entry.Application = strings.TrimSpace(entry.Application)
	entry.WindowFingerprint.WindowTitle = strings.TrimSpace(clean(entry.WindowFingerprint.WindowTitle))
	for i := range entry.WindowFingerprint.ControlLabels {
		entry.WindowFingerprint.ControlLabels[i] = strings.TrimSpace(clean(entry.WindowFingerprint.ControlLabels[i]))
	}
	if len(entry.WindowFingerprint.ControlLabels) > 0 || entry.WindowFingerprint.WindowTitle != "" {
		entry.WindowFingerprint.Digest = fingerprintDigest(entry.WindowFingerprint)
	}
	cleanedDescs := make([]string, 0, len(entry.TaskDescriptions))
	for _, d := range entry.TaskDescriptions {
		d = strings.TrimSpace(clean(d))
		if d != "" && !slices.Contains(cleanedDescs, d) {
			cleanedDescs = append(cleanedDescs, d)
		}
	}
	entry.TaskDescriptions = cleanedDescs
	if entry.IntentHash == "" && len(cleanedDescs) > 0 {
		entry.IntentHash = IntentHash(entry.Tenant, entry.Application, cleanedDescs[0])
	}
	entry.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range doc.Entries {
		cur := &doc.Entries[i]
		if cur.Tenant == entry.Tenant && cur.Application == entry.Application &&
			cur.CapabilityID == entry.CapabilityID && cur.Revision == entry.Revision {
			mergedDescs := append([]string(nil), cur.TaskDescriptions...)
			for _, d := range entry.TaskDescriptions {
				if !slices.Contains(mergedDescs, d) {
					mergedDescs = append(mergedDescs, d)
				}
			}
			if len(mergedDescs) > maxDescriptionsPerEntry {
				mergedDescs = mergedDescs[len(mergedDescs)-maxDescriptionsPerEntry:]
			}
			entry.TaskDescriptions = mergedDescs
			if entry.Stability == nil && cur.Stability != nil {
				st := *cur.Stability
				entry.Stability = &st
			}
			if cur.IntentHash != "" {
				// The first phrasing stays the key; later ones match exactly
				// through the descriptions.
				entry.IntentHash = cur.IntentHash
			}
			if entry.DriftedAt == "" {
				entry.DriftedAt = cur.DriftedAt
			}
			doc.Entries[i] = entry
			return s.saveLocked(doc)
		}
	}
	doc.Entries = append(doc.Entries, entry)
	return s.saveLocked(doc)
}

// Drifted reports whether the last replay of this exact revision for the tenant
// failed to find one of its controls.
func (s *TaskMemoryStore) Drifted(tenant string, entry catalog.Entry) (bool, error) {
	entries, err := s.Entries()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(entries, func(e TaskMemoryEntry) bool {
		return e.DriftedAt != "" && (e.Tenant == "" || e.Tenant == tenant) &&
			e.CapabilityID == entry.ID && e.Revision == entry.Revision && e.CapabilitySHA256 == entry.SHA256
	}), nil
}

// UpdateStability updates the stored stability metrics for every task-memory
// entry matching (capabilityID, revision, sha256).
func (s *TaskMemoryStore) UpdateStability(capabilityID, revision, sha256 string, st catalog.Stability) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	changed := false
	for i := range doc.Entries {
		e := &doc.Entries[i]
		if e.CapabilityID == capabilityID && e.Revision == revision && (sha256 == "" || e.CapabilitySHA256 == sha256) {
			cp := st
			e.Stability = &cp
			e.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked(doc)
}

// SetDrifted records whether the last replay of a capability revision drifted,
// adding the entry when the revision was only in the catalog.
func (s *TaskMemoryStore) SetDrifted(entry TaskMemoryEntry, drifted bool) error {
	at := ""
	if drifted {
		at = time.Now().UTC().Format(time.RFC3339Nano)
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range doc.Entries {
		cur := &doc.Entries[i]
		if cur.Tenant == entry.Tenant && cur.Application == entry.Application && cur.CapabilityID == entry.CapabilityID && cur.Revision == entry.Revision {
			if (cur.DriftedAt != "") == drifted {
				return nil
			}
			cur.DriftedAt = at
			return s.saveLocked(doc)
		}
	}
	if !drifted {
		return nil
	}
	entry = entry.clone()
	entry.DriftedAt, entry.UpdatedAt = at, at
	doc.Entries = append(doc.Entries, entry)
	return s.saveLocked(doc)
}

// matchesPhrase reports whether the task text is one this entry was indexed
// under, ignoring case and spacing.
func (e TaskMemoryEntry) matchesPhrase(intentHash string) bool {
	if e.IntentHash != "" && e.IntentHash == intentHash {
		return true
	}
	for _, d := range e.TaskDescriptions {
		if IntentHash(e.Tenant, e.Application, d) == intentHash {
			return true
		}
	}
	return false
}

// AppendTrajectory persists a scrubbed discovery or replay trajectory record.
func (s *TaskMemoryStore) AppendTrajectory(rec TrajectoryRecord, clean func(string) string) error {
	if clean == nil {
		clean = func(v string) string { return v }
	}
	rec.WindowFingerprint = cloneFingerprint(rec.WindowFingerprint)
	// A step can carry a literal the model chose, such as an expected value.
	rec.Steps = scrubJSON(rec.Steps, clean)
	rec.Targets = scrubJSON(rec.Targets, clean)
	rec.Task = strings.TrimSpace(clean(rec.Task))
	rec.FailureReason = strings.TrimSpace(clean(rec.FailureReason))
	rec.WindowFingerprint.WindowTitle = strings.TrimSpace(clean(rec.WindowFingerprint.WindowTitle))
	for i := range rec.WindowFingerprint.ControlLabels {
		rec.WindowFingerprint.ControlLabels[i] = strings.TrimSpace(clean(rec.WindowFingerprint.ControlLabels[i]))
	}
	if len(rec.WindowFingerprint.ControlLabels) > 0 || rec.WindowFingerprint.WindowTitle != "" {
		rec.WindowFingerprint.Digest = fingerprintDigest(rec.WindowFingerprint)
	}
	if len(rec.NonSensitiveVals) > 0 {
		scrubbedVals := make(map[string]string, len(rec.NonSensitiveVals))
		for k, v := range rec.NonSensitiveVals {
			scrubbedVals[k] = clean(v)
		}
		rec.NonSensitiveVals = scrubbedVals
	}
	if rec.IntentHash == "" && rec.Task != "" {
		rec.IntentHash = IntentHash(rec.Tenant, rec.Application, rec.Task)
	}
	if rec.RecordedAt == "" {
		rec.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	doc.Trajectories = append(doc.Trajectories, rec)
	if len(doc.Trajectories) > maxTrajectoriesStored {
		doc.Trajectories = doc.Trajectories[len(doc.Trajectories)-maxTrajectoriesStored:]
	}
	return s.saveLocked(doc)
}

// MatchTrajectories filters persisted trajectories by tenant and application,
// ranks them deterministically by task token overlap, window fingerprint match,
// outcome, and recency, and returns up to limit matches.
func (s *TaskMemoryStore) MatchTrajectories(tenant, application, task string, fp UIFingerprint, limit int) ([]TrajectoryRecord, error) {
	if s == nil {
		return nil, nil
	}
	tenant = strings.TrimSpace(tenant)
	application = strings.TrimSpace(application)
	if application == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultTrajectoryHintLimit
	}
	recs, err := s.Trajectories()
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}

	wantHash := ""
	if strings.TrimSpace(task) != "" {
		wantHash = IntentHash(tenant, application, task)
	}
	qTokens := tokenizeSemantic(task)

	type rankedTrajectory struct {
		rec   TrajectoryRecord
		score float64
		index int
	}
	var matches []rankedTrajectory
	for i, rec := range recs {
		if len(rec.Steps) == 0 {
			continue
		}
		if strings.TrimSpace(rec.Application) != application {
			continue
		}
		if strings.TrimSpace(rec.Tenant) != tenant {
			continue
		}
		exactTask := wantHash != "" && (rec.IntentHash == wantHash || IntentHash(rec.Tenant, rec.Application, rec.Task) == wantHash)
		textScore := 0.0
		if exactTask {
			textScore = 1.0
		} else if len(qTokens) > 0 && strings.TrimSpace(rec.Task) != "" {
			tokSim := tokenCosineSimilarity(qTokens, tokenizeSemantic(rec.Task))
			triSim := trigramSimilarity(task, rec.Task)
			textScore = 0.75*tokSim + 0.25*triSim
		}
		fpSim := fingerprintSimilarity(fp, rec.WindowFingerprint)
		if !exactTask && textScore == 0 && fpSim == 0 {
			continue
		}
		matches = append(matches, rankedTrajectory{
			rec:   rec,
			score: textScore + 0.25*fpSim,
			index: i,
		})
	}
	if len(matches) == 0 {
		return nil, nil
	}

	slices.SortStableFunc(matches, func(a, b rankedTrajectory) int {
		aBucket := math.Round(a.score * 1000)
		bBucket := math.Round(b.score * 1000)
		return cmp.Or(
			cmp.Compare(bBucket, aBucket),
			boolTrueFirst(a.rec.Succeeded, b.rec.Succeeded),
			strings.Compare(b.rec.RecordedAt, a.rec.RecordedAt),
			cmp.Compare(b.index, a.index),
			strings.Compare(a.rec.RunID, b.rec.RunID),
		)
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]TrajectoryRecord, len(matches))
	for i, m := range matches {
		out[i] = m.rec
	}
	return out, nil
}

func boolTrueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

func (a *App) trajectoryPromptContext(tenant, application, task string, fp UIFingerprint, clean func(string) string) string {
	if a == nil || a.taskMemory == nil || strings.TrimSpace(application) == "" {
		return ""
	}
	matched, err := a.taskMemory.MatchTrajectories(tenant, application, task, fp, defaultTrajectoryHintLimit)
	if err != nil || len(matched) == 0 {
		return ""
	}
	return formatTrajectoryPromptContext(matched, defaultTrajectoryPromptMaxBytes, clean)
}

// formatTrajectoryPromptContext formats matched trajectories into a compact,
// scrubbed, byte-capped advisory section for the initial discovery prompt.
func formatTrajectoryPromptContext(trajectories []TrajectoryRecord, maxBytes int, clean func(string) string) string {
	if len(trajectories) == 0 || maxBytes <= 0 {
		return ""
	}
	scrub := clean
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	collapse := func(s string, maxLen int) string {
		s = strings.Join(strings.Fields(scrub(s)), " ")
		if maxLen > 0 && len(s) > maxLen {
			s = truncateUTF8Bytes(s, maxLen)
		}
		return s
	}

	const header = "Prior task trajectories (advisory hints from previous runs; verify on the current screen):"
	if len(header) >= maxBytes {
		return truncateUTF8Bytes(scrub(header), maxBytes)
	}

	var b strings.Builder
	b.WriteString(header)
	added := 0
	for _, rec := range trajectories {
		taskText := collapse(rec.Task, 120)
		outcome := "succeeded"
		if !rec.Succeeded {
			if reason := collapse(rec.FailureReason, 120); reason != "" {
				outcome = "failed: " + reason
			} else {
				outcome = "failed"
			}
		}
		steps := make([]string, 0, len(rec.Steps))
		for _, step := range rec.Steps {
			kind := collapse(step.Kind, 40)
			if kind == "" {
				continue
			}
			targetName := ""
			if step.Target != "" {
				if sel, ok := rec.Targets[step.Target]; ok {
					targetName = collapse(sel.Primary().Name, 64)
				}
				if targetName == "" {
					targetName = collapse(step.Target, 64)
				}
			}
			if targetName != "" {
				steps = append(steps, fmt.Sprintf("%s(%q)", kind, targetName))
			} else {
				steps = append(steps, kind)
			}
		}
		if len(steps) == 0 {
			continue
		}
		line := fmt.Sprintf("\n- Task: %q [%s] Steps: %s", taskText, outcome, strings.Join(steps, " -> "))
		line = scrub(line)
		if b.Len()+len(line) > maxBytes {
			if added == 0 {
				rem := maxBytes - b.Len()
				if rem > 4 {
					b.WriteString(truncateUTF8Bytes(line, rem))
					added++
				}
			}
			break
		}
		b.WriteString(line)
		added++
	}
	if added == 0 {
		return ""
	}
	out := scrub(b.String())
	if len(out) > maxBytes {
		out = truncateUTF8Bytes(out, maxBytes)
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
