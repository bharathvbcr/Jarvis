package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// Two stores on one file stand for two processes: they share no mutex.
func TestTaskMemoryKeepsEveryProcessesUpdates(t *testing.T) {
	root := t.TempDir()
	const each = 20
	var wg sync.WaitGroup
	for p := range 2 {
		wg.Go(func() {
			s := newTaskMemoryStore(root)
			for i := range each {
				if err := s.UpsertEntry(TaskMemoryEntry{CapabilityID: fmt.Sprintf("cap.%d.%d", p, i), Revision: "1"}, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	entries, err := newTaskMemoryStore(root).Entries()
	if err != nil || len(entries) != 2*each {
		t.Fatalf("%d entries survived, want %d (%v)", len(entries), 2*each, err)
	}
}

// Every update used to fail for good once the file had passed its read bound.
func TestTaskMemoryStaysReadableWhenItGrows(t *testing.T) {
	s := newTaskMemoryStore(t.TempDir())
	doc := taskMemoryDoc{SchemaVersion: taskMemorySchemaVersion, Entries: []TaskMemoryEntry{{CapabilityID: "cap", Revision: "1"}}}
	for i := range 20 {
		doc.Trajectories = append(doc.Trajectories, TrajectoryRecord{RunID: fmt.Sprintf("run-%02d", i), Task: strings.Repeat("x", 1<<20)})
	}
	if err := writeJSON(s.path, doc); err != nil { // as an earlier version left it
		t.Fatal(err)
	}
	if err := s.AppendTrajectory(TrajectoryRecord{RunID: "run-new", Task: "t"}, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Size() > maxTaskMemoryBytes {
		t.Fatalf("store is %d bytes, %v", info.Size(), err)
	}
	entries, err := s.Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
	recs, err := s.Trajectories()
	if err != nil || len(recs) < 10 || recs[len(recs)-1].RunID != "run-new" || recs[len(recs)-2].RunID != "run-19" {
		t.Fatalf("%d trajectories, %v", len(recs), err)
	}
}

// The two Apps stand for a workbench and a second process on one checkout.
func TestReplayTelemetryFromTwoProcessesIsNotLost(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	b, err := New(t.Context(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p, err := a.Compile(filepath.Join(root, "examples", "balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{Tenant: "north", CapabilityID: entry.ID, Revision: entry.Revision, CapabilitySHA256: entry.SHA256}, nil); err != nil {
		t.Fatal(err)
	}
	const each = 10
	var wg sync.WaitGroup
	for _, app := range []*App{a, b} {
		wg.Go(func() {
			for range each {
				if _, err := app.RecordReplayTelemetry(p, true, true, 0, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	st := a.storedStability(entry.ID, entry.Revision, entry.SHA256)
	if st == nil || st.Runs != 2*each {
		t.Fatalf("stability %+v, want %d runs", st, 2*each)
	}
}

func TestMatchTrajectoriesRanksFiltersAndBounds(t *testing.T) {
	s := newTaskMemoryStore(t.TempDir())
	balanceFP := FingerprintFromObservation(&computer.Observation{
		Surface: computer.OSWindowSurface(computer.Window{Title: "North Bank"}),
		Nodes: []computer.Node{
			{Role: "text_field", Name: "Member ID", Enabled: true},
			{Role: "button", Name: "Lookup", Enabled: true},
			{Role: "label", Name: "Balance", Enabled: true},
		},
	}, nil)
	otherFP := FingerprintFromObservation(&computer.Observation{
		Surface: computer.OSWindowSurface(computer.Window{Title: "Settings"}),
		Nodes:   []computer.Node{{Role: "button", Name: "Save", Enabled: true}},
	}, nil)
	steps := []workflow.Step{
		{Kind: "set_value", Target: "member_id"},
		{Kind: "press", Target: "lookup"},
		{Kind: "extract", Target: "balance"},
	}
	targets := map[string]workflow.Selector{
		"member_id": {Role: "text_field", Name: "Member ID"},
		"lookup":    {Role: "button", Name: "Lookup"},
		"balance":   {Role: "label", Name: "Balance"},
	}

	records := []TrajectoryRecord{
		// Unrelated tenant: must be excluded.
		{
			RunID: "other-tenant", Tenant: "south", Application: "bank-demo",
			Task: "Check member account balance", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: balanceFP,
			RecordedAt: "2027-01-02T10:00:00Z",
		},
		// Unrelated app: must be excluded.
		{
			RunID: "other-app", Tenant: "north", Application: "other-app",
			Task: "Check member account balance", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: balanceFP,
			RecordedAt: "2027-01-02T10:00:00Z",
		},
		// Unrelated task & no fingerprint match: must be excluded.
		{
			RunID: "unrelated-task", Tenant: "north", Application: "bank-demo",
			Task: "Export quarterly PDF statement", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: otherFP,
			RecordedAt: "2027-01-02T10:00:00Z",
		},
		// Exact task + fingerprint + failed (older than succeeded).
		{
			RunID: "exact-failed", Tenant: "north", Application: "bank-demo",
			Task: "Check member account balance", Succeeded: false, FailureReason: "Lookup button moved",
			Steps: steps, Targets: targets, WindowFingerprint: balanceFP,
			RecordedAt: "2027-01-02T09:00:00Z",
		},
		// Exact task + fingerprint + succeeded (older).
		{
			RunID: "exact-ok-old", Tenant: "north", Application: "bank-demo",
			Task: "Check member account balance", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: balanceFP,
			RecordedAt: "2027-01-02T08:00:00Z",
		},
		// Exact task + fingerprint + succeeded (newest -> #1).
		{
			RunID: "exact-ok-new", Tenant: "north", Application: "bank-demo",
			Task: "Check member account balance", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: balanceFP,
			RecordedAt: "2027-01-02T09:30:00Z",
		},
		// Partial overlap, lower rank -> #4 (dropped by limit=3).
		{
			RunID: "partial-ok", Tenant: "north", Application: "bank-demo",
			Task: "Inspect account history and balance", Succeeded: true,
			Steps: steps, Targets: targets, WindowFingerprint: otherFP,
			RecordedAt: "2027-01-02T09:45:00Z",
		},
	}
	for _, rec := range records {
		if err := s.AppendTrajectory(rec, nil); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.MatchTrajectories("north", "bank-demo", "Check member account balance", balanceFP, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("matched %d trajectories, want 3: %+v", len(got), got)
	}
	wantOrder := []string{"exact-ok-new", "exact-ok-old", "exact-failed"}
	for i, want := range wantOrder {
		if got[i].RunID != want {
			t.Fatalf("got[%d].RunID = %q, want %q (full order: %q, %q, %q)", i, got[i].RunID, want, got[0].RunID, got[1].RunID, got[2].RunID)
		}
	}
}

func TestFormatTrajectoryPromptContextScrubsAndCapsBytes(t *testing.T) {
	clean := func(s string) string {
		return redactWatched(s, []string{"SECRET-9999", "M-1001"})
	}
	recs := []TrajectoryRecord{
		{
			Task:      "Lookup balance for M-1001",
			Succeeded: true,
			Targets: map[string]workflow.Selector{
				"member_id": {Role: "text_field", Name: "Member ID"},
				"lookup":    {Role: "button", Name: "Lookup"},
				"balance":   {Role: "label", Name: "Balance"},
			},
			Steps: []workflow.Step{
				{Kind: "set_value", Target: "member_id"},
				{Kind: "press", Target: "lookup"},
				{Kind: "extract", Target: "balance"},
			},
		},
		{
			Task:          "Retry lookup with SECRET-9999",
			Succeeded:     false,
			FailureReason: "control missing for SECRET-9999",
			Targets: map[string]workflow.Selector{
				"lookup": {Role: "button", Name: "Find Member"},
			},
			Steps: []workflow.Step{
				{Kind: "press", Target: "lookup"},
			},
		},
	}

	out := formatTrajectoryPromptContext(recs, 1024, clean)
	if out == "" {
		t.Fatal("expected non-empty trajectory prompt section")
	}
	if strings.Contains(out, "SECRET-9999") || strings.Contains(out, "M-1001") {
		t.Fatalf("sensitive value leaked into trajectory prompt: %q", out)
	}
	for _, want := range []string{`[succeeded]`, `set_value("Member ID")`, `press("Lookup")`, `extract("Balance")`, `[failed: control missing for`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in formatted trajectory prompt:\n%s", want, out)
		}
	}

	capped := formatTrajectoryPromptContext(recs, 180, clean)
	if len(capped) > 180 {
		t.Fatalf("capped prompt length = %d, want <= 180", len(capped))
	}
	if strings.Contains(capped, "SECRET-9999") || strings.Contains(capped, "M-1001") {
		t.Fatalf("sensitive value leaked in capped prompt: %q", capped)
	}
}

func TestDiscoveryInitialPromptIncludesTrajectoryHints(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if err := a.taskMemory.AppendTrajectory(TrajectoryRecord{
		RunID:       "prior-1",
		Tenant:      "north",
		Application: "bank-demo",
		Task:        "Check member balance",
		Succeeded:   true,
		Targets: map[string]workflow.Selector{
			"member_id": {Role: "text_field", Name: "Member ID"},
			"lookup":    {Role: "button", Name: "Lookup"},
		},
		Steps: []workflow.Step{
			{Kind: "set_value", Target: "member_id"},
			{Kind: "press", Target: "lookup"},
		},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.AppendTrajectory(TrajectoryRecord{
		RunID:       "other-tenant",
		Tenant:      "south",
		Application: "bank-demo",
		Task:        "Check member balance",
		Succeeded:   true,
		Targets:     map[string]workflow.Selector{"secret": {Role: "button", Name: "SouthOnlyButton"}},
		Steps:       []workflow.Step{{Kind: "press", Target: "secret"}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	provider := NewStreamLineReplayProvider(StreamLineFixture{
		Models: []string{DiscoveryModel},
		Turns:  []StreamLineTurn{{Chunks: []string{"Done."}}},
	})
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	clean := func(s string) string { return redactWatched(s, []string{"M-SECRET"}) }
	exec := &discoveryExecutor{
		binding: tenantBinding{
			Profile: Profile{Tenant: "north", Application: "bank-demo"},
			Policy:  PolicyDocument{},
		},
		mode:  computer.ModeDryRun,
		clean: clean,
	}
	lines := newLinePlanner(provider, exec, clean)
	trajCtx := a.trajectoryPromptContext("north", "bank-demo", clean("Check member balance for M-SECRET"), UIFingerprint{}, clean)
	_, _, err = runDiscoveryTask(context.Background(), discoveryTask{
		text:         "Check member balance for M-SECRET",
		model:        DiscoveryModel,
		exec:         exec,
		planner:      lines,
		trajectories: trajCtx,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("runDiscoveryTask: %v", err)
	}
	reqs := provider.Requests()
	if len(reqs) == 0 || len(reqs[0].Messages) == 0 {
		t.Fatalf("expected at least one planner request, got %d", len(reqs))
	}
	prompt := reqs[0].Messages[0].Text()
	if !strings.Contains(prompt, "Prior task trajectories") || !strings.Contains(prompt, `press("Lookup")`) {
		t.Fatalf("initial discovery prompt missing trajectory hint:\n%s", prompt)
	}
	if strings.Contains(prompt, "SouthOnlyButton") {
		t.Fatalf("unrelated tenant trajectory leaked into prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "M-SECRET") {
		t.Fatalf("sensitive value leaked into initial discovery prompt:\n%s", prompt)
	}
}
