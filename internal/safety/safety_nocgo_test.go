//go:build !cgo || (!linux && !darwin)

package safety

import (
	"context"
	"errors"
	"testing"
)

func TestRuleCheckFailsClosedWhenNotLinked(t *testing.T) {
	if Linked() {
		t.Fatal("Linked() = true in nocgo build")
	}
	resp, err := RuleCheck(context.Background(), RuleCheckRequest{
		Platform: "linux",
		Command:  RuleCommand{Verb: "type", Text: "echo hello"},
	})
	if !errors.Is(err, ErrNotLinked) {
		t.Fatalf("RuleCheck err = %v, want ErrNotLinked", err)
	}
	if resp.Action != "deny" {
		t.Fatalf("RuleCheck action = %q, want deny (fail-closed)", resp.Action)
	}
}
