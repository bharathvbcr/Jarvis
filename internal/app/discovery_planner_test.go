package app

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// A model picks a point on the picture it was given. When an earlier line of the
// same answer changed the screen, that point must not press what moved there.
func TestStreamedClickMeansTheScreenTheModelSaw(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	moved := false
	provider := lineTurns(
		StreamLineTurn{Chunks: []string{"observe\n"}},
		StreamLineTurn{Chunks: []string{searchLine, "click 5 25\n", "x"}},
		StreamLineTurn{Chunks: []string{"ok\n"}},
	)
	provider.OnChunkYielded = func(turn, chunk int, _ string) {
		if turn == 1 && chunk == 0 && !moved {
			moved = true
			// Before Search runs, the buttons trade places under the point.
			desktop.mu.Lock()
			desktop.nodes[1].Bounds, desktop.nodes[2].Bounds = desktop.nodes[2].Bounds, desktop.nodes[1].Bounds
			desktop.mu.Unlock()
		}
	}
	r := newLineRun(t, desktop, provider, nil)
	if _, _, err := r.run(context.Background(), "search the member"); err != nil {
		t.Fatal(err)
	}
	got := desktop.acted()
	if len(got) != 2 || got[0].TargetID != "n-search" || got[1].TargetID != "n-search" {
		t.Fatalf("the click pressed something the model did not point at: %+v", got)
	}
}

// "click 5 25" may be the start of "click 5 250".
func TestACutOffLastLineIsNotRun(t *testing.T) {
	unfinished := strings.TrimSuffix(searchLine, "\n")
	for name, turn := range map[string]StreamLineTurn{
		"token limit":          {Chunks: []string{unfinished}, StopReason: llm.StopMaxTokens},
		"refusal":              {Chunks: []string{unfinished}, StopReason: llm.StopRefusal},
		"no reason given":      {Chunks: []string{unfinished}, StopReason: llm.StopOther},
		"the model's own stop": {Chunks: []string{unfinished}},
	} {
		t.Run(name, func(t *testing.T) {
			desktop := newFakeStreamingDesktop(t, false)
			provider := lineTurns(turn, StreamLineTurn{Chunks: []string{"ok\n"}})
			r := newLineRun(t, desktop, provider, nil)
			if _, _, err := r.run(context.Background(), "search the member"); err != nil {
				t.Fatal(err)
			}
			want := 0
			if turn.StopReason == "" {
				want = 1
			}
			if got := desktop.acted(); len(got) != want {
				t.Fatalf("actions = %+v, want %d", got, want)
			}
			history, err := json.Marshal(provider.Requests()[1].Messages)
			if err != nil {
				t.Fatal(err)
			}
			if told := strings.Contains(string(history), "ended before this line did"); told != (want == 0) {
				t.Fatalf("told = %v: %s", told, history)
			}
		})
	}
}

// The frame of a dropped answer was never delivered, so the retried one has to
// carry it again.
func TestAFrameLostWithItsAnswerIsSentAgain(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(
		StreamLineTurn{Chunks: []string{"observe\n", "x"}, DropAfterIdx: 2, DropErr: "unexpected EOF"},
		StreamLineTurn{Chunks: []string{"observe\n"}},
		StreamLineTurn{Chunks: []string{"ok\n"}},
	)
	r := newLineRun(t, desktop, provider, nil)
	if _, _, err := r.run(context.Background(), "look at the screen"); err != nil {
		t.Fatal(err)
	}
	requests := provider.Requests()
	images := 0
	for _, m := range requests[len(requests)-1].Messages {
		for _, block := range m.Content {
			if result, ok := block.(llm.ToolResultBlock); ok {
				for _, part := range result.Content {
					if part.Kind() == llm.KindImage {
						images++
					}
				}
			}
		}
	}
	if len(requests) != 3 || images != 1 {
		t.Fatalf("%d requests; the model was given %d images, want 1", len(requests), images)
	}
}

