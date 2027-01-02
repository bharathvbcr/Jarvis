package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type stubDecideBackend struct {
	name     string
	provider string
	model    string
	priceRev string
	calls    atomic.Int32
	fn       func(ctx context.Context, q decide.Question) (decide.Answer, error)
}

func (s *stubDecideBackend) Name() string          { return s.name }
func (s *stubDecideBackend) Provider() string      { return s.provider }
func (s *stubDecideBackend) Model() string         { return s.model }
func (s *stubDecideBackend) PriceRevision() string { return s.priceRev }
func (s *stubDecideBackend) Serves(string) bool    { return true }
func (s *stubDecideBackend) Decide(ctx context.Context, q decide.Question) (decide.Answer, error) {
	s.calls.Add(1)
	return s.fn(ctx, q)
}

func TestJevDeciderSystemOneAndGeminiWire(t *testing.T) {
	t.Run("systemone_ok_multislot_invalid_and_auth", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Back","confidence":0.95},"risk":{"choice":"safe","confidence":0.88}},"usage":{"cost":0.0005}}`))
			case 1:
				// Out-of-set Rule-7 violation.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"DeleteAccount","confidence":0.99},"risk":{"choice":"safe","confidence":0.88}}}`))
			case 2:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
		}))
		defer srv.Close()

		b, err := newJevDecideBackend(DeciderBackendConfig{
			Name:     "local-jev",
			Kind:     DeciderKindJev,
			Provider: ProviderLocal,
			Model:    "qwen2.5-vl",
			Endpoint: srv.URL + "/v1/systemone",
			Wire:     DeciderWireSystemOne,
		}, nil, nil)
		if err != nil {
			t.Fatalf("newJevDecideBackend: %v", err)
		}

		q := decide.Question{
			Task:    "jarvis.assisted_recovery",
			Prompt:  "Pick safe target",
			Context: []byte("bank modal"),
			Slots: []decide.Slot{
				{Name: "action", Options: []string{"Back", "Dismiss"}},
				{Name: "risk", Options: []string{"safe", "risky"}},
			},
		}
		res, err := b.Decide(context.Background(), q)
		if err != nil {
			t.Fatalf("Decide(ok): %v", err)
		}
		if got := res.Slots["action"]; got.Value != "Back" || got.Reading != decide.Answered || got.Jev == nil || got.Jev.Probability != 0.95 {
			t.Fatalf("action slot = %+v, want answered Back with JevCalib 0.95", got)
		}
		if got := res.Slots["risk"]; got.Value != "safe" || got.Reading != decide.Answered || got.Jev == nil || got.Jev.Probability != 0.88 {
			t.Fatalf("risk slot = %+v, want answered safe with JevCalib 0.88", got)
		}

		// Out-of-set choice must be rejected by Rule-7 allowlist.
		mode.Store(1)
		res, err = b.Decide(context.Background(), q)
		if err != nil {
			t.Fatalf("Decide(out-of-set) err = %v, want nil with failed reading", err)
		}
		if got := res.Slots["action"]; got.Reading != decide.Failed || got.Detail != "unknown_choice" {
			t.Fatalf("Decide(out-of-set) reading = %+v, want failed/unknown_choice", got)
		}

		// 401 must return decide.ErrAuth.
		mode.Store(2)
		if _, err := b.Decide(context.Background(), q); !errors.Is(err, decide.ErrAuth) {
			t.Fatalf("Decide(401) = %v, want decide.ErrAuth", err)
		}
	})

	t.Run("gemini_wire", func(t *testing.T) {
		var sawKey string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawKey = r.Header.Get("x-goog-api-key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Dismiss","confidence":0.91}}}`))
		}))
		defer srv.Close()

		t.Setenv("TEST_JEV_GEMINI_KEY", "test-key-xyz")
		ledger, err := openCampaignLedger(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		b, err := newJevDecideBackend(DeciderBackendConfig{
			Name:     "gemini-jev",
			Kind:     DeciderKindJev,
			Provider: ProviderGemini,
			Model:    DiscoveryModel,
			Endpoint: srv.URL + "/v1beta/decisions",
			Wire:     DeciderWireGemini,
			KeyEnv:   "TEST_JEV_GEMINI_KEY",
		}, nil, ledger)
		if err != nil {
			t.Fatalf("newJevDecideBackend(gemini): %v", err)
		}
		res, err := b.Decide(context.Background(), decide.Question{
			Task:    "jarvis.assisted_recovery",
			Prompt:  "Dismiss?",
			Context: []byte("modal open"),
			Slots:   []decide.Slot{{Name: "action", Options: []string{"Back", "Dismiss"}}},
		})
		if err != nil {
			t.Fatalf("Decide(gemini): %v", err)
		}
		if got := res.Slots["action"]; got.Value != "Dismiss" || got.Reading != decide.Answered || sawKey != "test-key-xyz" {
			t.Fatalf("reading=%+v sawKey=%q", got, sawKey)
		}
	})
}

func TestLappiDeciderUnixSocket(t *testing.T) {
	// Keep socket path short to stay well within Unix sun_path limit. The
	// system's own folder can be long on macOS; Windows has no /tmp.
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	sockDir, err := os.MkdirTemp(base, "lappi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mode atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
				switch mode.Load() {
				case 0:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"Back","score":0.88,"conformal_set":["Back"]},"risk":{"value":"safe","score":0.92,"conformal_set":["safe"]}}}` + "\n"))
				case 1:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"noul":true},"risk":{"noul":true}}}` + "\n"))
				case 2:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"RawClick(10,20)","score":0.99},"risk":{"value":"safe","score":0.9}}}` + "\n"))
				}
			}(conn)
		}
	}()

	b, err := newLappiDecideBackend(DeciderBackendConfig{
		Name:   "local-lappi",
		Kind:   DeciderKindLappi,
		Model:  "lappi-small",
		Socket: sockPath,
	})
	if err != nil {
		t.Fatalf("newLappiDecideBackend: %v", err)
	}
	q := decide.Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "Recover",
		Slots: []decide.Slot{
			{Name: "action", Options: []string{"Back", "Dismiss"}},
			{Name: "risk", Options: []string{"safe", "risky"}},
		},
	}

	// Case 0: valid allowlisted choices with LappiCalib across multiple slots.
	res, err := b.Decide(context.Background(), q)
	if err != nil {
		t.Fatalf("lappi ok err = %v", err)
	}
	if got := res.Slots["action"]; got.Value != "Back" || got.Reading != decide.Answered || got.Lappi == nil || got.Lappi.Score != 0.88 {
		t.Fatalf("lappi action = %+v", got)
	}
	if got := res.Slots["risk"]; got.Value != "safe" || got.Reading != decide.Answered || got.Lappi == nil || got.Lappi.Score != 0.92 {
		t.Fatalf("lappi risk = %+v", got)
	}

	// Case 1: noul status abstains cleanly.
	mode.Store(1)
	res, err = b.Decide(context.Background(), q)
	if err != nil || res.Slots["action"].Value != "" || res.Slots["action"].Reading != decide.Abstained {
		t.Fatalf("lappi noul = (%+v, %v)", res.Slots["action"], err)
	}

	// Case 2: out-of-set choice rejected by Rule-7.
	mode.Store(2)
	res, err = b.Decide(context.Background(), q)
	if err != nil || res.Slots["action"].Reading != decide.Failed || res.Slots["action"].Detail != "unknown_choice" {
		t.Fatalf("lappi out-of-set = (%+v, %v), want failed/unknown_choice", res.Slots["action"], err)
	}
}

