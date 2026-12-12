package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func populateTestFrames(tb testing.TB, dir string, count int, frameSize int) map[string]string {
	tb.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		tb.Fatal(err)
	}
	j, err := openDesktopJournal(dir)
	if err != nil {
		tb.Fatal(err)
	}
	j.sync = func(*os.File) error { return nil }
	wantBase64 := make(map[string]string, count)
	for i := 1; i <= count; i++ {
		obsID := fmt.Sprintf("obs-%06d", i)
		b64 := costFrame(frameSize, int64(i))
		wantBase64[obsID] = b64
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "observe",
			ActionID:    fmt.Sprintf("run:step-%d", i),
			Actor:       "automation",
			Epoch:       1,
			Observation: costObservation(obsID, b64, 10),
		}
		if _, _, err := j.append(rec, uint64(i)); err != nil {
			tb.Fatal(err)
		}
	}
	if err := j.close(); err != nil {
		tb.Fatal(err)
	}
	return wantBase64
}

func TestValidFramePrefix(t *testing.T) {
	valid := []string{"frame-000001", "frame-004096", "frame-0", "frame-1234567"}
	for _, p := range valid {
		if !validFramePrefix(p) {
			t.Errorf("validFramePrefix(%q) = false, want true", p)
		}
	}
	invalid := []string{
		"",
		"frame-",
		"../frame-000001",
		"frame-../outside",
		"frame-000001/../../etc/passwd",
		`frame-000001\..\outside`,
		"/etc/passwd",
		"sub/frame-000001",
		"frame-000001.json",
		"frame-abc",
		"other-000001",
		"frame-000001\x00",
	}
	for _, p := range invalid {
		if validFramePrefix(p) {
			t.Errorf("validFramePrefix(%q) = true, want false", p)
		}
	}
}

func TestFrameIndexColdLookupSkipsUnrelatedFrames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	want := populateTestFrames(t, dir, 25, 256)

	// Corrupt frame-000001.json so any linear directory scan fails immediately.
	if err := os.WriteFile(filepath.Join(dir, "frame-000001.json"), []byte("{not-json"), 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	e := &runEntry{view: RunView{RunID: "cold", EvidenceDir: dir, Finished: true}}
	a.runs["cold"] = e

	got, err := a.frame(context.Background(), "cold", "obs-000025")
	if err != nil {
		t.Fatalf("cold indexed lookup failed: %v", err)
	}
	if got.ID != "obs-000025" || got.Screenshot.Base64 != want["obs-000025"] {
		t.Fatalf("cold lookup returned wrong frame: id=%q len=%d", got.ID, len(got.Screenshot.Base64))
	}

	// Remove frame-index.jsonl; subsequent lookup must hit the cached in-memory map
	// without re-reading the sidecar or scanning frame-000001.json.
	if err := os.Remove(filepath.Join(dir, frameIndexFile)); err != nil {
		t.Fatal(err)
	}
	got2, err := a.frame(context.Background(), "cold", "obs-000012")
	if err != nil {
		t.Fatalf("cached lookup after cold load failed: %v", err)
	}
	if got2.ID != "obs-000012" || got2.Screenshot.Base64 != want["obs-000012"] {
		t.Fatalf("cached lookup returned wrong frame: id=%q", got2.ID)
	}
}

