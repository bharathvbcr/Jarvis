package capture

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestPixelHelpersNeverChangeASharedObservation(t *testing.T) {
	want := base64.StdEncoding.EncodeToString([]byte("pixels"))
	shared := computer.Observation{ID: "o", Screenshot: &computer.Screenshot{MIMEType: "image/png", Base64: want, Width: 3, Height: 4}}

	bare := WithoutPixels(shared)
	if bare.Screenshot.Base64 != "" || bare.Screenshot.Width != 3 || bare.Screenshot.Height != 4 {
		t.Fatalf("WithoutPixels = %+v", bare.Screenshot)
	}
	other := WithPNG(shared, []byte("other"))
	if got, err := PNG(other); err != nil || string(got) != "other" || other.Screenshot.Width != 3 {
		t.Fatalf("WithPNG = %q, %v", got, err)
	}
	if shared.Screenshot.Base64 != want {
		t.Fatal("a copy changed the shared screenshot")
	}
}

func TestPixelHelpersAcceptASurfaceWithoutAScreenshot(t *testing.T) {
	o := computer.Observation{Surface: computer.DOMFrameSurface("https://a.example", "f", "Page")}
	if got := WithoutPixels(o); got.Screenshot != nil {
		t.Fatal("WithoutPixels invented a screenshot")
	}
	if got, err := PNG(o); err != nil || got != nil {
		t.Fatalf("PNG = %q, %v", got, err)
	}
	if got, err := PNG(WithPNG(o, []byte("x"))); err != nil || string(got) != "x" {
		t.Fatalf("WithPNG = %q, %v", got, err)
	}
}

func TestDecodeReadsBothEvidenceShapes(t *testing.T) {
	window := computer.Window{PID: 7, ID: 9, Title: "Bank", ProcessIdentity: "bank", Bounds: computer.Bounds{Width: 10, Height: 20}, Foreground: true, Scale: 2}
	want := computer.Observation{ID: "o", Complete: true, Surface: computer.OSWindowSurface(window), Nodes: []computer.Node{{ID: "root", Handle: computer.OSPathHandle()}, {ID: "n", Role: "button", Handle: computer.OSPathHandle(0, 1)}}}

	legacy := `{"observation_id":"o","complete":true,"window":{"pid":7,"window_id":9,"title":"Bank","process_identity":"bank","bounds":{"x":0,"y":0,"width":10,"height":20},"foreground":true,"scale":2},"nodes":[{"id":"root"},{"id":"n","role":"button","native_path":[0,1]}],"screenshot":{"mime_type":"image/png","base64":"","width":1,"height":1}}`
	got, err := Decode([]byte(legacy))
	if err != nil || got.Screenshot == nil {
		t.Fatalf("legacy: %+v, %v", got, err)
	}
	got.Screenshot = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy\n got %+v\nwant %+v", got, want)
	}

	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err = Decode(raw)
	if err != nil || !got.Surface.SameIdentity(want.Surface) || !got.Nodes[1].Handle.Equal(want.Nodes[1].Handle) {
		t.Fatalf("tagged: %+v, %v", got, err)
	}
	if _, err := Decode([]byte(`{"observation_id":`)); err == nil {
		t.Fatal("a cut-off frame decoded")
	}
	if got, err := Decode([]byte(`{"observation_id":"o"}`)); err != nil || got.Surface.ValidIdentity() {
		t.Fatalf("an observation that names no surface got one: %+v, %v", got.Surface, err)
	}
}

func TestScopeBindsThePolicyToItsOwnCopyOfTheSurface(t *testing.T) {
	// A hand-built session may name only the window.
	s := computer.Session{Window: computer.Window{PID: 7, ID: 9, Scale: 1}}
	p := Scope(computer.PrivacyPolicy{Watched: []string{"secret"}}, s)
	if p.PID != 7 || p.WindowID != 9 || p.Surface == nil || !p.Surface.ValidIdentity() || len(p.Watched) != 1 {
		t.Fatalf("Scope = %+v", p)
	}
	surface := computer.OSWindowSurface(s.Window)
	p = ScopeSurface(p, surface)
	*surface.Scale = 3
	if *p.Surface.Scale != 1 {
		t.Fatal("the policy shares the caller's surface")
	}
}

func TestIsUnchangedFromRequiresFlagAndMatchingDeltaObservationID(t *testing.T) {
	obs := computer.Observation{ID: "obs-2", Unchanged: true, DeltaFromObservationID: "obs-1"}
	if !IsUnchangedFrom(obs, "obs-1") {
		t.Fatal("expected IsUnchangedFrom to match obs-1")
	}
	if IsUnchangedFrom(obs, "obs-other") {
		t.Fatal("expected mismatching priorObservationID to return false")
	}
	if IsUnchangedFrom(obs, "") {
		t.Fatal("expected empty priorObservationID to return false")
	}
	changed := obs
	changed.Unchanged = false
	if IsUnchangedFrom(changed, "obs-1") {
		t.Fatal("expected Unchanged=false to return false")
	}
}
