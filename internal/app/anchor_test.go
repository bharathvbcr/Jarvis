package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestAnchorUsesTrustedCurrentFrameAndRejectsPrivateOrStaleRequests(t *testing.T) {
	s, policy, state, o := reconciliationFixture(t)
	o.Window.Scale = 1
	img := image.NewRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x * y), A: 255})
		}
	}
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, img); err != nil {
		t.Fatal(err)
	}
	o.Screenshot.Base64 = base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	state.Phase = workflow.Paused
	e := &runEntry{session: s, privacy: policy, view: RunView{RunID: "run", State: state, Observation: &o}}
	a.runs["run"] = e
	req := AnchorRequest{RunID: "run", ObservationID: "after", Epoch: 1, Crop: workflow.PixelRect{X: 60, Y: 40, Width: 8, Height: 8}, Search: workflow.PixelRect{X: 60, Y: 40, Width: 16, Height: 16}, Click: workflow.PixelPoint{X: 4, Y: 4}}
	created, err := a.CreateAnchor(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err = created.Visual.Validate(); err != nil {
		t.Fatal(err)
	}
	if created.Visual.FrameWidth != 100 || created.Visual.WindowWidth != 100 || len(created.Visual.SHA256) != 64 {
		t.Fatal("template lost trusted capture geometry or identity")
	}
	for _, kind := range []string{"wrong_run", "old_observation", "old_epoch", "finished", "private_crop", "private_search", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			r := req
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch kind {
			case "wrong_run":
				r.RunID = "other"
			case "old_observation":
				r.ObservationID = "before"
			case "old_epoch":
				r.Epoch = 2
			case "finished":
				e.view.Finished = true
				defer func() { e.view.Finished = false }()
			case "private_crop":
				r.Crop = workflow.PixelRect{X: 10, Y: 10, Width: 8, Height: 8}
				r.Search = r.Crop
			case "private_search":
				r.Search = workflow.PixelRect{Width: 100, Height: 80}
			case "cancelled":
				cancel()
			}
			if _, err := a.CreateAnchor(ctx, r); err == nil {
				t.Fatal("unsafe anchor admitted")
			}
		})
	}
}

func TestPreviewAnchorValidatesWithoutMutatingAndReportsRejections(t *testing.T) {
	s, policy, state, o := reconciliationFixture(t)
	o.Window.Scale = 1
	img := image.NewRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			// Top-right 20x20 patch is uniform solid color for uniform-template testing;
			// rest has rich gradient.
			if x >= 80 && y < 20 {
				img.SetRGBA(x, y, color.RGBA{R: 42, G: 42, B: 42, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x * y), A: 255})
			}
		}
	}
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, img); err != nil {
		t.Fatal(err)
	}
	o.Screenshot.Base64 = base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	state.Phase = workflow.Paused
	e := &runEntry{session: s, privacy: policy, view: RunView{RunID: "run", State: state, Observation: &o}}
	a.runs["run"] = e
	baseReq := AnchorRequest{
		RunID:         "run",
		ObservationID: "after",
		Epoch:         1,
		Crop:          workflow.PixelRect{X: 60, Y: 40, Width: 16, Height: 16},
		Search:        workflow.PixelRect{X: 50, Y: 30, Width: 40, Height: 40},
		Click:         workflow.PixelPoint{X: 8, Y: 8},
	}

	preview, err := a.PreviewAnchor(context.Background(), baseReq)
	if err != nil {
		t.Fatalf("valid preview returned error: %v", err)
	}
	if !preview.Valid || preview.Reason != "" || preview.Width != 16 || preview.Height != 16 || len(preview.SHA256) != 64 {
		t.Fatalf("unexpected valid preview response: %+v", preview)
	}
	// Verify catalog remains untouched (no mutation).
	entries, err := a.Catalog().List()
	if err != nil || len(entries) != 0 {
		t.Fatalf("preview mutated catalog: entries=%d err=%v", len(entries), err)
	}

	// Validation rejections return Valid: false with a descriptive reason rather than failing the RPC.
	for _, tc := range []struct {
		name string
		edit func(*AnchorRequest)
	}{
		{
			name: "sensitive_overlap",
			edit: func(r *AnchorRequest) {
				r.Crop = workflow.PixelRect{X: 10, Y: 10, Width: 8, Height: 8}
				r.Search = r.Crop
				r.Click = workflow.PixelPoint{X: 4, Y: 4}
			},
		},
		{
			name: "uniform_template",
			edit: func(r *AnchorRequest) {
				r.Crop = workflow.PixelRect{X: 82, Y: 2, Width: 12, Height: 12}
				r.Search = workflow.PixelRect{X: 80, Y: 0, Width: 20, Height: 20}
				r.Click = workflow.PixelPoint{X: 6, Y: 6}
			},
		},
		{
			name: "crop_outside_search",
			edit: func(r *AnchorRequest) {
				r.Search = workflow.PixelRect{X: 60, Y: 40, Width: 8, Height: 8}
			},
		},
		{
			name: "oversized_crop",
			edit: func(r *AnchorRequest) {
				r.Crop = workflow.PixelRect{X: 0, Y: 0, Width: 200, Height: 16}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := baseReq
			tc.edit(&r)
			resp, err := a.PreviewAnchor(context.Background(), r)
			if err != nil {
				t.Fatalf("expected structured validation rejection, got error: %v", err)
			}
			if resp.Valid || resp.Reason == "" {
				t.Fatalf("expected Valid=false with reason, got %+v", resp)
			}
		})
	}

	// Stale bindings and cancelled contexts must return an error.
	for _, kind := range []string{"wrong_run", "old_observation", "old_epoch", "finished", "cancelled"} {
		t.Run("stale_"+kind, func(t *testing.T) {
			r := baseReq
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch kind {
			case "wrong_run":
				r.RunID = "other"
			case "old_observation":
				r.ObservationID = "before"
			case "old_epoch":
				r.Epoch = 2
			case "finished":
				e.view.Finished = true
				defer func() { e.view.Finished = false }()
			case "cancelled":
				cancel()
			}
			if _, err := a.PreviewAnchor(ctx, r); err == nil {
				t.Fatalf("expected error for stale/cancelled preview (%s)", kind)
			}
		})
	}

	// Verify agent gate classifies jarvis.anchor.preview as process-scoped and async.
	if got := a.AdmitAgent("jarvis.anchor.preview", nil, false, AgentModeDefault); got == nil || got.Code != ErrProcessScoped {
		t.Fatalf("expected ErrProcessScoped for jarvis.anchor.preview, got %+v", got)
	}
	if !AgentAsync("jarvis.anchor.preview") {
		t.Fatal("expected jarvis.anchor.preview to be async")
	}
}