func TestDeciderRouterFallbackAndAuthDisable(t *testing.T) {
	primary := &stubDecideBackend{
		name:     "primary-auth-fail",
		provider: ProviderOpenRouter,
		model:    "m1",
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			return decide.Answer{Backend: "primary-auth-fail"}, decide.ErrAuth
		},
	}
	secondary := &stubDecideBackend{
		name:     "secondary-local",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			return decide.Answer{
				Backend: "secondary-local",
				Slots:   map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Dismiss"}},
			}, nil
		},
	}
	router := decide.NewRouter(primary, secondary)
	q := decide.Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "Recover",
		Slots:  []decide.Slot{{Name: "action", Options: []string{"Back", "Dismiss"}}},
	}

	res1, err := router.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 1: %v", err)
	}
	if res1.SlotBackend["action"] != "secondary-local" || res1.Slots["action"].Value != "Dismiss" {
		t.Fatalf("res1 = %+v, want secondary-local Dismiss", res1)
	}
	if primary.calls.Load() != 1 || secondary.calls.Load() != 1 {
		t.Fatalf("calls after 1st = primary:%d secondary:%d, want 1,1", primary.calls.Load(), secondary.calls.Load())
	}

	// Second call must skip auth-disabled primary completely.
	res2, err := router.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 2: %v", err)
	}
	if res2.SlotBackend["action"] != "secondary-local" {
		t.Fatalf("res2 = %+v", res2)
	}
	if primary.calls.Load() != 1 || secondary.calls.Load() != 2 {
		t.Fatalf("calls after 2nd = primary:%d secondary:%d, want 1,2", primary.calls.Load(), secondary.calls.Load())
	}
}