func TestFrameIndexWarmLookupReplayAndDiscovery(t *testing.T) {
	t.Run("frozen_replay", func(t *testing.T) {
		r := testRecorder(t)
		r.sync = func(*os.File) error { return nil }
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{view: RunView{RunID: "replay", EvidenceDir: r.dir}}
		a.runs["replay"] = e
		sink := a.replaySink(r, e)

		frame1 := costFrame(128, 10)
		frame2 := costFrame(128, 20)
		if err := sink(computer.Record{Kind: "observation", Stage: "observe", ActionID: "run:s1", Epoch: 1, Observation: costObservation("obs-replay-1", frame1, 5)}); err != nil {
			t.Fatal(err)
		}
		if err := sink(computer.Record{Kind: "observation", Stage: "observe_after", ActionID: "run:s1", Epoch: 1, Observation: costObservation("obs-replay-2", frame2, 5)}); err != nil {
			t.Fatal(err)
		}

		// Corrupt frame-000001.json and remove sidecar to prove lookup uses in-memory map.
		if err := os.WriteFile(filepath.Join(r.dir, "frame-000001.json"), []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(r.dir, frameIndexFile))

		got, err := a.frame(context.Background(), "replay", "obs-replay-2")
		if err != nil {
			t.Fatalf("warm replay lookup failed: %v", err)
		}
		if got.ID != "obs-replay-2" || got.Screenshot.Base64 != frame2 {
			t.Fatalf("warm replay lookup returned wrong observation: %q", got.ID)
		}
	})

	t.Run("discovery", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "discovery")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		j, err := openDesktopJournal(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer j.close()
		j.sync = func(*os.File) error { return nil }

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{view: RunView{RunID: "disc", EvidenceDir: dir}}
		a.runs["disc"] = e
		w := discoveryWriter{journal: j}

		frame1 := costFrame(128, 30)
		frame2 := costFrame(128, 40)
		if err := w.record(e, computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: 1, Observation: costObservation("obs-disc-1", frame1, 5)}); err != nil {
			t.Fatal(err)
		}
		if err := w.record(e, computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: 1, Observation: costObservation("obs-disc-2", frame2, 5)}); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, "frame-000001.json"), []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, frameIndexFile))

		got, err := a.frame(context.Background(), "disc", "obs-disc-2")
		if err != nil {
			t.Fatalf("warm discovery lookup failed: %v", err)
		}
		if got.ID != "obs-disc-2" || got.Screenshot.Base64 != frame2 {
			t.Fatalf("warm discovery lookup returned wrong observation: %q", got.ID)
		}
	})
}

