package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestDoctorPresentationPermissionsAndBinaries(t *testing.T) {
	d := Diagnostic{
		Platform:         "darwin",
		Architecture:     "arm64",
		Broker:           json.RawMessage(`{"platform":"macos","architecture":"aarch64","screen_capture":{"state":"denied"},"accessibility":{"state":"denied"}}`),
		GeminiConfigured: false,
		Binaries:         map[string]bool{"broker": true, "bank": true, "verifier": true},
		Qualification:    "not_tested",
		Gusset:           "not_linked",
	}
	p := doctorPresentation(d)
	if p == nil {
		t.Fatal("expected doctor presentation")
	}
	if p.Severity != SeverityError {
		t.Fatalf("severity = %q, want %q", p.Severity, SeverityError)
	}
	if !strings.Contains(p.Title, "Permissions required") {
		t.Fatalf("unexpected title: %q", p.Title)
	}
	if len(p.Sections) < 2 {
		t.Fatalf("expected OS permissions and environment sections, got %d", len(p.Sections))
	}
	if p.Sections[0].Kind != "checklist" || len(p.Sections[0].Items) != 2 {
		t.Fatalf("unexpected permissions section: %+v", p.Sections[0])
	}
	if p.Sections[0].Items[0].Label != "Screen Recording" || p.Sections[0].Items[0].Status != "Blocked" {
		t.Fatalf("unexpected screen recording item: %+v", p.Sections[0].Items[0])
	}
	if p.Sections[0].Items[1].Label != "Accessibility" || p.Sections[0].Items[1].Status != "Blocked" {
		t.Fatalf("unexpected accessibility item: %+v", p.Sections[0].Items[1])
	}
	if len(p.Remediation) != 2 {
		t.Fatalf("expected 2 remediation hints, got %d", len(p.Remediation))
	}
}

func TestEvidencePresentationVerdictsAndIssues(t *testing.T) {
	report := evidence.Report{
		OK:             true,
		SchemaVersion:  1,
		Verdict:        "failed",
		ContractSHA256: strings.Repeat("a", 64),
		BundleSHA256:   strings.Repeat("b", 64),
		RunID:          "run-42",
		Criteria: []evidence.CriterionResult{
			{ID: "balance_visible", Required: true, Verdict: "passed", Reason: "matched"},
			{ID: "receipt_saved", Required: true, Verdict: "failed", Reason: "missing fact"},
		},
		Issues: []evidence.Issue{
			{Code: "missing_receipt", Verdict: "failed"},
		},
	}
	p := evidencePresentation(report)
	if p.Severity != SeverityError || p.Title != "Evidence verification failed" {
		t.Fatalf("unexpected evidence presentation header: %+v", p)
	}
	if len(p.Sections) != 2 || p.Sections[0].Kind != "table" || p.Sections[1].Kind != "checklist" {
		t.Fatalf("unexpected evidence sections: %+v", p.Sections)
	}
	if len(p.Sections[0].Rows) != 2 || len(p.Sections[1].Items) != 1 {
		t.Fatalf("unexpected criteria/issues counts: %+v", p.Sections)
	}
}

func TestJobAndRunDisplayLabelsAndProtocolCompatibility(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Seed a run so jarvis.run.list, jarvis.run.get, and jarvis.discovery.get can be exercised over RPC.
	a.mu.Lock()
	a.runs["run-demo"] = &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		view: RunView{
			RunID:       "run-demo",
			State:       workflow.State{RunID: "run-demo", SessionID: "sess-1", Epoch: 2, Phase: workflow.AwaitingApproval},
			EvidenceDir: filepath.Join(root, "evidence", "run-demo"),
			Finished:    true,
		},
	}
	close(a.runs["run-demo"].done)
	a.mu.Unlock()

	// Seed a trace JSON file for jarvis.trace.load.
	tracePath := filepath.Join(root, "trace.json")
	if err := os.WriteFile(tracePath, []byte(`{"initial":{"phase":"observing"},"state":{"run_id":"run-demo","phase":"completed"},"events":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	callRPC := func(op string, params any) map[string]json.RawMessage {
		t.Helper()
		rawParams, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		var in bytes.Buffer
		enc := json.NewEncoder(&in)
		if err := enc.Encode(serve.Request{ID: "1", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"test"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: "2", Op: op, Params: rawParams}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		server := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a}})
		if err := server.Serve(context.Background(), &in); err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(&out)
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if !resp.OK {
			t.Fatalf("%s failed: %+v", op, resp.Error)
		}
		resultBytes, err := json.Marshal(resp.Result)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(resultBytes, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}

	// 1. jarvis.run.list includes display_phase while preserving raw phase.
	runListRaw := callRPC("jarvis.run.list", map[string]any{})
	var list RunList
	b, _ := json.Marshal(runListRaw)
	if err := json.Unmarshal(b, &list); err != nil || len(list.Runs) != 1 {
		t.Fatalf("run.list decode: %v %+v", err, list)
	}
	if list.Runs[0].State.Phase != workflow.AwaitingApproval || list.Runs[0].State.DisplayPhase != "Awaiting approval" {
		t.Fatalf("unexpected run.list phase/display_phase: %+v", list.Runs[0].State)
	}

	// 2. jarvis.run.get includes display_phase.
	runGetRaw := callRPC("jarvis.run.get", map[string]any{"run_id": "run-demo"})
	if string(runGetRaw["display_phase"]) != `"Awaiting approval"` {
		t.Fatalf("unexpected run.get display_phase: %s", runGetRaw["display_phase"])
	}

	// 3. jarvis.discovery.get includes presentation and display_phase.
	discRaw := callRPC("jarvis.discovery.get", map[string]any{"run_id": "run-demo"})
	if len(discRaw["presentation"]) == 0 || string(discRaw["display_phase"]) != `"Awaiting approval"` {
		t.Fatalf("missing discovery presentation or display_phase: %+v", discRaw)
	}

	// 4. jarvis.catalog.history includes presentation and preserves history array.
	histRaw := callRPC("jarvis.catalog.history", map[string]any{"id": "bank.balance"})
	if len(histRaw["history"]) == 0 || len(histRaw["presentation"]) == 0 {
		t.Fatalf("missing catalog.history fields: %+v", histRaw)
	}

	// 5. jarvis.trace.load injects additive presentation while preserving existing keys.
	traceRaw := callRPC("jarvis.trace.load", map[string]any{"path": tracePath})
	if len(traceRaw["initial"]) == 0 || len(traceRaw["state"]) == 0 || len(traceRaw["presentation"]) == 0 {
		t.Fatalf("trace.load missing original keys or presentation: %+v", traceRaw)
	}

	// 6. jarvis.doctor async job receipt includes display_operation and display_status.
	docJobRaw := callRPC("jarvis.doctor", map[string]any{})
	if string(docJobRaw["operation"]) != `"jarvis.doctor"` || string(docJobRaw["display_operation"]) != `"Diagnostics check"` || string(docJobRaw["display_status"]) != `"Pending"` {
		t.Fatalf("unexpected doctor job receipt: %+v", docJobRaw)
	}
}
