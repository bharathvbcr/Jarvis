package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeExportHost struct {
	*fakeHost
	exportMu    sync.Mutex
	exportCalls int
	exportErr   error
	exportFile  bool
}

func (f *fakeExportHost) ExportContext(_ context.Context, _ string, destination string) (string, error) {
	f.exportMu.Lock()
	f.exportCalls++
	err := f.exportErr
	writeFile := f.exportFile
	f.exportMu.Unlock()
	if err != nil {
		return "", err
	}
	if writeFile {
		// Mirror App.export's never-overwrite guarantee via O_EXCL.
		file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		zw := zip.NewWriter(file)
		w, err := zw.Create("events.jsonl")
		if err == nil {
			_, err = w.Write([]byte("{}\n"))
		}
		if closeErr := zw.Close(); err == nil {
			err = closeErr
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", err
		}
	}
	return destination, nil
}

func (f *fakeExportHost) exports() int {
	f.exportMu.Lock()
	defer f.exportMu.Unlock()
	return f.exportCalls
}

func parseRunEvents(t *testing.T, raw string) []runEvent {
	t.Helper()
	var out []runEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev runEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

func TestWatchRunExitsTimeoutAndEmitsTimeoutEvent(t *testing.T) {
	timedOut := view(workflow.Cancelled, 2, "", "o-1")
	timedOut.Finished = true
	timedOut.TimedOut = true
	timedOut.Error = "run timed out after 2s: context deadline exceeded"

	h := &fakeHost{views: []app.RunView{
		view(workflow.Observing, 1, "", "o-0"),
		timedOut,
	}}
	var stdout, stderr bytes.Buffer
	err := watchRun(context.Background(), h, "run-1", watchOptions{
		events:      true,
		stdout:      &stdout,
		stderr:      &stderr,
		poll:        time.Millisecond,
		cancelGrace: time.Second,
	})
	if exitCode(err) != exitTimeout {
		t.Fatalf("exit %d (%v), want %d", exitCode(err), err, exitTimeout)
	}
	evs := parseRunEvents(t, stdout.String())
	var names []string
	for _, e := range evs {
		names = append(names, e.Event)
	}
	want := "phase timeout finished"
	if strings.Join(names, " ") != want {
		t.Fatalf("events = %v, want %q", names, want)
	}
	if !evs[2].Run.TimedOut {
		t.Fatal("finished event run view should have TimedOut=true")
	}
}

func TestWatchRunInterruptDrainsCancelAndEmitsCancelledBeforeFinished(t *testing.T) {
	h := &fakeHost{
		finishOnCancel: true,
		views:          []app.RunView{view(workflow.Observing, 4, "", "o-1")},
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	var stdout, stderr bytes.Buffer
	err := watchRun(ctx, h, "run-1", watchOptions{
		events:      true,
		stdout:      &stdout,
		stderr:      &stderr,
		poll:        time.Millisecond,
		cancelGrace: time.Second,
	})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if exitCode(err) == 0 {
		t.Fatal("expected non-zero exit code on interrupt")
	}
	if got := strings.Join(h.kinds(), ","); got != "cancel" || h.controls[0].Epoch != 4 {
		t.Fatalf("controls = %+v, want cancel at epoch 4", h.controls)
	}
	evs := parseRunEvents(t, stdout.String())
	var sawCancelled, sawFinished bool
	cancelledIdx, finishedIdx := -1, -1
	for i, e := range evs {
		if e.Event == "cancelled" {
			sawCancelled, cancelledIdx = true, i
		}
		if e.Event == "finished" {
			sawFinished, finishedIdx = true, i
		}
	}
	if !sawCancelled || !sawFinished || cancelledIdx >= finishedIdx {
		t.Fatalf("expected cancelled before finished, got %+v", evs)
	}
}

func TestWatchRunSecondInterruptAbortsImmediately(t *testing.T) {
	// finishOnCancel is false so the run never finishes on its own.
	h := &fakeHost{views: []app.RunView{view(workflow.Observing, 1, "", "o-1")}}
	ctx, cancel := context.WithCancel(context.Background())
	abort := make(chan struct{})
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
		time.Sleep(15 * time.Millisecond)
		close(abort)
	}()
	var stdout, stderr bytes.Buffer
	start := time.Now()
	err := watchRun(ctx, h, "run-1", watchOptions{
		events:      true,
		stdout:      &stdout,
		stderr:      &stderr,
		poll:        time.Millisecond,
		cancelGrace: 10 * time.Second,
		abort:       abort,
	})
	elapsed := time.Since(start)
	if err == nil || exitCode(err) == 0 {
		t.Fatalf("expected non-zero error on second interrupt, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("second interrupt took %s, expected immediate abort (well under 10s cancelGrace)", elapsed)
	}
}

func TestWatchAndExportWritesZipOnTimeoutAndExitsFive(t *testing.T) {
	timedOut := view(workflow.Cancelled, 2, "", "o-1")
	timedOut.Finished = true
	timedOut.TimedOut = true
	timedOut.Error = "run timed out after 2s: context deadline exceeded"

	h := &fakeExportHost{
		fakeHost:   &fakeHost{views: []app.RunView{view(workflow.Observing, 1, "", "o-0"), timedOut}},
		exportFile: true,
	}
	dest := filepath.Join(t.TempDir(), "timeout.zip")
	var stdout, stderr bytes.Buffer
	err := watchAndExportWithHost(
		context.Background(),
		nil,
		h,
		"run-1",
		app.AgentModeDefault,
		runWatchFlags{events: true, exportPath: dest, gateTimeout: time.Minute},
		time.Millisecond,
		time.Second,
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if exitCode(err) != exitTimeout {
		t.Fatalf("exit %d (%v), want %d", exitCode(err), err, exitTimeout)
	}
	if h.exports() != 1 {
		t.Fatalf("exports = %d, want 1", h.exports())
	}
	if _, statErr := os.Stat(dest); statErr != nil {
		t.Fatalf("expected exported zip at %s: %v", dest, statErr)
	}
	evs := parseRunEvents(t, stdout.String())
	var names []string
	for _, e := range evs {
		names = append(names, e.Event)
	}
	want := "started phase timeout finished exported"
	if strings.Join(names, " ") != want {
		t.Fatalf("events = %v, want %q", names, want)
	}
}

func TestWatchAndExportWritesZipOnSingleInterrupt(t *testing.T) {
	h := &fakeExportHost{
		fakeHost: &fakeHost{
			finishOnCancel: true,
			views:          []app.RunView{view(workflow.Observing, 3, "", "o-1")},
		},
		exportFile: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	dest := filepath.Join(t.TempDir(), "interrupted.zip")
	var stdout, stderr bytes.Buffer
	err := watchAndExportWithHost(
		ctx,
		nil,
		h,
		"run-1",
		app.AgentModeDefault,
		runWatchFlags{events: true, exportPath: dest, gateTimeout: time.Minute},
		time.Millisecond,
		time.Second,
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if err == nil || exitCode(err) == 0 {
		t.Fatalf("expected non-zero error after interrupt, got %v", err)
	}
	if h.exports() != 1 {
		t.Fatalf("exports = %d, want 1", h.exports())
	}
	if _, statErr := os.Stat(dest); statErr != nil {
		t.Fatalf("expected exported zip at %s: %v", dest, statErr)
	}
	evs := parseRunEvents(t, stdout.String())
	var sawCancelled, sawFinished, sawExported bool
	for _, e := range evs {
		switch e.Event {
		case "cancelled":
			sawCancelled = true
		case "finished":
			sawFinished = true
		case "exported":
			sawExported = true
		}
	}
	if !sawCancelled || !sawFinished || !sawExported {
		t.Fatalf("expected cancelled, finished, and exported events; got %+v", evs)
	}
}

func TestWatchAndExportSkipsExportWhenCancelGraceExpiresOrSecondInterrupt(t *testing.T) {
	t.Run("cancel_grace_expired", func(t *testing.T) {
		h := &fakeExportHost{
			fakeHost:   &fakeHost{views: []app.RunView{view(workflow.Observing, 1, "", "o-1")}},
			exportFile: true,
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dest := filepath.Join(t.TempDir(), "never.zip")
		var stdout, stderr bytes.Buffer
		err := watchAndExportWithHost(
			ctx,
			nil,
			h,
			"run-1",
			app.AgentModeDefault,
			runWatchFlags{events: true, exportPath: dest, gateTimeout: time.Minute},
			time.Millisecond,
			30*time.Millisecond,
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if err == nil || exitCode(err) == 0 {
			t.Fatalf("expected non-zero error when cancelGrace expires, got %v", err)
		}
		if h.exports() != 0 {
			t.Fatalf("exports = %d, want 0 when run did not finish", h.exports())
		}
	})

	t.Run("second_interrupt_abort", func(t *testing.T) {
		h := &fakeExportHost{
			fakeHost:   &fakeHost{views: []app.RunView{view(workflow.Observing, 1, "", "o-1")}},
			exportFile: true,
		}
		ctx, cancel := context.WithCancel(context.Background())
		abort := make(chan struct{})
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
			time.Sleep(10 * time.Millisecond)
			close(abort)
		}()
		dest := filepath.Join(t.TempDir(), "aborted.zip")
		var stdout, stderr bytes.Buffer
		err := watchAndExportWithHost(
			ctx,
			abort,
			h,
			"run-1",
			app.AgentModeDefault,
			runWatchFlags{events: true, exportPath: dest, gateTimeout: time.Minute},
			time.Millisecond,
			5*time.Second,
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if err == nil || exitCode(err) == 0 {
			t.Fatalf("expected non-zero error on second interrupt, got %v", err)
		}
		if h.exports() != 0 {
			t.Fatalf("exports = %d, want 0 on second interrupt abort", h.exports())
		}
	})
}

func TestDurationToTimeoutMS(t *testing.T) {
	if got := durationToTimeoutMS(0); got != 0 {
		t.Fatalf("0 -> %d, want 0", got)
	}
	if got := durationToTimeoutMS(500 * time.Microsecond); got != 1 {
		t.Fatalf("500us -> %d, want 1", got)
	}
	if got := durationToTimeoutMS(2 * time.Second); got != 2000 {
		t.Fatalf("2s -> %d, want 2000", got)
	}
}

func TestTimeoutFlagUpperBounds(t *testing.T) {
	for _, tc := range []struct {
		cmd string
		max time.Duration
	}{{"replay", 24 * time.Hour}, {"discover", 15 * time.Minute}} {
		var stdout, stderr bytes.Buffer
		over := (tc.max + time.Millisecond).String()
		err := runArgs([]string{tc.cmd, "--timeout", over}, strings.NewReader(""), &stdout, &stderr)
		if exitCode(err) != exitUsage || err == nil || !strings.Contains(err.Error(), "--timeout must be at most") {
			t.Fatalf("%s --timeout %s: exit %d (%v), want usage error", tc.cmd, over, exitCode(err), err)
		}
		if _, err := validateWatchFlags(runWatchFlags{timeout: tc.max, timeoutSet: true, gateTimeout: time.Minute}, tc.max); err != nil {
			t.Fatalf("%s at max rejected: %v", tc.cmd, err)
		}
	}
}
