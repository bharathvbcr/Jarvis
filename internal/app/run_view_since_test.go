package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ownedCopy copies exported fields only. If RunView or a record ever gains an
// unexported field that can alias memory, the copy would leak run state again,
// so the build must fail rather than the run.
func TestOwnedCopyTypesHaveNoHiddenReferences(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		if seen[typ] {
			return
		}
		seen[typ] = true
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), path)
		case reflect.Map:
			walk(typ.Key(), path)
			walk(typ.Elem(), path)
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				if !f.IsExported() {
					if holdsReference(f.Type) {
						t.Errorf("%s.%s is unexported and can alias memory; ownedCopy cannot copy it", path, f.Name)
					}
					continue
				}
				walk(f.Type, path+"."+f.Name)
			}
		case reflect.Interface:
			t.Errorf("%s is an interface; ownedCopy cannot know what it holds", path)
		}
	}
	walk(reflect.TypeOf(RunView{}), "RunView")
	walk(reflect.TypeOf(computer.Record{}), "Record")
}

func TestOwnedCopyPreservesTheValue(t *testing.T) {
	var view RunView
	fillNonZero(reflect.ValueOf(&view).Elem(), "view")
	if got := ownedCopy(view); !reflect.DeepEqual(got, view) {
		t.Fatalf("copy differs from the original:\nwant %.300s\ngot  %.300s", mustJSON(t, view), mustJSON(t, got))
	}
	// nil and empty are different values to a caller that checks, and to JSON.
	empty := RunView{Records: []computer.Record{}}
	if got := ownedCopy(empty); got.Records == nil || ownedCopy(RunView{}).Records != nil {
		t.Fatal("copy changed nil-ness of Records")
	}
}

func TestGetSinceReturnsOnlyTheRecordsAfterTheCursor(t *testing.T) {
	a, _ := costEntry(t, 100, 80<<10)
	full, err := a.Get("run")
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Records) != 100 || full.TotalRecords != 100 {
		t.Fatalf("Get returned %d records, total %d; want 100", len(full.Records), full.TotalRecords)
	}
	tail, err := a.GetSince("run", 90)
	if err != nil {
		t.Fatal(err)
	}
	if tail.TotalRecords != 100 || !reflect.DeepEqual(tail.Records, full.Records[90:]) {
		t.Fatalf("GetSince(90) returned %d records, total %d", len(tail.Records), tail.TotalRecords)
	}
	none, err := a.GetSince("run", 100)
	if err != nil || len(none.Records) != 0 || none.TotalRecords != 100 {
		t.Fatalf("GetSince at the end: %d records, total %d, err %v", len(none.Records), none.TotalRecords, err)
	}
	for _, cursor := range []int{-1, 101} {
		if _, err = a.GetSince("run", cursor); !errors.Is(err, errRecordCursor) {
			t.Fatalf("GetSince(%d) error = %v, want the cursor error", cursor, err)
		}
	}
	tail.Records[0].Kind = "mutated"
	again, err := a.GetSince("run", 90)
	if err != nil || again.Records[0].Kind == "mutated" {
		t.Fatal("a tail view shares its records with the run")
	}
}

// A poller that keeps its cursor pays for what is new, not for the run so far.
func TestGetSinceCostDoesNotGrowWithHistory(t *testing.T) {
	a, _ := costEntry(t, 1000, 80<<10)
	whole := allocatedBytes(10, func() {
		if _, err := a.Get("run"); err != nil {
			t.Fatal(err)
		}
	})
	poll := allocatedBytes(10, func() {
		if _, err := a.GetSince("run", 1000); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("1000 records: Get allocates %d bytes, GetSince at the end %d bytes", whole, poll)
	if poll*10 > whole {
		t.Fatalf("a caught-up poll allocates %d bytes against %d for the whole view", poll, whole)
	}
}

type staticLiveSource struct {
	state       workflow.State
	observation *computer.Observation
}

func (s *staticLiveSource) Snapshot() workflow.State                      { return s.state }
func (s *staticLiveSource) Observation() *computer.Observation            { return s.observation }
func (s *staticLiveSource) Controller() string                            { return "automation" }
func (s *staticLiveSource) Interventions() []computer.InterventionRequest { return nil }

func invokeServeRequests(t *testing.T, a *App, reqs []serve.Request) []serve.Response {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	if err := enc.Encode(serve.Request{ID: "hello", Op: serve.OpHello, Params: json.RawMessage(`{"protocol":1}`)}); err != nil {
		t.Fatal(err)
	}
	for _, req := range reqs {
		if err := enc.Encode(req); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a}}).Serve(context.Background(), &in); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	var resps []serve.Response
	dec := json.NewDecoder(&out)
	for {
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		if resp.ID == "hello" {
			continue
		}
		resps = append(resps, resp)
	}
	if len(resps) != len(reqs) {
		t.Fatalf("got %d responses, want %d", len(resps), len(reqs))
	}
	return resps
}

