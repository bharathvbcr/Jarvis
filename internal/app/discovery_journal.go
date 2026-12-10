package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type discoveryWriter struct {
	mu           sync.Mutex
	journal      *desktopJournal
	timelineFile *os.File
	timelineSeq  uint64
	sequence     uint64
	artifacts    []evidence.Artifact
	lastAction   string
}

func openDiscoveryTimeline(dir string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, "discovery-timeline.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

func (w *discoveryWriter) record(e *runEntry, r computer.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.journal == nil {
		return errors.New("discovery desktop journal unavailable")
	}
	w.sequence++
	stored, artifacts, err := w.journal.append(r, w.sequence)
	if err != nil {
		return err
	}
	w.artifacts = append(w.artifacts, artifacts...)
	if r.Kind == "action_started" {
		w.lastAction = r.ActionID
	}
	return e.appendRecord(stored)
}

// recordDiscovery appends one telemetry event to discovery-timeline.jsonl and
// the in-memory RunView.DiscoveryEvents slice, leaving events.jsonl untouched.
func (w *discoveryWriter) recordDiscovery(e *runEntry, ev DiscoveryEvent) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timelineSeq++
	ev.Sequence = w.timelineSeq
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if w.timelineFile != nil {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := w.timelineFile.Write(append(line, '\n')); err != nil {
			return err
		}
		syncFn := (*os.File).Sync
		if w.journal != nil && w.journal.sync != nil {
			syncFn = w.journal.sync
		}
		if err := syncFn(w.timelineFile); err != nil {
			return err
		}
	}
	if e != nil {
		e.appendDiscoveryEvent(ev)
	}
	return nil
}

func (w *discoveryWriter) lastActionID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastAction
}
func (w *discoveryWriter) reconciliation(report Reconciliation) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	artifact, err := storeReconciliation(w.journal.dir, report)
	if err != nil {
		return err
	}
	w.artifacts = append(w.artifacts, artifact)
	return nil
}
func (w *discoveryWriter) finish(runID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var timelineErr error
	if w.timelineFile != nil {
		timelineErr = w.timelineFile.Close()
		w.timelineFile = nil
	}
	if err := w.journal.file.Close(); err != nil {
		return errors.Join(err, timelineErr)
	}
	raw, err := readBounded(filepath.Join(w.journal.dir, "events.jsonl"), 64<<20)
	if err != nil {
		return errors.Join(err, timelineErr)
	}
	artifacts := append([]evidence.Artifact{}, w.artifacts...)
	artifacts = append(artifacts, evidence.Artifact{ID: "desktop-journal", Path: "events.jsonl", SHA256: digest(raw), SizeBytes: uint64(len(raw))})
	err = writeJSON(filepath.Join(w.journal.dir, "desktop-artifacts.json"), struct {
		SchemaVersion int                 `json:"schema_version"`
		RunID         string              `json:"run_id"`
		Acceptance    string              `json:"acceptance"`
		Artifacts     []evidence.Artifact `json:"artifacts"`
	}{1, runID, "not_evaluated", artifacts})
	return errors.Join(err, timelineErr)
}
