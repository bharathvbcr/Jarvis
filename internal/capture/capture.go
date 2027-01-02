// Package capture holds what every reader of a computer.Observation needs
// to get right: its screenshot is optional and shared by copies, and evidence
// written before tagged surfaces has another shape.
package capture

import (
	"encoding/base64"
	"encoding/json"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// WithoutPixels returns o without its image bytes. The screenshot's type and
// size stay. o is not changed: a copy of an Observation shares its Screenshot,
// so clearing the bytes through a copy would clear them for every reader.
func WithoutPixels(o computer.Observation) computer.Observation {
	if o.Screenshot != nil {
		shot := *o.Screenshot
		shot.Base64 = ""
		o.Screenshot = &shot
	}
	return o
}

// WithPNG returns o with image as its screenshot. o is not changed.
func WithPNG(o computer.Observation, image []byte) computer.Observation {
	shot := computer.Screenshot{MIMEType: "image/png"}
	if o.Screenshot != nil {
		shot = *o.Screenshot
	}
	shot.Base64 = base64.StdEncoding.EncodeToString(image)
	o.Screenshot = &shot
	return o
}

// PNG returns the image bytes of o, or nil when it carries none.
func PNG(o computer.Observation) ([]byte, error) {
	if o.Screenshot == nil || o.Screenshot.Base64 == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(o.Screenshot.Base64)
}

// IsUnchangedFrom reports whether o asserts that its window and pixels are
// unchanged relative to priorObservationID, so consumers can reuse prior pixels
// without re-decoding the screenshot.
func IsUnchangedFrom(o computer.Observation, priorObservationID string) bool {
	return o.Unchanged && priorObservationID != "" && o.DeltaFromObservationID == priorObservationID
}

// Decode reads an observation from recorded evidence. Evidence written before
// tagged surfaces names its window as "window" and a node's tree path as
// "native_path"; those become the os_window surface and os_path handles.
func Decode(raw []byte) (computer.Observation, error) {
	var o computer.Observation
	if err := json.Unmarshal(raw, &o); err != nil {
		return computer.Observation{}, err
	}
	if o.Surface.Kind != "" {
		return o, nil
	}
	var old struct {
		Window *computer.Window `json:"window"`
		Nodes  []struct {
			NativePath []uint32 `json:"native_path"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		return computer.Observation{}, err
	}
	if old.Window == nil {
		return o, nil
	}
	o.Surface = computer.OSWindowSurface(*old.Window)
	for i := range o.Nodes {
		if o.Nodes[i].Handle.Kind == "" {
			o.Nodes[i].Handle = computer.OSPathHandle(old.Nodes[i].NativePath...)
		}
	}
	return o, nil
}

// Scope binds policy to the surface session is attached to.
func Scope(policy computer.PrivacyPolicy, session computer.Session) computer.PrivacyPolicy {
	return ScopeSurface(policy, session.EffectiveSurface())
}

// ScopeSurface binds policy to surface. The policy keeps its own copy.
func ScopeSurface(policy computer.PrivacyPolicy, surface computer.Surface) computer.PrivacyPolicy {
	own := surface.Clone()
	policy.Surface = &own
	policy.PID, policy.WindowID = own.PID, own.WindowID
	return policy
}
