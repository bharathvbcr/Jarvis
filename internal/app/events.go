package app

import (
	"encoding/json"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	EventJobStatus     = "job.status"
	EventDiagnosticLog = "diagnostic.log"
)

// Event is a server-pushed structured notification frame emitted on protocol v2.
type Event struct {
	Event     string          `json:"event"`
	Timestamp string          `json:"timestamp,omitempty"`
	Level     string          `json:"level,omitempty"`
	Message   string          `json:"message,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// SetEventSink installs a callback for server-pushed events (job status
// transitions and redacted diagnostic logs). Passing nil clears the sink.
func (a *App) SetEventSink(sink func(Event)) {
	a.eventMu.Lock()
	a.eventSink = sink
	a.eventMu.Unlock()
}

func (a *App) emitEvent(ev Event) {
	a.eventMu.Lock()
	sink := a.eventSink
	a.eventMu.Unlock()
	if sink == nil {
		return
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	sink(ev)
}

func (a *App) watchedValues() []string {
	a.mu.Lock()
	entries := make([]*runEntry, 0, len(a.runs))
	for _, e := range a.runs {
		if e != nil {
			entries = append(entries, e)
		}
	}
	a.mu.Unlock()

	var watched []string
	for _, e := range entries {
		e.mu.Lock()
		watched = append(watched, e.privacy.Watched...)
		e.mu.Unlock()
	}
	return watched
}

func (a *App) redactText(text string) string {
	scrubber := credentials.NewScrubber()
	if a.credentials != nil {
		scrubber.WatchAll(a.credentials)
	}
	return redactWatched(scrubber.Clean(text), a.watchedValues())
}

// EmitDiagnostic redacts message against all configured credentials and watched
// sensitive inputs before emitting a structured diagnostic.log event.
func (a *App) EmitDiagnostic(level, message string) {
	if level == "" {
		level = "info"
	}
	redacted := a.redactText(message)
	a.emitEvent(Event{
		Event:     EventDiagnosticLog,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Level:     level,
		Message:   redacted,
	})
}

func (a *App) emitJobStatus(view JobView) {
	if view.Error != "" {
		view.Error = a.redactText(view.Error)
	}
	raw, err := json.Marshal(view)
	if err != nil {
		return
	}
	a.emitEvent(Event{
		Event:     EventJobStatus,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Data:      raw,
	})
}
