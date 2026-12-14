package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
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

func TestQueryRunFacetsPlainLanguageLabelsAndCrossPageFrameLinks(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	records := []computer.Record{
		{
			Kind:     "observation",
			Stage:    "observe",
			ActionID: "act-0",
			Actor:    "coordinator",
			Epoch:    1,
			Observation: &computer.Observation{
				ID:     "obs-before",
				Window: computer.Window{Title: "Main"},
			},
		},
		{
			Kind:     "action",
			Stage:    "dispatch",
			ActionID: "act-1",
			Actor:    "automation",
			Epoch:    1,
		},
		{
			Kind:     "control_refused",
			Stage:    "outcome_reconciliation",
			ActionID: "act-2",
			Actor:    "model_recovery",
			Epoch:    2,
			Reason:   "stale epoch",
		},
		{
			Kind:     "observation",
			Stage:    "observe_after",
			ActionID: "act-3",
			Actor:    "coordinator",
			Epoch:    2,
			Observation: &computer.Observation{
				ID:     "obs-after",
				Window: computer.Window{Title: "Main"},
			},
		},
	}
	a.runs["facet-run"] = &runEntry{
		view: RunView{
			RunID:    "facet-run",
			Finished: true,
			Records:  records,
		},
	}

	// 1. Query by visible plain-language labels (Kind, Stage, Actor, and Query).
	byLabels, err := a.QueryRun(RunQuery{
		RunID: "facet-run",
		Kind:  "Control refused",
		Stage: "Reconciliation",
		Actor: "Assisted recovery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if byLabels.MatchedRecords != 1 || len(byLabels.Records) != 1 || byLabels.Records[0].ActionID != "act-2" {
		t.Fatalf("plain-language filter got matched=%d records=%+v, want act-2", byLabels.MatchedRecords, byLabels.Records)
	}
	// Facets must reflect the full run even when filtered.
	if byLabels.Facets == nil {
		t.Fatal("expected Facets to be populated")
	}
	wantActors := map[string]string{
		"automation":     "Automation",
		"coordinator":    "Coordinator",
		"model_recovery": "Assisted recovery",
	}
	if len(byLabels.Facets.Actors) != len(wantActors) {
		t.Fatalf("got %d actor facets (%+v), want %d", len(byLabels.Facets.Actors), byLabels.Facets.Actors, len(wantActors))
	}
	for _, opt := range byLabels.Facets.Actors {
		if wantActors[opt.Value] != opt.Label {
			t.Fatalf("actor facet %q label = %q, want %q", opt.Value, opt.Label, wantActors[opt.Value])
		}
	}

	// Free-text query matches plain-language labels too.
	byQuery, err := a.QueryRun(RunQuery{RunID: "facet-run", Query: "Assisted recovery"})
	if err != nil {
		t.Fatal(err)
	}
	if byQuery.MatchedRecords != 1 || byQuery.Records[0].ActionID != "act-2" {
		t.Fatalf("query by plain-language label got matched=%d, want act-2", byQuery.MatchedRecords)
	}

	// 2. Cross-page before/after observation links: request page containing ONLY non-observation rows (offset 1, limit 2).
	paged, err := a.QueryRun(RunQuery{RunID: "facet-run", Offset: 1, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(paged.Records) != 2 || len(paged.RecordLinks) != 2 {
		t.Fatalf("paged len = (%d, %d), want (2, 2)", len(paged.Records), len(paged.RecordLinks))
	}
	for i, link := range paged.RecordLinks {
		if link.BeforeObservationID != "obs-before" || link.AfterObservationID != "obs-after" {
			t.Fatalf("paged record %d links = %+v, want before=obs-before after=obs-after", i, link)
		}
	}

	// 3. Verify JSON wire format from jarvis.run.get merges before_observation_id and after_observation_id into each record.
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, req := range []serve.Request{
		{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"facet-test"}`)},
		{ID: "page", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"facet-run","offset":1,"limit":2}`)},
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
	dec := json.NewDecoder(strings.NewReader(out.String()))
	var pageResp serve.Response
	for dec.More() {
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if resp.ID == "page" {
			pageResp = resp
		}
	}
	if !pageResp.OK {
		t.Fatalf("jarvis.run.get failed: %+v", pageResp.Error)
	}
	var wire struct {
		Facets  *TimelineFacets `json:"facets"`
		Records []struct {
			ActionID            string `json:"action_id"`
			BeforeObservationID string `json:"before_observation_id"`
			AfterObservationID  string `json:"after_observation_id"`
		} `json:"records"`
	}
	if err := json.Unmarshal(pageResp.Result, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Facets == nil || len(wire.Facets.Kinds) != 3 {
		t.Fatalf("wire facets = %+v, want 3 kinds", wire.Facets)
	}
	if len(wire.Records) != 2 || wire.Records[0].BeforeObservationID != "obs-before" || wire.Records[0].AfterObservationID != "obs-after" {
		t.Fatalf("wire records = %+v, want before_observation_id=obs-before and after_observation_id=obs-after", wire.Records)
	}
}

func TestTraceReplayRPCReturnsSteppedSnapshots(t *testing.T) {
	root := t.TempDir()
	capRaw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	capPath := filepath.Join(root, "balance.json")
	if err := os.WriteFile(capPath, capRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(capRaw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run-rpc", "session-rpc", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev := workflow.Event{Sequence: 1, RunID: "run-rpc", SessionID: "session-rpc", Epoch: 1, Kind: "cancel", Reason: "done"}
	finalState, _, err := workflow.Reduce(p, initial, ev, nil)
	if err != nil {
		t.Fatal(err)
	}
	traceBytes, err := json.Marshal(offline.Journal{
		Initial: initial,
		State:   finalState,
		Events:  []workflow.Event{ev},
	})
	if err != nil {
		t.Fatal(err)
	}
	tracePath := filepath.Join(root, "trace.json")
	if err := os.WriteFile(tracePath, traceBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{
		"path":            "trace.json",
		"capability_path": "balance.json",
		"inputs":          map[string]any{},
	})
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, req := range []serve.Request{
		{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"trace-test"}`)},
		{ID: "replay", Op: "jarvis.trace.replay", Params: params},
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
	dec := json.NewDecoder(strings.NewReader(out.String()))
	var replayResp serve.Response
	for dec.More() {
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if resp.ID == "replay" {
			replayResp = resp
		}
	}
	if !replayResp.OK {
		t.Fatalf("jarvis.trace.replay failed: %+v", replayResp.Error)
	}
	var decoded struct {
		State   workflow.State       `json:"state"`
		Initial *workflow.State      `json:"initial"`
		Steps   []offline.ReplayStep `json:"steps"`
	}
	if err := json.Unmarshal(replayResp.Result, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.State, finalState) {
		t.Fatalf("State = %+v, want %+v", decoded.State, finalState)
	}
	if decoded.Initial == nil || !reflect.DeepEqual(*decoded.Initial, initial) {
		t.Fatalf("Initial = %+v, want %+v", decoded.Initial, initial)
	}
	if len(decoded.Steps) != 1 || !reflect.DeepEqual(decoded.Steps[0].After, finalState) {
		t.Fatalf("Steps = %+v, want 1 step ending in finalState", decoded.Steps)
	}
}

func TestTimelineFacetsCanonicalizeAndFilterExactly(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	a.runs["canon-run"] = &runEntry{view: RunView{RunID: "canon-run", Finished: true, Records: []computer.Record{
		{Kind: "observation", Stage: "observe", ActionID: "a-observe", Actor: "automation"},
		{Kind: "observation", Stage: "before", ActionID: "a-before", Actor: "automation"},
		{Kind: "observation", Stage: "observe_after", ActionID: "a-after", Actor: "automation"},
		{Kind: "action", Stage: "dispatch", ActionID: "a-dispatch"},
		{Kind: "action_started", Stage: "action", ActionID: "a-action"},
	}}}
	v, err := a.QueryRun(RunQuery{RunID: "canon-run"})
	if err != nil {
		t.Fatal(err)
	}
	var before *TimelineFacetOption
	nBefore := 0
	for i, opt := range v.Facets.Stages {
		if opt.Label == "Before" {
			nBefore++
			before = &v.Facets.Stages[i]
		}
	}
	if nBefore != 1 || before.Value != "before" || before.Count != 2 {
		t.Fatalf("stage facets = %+v, want a single Before option (value before, count 2)", v.Facets.Stages)
	}
	var system *TimelineFacetOption
	for i, opt := range v.Facets.Actors {
		if opt.Label == "System" {
			system = &v.Facets.Actors[i]
		}
	}
	if system == nil || system.Value != "system" || system.Count != 2 {
		t.Fatalf("actor facets = %+v, want System (value system, count 2)", v.Facets.Actors)
	}
	for _, opt := range v.Facets.Stages {
		if opt.Label == "Action" && opt.Count != 2 {
			t.Fatalf("Action stage count = %d, want 2 (dispatch + action)", opt.Count)
		}
	}

	got, err := a.QueryRun(RunQuery{RunID: "canon-run", Stage: before.Value})
	if err != nil {
		t.Fatal(err)
	}
	if got.MatchedRecords != 2 {
		t.Fatalf("Stage=%q matched %d records %+v, want the 2 before records only", before.Value, got.MatchedRecords, got.Records)
	}
	for _, r := range got.Records {
		if r.ActionID == "a-after" {
			t.Fatalf("Stage=before returned observe_after record %+v", r)
		}
	}
	sys, err := a.QueryRun(RunQuery{RunID: "canon-run", Actor: system.Value})
	if err != nil || sys.MatchedRecords != 2 {
		t.Fatalf("Actor=system matched %d (err %v), want 2", sys.MatchedRecords, err)
	}
}