func TestLineCallIDsDifferBetweenRuns(t *testing.T) {
	id := func(run string) string {
		p := newLinePlanner(lineTurns(), &discoveryExecutor{session: computer.Session{RunID: run}}, strings.TrimSpace)
		s := &linePlannerStream{planner: p}
		if err := s.store(parsedLine{Raw: "observe"}, discoveryToolResult{}); err != nil {
			t.Fatal(err)
		}
		return string(s.calls[0].(llm.ToolCallBlock).ID)
	}
	first, resumed := id("run-1"), id("run-2")
	if first == resumed || len(first) > 40 {
		t.Fatalf("IDs %q and %q", first, resumed)
	}
}

func TestFrameGateSendsWhatItsSamplesMiss(t *testing.T) {
	grey := color.RGBA{100, 100, 100, 255}
	base := makeTestPNG(t, 1024, 640, grey, nil, grey)
	whole := image.Rect(0, 0, 1024, 640)
	offSample := image.Rect(0, 0, 1, 1)
	for name, next := range map[string]string{
		// The same luma as the grey, to within the threshold.
		"a change of hue":       makeTestPNG(t, 1024, 640, grey, &whole, color.RGBA{200, 57, 40, 255}),
		"a dot between samples": makeTestPNG(t, 1024, 640, grey, &offSample, color.RGBA{255, 255, 255, 255}),
	} {
		gate := newLumaFrameGate()
		o := computer.Observation{Screenshot: &computer.Screenshot{MIMEType: "image/png", Base64: base, Width: 1024, Height: 640}}
		formatDiscoveryObservationResult(o, gate)
		o.Screenshot.Base64 = next
		if res, diff := formatDiscoveryObservationResult(o, gate); !diff.Changed || len(res.Content) != 2 {
			t.Errorf("%s was withheld: %+v", name, diff)
		}
	}
}

// A plain command ends without a capability, so it cannot answer a contract.
func TestFastPathIsNotUsedWithAContract(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := lineTurns(StreamLineTurn{Chunks: []string{"ok\n"}})
	r := newLineRun(t, desktop, provider, nil)
	r.contract = true
	if _, fast, err := r.run(context.Background(), "press Search"); err != nil || fast.completed || len(provider.Requests()) != 1 {
		t.Fatalf("fast=%+v err=%v requests=%d", fast, err, len(provider.Requests()))
	}
	if got := desktop.acted(); len(got) != 0 {
		t.Fatalf("actions = %+v", got)
	}
}

type refusingProvider struct{ llm.Provider }

func (refusingProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, &transport.Error{Provider: "x", Status: 401}
}

func TestDiscoveryDeciderWithARefusedKeyIsLatched(t *testing.T) {
	var latch authLatch
	b := &llmDeciderBackend{name: "b", providerName: "x", model: "m", provider: refusingProvider{}, jsonMode: true}
	r := NewDeciderRouter(b)
	r.rejected = &latch
	ans, err := r.Route(context.Background(), DeciderQuestion{Slot: "risk", Prompt: "risk?", Options: []string{"safe", "risky"}})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if ans.Primary.Reading != DeciderUnavailable || ans.Primary.Detail != "auth" || !latch.has(backendAuthKey(b)) {
		t.Fatalf("primary = %+v, latched = %v", ans.Primary, latch.has(backendAuthKey(b)))
	}
}

// Nobody asked to supervise a catalog-routed read, so a missing control must end
// it, and the next task must go to the planner instead of failing the same way.
func TestCatalogRouteThatDriftsStopsAndIsRemembered(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_NO_TARGET", "1")
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	useVerifier(t, a, passingVerifier(t))
	entry := approvedBalance(t, a)
	id, err := a.Discover(DiscoveryRequest{Tenant: "browser-portal", Task: "run browser.known", PID: 1, Mode: computer.ModeDrive})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("the drifted run did not end by itself: %v", err)
	}
	if !strings.Contains(view.Error, "could not find one of its controls") || view.State.Phase == workflow.Completed {
		t.Fatalf("phase %s, error %q", view.State.Phase, view.Error)
	}
	if drifted, err := a.taskMemory.Drifted("browser-portal", entry); err != nil || !drifted {
		t.Fatalf("drifted = %v, %v", drifted, err)
	}
}
