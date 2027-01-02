//go:build !windows

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func setupV2TestRoot(t *testing.T, allowedHosts, allowedBinaries, allowedDigests []string) (string, string) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"policies", "profiles", "scenarios", "capabilities", "work"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"north.json", "south.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "profiles", name))
		if err != nil {
			t.Fatalf("read profile %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(root, "profiles", name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The one criterion writeStubVerifier passes.
	contractRaw := []byte(`{"schema_version":1,"id":"balance","criteria":[{"id":"balance","fact":"ui.balance","required":true,"predicate":{"op":"exists"}}]}`)
	contractPath := filepath.Join(root, "scenarios", "balance.contract.json")
	if err := os.WriteFile(contractPath, contractRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	rawBasePolicy, err := os.ReadFile(filepath.Join("..", "..", "policies", "jarvis-bank.json"))
	if err != nil {
		t.Fatalf("read base policy: %v", err)
	}
	var policy PolicyDocument
	if err := json.Unmarshal(rawBasePolicy, &policy); err != nil {
		t.Fatalf("unmarshal base policy: %v", err)
	}
	policy.PermittedStepKinds = append(policy.PermittedStepKinds, "http_request", "exec_script")
	if len(allowedHosts)+len(allowedBinaries) > 0 {
		policy.SchemaVersion = 2
		policy.ScriptPolicy = &ScriptPolicy{AllowedHosts: allowedHosts, AllowedBinaries: allowedBinaries, AllowedScriptDigests: allowedDigests}
		if len(allowedBinaries) > 0 {
			policy.ScriptPolicy.AllowedRoots = []string{filepath.Join(root, "work")}
		}
	}
	rawPolicy, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "jarvis-bank.json"), rawPolicy, 0o600); err != nil {
		t.Fatal(err)
	}
	return root, contractPath
}

func v2Limits() map[string]any {
	return map[string]any{
		"max_actions":          16,
		"active_seconds":       60,
		"observation_attempts": 2,
		"intervention_seconds": 60,
	}
}

func successOutcomes(outputs ...string) []map[string]any {
	return []map[string]any{
		{"id": "success", "kind": "success", "description": "Succeeded", "outputs": outputs},
	}
}

func concludeOK() map[string]any {
	return map[string]any{"id": "ok", "kind": "conclude", "outcome": "success"}
}

func waitForRunFinished(t *testing.T, a *App, runID string, timeout time.Duration) RunView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		v, err := a.Get(runID)
		if err != nil {
			t.Fatalf("Get(%s): %v", runID, err)
		}
		if v.Finished {
			return v
		}
		time.Sleep(15 * time.Millisecond)
	}
	v, _ := a.Get(runID)
	t.Fatalf("run %s did not finish within %s (phase=%s err=%s)", runID, timeout, v.State.Phase, v.Error)
	return RunView{}
}

