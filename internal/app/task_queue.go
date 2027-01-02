package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	// MaxQueueItems caps the number of tasks in a single jarvis.queue.start batch.
	MaxQueueItems = 20

	// maxRetainedQueues retains completed batch records separately from the
	// 16-entry single-task ring buffer in task_jobs.go so multi-item batches
	// remain inspectable after completion.
	maxRetainedQueues = 32
)

// QueueItemRequest describes one task entry in a structured jarvis.queue.start batch.
type QueueItemRequest struct {
	Task           string                    `json:"task,omitempty"`
	Inputs         map[string]workflow.Value `json:"inputs,omitempty"`
	ContractPath   string                    `json:"contract_path,omitempty"`
	CapabilityID   string                    `json:"capability_id,omitempty"`
	CapabilityPath string                    `json:"capability_path,omitempty"`
	AllowDiscovery bool                      `json:"allow_discovery,omitempty"`
	Tier           string                    `json:"tier,omitempty"`
	TimeoutMS      int64                     `json:"timeout_ms,omitempty"`
}

// QueueStartRequest starts a sequential multi-task batch via jarvis.queue.start.
// Callers supply either Checklist (a raw Markdown/CJK checklist string) or Items
// (a structured array of up to 20 entries), never both.
type QueueStartRequest struct {
	Tenant            string                    `json:"tenant"`
	Checklist         string                    `json:"checklist,omitempty"`
	Items             []QueueItemRequest        `json:"items,omitempty"`
	ContinueOnError   bool                      `json:"continue_on_error,omitempty"`
	Inputs            map[string]workflow.Value `json:"inputs,omitempty"`
	ContractPath      string                    `json:"contract_path,omitempty"`
	CapabilityID      string                    `json:"capability_id,omitempty"`
	CapabilityPath    string                    `json:"capability_path,omitempty"`
	AllowDiscovery    bool                      `json:"allow_discovery,omitempty"`
	Tier              string                    `json:"tier,omitempty"`
	PID               uint32                    `json:"pid,omitempty"`
	Fault             string                    `json:"fault,omitempty"`
	Variant           string                    `json:"variant,omitempty"`
	Assisted          bool                      `json:"assisted,omitempty"`
	Unattended        bool                      `json:"unattended,omitempty"`
	Provider          string                    `json:"provider,omitempty"`
	Model             string                    `json:"model,omitempty"`
	BaseURL           string                    `json:"base_url,omitempty"`
	Fixture           string                    `json:"fixture,omitempty"`
	SemanticThreshold float64                   `json:"semantic_threshold,omitempty"`
	Mode              computer.SessionMode      `json:"mode,omitempty"`
	TimeoutMS         int64                     `json:"timeout_ms,omitempty"`
	operator          string
}

