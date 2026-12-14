package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

func testFrameObservation(id, title string, pngBytes []byte) *computer.Observation {
	return &computer.Observation{
		ID:               id,
		Epoch:            1,
		CapturedAtMillis: 1000,
		TreeAtMillis:     900,
		Complete:         true,
		Window:           computer.Window{PID: 42, ID: 7, Title: title, ProcessIdentity: "bank", Foreground: true, Scale: 1},
		Screenshot:       computer.Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString(pngBytes), Width: 100, Height: 80},
	}
}

func TestFrameLookupIndexedReplay(t *testing.T) {
	const totalFrames = 200
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	recorder := testRecorder(t)
	recorder.sync = func(*os.File) error { return nil }
	e := &runEntry{view: RunView{RunID: "replay", EvidenceDir: recorder.dir}}
	a.runs["replay"] = e
	sink := a.replaySink(recorder, e)

	for i := range totalFrames {
		obsID := fmt.Sprintf("obs-%04d", i)
		png := []byte(fmt.Sprintf("replay-png-%04d", i))
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "observe",
			Epoch:       1,
			Observation: testFrameObservation(obsID, fmt.Sprintf("Win %d", i), png),
		}
		if err := sink(rec); err != nil {
			t.Fatalf("sink frame %d: %v", i, err)
		}
	}

	e.mu.Lock()
	indexedCount := len(e.frameIndex)
	scannedBefore := e.frameIndexScanned
	e.mu.Unlock()
	if indexedCount != totalFrames {
		t.Fatalf("frameIndex has %d entries, want %d", indexedCount, totalFrames)
	}
	if scannedBefore {
		t.Fatal("frameIndexScanned should be false before any fallback scan")
	}

	// Corrupt and remove early frames to verify lookup reads only the indexed target frame.
	if err := os.WriteFile(filepath.Join(recorder.dir, "frame-000001.json"), []byte("{not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(recorder.dir, "frame-000002.json")); err != nil {
		t.Fatal(err)
	}

	lastID := fmt.Sprintf("obs-%04d", totalFrames-1)
	wantB64 := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("replay-png-%04d", totalFrames-1)))
	got, err := a.frame(context.Background(), "replay", lastID)
	if err != nil {
		t.Fatalf("a.frame(%q): %v", lastID, err)
	}
	if got.ID != lastID || got.Screenshot.Base64 != wantB64 {
		t.Fatalf("got observation (%q, len=%d), want (%q, len=%d)", got.ID, len(got.Screenshot.Base64), lastID, len(wantB64))
	}

	e.mu.Lock()
	scannedAfter := e.frameIndexScanned
	e.mu.Unlock()
	if scannedAfter {
		t.Fatal("indexed replay lookup unexpectedly triggered a directory scan")
	}
}

func TestFrameLookupIndexedDiscovery(t *testing.T) {
	const totalFrames = 200
	dir := t.TempDir()
	journal := openTestJournal(t, dir)
	journal.sync = func(*os.File) error { return nil }

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	w := &discoveryWriter{journal: journal}
	e := &runEntry{view: RunView{RunID: "discovery", EvidenceDir: dir}}
	a.runs["discovery"] = e

	for i := range totalFrames {
		obsID := fmt.Sprintf("disc-%04d", i)
		png := []byte(fmt.Sprintf("disc-png-%04d", i))
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "discovery_capture",
			Epoch:       1,
			Observation: testFrameObservation(obsID, fmt.Sprintf("Disc %d", i), png),
		}
		if err := w.record(e, rec); err != nil {
			t.Fatalf("discovery record %d: %v", i, err)
		}
	}

	// Corrupt early frames to prove only the indexed frame is read.
	if err := os.WriteFile(filepath.Join(dir, "frame-000001.json"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	lastID := fmt.Sprintf("disc-%04d", totalFrames-1)
	wantB64 := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("disc-png-%04d", totalFrames-1)))
	got, err := a.frame(context.Background(), "discovery", lastID)
	if err != nil {
		t.Fatalf("a.frame(%q): %v", lastID, err)
	}
	if got.ID != lastID || got.Screenshot.Base64 != wantB64 {
		t.Fatalf("got observation (%q, b64=%q), want (%q, b64=%q)", got.ID, got.Screenshot.Base64, lastID, wantB64)
	}

	e.mu.Lock()
	scannedAfter := e.frameIndexScanned
	e.mu.Unlock()
	if scannedAfter {
		t.Fatal("indexed discovery lookup unexpectedly triggered a directory scan")
	}
}