func TestV2PolicyAllowlistValidation(t *testing.T) {
	scriptPath := filepath.Join(t.TempDir(), "check.sh")
	scriptBody := []byte("#!/bin/sh\necho '{\"balance\":\"12345\"}'\n")
	if err := os.WriteFile(scriptPath, scriptBody, 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(scriptBody)
	digest := hex.EncodeToString(sum[:])

	root, _ := setupV2TestRoot(t, []string{"127.0.0.1"}, []string{"/bin/sh"}, []string{digest})
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	validCap := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.allowlist",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Allowlisted v2 capability",
		"parameters": []map[string]any{
			{"name": "member_id", "type": "string", "sensitive": true},
		},
		"outputs": []map[string]any{
			{"name": "balance", "type": "string", "description": "Balance string"},
		},
		"outcomes": successOutcomes("balance"),
		"steps": []map[string]any{
			{
				"id":          "fetch",
				"kind":        "http_request",
				"effect":      "read",
				"output":      "balance",
				"output_type": "string",
				"http": map[string]any{
					"method":         "GET",
					"url":            "http://127.0.0.1:8080/balance",
					"extract_path":   "balance",
					"timeout_millis": 5000,
				},
			},
			{
				"id":          "script",
				"kind":        "exec_script",
				"effect":      "read",
				"output":      "script_out",
				"output_type": "string",
				"script": map[string]any{
					"binary":         "/bin/sh",
					"args":           []map[string]any{{"source": "literal", "literal": map[string]any{"type": "string", "text": scriptPath}}},
					"sha256":         digest,
					"timeout_millis": 5000,
				},
			},
			concludeOK(),
		},
		"limits": v2Limits(),
	}
	validPath := filepath.Join(root, "capabilities", "valid.json")
	rawValid, _ := json.Marshal(validCap)
	if err := os.WriteFile(validPath, rawValid, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CompileForTenant(validPath, "north"); err != nil {
		t.Fatalf("expected valid v2 capability to pass policy validation, got: %v", err)
	}

	// Unallowlisted host must fail closed.
	badHostCap := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.badhost",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Bad host",
		"outputs":        []map[string]any{{"name": "balance", "type": "string", "description": "Balance"}},
		"outcomes":       successOutcomes("balance"),
		"steps": []map[string]any{
			{
				"id":          "fetch",
				"kind":        "http_request",
				"effect":      "read",
				"output":      "balance",
				"output_type": "string",
				"http": map[string]any{
					"method": "GET",
					"url":    "https://evil.example.com/balance",
				},
			},
			concludeOK(),
		},
		"limits": v2Limits(),
	}
	badHostPath := filepath.Join(root, "capabilities", "badhost.json")
	rawBadHost, _ := json.Marshal(badHostCap)
	if err := os.WriteFile(badHostPath, rawBadHost, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CompileForTenant(badHostPath, "north"); err == nil || !strings.Contains(err.Error(), "is outside allowed_") {
		t.Fatalf("expected unallowlisted host error, got: %v", err)
	}

	// Unallowlisted binary must fail closed.
	badBinCap := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.badbin",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Bad binary",
		"outputs":        []map[string]any{{"name": "out", "type": "string", "description": "Out"}},
		"outcomes":       successOutcomes("out"),
		"steps": []map[string]any{
			{
				"id":          "run",
				"kind":        "exec_script",
				"effect":      "read",
				"output":      "out",
				"output_type": "string",
				"script": map[string]any{
					"binary": "/usr/bin/python3",
					"args":   []map[string]any{{"source": "literal", "literal": map[string]any{"type": "string", "text": scriptPath}}},
					"sha256": digest,
				},
			},
			concludeOK(),
		},
		"limits": v2Limits(),
	}
	badBinPath := filepath.Join(root, "capabilities", "badbin.json")
	rawBadBin, _ := json.Marshal(badBinCap)
	if err := os.WriteFile(badBinPath, rawBadBin, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CompileForTenant(badBinPath, "north"); err == nil || !strings.Contains(err.Error(), "is outside allowed_") {
		t.Fatalf("expected unallowlisted binary error, got: %v", err)
	}

	// Unallowlisted script digest must fail closed.
	badDigestCap := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.baddigest",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Bad digest",
		"outputs":        []map[string]any{{"name": "out", "type": "string", "description": "Out"}},
		"outcomes":       successOutcomes("out"),
		"steps": []map[string]any{
			{
				"id":          "run",
				"kind":        "exec_script",
				"effect":      "read",
				"output":      "out",
				"output_type": "string",
				"script": map[string]any{
					"binary": "/bin/sh",
					"args":   []map[string]any{{"source": "literal", "literal": map[string]any{"type": "string", "text": scriptPath}}},
					"sha256": strings.Repeat("f", 64),
				},
			},
			concludeOK(),
		},
		"limits": v2Limits(),
	}
	badDigestPath := filepath.Join(root, "capabilities", "baddigest.json")
	rawBadDigest, _ := json.Marshal(badDigestCap)
	if err := os.WriteFile(badDigestPath, rawBadDigest, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.CompileForTenant(badDigestPath, "north"); err == nil || !strings.Contains(err.Error(), "is outside allowed_") {
		t.Fatalf("expected unallowlisted script digest error, got: %v", err)
	}
}

func TestV2ConcurrentHeadlessRunWhileDesktopLocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"balance":"425000"}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, contractPath := setupV2TestRoot(t, []string{u.Hostname()}, nil, nil)
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)

	a, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	// Hold the interactive desktop lock to prove headless runs execute concurrently.
	a.mu.Lock()
	a.active = "desktop-owner-1"
	a.mu.Unlock()
	t.Cleanup(func() {
		a.mu.Lock()
		a.active = ""
		a.mu.Unlock()
	})

	apiStep := map[string]any{
		"id":          "fetch_balance",
		"kind":        "http_request",
		"effect":      "read",
		"output":      "balance",
		"output_type": "string",
		"http": map[string]any{
			"method":         "GET",
			"url":            srv.URL + "/balance",
			"extract_path":   "balance",
			"timeout_millis": 5000,
		},
	}
	capDoc := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.balance",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Headless Balance Lookup",
		"parameters": []map[string]any{
			{"name": "member_id", "type": "string", "sensitive": true},
		},
		"outputs": []map[string]any{
			{"name": "balance", "type": "string", "description": "Verified balance"},
		},
		"outcomes": successOutcomes("balance"),
		"steps":    []map[string]any{apiStep, concludeOK()},
		"tiers": []map[string]any{
			{
				"name":  "api",
				"kind":  "off_desktop",
				"steps": []map[string]any{apiStep, concludeOK()},
			},
		},
		"limits": v2Limits(),
	}
	capPath := filepath.Join(root, "capabilities", "balance_v2.json")
	rawCap, _ := json.Marshal(capDoc)
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	const parallel = 3
	runIDs := make([]string, parallel)
	var wg sync.WaitGroup
	var startErrs [parallel]error
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id, err := a.Start(StartRequest{
				CapabilityPath: capPath,
				ContractPath:   contractPath,
				Tenant:         "north",
				Inputs:         map[string]workflow.Value{"member_id": {Type: "string", Text: fmt.Sprintf("M-%04d", 1000+idx)}},
			})
			runIDs[idx] = id
			startErrs[idx] = err
		}(i)
	}
	wg.Wait()

	for i, err := range startErrs {
		if err != nil {
			t.Fatalf("concurrent Start[%d] failed while desktop locked: %v", i, err)
		}
		v := waitForRunFinished(t, a, runIDs[i], 10*time.Second)
		if v.State.Phase != workflow.Concluded && v.State.Phase != workflow.Completed {
			t.Fatalf("run %s phase=%s err=%s", runIDs[i], v.State.Phase, v.Error)
		}
		if v.ExecutionTier != "api" {
			t.Fatalf("run %s ExecutionTier=%q, want api", runIDs[i], v.ExecutionTier)
		}
		if v.Report == nil || v.Report.Verdict != "passed" {
			t.Fatalf("run %s Report=%+v err=%s, want passed", runIDs[i], v.Report, v.Error)
		}
		if got := v.State.Outputs["balance"].Text; got != "425000" {
			t.Fatalf("run %s output balance=%q, want 425000", runIDs[i], got)
		}
		for _, artifact := range []string{"events.jsonl", "trace.json", "bundle.json", "perfetto.json"} {
			if _, err := os.Stat(filepath.Join(v.EvidenceDir, artifact)); err != nil {
				t.Fatalf("run %s missing artifact %s: %v", runIDs[i], artifact, err)
			}
		}
	}

	compiled, _, err := a.CompileForTenant(capPath, "north")
	if err != nil {
		t.Fatal(err)
	}
	health, err := a.taskMemory.TierHealth("north", compiled.Digest())
	if err != nil {
		t.Fatal(err)
	}
	if h := health["api"]; h.Attempts != parallel || h.Successes != parallel || h.P50Millis() < 1 {
		t.Fatalf("api tier health = %+v", h)
	}
}

