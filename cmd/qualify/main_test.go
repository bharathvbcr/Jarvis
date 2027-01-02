package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func TestExactReliabilityBound(t *testing.T) {
	if got := lowerBound(20, 20); math.Abs(got-.8608916593) > 1e-9 {
		t.Fatalf("wrong20/20bound %.12f", got)
	}
	if lowerBound(0, 20) != 0 || lowerBound(19, 20) >= lowerBound(20, 20) {
		t.Fatal("incorrect mixed-case bound")
	}
}

func completeReport() report {
	r := report{Mode: "fresh_process", Scenario: "balance", RequestedPerTenant: 20, Tenants: []string{"north", "south"}}
	for _, tenant := range r.Tenants {
		for index := 1; index <= 20; index++ {
			r.Results = append(r.Results, result{RunID: fmt.Sprintf("%s-%d", tenant, index), Tenant: tenant, Index: index, Attempted: true, Outcome: "passed", Phase: workflow.Completed, Verdict: "passed", OracleVerified: true})
		}
	}
	return r
}
func TestQualificationRequiresBothTenantsUniqueRunsAndCompleteEvidence(t *testing.T) {
	r := completeReport()
	summarize(&r)
	if !r.Qualified || !r.MatrixComplete || r.ByTenant["north"].Passed != 20 {
		t.Fatalf("complete report rejected: %+v", r)
	}
	cases := []struct {
		name   string
		change func(*report)
	}{
		{"single tenant", func(r *report) { r.Tenants = r.Tenants[:1]; r.Results = r.Results[:20] }},
		{"same process", func(r *report) { r.Mode = "same_process" }},
		{"missing attempt", func(r *report) { r.Results = r.Results[:39] }},
		{"duplicate index", func(r *report) { r.Results[39].Index = 1 }},
		{"duplicate run", func(r *report) { r.Results[39].RunID = r.Results[0].RunID }},
		{"unexpected tenant", func(r *report) { r.Results[39].Tenant = "other" }},
		{"unexamined oracle", func(r *report) { r.Results[39].OracleVerified = false }},
		{"reported success without execution", func(r *report) { r.Results[39].Attempted = false }},
		{"fault campaign", func(r *report) { r.Scenario = "commit-noop" }},
		{"blocked attempt", func(r *report) { r.Results[39].Outcome = "blocked" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := completeReport()
			tc.change(&r)
			summarize(&r)
			if r.Qualified {
				t.Fatal("incomplete/malformed campaign promoted")
			}
		})
	}
}
func TestValidateOptionsRejectsAmbiguousAttachmentAndDuplicateTenants(t *testing.T) {
	for _, tc := range []struct {
		tenants, scenario, oracle string
		pid                       uint
	}{
		{"north,north", "balance", "", 0}, {"north,south", "balance", "state.json", 1},
		{"north", "balance", "", 1}, {"north", "commit-noop", "state.json", 1}, {"north", "unknown", "", 0},
	} {
		if _, err := validateOptions(20, tc.tenants, tc.scenario, tc.pid, tc.oracle, time.Minute); err == nil {
			t.Fatalf("invalid options accepted: %+v", tc)
		}
	}
	if _, err := validateOptions(20, "north", "balance", 123, "state.json", time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"session-expired", "visual-click", "crash-after-commit", "uncertain-delivery"} {
		if _, err := validateOptions(1, "north", scenario, 0, "", time.Minute); err != nil {
			t.Fatalf("scenario %q was rejected: %v", scenario, err)
		}
	}
}
func TestUnexaminedOracleAndStatusCannotPass(t *testing.T) {
	v := app.RunView{Finished: true, State: workflow.State{Phase: workflow.Completed}}
	if got := classify(v, "passed", "", os.ErrNotExist); got != "blocked" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "transport failed", nil); got != "blocked" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "", oracleMismatch{"changed state"}); got != "failed" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "", nil); got != "passed" {
		t.Fatal(got)
	}
}
func TestReportPreservesFailureAndRefusesExistingPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "report.json")
	r := completeReport()
	r.Results[0].Outcome = "blocked"
	r.Results[0].Error = "cancelled"
	summarize(&r)
	if err := reserveReport(p, r); err != nil {
		t.Fatal(err)
	}
	if err := reserveReport(p, report{}); err == nil {
		t.Fatal("existing report overwritten")
	}
	if err := save(p, r); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var got report
	if err = json.Unmarshal(raw, &got); err != nil || got.Qualified || got.Results[0].Error != "cancelled" {
		t.Fatalf("failed record lost: %v", err)
	}
	info, err := os.Stat(p)
	// Windows has no owner-only mode bits: a writable file always reads 0666.
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("report mode: %v %v", info, err)
	}
}