func TestFrameLookupColdRunFallbackPopulatesIndex(t *testing.T) {
	const totalFrames = 25
	dir := t.TempDir()
	journal := openTestJournal(t, dir)
	journal.sync = func(*os.File) error { return nil }

	for i := range totalFrames {
		obsID := fmt.Sprintf("cold-%04d", i)
		png := []byte(fmt.Sprintf("cold-png-%04d", i))
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "observe",
			Epoch:       1,
			Observation: testFrameObservation(obsID, fmt.Sprintf("Cold %d", i), png),
		}
		if _, _, err := journal.append(rec, uint64(i+1)); err != nil {
			t.Fatalf("append frame %d: %v", i, err)
		}
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	e := &runEntry{view: RunView{RunID: "cold", EvidenceDir: dir}}
	a.runs["cold"] = e

	// First lookup performs one cold scan and populates all frames.
	got, err := a.frame(context.Background(), "cold", "cold-0024")
	if err != nil {
		t.Fatalf("first cold lookup: %v", err)
	}
	if got.ID != "cold-0024" {
		t.Fatalf("got %q, want cold-0024", got.ID)
	}

	e.mu.Lock()
	scanned := e.frameIndexScanned
	count := len(e.frameIndex)
	e.mu.Unlock()
	if !scanned {
		t.Fatal("expected frameIndexScanned=true after cold scan")
	}
	if count != totalFrames {
		t.Fatalf("cold scan populated %d frames, want %d", count, totalFrames)
	}

	// Remove unrelated earlier frames; subsequent indexed lookup must not rescan.
	for i := 1; i <= 9; i++ {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("frame-%06d.json", i))); err != nil {
			t.Fatal(err)
		}
	}
	got2, err := a.frame(context.Background(), "cold", "cold-0009")
	if err != nil {
		t.Fatalf("second lookup from populated index: %v", err)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte("cold-png-0009"))
	if got2.ID != "cold-0009" || got2.Screenshot.Base64 != wantB64 {
		t.Fatalf("got (%q, %q), want (cold-0009, %q)", got2.ID, got2.Screenshot.Base64, wantB64)
	}

	// Unknown ID after scan should return not found without erroring on removed dir.
	if _, err := a.frame(context.Background(), "cold", "does-not-exist"); err == nil || err.Error() != "observation frame not found" {
		t.Fatalf("unknown observation error = %v, want 'observation frame not found'", err)
	}
}

func TestFrameLookupDuplicateObservationIDTieBreaking(t *testing.T) {
	t.Run("live_write", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		w := &discoveryWriter{journal: journal}
		e := &runEntry{view: RunView{RunID: "dup-live", EvidenceDir: dir}}
		a.runs["dup-live"] = e

		if err := w.record(e, computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("dup", "first", []byte("png-1"))}); err != nil {
			t.Fatal(err)
		}
		if err := w.record(e, computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("dup", "second", []byte("png-2"))}); err != nil {
			t.Fatal(err)
		}

		got, err := a.frame(context.Background(), "dup-live", "dup")
		if err != nil {
			t.Fatal(err)
		}
		if got.Window.Title != "first" || got.Screenshot.Base64 != base64.StdEncoding.EncodeToString([]byte("png-1")) {
			t.Fatalf("expected first duplicate frame, got title=%q", got.Window.Title)
		}
	})

	t.Run("cold_scan", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }

		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("dup", "first", []byte("png-1"))}, 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("dup", "second", []byte("png-2"))}, 2); err != nil {
			t.Fatal(err)
		}

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{view: RunView{RunID: "dup-cold", EvidenceDir: dir}}
		a.runs["dup-cold"] = e

		got, err := a.frame(context.Background(), "dup-cold", "dup")
		if err != nil {
			t.Fatal(err)
		}
		if got.Window.Title != "first" || got.Screenshot.Base64 != base64.StdEncoding.EncodeToString([]byte("png-1")) {
			t.Fatalf("expected first duplicate frame on cold scan, got title=%q", got.Window.Title)
		}
	})
}

