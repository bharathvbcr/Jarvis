package app

import (
	"context"
	"errors"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type AnchorRequest struct {
	RunID         string              `json:"run_id"`
	ObservationID string              `json:"observation_id"`
	Epoch         uint64              `json:"epoch"`
	Crop          workflow.PixelRect  `json:"crop"`
	Search        workflow.PixelRect  `json:"search"`
	Click         workflow.PixelPoint `json:"click"`
}
type AnchorResponse struct {
	Visual workflow.VisualAnchor `json:"visual"`
}
type AnchorPreviewResponse struct {
	Valid  bool   `json:"valid"`
	Reason string `json:"reason,omitempty"`
	Width  uint32 `json:"width,omitempty"`
	Height uint32 `json:"height,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

const maxConcurrentAnchorPreviews = 2

func anchorSnapshot(e *runEntry, req AnchorRequest) (computer.Observation, computer.PrivacyPolicy, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.view.Finished || e.view.RunID != req.RunID {
		return computer.Observation{}, computer.PrivacyPolicy{}, errors.New("anchor requires the current active run")
	}
	o := e.view.Observation
	epoch := e.session.Epoch
	if e.run != nil {
		o = e.run.Observation()
		epoch = e.run.Snapshot().Epoch
	}
	if o == nil || req.ObservationID == "" || req.Epoch == 0 || req.Epoch != epoch || o.Epoch != epoch || o.ID != req.ObservationID {
		return computer.Observation{}, computer.PrivacyPolicy{}, errors.New("anchor requires the current observation and control epoch")
	}
	return *o, e.privacy, nil
}
func (a *App) CreateAnchor(ctx context.Context, req AnchorRequest) (AnchorResponse, error) {
	if err := ctx.Err(); err != nil {
		return AnchorResponse{}, err
	}
	e, err := a.entry(req.RunID)
	if err != nil {
		return AnchorResponse{}, err
	}
	o, policy, err := anchorSnapshot(e, req)
	if err != nil {
		return AnchorResponse{}, err
	}
	visual, err := computer.CreateVisualAnchor(o, policy, req.Crop, req.Search, req.Click)
	if err != nil {
		return AnchorResponse{}, err
	}
	if err = ctx.Err(); err != nil {
		return AnchorResponse{}, err
	}
	if _, _, err = anchorSnapshot(e, req); err != nil {
		return AnchorResponse{}, err
	}
	return AnchorResponse{Visual: visual}, nil
}

// PreviewAnchor runs CreateVisualAnchor validation against the current active
// observation without mutating capability, catalog, or run state. Validation
// rejections are returned in AnchorPreviewResponse{Valid: false, Reason: ...}
// while stale run/observation/epoch bindings or cancelled contexts return an error.
func (a *App) PreviewAnchor(ctx context.Context, req AnchorRequest) (AnchorPreviewResponse, error) {
	if err := ctx.Err(); err != nil {
		return AnchorPreviewResponse{}, err
	}
	if a.previewSem != nil {
		select {
		case a.previewSem <- struct{}{}:
			defer func() { <-a.previewSem }()
		case <-ctx.Done():
			return AnchorPreviewResponse{}, ctx.Err()
		}
	}
	e, err := a.entry(req.RunID)
	if err != nil {
		return AnchorPreviewResponse{}, err
	}
	o, policy, err := anchorSnapshot(e, req)
	if err != nil {
		return AnchorPreviewResponse{}, err
	}
	visual, validationErr := computer.CreateVisualAnchor(o, policy, req.Crop, req.Search, req.Click)
	if err = ctx.Err(); err != nil {
		return AnchorPreviewResponse{}, err
	}
	if _, _, err = anchorSnapshot(e, req); err != nil {
		return AnchorPreviewResponse{}, err
	}
	if validationErr != nil {
		return AnchorPreviewResponse{Valid: false, Reason: validationErr.Error()}, nil
	}
	return AnchorPreviewResponse{
		Valid:  true,
		Width:  visual.Width,
		Height: visual.Height,
		SHA256: visual.SHA256,
	}, nil
}
