package evidence

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/bharathvbcr/Jarvis/internal/redact"
	"github.com/bharathvbcr/Jarvis/internal/trace"
)

// JournalVerification summarizes the validation of a v1 or v2 events.jsonl file.
type JournalVerification struct {
	SchemaVersion int `json:"schema_version"`
	RecordCount   int `json:"record_count"`
	TimingCount   int `json:"timing_count"`
}

// VerifyJournalFile reads and validates a v1 or v2 events.jsonl file.
func VerifyJournalFile(path string) (JournalVerification, error) {
	f, err := os.Open(path)
	if err != nil {
		return JournalVerification{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, trace.MaxEventsBytes+1)) // the decoder refuses the extra byte
	if err != nil {
		return JournalVerification{}, err
	}
	return VerifyJournalBytes(raw)
}

// VerifyJournalBytes decodes every line of events.jsonl (supporting both legacy
// v1 records without schema_version/timing and v2 records with six-clock timings)
// and verifies that timing durations are valid and all serialized event text
// fields are scrubbed of credentials and secret patterns.
func VerifyJournalBytes(raw []byte) (JournalVerification, error) {
	records, version, err := trace.DecodeEventsJSONL(raw)
	result := JournalVerification{SchemaVersion: version, RecordCount: len(records)}
	if err != nil {
		return result, err
	}
	for _, rec := range records {
		if rec.Timing != nil {
			result.TimingCount++
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64<<10), trace.MaxEventsBytes)
	lineNum := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		lineNum++
		var obj any
		if err := json.Unmarshal(line, &obj); err != nil {
			return result, fmt.Errorf("events.jsonl record %d: %w", lineNum, err)
		}
		if field, leaked := findUnredactedSecret("", obj); leaked {
			return result, fmt.Errorf("events.jsonl record %d: unredacted secret material in %s", lineNum, field)
		}
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	return result, nil
}

func findUnredactedSecret(path string, v any) (string, bool) {
	switch x := v.(type) {
	case string:
		if hasUnredactedSecret(x) {
			if path == "" {
				return "record", true
			}
			return path, true
		}
	case map[string]any:
		for k, val := range x {
			child := k
			if path != "" {
				child = path + "." + k
			}
			if field, leaked := findUnredactedSecret(child, val); leaked {
				return field, true
			}
		}
	case []any:
		for i, val := range x {
			child := fmt.Sprintf("%s[%d]", path, i)
			if field, leaked := findUnredactedSecret(child, val); leaked {
				return field, true
			}
		}
	}
	return "", false
}

func hasUnredactedSecret(text string) bool {
	return redact.ContainsSecret(text)
}
