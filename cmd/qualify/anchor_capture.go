package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// anchorCaptureRecord records the host-captured visual anchor emitted for a
// visual-click qualification run.
type anchorCaptureRecord struct {
	CapabilityPath string              `json:"capability_path"`
	Target         string              `json:"target"`
	Tenant         string              `json:"tenant"`
	SHA256         string              `json:"sha256"`
	Width          uint32              `json:"width"`
	Height         uint32              `json:"height"`
	FrameWidth     uint32              `json:"frame_width"`
	FrameHeight    uint32              `json:"frame_height"`
	WindowWidth    float64             `json:"window_width"`
	WindowHeight   float64             `json:"window_height"`
	Scale          float64             `json:"scale"`
	Search         workflow.PixelRect  `json:"search"`
	Click          workflow.PixelPoint `json:"click"`
	CapturedAt     string              `json:"captured_at"`
}

type anchorCaptureHost interface {
	Root() string
	Start(app.StartRequest) (string, error)
	Get(string) (app.RunView, error)
	Control(context.Context, string, computer.Control) error
	Wait(context.Context, string) (app.RunView, error)
	CreateAnchor(context.Context, app.AnchorRequest) (app.AnchorResponse, error)
}

// buildAnchorRegions locates the unique enabled button named targetName in obs
// and maps its logical bounds to pixel crop, bounded search, and click center
// coordinates within the screenshot frame.
func buildAnchorRegions(obs computer.Observation, targetName string) (crop, paddedSearch workflow.PixelRect, click workflow.PixelPoint, err error) {
	if obs.Screenshot == nil || obs.Screenshot.Width == 0 || obs.Screenshot.Height == 0 {
		return workflow.PixelRect{}, workflow.PixelRect{}, workflow.PixelPoint{}, errors.New("anchor capture requires a non-empty screenshot")
	}
	winBounds, okBounds := obs.Surface.EffectiveBounds()
	if !okBounds || winBounds.Width <= 0 || winBounds.Height <= 0 {
		return workflow.PixelRect{}, workflow.PixelRect{}, workflow.PixelPoint{}, errors.New("anchor capture requires valid surface bounds")
	}
	var matched *computer.Node
	for i := range obs.Nodes {
		n := &obs.Nodes[i]
		if n.Role == "button" && n.Name == targetName {
			if matched != nil {
				return workflow.PixelRect{}, workflow.PixelRect{}, workflow.PixelPoint{}, fmt.Errorf("ambiguous %q buttons in observation", targetName)
			}
			matched = n
		}
	}
	if matched == nil || matched.Bounds == nil || matched.Bounds.Width <= 0 || matched.Bounds.Height <= 0 {
		return workflow.PixelRect{}, workflow.PixelRect{}, workflow.PixelPoint{}, fmt.Errorf("button %q with valid bounds not found in observation", targetName)
	}
	fw := int(obs.Screenshot.Width)
	fh := int(obs.Screenshot.Height)
	sx := float64(fw) / winBounds.Width
	sy := float64(fh) / winBounds.Height

	x0 := int(math.Floor((matched.Bounds.X - winBounds.X) * sx))
	y0 := int(math.Floor((matched.Bounds.Y - winBounds.Y) * sy))
	x1 := int(math.Ceil((matched.Bounds.X + matched.Bounds.Width - winBounds.X) * sx))
	y1 := int(math.Ceil((matched.Bounds.Y + matched.Bounds.Height - winBounds.Y) * sy))

	x0 = max(0, min(x0, fw-1))
	y0 = max(0, min(y0, fh-1))
	x1 = max(x0+1, min(x1, fw))
	y1 = max(y0+1, min(y1, fh))

	crop = workflow.PixelRect{
		X:      uint32(x0),
		Y:      uint32(y0),
		Width:  uint32(x1 - x0),
		Height: uint32(y1 - y0),
	}
	const pad = 24
	sx0 := max(0, x0-pad)
	sy0 := max(0, y0-pad)
	sx1 := min(fw, x1+pad)
	sy1 := min(fh, y1+pad)
	paddedSearch = workflow.PixelRect{
		X:      uint32(sx0),
		Y:      uint32(sy0),
		Width:  uint32(sx1 - sx0),
		Height: uint32(sy1 - sy0),
	}
	click = workflow.PixelPoint{
		X: crop.Width / 2,
		Y: crop.Height / 2,
	}
	return crop, paddedSearch, click, nil
}

