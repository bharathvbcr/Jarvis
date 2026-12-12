package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func serveRequests(t *testing.T, a *App, reqs []serve.Request) map[string]serve.Response {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	if err := enc.Encode(serve.Request{
		ID:     "hello",
		Op:     "hello",
		Params: json.RawMessage(`{"protocol":1,"host":"frame-decouple-test"}`),
	}); err != nil {
		t.Fatal(err)
	}
	for _, req := range reqs {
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
	return byID
}

func TestOmitScreenshotStripsWithoutMutatingLiveOrViewObservation(t *testing.T) {
	a, e := costEntry(t, 5, 32<<10)
	viewBase64 := e.view.Observation.Screenshot.Base64

	// Attach a live source with its own screenshot.
	liveObs := costObservation("live-obs", costFrame(32<<10, 7), 4)
	liveBase64 := liveObs.Screenshot.Base64
	e.liveSource = &sharedLive{Obs: liveObs}

	resps := serveRequests(t, a, []serve.Request{
		{ID: "run-omit", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5,"omit_screenshot":true}`)},
		{ID: "run-full", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5}`)},
		{ID: "run-paged-omit", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","offset":0,"limit":2,"omit_screenshot":true}`)},
	})

	for _, id := range []string{"run-omit", "run-full", "run-paged-omit"} {
		if !resps[id].OK {
			t.Fatalf("%s failed: %+v", id, resps[id].Error)
		}
	}

	var omitView, fullView, pagedOmitView RunView
	if err := json.Unmarshal(resps["run-omit"].Result, &omitView); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resps["run-full"].Result, &fullView); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resps["run-paged-omit"].Result, &pagedOmitView); err != nil {
		t.Fatal(err)
	}

	if omitView.Observation == nil || omitView.Observation.ID != "live-obs" {
		t.Fatalf("omitView observation = %+v, want live-obs metadata", omitView.Observation)
	}
	if omitView.Observation.Screenshot.Base64 != "" {
		t.Fatal("jarvis.run.get with omit_screenshot=true returned non-empty screenshot.base64")
	}
	if pagedOmitView.Observation == nil || pagedOmitView.Observation.Screenshot.Base64 != "" {
		t.Fatal("paged jarvis.run.get with omit_screenshot=true returned non-empty screenshot.base64")
	}
	if fullView.Observation == nil || fullView.Observation.Screenshot.Base64 != liveBase64 {
		t.Fatal("jarvis.run.get without omit_screenshot did not preserve backwards-compatible screenshot.base64")
	}
	if liveObs.Screenshot.Base64 != liveBase64 {
		t.Fatal("omit_screenshot mutated live.Observation().Screenshot.Base64")
	}
	if e.view.Observation.Screenshot.Base64 != viewBase64 {
		t.Fatal("omit_screenshot mutated e.view.Observation.Screenshot.Base64")
	}

	// Also verify when liveSource is nil (finished/discovery view).
	e.liveSource = nil
	resps2 := serveRequests(t, a, []serve.Request{
		{ID: "view-omit", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","omit_screenshot":true}`)},
	})
	if !resps2["view-omit"].OK {
		t.Fatalf("view-omit failed: %+v", resps2["view-omit"].Error)
	}
	var viewOmit RunView
	if err := json.Unmarshal(resps2["view-omit"].Result, &viewOmit); err != nil {
		t.Fatal(err)
	}
	if viewOmit.Observation == nil || viewOmit.Observation.Screenshot.Base64 != "" {
		t.Fatal("e.view.Observation screenshot.base64 was not stripped when omit_screenshot=true")
	}
	if e.view.Observation.Screenshot.Base64 != viewBase64 {
		t.Fatal("omit_screenshot mutated e.view.Observation.Screenshot.Base64 when liveSource is nil")
	}
}

