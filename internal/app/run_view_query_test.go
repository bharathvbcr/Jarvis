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

func TestQueryRunMatchesPlainLabelsAndLegacyTokens(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	records := []computer.Record{
		{
			Kind:     "observation",
			Stage:    "observe",
			ActionID: "act-before-obs",
			Actor:    "",
			Epoch:    1,
		},
		{
			Kind:     "observation",
			Stage:    "observe_after",
			ActionID: "act-after-obs",
			Actor:    "automation",
			Epoch:    1,
		},
		{
			Kind:     "control_refused",
			Stage:    "before",
			ActionID: "act-refused",
			Actor:    "model_recovery",
			Epoch:    2,
			Reason:   "stale target",
		},
		{
			Kind:     "recovery",
			Stage:    "outcome_reconciliation",
			ActionID: "act-reconcile",
			Actor:    "custom_reviewer",
			Epoch:    2,
		},
		{
			Kind:     "action",
			Stage:    "custom_stage_step",
			ActionID: "act-custom",
			Actor:    "",
			Epoch:    3,
		},
	}
	a.runs["labels-run"] = &runEntry{
		view: RunView{
			RunID:    "labels-run",
			Finished: true,
			Records:  records,
		},
	}

	cases := []struct {
		name    string
		query   RunQuery
		wantIDs []string
	}{
		{
			name:    "plain stage Before matches observe and before",
			query:   RunQuery{RunID: "labels-run", Stage: "Before"},
			wantIDs: []string{"act-before-obs", "act-refused"},
		},
		{
			name:    "plain stage After matches observe_after",
			query:   RunQuery{RunID: "labels-run", Stage: "After"},
			wantIDs: []string{"act-after-obs"},
		},
		{
			name:    "plain kind Control refused matches control_refused",
			query:   RunQuery{RunID: "labels-run", Kind: "Control refused"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "plain actor Assisted recovery matches model_recovery",
			query:   RunQuery{RunID: "labels-run", Actor: "Assisted recovery"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "plain actor System matches empty actor records",
			query:   RunQuery{RunID: "labels-run", Actor: "System"},
			wantIDs: []string{"act-before-obs", "act-custom"},
		},
		{
			name:    "free-text Query System matches empty actor records",
			query:   RunQuery{RunID: "labels-run", Query: "System"},
			wantIDs: []string{"act-before-obs", "act-custom"},
		},
		{
			name:    "free-text Query Assisted recovery matches model_recovery",
			query:   RunQuery{RunID: "labels-run", Query: "Assisted recovery"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "free-text Query Control refused matches control_refused",
			query:   RunQuery{RunID: "labels-run", Query: "Control refused"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "free-text Query Reconciliation matches outcome_reconciliation",
			query:   RunQuery{RunID: "labels-run", Query: "Reconciliation"},
			wantIDs: []string{"act-reconcile"},
		},
		{
			name:    "legacy raw token observe still matches observe and observe_after",
			query:   RunQuery{RunID: "labels-run", Stage: "observe"},
			wantIDs: []string{"act-before-obs", "act-after-obs"},
		},
		{
			name:    "legacy raw token observe_after matches observe_after",
			query:   RunQuery{RunID: "labels-run", Stage: "observe_after"},
			wantIDs: []string{"act-after-obs"},
		},
		{
			name:    "legacy raw token control_refused matches control_refused",
			query:   RunQuery{RunID: "labels-run", Kind: "control_refused"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "legacy raw token model_recovery matches model_recovery",
			query:   RunQuery{RunID: "labels-run", Actor: "model_recovery"},
			wantIDs: []string{"act-refused"},
		},
		{
			name:    "combined plain filters Before and System",
			query:   RunQuery{RunID: "labels-run", Stage: "Before", Actor: "System"},
			wantIDs: []string{"act-before-obs"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view, err := a.QueryRun(tc.query)
			if err != nil {
				t.Fatalf("QueryRun(%+v) error: %v", tc.query, err)
			}
			gotIDs := make([]string, len(view.Records))
			for i, rec := range view.Records {
				gotIDs[i] = rec.ActionID
			}
			if len(gotIDs) != len(tc.wantIDs) {
				t.Fatalf("got records %v (matched=%d), want %v", gotIDs, view.MatchedRecords, tc.wantIDs)
			}
			for i := range tc.wantIDs {
				if gotIDs[i] != tc.wantIDs[i] {
					t.Fatalf("got records %v, want %v", gotIDs, tc.wantIDs)
				}
			}
		})
	}
}

func TestRunViewBuildsCanonicalFilterFacetsAcrossFullRun(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.runs["facets-run"] = &runEntry{
		view: RunView{
			RunID:    "facets-run",
			Finished: true,
			Records: []computer.Record{
				{Kind: "observation", Stage: "observe", ActionID: "a1", Actor: ""},
				{Kind: "observation", Stage: "before", ActionID: "a2", Actor: "automation"},
				{Kind: "control_refused", Stage: "observe_after", ActionID: "a3", Actor: "model_recovery"},
				{Kind: "custom_audit", Stage: "custom_stage", ActionID: "a4", Actor: "custom_actor"},
			},
		},
	}

	// Filtering down to a single record still returns facets for the full run.
	filtered, err := a.QueryRun(RunQuery{RunID: "facets-run", Kind: "Control refused"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Records) != 1 || filtered.Records[0].ActionID != "a3" {
		t.Fatalf("filtered records = %+v, want single a3 record", filtered.Records)
	}
	if filtered.FilterFacets == nil {
		t.Fatal("FilterFacets is nil, want populated facets")
	}

	wantKinds := []FilterFacetOption{
		{Value: "control_refused", Label: "Control refused"},
		{Value: "custom_audit", Label: "Custom audit"},
		{Value: "observation", Label: "Observation"},
	}
	if fmt.Sprint(filtered.FilterFacets.Kinds) != fmt.Sprint(wantKinds) {
		t.Fatalf("Kinds = %+v, want %+v", filtered.FilterFacets.Kinds, wantKinds)
	}

	// "observe" and "before" deduplicate into one canonical "before" / "Before" facet.
	wantStages := []FilterFacetOption{
		{Value: "after", Label: "After"},
		{Value: "before", Label: "Before"},
		{Value: "custom_stage", Label: "Custom stage"},
	}
	if fmt.Sprint(filtered.FilterFacets.Stages) != fmt.Sprint(wantStages) {
		t.Fatalf("Stages = %+v, want %+v", filtered.FilterFacets.Stages, wantStages)
	}

	// Empty actor is emitted with canonical value "system" and label "System".
	wantActors := []FilterFacetOption{
		{Value: "model_recovery", Label: "Assisted recovery"},
		{Value: "automation", Label: "Automation"},
		{Value: "custom_actor", Label: "Custom actor"},
		{Value: "system", Label: "System"},
	}
	if fmt.Sprint(filtered.FilterFacets.Actors) != fmt.Sprint(wantActors) {
		t.Fatalf("Actors = %+v, want %+v", filtered.FilterFacets.Actors, wantActors)
	}

	// Empty run omits filter_facets cleanly.
	a.runs["empty-run"] = &runEntry{
		view: RunView{RunID: "empty-run", Finished: true},
	}
	emptyView, err := a.Get("empty-run")
	if err != nil {
		t.Fatal(err)
	}
	if emptyView.FilterFacets != nil {
		t.Fatalf("empty run FilterFacets = %+v, want nil", emptyView.FilterFacets)
	}
}
