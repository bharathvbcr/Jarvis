package app

import (
	"archive/zip"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestValidateTimeoutMS(t *testing.T) {
	if d, err := validateTimeoutMS(0, MaxRunTimeout); err != nil || d != 0 {
		t.Fatalf("validateTimeoutMS(0, MaxRunTimeout) = %v, %v; want 0, nil", d, err)
	}
	if d, err := validateTimeoutMS(2500, MaxRunTimeout); err != nil || d != 2500*time.Millisecond {
		t.Fatalf("validateTimeoutMS(2500, MaxRunTimeout) = %v, %v; want 2.5s, nil", d, err)
	}
	if _, err := validateTimeoutMS(-1, MaxRunTimeout); err == nil {
		t.Fatal("validateTimeoutMS(-1, MaxRunTimeout) unexpectedly succeeded")
	}
	if _, err := validateTimeoutMS(math.MaxInt64/int64(time.Millisecond)+1, MaxRunTimeout); err == nil {
		t.Fatal("validateTimeoutMS(overflow) unexpectedly succeeded")
	}
}

func TestStartAndDiscoverRejectNegativeTimeoutMS(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if _, err := a.Start(StartRequest{Tenant: "north", TimeoutMS: -5}); err == nil || !strings.Contains(err.Error(), "timeout_ms") {
		t.Fatalf("Start negative timeout_ms: got %v, want timeout_ms error", err)
	}
	if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "check", TimeoutMS: -5}); err == nil || !strings.Contains(err.Error(), "timeout_ms") {
		t.Fatalf("Discover negative timeout_ms: got %v, want timeout_ms error", err)
	}
}

