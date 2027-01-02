package app

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Jarvis/internal/codegen"
	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func handler[P, R any](fn func(context.Context, P) (R, error)) serve.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, *serve.Error) {
		var p P
		if len(raw) == 0 {
			raw = json.RawMessage(`{}`)
		}
		if err := workflow.DecodeStrict(raw, &p); err != nil {
			return nil, &serve.Error{Code: serve.ErrBadRequest, Message: err.Error()}
		}
		v, err := fn(ctx, p)
		if err != nil {
			return nil, &serve.Error{Code: "E_JARVIS", Message: err.Error()}
		}
		return v, nil
	}
}

type empty struct{}
type runID struct {
	RunID string `json:"run_id"`
}
type pathRequest struct {
	Path string `json:"path"`
}
type compileRequest struct {
	Source   string `json:"source"`
	Register bool   `json:"register"`
}
type compileResponse struct {
	Digest     string              `json:"digest"`
	Capability workflow.Capability `json:"capability"`
	Source     string              `json:"source,omitempty"`
	Path       string              `json:"path,omitempty"`
}
type promoteRequest struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// Promotion records one catalog promotion event in .local/promotions/<id>.json.
type Promotion struct {
	ID         string `json:"id"`
	Revision   string `json:"revision"`
	SHA256     string `json:"sha256"`
	PromotedAt string `json:"promoted_at"`
	// PromotedBy is "agent" for a yolo-mode promotion; empty for a person.
	PromotedBy string `json:"promoted_by,omitempty"`
	// ApproverKeyID and TokenSHA256 are populated for promotions verified
	// against a signed human approval token.
	ApproverKeyID string `json:"approver_key_id,omitempty"`
	TokenSHA256   string `json:"token_sha256,omitempty"`
}

type keySetResult struct {
	Configured bool   `json:"configured"`
	Provider   string `json:"provider,omitempty"`
}

type opRegistrar func(name string, h serve.Handler) error

// agentModule is App's operations as an agent transport may reach them.
type agentModule struct {
	app  *App
	mode AgentMode
}

func (m agentModule) Configure(r *serve.Router) error {
	// Manvi applies no agent gate to its own operations, and an agent has no use
	// for them here. The serve.* ones concern only the caller's own connection.
	for name := range r.Metadata() {
		if name == serve.OpHello || strings.HasPrefix(name, "serve.") || strings.HasPrefix(name, "jarvis.") {
			continue
		}
		if err := r.Replace(name, func(_ context.Context, raw json.RawMessage) (any, *serve.Error) {
			return nil, m.app.AdmitAgentLive(name, raw, m.mode)
		}); err != nil {
			return err
		}
	}
	return m.app.configureWith(func(name string, h serve.Handler) error {
		return r.Register(name, func(ctx context.Context, raw json.RawMessage) (any, *serve.Error) {
			if err := m.app.AdmitAgentLive(name, raw, m.mode); err != nil {
				return nil, err
			}
			if err := m.app.admitSessionCaller(name, raw); err != nil {
				return nil, err
			}
			ctx = withAgentCaller(ctx)
			if m.mode == AgentModeYolo {
				if err := m.app.admitRunDecision(name, raw); err != nil {
					return nil, err
				}
				ctx = withOperator(ctx, OperatorAgent)
			}
			return h(ctx, raw)
		})
	})
}

// AgentModule returns a serve.Module that exposes every jarvis.* operation
// gated by AdmitAgentLive under mode, which the host fixes: a client cannot
// raise it over the wire. In yolo mode what the client starts or promotes is
// recorded as the agent's, whoever operates the rest of this App. Manvi's own
// built-ins on the same server are refused, except hello and the serve.*
// operations with which a client manages its connection.
func (a *App) AgentModule(mode AgentMode) serve.Module {
	return agentModule{app: a, mode: mode}
}

func (a *App) Configure(r *serve.Router) error {
	return a.configureWith(r.Register)
}

