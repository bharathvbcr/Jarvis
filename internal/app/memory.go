package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	memoryOpTimeout = 3 * time.Second
	// memoryIngestTimeout bounds remembering one run, which nobody waits for.
	memoryIngestTimeout = 30 * time.Second
	// memoryPromptTimeout is what a discovery waits for what is remembered.
	memoryPromptTimeout = 200 * time.Millisecond
)

// MemoryStore opens (lazily) and returns Jarvis's dedicated SQLite memory store
// at .local/memory/jarvis-memory.sqlite.
func (a *App) MemoryStore() (*memory.Store, error) {
	a.memoryMu.Lock()
	defer a.memoryMu.Unlock()
	if a.memoryClosed {
		return nil, errors.New("memory store is closed")
	}
	if a.memory != nil {
		return a.memory, nil
	}
	store, err := memory.Open(a.cfg.Root)
	if err != nil {
		return nil, err
	}
	a.memory = store
	return store, nil
}

func (a *App) closeMemoryStore() error {
	a.memoryMu.Lock()
	store := a.memory
	a.memory = nil
	a.memoryClosed = true
	a.memoryMu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

func (a *App) memoryCleaner(privacy computer.PrivacyPolicy) (func(string) string, memory.WriteGuard) {
	scrubber := a.newScrubber()
	watched := append([]string(nil), privacy.Watched...)
	clean := func(text string) string {
		if text == "" {
			return ""
		}
		return redactWatched(scrubber.Clean(text), watched)
	}
	guard := memory.WriteGuard{
		Watched: watched,
		Check: func(field, value string) error {
			if scrubber.Clean(value) != value {
				return memory.ErrSecretRejected
			}
			return nil
		},
	}
	return clean, guard
}

// minimal1x1PNGBase64 is a valid 1x1 transparent PNG used only so
// computer.Sanitize can run its full node/sensitive-target/watched-string
// redaction on screenshot-stripped frame-NNNNNN.json observations; the result's
// image is immediately cleared before any memory write.
const minimal1x1PNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

// Every field is cleaned whole, then cut to the store's bound, since a cut may
// split a secret past recognition. One field the guard still refuses is left
// out: it would make the store refuse the whole run.
func sanitizeObservationForMemory(o computer.Observation, privacy computer.PrivacyPolicy, clean func(string) string, guard memory.WriteGuard) (computer.Observation, error) {
	field := func(text string) string {
		text = truncateForMemory(clean(text))
		if guard.ValidateText("node", text) != nil {
			return "[omitted]"
		}
		return text
	}
	// Never feed real screenshots into memory sanitization. A window needs a
	// frame for computer.Sanitize to run its node redaction, so it gets a 1x1
	// placeholder; any other surface is sanitized without one.
	o.Screenshot = nil
	if o.Surface.RequiresScreenshot() {
		o.Screenshot = &computer.Screenshot{MIMEType: "image/png", Base64: minimal1x1PNGBase64, Width: 1, Height: 1}
	}
	if o.Surface.Kind != "" {
		privacy = capture.ScopeSurface(privacy, o.Surface)
	}
	sanitized, err := computer.Sanitize(o, privacy)
	if err != nil {
		return computer.Observation{}, err
	}
	sanitized = capture.WithoutPixels(sanitized)
	sanitized.Surface.Title = field(sanitized.Surface.Title)
	for i := range sanitized.Nodes {
		sanitized.Nodes[i].ID = field(sanitized.Nodes[i].ID)
		if sanitized.Nodes[i].Parent != nil {
			v := field(*sanitized.Nodes[i].Parent)
			sanitized.Nodes[i].Parent = &v
		}
		sanitized.Nodes[i].Name = field(sanitized.Nodes[i].Name)
		if sanitized.Nodes[i].Identifier != nil {
			v := field(*sanitized.Nodes[i].Identifier)
			sanitized.Nodes[i].Identifier = &v
		}
		if sanitized.Nodes[i].Value != nil {
			v := field(*sanitized.Nodes[i].Value)
			sanitized.Nodes[i].Value = &v
		}
	}
	return sanitized, nil
}

// readFramesForMemory reads redacted frame-NNNNNN.json files from one or more
// tier evidence directories in chronological order without modifying any files
// under evidence/private/<run_id>/. It returns the newest ones, in order, up to
// as many nodes as the store keeps for an application, and how many there are.
func readFramesForMemory(ctx context.Context, dirs []string, privacy computer.PrivacyPolicy, clean func(string) string, guard memory.WriteGuard) ([]memory.FrameSnapshot, int) {
	type frameFile struct {
		dir  string
		name string
	}
	seenDirs := make(map[string]bool, len(dirs))
	var files []frameFile
	for _, dir := range dirs {
		if dir == "" || seenDirs[dir] {
			continue
		}
		seenDirs[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, "frame-") && strings.HasSuffix(name, ".json") && validFramePrefix(strings.TrimSuffix(name, ".json")) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			files = append(files, frameFile{dir: dir, name: name})
		}
	}
	if len(files) == 0 {
		return nil, 0
	}
	var frames []memory.FrameSnapshot
	nodes := 0
	for _, ff := range slices.Backward(files) {
		if nodes >= memory.DefaultMaxNodesPerApp || ctx.Err() != nil {
			break
		}
		raw, err := readBounded(filepath.Join(ff.dir, ff.name), 2<<20)
		if err != nil {
			continue
		}
		obs, err := capture.Decode(raw)
		if err != nil {
			continue
		}
		sanitized, err := sanitizeObservationForMemory(obs, privacy, clean, guard)
		if err != nil {
			continue
		}
		if len(sanitized.Nodes) > 0 && nodes+len(sanitized.Nodes) > memory.DefaultMaxNodesPerApp && len(frames) > 0 {
			break
		}
		frames = append(frames, memory.FrameSnapshot{
			FramePrefix: strings.TrimSuffix(ff.name, ".json"),
			Observation: sanitized,
		})
		nodes += len(sanitized.Nodes)
	}
	slices.Reverse(frames)
	return frames, len(files)
}