func TestFrameLookupRecoveryFromMissingCorruptOrMismatchedIndexedFile(t *testing.T) {
	t.Run("missing_indexed_file", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }

		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("obs-1", "recovered", []byte("png-2"))}, 2); err != nil {
			t.Fatal(err)
		}

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{
			view:              RunView{RunID: "run", EvidenceDir: dir},
			frameIndex:        map[string]string{"obs-1": "frame-000001"},
			frameIndexScanned: true,
		}
		a.runs["run"] = e

		got, err := a.frame(context.Background(), "run", "obs-1")
		if err != nil {
			t.Fatalf("expected recovery from missing file, got: %v", err)
		}
		if got.Window.Title != "recovered" {
			t.Fatalf("got title %q, want recovered", got.Window.Title)
		}
		e.mu.Lock()
		refreshed := e.frameIndex["obs-1"]
		e.mu.Unlock()
		if refreshed != "frame-000002" {
			t.Fatalf("index entry = %q, want frame-000002", refreshed)
		}
	})

	t.Run("corrupt_indexed_file", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }

		if err := os.WriteFile(filepath.Join(dir, "frame-000001.json"), []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("obs-1", "good", []byte("png-good"))}, 2); err != nil {
			t.Fatal(err)
		}

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{
			view:              RunView{RunID: "run", EvidenceDir: dir},
			frameIndex:        map[string]string{"obs-1": "frame-000001"},
			frameIndexScanned: true,
		}
		a.runs["run"] = e

		got, err := a.frame(context.Background(), "run", "obs-1")
		if err != nil {
			t.Fatalf("expected recovery from corrupt file, got: %v", err)
		}
		if got.Window.Title != "good" {
			t.Fatalf("got title %q, want good", got.Window.Title)
		}
		e.mu.Lock()
		refreshed := e.frameIndex["obs-1"]
		e.mu.Unlock()
		if refreshed != "frame-000002" {
			t.Fatalf("index entry = %q, want frame-000002", refreshed)
		}
	})

	t.Run("mismatched_observation_id", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }

		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("obs-1", "one", []byte("png-1"))}, 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("obs-2", "two", []byte("png-2"))}, 2); err != nil {
			t.Fatal(err)
		}

		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		// Deliberately point obs-2 to frame-000001 (which contains obs-1).
		e := &runEntry{
			view:              RunView{RunID: "run", EvidenceDir: dir},
			frameIndex:        map[string]string{"obs-2": "frame-000001"},
			frameIndexScanned: true,
		}
		a.runs["run"] = e

		got, err := a.frame(context.Background(), "run", "obs-2")
		if err != nil {
			t.Fatalf("expected recovery from mismatched observation ID, got: %v", err)
		}
		if got.ID != "obs-2" || got.Window.Title != "two" {
			t.Fatalf("got (%q, %q), want (obs-2, two)", got.ID, got.Window.Title)
		}
		e.mu.Lock()
		refreshed := e.frameIndex["obs-2"]
		e.mu.Unlock()
		if refreshed != "frame-000002" {
			t.Fatalf("index entry = %q, want frame-000002", refreshed)
		}
	})

	t.Run("stale_entry_deleted_when_absent", func(t *testing.T) {
		dir := t.TempDir()
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		e := &runEntry{
			view:              RunView{RunID: "run", EvidenceDir: dir},
			frameIndex:        map[string]string{"obs-gone": "frame-000099"},
			frameIndexScanned: true,
		}
		a.runs["run"] = e

		if _, err := a.frame(context.Background(), "run", "obs-gone"); err == nil || err.Error() != "observation frame not found" {
			t.Fatalf("got err=%v, want observation frame not found", err)
		}
		e.mu.Lock()
		_, stillPresent := e.frameIndex["obs-gone"]
		e.mu.Unlock()
		if stillPresent {
			t.Fatal("stale missing index entry should be removed after fallback scan")
		}
	})
}