func (a *App) configureWith(register opRegistrar) error {
	ops := map[string]serve.Handler{
		"jarvis.budget.get": handler(func(ctx context.Context, _ empty) (CampaignBudget, error) {
			return a.CampaignBudget(ctx)
		}),
		"jarvis.catalog.list": handler(func(_ context.Context, _ empty) (struct {
			Entries []catalog.Entry `json:"entries"`
		}, error) {
			v, err := a.Catalog().List()
			return struct {
				Entries []catalog.Entry `json:"entries"`
			}{v}, err
		}),
		"jarvis.capability.read": handler(func(_ context.Context, p pathRequest) (compileResponse, error) {
			v, err := a.Compile(p.Path)
			if err != nil {
				return compileResponse{}, err
			}
			return compileResponse{Digest: v.Digest(), Capability: v.Capability(), Source: string(v.Bytes()), Path: a.resolve(p.Path)}, nil
		}),
		"jarvis.capability.compile": handler(func(_ context.Context, p compileRequest) (compileResponse, error) {
			v, err := workflow.Compile([]byte(p.Source))
			if err != nil {
				return compileResponse{}, err
			}
			out := compileResponse{Digest: v.Digest(), Capability: v.Capability()}
			if p.Register {
				e, err := a.Catalog().Put(v)
				if err != nil {
					return out, err
				}
				out.Path = e.Path
			}
			return out, nil
		}),
		"jarvis.catalog.promote": handler(func(ctx context.Context, p promoteRequest) (empty, error) {
			entry, err := a.FindCatalogEntry(p.ID, p.Revision)
			if err != nil {
				return empty{}, err
			}
			_, err = a.recordPromotion(ctx, entry, a.requestOperator(ctx), "", "")
			return empty{}, err
		}),
		"jarvis.catalog.history": handler(func(_ context.Context, p struct {
			ID string `json:"id"`
		}) (struct {
			History []Promotion `json:"history"`
		}, error) {
			h, err := a.history(p.ID)
			return struct {
				History []Promotion `json:"history"`
			}{h}, err
		}),
		"jarvis.run.start": handler(func(ctx context.Context, p StartRequest) (runID, error) {
			id, err := a.StartWithOperator(p, a.requestOperator(ctx))
			return runID{id}, err
		}),
		"jarvis.run.list":      handler(func(_ context.Context, _ empty) (RunList, error) { return a.ListRuns(), nil }),
		"jarvis.anchor.create": asyncHandler(a, "jarvis.anchor.create", 15*time.Second, a.CreateAnchor),
		"jarvis.run.assist": handler(func(_ context.Context, p struct {
			RunID    string `json:"run_id"`
			Provider string `json:"provider,omitempty"`
			Model    string `json:"model,omitempty"`
			BaseURL  string `json:"base_url,omitempty"`
		}) (struct {
			Admitted bool `json:"admitted"`
		}, error) {
			err := a.AssistWithOptions(p.RunID, AssistOptions{Provider: p.Provider, Model: p.Model, BaseURL: p.BaseURL})
			return struct {
				Admitted bool `json:"admitted"`
			}{err == nil}, err
		}),
		"jarvis.run.assist.cancel": handler(func(_ context.Context, p runID) (struct {
			Canceled bool `json:"canceled"`
		}, error) {
			err := a.CancelAssist(p.RunID)
			return struct {
				Canceled bool `json:"canceled"`
			}{err == nil}, err
		}),
		"jarvis.run.get": handler(func(_ context.Context, p RunQuery) (RunView, error) {
			return a.QueryRun(p)
		}),
		"jarvis.run.control": handler(func(ctx context.Context, p struct {
			RunID   string           `json:"run_id"`
			Control computer.Control `json:"control"`
		}) (empty, error) {
			return empty{}, a.Control(ctx, p.RunID, p.Control)
		}),
		"jarvis.intervention.list": handler(func(_ context.Context, p runID) (struct {
			Interventions []computer.InterventionRequest `json:"interventions"`
		}, error) {
			list, err := a.ListInterventions(p.RunID)
			return struct {
				Interventions []computer.InterventionRequest `json:"interventions"`
			}{list}, err
		}),
		"jarvis.run.takeover": handler(func(ctx context.Context, p runID) (empty, error) {
			return empty{}, a.Takeover(ctx, p.RunID)
		}),
		"jarvis.run.handback": handler(func(ctx context.Context, p runID) (empty, error) {
			return empty{}, a.Handback(ctx, p.RunID)
		}),
		"jarvis.run.act": handler(func(ctx context.Context, p struct {
			RunID string `json:"run_id"`
			Spec  string `json:"spec"`
		}) (empty, error) {
			return empty{}, a.ActHuman(ctx, p.RunID, p.Spec)
		}),
		"jarvis.doctor": asyncHandler(a, "jarvis.doctor", doctorBudget, func(ctx context.Context, _ empty) (Diagnostic, error) {
			d := a.Doctor(ctx)
			if err := ctx.Err(); err != nil {
				return d, err
			}
			return d, nil
		}),
		"jarvis.job.get": handler(func(_ context.Context, p struct {
			ID string `json:"id"`
		}) (JobView, error) {
			return a.jobs.get(p.ID)
		}),
		"jarvis.job.cancel": handler(func(_ context.Context, p struct {
			ID string `json:"id"`
		}) (JobView, error) {
			return a.jobs.cancel(p.ID)
		}),
		"jarvis.key.set": handler(func(_ context.Context, p struct {
			Provider string `json:"provider,omitempty"`
			// Endpoint binds the key to one host other than the vendor's own.
			Endpoint string `json:"endpoint,omitempty"`
			Key      string `json:"key"`
		}) (keySetResult, error) {
			provider, model, err := llmrouter.ParseProvider(p.Provider)
			if err != nil {
				return keySetResult{}, err
			}
			if model != "" {
				return keySetResult{}, errors.New("a key belongs to a provider, not to one model")
			}
			result := keySetResult{Configured: true, Provider: provider}
			if provider == "" {
				provider = ProviderGemini
			}
			// SetKey resolves the key it stored, so one that could not be sealed
			// (credentials.ErrLockedMemory) is refused now rather than reported
			// unavailable by the next discovery or assist run.
			if _, err := llmrouter.SetKey(a.credentials, provider, p.Endpoint, p.Key); err != nil {
				return keySetResult{}, fmt.Errorf("%s credential was not configured: %w", llmrouter.Label(provider), err)
			}
			a.rejectedKeys.clear()
			return result, nil
		}),
		"jarvis.evidence.verify": asyncHandler(a, "jarvis.evidence.verify", 15*time.Second, func(ctx context.Context, p runID) (evidence.Report, error) {
			e, err := a.entry(p.RunID)
			if err != nil {
				return evidence.Report{}, err
			}
			e.mu.Lock()
			expected, lock, finished := e.expected, e.lock, e.view.Finished
			e.mu.Unlock()
			if !finished {
				return evidence.Report{}, errors.New("run is still active")
			}
			return evidence.VerifyAgainstHeldOutLock(ctx, expected, lock)
		}),
		"jarvis.codegen": handler(func(_ context.Context, p struct {
			CapabilityPath string `json:"capability_path"`
			PackageName    string `json:"package_name"`
		}) (struct {
			Source string `json:"source"`
		}, error) {
			v, err := a.Compile(p.CapabilityPath)
			if err != nil {
				return struct {
					Source string `json:"source"`
				}{}, err
			}
			if p.PackageName != "" && p.PackageName != "capability" {
				return struct {
					Source string `json:"source"`
				}{}, errors.New("generated package name is capability")
			}
			b, err := codegen.Go(v)
			return struct {
				Source string `json:"source"`
			}{string(b)}, err
		}),
		"jarvis.frame.get": asyncHandler(a, "jarvis.frame.get", 15*time.Second, func(ctx context.Context, p struct {
			RunID         string `json:"run_id"`
			ObservationID string `json:"observation_id"`
		}) (struct {
			Observation computer.Observation `json:"observation"`
		}, error) {
			o, err := a.frame(ctx, p.RunID, p.ObservationID)
			return struct {
				Observation computer.Observation `json:"observation"`
			}{o}, err
		}),
		"jarvis.evidence.export": asyncHandler(a, "jarvis.evidence.export", 30*time.Second, func(ctx context.Context, p struct {
			RunID       string `json:"run_id"`
			Destination string `json:"destination"`
		}) (struct {
			Path string `json:"path"`
		}, error) {
			path, err := a.export(ctx, p.RunID, p.Destination)
			return struct {
				Path string `json:"path"`
			}{path}, err
		}),
		"jarvis.trace.load": handler(func(_ context.Context, p pathRequest) (json.RawMessage, error) {
			b, err := readBounded(a.resolve(p.Path), 16<<20)
			if err == nil && !json.Valid(b) {
				err = errors.New("invalid trace JSON")
			}
			return json.RawMessage(b), err
		}),
		"jarvis.trace.replay": handler(func(_ context.Context, p struct {
			Path           string                    `json:"path"`
			CapabilityPath string                    `json:"capability_path"`
			Inputs         map[string]workflow.Value `json:"inputs"`
		}) (struct {
			State          workflow.State       `json:"state"`
			Initial        *workflow.State      `json:"initial,omitempty"`
			Steps          []offline.ReplayStep `json:"steps,omitempty"`
			StepsTruncated bool                 `json:"steps_truncated,omitempty"`
		}, error) {
			type replayResponse struct {
				State          workflow.State       `json:"state"`
				Initial        *workflow.State      `json:"initial,omitempty"`
				Steps          []offline.ReplayStep `json:"steps,omitempty"`
				StepsTruncated bool                 `json:"steps_truncated,omitempty"`
			}
			raw, err := readBounded(a.resolve(p.Path), 16<<20)
			if err != nil {
				return replayResponse{}, err
			}
			program, err := a.Compile(p.CapabilityPath)
			if err != nil {
				return replayResponse{}, err
			}
			res, err := offline.ReplaySteps(program.Bytes(), raw, p.Inputs)
			if err != nil {
				return replayResponse{State: res.State}, err
			}
			steps, truncated, err := offline.BoundSteps(res.Steps, offline.MaxReplayStepsBytes)
			if err != nil {
				return replayResponse{}, err
			}
			initial := res.Initial
			return replayResponse{
				State:          res.State,
				Initial:        &initial,
				Steps:          steps,
				StepsTruncated: truncated,
			}, nil
		}),
	}
	for name, h := range ops {
		if err := register(name, h); err != nil {
			return err
		}
	}
	if err := a.configureInputs(register); err != nil {
		return err
	}
	return errors.Join(
		a.configureMemory(register),
		a.configureTaskRouter(register),
		a.configureDecide(register),
		a.configureDiscovery(register),
		a.configureVoice(register),
		a.configureSession(register),
	)
}

