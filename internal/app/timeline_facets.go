package app

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// FilterFacetOption pairs a canonical filter value with its operator-facing
// plain label. Every field is an exported value type so ownedCopy detaches it
// cleanly with no hidden references.
type FilterFacetOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// TimelineFacets lists the available filter values and plain labels for a run's
// timeline records.
type TimelineFacets struct {
	Kinds  []FilterFacetOption `json:"kinds,omitempty"`
	Stages []FilterFacetOption `json:"stages,omitempty"`
	Actors []FilterFacetOption `json:"actors,omitempty"`
}

// recordKindLabel translates a timeline record kind token into its canonical
// plain-language operator label.
func recordKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "":
		return "Record"
	case "observation":
		return "Observation"
	case "event":
		return "Event"
	case "control_refused":
		return "Control refused"
	case "action":
		return "Action"
	case "receipt":
		return "Receipt"
	case "intervention":
		return "Intervention"
	case "human_action":
		return "Human action"
	case "recovery":
		return "Recovery"
	default:
		return humanizeToken(kind)
	}
}

// recordStageLabel translates a timeline record stage token into its canonical
// plain-language operator label.
func recordStageLabel(stage string) string {
	switch strings.TrimSpace(stage) {
	case "":
		return ""
	case "observe", "before":
		return "Before"
	case "observe_after", "after":
		return "After"
	case "action", "dispatch":
		return "Action"
	case "discovery_capture":
		return "Discovery capture"
	case "outcome_reconciliation":
		return "Reconciliation"
	case "human_capture":
		return "Human capture"
	default:
		return humanizeToken(stage)
	}
}

// actorLabel translates a timeline record actor token into its canonical
// plain-language operator label. An empty actor represents the system itself.
func actorLabel(actor string) string {
	switch strings.TrimSpace(actor) {
	case "":
		return "System"
	case "automation":
		return "Automation"
	case "human":
		return "Human"
	case "coordinator":
		return "Coordinator"
	case "discovery":
		return "Discovery"
	case "model_recovery":
		return "Assisted recovery"
	case "agent":
		return "Agent"
	default:
		return humanizeToken(actor)
	}
}

// humanizeToken converts a snake_case or kebab-case identifier into
// sentence-cased plain language, matching workbench present::humanize_token.
func humanizeToken(token string) string {
	cleaned := strings.NewReplacer("_", " ", "-", " ").Replace(token)
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func canonicalKindValue(kind string) string {
	trimmed := strings.TrimSpace(kind)
	if trimmed == "" {
		return "record"
	}
	return trimmed
}

func canonicalStageValue(stage string) string {
	switch strings.TrimSpace(stage) {
	case "":
		return ""
	case "observe", "before":
		return "before"
	case "observe_after", "after":
		return "after"
	case "action", "dispatch":
		return "action"
	default:
		return strings.TrimSpace(stage)
	}
}

func canonicalActorValue(actor string) string {
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return "system"
	}
	return trimmed
}

// tokenOrLabelMatches reports whether needle (already lowercased) matches
// either the raw backend token or its canonical plain label.
func tokenOrLabelMatches(raw, label, needle string) bool {
	return strings.Contains(strings.ToLower(raw), needle) ||
		strings.Contains(strings.ToLower(label), needle)
}

func buildTimelineFacets(records []computer.Record) *TimelineFacets {
	if len(records) == 0 {
		return nil
	}
	kinds := make(map[string]FilterFacetOption)
	stages := make(map[string]FilterFacetOption)
	actors := make(map[string]FilterFacetOption)
	for _, rec := range records {
		kindVal := canonicalKindValue(rec.Kind)
		kindKey := strings.ToLower(kindVal)
		if _, exists := kinds[kindKey]; !exists {
			kinds[kindKey] = FilterFacetOption{
				Value: kindVal,
				Label: recordKindLabel(rec.Kind),
			}
		}

		if stageVal := canonicalStageValue(rec.Stage); stageVal != "" {
			stageKey := strings.ToLower(stageVal)
			if _, exists := stages[stageKey]; !exists {
				stages[stageKey] = FilterFacetOption{
					Value: stageVal,
					Label: recordStageLabel(rec.Stage),
				}
			}
		}

		actorVal := canonicalActorValue(rec.Actor)
		actorKey := strings.ToLower(actorVal)
		if _, exists := actors[actorKey]; !exists {
			actors[actorKey] = FilterFacetOption{
				Value: actorVal,
				Label: actorLabel(rec.Actor),
			}
		}
	}
	return &TimelineFacets{
		Kinds:  sortedFacetOptions(kinds),
		Stages: sortedFacetOptions(stages),
		Actors: sortedFacetOptions(actors),
	}
}

func sortedFacetOptions(options map[string]FilterFacetOption) []FilterFacetOption {
	if len(options) == 0 {
		return nil
	}
	out := make([]FilterFacetOption, 0, len(options))
	for _, opt := range options {
		out = append(out, opt)
	}
	slices.SortFunc(out, func(a, b FilterFacetOption) int {
		if c := cmp.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return out
}