// writeVisualClickCapabilityWithAnchor loads baseCapPath (examples/visual-click.json),
// replaces the confirm target's visual anchor with visual, writes the result
// atomically to outPath, and verifies requireCapturedAnchorAt(outPath) admits it.
func writeVisualClickCapabilityWithAnchor(baseCapPath, outPath string, visual workflow.VisualAnchor) error {
	if visual.SHA256 == "" || visual.SHA256 == placeholderAnchorSHA256 {
		return errors.New("captured visual anchor has empty or placeholder sha256")
	}
	raw, err := os.ReadFile(baseCapPath)
	if err != nil {
		return fmt.Errorf("read base visual-click capability: %w", err)
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return fmt.Errorf("compile base visual-click capability: %w", err)
	}
	capDef := program.Capability()
	confirm, ok := capDef.Targets["confirm"]
	if !ok {
		return errors.New("base visual-click capability missing confirm target")
	}
	confirm.Strategies = []workflow.Selector{{Visual: &visual}}
	capDef.Targets["confirm"] = confirm

	updated, err := json.MarshalIndent(capDef, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal host visual-click capability: %w", err)
	}
	updated = append(updated, '\n')
	if _, err := workflow.Compile(updated); err != nil {
		return fmt.Errorf("compile updated host visual-click capability: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return fmt.Errorf("create host anchor directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".visual-click-host-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(updated); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, outPath); err != nil {
		return err
	}
	return requireCapturedAnchorAt(outPath)
}

// captureHostVisualAnchor launches a read-only run of examples/create-subaccount.json
// up to the review screen (awaiting_approval on Confirm creation), captures a
// genuine protected visual anchor for the Confirm creation button without ever
// approving or mutating bank state, cancels the run cleanly, and writes a
// host-scoped visual-click capability JSON to outPath.
func captureHostVisualAnchor(ctx context.Context, host anchorCaptureHost, tenant, baseCapPath, outPath string, timeout time.Duration) (anchorCaptureRecord, error) {
	if tenant == "" {
		tenant = "north"
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if baseCapPath == "" {
		baseCapPath = filepath.Join(host.Root(), "examples", "visual-click.json")
	}
	if outPath == "" {
		outPath = filepath.Join(host.Root(), ".local", "qualify", "visual-click-host.json")
	}
	runID, err := host.Start(app.StartRequest{
		CapabilityPath: "examples/create-subaccount.json",
		ContractPath:   "scenarios/subaccount.contract.json",
		Tenant:         tenant,
		Inputs: map[string]workflow.Value{
			"member_id":       {Type: "string", Text: "M-1001"},
			"subaccount_name": {Type: "string", Text: "Qualification"},
		},
		Fault: "none",
	})
	if err != nil {
		return anchorCaptureRecord{}, fmt.Errorf("start anchor-capture navigation: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var view app.RunView
	for {
		view, err = host.Get(runID)
		if err != nil {
			return anchorCaptureRecord{}, fmt.Errorf("poll anchor-capture run: %w", err)
		}
		if view.Finished {
			return anchorCaptureRecord{}, fmt.Errorf("anchor-capture navigation finished before reaching Confirm creation review screen (phase=%s err=%s)", view.State.Phase, view.Error)
		}
		if view.State.Phase == workflow.AwaitingApproval && view.Observation != nil && view.Observation.Screenshot != nil {
			break
		}
		select {
		case <-runCtx.Done():
			_, _ = cancelTrial(host, runID, view, runCtx.Err())
			return anchorCaptureRecord{}, fmt.Errorf("timed out waiting for Confirm creation review screen: %w", runCtx.Err())
		case <-ticker.C:
		}
	}

	crop, paddedSearch, click, err := buildAnchorRegions(*view.Observation, "Confirm creation")
	if err != nil {
		_, _ = cancelTrial(host, runID, view, err)
		return anchorCaptureRecord{}, err
	}

	// Try a bounded padded search region first; if the padded box touches a
	// protected/sensitive field, fall back to the exact button crop.
	anchorResp, anchorErr := host.CreateAnchor(runCtx, app.AnchorRequest{
		RunID:         runID,
		ObservationID: view.Observation.ID,
		Epoch:         view.State.Epoch,
		Crop:          crop,
		Search:        paddedSearch,
		Click:         click,
	})
	if anchorErr != nil {
		anchorResp, anchorErr = host.CreateAnchor(runCtx, app.AnchorRequest{
			RunID:         runID,
			ObservationID: view.Observation.ID,
			Epoch:         view.State.Epoch,
			Crop:          crop,
			Search:        crop,
			Click:         click,
		})
	}
	// Always cancel the read-only navigation without approving any mutation.
	_, cancelErr := cancelTrial(host, runID, view, nil)
	if anchorErr != nil {
		return anchorCaptureRecord{}, fmt.Errorf("create visual anchor for Confirm creation: %w", errors.Join(anchorErr, cancelErr))
	}
	if err := writeVisualClickCapabilityWithAnchor(baseCapPath, outPath, anchorResp.Visual); err != nil {
		return anchorCaptureRecord{}, err
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		absOut = outPath
	}
	return anchorCaptureRecord{
		CapabilityPath: absOut,
		Target:         "confirm",
		Tenant:         tenant,
		SHA256:         anchorResp.Visual.SHA256,
		Width:          anchorResp.Visual.Width,
		Height:         anchorResp.Visual.Height,
		FrameWidth:     anchorResp.Visual.FrameWidth,
		FrameHeight:    anchorResp.Visual.FrameHeight,
		WindowWidth:    anchorResp.Visual.WindowWidth,
		WindowHeight:   anchorResp.Visual.WindowHeight,
		Scale:          anchorResp.Visual.Scale,
		Search:         anchorResp.Visual.Search,
		Click:          anchorResp.Visual.Click,
		CapturedAt:     time.Now().UTC().Format(time.RFC3339),
	}, nil
}
