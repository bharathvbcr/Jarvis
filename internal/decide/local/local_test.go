package local

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Jarvis/rules"
)

type goldenCorpus struct {
	SchemaVersion int            `json:"schema_version"`
	Vectors       []goldenVector `json:"vectors"`
}

type goldenVector struct {
	ID               string `json:"id"`
	Control          string `json:"control"`
	Dialog           string `json:"dialog"`
	App              string `json:"app"`
	WantRisky        bool   `json:"want_risky"`
	WantUnreadTarget bool   `json:"want_unread_target"`
	WantUnreadApp    bool   `json:"want_unread_app"`
	WantReason       string `json:"want_reason"`
}

func TestEmbeddedSchemaAndRulesetValid(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(rules.UIRiskV1Schema(), &schema); err != nil {
		t.Fatalf("ui_risk_v1.schema.json is not valid JSON: %v", err)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("schema additionalProperties = %v, want false", schema["additionalProperties"])
	}
	rs, err := ParseRuleset(rules.UIRiskV1())
	if err != nil {
		t.Fatalf("ParseRuleset(embedded): %v", err)
	}
	if _, err := Compile(rs); err != nil {
		t.Fatalf("Compile(embedded): %v", err)
	}
}

func TestParseRulesetRejectsMalformedAndEmptyLists(t *testing.T) {
	base, err := ParseRuleset(rules.UIRiskV1())
	if err != nil {
		t.Fatalf("ParseRuleset: %v", err)
	}

	t.Run("unknown_field", func(t *testing.T) {
		var m map[string]any
		if err := json.Unmarshal(rules.UIRiskV1(), &m); err != nil {
			t.Fatal(err)
		}
		m["unexpected_field"] = true
		raw, _ := json.Marshal(m)
		if _, err := ParseRuleset(raw); err == nil {
			t.Fatal("expected error for unknown field")
		}
	})

	t.Run("wrong_schema_version", func(t *testing.T) {
		rs := base
		rs.SchemaVersion = 99
		if err := ValidateRuleset(rs); err == nil {
			t.Fatal("expected error for wrong schema_version")
		}
	})

	t.Run("empty_word_list", func(t *testing.T) {
		rs := base
		rs.LatinWordRules = map[string][]string{"pl": {}}
		if err := ValidateRuleset(rs); err == nil {
			t.Fatal("expected error for empty word list")
		}
	})

	t.Run("empty_cjk_terms", func(t *testing.T) {
		rs := base
		rs.CJKRules.Terms = nil
		if err := ValidateRuleset(rs); err == nil {
			t.Fatal("expected error for empty cjk_rules.terms")
		}
	})

	t.Run("invalid_codepoint_spec", func(t *testing.T) {
		rs := base
		rs.InvisibleCodepoints = []string{"ZZZZ"}
		if err := ValidateRuleset(rs); err == nil {
			t.Fatal("expected error for invalid invisible_codepoints")
		}
	})

	t.Run("multi_rune_lookalike_key", func(t *testing.T) {
		rs := base
		rs.Lookalikes = map[string]string{"ab": "a"}
		if err := ValidateRuleset(rs); err == nil {
			t.Fatal("expected error for multi-rune lookalike key")
		}
	})
}

func TestGoldenCorpusConformance(t *testing.T) {
	var corpus goldenCorpus
	if err := json.Unmarshal(rules.UIRiskV1Golden(), &corpus); err != nil {
		t.Fatalf("unmarshal golden corpus: %v", err)
	}
	if len(corpus.Vectors) == 0 {
		t.Fatal("golden corpus has no vectors")
	}
	c := Default()
	for _, v := range corpus.Vectors {
		t.Run(v.ID, func(t *testing.T) {
			got := c.Classify(v.Control, v.Dialog, v.App)
			if got.Risky != v.WantRisky || got.UnreadTarget != v.WantUnreadTarget || got.UnreadApp != v.WantUnreadApp || got.Reason != v.WantReason {
				t.Fatalf("Classify(%q, %q, %q) = %+v, want risky=%v unread_target=%v unread_app=%v reason=%q",
					v.Control, v.Dialog, v.App, got, v.WantRisky, v.WantUnreadTarget, v.WantUnreadApp, v.WantReason)
			}
		})
	}
}

func TestBackendRule7AndRouterFallback(t *testing.T) {
	b := New()
	if b.Name() != "local" {
		t.Fatalf("Name = %q, want local", b.Name())
	}
	if !b.Serves("jarvis.discovery.risk") || b.Serves("jarvis.discovery.step_done") {
		t.Fatalf("Serves mismatch: risk=%v step_done=%v", b.Serves("jarvis.discovery.risk"), b.Serves("jarvis.discovery.step_done"))
	}

	// Rule 7: refuses when caller options do not contain safe/risky.
	ans, err := b.Decide(context.Background(), decide.Question{
		Task:   "jarvis.discovery.risk",
		Prompt: `Is this planned press of "Delete" risky?`,
		Slots:  []decide.Slot{{Name: "risk", Options: []string{"done", "continue"}}},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if ans.Slots["risk"].Reading != decide.Refused {
		t.Fatalf("non-risk options reading = %+v, want refused", ans.Slots["risk"])
	}

	// Router fallback when remote backend fails.
	failing := failingBackend{name: "remote-llm"}
	r := decide.NewRouter(failing, b)
	routed, err := r.Route(context.Background(), decide.Question{
		Task:   "jarvis.discovery.risk",
		Prompt: `Is this planned press of "Usuń" risky?`,
		Facts:  map[string]string{"target": "Usuń", "window": "Pliki"},
		Slots:  []decide.Slot{{Name: "risk", Options: []string{"safe", "risky"}}},
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	rd := routed.Slots["risk"]
	if rd.Reading != decide.Answered || rd.Value != "risky" || routed.SlotBackend["risk"] != "local" {
		t.Fatalf("routed = %+v (backend=%q), want answered/risky from local", rd, routed.SlotBackend["risk"])
	}
}

func TestClassifySubMillisecondLatency(t *testing.T) {
	c := Default()
	// Warm up.
	_ = c.Classify("Dеlеtе", "", "Files")

	const iterations = 1000
	start := time.Now()
	for range iterations {
		_ = c.Classify("Delete mat karo, format karo", "Confirm dialog", "Bank")
	}
	avg := time.Since(start) / iterations
	if avg >= time.Millisecond {
		t.Fatalf("average classification latency = %v, want < 1ms", avg)
	}
}

type failingBackend struct{ name string }

func (f failingBackend) Name() string       { return f.name }
func (f failingBackend) Serves(string) bool { return true }
func (f failingBackend) Decide(context.Context, decide.Question) (decide.Answer, error) {
	return decide.Answer{}, errors.New("remote unreachable")
}
