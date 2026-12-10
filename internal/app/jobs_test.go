package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func awaitJob(t *testing.T, registry *jobRegistry, id string) JobView {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		v, err := registry.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if v.Status != "pending" && v.Status != "running" {
			return v
		}
		select {
		case <-deadline.C:
			t.Fatal("background job did not finish")
		case <-tick.C:
		}
	}
}

func TestJobsOwnResultsAndPreserveOperation(t *testing.T) {
	var registry jobRegistry
	result := json.RawMessage(`{"answer":42}`)
	initial, err := registry.start(context.Background(), "jarvis.test", time.Second, func(context.Context) (json.RawMessage, error) { return result, nil })
	if err != nil {
		t.Fatal(err)
	}
	if initial.Operation != "jarvis.test" || initial.Status != "pending" || len(initial.JobID) != 32 || initial.Result != nil {
		t.Fatalf("invalid admission: %+v", initial)
	}
	finished := awaitJob(t, &registry, initial.JobID)
	if finished.Status != "succeeded" || string(finished.Result) != `{"answer":42}` || finished.Operation != initial.Operation {
		t.Fatalf("invalid completion: %+v", finished)
	}
	result[0], finished.Result[1] = '[', 'X'
	again, err := registry.get(initial.JobID)
	if err != nil || string(again.Result) != `{"answer":42}` {
		t.Fatalf("mutable job result: %+v %v", again, err)
	}
}

