package app

import (
	"errors"
	"fmt"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
)

func TestGussetStatus(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, "ok"},
		{gussetcheck.ErrNotLinked, "not_linked"},
		{fmt.Errorf("wrapped: %w", gussetcheck.ErrNotLinked), "not_linked"},
		{errors.New("poisoned"), "failed: poisoned"},
	} {
		if got := gussetStatus(c.err); got != c.want {
			t.Errorf("gussetStatus(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestDiagnosticReady(t *testing.T) {
	allPresent := map[string]bool{"broker": true, "bank": true, "verifier": true}
	for _, tc := range []struct {
		name string
		diag Diagnostic
		want bool
	}{
		{
			name: "ready with ok gusset and gemini configured",
			diag: Diagnostic{Binaries: allPresent, Gusset: "ok", GeminiConfigured: true},
			want: true,
		},
		{
			name: "ready with not_linked gusset and gemini unconfigured",
			diag: Diagnostic{Binaries: allPresent, Gusset: "not_linked", GeminiConfigured: false},
			want: true,
		},
		{
			name: "not ready when a binary is missing",
			diag: Diagnostic{Binaries: map[string]bool{"broker": true, "bank": false, "verifier": true}, Gusset: "ok"},
			want: false,
		},
		{
			name: "not ready when gusset failed",
			diag: Diagnostic{Binaries: allPresent, Gusset: "failed: selftest panic"},
			want: false,
		},
		{
			name: "not ready when error is non-empty",
			diag: Diagnostic{Binaries: allPresent, Gusset: "ok", Error: "broker probe failed"},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.diag.Ready(); got != tc.want {
				t.Fatalf("Ready() = %v, want %v (diag=%+v)", got, tc.want, tc.diag)
			}
		})
	}
}