func TestStartAndDiscoverAdmitConfiguredTimeout(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{
		Root:   root,
		Broker: filepath.Join(root, "missing-broker"),
		Bank:   filepath.Join(root, "missing-bank"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Replay without TimeoutMS stays unbounded.
	ctxUnbounded, entry1, _, err := a.admitRun(runAdmission{phase: "admitted"})
	if err != nil {
		t.Fatalf("admitRun unbounded: %v", err)
	}
	if _, hasDeadline := ctxUnbounded.Deadline(); hasDeadline {
		t.Fatal("replay without timeout should not have a deadline")
	}
	if entry1.timeout != 0 {
		t.Fatalf("entry1.timeout = %s, want 0", entry1.timeout)
	}
	a.finishRun(entry1, nil)

	// Replay with TimeoutMS gets the requested deadline.
	ctxBounded, entry2, _, err := a.admitRun(runAdmission{phase: "admitted", timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("admitRun bounded: %v", err)
	}
	deadline, hasDeadline := ctxBounded.Deadline()
	if !hasDeadline {
		t.Fatal("bounded run missing deadline")
	}
	if rem := time.Until(deadline); rem <= 0 || rem > 3*time.Second {
		t.Fatalf("bounded deadline remaining = %s, want within (0, 3s]", rem)
	}
	if entry2.timeout != 2*time.Second {
		t.Fatalf("entry2.timeout = %s, want 2s", entry2.timeout)
	}
	a.finishRun(entry2, nil)
}

func TestExecuteAndDiscoverRecordTimedOutOnDeadlineExceeded(t *testing.T) {
	t.Run("replay_execute", func(t *testing.T) {
		root := t.TempDir()
		a, err := New(context.Background(), Config{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		ctx, entry, _, err := a.admitRun(runAdmission{phase: "admitted", timeout: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		// Wait for the run context to expire before execute runs openBankSession.
		<-ctx.Done()
		a.execute(ctx, entry, nil, tenantBinding{}, nil, StartRequest{Tenant: "north"})

		v, err := a.Get(entry.view.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !v.Finished || !v.TimedOut {
			t.Fatalf("replay view after deadline: Finished=%v TimedOut=%v Error=%q", v.Finished, v.TimedOut, v.Error)
		}
		if !strings.Contains(v.Error, context.DeadlineExceeded.Error()) {
			t.Fatalf("replay view error = %q, want deadline exceeded", v.Error)
		}
		runs := a.ListRuns()
		if len(runs.Runs) != 1 || !runs.Runs[0].TimedOut {
			t.Fatalf("ListRuns did not report TimedOut: %+v", runs.Runs)
		}
	})

	t.Run("discovery", func(t *testing.T) {
		root := t.TempDir()
		a, err := New(context.Background(), Config{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		ctx, entry, _, err := a.admitRun(runAdmission{phase: "discovering", timeout: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		a.discover(ctx, entry, DiscoveryRequest{Tenant: "north", Task: "check", Provider: DiscoveryProviderFixture})

		v, err := a.Get(entry.view.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !v.Finished || !v.TimedOut {
			t.Fatalf("discovery view after deadline: Finished=%v TimedOut=%v Error=%q", v.Finished, v.TimedOut, v.Error)
		}
		if v.Error == "" {
			t.Fatal("discovery view error should be populated on timeout")
		}
		// Discovery creates EvidenceDir and finalizes its journal before finishing,
		// so ExportContext must succeed even after timeout.
		dest := filepath.Join(t.TempDir(), "disc-timeout.zip")
		path, err := a.ExportContext(context.Background(), entry.view.RunID, dest)
		if err != nil {
			t.Fatalf("ExportContext after discovery timeout: %v", err)
		}
		zr, err := zip.OpenReader(path)
		if err != nil {
			t.Fatalf("open exported zip: %v", err)
		}
		defer zr.Close()
		if len(zr.File) == 0 {
			t.Fatal("exported zip has no files")
		}
		// Exporting again to the same path must never overwrite.
		if _, err := a.ExportContext(context.Background(), entry.view.RunID, dest); err == nil {
			t.Fatal("ExportContext overwrote an existing archive")
		}
	})
}

func TestExportContextDecoupledFromAppContext(t *testing.T) {
	root := t.TempDir()
	appCtx, cancelApp := context.WithCancel(context.Background())
	a, err := New(appCtx, Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	_, entry, _, err := a.admitRun(runAdmission{phase: "admitted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(entry.view.EvidenceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry.view.EvidenceDir, "events.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.finishRun(entry, nil)

	// Cancel appCtx: Export() fails, while ExportContext(freshCtx, ...) succeeds.
	cancelApp()
	dest := filepath.Join(t.TempDir(), "after-cancel.zip")
	if _, err := a.Export(entry.view.RunID, dest); err == nil {
		t.Fatal("Export should fail when appCtx is cancelled")
	}
	if _, err := a.ExportContext(context.Background(), entry.view.RunID, dest); err != nil {
		t.Fatalf("ExportContext with active context failed: %v", err)
	}
}

func TestServeStartAndDiscoveryBackwardCompatibility(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Verify both RPC handlers decode payloads with and without timeout_ms over
	// the real serve.Server. Using invalid tenant "west" lets DecodeStrict
	// succeed and hits handler validation without spawning a broker or bank.
	cases := []struct {
		op      string
		payload string
		wantErr string
	}{
		{"jarvis.run.start", `{"tenant":"west"}`, "tenant must be north or south"},
		{"jarvis.run.start", `{"tenant":"west","timeout_ms":5000}`, "tenant must be north or south"},
		{"jarvis.run.start", `{"tenant":"north","timeout_ms":-1}`, "timeout_ms must be non-negative"},
		{"jarvis.discovery.start", `{"tenant":"west","task":"hi"}`, "tenant must be north or south"},
		{"jarvis.discovery.start", `{"tenant":"west","task":"hi","timeout_ms":900000}`, "tenant must be north or south"},
		{"jarvis.discovery.start", `{"tenant":"north","task":"hi","timeout_ms":-1}`, "timeout_ms must be non-negative"},
	}
	for _, tc := range cases {
		t.Run(tc.op+"_"+tc.payload, func(t *testing.T) {
			resps := invokeServeRequests(t, a, []serve.Request{
				{ID: "req", Op: tc.op, Params: json.RawMessage(tc.payload)},
			})
			if len(resps) != 1 || resps[0].Error == nil {
				t.Fatalf("expected error %q, got %+v", tc.wantErr, resps)
			}
			serr := resps[0].Error
			if serr.Code == serve.ErrBadRequest {
				t.Fatalf("payload %s rejected by DecodeStrict: %+v", tc.payload, serr)
			}
			if !strings.Contains(serr.Message, tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", serr.Message, tc.wantErr)
			}
		})
	}
}

func TestTimeoutMSUpperBounds(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{
		Root:   root,
		Broker: filepath.Join(root, "missing-broker"),
		Bank:   filepath.Join(root, "missing-bank"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const runMax, discoveryMax = 24 * time.Hour, 15 * time.Minute // documented ceilings
	if MaxRunTimeout != runMax || MaxDiscoveryTimeout != discoveryMax {
		t.Fatalf("ceilings = %s / %s, want %s / %s", MaxRunTimeout, MaxDiscoveryTimeout, runMax, discoveryMax)
	}
	ms := func(d time.Duration) int64 { return int64(d / time.Millisecond) }
	over := func(err error) bool { return err != nil && strings.Contains(err.Error(), "exceeds maximum") }

	_, err = a.Start(StartRequest{Tenant: "north", TimeoutMS: ms(runMax) + 1})
	if !over(err) {
		t.Fatalf("Start at max+1ms: got %v, want exceeds-maximum error", err)
	}
	_, err = a.Start(StartRequest{Tenant: "north", TimeoutMS: ms(runMax)})
	if over(err) {
		t.Fatalf("Start at max rejected: %v", err)
	}
	_, err = a.Discover(DiscoveryRequest{Tenant: "north", Task: "check", TimeoutMS: ms(discoveryMax) + 1})
	if !over(err) {
		t.Fatalf("Discover at max+1ms: got %v, want exceeds-maximum error", err)
	}
	_, err = a.Discover(DiscoveryRequest{Tenant: "north", Task: "check", TimeoutMS: ms(discoveryMax)})
	if over(err) {
		t.Fatalf("Discover at max rejected: %v", err)
	}
}