type waitingHost struct {
	controls []string
	waited   bool
	view     app.RunView
	getError error
}

func (h *waitingHost) Get(string) (app.RunView, error) { return h.view, h.getError }
func (h *waitingHost) Control(_ context.Context, _ string, c computer.Control) error {
	h.controls = append(h.controls, c.Kind)
	return nil
}
func (h *waitingHost) Wait(ctx context.Context, _ string) (app.RunView, error) {
	h.waited = true
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 8*time.Second {
		return h.view, errors.New("missing bounded cleanup deadline")
	}
	return h.view, context.DeadlineExceeded
}
func TestCancelledTrialHasOneBoundedCleanupWithoutRetry(t *testing.T) {
	h := &waitingHost{view: app.RunView{State: workflow.State{Phase: workflow.Observing}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, _, err := waitTrialWithApproval(ctx, h, "run", nil, expectedForm{})
	if !errors.Is(err, context.Canceled) || !h.waited || len(h.controls) != 1 || h.controls[0] != "cancel" || time.Since(start) > time.Second {
		t.Fatalf("unbounded/repeated cancellation: %+v %v", h, err)
	}
}
func TestDeniedPostCommitFaultIsNotMarkedReached(t *testing.T) {
	status := "Creation did not complete"
	records := []computer.Record{{Observation: &computer.Observation{Complete: true, Nodes: []computer.Node{{Name: "Status", Role: "text_field", Value: &status}}}}}
	if faultReached("commit-noop", records, true) || faultReached("crash-after-commit", nil, true) {
		t.Fatal("denial was reported as post-commit execution")
	}
	if !faultReached("denial", nil, true) {
		t.Fatal("actual denial was lost")
	}
}
func TestOracleDetectsSuccessfulUIWithChangedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	raw := `{"schema_version":1,"tenant":"north","revision":0,"members":[{"id":"M-1001","name":"Alex Morgan","currency":"USD","balance_cents":125000,"subaccounts":[]},{"id":"M-1002","name":"Jordan Lee","currency":"USD","balance_cents":84050,"subaccounts":[]}]}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if faultErr, _ := scenarioOracles(path, "north", "balance", false); faultErr != nil {
		t.Fatal(faultErr)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"tenant":"north","revision":1,"members":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if faultErr, _ := scenarioOracles(path, "north", "balance", false); faultErr == nil {
		t.Fatal("changed backing state accepted independently of UI acknowledgment")
	}
}

func TestValidateLinuxSessionAcceptsX11AndWaylandOnly(t *testing.T) {
	for _, valid := range []string{"x11", "wayland", "Wayland", " X11 "} {
		if err := validateLinuxSession("linux", valid); err != nil {
			t.Fatalf("expected %q to be accepted on linux, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "tty", "mir", "headless"} {
		if err := validateLinuxSession("linux", invalid); err == nil {
			t.Fatalf("expected %q to be rejected on linux", invalid)
		}
	}
	if err := validateLinuxSession("windows", ""); err != nil {
		t.Fatalf("non-linux host should not require XDG_SESSION_TYPE: %v", err)
	}
	if err := validateLinuxSession("darwin", ""); err != nil {
		t.Fatalf("darwin host should not require XDG_SESSION_TYPE: %v", err)
	}
}

func TestQualificationBackendComesOnlyFromTheBrokerProbe(t *testing.T) {
	probe := func(raw string) app.Diagnostic { return app.Diagnostic{Broker: json.RawMessage(raw)} }
	for _, tc := range []struct {
		name, raw, backend, state string
	}{
		{"wayland", `{"screen_capture":{"backend":"xdg_portal_pipewire","state":"available"}}`, "xdg_portal_pipewire", "available"},
		{"windows", `{"screen_capture":{"backend":"wgc_d3d11","state":"available"}}`, "wgc_d3d11", "available"},
		{"pinned windows", `{"screen_capture":{"backend":"gdi_print_window","state":"not_tested"}}`, "gdi_print_window", "not_tested"},
		{"no probe", "", "", ""},
		{"malformed", "{", "", ""},
	} {
		if backend, state := brokerCapture(probe(tc.raw)); backend != tc.backend || state != tc.state {
			t.Errorf("%s: brokerCapture = %q, %q; want %q, %q", tc.name, backend, state, tc.backend, tc.state)
		}
	}
}

func TestWaylandQualificationRequiresABrokerThatReportsThePortalBackend(t *testing.T) {
	probe := func(raw string) app.Diagnostic { return app.Diagnostic{Broker: json.RawMessage(raw)} }
	// What the pinned X11-only broker answers in a Wayland session.
	pinned := probe(`{"session":"x11","screen_capture":{"backend":"x11_get_image","state":"unavailable"}}`)
	portal := probe(`{"session":"wayland","screen_capture":{"backend":"xdg_portal_pipewire","state":"available"}}`)
	portalDown := probe(`{"session":"wayland","screen_capture":{"backend":"xdg_portal_pipewire","state":"unavailable"}}`)
	for name, diag := range map[string]app.Diagnostic{"pinned": pinned, "portal down": portalDown, "no probe": {}} {
		if err := requireSessionBackend("linux", "wayland", diag); err == nil {
			t.Errorf("%s: Wayland qualification was admitted without an available portal backend", name)
		}
	}
	if err := requireSessionBackend("linux", " Wayland ", portal); err != nil {
		t.Errorf("available portal backend was refused: %v", err)
	}
	if err := requireSessionBackend("linux", "x11", pinned); err != nil {
		t.Errorf("X11 session was refused: %v", err)
	}
}

func TestApplyStabilityToCatalogWiresQualifyReport(t *testing.T) {
	root := t.TempDir()
	rawCap, err := os.ReadFile(filepath.Join("..", "..", "examples", "balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "examples"), 0o700); err != nil {
		t.Fatal(err)
	}
	capPath := filepath.Join(root, "examples", "balance.json")
	if err := os.WriteFile(capPath, rawCap, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(context.Background(), app.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	p, err := a.Compile(capPath)
	if err != nil {
		t.Fatal(err)
	}
	e, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PromoteCatalogInteractive(e.ID, e.Revision); err != nil {
		t.Fatal(err)
	}

	r := completeReport()
	summarize(&r)
	if err := applyStabilityToCatalog(a, "balance", r); err != nil {
		t.Fatalf("applyStabilityToCatalog: %v", err)
	}

	got, err := a.Catalog().Get(e.ID, e.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stability == nil || got.Stability.Runs != 40 || got.Stability.SuccessRate != 1.0 || got.Stability.FirstAttemptRate != 1.0 {
		t.Fatalf("unexpected persisted qualify stability: %#v", got.Stability)
	}
}

func TestSummarizeLatencyPercentilesDeterministic(t *testing.T) {
	// Empty / unattempted report has nil LatencyPercentiles.
	empty := report{Mode: "fresh_process", Scenario: "balance", RequestedPerTenant: 1, Tenants: []string{"north"}}
	summarize(&empty)
	if empty.LatencyPercentiles != nil {
		t.Fatalf("expected nil percentiles for empty report, got %+v", empty.LatencyPercentiles)
	}

	// Single-trial report has identical p50/p95/p99 and >=95% phase attribution.
	single := report{
		Mode:               "fresh_process",
		Scenario:           "balance",
		RequestedPerTenant: 1,
		Tenants:            []string{"north"},
		Results: []result{
			{
				RunID:          "north-1",
				Tenant:         "north",
				Index:          1,
				Attempted:      true,
				Outcome:        "passed",
				Phase:          workflow.Completed,
				Verdict:        "passed",
				OracleVerified: true,
				LatencyMillis:  1000,
				Timings: &trialTimings{
					StartupMillis:                200,
					WorkflowMillis:               620,
					ObservationMillis:            500,
					ResolutionMillis:             20,
					DispatchMillis:               100,
					DevCouncilVerificationMillis: 120,
					OracleMillis:                 20,
					VerificationMillis:           140,
					TeardownMillis:               30,
				},
			},
		},
	}
	summarize(&single)
	if single.LatencyPercentiles == nil {
		t.Fatal("expected percentiles for single-trial report")
	}
	wantSingle := latencyPercentiles{P50Millis: 1000, P95Millis: 1000, P99Millis: 1000}
	if single.LatencyPercentiles.Total != wantSingle {
		t.Fatalf("single total=%+v, want %+v", single.LatencyPercentiles.Total, wantSingle)
	}
	tm := single.Results[0].Timings
	attributed := tm.StartupMillis + tm.ObservationMillis + tm.ResolutionMillis + tm.DispatchMillis + tm.VerificationMillis + tm.TeardownMillis
	if float64(attributed)/float64(single.Results[0].LatencyMillis) < 0.95 {
		t.Fatalf("phase attribution %d/%d < 95%%", attributed, single.Results[0].LatencyMillis)
	}

	// 40-trial report: nearest-rank indices for N=40 are p50=20th (idx 19), p95=38th (idx 37), p99=40th (idx 39).
	r := completeReport()
	for i := range r.Results {
		v := int64(40 - i) // reverse order to verify sorting
		r.Results[i].LatencyMillis = v * 100
		r.Results[i].Timings = &trialTimings{
			StartupMillis:      v * 10,
			WorkflowMillis:     v * 65,
			ObservationMillis:  v * 50,
			ResolutionMillis:   v * 5,
			DispatchMillis:     v * 10,
			VerificationMillis: v * 15,
			TeardownMillis:     v * 8,
		}
	}
	summarize(&r)
	lp := r.LatencyPercentiles
	if lp == nil {
		t.Fatal("expected percentiles for 40-trial report")
	}
	check := func(name string, got latencyPercentiles, mult int64) {
		t.Helper()
		want := latencyPercentiles{P50Millis: 20 * mult, P95Millis: 38 * mult, P99Millis: 40 * mult}
		if got != want {
			t.Fatalf("%s=%+v, want %+v", name, got, want)
		}
	}
	check("total", lp.Total, 100)
	check("startup", lp.Startup, 10)
	check("observation", lp.Observation, 50)
	check("resolution", lp.Resolution, 5)
	check("dispatch", lp.Dispatch, 10)
	check("verification", lp.Verification, 15)
	check("teardown", lp.Teardown, 8)
}

// Zeros of trials and phases that never ran would make a failing campaign look
// fast.
func TestLatencyPercentilesLeaveOutWhatNeverRan(t *testing.T) {
	lp := summarizeLatencyPercentiles([]result{
		{Attempted: true, Outcome: "blocked", LatencyMillis: 1, Timings: &trialTimings{StartupMillis: 1}}, // refused at Start
		{RunID: "a", Attempted: true, Outcome: "failed", LatencyMillis: 500, Timings: &trialTimings{StartupMillis: 100}},
		{RunID: "b", Attempted: true, Outcome: "passed", LatencyMillis: 1000, Timings: &trialTimings{StartupMillis: 200, ObservationMillis: 600, VerificationMillis: 90}},
	})
	if lp == nil || lp.Total.P50Millis != 500 || lp.Startup.P50Millis != 100 || lp.Observation.P50Millis != 600 || lp.Verification.P50Millis != 90 || lp.Dispatch.P50Millis != 0 {
		t.Fatalf("%+v", lp)
	}
	if lp = summarizeLatencyPercentiles([]result{{Attempted: true, LatencyMillis: 1}}); lp != nil {
		t.Fatalf("no trial ran: %+v", lp)
	}
}

func TestQualificationReportBackwardCompatibleWithSchemaV3(t *testing.T) {
	raw, err := os.ReadFile("../../evidence/macos-guard-partition-40.json")
	if err != nil {
		t.Fatalf("read v3 fixture: %v", err)
	}
	var got report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal v3 report: %v", err)
	}
	if got.SchemaVersion != 3 {
		t.Fatalf("expected v3 fixture schema_version=3, got %d", got.SchemaVersion)
	}
	if len(got.Results) != 40 {
		t.Fatalf("expected 40 results in v3 fixture, got %d", len(got.Results))
	}
	if got.Results[0].Timings != nil {
		t.Fatalf("expected nil timings on v3 fixture result, got %+v", got.Results[0].Timings)
	}
	summarize(&got)
	if got.LatencyPercentiles == nil || got.LatencyPercentiles.Total.P50Millis <= 0 {
		t.Fatalf("expected total latency percentiles from v3 fixture, got %+v", got.LatencyPercentiles)
	}
}

func TestTrialRungsAndRecoveriesReachTheCatalog(t *testing.T) {
	observed := func(target string, tried int, rung *int) computer.Record {
		return computer.Record{Kind: "event", Event: &workflow.Event{Kind: "observed", Observation: workflow.Observation{Complete: true, Matches: 1, Target: target, StrategyIndex: tried, LadderRung: rung}}}
	}
	compiled := 2
	rungs, recoveries := app.RungCounts([]computer.Record{
		observed("member_id", 0, nil),
		{Kind: "action_started", ActionID: "r1:s1", RecoveryID: "dismiss_session_notice"},
		// Learned hints tried the third reviewed rung first.
		observed("balance_field", 0, &compiled),
	})
	if len(rungs) != 2 || rungs[0] != 0 || rungs[1] != 2 || recoveries != 1 {
		t.Fatalf("RungCounts = %v, %d; want [0 2], 1", rungs, recoveries)
	}
	raw, err := json.Marshal(report{Passed: 2, FirstAttemptSuccesses: 2, Results: []result{
		{Outcome: "passed", Recoveries: recoveries, RungIndexes: rungs},
		{Outcome: "passed", RungIndexes: []int{0, 0}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	stability, err := catalog.ParseQualifyReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	if stability.MeanRungIndex != 0.5 || stability.RecoveriesPerRun != 0.5 {
		t.Fatalf("unexpected stability: %+v", stability)
	}
}

func TestOnlyAnUnlinkedEngineDoesNotStopACampaign(t *testing.T) {
	check := func(id, status string) app.DiagnosticCheck {
		return app.DiagnosticCheck{ID: id, Label: id, Scope: app.DiagnosticScopeCore, Status: status}
	}
	unlinked := app.Diagnostic{Gusset: "not_linked", Checks: []app.DiagnosticCheck{check("gusset", app.DiagnosticStatusFail), check("binaries", app.DiagnosticStatusPass)}}
	if err := hostReady(unlinked); err != nil {
		t.Fatal(err)
	}
	broken := unlinked
	broken.Checks = append([]app.DiagnosticCheck{check("broker_probe", app.DiagnosticStatusFail)}, broken.Checks...)
	if err := hostReady(broken); err == nil || !strings.Contains(err.Error(), "broker_probe") {
		t.Fatalf("a failed broker probe passed: %v", err)
	}
	faulty := app.Diagnostic{Gusset: "failed: panic", Checks: []app.DiagnosticCheck{check("gusset", app.DiagnosticStatusFail)}}
	if hostReady(faulty) == nil || hostReady(app.Diagnostic{}) == nil {
		t.Fatal("a failed self-test, or a report without checks, passed")
	}
}

func TestLatencyBudgetChecksAndValidation(t *testing.T) {
	t.Run("negative_budgets_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			b    latencyBudgets
			want string
		}{
			{"p50", latencyBudgets{MaxP50Millis: -1}, "--max-p50-ms"},
			{"p95", latencyBudgets{MaxP95Millis: -10}, "--max-p95-ms"},
			{"obs_p95", latencyBudgets{MaxObservationP95Millis: -5}, "--max-observation-p95-ms"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := validateLatencyBudgets(tc.b)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("validateLatencyBudgets(%+v) = %v, want error containing %q", tc.b, err, tc.want)
				}
			})
		}
	})

	pct := &phasePercentiles{
		Total:       latencyPercentiles{P50Millis: 4500, P95Millis: 5200, P99Millis: 5400},
		Observation: latencyPercentiles{P50Millis: 800, P95Millis: 1200, P99Millis: 1500},
	}

	t.Run("zero_budgets_disabled", func(t *testing.T) {
		if err := checkLatencyBudgets(pct, latencyBudgets{}); err != nil {
			t.Fatalf("zero budgets returned error: %v", err)
		}
		if err := checkLatencyBudgets(nil, latencyBudgets{}); err != nil {
			t.Fatalf("zero budgets with nil percentiles returned error: %v", err)
		}
	})

	t.Run("within_or_equal_to_budget_passes", func(t *testing.T) {
		if err := checkLatencyBudgets(pct, latencyBudgets{
			MaxP50Millis:            4500,
			MaxP95Millis:            5200,
			MaxObservationP95Millis: 1200,
		}); err != nil {
			t.Fatalf("exact boundary budgets failed: %v", err)
		}
		if err := checkLatencyBudgets(pct, latencyBudgets{
			MaxP50Millis:            7000,
			MaxP95Millis:            9000,
			MaxObservationP95Millis: 3000,
		}); err != nil {
			t.Fatalf("within-budget percentiles failed: %v", err)
		}
	})

	t.Run("nil_percentiles_with_budget_fails", func(t *testing.T) {
		err := checkLatencyBudgets(nil, latencyBudgets{MaxP50Millis: 5000})
		if err == nil || !strings.Contains(err.Error(), "no latency percentiles") {
			t.Fatalf("expected nil-percentiles error, got %v", err)
		}
	})

	t.Run("breaches_report_all_exceeded_thresholds", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			b     latencyBudgets
			wants []string
		}{
			{"p50", latencyBudgets{MaxP50Millis: 4000}, []string{"total p50_ms=4500", "--max-p50-ms=4000"}},
			{"p95", latencyBudgets{MaxP95Millis: 5000}, []string{"total p95_ms=5200", "--max-p95-ms=5000"}},
			{"obs_p95", latencyBudgets{MaxObservationP95Millis: 1000}, []string{"observation p95_ms=1200", "--max-observation-p95-ms=1000"}},
			{"all", latencyBudgets{MaxP50Millis: 4000, MaxP95Millis: 5000, MaxObservationP95Millis: 1000}, []string{"--max-p50-ms=4000", "--max-p95-ms=5000", "--max-observation-p95-ms=1000"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := checkLatencyBudgets(pct, tc.b)
				if err == nil {
					t.Fatalf("expected breach error for %+v", tc.b)
				}
				for _, want := range tc.wants {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q missing %q", err.Error(), want)
					}
				}
			})
		}
	})
}
