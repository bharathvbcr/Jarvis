package app

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	offline "github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	SeverityOK      = "ok"
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityError   = "error"

	maxPresentationRows = 64
)

// Presentation is an additive, backend-authored operator summary attached to
// protocol version 1 responses. Clients must never use presentation fields for
// safety, approval, or authorization gates.
type Presentation struct {
	Title       string                `json:"title"`
	Severity    string                `json:"severity"`
	Summary     string                `json:"summary,omitempty"`
	Metadata    []PresentationKV      `json:"metadata,omitempty"`
	Sections    []PresentationSection `json:"sections,omitempty"`
	Remediation []string              `json:"remediation,omitempty"`
}

// PresentationKV is a single plain-language key-value metadata row.
type PresentationKV struct {
	Label    string `json:"label"`
	Value    string `json:"value"`
	Badge    string `json:"badge,omitempty"`
	Severity string `json:"severity,omitempty"`
}

// PresentationSection is a typed visual block rendered by the workbench inspector.
// Kind is one of "banner", "checklist", "table", or "callout".
type PresentationSection struct {
	Kind     string                  `json:"kind"`
	Title    string                  `json:"title,omitempty"`
	Severity string                  `json:"severity,omitempty"`
	Body     string                  `json:"body,omitempty"`
	Items    []PresentationCheckItem `json:"items,omitempty"`
	Columns  []string                `json:"columns,omitempty"`
	Rows     []PresentationTableRow  `json:"rows,omitempty"`
}