func TestFrameLookupPathPrefixValidation(t *testing.T) {
	validCases := []string{"frame-000001", "frame-123456"}
	for _, p := range validCases {
		if !validFramePrefix(p) {
			t.Errorf("validFramePrefix(%q) = false, want true", p)
		}
	}
	invalidCases := []string{
		"",
		"frame-",
		"other-000001",
		"../frame-000001",
		"frame-../secret",
		"frame-/000001",
		`frame-\000001`,
		"frame-000001\x00",
	}
	for _, p := range invalidCases {
		if validFramePrefix(p) {
			t.Errorf("validFramePrefix(%q) = true, want false", p)
		}
	}

	// Place a valid observation JSON + PNG outside EvidenceDir to verify traversal prefixes are never read.
	parent := t.TempDir()
	evidenceDir := filepath.Join(parent, "evidence")
	if err := os.MkdirAll(evidenceDir, 0700); err != nil {
		t.Fatal(err)
	}
	outsideObs := testFrameObservation("secret-obs", "outside", []byte("secret-png"))
	outsideObs.Screenshot.Base64 = ""
	raw, err := encodeTree(*outsideObs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "frame-secret.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "frame-secret.png"), []byte("secret-png"), 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	e := &runEntry{
		view:       RunView{RunID: "run", EvidenceDir: evidenceDir},
		frameIndex: map[string]string{"secret-obs": "../frame-secret"},
	}
	a.runs["run"] = e

	if _, err := a.frame(context.Background(), "run", "secret-obs"); err == nil || err.Error() != "observation frame not found" {
		t.Fatalf("traversal prefix should not read outside EvidenceDir; got err=%v", err)
	}
	e.mu.Lock()
	_, exists := e.frameIndex["secret-obs"]
	e.mu.Unlock()
	if exists {
		t.Fatal("invalid traversal prefix should be evicted from frameIndex")
	}
}

func TestFrameLookupUnknownAndCanceledContext(t *testing.T) {
	dir := t.TempDir()
	journal := openTestJournal(t, dir)
	journal.sync = func(*os.File) error { return nil }
	if _, _, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: testFrameObservation("obs-1", "one", []byte("png-1"))}, 1); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	e := &runEntry{view: RunView{RunID: "run", EvidenceDir: dir}}
	a.runs["run"] = e

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.frame(canceled, "run", "obs-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context error = %v, want context.Canceled", err)
	}
	e.mu.Lock()
	scanned := e.frameIndexScanned
	e.mu.Unlock()
	if scanned {
		t.Fatal("canceled lookup must not mark frameIndexScanned=true")
	}

	if _, err := a.frame(context.Background(), "run", "unknown"); err == nil || err.Error() != "observation frame not found" {
		t.Fatalf("unknown observation error = %v, want observation frame not found", err)
	}
}