func TestV2OffDesktopFailureFallsBackToUIReplayAndUpdatesTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, contractPath := setupV2TestRoot(t, []string{u.Hostname()}, nil, nil)
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)

	a, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	var uiInvoked atomic.Int32
	var desktopLockedDuringUI atomic.Bool
	a.uiReplayHook = func(entry *runEntry, _ *workflow.Program) error {
		uiInvoked.Add(1)
		a.mu.Lock()
		locked := a.active == entry.view.RunID
		a.mu.Unlock()
		desktopLockedDuringUI.Store(locked)
		entry.mu.Lock()
		defer entry.mu.Unlock()
		entry.view.State = workflow.State{
			Phase:   workflow.Concluded,
			Outputs: map[string]workflow.Value{"balance": {Type: "string", Text: "425000"}},
		}
		entry.view.Report = &evidence.Report{OK: true, Verdict: "passed", RunID: entry.view.RunID}
		return nil
	}

	apiStep := map[string]any{
		"id":          "fetch_balance",
		"kind":        "http_request",
		"effect":      "read",
		"output":      "balance",
		"output_type": "string",
		"http": map[string]any{
			"method":         "GET",
			"url":            srv.URL + "/balance",
			"extract_path":   "balance",
			"timeout_millis": 2000,
		},
	}
	capDoc := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.fallback",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Fallback Balance Lookup",
		"parameters": []map[string]any{
			{"name": "member_id", "type": "string", "sensitive": true},
		},
		"targets": map[string]any{
			"balance": map[string]any{
				"strategies": []map[string]any{{"role": "text_field", "name": "Balance"}},
				"rationale":  "Balance field",
				"stability":  "semantic",
			},
		},
		"outputs": []map[string]any{
			{"name": "balance", "type": "string", "description": "Verified balance"},
		},
		"outcomes": successOutcomes("balance"),
		"steps":    []map[string]any{apiStep, concludeOK()},
		"tiers": []map[string]any{
			{
				"name":  "api",
				"kind":  "off_desktop",
				"steps": []map[string]any{apiStep, concludeOK()},
			},
			{
				"name": "ui",
				"kind": "ui",
				"steps": []map[string]any{
					{"id": "read_balance", "kind": "extract", "target": "balance", "effect": "read", "output": "balance", "output_type": "string"},
					concludeOK(),
				},
			},
		},
		"limits": v2Limits(),
	}
	capPath := filepath.Join(root, "capabilities", "fallback.json")
	rawCap, _ := json.Marshal(capDoc)
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	id, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "north",
		Inputs:         map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	v := waitForRunFinished(t, a, id, 10*time.Second)
	if v.State.Phase != workflow.Concluded && v.State.Phase != workflow.Completed {
		t.Fatalf("fallback run phase=%s err=%s", v.State.Phase, v.Error)
	}
	if uiInvoked.Load() != 1 {
		t.Fatalf("uiReplayHook invoked %d times, want 1", uiInvoked.Load())
	}
	if !desktopLockedDuringUI.Load() {
		t.Fatal("expected desktop lock to be held during UI fallback execution")
	}
	if v.ExecutionTier != "ui" {
		t.Fatalf("ExecutionTier=%q, want ui", v.ExecutionTier)
	}
	if !strings.Contains(v.FallbackReason, "api") {
		t.Fatalf("FallbackReason=%q, want mention of failed api tier", v.FallbackReason)
	}

	a.mu.Lock()
	activeAfter := a.active
	a.mu.Unlock()
	if activeAfter != "" {
		t.Fatalf("desktop lock leaked after fallback run: active=%q", activeAfter)
	}

	compiled, _, err := a.CompileForTenant(capPath, "north")
	if err != nil {
		t.Fatal(err)
	}
	health, err := a.taskMemory.TierHealth("north", compiled.Digest())
	if err != nil {
		t.Fatal(err)
	}
	if health["api"].ConsecutiveFailures != 1 || health["ui"].Successes != 1 {
		t.Fatalf("tier health = %+v", health)
	}
	order := func() []string {
		plans, err := a.planTiers(compiled, "north", "", false)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(plans))
		for i, p := range plans {
			names[i] = p.name
		}
		return names
	}
	if got := order(); !slices.Equal(got, []string{"ui", "api"}) {
		t.Fatalf("order = %v, want ui first after the api failure", got)
	}
	plans := []tierPlan{{name: "ui", kind: "ui"}, {name: "api", kind: "off_desktop"}}
	rankTiers(plans, health, time.Now().Add(tierCooldown+time.Minute))
	if plans[0].name != "api" {
		t.Fatal("one failure demoted the api tier for good")
	}
	if _, err := a.planTiers(compiled, "north", "nope", false); err == nil {
		t.Fatal("an unknown tier was accepted")
	}
	if pinned, err := a.planTiers(compiled, "north", "api", false); err != nil || len(pinned) != 1 || pinned[0].name != "api" {
		t.Fatalf("pinned = %+v, %v", pinned, err)
	}
	if seeded, err := a.planTiers(compiled, "north", "", true); err != nil || len(seeded) != 1 || seeded[0].name != "ui" {
		t.Fatalf("a seeded fault planned %+v, %v", seeded, err)
	}
}