func TestDiscoveryGetCursorAndOmitScreenshot(t *testing.T) {
	a, e := costEntry(t, 20, 32<<10)
	origBase64 := e.view.Observation.Screenshot.Base64

	resps := serveRequests(t, a, []serve.Request{
		{ID: "disc-full", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run"}`)},
		{ID: "disc-inc", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":15,"omit_screenshot":true}`)},
		{ID: "disc-caught-up", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":20,"omit_screenshot":true}`)},
	})

	for _, id := range []string{"disc-full", "disc-inc", "disc-caught-up"} {
		if !resps[id].OK {
			t.Fatalf("%s failed: %+v", id, resps[id].Error)
		}
	}

	var fullView, incView, caughtUpView RunView
	if err := json.Unmarshal(resps["disc-full"].Result, &fullView); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resps["disc-inc"].Result, &incView); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resps["disc-caught-up"].Result, &caughtUpView); err != nil {
		t.Fatal(err)
	}

	if len(fullView.Records) != 20 || fullView.TotalRecords != 20 {
		t.Fatalf("disc-full records=%d total=%d, want 20/20", len(fullView.Records), fullView.TotalRecords)
	}
	if fullView.Observation == nil || fullView.Observation.Screenshot.Base64 != origBase64 {
		t.Fatal("disc-full without omit_screenshot did not preserve screenshot.base64")
	}
	if len(incView.Records) != 5 || incView.TotalRecords != 20 {
		t.Fatalf("disc-inc records=%d total=%d, want 5/20", len(incView.Records), incView.TotalRecords)
	}
	if incView.Observation == nil || incView.Observation.Screenshot.Base64 != "" {
		t.Fatal("disc-inc with omit_screenshot=true returned non-empty screenshot.base64")
	}
	if len(caughtUpView.Records) != 0 || caughtUpView.TotalRecords != 20 {
		t.Fatalf("disc-caught-up records=%d total=%d, want 0/20", len(caughtUpView.Records), caughtUpView.TotalRecords)
	}
	if caughtUpView.Observation == nil || caughtUpView.Observation.Screenshot.Base64 != "" {
		t.Fatal("disc-caught-up with omit_screenshot=true returned non-empty screenshot.base64")
	}
	if e.view.Observation.Screenshot.Base64 != origBase64 {
		t.Fatal("jarvis.discovery.get with omit_screenshot=true mutated e.view.Observation")
	}
}

func TestFrameServesLiveInMemoryObservationBeforeDiskAndFallsBackToDisk(t *testing.T) {
	dir := t.TempDir()
	a, err := New(context.Background(), Config{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Write a historical frame to disk in EvidenceDir.
	histObs := computer.Observation{
		ID:       "obs-disk",
		Complete: true,
		Screenshot: computer.Screenshot{
			MIMEType: "image/png",
			Width:    2,
			Height:   2,
		},
	}
	histJSON, err := json.Marshal(histObs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "frame-0001.json"), histJSON, 0600); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if err := os.WriteFile(filepath.Join(dir, "frame-0001.png"), pngBytes, 0600); err != nil {
		t.Fatal(err)
	}

	viewObs := costObservation("obs-view", costFrame(1024, 2), 2)
	liveObs := costObservation("obs-live", costFrame(1024, 3), 2)
	e := &runEntry{
		view: RunView{
			RunID:       "run-1",
			EvidenceDir: dir,
			Observation: viewObs,
		},
		liveSource: &sharedLive{Obs: liveObs},
	}
	a.runs["run-1"] = e

	// 1. Live in-memory observation from liveSource is served even though no disk file exists for it.
	gotLive, err := a.frame(context.Background(), "run-1", "obs-live")
	if err != nil {
		t.Fatalf("frame(obs-live) failed: %v", err)
	}
	if gotLive.ID != "obs-live" || gotLive.Screenshot.Base64 != liveObs.Screenshot.Base64 {
		t.Fatalf("frame(obs-live) returned mismatched observation")
	}
	// Mutating returned copy must not affect liveObs.
	if len(gotLive.Nodes) > 0 {
		origName := liveObs.Nodes[0].Name
		gotLive.Nodes[0].Name = "mutated"
		if liveObs.Nodes[0].Name != origName {
			t.Fatal("App.frame aliased liveSource observation")
		}
	}

	// 2. e.view.Observation is served in-memory even when liveSource holds a different observation.
	gotView, err := a.frame(context.Background(), "run-1", "obs-view")
	if err != nil {
		t.Fatalf("frame(obs-view) failed: %v", err)
	}
	if gotView.ID != "obs-view" || gotView.Screenshot.Base64 != viewObs.Screenshot.Base64 {
		t.Fatalf("frame(obs-view) returned mismatched observation")
	}

	// 3. Historical frame not in memory falls back to EvidenceDir on disk.
	gotDisk, err := a.frame(context.Background(), "run-1", "obs-disk")
	if err != nil {
		t.Fatalf("frame(obs-disk) failed: %v", err)
	}
	if gotDisk.ID != "obs-disk" || gotDisk.Screenshot.Base64 != encodeImage(pngBytes) {
		t.Fatalf("frame(obs-disk) did not decode disk PNG: got %q", gotDisk.Screenshot.Base64)
	}
}

func TestCaughtUpOmitScreenshotPollsDoNotScaleWithFrameOrHistory(t *testing.T) {
	const frameSize = 1500 << 10
	a, _ := costEntry(t, 1000, frameSize)

	// Measure JSON-serialized caught-up run poll with omit_screenshot=true.
	runPollBytes := allocatedBytes(20, func() {
		v, err := a.QueryRun(RunQuery{RunID: "run", CursorRecords: 1000, OmitScreenshot: true})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 64<<10 {
			t.Fatalf("caught-up run poll payload = %d bytes, want constant-size metadata (<64KB)", len(raw))
		}
	})

	// Measure JSON-serialized caught-up discovery poll with omit_screenshot=true.
	discPollBytes := allocatedBytes(20, func() {
		v, err := a.runView("run", 1000, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 64<<10 {
			t.Fatalf("caught-up discovery poll payload = %d bytes, want constant-size metadata (<64KB)", len(raw))
		}
	})

	t.Logf("1000 records + %d KB frame: caught-up run poll=%d B, discovery poll=%d B",
		frameSize>>10, runPollBytes, discPollBytes)
	if runPollBytes > frameSize/4 {
		t.Fatalf("caught-up run poll allocates %d bytes with a %d byte frame", runPollBytes, frameSize)
	}
	if discPollBytes > frameSize/4 {
		t.Fatalf("caught-up discovery poll allocates %d bytes with a %d byte frame", discPollBytes, frameSize)
	}
}