// truncateForMemory keeps an error inside the store's per-field bound.
func truncateForMemory(s string) string {
	if len(s) > 2048 {
		return strings.ToValidUTF8(s[:2048], "") + "..."
	}
	return s
}

// rememberRun records a run once it has been reported finished. The run's caller
// and Close's wait for the run never wait for the store.
func (a *App) rememberRun(runCtx context.Context, e *runEntry, binding tenantBinding, kind string, recorder *Recorder, failure error) {
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(failure, context.DeadlineExceeded)
	a.background.start(func(ctx context.Context) {
		select {
		case <-e.done:
		case <-ctx.Done():
			return
		}
		a.ingestFinishedRun(ctx, timedOut, e, binding, kind, recorder, failure)
	})
}

// ingestFinishedRun persists a finished replay or discovery run's redacted UI
// nodes, locator hits, recoveries, and run summary into SQLite. It uses a
// bounded timeout and never modifies evidence/private/<run_id>/ files.
//
// Memory is a convenience, never evidence: a failure to record is dropped so it
// cannot change a run's result.
func (a *App) ingestFinishedRun(ctx context.Context, timedOut bool, e *runEntry, binding tenantBinding, kind string, recorder *Recorder, failure error) {
	if e == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, memoryIngestTimeout)
	defer cancel()
	errorText := ""
	if failure != nil {
		errorText = failure.Error()
	}
	store, err := a.MemoryStore()
	if err != nil {
		return
	}
	e.mu.Lock()
	view := e.view
	startedAt := e.startedAt
	privacy := e.privacy
	appName := e.application
	tenant := e.tenant
	earlierTiers := slices.Clone(e.earlierTiers)
	learnedRecoveries := slices.Clone(e.learning.recoveries)
	e.mu.Unlock()

	if appName == "" {
		appName = binding.Profile.Application
	}
	if appName == "" {
		appName = view.Capability.Application
	}
	if tenant == "" {
		tenant = binding.Profile.Tenant
	}
	if appName == "" || tenant == "" {
		return
	}

	// Collect tier evidence directories in chronological order: startTier prepends
	// each completed tier to earlierTiers, so iterate earlierTiers in reverse and
	// finish with the final tier's EvidenceDir.
	tierDirs := make([]string, 0, len(earlierTiers)+1)
	for i := len(earlierTiers) - 1; i >= 0; i-- {
		tier := earlierTiers[i]
		if tier == nil {
			continue
		}
		tier.mu.Lock()
		dir := tier.view.EvidenceDir
		tier.mu.Unlock()
		if dir != "" {
			tierDirs = append(tierDirs, dir)
		}
	}
	if view.EvidenceDir != "" {
		tierDirs = append(tierDirs, view.EvidenceDir)
	}

	clean, guard := a.memoryCleaner(privacy)
	frames, frameCount := readFramesForMemory(ctx, tierDirs, privacy, clean, guard)

	var hits []evidence.LocatorHit
	var recoveries []evidence.RecoveryApplied
	outcome := view.State.Outcome
	if recorder != nil {
		recorder.mu.Lock()
		bundle := recorder.bundle
		recorder.mu.Unlock()
		for _, h := range bundle.LocatorHits {
			h.Target = clean(h.Target)
			hits = append(hits, h)
		}
		for _, rec := range bundle.Recoveries {
			rec.ID = clean(rec.ID)
			rec.StepID = clean(rec.StepID)
			recoveries = append(recoveries, rec)
		}
		if outcome == "" && bundle.Outcome != nil {
			outcome = bundle.Outcome.ID
		}
	}

	phase := string(view.State.Phase)
	if failure != nil && view.State.Phase != workflow.Unknown && view.State.Phase != workflow.Cancelled {
		phase = string(workflow.Failed)
	}

	var profileRec *memory.ProfileRecord
	if binding.Profile.Application != "" && binding.Profile.Tenant != "" {
		profileRec = &memory.ProfileRecord{
			Application:  clean(binding.Profile.Application),
			Tenant:       clean(binding.Profile.Tenant),
			WindowTitle:  clean(binding.Profile.WindowTitle),
			PolicySHA256: binding.PolicySHA256,
			Platforms:    append([]string(nil), binding.Profile.Platforms...),
		}
	}

	cleanApp := clean(appName)
	cleanTenant := clean(tenant)
	cleanCapID := clean(view.Capability.ID)

	quirks := learnedRecoveryQuirks(cleanApp, cleanTenant, view.RunID, failure, learnedRecoveries, clean, guard)
	if fq, ok := runFailureQuirk(cleanApp, cleanTenant, view.RunID, kind, cleanCapID, phase, timedOut, failure, clean, guard); ok {
		quirks = append(quirks, fq)
	}

	_ = store.IngestRun(ctx, memory.RunIngestion{
		Profile: profileRec,
		Run: memory.RunRecord{
			RunID:              view.RunID,
			Application:        cleanApp,
			Tenant:             cleanTenant,
			Kind:               kind,
			CapabilityID:       cleanCapID,
			CapabilityRevision: clean(view.Capability.Revision),
			Phase:              phase,
			Outcome:            clean(outcome),
			Finished:           true,
			TimedOut:           timedOut,
			ErrorText:          truncateForMemory(clean(errorText)),
			Operator:           view.Operator,
			EvidenceDir:        view.EvidenceDir,
			FrameCount:         frameCount,
			StartedAt:          startedAt,
			FinishedAt:         time.Now().UTC(),
		},
		Frames:      frames,
		LocatorHits: hits,
		Recoveries:  recoveries,
		Quirks:      quirks,
		Guard:       guard,
	})
}