func TestV2OffDesktopChangeApprovalFailsClosedWithoutFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"created"}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, contractPath := setupV2TestRoot(t, []string{u.Hostname()}, nil, nil)
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)

	a, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	var uiInvoked atomic.Int32
	a.uiReplayHook = func(*runEntry, *workflow.Program) error {
		uiInvoked.Add(1)
		return nil
	}

	changeStep := map[string]any{
		"id":          "create_account",
		"kind":        "http_request",
		"effect":      "change",
		"output":      "status",
		"output_type": "string",
		"http": map[string]any{
			"method":         "POST",
			"url":            srv.URL + "/subaccount",
			"body":           map[string]any{"source": "literal", "literal": map[string]any{"type": "string", "text": `{"name":"savings"}`}},
			"extract_path":   "status",
			"timeout_millis": 2000,
		},
	}
	capDoc := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.mutate",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Mutating Off-Desktop API",
		"targets": map[string]any{
			"status": map[string]any{
				"strategies": []map[string]any{{"role": "text_field", "name": "Status"}},
				"rationale":  "Status field",
				"stability":  "semantic",
			},
		},
		"outputs":  []map[string]any{{"name": "status", "type": "string", "description": "Result status"}},
		"outcomes": successOutcomes("status"),
		"steps":    []map[string]any{changeStep, concludeOK()},
		"tiers": []map[string]any{
			{
				"name":  "api",
				"kind":  "off_desktop",
				"steps": []map[string]any{changeStep, concludeOK()},
			},
			{
				"name": "ui",
				"kind": "ui",
				"steps": []map[string]any{
					{"id": "read_status", "kind": "extract", "target": "status", "effect": "read", "output": "status", "output_type": "string"},
					concludeOK(),
				},
			},
		},
		"limits": v2Limits(),
	}
	capPath := filepath.Join(root, "capabilities", "mutate.json")
	rawCap, _ := json.Marshal(capDoc)
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	id, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "north",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var pausedEpoch uint64
	var approvalActionID, approvalObsID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := a.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if v.State.Phase == workflow.AwaitingApproval {
			pausedEpoch = v.State.Epoch
			approvalActionID = v.PendingActionID
			approvalObsID = v.State.Observation.ID
			break
		}
		if v.Finished {
			t.Fatalf("run finished before approval gate: phase=%s err=%s", v.State.Phase, v.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP endpoint was hit %d times before approval", hits.Load())
	}

	if err := a.Control(context.Background(), id, computer.Control{
		Kind:          "deny",
		Epoch:         pausedEpoch,
		ActionID:      approvalActionID,
		ObservationID: approvalObsID,
	}); err != nil {
		t.Fatalf("Control(deny): %v", err)
	}
	v := waitForRunFinished(t, a, id, 5*time.Second)
	if v.State.Phase != workflow.Cancelled || v.State.Cause != workflow.FailureHumanDenied {
		t.Fatalf("expected cancelled/human_denied, got phase=%s cause=%s err=%s", v.State.Phase, v.State.Cause, v.Error)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP endpoint was hit %d times after denial", hits.Load())
	}
	if uiInvoked.Load() != 0 {
		t.Fatalf("UI fallback was invoked %d times after human denial; must fail closed", uiInvoked.Load())
	}
}