func TestFrameIndexFallbacks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir string)
	}{
		{
			name: "missing_sidecar",
			mutate: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, frameIndexFile)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "truncated_sidecar",
			mutate: func(t *testing.T, dir string) {
				raw := `{"observation_id":"obs-000001","prefix":"frame-000001"}` + "\n" + `{"observation_id":"obs-000005","prefix":"fra`
				if err := os.WriteFile(filepath.Join(dir, frameIndexFile), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "tampered_wrong_observation_id",
			mutate: func(t *testing.T, dir string) {
				// Point obs-000005 to frame-000001 (whose JSON has ID obs-000001).
				raw := `{"observation_id":"obs-000005","prefix":"frame-000001"}` + "\n"
				if err := os.WriteFile(filepath.Join(dir, frameIndexFile), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "stale_missing_prefix",
			mutate: func(t *testing.T, dir string) {
				raw := `{"observation_id":"obs-000005","prefix":"frame-000999"}` + "\n"
				if err := os.WriteFile(filepath.Join(dir, frameIndexFile), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "oversized_sidecar",
			mutate: func(t *testing.T, dir string) {
				// Exceed the 1 MiB readBounded cap on frame-index.jsonl.
				big := bytes.Repeat([]byte("a"), frameIndexMaxBytes+128)
				if err := os.WriteFile(filepath.Join(dir, frameIndexFile), big, 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "run")
			want := populateTestFrames(t, dir, 5, 128)
			tc.mutate(t, dir)

			a, err := New(context.Background(), Config{Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()

			a.runs["cold"] = &runEntry{view: RunView{RunID: "cold", EvidenceDir: dir, Finished: true}}
			got, err := a.frame(context.Background(), "cold", "obs-000005")
			if err != nil {
				t.Fatalf("fallback lookup failed: %v", err)
			}
			if got.ID != "obs-000005" || got.Screenshot.Base64 != want["obs-000005"] {
				t.Fatalf("fallback returned wrong frame: id=%q", got.ID)
			}
		})
	}
}

func TestFrameIndexRejectsPathTraversalPrefixes(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "evidence")
	populateTestFrames(t, dir, 2, 64)

	// Place a decoy frame outside EvidenceDir that would match obs-escape if traversal worked.
	decoyObs := costObservation("obs-escape", "", 2)
	decoyJSON, err := json.Marshal(decoyObs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.json"), decoyJSON, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.png"), []byte("secret-png"), 0600); err != nil {
		t.Fatal(err)
	}

	malicious := strings.Join([]string{
		`{"observation_id":"obs-escape","prefix":"../outside"}`,
		`{"observation_id":"obs-escape","prefix":"frame-../outside"}`,
		`{"observation_id":"obs-escape","prefix":"` + filepath.ToSlash(filepath.Join(parent, "outside")) + `"}`,
		`{"observation_id":"obs-escape","prefix":"sub/frame-000001"}`,
		`{"observation_id":"obs-escape","prefix":"frame-000001.json"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, frameIndexFile), []byte(malicious), 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	a.runs["cold"] = &runEntry{view: RunView{RunID: "cold", EvidenceDir: dir, Finished: true}}
	if got, err := a.frame(context.Background(), "cold", "obs-escape"); err == nil {
		t.Fatalf("path traversal prefix succeeded and returned %+v", got)
	}
}

func TestExportIncludesFrameIndexSidecarCleanly(t *testing.T) {
	r := testRecorder(t)
	r.sync = func(*os.File) error { return nil }
	frame := base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	if err := r.Record(computer.Record{
		Kind:        "observation",
		Stage:       "observe",
		ActionID:    "run:step-1",
		Actor:       "automation",
		Epoch:       1,
		Observation: costObservation("obs-export-1", frame, 3),
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Finish(computer.RunResult{State: workflow.State{Phase: workflow.Completed, Epoch: 1}}, nil); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	a.runs["complete"] = &runEntry{view: RunView{RunID: "complete", Finished: true, EvidenceDir: r.dir}}
	dest := filepath.Join(t.TempDir(), "export.zip")
	if _, err := a.Export("complete", dest); err != nil {
		t.Fatalf("export with frame-index.jsonl failed: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, wantName := range []string{"bundle.json", "events.jsonl", "frame-000001.json", "frame-000001.png", frameIndexFile} {
		if !names[wantName] {
			t.Errorf("exported zip missing %q (got %v)", wantName, names)
		}
	}
}

func BenchmarkFrameGet(b *testing.B) {
	const frameCount = 500
	targetObs := fmt.Sprintf("obs-%06d", frameCount)

	indexedDir := filepath.Join(b.TempDir(), "indexed")
	populateTestFrames(b, indexedDir, frameCount, 4<<10)

	unindexedDir := filepath.Join(b.TempDir(), "unindexed")
	populateTestFrames(b, unindexedDir, frameCount, 4<<10)
	if err := os.Remove(filepath.Join(unindexedDir, frameIndexFile)); err != nil {
		b.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close()

	b.Run("warm_indexed", func(b *testing.B) {
		e := &runEntry{view: RunView{RunID: "warm", EvidenceDir: indexedDir, Finished: true}}
		a.runs["warm"] = e
		if _, err := a.frame(context.Background(), "warm", targetObs); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := a.frame(context.Background(), "warm", targetObs); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("cold_indexed", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			a.runs["cold"] = &runEntry{view: RunView{RunID: "cold", EvidenceDir: indexedDir, Finished: true}}
			if _, err := a.frame(context.Background(), "cold", targetObs); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("linear_scan", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			a.runs["scan"] = &runEntry{view: RunView{RunID: "scan", EvidenceDir: unindexedDir, Finished: true}}
			if _, err := a.frame(context.Background(), "scan", targetObs); err != nil {
				b.Fatal(err)
			}
		}
	})
}