func learnedRecoveryQuirks(appName, tenant, runID string, failure error, recoveries []RecoveryCandidate, clean func(string) string, guard memory.WriteGuard) []memory.QuirkRecord {
	if len(recoveries) == 0 {
		return nil
	}
	out := make([]memory.QuirkRecord, 0, len(recoveries))
	seen := make(map[string]bool, len(recoveries))
	conf := 0.85
	if failure != nil {
		conf = 0.70
	}
	for _, rec := range recoveries {
		blockingName := truncateForMemory(clean(strings.TrimSpace(rec.BlockingName)))
		blockingRole := truncateForMemory(clean(strings.TrimSpace(rec.BlockingRole)))
		targetName := truncateForMemory(clean(strings.TrimSpace(rec.Target.Name)))
		targetRole := truncateForMemory(clean(strings.TrimSpace(rec.Target.Role)))
		actionKind := truncateForMemory(clean(strings.TrimSpace(rec.ActionKind)))
		source := truncateForMemory(clean(strings.TrimSpace(rec.Source)))
		if blockingName == "" || targetName == "" {
			continue
		}
		if blockingRole == "" {
			blockingRole = "notice"
		}
		if targetRole == "" {
			targetRole = "control"
		}
		if actionKind == "" {
			actionKind = "press"
		}
		if source == "" {
			source = "recovery"
		}
		cue := truncateForMemory(clean(fmt.Sprintf("recovery:%s:%s", strings.ToLower(blockingName), strings.ToLower(targetName))))
		if seen[cue] {
			continue
		}
		seen[cue] = true
		desc := truncateForMemory(clean(fmt.Sprintf("Cleared blocking %s %q via %s on %s %q (%s).", blockingRole, blockingName, actionKind, targetRole, targetName, source)))
		if guard.ValidateText("quirk.cue", cue) != nil || guard.ValidateText("quirk.description", desc) != nil {
			continue
		}
		out = append(out, memory.QuirkRecord{
			Application: appName,
			Tenant:      tenant,
			Kind:        "recovery",
			Cue:         cue,
			Description: desc,
			Confidence:  conf,
			SourceRunID: runID,
		})
	}
	return out
}

