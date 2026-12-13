package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestQueryRunFiltersAndPaginatesBeyond4096Records(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const total = 5000
	records := make([]computer.Record, total)
	for i := 0; i < total; i++ {
		rec := computer.Record{
			Kind:     "observation",
			Stage:    "after",
			ActionID: fmt.Sprintf("act-%04d", i),
			Actor:    "coordinator",
			Epoch:    uint64(i / 1000),
		}
		if i%500 == 0 {
			rec.Kind = "control_refused"
			rec.Stage = "before"
			rec.Actor = "operator"
			rec.Reason = fmt.Sprintf("stale approval at %d", i)
			rec.Observation = &computer.Observation{
				ID:     fmt.Sprintf("obs-%04d", i),
				Window: computer.Window{Title: "Bank Main Window"},
			}
		}
		records[i] = rec
	}
	a.runs["long-run"] = &runEntry{
		view: RunView{
			RunID:    "long-run",
			Finished: true,
			Records:  records,
		},
	}

	// Page 1 over all 5,000 records.
	page1, err := a.QueryRun(RunQuery{RunID: "long-run", Offset: 0, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if page1.TotalRecords != total || page1.MatchedRecords != total || page1.Offset != 0 || len(page1.Records) != 200 {
		t.Fatalf("page1 = (total=%d matched=%d offset=%d len=%d), want (5000, 5000, 0, 200)",
			page1.TotalRecords, page1.MatchedRecords, page1.Offset, len(page1.Records))
	}

	// Filter refusals_only across 5,000 records: 5000 / 500 = 10 refusals.
	refusals, err := a.QueryRun(RunQuery{RunID: "long-run", RefusalsOnly: true, Offset: 3, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if refusals.TotalRecords != total || refusals.MatchedRecords != 10 || refusals.Offset != 3 || len(refusals.Records) != 4 {
		t.Fatalf("refusals = (total=%d matched=%d offset=%d len=%d), want (5000, 10, 3, 4)",
			refusals.TotalRecords, refusals.MatchedRecords, refusals.Offset, len(refusals.Records))
	}
	if refusals.Records[0].ActionID != "act-1500" {
		t.Fatalf("first refusal on page offset 3 = %q, want act-1500", refusals.Records[0].ActionID)
	}

	// Filter by kind, stage, actor, epoch, and free-text query.
	epoch2 := uint64(2)
	filtered, err := a.QueryRun(RunQuery{
		RunID: "long-run",
		Kind:  "refused",
		Stage: "before",
		Actor: "operator",
		Epoch: &epoch2,
		Query: "stale approval at 2500",
	})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.TotalRecords != total || filtered.MatchedRecords != 1 || len(filtered.Records) != 1 {
		t.Fatalf("filtered = (total=%d matched=%d len=%d), want (5000, 1, 1)",
			filtered.TotalRecords, filtered.MatchedRecords, len(filtered.Records))
	}
	if filtered.Records[0].ActionID != "act-2500" {
		t.Fatalf("filtered record = %q, want act-2500", filtered.Records[0].ActionID)
	}

	// Backward compatibility and filtered queries through serve.Server on protocol 1.
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, req := range []serve.Request{
		{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"query-test"}`)},
		{ID: "legacy", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"long-run","cursor_records":4998}`)},
		{ID: "filtered", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"long-run","refusals_only":true,"epoch":2,"offset":0,"limit":10}`)},
	} {
		if err := enc.Encode(req); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	server := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	if err := server.Serve(context.Background(), &in); err != nil {
		t.Fatal(err)
	}
	byID := map[string]serve.Response{}
	dec := json.NewDecoder(strings.NewReader(out.String()))
	for dec.More() {
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		byID[resp.ID] = resp
	}

	legacyResp := byID["legacy"]
	if !legacyResp.OK {
		t.Fatalf("legacy jarvis.run.get failed: %+v", legacyResp.Error)
	}
	var legacyView RunView
	if err := json.Unmarshal(legacyResp.Result, &legacyView); err != nil {
		t.Fatal(err)
	}
	if legacyView.TotalRecords != total || len(legacyView.Records) != 2 {
		t.Fatalf("legacy view = (total=%d len=%d), want (5000, 2)", legacyView.TotalRecords, len(legacyView.Records))
	}

	filteredResp := byID["filtered"]
	if !filteredResp.OK {
		t.Fatalf("filtered jarvis.run.get failed: %+v", filteredResp.Error)
	}
	var filteredView RunView
	if err := json.Unmarshal(filteredResp.Result, &filteredView); err != nil {
		t.Fatal(err)
	}
	if filteredView.TotalRecords != total || filteredView.MatchedRecords != 2 || len(filteredView.Records) != 2 {
		t.Fatalf("filtered IPC view = (total=%d matched=%d len=%d), want (5000, 2, 2)",
			filteredView.TotalRecords, filteredView.MatchedRecords, len(filteredView.Records))
	}
}

func TestQueryRunPlainLabelAliasesAndRawTokenCompatibility(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.runs["alias-run"] = &runEntry{
		view: RunView{
			RunID:    "alias-run",
			Finished: true,
			Records: []computer.Record{
				{Kind: "observation", Stage: "observe", ActionID: "act-obs-before", Actor: ""},
				{Kind: "observation", Stage: "before", ActionID: "act-before", Actor: "automation"},
				{Kind: "observation", Stage: "observe_after", ActionID: "act-obs-after", Actor: "coordinator"},
				{Kind: "observation", Stage: "after", ActionID: "act-after", Actor: "human"},
				{Kind: "action", Stage: "action", ActionID: "act-action", Actor: "agent"},
				{Kind: "action", Stage: "dispatch", ActionID: "act-dispatch", Actor: "model_recovery"},
				{Kind: "control_refused", Stage: "outcome_reconciliation", ActionID: "act-reconcile", Actor: ""},
				{Kind: "human_action", Stage: "human_capture", ActionID: "act-human", Actor: "human"},
			},
		},
	}

	// System matches empty actor records.
	for _, actorQuery := range []string{"system", "System"} {
		view, err := a.QueryRun(RunQuery{RunID: "alias-run", Actor: actorQuery})
		if err != nil {
			t.Fatalf("Actor=%q: %v", actorQuery, err)
		}
		if view.MatchedRecords != 2 {
			t.Fatalf("Actor=%q matched %d records, want 2", actorQuery, view.MatchedRecords)
		}
		if view.Records[0].ActionID != "act-obs-before" || view.Records[1].ActionID != "act-reconcile" {
			t.Fatalf("Actor=%q got %q, %q", actorQuery, view.Records[0].ActionID, view.Records[1].ActionID)
		}
	}

	// Multi-token stage Before matches both observe and before, not observe_after.
	for _, stageQuery := range []string{"before", "Before"} {
		view, err := a.QueryRun(RunQuery{RunID: "alias-run", Stage: stageQuery})
		if err != nil {
			t.Fatalf("Stage=%q: %v", stageQuery, err)
		}
		if view.MatchedRecords != 2 {
			t.Fatalf("Stage=%q matched %d records, want 2", stageQuery, view.MatchedRecords)
		}
		if view.Records[0].ActionID != "act-obs-before" || view.Records[1].ActionID != "act-before" {
			t.Fatalf("Stage=%q got %q, %q", stageQuery, view.Records[0].ActionID, view.Records[1].ActionID)
		}
	}

	// Multi-token stage After matches both observe_after and after.
	for _, stageQuery := range []string{"after", "After"} {
		view, err := a.QueryRun(RunQuery{RunID: "alias-run", Stage: stageQuery})
		if err != nil {
			t.Fatalf("Stage=%q: %v", stageQuery, err)
		}
		if view.MatchedRecords != 2 {
			t.Fatalf("Stage=%q matched %d records, want 2", stageQuery, view.MatchedRecords)
		}
		if view.Records[0].ActionID != "act-obs-after" || view.Records[1].ActionID != "act-after" {
			t.Fatalf("Stage=%q got %q, %q", stageQuery, view.Records[0].ActionID, view.Records[1].ActionID)
		}
	}

	// Multi-token stage Action matches both action and dispatch.
	for _, stageQuery := range []string{"action", "Action"} {
		view, err := a.QueryRun(RunQuery{RunID: "alias-run", Stage: stageQuery})
		if err != nil {
			t.Fatalf("Stage=%q: %v", stageQuery, err)
		}
		if view.MatchedRecords != 2 {
			t.Fatalf("Stage=%q matched %d records, want 2", stageQuery, view.MatchedRecords)
		}
		if view.Records[0].ActionID != "act-action" || view.Records[1].ActionID != "act-dispatch" {
			t.Fatalf("Stage=%q got %q, %q", stageQuery, view.Records[0].ActionID, view.Records[1].ActionID)
		}
	}

	// Raw tokens continue to work for existing CLI/agent callers.
	rawObserve, err := a.QueryRun(RunQuery{RunID: "alias-run", Stage: "observe"})
	if err != nil {
		t.Fatal(err)
	}
	if rawObserve.MatchedRecords != 2 {
		// "observe" is a substring of both "observe" and "observe_after" as before.
		t.Fatalf("Stage=observe matched %d records, want 2", rawObserve.MatchedRecords)
	}

	rawDispatch, err := a.QueryRun(RunQuery{RunID: "alias-run", Stage: "dispatch"})
	if err != nil {
		t.Fatal(err)
	}
	if rawDispatch.MatchedRecords != 1 || rawDispatch.Records[0].ActionID != "act-dispatch" {
		t.Fatalf("Stage=dispatch matched %d (%+v), want 1 (act-dispatch)", rawDispatch.MatchedRecords, rawDispatch.Records)
	}

	rawRecovery, err := a.QueryRun(RunQuery{RunID: "alias-run", Actor: "model_recovery"})
	if err != nil {
		t.Fatal(err)
	}
	if rawRecovery.MatchedRecords != 1 || rawRecovery.Records[0].ActionID != "act-dispatch" {
		t.Fatalf("Actor=model_recovery matched %d, want 1 (act-dispatch)", rawRecovery.MatchedRecords)
	}

	rawReconcile, err := a.QueryRun(RunQuery{RunID: "alias-run", Kind: "control_refused", Stage: "outcome_reconciliation"})
	if err != nil {
		t.Fatal(err)
	}
	if rawReconcile.MatchedRecords != 1 || rawReconcile.Records[0].ActionID != "act-reconcile" {
		t.Fatalf("Kind=control_refused Stage=outcome_reconciliation matched %d, want 1", rawReconcile.MatchedRecords)
	}
}
