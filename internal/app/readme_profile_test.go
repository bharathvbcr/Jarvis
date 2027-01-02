package app

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestReadmeModelProfileIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../docs/discovery.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "```json\n{\n  \"planner\"")
	if !ok {
		t.Fatal("docs/discovery.md has no model profile example")
	}
	body, _, _ := strings.Cut(rest, "```")
	var profile ModelProfile
	if err := json.Unmarshal([]byte("{\n  \"planner\""+body), &profile); err != nil {
		t.Fatal(err)
	}
	got, err := profile.NormalizeAndValidate()
	if err != nil {
		t.Fatal(err)
	}
	if b := got.Decider.EffectiveBackends(); len(b) != 2 || b[1].Provider != "gemini" {
		t.Fatalf("decider = %+v", b)
	}
}
