package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func TestTenantBindingsCannotWidenBusinessPolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyPolicyFixture(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../profiles/north.json")
	if err != nil {
		t.Fatal(err)
	}
	var p Profile
	if err = json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	p.ReadOnlyTargets = append(p.ReadOnlyTargets, computer.Selector{Role: "button", Name: "Confirm creation"})
	raw, err = json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "north.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err = a.profile("north"); err == nil {
		t.Fatal("binding widened account-changing authorization")
	}
}

func TestBothProfilesBindCanonicalCapability(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	program, err := a.Compile("examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"north", "south"} {
		binding, err := a.profile(tenant)
		if err != nil {
			t.Fatal(err)
		}
		if err = validateBankProgram(program, binding.Profile, binding.Policy); err != nil {
			t.Fatal(err)
		}
	}
}

func copyPolicyFixture(root string) error {
	if err := os.MkdirAll(filepath.Join(root, "policies"), 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile("../../policies/jarvis-bank.json")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "policies", "jarvis-bank.json"), raw, 0600)
}

func TestChangeEffectValueEntryEnforcesEditableFieldsAllowlist(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const wantErr = "binding permits value entry only in reviewed editable fields"

	cases := []struct {
		name       string
		stepKind   string
		strategies []map[string]string
		wantFail   bool
	}{
		{
			name:     "set_value_non_editable_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "type_text_non_editable_change",
			stepKind: "type_text",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "set_value_multi_rung_mixed_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Member ID"},
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "set_value_editable_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Member ID"},
			},
			wantFail: false,
		},
	}

	tmpDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capDoc := map[string]any{
				"schema_version": 1,
				"id":             "bank.test-" + tc.name,
				"revision":       "1",
				"application":    BankApplication,
				"description":    "Test editable field enforcement on change-effect value entry.",
				"parameters": []map[string]any{
					{"name": "member_id", "type": "string", "sensitive": true},
				},
				"targets": map[string]any{
					"entry": map[string]any{
						"strategies": tc.strategies,
						"rationale":  "Target field under test",
						"stability":  "semantic",
					},
				},
				"outputs": []any{},
				"outcomes": []map[string]any{
					{"id": "success", "kind": "success", "description": "Done", "outputs": []string{}},
				},
				"steps": []map[string]any{
					{
						"id":     "s1",
						"kind":   tc.stepKind,
						"target": "entry",
						"effect": "change",
						"input":  map[string]any{"source": "input", "key": "member_id"},
						"next":   "ok",
					},
					{"id": "ok", "kind": "conclude", "outcome": "success"},
				},
				"limits": map[string]any{
					"max_actions":          10,
					"active_seconds":       60,
					"observation_attempts": 1,
					"intervention_seconds": 60,
				},
			}
			raw, err := json.Marshal(capDoc)
			if err != nil {
				t.Fatal(err)
			}
			capPath := filepath.Join(tmpDir, tc.name+".json")
			if err = os.WriteFile(capPath, raw, 0600); err != nil {
				t.Fatal(err)
			}

			for _, tenant := range []string{"north", "south"} {
				_, _, err := a.CompileForTenant(capPath, tenant)
				if tc.wantFail {
					if err == nil {
						t.Fatalf("tenant %s: expected error %q, got nil", tenant, wantErr)
					}
					if !strings.Contains(err.Error(), wantErr) {
						t.Fatalf("tenant %s: error = %q, want substring %q", tenant, err.Error(), wantErr)
					}
				} else if err != nil {
					t.Fatalf("tenant %s: unexpected error: %v", tenant, err)
				}
			}
		})
	}
}

func TestExampleCapabilitiesCompileForBothTenants(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	for _, capPath := range []string{"examples/balance.json", "examples/create-subaccount.json"} {
		for _, tenant := range []string{"north", "south"} {
			if _, _, err := a.CompileForTenant(capPath, tenant); err != nil {
				t.Fatalf("CompileForTenant(%q, %q) failed: %v", capPath, tenant, err)
			}
		}
	}
}