func runFailureQuirk(appName, tenant, runID, kind, capabilityID, phase string, timedOut bool, failure error, clean func(string) string, guard memory.WriteGuard) (memory.QuirkRecord, bool) {
	if failure == nil || errors.Is(failure, context.Canceled) || phase == string(workflow.Cancelled) {
		return memory.QuirkRecord{}, false
	}
	if kind != "discovery" && kind != "replay" {
		return memory.QuirkRecord{}, false
	}
	category := classifyRunFailure(failure, timedOut)
	cue := fmt.Sprintf("failure:%s:%s", kind, category)
	if capabilityID != "" {
		cue = fmt.Sprintf("failure:%s:%s:%s", kind, strings.ToLower(capabilityID), category)
	}
	cue = truncateForMemory(clean(cue))
	errSummary := truncateForMemory(clean(failure.Error()))
	if errSummary == "" {
		return memory.QuirkRecord{}, false
	}
	desc := fmt.Sprintf("Repeatable %s failure [%s]: %s", kind, category, errSummary)
	if capabilityID != "" {
		desc = fmt.Sprintf("Repeatable %s failure [%s] for %s: %s", kind, category, capabilityID, errSummary)
	}
	desc = truncateForMemory(clean(desc))
	if guard.ValidateText("quirk.cue", cue) != nil || guard.ValidateText("quirk.description", desc) != nil {
		return memory.QuirkRecord{}, false
	}
	return memory.QuirkRecord{
		Application: appName,
		Tenant:      tenant,
		Kind:        "quirk",
		Cue:         cue,
		Description: desc,
		Confidence:  0.60,
		SourceRunID: runID,
	}, true
}