func TestJobsBoundPhysicalWorkersAfterDeadline(t *testing.T) {
	var registry jobRegistry
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	jobs := make([]JobView, 0, maxJobs)
	for range maxJobs {
		job, err := registry.start(parent, "blocked", 5*time.Millisecond, func(context.Context) (json.RawMessage, error) { <-release; return json.RawMessage(`{}`), nil })
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	for _, job := range jobs {
		v := awaitJob(t, &registry, job.JobID)
		if v.Status != "failed" || !strings.Contains(v.Error, "deadline") || len(v.Result) != 0 {
			t.Fatalf("deadline falsely succeeded: %+v", v)
		}
	}
	if _, err := registry.start(parent, "seventeenth", time.Second, func(context.Context) (json.RawMessage, error) {
		t.Error("capacity-rejected work executed")
		return nil, nil
	}); err == nil {
		t.Fatal("expired but physically blocked workers released their admission slots")
	}
}

func TestJobsCancellationFailureAndInvalidResults(t *testing.T) {
	cases := []struct {
		name string
		work func(context.Context) (json.RawMessage, error)
	}{
		{"failure", func(context.Context) (json.RawMessage, error) {
			return json.RawMessage(`{"partial":true}`), errors.New("worker refused")
		}},
		{"panic", func(context.Context) (json.RawMessage, error) { panic("private panic details") }},
		{"invalid", func(context.Context) (json.RawMessage, error) { return json.RawMessage(`not JSON`), nil }},
		{"oversized", func(context.Context) (json.RawMessage, error) {
			return json.RawMessage(`"` + strings.Repeat("a", maxJobResultBytes) + `"`), nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var registry jobRegistry
			job, err := registry.start(context.Background(), tc.name, time.Second, tc.work)
			if err != nil {
				t.Fatal(err)
			}
			v := awaitJob(t, &registry, job.JobID)
			if v.Status != "failed" || v.Error == "" || len(v.Result) != 0 || strings.Contains(v.Error, "private panic") {
				t.Fatalf("failure leaked result or panic: %+v", v)
			}
		})
	}
	var registry jobRegistry
	parent, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	job, err := registry.start(parent, "cancelled", time.Second, func(ctx context.Context) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return json.RawMessage(`{"false_success":true}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cancel()
	v := awaitJob(t, &registry, job.JobID)
	if v.Status != "cancelled" || v.Error == "" || len(v.Result) != 0 {
		t.Fatalf("cancelled work succeeded: %+v", v)
	}
	if _, err := registry.start(parent, "after-close", time.Second, func(context.Context) (json.RawMessage, error) {
		t.Error("work admitted after parent cancellation")
		return nil, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled admission: %v", err)
	}
}

func TestJobsExpireAndEvictOnlyCompletedResults(t *testing.T) {
	var registry jobRegistry
	var first JobView
	for i := 0; i <= maxJobs; i++ {
		job, err := registry.start(context.Background(), "small", time.Second, func(context.Context) (json.RawMessage, error) { return json.RawMessage(`{}`), nil })
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = job
		}
		awaitJob(t, &registry, job.JobID)
	}
	if _, err := registry.get(first.JobID); err == nil {
		t.Fatal("oldest completed job was not evicted")
	}
	registry.mu.Lock()
	if len(registry.jobs) != maxJobs || registry.retained != maxJobs*2 {
		t.Errorf("invalid retention accounting: %d jobs, %d bytes", len(registry.jobs), registry.retained)
	}
	for _, job := range registry.jobs {
		job.finished = time.Now().Add(-jobRetention)
	}
	registry.prune(time.Now())
	if len(registry.jobs) != 0 || registry.retained != 0 {
		t.Error("expired results remain retained")
	}
	registry.mu.Unlock()
}

func TestJobsBoundRetainedResultBytes(t *testing.T) {
	var registry jobRegistry
	result := append([]byte(`"`), bytes.Repeat([]byte("a"), maxJobResultBytes-2)...)
	result = append(result, '"')
	var first JobView
	for i := 0; i < 5; i++ {
		job, err := registry.start(context.Background(), "large", 3*time.Second, func(context.Context) (json.RawMessage, error) { return result, nil })
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = job
		}
		if v := awaitJob(t, &registry, job.JobID); v.Status != "succeeded" {
			t.Fatalf("bounded valid result failed: %s", v.Error)
		}
	}
	if _, err := registry.get(first.JobID); err == nil {
		t.Fatal("result retention exceeded 64 MiB without eviction")
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.retained != maxRetainedJobBytes || len(registry.jobs) != 4 {
		t.Fatalf("bad byte accounting: %d bytes across %d jobs", registry.retained, len(registry.jobs))
	}
}

func TestExportPublishesCompleteArchiveAndPreservesExistingDestination(t *testing.T) {
	a, _ := diagnosticApp(t, "Diagnostic bank")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "public.json"), []byte(`{"public":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	a.runs["complete"] = &runEntry{view: RunView{RunID: "complete", Finished: true, EvidenceDir: dir}}
	destination := filepath.Join(t.TempDir(), "evidence.zip")
	path, err := a.Export("complete", destination)
	if err != nil || path != destination {
		t.Fatalf("export: %q %v", path, err)
	}
	original, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(original), int64(len(original)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != "public.json" {
		t.Fatalf("invalid completed archive: %v", err)
	}
	if _, err := a.Export("complete", destination); err == nil {
		t.Fatal("existing destination replaced")
	}
	again, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(original, again) {
		t.Fatal("existing archive changed")
	}
	if err := os.Symlink(filepath.Join(dir, "public.json"), filepath.Join(dir, "z-symlink")); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(filepath.Dir(destination), "failed.zip")
	if _, err := a.Export("complete", failed); err == nil {
		t.Fatal("nonregular evidence exported")
	}
	if _, err := os.Stat(failed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial export destination survived: %v", err)
	}
	staging, err := filepath.Glob(filepath.Join(filepath.Dir(destination), ".jarvis-export-*"))
	if err != nil || len(staging) != 0 {
		t.Fatalf("export staging files survived: %v %v", staging, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.export(ctx, "complete", failed); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled export: %v", err)
	}
}

func TestSlowDoctorDoesNotBlockHostStatusOrCancellation(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_PROBE_DELAY", "1")
	a, _ := diagnosticApp(t, "Diagnostic bank")
	cancelled := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	finish := func() {
		once.Do(func() {
			close(cancelled)
			close(done)
		})
	}
	a.mu.Lock()
	a.runs["waiting"] = &runEntry{done: done, cancel: finish, view: RunView{RunID: "waiting"}}
	a.mu.Unlock()
	t.Cleanup(finish)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer input.Close()
	defer send.Close()
	defer output.Close()
	defer receive.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	served := make(chan error, 1)
	go func() { served <- server.Serve(ctx, input) }()
	replies := make(chan serve.Response, 8)
	go func() {
		decoder := json.NewDecoder(output)
		for {
			var response serve.Response
			if decoder.Decode(&response) != nil {
				return
			}
			replies <- response
		}
	}()
	sent := make(chan error, 1)
	go func() {
		enc := json.NewEncoder(send)
		for _, request := range []serve.Request{{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"job-test"}`)}, {ID: "doctor", Op: "jarvis.doctor", Params: json.RawMessage(`{}`)}, {ID: "get", Op: "jarvis.run.get", Params: json.RawMessage(`{"run_id":"waiting"}`)}, {ID: "cancel", Op: "jarvis.run.control", Params: json.RawMessage(`{"run_id":"waiting","control":{"kind":"cancel"}}`)}} {
			if err := enc.Encode(request); err != nil {
				sent <- err
				return
			}
		}
		sent <- nil
	}()
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	var hello, admitted, got bool
	for {
		select {
		case response := <-replies:
			if !response.OK {
				t.Fatalf("host response failed: %+v", response)
			}
			switch response.ID {
			case "hello":
				var h serve.HelloResult
				if err := json.Unmarshal(response.Result, &h); err != nil {
					t.Fatal(err)
				}
				for _, op := range h.Ops {
					if op == "jarvis.job.get" {
						hello = true
					}
				}
			case "doctor":
				var job JobView
				if err := json.Unmarshal(response.Result, &job); err != nil {
					t.Fatal(err)
				}
				admitted = job.Status == "pending" && job.Operation == "jarvis.doctor" && len(job.JobID) == 32 && len(job.Result) == 0
			case "get":
				got = true
			}
			if response.ID == "cancel" {
				if !hello || !admitted || !got {
					t.Fatalf("incomplete job protocol: hello=%v admission=%v get=%v", hello, admitted, got)
				}
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("cancel callback not delivered")
				}
				return
			}
		case <-timer.C:
			t.Fatal("slow doctor blocked run.get/cancel on the host wire")
		}
	}
}

