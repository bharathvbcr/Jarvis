// Package capture holds what every reader of a computer.Observation needs
// to get right: its screenshot is optional and shared by copies, and evidence
// written before tagged surfaces has another shape.
package capture

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// OCRTextSource is Node.Source for text recognized locally from masked pixels.
// Recognized OCR nodes are excluded from accessibility element fingerprints.
const OCRTextSource = "ocr_text"

// Observer is the minimal observation surface shared by computer.Client and
// test doubles.
type Observer interface {
	Observe(context.Context, computer.Session) (computer.Observation, error)
}

// SemanticObserver is implemented by brokers (including computer.Client) that
// support explicit semantic-only observation without capturing pixels.
type SemanticObserver interface {
	ObserveMode(context.Context, computer.Session, computer.ObservationMode) (computer.Observation, error)
}

// ObserveSemantic requests a semantic-only observation when the observer
// supports ObserveMode, falling back to Observe for stubs that do not.
func ObserveSemantic(ctx context.Context, observer Observer, s computer.Session) (computer.Observation, error) {
	if sem, ok := observer.(SemanticObserver); ok {
		return sem.ObserveMode(ctx, s, computer.ObservationModeSemantic)
	}
	return observer.Observe(ctx, s)
}

// AccessibilityNodes returns only accessibility elements from nodes, excluding
// locally recognized OCR text nodes (Source == "ocr_text").
func AccessibilityNodes(nodes []computer.Node) []computer.Node {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]computer.Node, 0, len(nodes))
	for _, n := range nodes {
		if n.Source == OCRTextSource {
			continue
		}
		out = append(out, n)
	}
	return out
}

// IsUnchangedDelta reports whether the broker marked o as unchanged relative to
// an earlier observation.
func IsUnchangedDelta(o computer.Observation) bool {
	return o.Unchanged && o.DeltaFromObservationID != ""
}

// HasPreEncodePasswordMasking reports whether a broker probe payload explicitly
// advertises pre-encode password masking before PNG encoding.
func HasPreEncodePasswordMasking(probe json.RawMessage) bool {
	return computer.HasPreEncodePasswordMasking(probe)
}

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