// A frame written after a directory scan has marked the index as scanned must
// still be found: the live write path has to keep recording into the index,
// otherwise a.frame would answer "not found" for it.
func TestFrameLookupFrameWrittenAfterScanIsFound(t *testing.T) {
	const priorFrames = 5
	scanThenWrite := func(t *testing.T, a *App, runID string, e *runEntry, write func(i int) error) {
		t.Helper()
		for i := range priorFrames {
			if err := write(i); err != nil {
				t.Fatalf("write frame %d: %v", i, err)
			}
		}
		if _, err := a.frame(context.Background(), runID, "unknown-observation"); err == nil || err.Error() != "observation frame not found" {
			t.Fatalf("unknown observation error = %v, want observation frame not found", err)
		}
		e.mu.Lock()
		scanned := e.frameIndexScanned
		e.mu.Unlock()
		if !scanned {
			t.Fatal("expected frameIndexScanned=true after unknown-id lookup")
		}
		if err := write(priorFrames); err != nil {
			t.Fatalf("write frame %d after scan: %v", priorFrames, err)
		}
		wantID := fmt.Sprintf("late-%04d", priorFrames)
		got, err := a.frame(context.Background(), runID, wantID)
		if err != nil {
			t.Fatalf("a.frame(%q) after scan: %v", wantID, err)
		}
		wantB64 := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("late-png-%04d", priorFrames)))
		if got.ID != wantID || got.Screenshot.Base64 != wantB64 {
			t.Fatalf("got (%q, %q), want (%q, %q)", got.ID, got.Screenshot.Base64, wantID, wantB64)
		}
	}
	rec := func(i int) computer.Record {
		return computer.Record{
			Kind:        "observation",
			Stage:       "observe",
			Epoch:       1,
			Observation: testFrameObservation(fmt.Sprintf("late-%04d", i), fmt.Sprintf("Late %d", i), []byte(fmt.Sprintf("late-png-%04d", i))),
		}
	}

	t.Run("replay_sink", func(t *testing.T) {
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		recorder := testRecorder(t)
		recorder.sync = func(*os.File) error { return nil }
		e := &runEntry{view: RunView{RunID: "replay-late", EvidenceDir: recorder.dir}}
		a.runs["replay-late"] = e
		sink := a.replaySink(recorder, e)
		scanThenWrite(t, a, "replay-late", e, func(i int) error { return sink(rec(i)) })
	})

	t.Run("discovery_writer", func(t *testing.T) {
		dir := t.TempDir()
		journal := openTestJournal(t, dir)
		journal.sync = func(*os.File) error { return nil }
		a, err := New(context.Background(), Config{Root: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		w := &discoveryWriter{journal: journal}
		e := &runEntry{view: RunView{RunID: "disc-late", EvidenceDir: dir}}
		a.runs["disc-late"] = e
		scanThenWrite(t, a, "disc-late", e, func(i int) error { return w.record(e, rec(i)) })
	})
}

func BenchmarkFrameLookup(b *testing.B) {
	const totalFrames = 500
	dir := b.TempDir()
	journal := openTestJournal(b, dir)
	journal.sync = func(*os.File) error { return nil }

	frameB64 := costFrame(32<<10, 42)
	index := make(map[string]string, totalFrames)
	for i := range totalFrames {
		obsID := fmt.Sprintf("obs-%04d", i)
		rec := computer.Record{
			Kind:        "observation",
			Stage:       "observe",
			Epoch:       1,
			Observation: costObservation(obsID, frameB64, 20),
		}
		_, artifacts, err := journal.append(rec, uint64(i+1))
		if err != nil {
			b.Fatal(err)
		}
		index[obsID] = artifacts[0].ID
	}

	a, err := New(context.Background(), Config{Root: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close()

	targetID := fmt.Sprintf("obs-%04d", totalFrames-1)

	b.Run("indexed_500", func(b *testing.B) {
		e := &runEntry{
			view:       RunView{RunID: "bench-indexed", EvidenceDir: dir},
			frameIndex: index,
		}
		a.runs["bench-indexed"] = e
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			o, err := a.frame(context.Background(), "bench-indexed", targetID)
			if err != nil || o.ID != targetID {
				b.Fatalf("indexed lookup failed: id=%q err=%v", o.ID, err)
			}
		}
	})

	b.Run("cold_scan_500", func(b *testing.B) {
		e := &runEntry{
			view: RunView{RunID: "bench-cold", EvidenceDir: dir},
		}
		a.runs["bench-cold"] = e
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			e.frameIndex = nil
			e.frameIndexScanned = false
			b.StartTimer()
			o, err := a.frame(context.Background(), "bench-cold", targetID)
			if err != nil || o.ID != targetID {
				b.Fatalf("cold scan lookup failed: id=%q err=%v", o.ID, err)
			}
		}
	})
}