// A daily cap stops the backend it belongs to and nobody else, and every charge
// it allows still lands in the campaign ledger.
func TestPerBackendDailySpendCapIsolation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	calls := atomic.Int32{}
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Back","confidence":0.9}},"usage":{"cost":0.009}}`))
	}))
	defer paid.Close()
	campaign, err := openCampaignLedger(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	backend := func(name string, capUSD float64) *jevDecideBackend {
		t.Helper()
		auth, err := roleAuthorizer(ctx, root, RoleDecider, name, capUSD, campaign)
		if err != nil {
			t.Fatal(err)
		}
		b, err := newJevDecideBackend(DeciderBackendConfig{
			Name: name, Kind: DeciderKindJev, Provider: ProviderLocal, Model: "m", Endpoint: paid.URL + "/v1/systemone",
			InputUSDPerMTok: 1, OutputUSDPerMTok: 1, DailyCapUSD: capUSD,
		}, nil, auth)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	q := decide.Question{
		Task:   "jarvis.assisted_recovery",
		Prompt: "Recover",
		Slots:  []decide.Slot{{Name: "action", Options: []string{"Back"}}},
	}
	a, b := backend("a", 0.01), backend("b", 1)
	if res, err := a.Decide(ctx, q); err != nil || res.Slots["action"].Reading != decide.Answered || res.CostUSD != 0.009 {
		t.Fatalf("first decision = %+v, %v", res, err)
	}
	if res, err := a.Decide(ctx, q); err != nil || res.Slots["action"].Reading != decide.NotAsked || res.Slots["action"].NotAskedReason != decide.ReasonBudget {
		t.Fatalf("decision over the daily cap = %+v, %v", res, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("the capped backend sent %d requests, want 1", calls.Load())
	}
	if res, err := b.Decide(ctx, q); err != nil || res.Slots["action"].Reading != decide.Answered {
		t.Fatalf("unrelated backend blocked: %+v, %v", res, err)
	}
	report, err := InspectCampaignBudget(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if report.SpentNanoUSD != 18_000_000 || report.InFlightNanoUSD != 0 || len(report.Backends) != 2 {
		t.Fatalf("campaign report = %+v", report)
	}

	// A zero-cost local jev backend (no ledger) must also remain unaffected.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Back","confidence":0.9}}}`))
	}))
	defer srv.Close()
	localBackend, err := newJevDecideBackend(DeciderBackendConfig{
		Name:     "local-zero-cost",
		Kind:     DeciderKindJev,
		Provider: ProviderLocal,
		Model:    "qwen2.5-vl",
		Endpoint: srv.URL + "/v1/systemone",
	}, nil, nil)
	if err != nil {
		t.Fatalf("newJevDecideBackend local: %v", err)
	}
	res, err := localBackend.Decide(ctx, q)
	if err != nil || res.Slots["action"].Reading != decide.Answered || res.Slots["action"].Value != "Back" {
		t.Fatalf("localBackend Decide = (%+v, %v), want answered Back", res.Slots["action"], err)
	}
}

