package app

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestAXElementFingerprintExcludesOCRTextNodes(t *testing.T) {
	submitID := "submit"
	baseNodes := []computer.Node{
		{ID: "root", Role: "window", Name: "Bank"},
		{ID: "btn-1", Role: "button", Name: "Submit", Identifier: &submitID},
	}
	withOCR := append(append([]computer.Node(nil), baseNodes...),
		computer.Node{ID: "ocr-1", Role: "static_text", Name: "Balance $1,250.00", Source: capture.OCRTextSource},
	)

	fpBase := AXElementFingerprint(baseNodes)
	fpOCR := AXElementFingerprint(withOCR)
	if fpBase != fpOCR {
		t.Fatalf("OCR nodes churned AXElementFingerprint: base=%q withOCR=%q", fpBase, fpOCR)
	}

	// Adding a real accessibility node must still change the fingerprint.
	withAX := append(append([]computer.Node(nil), baseNodes...),
		computer.Node{ID: "btn-2", Role: "button", Name: "Cancel"},
	)
	if fpAX := AXElementFingerprint(withAX); fpAX == fpBase {
		t.Fatalf("real accessibility node did not change AXElementFingerprint: %q", fpAX)
	}
}

func TestFormatDiscoveryObservationResultUnchangedDeltaAndOCRError(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: 40, G: 80, B: 120, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	// 1. Unchanged delta without Heartbeat skips PNG decode/attachment and reports delta_from + ocr_error.
	gate := newLumaFrameGate()
	obsUnchanged := computer.Observation{
		ID:                     "obs-2",
		Complete:               true,
		Unchanged:              true,
		DeltaFromObservationID: "obs-1",
		OCRError:               "tesseract unavailable",
		Surface:                computer.OSWindowSurface(computer.Window{Title: "Bank"}),
		Nodes:                  []computer.Node{{ID: "n1", Role: "button", Name: "OK"}},
		Screenshot:             &computer.Screenshot{MIMEType: "image/png", Base64: "not-valid-base64"},
	}
	res, diff := formatDiscoveryObservationResult(obsUnchanged, gate)
	if res.IsError {
		t.Fatalf("unexpected error on unchanged delta: %s", res.Text)
	}
	if len(res.Content) != 1 {
		t.Fatalf("expected text-only block on unchanged delta, got %d blocks: %+v", len(res.Content), res.Content)
	}
	tb, ok := res.Content[0].(llm.TextBlock)
	if !ok {
		t.Fatalf("expected TextBlock, got %T", res.Content[0])
	}
	if diff.Changed || gate.skipCount() != 1 {
		t.Fatalf("expected changed=false skipCount=1, got diff=%+v skips=%d", diff, gate.skipCount())
	}
	if !strings.Contains(tb.Text, "frame_status=unchanged") {
		t.Fatalf("expected frame_status=unchanged in summary, got %q", tb.Text)
	}
	if !strings.Contains(tb.Text, "delta_from=obs-1") {
		t.Fatalf("expected delta_from=obs-1 in summary, got %q", tb.Text)
	}
	if !strings.Contains(tb.Text, "ocr_error=tesseract unavailable") {
		t.Fatalf("expected ocr_error in summary, got %q", tb.Text)
	}

	// 2. Heartbeat overrides unchanged delta and attaches the PNG screenshot.
	obsHeartbeat := obsUnchanged
	obsHeartbeat.Heartbeat = true
	obsHeartbeat.Screenshot = &computer.Screenshot{MIMEType: "image/png", Base64: pngB64, Width: 4, Height: 4}
	resHB, _ := formatDiscoveryObservationResult(obsHeartbeat, gate)
	if resHB.IsError {
		t.Fatalf("unexpected error on heartbeat: %s", resHB.Text)
	}
	if len(resHB.Content) != 2 {
		t.Fatalf("expected text+image blocks on heartbeat, got %d blocks", len(resHB.Content))
	}
	if _, ok := resHB.Content[1].(llm.ImageBlock); !ok {
		t.Fatalf("expected ImageBlock on heartbeat, got %T", resHB.Content[1])
	}
}

func TestCapabilityHasVisualTargets(t *testing.T) {
	axOnly := map[string]workflow.Selector{
		"submit": {
			Role: "button",
			Name: "Submit",
		},
	}
	if capabilityHasVisualTargets(axOnly) {
		t.Fatal("expected AX-only targets to report capabilityHasVisualTargets=false")
	}

	visual := map[string]workflow.Selector{
		"canvas_btn": {
			Visual: &workflow.VisualAnchor{},
		},
	}
	if !capabilityHasVisualTargets(visual) {
		t.Fatal("expected targets with visual selector to report capabilityHasVisualTargets=true")
	}
}