func decodeRunViewResp(t *testing.T, resp serve.Response) RunView {
	t.Helper()
	if !resp.OK {
		t.Fatalf("request %s failed: %+v", resp.ID, resp.Error)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatal(err)
	}
	var view RunView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestRunGetConditionalScreenshotOmission(t *testing.T) {
	a, e := costEntry(t, 5, 32<<10)
	liveObs := costObservation("live-obs-1", costFrame(32<<10, 7), 12)
	e.liveSource = &staticLiveSource{
		state:       workflow.State{Phase: workflow.Observing, Epoch: 2},
		observation: liveObs,
	}
	wantFrame := liveObs.Screenshot.Base64

	resps := invokeServeRequests(t, a, []serve.Request{
		{ID: "omitted", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5}`)},
		{ID: "mismatch", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5,"known_observation_id":"other-obs"}`)},
		{ID: "match", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5,"known_observation_id":"live-obs-1"}`)},
		{ID: "force-omit", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":5,"omit_screenshot":true}`)},
	})

	omittedView := decodeRunViewResp(t, resps[0])
	if omittedView.Observation == nil || omittedView.Observation.Screenshot.Base64 != wantFrame {
		t.Fatal("jarvis.run.get without known_observation_id must return full screenshot base64")
	}

	mismatchView := decodeRunViewResp(t, resps[1])
	if mismatchView.Observation == nil || mismatchView.Observation.Screenshot.Base64 != wantFrame {
		t.Fatal("jarvis.run.get with non-matching known_observation_id must return full screenshot base64")
	}

	for idx, label := range []string{"matching known_observation_id", "omit_screenshot"} {
		view := decodeRunViewResp(t, resps[idx+2])
		if view.Observation == nil {
			t.Fatalf("%s: observation is nil", label)
		}
		if view.Observation.Screenshot.Base64 != "" {
			t.Fatalf("%s: screenshot.base64 was not cleared (len=%d)", label, len(view.Observation.Screenshot.Base64))
		}
		if view.Observation.ID != liveObs.ID ||
			view.Observation.Epoch != liveObs.Epoch ||
			view.Observation.Complete != liveObs.Complete ||
			view.Observation.Window != liveObs.Window ||
			len(view.Observation.Nodes) != len(liveObs.Nodes) ||
			view.Observation.Screenshot.MIMEType != liveObs.Screenshot.MIMEType ||
			view.Observation.Screenshot.Width != liveObs.Screenshot.Width ||
			view.Observation.Screenshot.Height != liveObs.Screenshot.Height {
			t.Fatalf("%s: observation metadata was altered", label)
		}
	}

	if liveObs.Screenshot.Base64 != wantFrame {
		t.Fatal("live.Observation().Screenshot.Base64 was mutated")
	}
	if e.view.Observation.Screenshot.Base64 == "" {
		t.Fatal("e.view.Observation.Screenshot.Base64 was mutated")
	}
}