func TestV2BoundedLRUEvictionAllowsOver512Runs(t *testing.T) {
	root, _ := setupV2TestRoot(t, nil, nil, nil)
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	const totalRuns = 520
	firstID := ""
	lastID := ""
	for i := 0; i < totalRuns; i++ {
		_, entry, _, err := a.admitRun(runAdmission{
			headless: true,
		})
		if err != nil {
			t.Fatalf("admitRun #%d failed: %v", i, err)
		}
		if i == 0 {
			firstID = entry.view.RunID
		}
		lastID = entry.view.RunID
		a.finishRun(entry, func(e *runEntry) {
			e.view.State = workflow.State{Phase: workflow.Completed}
		})
	}

	a.mu.Lock()
	count := len(a.runs)
	_, firstPresent := a.runs[firstID]
	_, lastPresent := a.runs[lastID]
	a.mu.Unlock()

	if count != maxRetainedRuns {
		t.Fatalf("len(a.runs) = %d, want %d after %d runs", count, maxRetainedRuns, totalRuns)
	}
	if firstPresent {
		t.Fatalf("oldest finished run %s should have been evicted", firstID)
	}
	if !lastPresent {
		t.Fatalf("most recent run %s should still be present", lastID)
	}
}

func TestRankTiersReliabilityAndLatency(t *testing.T) {
	now := time.Now().UTC()
	stale := now.Add(-(tierCooldown + time.Minute)).Format(time.RFC3339Nano)
	recent := now.Add(-time.Minute).Format(time.RFC3339Nano)

	t.Run("chronically flaky off_desktop ranks below healthy ui after cooldown", func(t *testing.T) {
		plans := []tierPlan{
			{name: "api", kind: "off_desktop"},
			{name: "ui", kind: "ui"},
		}
		health := map[string]TierHealth{
			"api": {
				Tier: "api", Kind: "off_desktop",
				Attempts: 4, Successes: 1, ConsecutiveFailures: 1,
				LatenciesMillis: []int64{20}, UpdatedAt: stale,
			},
			"ui": {
				Tier: "ui", Kind: "ui",
				Attempts: 3, Successes: 3, ConsecutiveFailures: 0,
				LatenciesMillis: []int64{200}, UpdatedAt: stale,
			},
		}
		rankTiers(plans, health, now)
		if plans[0].name != "ui" || plans[1].name != "api" {
			t.Fatalf("order = [%s %s], want [ui api]", plans[0].name, plans[1].name)
		}
	})

	t.Run("single transient failure still retries after cooldown", func(t *testing.T) {
		plans := []tierPlan{
			{name: "ui", kind: "ui"},
			{name: "api", kind: "off_desktop"},
		}
		health := map[string]TierHealth{
			"api": {
				Tier: "api", Kind: "off_desktop",
				Attempts: 1, Successes: 0, ConsecutiveFailures: 1,
				UpdatedAt: stale,
			},
			"ui": {
				Tier: "ui", Kind: "ui",
				Attempts: 1, Successes: 1, ConsecutiveFailures: 0,
				LatenciesMillis: []int64{50}, UpdatedAt: stale,
			},
		}
		rankTiers(plans, health, now)
		if plans[0].name != "api" || plans[1].name != "ui" {
			t.Fatalf("order = [%s %s], want [api ui]", plans[0].name, plans[1].name)
		}
	})

	t.Run("faster proven ui or hybrid outranks slower off_desktop", func(t *testing.T) {
		plans := []tierPlan{
			{name: "api", kind: "off_desktop"},
			{name: "hybrid", kind: "hybrid"},
			{name: "ui", kind: "ui"},
		}
		health := map[string]TierHealth{
			"api": {
				Tier: "api", Kind: "off_desktop",
				Attempts: 4, Successes: 4, LatenciesMillis: []int64{500}, UpdatedAt: stale,
			},
			"hybrid": {
				Tier: "hybrid", Kind: "hybrid",
				Attempts: 4, Successes: 4, LatenciesMillis: []int64{120}, UpdatedAt: stale,
			},
			"ui": {
				Tier: "ui", Kind: "ui",
				Attempts: 4, Successes: 4, LatenciesMillis: []int64{80}, UpdatedAt: stale,
			},
		}
		rankTiers(plans, health, now)
		got := []string{plans[0].name, plans[1].name, plans[2].name}
		if !slices.Equal(got, []string{"ui", "hybrid", "api"}) {
			t.Fatalf("order = %v, want [ui hybrid api]", got)
		}
	})

	t.Run("untried tier does not outrank proven fast tier of same kind", func(t *testing.T) {
		plans := []tierPlan{
			{name: "api_untried", kind: "off_desktop"},
			{name: "api_proven", kind: "off_desktop"},
		}
		health := map[string]TierHealth{
			"api_proven": {
				Tier: "api_proven", Kind: "off_desktop",
				Attempts: 2, Successes: 2, LatenciesMillis: []int64{120}, UpdatedAt: stale,
			},
		}
		rankTiers(plans, health, now)
		if plans[0].name != "api_proven" || plans[1].name != "api_untried" {
			t.Fatalf("order = [%s %s], want [api_proven api_untried]", plans[0].name, plans[1].name)
		}
	})

	t.Run("cooling-down tier stays last regardless of reliability or latency", func(t *testing.T) {
		plans := []tierPlan{
			{name: "api", kind: "off_desktop"},
			{name: "ui", kind: "ui"},
		}
		health := map[string]TierHealth{
			"api": {
				Tier: "api", Kind: "off_desktop",
				Attempts: 10, Successes: 9, ConsecutiveFailures: 1,
				LatenciesMillis: []int64{10}, UpdatedAt: recent,
			},
			"ui": {
				Tier: "ui", Kind: "ui",
				Attempts: 5, Successes: 4, ConsecutiveFailures: 0,
				LatenciesMillis: []int64{300}, UpdatedAt: stale,
			},
		}
		rankTiers(plans, health, now)
		if plans[0].name != "ui" || plans[1].name != "api" {
			t.Fatalf("order = [%s %s], want [ui api]", plans[0].name, plans[1].name)
		}
	})
}