// PresentationCheckItem is one status row inside a checklist section.
type PresentationCheckItem struct {
	Label       string `json:"label"`
	Status      string `json:"status"`
	Severity    string `json:"severity,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Remediation string `json:"remediation,omitempty"`
}

// PresentationTableRow is one row inside a table section.
type PresentationTableRow struct {
	Cells    []string `json:"cells"`
	Badge    string   `json:"badge,omitempty"`
	Severity string   `json:"severity,omitempty"`
}

func displayOperation(op string) string {
	switch op {
	case "jarvis.doctor":
		return "Diagnostics check"
	case "jarvis.evidence.verify":
		return "Evidence verification"
	case "jarvis.evidence.export":
		return "Evidence export"
	case "jarvis.frame.get":
		return "Historical frame"
	case "jarvis.anchor.create":
		return "Visual anchor"
	case "jarvis.catalog.list":
		return "Catalog refresh"
	case "jarvis.catalog.history":
		return "Promotion history"
	case "jarvis.catalog.promote":
		return "Catalog promotion"
	case "jarvis.capability.read":
		return "Load capability"
	case "jarvis.capability.compile":
		return "Compile capability"
	case "jarvis.run.start":
		return "Start session"
	case "jarvis.run.list":
		return "Session registry"
	case "jarvis.run.get":
		return "Session snapshot"
	case "jarvis.run.control":
		return "Session control"
	case "jarvis.run.assist":
		return "Assisted recovery"
	case "jarvis.discovery.start":
		return "Start discovery"
	case "jarvis.discovery.get":
		return "Discovery status"
	case "jarvis.trace.load":
		return "Load offline trace"
	case "jarvis.trace.replay":
		return "Deterministic trace replay"
	case "jarvis.codegen":
		return "Generate Go binding"
	case "jarvis.key.set":
		return "Configure Gemini credential"
	default:
		trimmed := strings.TrimPrefix(op, "jarvis.")
		trimmed = strings.ReplaceAll(trimmed, ".", " ")
		trimmed = strings.ReplaceAll(trimmed, "_", " ")
		return sentenceCase(trimmed)
	}
}

func displayJobStatus(status string) string {
	switch status {
	case "pending":
		return "Pending"
	case "running":
		return "Running"
	case "succeeded":
		return "Completed"
	case "failed":
		return "Failed"
	case "cancelled":
		return "Cancelled"
	default:
		return sentenceCase(strings.ReplaceAll(status, "_", " "))
	}
}

func displayPhase(phase workflow.Phase) string {
	switch string(phase) {
	case "admitted":
		return "Admitted"
	case "ready":
		return "Ready"
	case "observing":
		return "Observing"
	case "awaiting_approval":
		return "Awaiting approval"
	case "acting":
		return "Acting"
	case "post_action":
		return "Post-action check"
	case "paused":
		return "Paused"
	case "completed":
		return "Completed"
	case "concluded":
		return "Concluded"
	case "failed":
		return "Failed"
	case "cancelled":
		return "Cancelled"
	case "outcome_unknown":
		return "Outcome unknown"
	case "discovering":
		return "Discovering"
	case "":
		return "Unknown"
	default:
		return sentenceCase(strings.ReplaceAll(string(phase), "_", " "))
	}
}

func sentenceCase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func displayPlatform(goos string) string {
	switch goos {
	case "darwin", "macos":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	default:
		return goos
	}
}

type brokerProbe struct {
	Platform      string `json:"platform"`
	Architecture  string `json:"architecture"`
	Session       string `json:"session"`
	ScreenCapture struct {
		State   string `json:"state"`
		Backend string `json:"backend"`
	} `json:"screen_capture"`
	Accessibility struct {
		State   string `json:"state"`
		Backend string `json:"backend"`
	} `json:"accessibility"`
}

func doctorPresentation(d Diagnostic) *Presentation {
	var probe brokerProbe
	hasProbe := len(d.Broker) > 0 && json.Unmarshal(d.Broker, &probe) == nil

	var permItems []PresentationCheckItem
	var remediation []string
	blockedCount := 0
	missingBinaries := 0

	if hasProbe {
		if probe.ScreenCapture.State != "" {
			st := probe.ScreenCapture.State
			switch st {
			case "granted", "available":
				permItems = append(permItems, PresentationCheckItem{
					Label:    "Screen Recording",
					Status:   sentenceCase(st),
					Severity: SeverityOK,
					Detail:   "Window capture is available for native runs.",
				})
			default:
				blockedCount++
				rem := "Enable JarvisWorkbench.app in System Settings -> Privacy & Security -> Screen Recording."
				if d.Platform != "darwin" {
					rem = "Verify desktop display capture is available in this session."
				}
				permItems = append(permItems, PresentationCheckItem{
					Label:       "Screen Recording",
					Status:      "Blocked",
					Severity:    SeverityError,
					Detail:      "Enable JarvisWorkbench.app in System Settings.",
					Remediation: rem,
				})
				remediation = append(remediation, rem)
			}
		}
		if probe.Accessibility.State != "" {
			st := probe.Accessibility.State
			switch st {
			case "granted", "enabled":
				permItems = append(permItems, PresentationCheckItem{
					Label:    "Accessibility",
					Status:   sentenceCase(st),
					Severity: SeverityOK,
					Detail:   "Accessibility tree inspection is authorized.",
				})
			default:
				blockedCount++
				rem := "Enable accessibility control for JarvisWorkbench.app in System Settings -> Privacy & Security -> Accessibility."
				if d.Platform != "darwin" {
					rem = "Enable AT-SPI accessibility in the active desktop session."
				}
				permItems = append(permItems, PresentationCheckItem{
					Label:       "Accessibility",
					Status:      "Blocked",
					Severity:    SeverityError,
					Detail:      "Enable accessibility control for this app bundle.",
					Remediation: rem,
				})
				remediation = append(remediation, rem)
			}
		}
	}

	var envRows []PresentationTableRow
	for _, spec := range []struct {
		key   string
		label string
	}{
		{"broker", "Broker binary"},
		{"bank", "Bank binary"},
		{"verifier", "Verifier binary"},
	} {
		if d.Binaries[spec.key] {
			envRows = append(envRows, PresentationTableRow{
				Cells:    []string{spec.label},
				Badge:    "Ready",
				Severity: SeverityOK,
			})
		} else {
			missingBinaries++
			envRows = append(envRows, PresentationTableRow{
				Cells:    []string{spec.label},
				Badge:    "Missing",
				Severity: SeverityError,
			})
		}
	}

	switch {
	case d.Gusset == "ok":
		envRows = append(envRows, PresentationTableRow{Cells: []string{"Policy engine"}, Badge: "Ready", Severity: SeverityOK})
	case d.Gusset == "not_linked" || d.Gusset == "":
		envRows = append(envRows, PresentationTableRow{Cells: []string{"Policy engine"}, Badge: "Not Linked", Severity: SeverityInfo})
	default:
		envRows = append(envRows, PresentationTableRow{Cells: []string{"Policy engine"}, Badge: "Error", Severity: SeverityError})
	}

	if d.GeminiConfigured {
		envRows = append(envRows, PresentationTableRow{Cells: []string{"Gemini credential"}, Badge: "Configured", Severity: SeverityOK})
	} else {
		envRows = append(envRows, PresentationTableRow{Cells: []string{"Gemini credential"}, Badge: "Not Configured", Severity: SeverityInfo})
	}

	qualBadge, qualSev := "Not Tested", SeverityInfo
	if d.Qualification == "passed" || d.Qualification == "qualified" {
		qualBadge, qualSev = "Qualified", SeverityOK
	} else if d.Qualification != "" && d.Qualification != "not_tested" {
		qualBadge, qualSev = sentenceCase(strings.ReplaceAll(d.Qualification, "_", " ")), SeverityWarning
	}
	envRows = append(envRows, PresentationTableRow{Cells: []string{"Qualification"}, Badge: qualBadge, Severity: qualSev})

	severity := SeverityOK
	title := "Environment ready for native runs"
	summary := fmt.Sprintf("%s %s · all checked components ready", displayPlatform(d.Platform), d.Architecture)

	if blockedCount > 0 {
		severity = SeverityError
		title = "Permissions required before native runs"
		noun := "permission needs"
		if blockedCount > 1 {
			noun = "permissions need"
		}
		summary = fmt.Sprintf("%s %s · %d %s attention", displayPlatform(d.Platform), d.Architecture, blockedCount, noun)
	} else if d.Error != "" {
		severity = SeverityError
		title = "Diagnostics reported a broker error"
		summary = fmt.Sprintf("%s %s · %s", displayPlatform(d.Platform), d.Architecture, d.Error)
		remediation = append(remediation, "Build the native broker binary and verify local desktop permissions, then run doctor again.")
	} else if missingBinaries > 0 {
		severity = SeverityWarning
		title = "Required local binaries are missing"
		summary = fmt.Sprintf("%s %s · %d missing binary(s)", displayPlatform(d.Platform), d.Architecture, missingBinaries)
		remediation = append(remediation, "Build the broker, bank, and verifier binaries into build/ before starting a native run.")
	}

	var sections []PresentationSection
	if len(permItems) > 0 {
		sections = append(sections, PresentationSection{
			Kind:  "checklist",
			Title: "OS Permissions",
			Items: permItems,
		})
	}
	if d.Error != "" {
		sections = append(sections, PresentationSection{
			Kind:     "callout",
			Title:    "Broker probe error",
			Severity: SeverityError,
			Body:     d.Error,
		})
	}
	sections = append(sections, PresentationSection{
		Kind:  "table",
		Title: "Environment & Binaries",
		Rows:  envRows,
	})

	return &Presentation{
		Title:       title,
		Severity:    severity,
		Summary:     summary,
		Sections:    sections,
		Remediation: remediation,
	}
}

func catalogHistoryPresentation(id string, history []promotion) *Presentation {
	if len(history) == 0 {
		return &Presentation{
			Title:    "No promotions recorded",
			Severity: SeverityInfo,
			Summary:  fmt.Sprintf("Capability %s has no recorded promotion history yet.", id),
			Metadata: []PresentationKV{
				{Label: "Capability ID", Value: id},
				{Label: "Promotions", Value: "0"},
			},
		}
	}
	rows := make([]PresentationTableRow, 0, min(len(history), maxPresentationRows))
	for i := len(history) - 1; i >= 0 && len(rows) < maxPresentationRows; i-- {
		p := history[i]
		actor := p.PromotedBy
		if actor == "" {
			actor = "Operator"
		} else {
			actor = sentenceCase(actor)
		}
		shortHash := p.SHA256
		if len(shortHash) > 12 {
			shortHash = shortHash[:12]
		}
		rows = append(rows, PresentationTableRow{
			Cells:    []string{p.Revision, p.PromotedAt, actor, shortHash},
			Severity: SeverityOK,
		})
	}
	sections := []PresentationSection{{
		Kind:    "table",
		Title:   "Recorded Promotions",
		Columns: []string{"Revision", "Promoted At", "Actor", "SHA-256"},
		Rows:    rows,
	}}
	if len(history) > maxPresentationRows {
		sections = append(sections, PresentationSection{
			Kind:     "callout",
			Title:    "List truncated",
			Severity: SeverityInfo,
			Body:     fmt.Sprintf("Showing latest %d of %d promotions. Switch to Raw JSON for the full record.", maxPresentationRows, len(history)),
		})
	}
	latest := history[len(history)-1]
	return &Presentation{
		Title:    fmt.Sprintf("Promotion history · %s", id),
		Severity: SeverityOK,
		Summary:  fmt.Sprintf("%d recorded promotion(s) · latest revision %s", len(history), latest.Revision),
		Metadata: []PresentationKV{
			{Label: "Capability ID", Value: id},
			{Label: "Latest revision", Value: latest.Revision},
			{Label: "Total promotions", Value: fmt.Sprintf("%d", len(history))},
		},
		Sections: sections,
	}
}

func discoveryPresentation(v RunView) *Presentation {
	phaseLabel := displayPhase(v.State.Phase)
	severity := SeverityInfo
	title := fmt.Sprintf("Discovery · %s", phaseLabel)
	summary := fmt.Sprintf("Run %s · %d recorded event(s)", shortID(v.RunID), v.TotalRecords)
	var remediation []string

	switch {
	case v.Error != "":
		severity = SeverityError
		title = "Discovery finished with error"
		summary = v.Error
		remediation = append(remediation, "Inspect the live discovery session or check permissions and credentials before retrying.")
	case v.Finished && (v.State.Phase == workflow.Completed || v.State.Phase == workflow.Concluded):
		severity = SeverityOK
		title = "Discovery completed"
		if v.Capability.ID != "" {
			summary = fmt.Sprintf("Published %s revision %s for review.", v.Capability.ID, v.Capability.Revision)
		}
	case v.Finished:
		severity = SeverityWarning
		title = fmt.Sprintf("Discovery ended · %s", phaseLabel)
	case v.State.Phase == workflow.AwaitingApproval:
		severity = SeverityWarning
		title = "Discovery awaiting approval"
		remediation = append(remediation, "Open Inspect live discovery session to review and approve or deny the pending action.")
	case v.State.Phase == workflow.Paused:
		severity = SeverityWarning
		title = "Discovery paused"
	}

	meta := []PresentationKV{
		{Label: "Run ID", Value: v.RunID},
		{Label: "Phase", Value: phaseLabel},
		{Label: "Epoch", Value: fmt.Sprintf("%d", v.State.Epoch)},
		{Label: "Records", Value: fmt.Sprintf("%d", v.TotalRecords)},
	}
	if v.State.SessionID != "" {
		meta = append(meta, PresentationKV{Label: "Session", Value: v.State.SessionID})
	}
	if v.Capability.ID != "" {
		meta = append(meta, PresentationKV{Label: "Capability", Value: fmt.Sprintf("%s / %s", v.Capability.ID, v.Capability.Revision)})
	}

	var sections []PresentationSection
	if v.Error != "" {
		sections = append(sections, PresentationSection{
			Kind:     "callout",
			Title:    "Error",
			Severity: SeverityError,
			Body:     v.Error,
		})
	}
	if v.State.Reason != "" {
		sections = append(sections, PresentationSection{
			Kind:     "callout",
			Title:    "Coordinator note",
			Severity: SeverityInfo,
			Body:     v.State.Reason,
		})
	}

	return &Presentation{
		Title:       title,
		Severity:    severity,
		Summary:     summary,
		Metadata:    meta,
		Sections:    sections,
		Remediation: remediation,
	}
}

func evidencePresentation(r evidence.Report) *Presentation {
	severity := SeverityInfo
	title := fmt.Sprintf("Evidence verdict: %s", sentenceCase(r.Verdict))
	switch r.Verdict {
	case "passed":
		severity = SeverityOK
		title = "Evidence verification passed"
	case "failed":
		severity = SeverityError
		title = "Evidence verification failed"
	case "incomplete":
		severity = SeverityWarning
		title = "Evidence verification incomplete"
	}

	passedCount := 0
	for _, c := range r.Criteria {
		if c.Verdict == "passed" {
			passedCount++
		}
	}
	summary := fmt.Sprintf("%d of %d criteria passed · %d issue(s)", passedCount, len(r.Criteria), len(r.Issues))

	meta := []PresentationKV{
		{Label: "Run ID", Value: r.RunID},
		{Label: "Verdict", Value: sentenceCase(r.Verdict), Badge: sentenceCase(r.Verdict), Severity: severity},
		{Label: "Contract SHA-256", Value: shortID(r.ContractSHA256)},
		{Label: "Bundle SHA-256", Value: shortID(r.BundleSHA256)},
	}

	var sections []PresentationSection
	if len(r.Criteria) > 0 {
		rows := make([]PresentationTableRow, 0, min(len(r.Criteria), maxPresentationRows))
		for i, c := range r.Criteria {
			if i >= maxPresentationRows {
				break
			}
			req := "Optional"
			if c.Required {
				req = "Required"
			}
			sev := SeverityInfo
			switch c.Verdict {
			case "passed":
				sev = SeverityOK
			case "failed":
				sev = SeverityError
			case "incomplete":
				sev = SeverityWarning
			}
			rows = append(rows, PresentationTableRow{
				Cells:    []string{c.ID, req, c.Reason},
				Badge:    sentenceCase(c.Verdict),
				Severity: sev,
			})
		}
		sections = append(sections, PresentationSection{
			Kind:    "table",
			Title:   "Acceptance Criteria",
			Columns: []string{"Criterion", "Requirement", "Details", "Verdict"},
			Rows:    rows,
		})
	}

	if len(r.Issues) > 0 {
		items := make([]PresentationCheckItem, 0, min(len(r.Issues), maxPresentationRows))
		for i, issue := range r.Issues {
			if i >= maxPresentationRows {
				break
			}
			sev := SeverityWarning
			if issue.Verdict == "failed" {
				sev = SeverityError
			}
			items = append(items, PresentationCheckItem{
				Label:    issue.Code,
				Status:   sentenceCase(issue.Verdict),
				Severity: sev,
			})
		}
		sections = append(sections, PresentationSection{
			Kind:  "checklist",
			Title: "Verification Issues",
			Items: items,
		})
	}

	var remediation []string
	if r.Verdict != "passed" {
		remediation = append(remediation, "Review failed or incomplete criteria and export the evidence bundle for audit inspection.")
	}

	return &Presentation{
		Title:       title,
		Severity:    severity,
		Summary:     summary,
		Metadata:    meta,
		Sections:    sections,
		Remediation: remediation,
	}
}

func traceLoadPresentation(path string, raw []byte) *Presentation {
	var journal offline.Journal
	if err := json.Unmarshal(raw, &journal); err == nil && (journal.State.Phase != "" || journal.Initial.Phase != "" || len(journal.Events) > 0) {
		phaseLabel := displayPhase(journal.State.Phase)
		severity := SeverityOK
		if journal.Error != "" || journal.State.Phase == workflow.Failed {
			severity = SeverityError
		} else if journal.State.Phase == workflow.Paused || journal.State.Phase == workflow.Unknown {
			severity = SeverityWarning
		}
		meta := []PresentationKV{
			{Label: "Trace file", Value: path},
			{Label: "Initial phase", Value: displayPhase(journal.Initial.Phase)},
			{Label: "Final phase", Value: phaseLabel},
			{Label: "Recorded events", Value: fmt.Sprintf("%d", len(journal.Events))},
		}
		if journal.State.RunID != "" {
			meta = append(meta, PresentationKV{Label: "Run ID", Value: journal.State.RunID})
		}
		var sections []PresentationSection
		if journal.Error != "" {
			sections = append(sections, PresentationSection{
				Kind:     "callout",
				Title:    "Recorded error",
				Severity: SeverityError,
				Body:     journal.Error,
			})
		}
		if len(journal.State.Outputs) > 0 {
			sections = append(sections, outputsTableSection("Recorded Outputs", journal.State.Outputs))
		}
		return &Presentation{
			Title:    "Offline trace loaded",
			Severity: severity,
			Summary:  fmt.Sprintf("%d event(s) · final phase %s", len(journal.Events), phaseLabel),
			Metadata: meta,
			Sections: sections,
		}
	}
	return &Presentation{
		Title:    "Offline trace loaded",
		Severity: SeverityInfo,
		Summary:  fmt.Sprintf("Loaded JSON document (%d bytes) from %s", len(raw), path),
		Metadata: []PresentationKV{
			{Label: "Trace file", Value: path},
			{Label: "Size", Value: fmt.Sprintf("%d bytes", len(raw))},
		},
	}
}

func attachTracePresentation(raw []byte, p *Presentation) json.RawMessage {
	if p == nil {
		return json.RawMessage(raw)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return json.RawMessage(raw)
	}
	if _, exists := obj["presentation"]; exists {
		return json.RawMessage(raw)
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return json.RawMessage(raw)
	}
	obj["presentation"] = encoded
	out, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(raw)
	}
	return json.RawMessage(out)
}

func traceReplayPresentation(path string, state workflow.State) *Presentation {
	phaseLabel := displayPhase(state.Phase)
	severity := SeverityOK
	title := "Deterministic replay matched"
	if state.Phase == workflow.Failed {
		severity = SeverityError
		title = "Deterministic replay ended in failure"
	} else if state.Phase == workflow.Paused || state.Phase == workflow.Unknown {
		severity = SeverityWarning
		title = fmt.Sprintf("Deterministic replay · %s", phaseLabel)
	}
	meta := []PresentationKV{
		{Label: "Trace file", Value: path},
		{Label: "Final phase", Value: phaseLabel, Badge: phaseLabel, Severity: severity},
		{Label: "Epoch", Value: fmt.Sprintf("%d", state.Epoch)},
		{Label: "Sequence", Value: fmt.Sprintf("%d", state.Sequence)},
		{Label: "Step", Value: fmt.Sprintf("%d", state.StepIndex)},
	}
	if state.RunID != "" {
		meta = append(meta, PresentationKV{Label: "Run ID", Value: state.RunID})
	}
	var sections []PresentationSection
	if len(state.Outputs) > 0 {
		sections = append(sections, outputsTableSection("Reconstructed Outputs", state.Outputs))
	}
	if state.Reason != "" {
		sections = append(sections, PresentationSection{
			Kind:     "callout",
			Title:    "State reason",
			Severity: SeverityInfo,
			Body:     state.Reason,
		})
	}
	return &Presentation{
		Title:    title,
		Severity: severity,
		Summary:  fmt.Sprintf("Reconstructed terminal state matched recorded journal (%s).", phaseLabel),
		Metadata: meta,
		Sections: sections,
	}
}

func outputsTableSection(title string, outputs map[string]workflow.Value) PresentationSection {
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([]PresentationTableRow, 0, min(len(keys), maxPresentationRows))
	for i, k := range keys {
		if i >= maxPresentationRows {
			break
		}
		v := outputs[k]
		formatted := formatWorkflowValue(v)
		rows = append(rows, PresentationTableRow{
			Cells: []string{k, v.Type, formatted},
		})
	}
	return PresentationSection{
		Kind:    "table",
		Title:   title,
		Columns: []string{"Output", "Type", "Value"},
		Rows:    rows,
	}
}

func formatWorkflowValue(v workflow.Value) string {
	switch v.Type {
	case "string":
		return v.Text
	case "boolean":
		if v.Boolean {
			return "true"
		}
		return "false"
	case "integer":
		return fmt.Sprintf("%d", v.Integer)
	case "money":
		if v.Currency != "" {
			return fmt.Sprintf("%d %s (minor units)", v.Integer, v.Currency)
		}
		return fmt.Sprintf("%d", v.Integer)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return v.Type
		}
		return string(b)
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
