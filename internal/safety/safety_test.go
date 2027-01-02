package safety

import (
	"encoding/json"
	"testing"
)

func TestComponentOpcodeMatchesFNV1a(t *testing.T) {
	got := ComponentOpcode(ComponentNamespace)
	if got == 0 {
		t.Fatal("ComponentOpcode returned 0")
	}
	// Deterministic FNV-1a 32-bit hash of "jarvis.safety".
	const want uint32 = 0x11719f1c
	if got != want {
		t.Fatalf("ComponentOpcode(%q) = 0x%08x, want 0x%08x", ComponentNamespace, got, want)
	}
}

func TestByteArrayJSONRoundTrip(t *testing.T) {
	in := ByteArray{0, 1, 128, 255}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "[0,1,128,255]" {
		t.Fatalf("marshaled = %s, want [0,1,128,255]", raw)
	}
	var out ByteArray
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != len(in) {
		t.Fatalf("len(out) = %d, want %d", len(out), len(in))
	}
	for i := range in {
		if out[i] != in[i] {
			t.Fatalf("out[%d] = %d, want %d", i, out[i], in[i])
		}
	}
}

func TestSessionEnvelopeJSONRoundTrip(t *testing.T) {
	id := uint64(42)
	action := Action{
		Kind:        "key",
		Key:         "delete",
		Modifiers:   []string{"shift"},
		TextFocused: false,
	}
	raw, err := json.Marshal(requestEnvelope{
		Op:        "session_rule_check",
		SessionID: &id,
		Action:    &action,
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["op"] != "session_rule_check" {
		t.Fatalf("op = %v, want session_rule_check", decoded["op"])
	}
	if decoded["session_id"] != float64(42) {
		t.Fatalf("session_id = %v, want 42", decoded["session_id"])
	}

	var resp responseEnvelope
	if err := json.Unmarshal([]byte(`{"kind":"session_rule_check","decision":{"verdict":"confirm","rule":"destructive_chord","reason":"Cmd+Q"}}`), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Kind != "session_rule_check" || resp.Decision == nil || resp.Decision.Verdict != VerdictConfirm {
		t.Fatalf("unexpected decoded response: %+v", resp)
	}
}