func TestV2FallbackRecordsExecutedTierReplayOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	root, contractPath := setupV2TestRoot(t, []string{u.Hostname()}, nil, nil)
	verifier := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifier)

	a, err := New(context.Background(), Config{Root: root, Verifier: verifier})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	var recordedProgram *workflow.Program
	var recordedCount atomic.Int32
	a.replayOutcomeHook = func(p *workflow.Program, _ RunView) {
		recordedProgram = p
		recordedCount.Add(1)
	}
	a.uiReplayHook = func(entry *runEntry, _ *workflow.Program) error {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		entry.view.State = workflow.State{
			Phase:   workflow.Concluded,
			Outputs: map[string]workflow.Value{"balance": {Type: "string", Text: "425000"}},
		}
		entry.view.Report = &evidence.Report{OK: true, Verdict: "passed", RunID: entry.view.RunID}
		return nil
	}

	apiStep := map[string]any{
		"id":          "fetch_balance",
		"kind":        "http_request",
		"effect":      "read",
		"output":      "balance",
		"output_type": "string",
		"http": map[string]any{
			"method":         "GET",
			"url":            srv.URL + "/balance",
			"extract_path":   "balance",
			"timeout_millis": 2000,
		},
	}
	capDoc := map[string]any{
		"schema_version": 2,
		"id":             "bank.v2.fallback.telemetry",
		"revision":       "1",
		"application":    "jarvis-bank",
		"description":    "Fallback Replay Telemetry Attribution",
		"targets": map[string]any{
			"balance": map[string]any{
				"strategies": []map[string]any{{"role": "text_field", "name": "Balance"}},
				"rationale":  "Balance field",
				"stability":  "semantic",
			},
		},
		"outputs":  []map[string]any{{"name": "balance", "type": "string", "description": "Verified balance"}},
		"outcomes": successOutcomes("balance"),
		"steps":    []map[string]any{apiStep, concludeOK()},
		"tiers": []map[string]any{
			{"name": "api", "kind": "off_desktop", "steps": []map[string]any{apiStep, concludeOK()}},
			{"name": "ui", "kind": "ui", "steps": []map[string]any{
				{"id": "read_balance", "kind": "extract", "target": "balance", "effect": "read", "output": "balance", "output_type": "string"},
				concludeOK(),
			}},
		},
		"limits": v2Limits(),
	}
	capPath := filepath.Join(root, "capabilities", "fallback_telemetry.json")
	rawCap, _ := json.Marshal(capDoc)
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}

	id, err := a.Start(StartRequest{
		CapabilityPath: capPath,
		ContractPath:   contractPath,
		Tenant:         "north",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	v := waitForRunFinished(t, a, id, 10*time.Second)
	if v.ExecutionTier != "ui" {
		t.Fatalf("ExecutionTier = %q, want ui", v.ExecutionTier)
	}
	if recordedCount.Load() != 1 || recordedProgram == nil {
		t.Fatalf("recordReplayOutcome called %d times (program=%v), want 1", recordedCount.Load(), recordedProgram)
	}
	if recordedProgram.Tier() != "ui" {
		t.Fatalf("recordReplayOutcome received tier %q, want ui", recordedProgram.Tier())
	}
}
