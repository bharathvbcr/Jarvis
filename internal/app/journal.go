package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

const (
	frameIndexFile     = "frame-index.jsonl"
	frameIndexMaxBytes = 1 << 20
)

type frameIndexEntry struct {
	ObservationID string `json:"observation_id"`
	Prefix        string `json:"prefix"`
}

func validFramePrefix(prefix string) bool {
	if !strings.HasPrefix(prefix, "frame-") || len(prefix) <= len("frame-") {
		return false
	}
	if strings.ContainsAny(prefix, "/\\") || strings.Contains(prefix, "..") || filepath.Base(prefix) != prefix {
		return false
	}
	for i := len("frame-"); i < len(prefix); i++ {
		if prefix[i] < '0' || prefix[i] > '9' {
			return false
		}
	}
	return true
}

// loadFrameIndex reads and validates frame-index.jsonl under dir using
// readBounded. Blank or malformed lines and entries with invalid prefixes are
// ignored so callers can safely fall back to a bounded directory scan.
func loadFrameIndex(dir string) (map[string]string, error) {
	raw, err := readBounded(filepath.Join(dir, frameIndexFile), frameIndexMaxBytes)
	if err != nil {
		return nil, err
	}
	index := map[string]string{}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var entry frameIndexEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry.ObservationID == "" || !validFramePrefix(entry.Prefix) {
			continue
		}
		if _, exists := index[entry.ObservationID]; !exists {
			index[entry.ObservationID] = entry.Prefix
		}
	}
	return index, nil
}

// desktopJournal is the shared durable sink for discovery and frozen replay.
// Callers serialize access and supply only privacy-approved observations.
type desktopJournal struct {
	dir          string
	file         *os.File
	indexFile    *os.File
	frameIndex   map[string]string
	records      int
	imageBytes   int64
	journalBytes int64
	// sync is the only flush the journal issues: frame files, tree files and the
	// event line all go through it. It is (*os.File).Sync (F_FULLFSYNC on
	// darwin) except where a test counts the flushes.
	sync func(*os.File) error
}

func openDesktopJournal(dir string) (*desktopJournal, error) {
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return &desktopJournal{dir: dir, file: f, frameIndex: map[string]string{}, sync: (*os.File).Sync}, nil
}

func (j *desktopJournal) framePrefix(observationID string) (string, bool) {
	if j == nil || observationID == "" {
		return "", false
	}
	prefix, ok := j.frameIndex[observationID]
	return prefix, ok
}

func (j *desktopJournal) appendFrameIndex(observationID, prefix string) error {
	if observationID == "" || !validFramePrefix(prefix) {
		return nil
	}
	if j.frameIndex == nil {
		j.frameIndex = map[string]string{}
	}
	if _, exists := j.frameIndex[observationID]; !exists {
		j.frameIndex[observationID] = prefix
	}
	if j.indexFile == nil {
		f, err := os.OpenFile(filepath.Join(j.dir, frameIndexFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		j.indexFile = f
	}
	line, err := json.Marshal(frameIndexEntry{ObservationID: observationID, Prefix: prefix})
	if err != nil {
		return err
	}
	_, err = j.indexFile.Write(append(line, '\n'))
	return err
}

func (j *desktopJournal) close() error {
	if j == nil {
		return nil
	}
	var err error
	if j.indexFile != nil {
		f := j.indexFile
		j.indexFile = nil
		if j.sync != nil {
			err = errors.Join(err, j.sync(f))
		}
		err = errors.Join(err, f.Close())
	}
	if j.file != nil {
		err = errors.Join(err, j.file.Close())
	}
	return err
}

// encodeLine is the bytes of one events.jsonl line (without the newline) and
// encodeTree the bytes of one frame-NNNNNN.json file. They are the journal's
// wire contract, pinned by TestJournalEncodingIsStable.
//
// Both call encoding/json/v2 with the v1 option set, so the bytes are exactly
// what encoding/json v1 wrote (HTML escaping, null for nil slices, v1 omitempty
// and no zero-value fields added). Dropping an option changes the evidence
// format: v2's own defaults add "strategy_index":0, "pointer_motion":false and
// similar zero fields, write [] for nil slices, and stop escaping < > &.
func encodeLine(record computer.Record) ([]byte, error) {
	return jsonv2.Marshal(record, json.DefaultOptionsV1())
}
func encodeTree(o computer.Observation) ([]byte, error) {
	return jsonv2.Marshal(o, json.DefaultOptionsV1(), jsontext.WithIndent("  "))
}
func (j *desktopJournal) append(record computer.Record, frameSequence uint64) (computer.Record, []evidence.Artifact, error) {
	j.records++
	if j.records > 4096 {
		return record, nil, errors.New("run evidence record limit exceeded")
	}
	artifacts := []evidence.Artifact{}
	var indexedObsID, indexedPrefix string
	if record.Kind == "observation" && record.Observation != nil {
		o := *record.Observation
		imageBytes, err := base64.StdEncoding.DecodeString(o.Screenshot.Base64)
		if err != nil {
			return record, nil, err
		}
		j.imageBytes += int64(len(imageBytes))
		if j.imageBytes > 256<<20 {
			return record, nil, errors.New("run evidence exceeds 256 MiB")
		}
		prefix := fmt.Sprintf("frame-%06d", frameSequence)
		if err = writeAtomicSync(filepath.Join(j.dir, prefix+".png"), imageBytes, j.sync); err != nil {
			return record, nil, err
		}
		artifacts = append(artifacts, evidence.Artifact{ID: prefix, Path: prefix + ".png", SHA256: digest(imageBytes), SizeBytes: uint64(len(imageBytes))})
		o.Screenshot.Base64 = ""
		treeBytes, err := encodeTree(o)
		if err != nil {
			return record, nil, err
		}
		if err = writeAtomicSync(filepath.Join(j.dir, prefix+".json"), treeBytes, j.sync); err != nil {
			return record, nil, err
		}
		artifacts = append(artifacts, evidence.Artifact{ID: prefix + "-tree", Path: prefix + ".json", SHA256: digest(treeBytes), SizeBytes: uint64(len(treeBytes))})
		indexedObsID, indexedPrefix = o.ID, prefix
		record.Observation = &o
	}
	data, err := encodeLine(record)
	if err != nil {
		return record, nil, err
	}
	if len(data) > 1<<20 {
		return record, nil, errors.New("journal record exceeds one MiB")
	}
	j.journalBytes += int64(len(data) + 1)
	if j.journalBytes > 64<<20 {
		return record, nil, errors.New("journal exceeds 64 MiB")
	}
	if _, err = j.file.Write(append(data, '\n')); err != nil {
		return record, nil, err
	}
	if err = j.sync(j.file); err != nil {
		return record, nil, err
	}
	if indexedObsID != "" {
		if err = j.appendFrameIndex(indexedObsID, indexedPrefix); err != nil {
			return record, nil, err
		}
	}
	return record, artifacts, nil
}