func TestDiscoveryGetCursorAndOmitScreenshot(t *testing.T) {
	a, e := costEntry(t, 20, 32<<10)
	wantFrame := e.view.Observation.Screenshot.Base64

	resps := invokeServeRequests(t, a, []serve.Request{
		{ID: "legacy", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run"}`)},
		{ID: "cursor", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":15,"omit_screenshot":true}`)},
		{ID: "caught-up", Op: "jarvis.discovery.get", Params: json.RawMessage(`{"run_id":"run","cursor_records":20,"omit_screenshot":true}`)},
	})

	legacy := decodeRunViewResp(t, resps[0])
	if len(legacy.Records) != 20 || legacy.TotalRecords != 20 {
		t.Fatalf("legacy discovery.get returned %d records, total %d; want 20", len(legacy.Records), legacy.TotalRecords)
	}
	if legacy.Observation == nil || legacy.Observation.Screenshot.Base64 != wantFrame {
		t.Fatal("legacy discovery.get must still include full screenshot base64")
	}

	cursorView := decodeRunViewResp(t, resps[1])
	if len(cursorView.Records) != 5 || cursorView.TotalRecords != 20 {
		t.Fatalf("cursor discovery.get returned %d records, total %d; want 5 / 20", len(cursorView.Records), cursorView.TotalRecords)
	}
	if !reflect.DeepEqual(cursorView.Records, legacy.Records[15:]) {
		t.Fatal("cursor discovery.get records did not match tail slice")
	}
	if cursorView.Observation == nil || cursorView.Observation.Screenshot.Base64 != "" {
		t.Fatal("cursor discovery.get with omit_screenshot must clear screenshot.base64")
	}
	if cursorView.Observation.ID != e.view.Observation.ID || cursorView.Observation.Screenshot.Width != e.view.Observation.Screenshot.Width {
		t.Fatal("cursor discovery.get altered observation metadata")
	}

	caughtUp := decodeRunViewResp(t, resps[2])
	if len(caughtUp.Records) != 0 || caughtUp.TotalRecords != 20 {
		t.Fatalf("caught-up discovery.get returned %d records, total %d; want 0 / 20", len(caughtUp.Records), caughtUp.TotalRecords)
	}
	if caughtUp.Observation == nil || caughtUp.Observation.Screenshot.Base64 != "" {
		t.Fatal("caught-up discovery.get with omit_screenshot must clear screenshot.base64")
	}
	if e.view.Observation.Screenshot.Base64 != wantFrame {
		t.Fatal("e.view.Observation.Screenshot.Base64 was mutated by discovery.get")
	}
}

func TestCaughtUpPollsWithOmittedScreenshotStayConstantSize(t *testing.T) {
	aSmall, _ := costEntry(t, 10, 4<<10)
	aLarge, _ := costEntry(t, 1000, 1024<<10)

	marshalPoll := func(a *App, cursor int, opts viewOptions) []byte {
		v, err := a.runView("run", cursor, nil, opts)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	fullLargeBytes := len(marshalPoll(aLarge, 0, viewOptions{}))
	runPollSmallBytes := len(marshalPoll(aSmall, 10, viewOptions{KnownObservationID: "last"}))
	runPollLargeBytes := len(marshalPoll(aLarge, 1000, viewOptions{KnownObservationID: "last"}))
	discPollLargeBytes := len(marshalPoll(aLarge, 1000, viewOptions{OmitScreenshot: true}))

	fullLargeAlloc := allocatedBytes(5, func() {
		_ = marshalPoll(aLarge, 0, viewOptions{})
	})
	runPollLargeAlloc := allocatedBytes(5, func() {
		_ = marshalPoll(aLarge, 1000, viewOptions{KnownObservationID: "last"})
	})
	discPollLargeAlloc := allocatedBytes(5, func() {
		_ = marshalPoll(aLarge, 1000, viewOptions{OmitScreenshot: true})
	})

	t.Logf("serialized bytes: full=%d, run-poll(small)=%d, run-poll(large)=%d, discovery-poll(large)=%d",
		fullLargeBytes, runPollSmallBytes, runPollLargeBytes, discPollLargeBytes)
	t.Logf("allocated bytes: full=%d, run-poll(large)=%d, discovery-poll(large)=%d",
		fullLargeAlloc, runPollLargeAlloc, discPollLargeAlloc)

	if runPollLargeBytes > runPollSmallBytes+64 {
		t.Fatalf("caught-up run poll payload grew with history/screenshot: small=%d large=%d", runPollSmallBytes, runPollLargeBytes)
	}
	if discPollLargeBytes > runPollSmallBytes+64 {
		t.Fatalf("caught-up discovery poll payload grew with history/screenshot: small=%d large=%d", runPollSmallBytes, discPollLargeBytes)
	}
	if runPollLargeBytes*20 > fullLargeBytes {
		t.Fatalf("caught-up run poll serialized %d bytes vs %d full", runPollLargeBytes, fullLargeBytes)
	}
	if runPollLargeAlloc*10 > fullLargeAlloc {
		t.Fatalf("caught-up run poll allocated %d bytes vs %d full", runPollLargeAlloc, fullLargeAlloc)
	}
	if discPollLargeAlloc*10 > fullLargeAlloc {
		t.Fatalf("caught-up discovery poll allocated %d bytes vs %d full", discPollLargeAlloc, fullLargeAlloc)
	}
}