func classifyRunFailure(failure error, timedOut bool) string {
	if timedOut || errors.Is(failure, context.DeadlineExceeded) {
		return "timeout"
	}
	msg := strings.ToLower(failure.Error())
	switch {
	case strings.Contains(msg, "ambiguous") || strings.Contains(msg, "multiple"):
		return "selector_ambiguous"
	case strings.Contains(msg, "not found") || strings.Contains(msg, "no match") || strings.Contains(msg, "missing") || strings.Contains(msg, "selector") || strings.Contains(msg, "locator"):
		return "selector_missing"
	case strings.Contains(msg, "attach") || strings.Contains(msg, "window") || strings.Contains(msg, "focus") || strings.Contains(msg, "process"):
		return "window_attach"
	case strings.Contains(msg, "pause") || strings.Contains(msg, "modal") || strings.Contains(msg, "notice") || strings.Contains(msg, "blocked"):
		return "blocked_ui"
	default:
		return "error"
	}
}

func (a *App) recordAssistOutcomeQuirk(e *runEntry, targetName, blockingName, blockingRole string, admitted bool, failure error) {
	if e == nil {
		return
	}
	store, err := a.MemoryStore()
	if err != nil {
		return
	}
	e.mu.Lock()
	runID := e.view.RunID
	appName := e.application
	if appName == "" {
		appName = e.view.Capability.Application
	}
	tenant := e.tenant
	privacy := e.privacy
	e.mu.Unlock()
	if appName == "" {
		return
	}
	if tenant == "" {
		tenant = "default"
	}
	clean, guard := a.memoryCleaner(privacy)
	targetName = truncateForMemory(clean(strings.TrimSpace(targetName)))
	blockingName = truncateForMemory(clean(strings.TrimSpace(blockingName)))
	blockingRole = truncateForMemory(clean(strings.TrimSpace(blockingRole)))
	roleLabel := blockingRole
	if roleLabel == "" {
		roleLabel = "notice"
	}

	cue := "assist:recovery"
	desc := "Assisted recovery did not admit a safe action."
	conf := 0.55
	if admitted && targetName != "" {
		if blockingName != "" {
			cue = fmt.Sprintf("assist:%s:%s", strings.ToLower(blockingName), strings.ToLower(targetName))
			desc = fmt.Sprintf("Assisted recovery cleared blocking %s %q by pressing safe button %q while paused.", roleLabel, blockingName, targetName)
			conf = 0.85
		} else {
			cue = "assist:" + strings.ToLower(targetName)
			desc = "Assisted recovery admitted safe button " + targetName + " while paused."
			conf = 0.80
		}
	} else if failure != nil {
		errText := truncateForMemory(clean(failure.Error()))
		if blockingName != "" {
			cue = fmt.Sprintf("assist:failed:%s", strings.ToLower(blockingName))
			desc = fmt.Sprintf("Assisted recovery failed on blocking %s %q: %s", roleLabel, blockingName, errText)
		} else {
			desc = "Assisted recovery failed: " + errText
		}
		conf = 0.50
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryOpTimeout)
	defer cancel()
	_, _ = store.UpsertQuirk(ctx, memory.QuirkRecord{
		Application: clean(appName),
		Tenant:      clean(tenant),
		Kind:        "recovery",
		Cue:         truncateForMemory(clean(cue)),
		Description: truncateForMemory(clean(desc)),
		Confidence:  conf,
		SourceRunID: runID,
	}, guard)
}