func TestJobCancelStopsOnlyTargetJobAndEmitsNotifications(t *testing.T) {
	a, _ := diagnosticApp(t, "Diagnostic bank")
	var (
		mu     sync.Mutex
		events []Event
	)
	a.SetEventSink(func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	defer a.SetEventSink(nil)

	startedA := make(chan struct{})
	releaseB := make(chan struct{})
	var closeOnce sync.Once
	releaseJobB := func() { closeOnce.Do(func() { close(releaseB) }) }
	defer releaseJobB()

	jobA, err := a.jobs.start(a.ctx, "jarvis.slow.a", 5*time.Second, func(ctx context.Context) (json.RawMessage, error) {
		close(startedA)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	jobB, err := a.jobs.start(a.ctx, "jarvis.slow.b", 5*time.Second, func(ctx context.Context) (json.RawMessage, error) {
		<-releaseB
		return json.RawMessage(`{"ok":true}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-startedA

	cancelledView, err := a.jobs.cancel(jobA.JobID)
	if err != nil {
		t.Fatalf("cancel jobA: %v", err)
	}
	if cancelledView.Status != "cancelled" {
		t.Fatalf("expected cancelled view, got %+v", cancelledView)
	}
	finalA := awaitJob(t, &a.jobs, jobA.JobID)
	if finalA.Status != "cancelled" {
		t.Fatalf("expected jobA cancelled, got %+v", finalA)
	}

	// jobB must remain unaffected and finish cleanly once released.
	releaseJobB()
	finalB := awaitJob(t, &a.jobs, jobB.JobID)
	if finalB.Status != "succeeded" || string(finalB.Result) != `{"ok":true}` {
		t.Fatalf("expected jobB succeeded, got %+v", finalB)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawACancelled, sawBSucceeded, sawDiag bool
	for _, ev := range events {
		if ev.Event == EventJobStatus {
			var v JobView
			if err := json.Unmarshal(ev.Data, &v); err != nil {
				t.Fatalf("invalid job.status data: %v", err)
			}
			if v.JobID == jobA.JobID && v.Status == "cancelled" {
				sawACancelled = true
			}
			if v.JobID == jobB.JobID && v.Status == "succeeded" {
				sawBSucceeded = true
			}
		}
		if ev.Event == EventDiagnosticLog && strings.Contains(ev.Message, jobA.JobID) {
			sawDiag = true
		}
	}
	if !sawACancelled || !sawBSucceeded || !sawDiag {
		t.Fatalf("missing push events: aCancelled=%v bSucceeded=%v diag=%v", sawACancelled, sawBSucceeded, sawDiag)
	}
}

func TestDiagnosticEventsRedactWatchedValues(t *testing.T) {
	a, _ := diagnosticApp(t, "Diagnostic bank")
	a.mu.Lock()
	a.runs["secret-run"] = &runEntry{view: RunView{Finished: true}}
	a.runs["secret-run"].privacy.Watched = []string{"super-secret-token-12345", "account-998877"}
	a.mu.Unlock()

	var (
		mu       sync.Mutex
		captured []Event
	)
	a.SetEventSink(func(ev Event) {
		mu.Lock()
		captured = append(captured, ev)
		mu.Unlock()
	})
	defer a.SetEventSink(nil)

	a.EmitDiagnostic("error", "failed with super-secret-token-12345 for account-998877")

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("expected 1 diagnostic event, got %d", len(captured))
	}
	msg := captured[0].Message
	if strings.Contains(msg, "super-secret-token-12345") || strings.Contains(msg, "account-998877") {
		t.Fatalf("sensitive value leaked in diagnostic event: %q", msg)
	}
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("expected [redacted] marker in diagnostic event: %q", msg)
	}
	if captured[0].Event != EventDiagnosticLog || captured[0].Level != "error" || captured[0].Timestamp == "" {
		t.Fatalf("unexpected event metadata: %+v", captured[0])
	}
}

func TestHostServerCancelsSingleRequestWithoutClosingTransportAndStreamsV2Events(t *testing.T) {
	a, _ := diagnosticApp(t, "Diagnostic bank")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer input.Close()
	defer send.Close()
	defer output.Close()
	defer receive.Close()

	started := make(chan struct{})
	handlerCancelled := make(chan struct{})
	server := NewHostServer(receive, a, serve.Options{HardRules: true})
	server.RegisterTestHandler("jarvis.test.slow", func(reqCtx context.Context, _ json.RawMessage) (any, *serve.Error) {
		close(started)
		<-reqCtx.Done()
		close(handlerCancelled)
		return nil, &serve.Error{Code: ErrCancelled, Message: reqCtx.Err().Error()}
	})

	served := make(chan error, 1)
	go func() { served <- server.Serve(ctx, input) }()

	type wireLine struct {
		ID      string          `json:"id"`
		OK      bool            `json:"ok"`
		Result  json.RawMessage `json:"result"`
		Error   *serve.Error    `json:"error"`
		Event   string          `json:"event"`
		Level   string          `json:"level"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	lines := make(chan wireLine, 32)
	go func() {
		dec := json.NewDecoder(output)
		for {
			var wl wireLine
			if dec.Decode(&wl) != nil {
				return
			}
			lines <- wl
		}
	}()

	enc := json.NewEncoder(send)
	// Negotiate protocol v2 via max_protocol: 2.
	if err := enc.Encode(map[string]any{
		"id":     "h1",
		"op":     "hello",
		"params": map[string]any{"protocol": 1, "max_protocol": 2, "host": "test-v2"},
	}); err != nil {
		t.Fatal(err)
	}
	var helloResp wireLine
	select {
	case helloResp = <-lines:
	case <-time.After(2 * time.Second):
		t.Fatal("hello timed out")
	}
	if !helloResp.OK || helloResp.ID != "h1" {
		t.Fatalf("hello failed: %+v", helloResp)
	}
	var hr serve.HelloResult
	if err := json.Unmarshal(helloResp.Result, &hr); err != nil {
		t.Fatal(err)
	}
	if hr.Protocol != ProtocolVersionV2 {
		t.Fatalf("expected protocol v2, got %d", hr.Protocol)
	}
	var hasJobCancel bool
	for _, op := range hr.Ops {
		if op == "jarvis.job.cancel" {
			hasJobCancel = true
		}
	}
	if !hasJobCancel {
		t.Fatalf("hello ops missing jarvis.job.cancel: %v", hr.Ops)
	}

	// Start slow request, wait until it is running, then send protocol cancel frame.
	if err := enc.Encode(map[string]any{"id": "slow-1", "op": "jarvis.test.slow", "params": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handler did not start")
	}
	if err := enc.Encode(map[string]any{"type": "cancel", "id": "slow-1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handlerCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handler context was not cancelled")
	}

	// Immediately follow up with a normal request on the same transport.
	if err := enc.Encode(map[string]any{"id": "list-1", "op": "jarvis.run.list", "params": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	// Also emit a redacted diagnostic event over the v2 stream.
	a.EmitDiagnostic("info", "transport still healthy")

	var sawSlowCancelled, sawListOK, sawDiagEvent bool
	deadline := time.After(3 * time.Second)
	for !(sawSlowCancelled && sawListOK && sawDiagEvent) {
		select {
		case wl := <-lines:
			if wl.Event == EventDiagnosticLog && wl.Message == "transport still healthy" {
				sawDiagEvent = true
			}
			if wl.ID == "slow-1" {
				if wl.OK || wl.Error == nil || wl.Error.Code != ErrCancelled {
					t.Fatalf("expected E_CANCELLED for slow-1, got %+v", wl)
				}
				sawSlowCancelled = true
			}
			if wl.ID == "list-1" {
				if !wl.OK {
					t.Fatalf("expected list-1 ok, got %+v", wl)
				}
				sawListOK = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for responses/events: slowCancelled=%v listOK=%v diagEvent=%v", sawSlowCancelled, sawListOK, sawDiagEvent)
		}
	}
}

