package local

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/decide"
)

const (
	// BackendName is the canonical name reported by the local decide.Backend.
	BackendName = "local"

	// OptionSafe and OptionRisky are the closed Rule-7 risk answers.
	OptionSafe  = "safe"
	OptionRisky = "risky"
)

// Backend is an offline, zero-latency decide.Backend backed by the embedded
// multilingual UI risk classifier.
//
// Rule 7 invariant: Backend never returns a value outside the caller's option
// list and only answers risk slots whose options include both "safe" and "risky".
type Backend struct {
	classifier *Classifier
}

var _ decide.Backend = (*Backend)(nil)

// New returns a local decide.Backend using the default compile-time embedded ruleset.
func New() *Backend {
	return &Backend{classifier: Default()}
}

// NewWithClassifier returns a local decide.Backend wrapping a specific Classifier.
func NewWithClassifier(c *Classifier) *Backend {
	if c == nil {
		c = Default()
	}
	return &Backend{classifier: c}
}

// Name returns "local".
func (b *Backend) Name() string { return BackendName }

// Serves reports true only for risk classification tasks so non-risk questions
// (such as step_done, needs_replan, or route_target) are skipped cleanly.
func (b *Backend) Serves(task string) bool {
	return task == "risk" || strings.HasSuffix(task, ".risk")
}

// Decide evaluates each risk slot offline in linear time.
func (b *Backend) Decide(_ context.Context, q decide.Question) (decide.Answer, error) {
	control, dialog, app := extractQuestionTarget(q)
	res := b.classifier.Classify(control, dialog, app)
	choice := OptionSafe
	if res.Risky {
		choice = OptionRisky
	}
	slots := make(map[string]decide.SlotReading, len(q.Slots))
	for _, s := range q.Slots {
		if !slices.Contains(s.Options, OptionSafe) || !slices.Contains(s.Options, OptionRisky) {
			slots[s.Name] = decide.SlotReading{
				Reading: decide.Refused,
				Detail:  "unsupported_options",
			}
			continue
		}
		slots[s.Name] = decide.SlotReading{
			Reading: decide.Answered,
			Value:   choice,
			Detail:  res.Reason,
		}
	}
	return decide.Answer{
		Backend: BackendName,
		Slots:   slots,
	}, nil
}

func extractQuestionTarget(q decide.Question) (control, dialog, app string) {
	if q.Facts != nil {
		control = strings.TrimSpace(q.Facts["target"])
		dialog = strings.TrimSpace(q.Facts["dialog"])
		app = strings.TrimSpace(q.Facts["app"])
		if app == "" {
			app = strings.TrimSpace(q.Facts["window"])
		}
	}
	if app == "" && len(q.Context) > 0 {
		var ctxObj struct {
			Window string `json:"window"`
		}
		if json.Unmarshal(q.Context, &ctxObj) == nil {
			app = strings.TrimSpace(ctxObj.Window)
		}
	}
	if control == "" {
		control = extractQuotedTarget(q.Prompt)
	}
	if control == "" {
		control = strings.TrimSpace(q.Prompt)
	}
	return control, dialog, app
}

// extractQuotedTarget extracts the first Go-quoted string literal (e.g.
// `Is this planned press of "Delete" risky...`) from a prompt when structured
// Facts["target"] is absent.
func extractQuotedTarget(prompt string) string {
	start := strings.IndexByte(prompt, '"')
	if start < 0 {
		return ""
	}
	var b strings.Builder
	escaped := false
	for i := start + 1; i < len(prompt); i++ {
		ch := prompt[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			return b.String()
		}
		b.WriteByte(ch)
	}
	return ""
}