// CatalogHistory returns the recorded promotion history for catalog ID.
func (a *App) CatalogHistory(id string) ([]Promotion, error) {
	return a.history(id)
}

func (a *App) history(id string) ([]Promotion, error) {
	if id == "" || strings.ContainsAny(id, "/\\") || id == ".." {
		return nil, errors.New("invalid catalog ID")
	}
	b, err := readBounded(filepath.Join(a.cfg.Root, ".local", "promotions", id+".json"), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return []Promotion{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Promotion
	err = json.Unmarshal(b, &out)
	return out, err
}
func validFramePrefix(prefix string) bool {
	if len(prefix) <= len("frame-") || !strings.HasPrefix(prefix, "frame-") {
		return false
	}
	if strings.ContainsAny(prefix, "/\\\x00") || strings.Contains(prefix, "..") {
		return false
	}
	return filepath.Base(prefix) == prefix
}

func readIndexedFrame(ctx context.Context, dir, prefix, observation string) (computer.Observation, bool, error) {
	if !validFramePrefix(prefix) {
		return computer.Observation{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return computer.Observation{}, false, err
	}
	raw, err := readBounded(filepath.Join(dir, prefix+".json"), 1<<20)
	if err != nil {
		return computer.Observation{}, false, nil
	}
	o, err := capture.Decode(raw)
	if err != nil {
		return computer.Observation{}, false, nil
	}
	if o.ID != observation {
		return computer.Observation{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return o, true, err
	}
	if o.Screenshot == nil {
		return o, true, nil // a surface without pixels has no image file
	}
	png, err := readBounded(filepath.Join(dir, prefix+".png"), 16<<20)
	if err != nil {
		return o, true, err
	}
	if err := ctx.Err(); err != nil {
		return o, true, err
	}
	return capture.WithPNG(o, png), true, nil
}

func (a *App) frame(ctx context.Context, id, observation string) (computer.Observation, error) {
	if err := ctx.Err(); err != nil {
		return computer.Observation{}, err
	}
	e, err := a.entry(id)
	if err != nil {
		return computer.Observation{}, err
	}
	if observation == "" {
		return computer.Observation{}, errFrameNotFound
	}
	e.mu.Lock()
	tiers := append([]*runEntry{e}, e.earlierTiers...)
	e.mu.Unlock()
	var missing error
	for _, tier := range tiers {
		o, err := tier.frame(ctx, observation)
		if !errors.Is(err, errFrameNotFound) && !errors.Is(err, fs.ErrNotExist) {
			return o, err
		}
		missing = cmp.Or(missing, err)
	}
	return computer.Observation{}, missing
}

var errFrameNotFound = errors.New("observation frame not found")

// frame reads one capture from the entry's own evidence directory.
func (e *runEntry) frame(ctx context.Context, observation string) (computer.Observation, error) {
	e.mu.Lock()
	dir := e.view.EvidenceDir
	prefix, indexed := e.frameIndex[observation]
	scanned := e.frameIndexScanned
	e.mu.Unlock()

	if indexed {
		o, ok, err := readIndexedFrame(ctx, dir, prefix, observation)
		if err != nil {
			return o, err
		}
		if ok {
			return o, nil
		}
	} else if scanned {
		return computer.Observation{}, errFrameNotFound
	}

	files, err := os.ReadDir(dir)
	if err != nil {
		return computer.Observation{}, err
	}
	found := make(map[string]string)
	var matched computer.Observation
	var matchedPrefix string
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return computer.Observation{}, err
		}
		name := f.Name()
		if !strings.HasPrefix(name, "frame-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := strings.TrimSuffix(name, ".json")
		if !validFramePrefix(p) {
			continue
		}
		raw, err := readBounded(filepath.Join(dir, name), 1<<20)
		if err != nil {
			continue
		}
		o, err := capture.Decode(raw)
		if err != nil || o.ID == "" {
			continue
		}
		if _, exists := found[o.ID]; !exists {
			found[o.ID] = p
			if o.ID == observation {
				matched = o
				matchedPrefix = p
			}
		}
	}

	e.mu.Lock()
	if e.view.EvidenceDir == dir { // else the next tier's index is there now
		if e.frameIndex == nil {
			e.frameIndex = make(map[string]string, len(found))
		}
		if indexed && e.frameIndex[observation] == prefix {
			if matchedPrefix != "" {
				e.frameIndex[observation] = matchedPrefix
			} else {
				delete(e.frameIndex, observation)
			}
		}
		for obsID, p := range found {
			if _, exists := e.frameIndex[obsID]; !exists {
				e.frameIndex[obsID] = p
			}
		}
		e.frameIndexScanned = true
	}
	e.mu.Unlock()

	if matchedPrefix == "" {
		return computer.Observation{}, errFrameNotFound
	}
	if err := ctx.Err(); err != nil {
		return matched, err
	}
	if matched.Screenshot == nil {
		return matched, nil
	}
	png, err := readBounded(filepath.Join(dir, matchedPrefix+".png"), 16<<20)
	if err != nil {
		return matched, err
	}
	if err := ctx.Err(); err != nil {
		return matched, err
	}
	return capture.WithPNG(matched, png), nil
}
func (a *App) Export(id, destination string) (string, error) { return a.export(a.ctx, id, destination) }
func (a *App) ExportContext(ctx context.Context, id, destination string) (string, error) {
	if ctx == nil {
		ctx = a.ctx
	}
	return a.export(ctx, id, destination)
}
func (a *App) export(ctx context.Context, id, destination string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	e, err := a.entry(id)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	dir, finished := e.view.EvidenceDir, e.view.Finished
	e.mu.Unlock()
	if !finished {
		return "", errors.New("finish the run before exporting")
	}
	destination = a.resolve(destination)
	if !strings.HasSuffix(destination, ".zip") {
		return "", errors.New("export destination must end in .zip")
	}
	f, err := os.CreateTemp(filepath.Dir(destination), ".jarvis-export-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	z := zip.NewWriter(f)
	files, err := os.ReadDir(dir)
	if err != nil {
		f.Close()
		return "", err
	}
	var total int64
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			z.Close()
			f.Close()
			return "", err
		}
		if file.IsDir() {
			continue
		}
		info, err := file.Info()
		if err != nil {
			z.Close()
			f.Close()
			return "", err
		}
		if !info.Mode().IsRegular() {
			z.Close()
			f.Close()
			return "", errors.New("nonregular evidence export source")
		}
		total += info.Size()
		if total > 300<<20 {
			z.Close()
			f.Close()
			return "", errors.New("export exceeds300 MiB")
		}
		in, err := os.Open(filepath.Join(dir, file.Name()))
		if err != nil {
			z.Close()
			f.Close()
			return "", err
		}
		out, err := z.Create(file.Name())
		if err == nil {
			_, err = io.Copy(out, contextReader{ctx: ctx, reader: io.LimitReader(in, info.Size()+1)})
		}
		closeErr := in.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			z.Close()
			f.Close()
			return "", fmt.Errorf("export artifact: %w", err)
		}
	}
	if err = z.Close(); err != nil {
		f.Close()
		return "", err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Link(f.Name(), destination); err != nil {
		return "", err
	}
	return destination, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