func (a *App) memoryPromptContext(ctx context.Context, application, tenant, query string, clean func(string) string) string {
	if application == "" {
		return ""
	}
	qctx, cancel := context.WithTimeout(ctx, memoryPromptTimeout)
	defer cancel()
	// Opening the store can wait for another process much longer than that.
	opened := make(chan *memory.Store, 1)
	go func() {
		store, err := a.MemoryStore()
		if err != nil {
			store = nil
		}
		opened <- store
	}()
	var store *memory.Store
	select {
	case store = <-opened:
	case <-qctx.Done():
	}
	if store == nil {
		return ""
	}
	res, err := store.QueryContext(qctx, memory.QueryOptions{
		Application:  application,
		Tenant:       tenant,
		Query:        query,
		MaxQuirks:    6,
		MaxSelectors: 8,
		MaxPaths:     8,
	})
	if err != nil {
		return ""
	}
	block := memory.FormatPromptContext(res, memory.DefaultPromptMaxBytes)
	if block == "" {
		return ""
	}
	if clean != nil {
		return clean(block)
	}
	return block
}

type memoryQuirkPutRequest struct {
	Application string  `json:"application"`
	Tenant      string  `json:"tenant"`
	Kind        string  `json:"kind,omitempty"`
	Cue         string  `json:"cue"`
	Description string  `json:"description"`
	Confidence  float64 `json:"confidence,omitempty"`
	SourceRunID string  `json:"source_run_id,omitempty"`
	DecayDays   int     `json:"decay_days,omitempty"`
}

type memoryQuirkPutResponse struct {
	ID int64 `json:"id"`
}

func (a *App) configureMemory(register opRegistrar) error {
	ops := map[string]serve.Handler{
		"jarvis.memory.query": handler(func(ctx context.Context, p memory.QueryOptions) (memory.ContextResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.ContextResult{}, err
			}
			return store.QueryContext(ctx, p)
		}),
		"jarvis.memory.runs": handler(func(ctx context.Context, p memory.RunFilter) (memory.RunListResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.RunListResult{}, err
			}
			return store.ListRuns(ctx, p)
		}),
		"jarvis.memory.selectors": handler(func(ctx context.Context, p memory.SelectorFilter) (struct {
			Selectors []memory.SelectorStat `json:"selectors"`
		}, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return struct {
					Selectors []memory.SelectorStat `json:"selectors"`
				}{}, err
			}
			list, err := store.ListSelectors(ctx, p)
			return struct {
				Selectors []memory.SelectorStat `json:"selectors"`
			}{list}, err
		}),
		"jarvis.memory.quirk.put": handler(func(ctx context.Context, p memoryQuirkPutRequest) (memoryQuirkPutResponse, error) {
			if strings.TrimSpace(p.Application) == "" || strings.TrimSpace(p.Tenant) == "" {
				return memoryQuirkPutResponse{}, errors.New("application and tenant are required")
			}
			store, err := a.MemoryStore()
			if err != nil {
				return memoryQuirkPutResponse{}, err
			}
			clean, guard := a.memoryCleaner(computer.PrivacyPolicy{})
			rec := memory.QuirkRecord{
				Application: clean(p.Application),
				Tenant:      clean(p.Tenant),
				Kind:        p.Kind,
				Cue:         clean(p.Cue),
				Description: clean(p.Description),
				Confidence:  p.Confidence,
				SourceRunID: clean(p.SourceRunID),
			}
			if rec.Kind == "" {
				rec.Kind = "manual"
			}
			if p.DecayDays > 0 {
				rec.DecayAt = time.Now().UTC().Add(time.Duration(p.DecayDays) * 24 * time.Hour)
			}
			id, err := store.UpsertQuirk(ctx, rec, guard)
			return memoryQuirkPutResponse{ID: id}, err
		}),
		"jarvis.memory.purge": handler(func(ctx context.Context, p memory.PurgeOptions) (memory.PurgeResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.PurgeResult{}, err
			}
			return store.Purge(ctx, p)
		}),
		"jarvis.memory.export-lessons": handler(func(ctx context.Context, p memory.ExportOptions) (memory.ExportResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.ExportResult{}, err
			}
			return store.ExportLessonsMarkdown(ctx, a.cfg.Root, p)
		}),
	}
	for name, h := range ops {
		if err := register(name, h); err != nil {
			return err
		}
	}
	return nil
}