func TestAssistShadowIsolationAndEvidence(t *testing.T) {
	nodes := []computer.Node{
		{ID: "n1", Role: "button", Name: "Back", Enabled: true},
		{ID: "n2", Role: "button", Name: "Dismiss", Enabled: true},
	}
	a, entry, run, _ := newAssistTestApp(t, true, nodes)

	primary := &stubDecideBackend{
		name:     "primary-local",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			return decide.Answer{
				Backend: "primary-local",
				Slots:   map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Back"}},
			}, nil
		},
	}
	shadow := &stubDecideBackend{
		name:     "shadow-openrouter",
		provider: ProviderOpenRouter,
		model:    "google/gemini-2.5-flash",
		priceRev: catalogPriceRevision,
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			return decide.Answer{
				Backend: "shadow-openrouter",
				Slots:   map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Dismiss"}},
			}, nil
		},
	}
	var disagreed atomic.Bool
	a.assistDecider = func() *decide.Router {
		r := decide.NewRouter(primary)
		r.Shadow = shadow
		r.ShadowGrace = 500 * time.Millisecond
		r.OnDisagree = func(_, _ string, p, s decide.SlotReading) { disagreed.Store(true) }
		return r
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 5*time.Second, "assist completion", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
	})

	if !disagreed.Load() {
		t.Fatal("expected OnDisagree callback to fire when primary=Back and shadow=Dismiss")
	}
	// Shadow must NEVER emit an extra computer.Control.
	controls := run.sentControls()
	if len(controls) != 1 || controls[0].Kind != "assisted_action" || controls[0].Action.TargetID != "n1" {
		t.Fatalf("sent controls = %+v, want exactly 1 assisted_action control for n1", controls)
	}

	// Verify assistance.json records role, provider, model, price_revision, and shadow telemetry.
	raw, err := os.ReadFile(filepath.Join(entry.view.EvidenceDir, "assistance.json"))
	if err != nil {
		t.Fatalf("read assistance.json: %v", err)
	}
	var ev AssistanceEvidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("unmarshal assistance.json: %v", err)
	}
	if ev.Role != RoleDecider || ev.Provider != ProviderLocal || ev.Model != "qwen2.5-vl" || ev.PriceRevision != localPriceRevision {
		t.Fatalf("evidence identity = %+v", ev)
	}
	if ev.Primary.Value != "Back" || ev.Primary.Reading != decide.Answered {
		t.Fatalf("evidence primary = %+v, want answered Back", ev.Primary)
	}
	if ev.Shadow == nil || ev.Shadow.Value != "Dismiss" || ev.Shadow.Reading != decide.Answered {
		t.Fatalf("evidence shadow = %+v, want answered Dismiss", ev.Shadow)
	}
}

func TestAssistSlowShadowDoesNotBlockPrimaryDeadline(t *testing.T) {
	nodes := []computer.Node{
		{ID: "n1", Role: "button", Name: "Back", Enabled: true},
		{ID: "n2", Role: "button", Name: "Dismiss", Enabled: true},
	}
	a, _, run, _ := newAssistTestApp(t, true, nodes)

	var shadowCanceled atomic.Bool
	primary := &stubDecideBackend{
		name:     "fast-primary",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			return decide.Answer{
				Backend: "fast-primary",
				Slots:   map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Back"}},
			}, nil
		},
	}
	slowShadow := &stubDecideBackend{
		name:     "hung-shadow",
		provider: ProviderOpenRouter,
		model:    "slow-model",
		fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			select {
			case <-ctx.Done():
				shadowCanceled.Store(true)
				return decide.Answer{}, ctx.Err()
			case <-time.After(5 * time.Second):
				return decide.Answer{
					Backend: "hung-shadow",
					Slots:   map[string]decide.SlotReading{"action": {Reading: decide.Answered, Value: "Back"}},
				}, nil
			}
		},
	}
	var routerRef *decide.Router
	a.assistDecider = func() *decide.Router {
		r := decide.NewRouter(primary)
		r.Shadow = slowShadow
		r.ShadowGrace = 40 * time.Millisecond
		routerRef = r
		return r
	}

	start := time.Now()
	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 2*time.Second, "fast primary completion", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
	})
	elapsed := time.Since(start)

	if elapsed > 1*time.Second {
		t.Fatalf("assist blocked on slow shadow: elapsed=%v, want <1s", elapsed)
	}
	if len(run.sentControls()) != 1 {
		t.Fatalf("sentControls = %d, want 1", len(run.sentControls()))
	}
	// Give the canceled goroutine a tiny moment to observe ctx.Done() if needed.
	deadline := time.Now().Add(200 * time.Millisecond)
	for !shadowCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !shadowCanceled.Load() {
		t.Fatal("expected slow shadow context to be canceled after ShadowGrace")
	}
	if routerRef == nil || routerRef.ShadowErrors() < 1 {
		t.Fatalf("expected ShadowErrors >= 1, got %v", routerRef)
	}
}