// QueueItemView reports the state of one item inside a batch queue.
type QueueItemView struct {
	Index      int            `json:"index"`
	TaskID     string         `json:"task_id"`
	Task       string         `json:"task"`
	Status     string         `json:"status"`
	RunID      string         `json:"run_id,omitempty"`
	Result     *TaskRunResult `json:"result,omitempty"`
	Error      string         `json:"error,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
}

// QueueBatchReport is the structured completion report for a finished queue,
// modeled on freefall/src/freefall/tasks/queue.py.
type QueueBatchReport struct {
	QueueID    string `json:"queue_id"`
	Status     string `json:"status"`
	Total      int    `json:"total"`
	Succeeded  int    `json:"succeeded"`
	Failed     int    `json:"failed"`
	Cancelled  int    `json:"cancelled"`
	DurationMS int64  `json:"duration_ms"`
	Summary    string `json:"summary"`
	StoppedAt  int    `json:"stopped_at,omitempty"`
}

// QueueView is the snapshot returned by jarvis.queue.start, jarvis.queue.get,
// and jarvis.queue.cancel.
type QueueView struct {
	QueueID         string            `json:"queue_id"`
	Status          string            `json:"status"`
	ContinueOnError bool              `json:"continue_on_error,omitempty"`
	Total           int               `json:"total"`
	Completed       int               `json:"completed"`
	Succeeded       int               `json:"succeeded"`
	Failed          int               `json:"failed"`
	Cancelled       int               `json:"cancelled"`
	Queued          int               `json:"queued"`
	Running         int               `json:"running"`
	CurrentIndex    int               `json:"current_index,omitempty"`
	TaskIDs         []string          `json:"task_ids"`
	Items           []QueueItemView   `json:"items"`
	Report          *QueueBatchReport `json:"report,omitempty"`
	Summary         string            `json:"summary,omitempty"`
	Error           string            `json:"error,omitempty"`
}

type queueIDRequest struct {
	QueueID string `json:"queue_id"`
}

// TaskListRequest filters tasks returned by jarvis.task.list.
type TaskListRequest struct {
	Status  string `json:"status,omitempty"`
	QueueID string `json:"queue_id,omitempty"`
}

// TaskListItem is one task entry in jarvis.task.list (either a single-task run
// or a child task belonging to a queue).
type TaskListItem struct {
	TaskID  string         `json:"task_id"`
	QueueID string         `json:"queue_id,omitempty"`
	Index   int            `json:"index,omitempty"`
	Task    string         `json:"task,omitempty"`
	Status  string         `json:"status"`
	RunID   string         `json:"run_id,omitempty"`
	Result  *TaskRunResult `json:"result,omitempty"`
	Error   string         `json:"error,omitempty"`
}

// TaskListView is the response of jarvis.task.list.
type TaskListView struct {
	Tasks   []TaskListItem `json:"tasks"`
	Active  int            `json:"active"`
	Queued  int            `json:"queued"`
	Done    int            `json:"done"`
	Stopped int            `json:"stopped"`
}

type queueJob struct {
	view       QueueView
	cancel     context.CancelFunc
	itemCancel map[string]context.CancelFunc
}

type queueRegistry struct {
	jobs  map[string]*queueJob
	order []string
}

var (
	// Markdown checkboxes with optional list prefix: "- [ ]", "* [x]", "1. [ ]", "[ ]".
	reCheckboxLine = regexp.MustCompile(`^(?:(?:[-*+•·・]|\d+[.)、．]|[（(]\d+[）)]|[一二三四五六七八九十百]+[、.．])\s+)?\[([ xX])\]\s*(.*)$`)
	// Unicode ballot / check boxes.
	reUnicodeChecked   = regexp.MustCompile(`^(?:[-*+•·・]\s+)?[☑✅✓✔]\s*(.*)$`)
	reUnicodeUnchecked = regexp.MustCompile(`^(?:[-*+•·・]\s+)?☐\s*(.*)$`)
	// Numbered list markers: "1. ", "1) ", "1、", "1．", "(1) ", "（1）", "一、", "① ".
	reNumberedLine = regexp.MustCompile(`^(?:\d+[.)、．]|[（(]\d+[）)]|[一二三四五六七八九十百]+[、．]|[①②③④⑤⑥⑦⑧⑨⑩⑪⑫⑬⑭⑮⑯⑰⑱⑲⑳])\s*(.*)$`)
	// Bulleted list markers: "- ", "* ", "+ ", "•", "·", "・".
	reBulletLine = regexp.MustCompile(`^(?:[-*+]\s+|[•·・]\s*)(.*)$`)
)

// ParseChecklist parses a raw Markdown or CJK checklist string into ordered
// task descriptions (1..MaxQueueItems). Already-checked items are skipped;
// an all-checked list is rejected cleanly. Indented continuation/subtask lines
// are folded into their parent item.
func ParseChecklist(raw string) ([]string, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var items []string
	var itemIndents []int
	sawChecked := 0
	skippingChecked := false
	checkedIndent := 0

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := leadingIndent(line)
		trimmed := strings.TrimSpace(line)

		// If we are inside an already-checked parent item, skip deeper indented lines.
		if skippingChecked && indent > checkedIndent {
			continue
		}
		skippingChecked = false

		// Check whether this line is a checked checkbox.
		if m := reCheckboxLine.FindStringSubmatch(trimmed); m != nil {
			checked := m[1] == "x" || m[1] == "X"
			body := strings.TrimSpace(m[2])
			if checked {
				sawChecked++
				skippingChecked = true
				checkedIndent = indent
				continue
			}
			// Indented unchecked subtask under an existing parent item folds into the parent.
			if len(items) > 0 && indent > itemIndents[len(itemIndents)-1] {
				if body != "" {
					items[len(items)-1] += "\n" + strings.Repeat(" ", indent) + "- " + body
				}
				continue
			}
			if body == "" {
				return nil, errors.New("checklist contains an empty task item")
			}
			items = append(items, body)
			itemIndents = append(itemIndents, indent)
			continue
		}
		if m := reUnicodeChecked.FindStringSubmatch(trimmed); m != nil {
			sawChecked++
			skippingChecked = true
			checkedIndent = indent
			continue
		}
		if m := reUnicodeUnchecked.FindStringSubmatch(trimmed); m != nil {
			body := strings.TrimSpace(m[1])
			if len(items) > 0 && indent > itemIndents[len(itemIndents)-1] {
				if body != "" {
					items[len(items)-1] += "\n" + strings.Repeat(" ", indent) + "- " + body
				}
				continue
			}
			if body == "" {
				return nil, errors.New("checklist contains an empty task item")
			}
			items = append(items, body)
			itemIndents = append(itemIndents, indent)
			continue
		}

		// Indented continuation or subtask under the current item.
		if len(items) > 0 && indent > itemIndents[len(itemIndents)-1] {
			items[len(items)-1] += "\n" + strings.Repeat(" ", indent) + trimmed
			continue
		}

		if m := reNumberedLine.FindStringSubmatch(trimmed); m != nil {
			body := strings.TrimSpace(m[1])
			if body == "" {
				return nil, errors.New("checklist contains an empty numbered item")
			}
			items = append(items, body)
			itemIndents = append(itemIndents, indent)
			continue
		}
		if m := reBulletLine.FindStringSubmatch(trimmed); m != nil {
			body := strings.TrimSpace(m[1])
			if body == "" {
				return nil, errors.New("checklist contains an empty bullet item")
			}
			items = append(items, body)
			itemIndents = append(itemIndents, indent)
			continue
		}

		// Non-list line: fold into previous item if indented or if no list markers
		// have been seen yet and this is a plain-text line, treat as a task line.
		if len(items) > 0 && indent > 0 {
			items[len(items)-1] += "\n" + trimmed
			continue
		}
		items = append(items, trimmed)
		itemIndents = append(itemIndents, indent)
	}

	if len(items) == 0 {
		if sawChecked > 0 {
			return nil, errors.New("all checklist items are already checked")
		}
		return nil, errors.New("checklist contains no tasks")
	}
	if len(items) > MaxQueueItems {
		return nil, fmt.Errorf("checklist contains %d tasks, max %d", len(items), MaxQueueItems)
	}
	for i, item := range items {
		if len(item) > 8192 {
			return nil, fmt.Errorf("checklist item %d exceeds 8192 bytes", i+1)
		}
	}
	return items, nil
}

func leadingIndent(s string) int {
	n := 0
	for _, r := range s {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 2
		default:
			if unicode.IsSpace(r) {
				n++
				continue
			}
			return n
		}
	}
	return n
}

func (a *App) buildQueueTaskRequests(req QueueStartRequest) ([]TaskRunRequest, error) {
	hasChecklist := strings.TrimSpace(req.Checklist) != ""
	hasItems := len(req.Items) > 0
	switch {
	case hasChecklist && hasItems:
		return nil, errors.New("specify either checklist or items, not both")
	case !hasChecklist && !hasItems:
		return nil, errors.New("specify either checklist or items")
	}

	var rawItems []QueueItemRequest
	if hasChecklist {
		parsed, err := ParseChecklist(req.Checklist)
		if err != nil {
			return nil, err
		}
		rawItems = make([]QueueItemRequest, len(parsed))
		for i, text := range parsed {
			rawItems[i] = QueueItemRequest{Task: text}
		}
	} else {
		if len(req.Items) > MaxQueueItems {
			return nil, fmt.Errorf("queue contains %d items, max %d", len(req.Items), MaxQueueItems)
		}
		rawItems = req.Items
	}

	out := make([]TaskRunRequest, len(rawItems))
	for i, item := range rawItems {
		mergedInputs := mergeWorkflowInputs(req.Inputs, item.Inputs)
		contractPath := req.ContractPath
		if strings.TrimSpace(item.ContractPath) != "" {
			contractPath = item.ContractPath
		}
		capID := req.CapabilityID
		if strings.TrimSpace(item.CapabilityID) != "" {
			capID = item.CapabilityID
		}
		capPath := req.CapabilityPath
		if strings.TrimSpace(item.CapabilityPath) != "" {
			capPath = item.CapabilityPath
		}
		tier := req.Tier
		if strings.TrimSpace(item.Tier) != "" {
			tier = item.Tier
		}
		timeoutMS := req.TimeoutMS
		if item.TimeoutMS > 0 {
			timeoutMS = item.TimeoutMS
		}
		allowDiscovery := req.AllowDiscovery || item.AllowDiscovery

		taskReq := TaskRunRequest{
			Tenant:            req.Tenant,
			Task:              item.Task,
			Inputs:            mergedInputs,
			ContractPath:      contractPath,
			CapabilityID:      capID,
			CapabilityPath:    capPath,
			AllowDiscovery:    allowDiscovery,
			Tier:              tier,
			PID:               req.PID,
			Fault:             req.Fault,
			Variant:           req.Variant,
			Assisted:          req.Assisted,
			Unattended:        req.Unattended,
			Provider:          req.Provider,
			Model:             req.Model,
			BaseURL:           req.BaseURL,
			Fixture:           req.Fixture,
			SemanticThreshold: req.SemanticThreshold,
			TimeoutMS:         timeoutMS,
			Mode:              req.Mode,
			operator:          req.operator,
		}
		if a.actsForAgent(req.operator) {
			if strings.TrimSpace(item.ContractPath) != "" {
				if err := a.agentPath(item.ContractPath); err != nil {
					return nil, fmt.Errorf("items[%d].contract_path: %w", i, err)
				}
			}
			if strings.TrimSpace(item.CapabilityPath) != "" {
				if err := a.agentPath(item.CapabilityPath); err != nil {
					return nil, fmt.Errorf("items[%d].capability_path: %w", i, err)
				}
			}
		}
		if _, err := a.admitTask(taskReq); err != nil {
			return nil, fmt.Errorf("items[%d]: %w", i, err)
		}
		out[i] = taskReq
	}
	return out, nil
}

func mergeWorkflowInputs(base, override map[string]workflow.Value) map[string]workflow.Value {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]workflow.Value, len(base)+len(override))
	maps.Copy(merged, base)
	maps.Copy(merged, override)
	return merged
}

func (a *App) activeDesktopOwner() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active
}

// StartQueue validates a batch of tasks and executes them sequentially in the
// background through the existing task router. It enforces mutual exclusion
// against jarvis.task.run, other queues, and active desktop runs/sessions.
func (a *App) StartQueue(req QueueStartRequest) (QueueView, error) {
	itemReqs, err := a.buildQueueTaskRequests(req)
	if err != nil {
		return QueueView{}, err
	}
	if owner := a.activeDesktopOwner(); owner != "" {
		return QueueView{}, errors.New("desktop is busy with active run or session " + owner)
	}
	queueID, err := identifier()
	if err != nil {
		return QueueView{}, err
	}
	taskIDs := make([]string, len(itemReqs))
	items := make([]QueueItemView, len(itemReqs))
	for i, tr := range itemReqs {
		tid, err := identifier()
		if err != nil {
			return QueueView{}, err
		}
		taskIDs[i] = tid
		items[i] = QueueItemView{
			Index:  i + 1,
			TaskID: tid,
			Task:   tr.Task,
			Status: "queued",
		}
	}

	r := &a.tasks
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := a.ctx.Err(); err != nil {
		return QueueView{}, err
	}
	if err := a.checkTaskLaneFreeLocked(); err != nil {
		return QueueView{}, err
	}

	q := &a.queues
	for len(q.order) >= maxRetainedQueues {
		evictIdx := -1
		for i, qid := range q.order {
			if existing := q.jobs[qid]; existing == nil || existing.view.Status != "running" {
				evictIdx = i
				break
			}
		}
		if evictIdx < 0 {
			break
		}
		delete(q.jobs, q.order[evictIdx])
		q.order = slices.Delete(q.order, evictIdx, evictIdx+1)
	}
	if q.jobs == nil {
		q.jobs = map[string]*queueJob{}
	}

	ctx, cancel := context.WithCancel(a.ctx)
	job := &queueJob{
		view: QueueView{
			QueueID:         queueID,
			Status:          "running",
			ContinueOnError: req.ContinueOnError,
			Total:           len(items),
			Queued:          len(items),
			TaskIDs:         taskIDs,
			Items:           items,
		},
		cancel:     cancel,
		itemCancel: map[string]context.CancelFunc{},
	}
	q.jobs[queueID] = job
	q.order = append(q.order, queueID)
	started := cloneQueueView(job.view)

	if !a.background.start(func(context.Context) {
		defer cancel()
		a.runQueueWorker(ctx, job, itemReqs, req.ContinueOnError)
	}) {
		cancel()
		delete(q.jobs, queueID)
		q.order = q.order[:len(q.order)-1]
		return QueueView{}, errors.New("the host is closing")
	}
	return started, nil
}

// checkTaskLaneFreeLocked enforces mutual exclusion between single-task runs
// and multi-task queues. Caller must hold a.tasks.mu.
func (a *App) checkTaskLaneFreeLocked() error {
	for _, job := range a.tasks.jobs {
		if job.view.Status == "running" {
			return errors.New("task " + job.view.TaskID + " is still running")
		}
	}
	for _, qjob := range a.queues.jobs {
		if qjob.view.Status == "running" {
			return errors.New("queue " + qjob.view.QueueID + " is still running")
		}
	}
	return nil
}

func (a *App) runQueueWorker(ctx context.Context, job *queueJob, itemReqs []TaskRunRequest, continueOnError bool) {
	batchStart := time.Now()
	stoppedAt := 0

	for i, itemReq := range itemReqs {
		if ctx.Err() != nil {
			a.tasks.mu.Lock()
			markRemainingCancelledLocked(job, i, "queue cancelled")
			if stoppedAt == 0 {
				stoppedAt = i + 1
			}
			a.tasks.mu.Unlock()
			break
		}

		a.tasks.mu.Lock()
		// A queued item may have been individually cancelled via jarvis.task.cancel.
		if job.view.Items[i].Status == "cancelled" {
			recomputeQueueCountsLocked(&job.view)
			a.tasks.mu.Unlock()
			continue
		}
		itemCtx, itemCancel := context.WithCancel(ctx)
		taskID := job.view.Items[i].TaskID
		job.itemCancel[taskID] = itemCancel
		job.view.Items[i].Status = "running"
		job.view.CurrentIndex = i + 1
		recomputeQueueCountsLocked(&job.view)
		a.tasks.mu.Unlock()

		runCtx := context.WithValue(itemCtx, taskRunIDKey{}, func(runID string) {
			a.tasks.mu.Lock()
			job.view.Items[i].RunID = runID
			a.tasks.mu.Unlock()
		})

		itemStart := time.Now()
		result, err := a.runTaskContained(runCtx, itemReq)
		itemDurationMS := max(time.Since(itemStart).Milliseconds(), 0)
		itemCanceled := itemCtx.Err() != nil
		itemCancel()

		a.tasks.mu.Lock()
		delete(job.itemCancel, taskID)
		resCopy := result
		job.view.Items[i].Result = &resCopy
		job.view.Items[i].DurationMS = itemDurationMS
		switch {
		case err == nil:
			job.view.Items[i].Status = "succeeded"
		case ctx.Err() != nil:
			job.view.Items[i].Status = "cancelled"
			job.view.Items[i].Error = err.Error()
			markRemainingCancelledLocked(job, i+1, "queue cancelled")
			if stoppedAt == 0 {
				stoppedAt = i + 1
			}
			recomputeQueueCountsLocked(&job.view)
			a.tasks.mu.Unlock()
			goto finalize
		case itemCanceled:
			job.view.Items[i].Status = "cancelled"
			job.view.Items[i].Error = err.Error()
		default:
			job.view.Items[i].Status = "failed"
			job.view.Items[i].Error = err.Error()
			if !continueOnError {
				markRemainingCancelledLocked(job, i+1, "stopped after earlier item failed")
				stoppedAt = i + 1
				recomputeQueueCountsLocked(&job.view)
				a.tasks.mu.Unlock()
				goto finalize
			}
		}
		recomputeQueueCountsLocked(&job.view)
		a.tasks.mu.Unlock()
	}

finalize:
	durationMS := max(time.Since(batchStart).Milliseconds(), 0)
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	job.view.CurrentIndex = 0
	recomputeQueueCountsLocked(&job.view)
	switch {
	case ctx.Err() != nil && job.view.Failed == 0:
		job.view.Status = "cancelled"
	case job.view.Failed > 0:
		job.view.Status = "failed"
	case job.view.Cancelled > 0 && job.view.Succeeded == 0:
		job.view.Status = "cancelled"
	default:
		job.view.Status = "succeeded"
	}
	summary := formatQueueSummary(job.view, stoppedAt)
	job.view.Summary = summary
	job.view.Report = &QueueBatchReport{
		QueueID:    job.view.QueueID,
		Status:     job.view.Status,
		Total:      job.view.Total,
		Succeeded:  job.view.Succeeded,
		Failed:     job.view.Failed,
		Cancelled:  job.view.Cancelled,
		DurationMS: durationMS,
		Summary:    summary,
		StoppedAt:  stoppedAt,
	}
	if job.view.Status == "failed" {
		for _, it := range job.view.Items {
			if it.Status == "failed" && it.Error != "" {
				job.view.Error = fmt.Sprintf("item %d failed: %s", it.Index, it.Error)
				break
			}
		}
	} else if job.view.Status == "cancelled" {
		job.view.Error = "queue cancelled"
	}
}

func markRemainingCancelledLocked(job *queueJob, from int, reason string) {
	for j := from; j < len(job.view.Items); j++ {
		if job.view.Items[j].Status == "queued" {
			job.view.Items[j].Status = "cancelled"
			if reason != "" {
				job.view.Items[j].Error = reason
			}
		}
	}
}

func recomputeQueueCountsLocked(v *QueueView) {
	v.Succeeded, v.Failed, v.Cancelled, v.Queued, v.Running = 0, 0, 0, 0, 0
	for _, it := range v.Items {
		switch it.Status {
		case "succeeded":
			v.Succeeded++
		case "failed":
			v.Failed++
		case "cancelled":
			v.Cancelled++
		case "running":
			v.Running++
		default:
			v.Queued++
		}
	}
	v.Completed = v.Succeeded + v.Failed + v.Cancelled
}

func formatQueueSummary(v QueueView, stoppedAt int) string {
	parts := []string{fmt.Sprintf("%d/%d tasks succeeded", v.Succeeded, v.Total)}
	if v.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", v.Failed))
	}
	if v.Cancelled > 0 {
		parts = append(parts, fmt.Sprintf("%d cancelled", v.Cancelled))
	}
	summary := strings.Join(parts, ", ")
	if stoppedAt > 0 && stoppedAt <= v.Total {
		summary += fmt.Sprintf(" (stopped at item %d)", stoppedAt)
	}
	return summary
}

func cloneQueueView(v QueueView) QueueView {
	out := v
	out.TaskIDs = append([]string(nil), v.TaskIDs...)
	out.Items = make([]QueueItemView, len(v.Items))
	for i, it := range v.Items {
		if it.Result != nil {
			res := *it.Result
			it.Result = &res
		}
		out.Items[i] = it
	}
	if v.Report != nil {
		rep := *v.Report
		out.Report = &rep
	}
	return out
}

// GetQueue returns the current snapshot of a batch queue.
func (a *App) GetQueue(id string) (QueueView, error) {
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	job := a.queues.jobs[id]
	if job == nil {
		return QueueView{}, errors.New("unknown queue")
	}
	return cloneQueueView(job.view), nil
}

// CancelQueue cancels a running batch queue and any remaining queued items.
func (a *App) CancelQueue(id string) (QueueView, error) {
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	job := a.queues.jobs[id]
	if job == nil {
		return QueueView{}, errors.New("unknown queue")
	}
	if job.view.Status == "running" {
		job.cancel()
		for i := range job.view.Items {
			if job.view.Items[i].Status == "queued" {
				job.view.Items[i].Status = "cancelled"
				job.view.Items[i].Error = "queue cancelled"
			}
		}
		recomputeQueueCountsLocked(&job.view)
	}
	return cloneQueueView(job.view), nil
}

func (a *App) activeQueueCount() int {
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	count := 0
	for _, job := range a.queues.jobs {
		if job.view.Status == "running" {
			count++
		}
	}
	return count
}

// ListTasks returns active, queued, and finished tasks from both single-task
// runs and batch queues, optionally filtered by status or queue_id.
func (a *App) ListTasks(req TaskListRequest) (TaskListView, error) {
	statusFilter := strings.ToLower(strings.TrimSpace(req.Status))
	if statusFilter != "" {
		switch statusFilter {
		case "queued", "running", "succeeded", "failed", "cancelled":
		default:
			return TaskListView{}, fmt.Errorf("unsupported status filter %q (want queued, running, succeeded, failed, or cancelled)", req.Status)
		}
	}
	queueFilter := strings.TrimSpace(req.QueueID)

	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()

	out := TaskListView{Tasks: []TaskListItem{}}
	add := func(item TaskListItem) {
		if statusFilter != "" && item.Status != statusFilter {
			return
		}
		if queueFilter != "" && item.QueueID != queueFilter {
			return
		}
		out.Tasks = append(out.Tasks, item)
		switch item.Status {
		case "running":
			out.Active++
		case "queued":
			out.Queued++
		case "succeeded":
			out.Done++
		case "failed", "cancelled":
			out.Stopped++
		}
	}

	if queueFilter == "" {
		for _, tid := range a.tasks.order {
			job := a.tasks.jobs[tid]
			if job == nil {
				continue
			}
			var res *TaskRunResult
			if job.view.Result != nil {
				cp := *job.view.Result
				res = &cp
			}
			add(TaskListItem{
				TaskID: job.view.TaskID,
				Task:   job.task,
				Status: job.view.Status,
				RunID:  job.view.RunID,
				Result: res,
				Error:  job.view.Error,
			})
		}
	}

	for _, qid := range a.queues.order {
		if queueFilter != "" && qid != queueFilter {
			continue
		}
		qjob := a.queues.jobs[qid]
		if qjob == nil {
			continue
		}
		for _, it := range qjob.view.Items {
			var res *TaskRunResult
			if it.Result != nil {
				cp := *it.Result
				res = &cp
			}
			add(TaskListItem{
				TaskID:  it.TaskID,
				QueueID: qid,
				Index:   it.Index,
				Task:    it.Task,
				Status:  it.Status,
				RunID:   it.RunID,
				Result:  res,
				Error:   it.Error,
			})
		}
	}

	return out, nil
}

func (a *App) getQueueTaskLocked(id string) (TaskView, bool) {
	for _, qjob := range a.queues.jobs {
		for _, it := range qjob.view.Items {
			if it.TaskID == id {
				var res *TaskRunResult
				if it.Result != nil {
					cp := *it.Result
					res = &cp
				}
				return TaskView{
					TaskID: it.TaskID,
					Status: it.Status,
					RunID:  it.RunID,
					Result: res,
					Error:  it.Error,
				}, true
			}
		}
	}
	return TaskView{}, false
}

func (a *App) cancelQueueTaskLocked(id string) (TaskView, bool) {
	for _, qjob := range a.queues.jobs {
		for i := range qjob.view.Items {
			if qjob.view.Items[i].TaskID != id {
				continue
			}
			switch qjob.view.Items[i].Status {
			case "queued":
				qjob.view.Items[i].Status = "cancelled"
				qjob.view.Items[i].Error = "task cancelled"
				recomputeQueueCountsLocked(&qjob.view)
			case "running":
				if cancel := qjob.itemCancel[id]; cancel != nil {
					cancel()
				}
			}
			var res *TaskRunResult
			if qjob.view.Items[i].Result != nil {
				cp := *qjob.view.Items[i].Result
				res = &cp
			}
			return TaskView{
				TaskID: qjob.view.Items[i].TaskID,
				Status: qjob.view.Items[i].Status,
				RunID:  qjob.view.Items[i].RunID,
				Result: res,
				Error:  qjob.view.Items[i].Error,
			}, true
		}
	}
	return TaskView{}, false
}
