package app

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// maxRetainedTasks bounds the finished tasks jarvis.task.get can still report.
const maxRetainedTasks = 16

// TaskView is one task started with jarvis.task.run.
type TaskView struct {
	TaskID string `json:"task_id"`
	// Status is running, succeeded, failed or cancelled.
	Status string `json:"status"`
	// RunID is the run in progress, for jarvis.run.get and jarvis.run.control.
	// It changes when a drifted replay is followed by a discovery.
	RunID  string         `json:"run_id,omitempty"`
	Result *TaskRunResult `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

type taskJob struct {
	view   TaskView
	task   string
	cancel context.CancelFunc
}

// taskRegistry holds the tasks of this process. The host answers every jarvis.*
// op on one lane, in order, so a task that ran inside its request would hold up
// the approval or the cancel it is waiting for.
type taskRegistry struct {
	mu    sync.Mutex
	jobs  map[string]*taskJob
	order []string
}

type taskRunIDKey struct{}

// StartTask validates a task and runs it in the background.
func (a *App) StartTask(req TaskRunRequest) (TaskView, error) {
	if _, err := a.admitTask(req); err != nil {
		return TaskView{}, err
	}
	id, err := identifier()
	if err != nil {
		return TaskView{}, err
	}
	r := &a.tasks
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := a.ctx.Err(); err != nil {
		return TaskView{}, err
	}
	if err := a.checkTaskLaneFreeLocked(); err != nil {
		return TaskView{}, err
	}
	for len(r.order) >= maxRetainedTasks {
		delete(r.jobs, r.order[0])
		r.order = slices.Delete(r.order, 0, 1)
	}
	if r.jobs == nil {
		r.jobs = map[string]*taskJob{}
	}
	ctx, cancel := context.WithCancel(a.ctx)
	job := &taskJob{view: TaskView{TaskID: id, Status: "running"}, task: req.Task, cancel: cancel}
	r.jobs[id] = job
	r.order = append(r.order, id)
	ctx = context.WithValue(ctx, taskRunIDKey{}, func(run string) {
		r.mu.Lock()
		job.view.RunID = run
		r.mu.Unlock()
	})
	started := job.view
	if !a.background.start(func(context.Context) {
		defer cancel()
		result, err := a.runTaskContained(ctx, req)
		r.mu.Lock()
		defer r.mu.Unlock()
		job.view.Result = &result
		switch {
		case err == nil:
			job.view.Status = "succeeded"
		case ctx.Err() != nil:
			job.view.Status, job.view.Error = "cancelled", err.Error()
		default:
			job.view.Status, job.view.Error = "failed", err.Error()
		}
	}) {
		cancel()
		delete(r.jobs, id)
		r.order = r.order[:len(r.order)-1]
		return TaskView{}, errors.New("the host is closing")
	}
	return started, nil
}

// runTaskContained runs a task and turns a panic into its error. A task left
// "running" would refuse every later one, and an uncaught panic would end the
// host with everyone's runs in it.
func (a *App) runTaskContained(ctx context.Context, req TaskRunRequest) (result TaskRunResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.New("the task stopped on an internal error")
		}
	}()
	return a.RunTask(ctx, req)
}

func (r *taskRegistry) get(id string) (TaskView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.jobs[id]
	if job == nil {
		return TaskView{}, errors.New("unknown task")
	}
	return job.view, nil // Result is written once and never changed after
}

func (r *taskRegistry) cancel(id string) (TaskView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.jobs[id]
	if job == nil {
		return TaskView{}, errors.New("unknown task")
	}
	job.cancel()
	return job.view, nil
}

type taskIDRequest struct {
	TaskID string `json:"task_id"`
}

func (r *taskRegistry) activeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, job := range r.jobs {
		if job.view.Status == "running" {
			count++
		}
	}
	return count
}

func (a *App) getTask(id string) (TaskView, error) {
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	if job := a.tasks.jobs[id]; job != nil {
		return job.view, nil // Result is written once and never changed after
	}
	if view, ok := a.getQueueTaskLocked(id); ok {
		return view, nil
	}
	return TaskView{}, errors.New("unknown task")
}

func (a *App) cancelTask(id string) (TaskView, error) {
	a.tasks.mu.Lock()
	defer a.tasks.mu.Unlock()
	if job := a.tasks.jobs[id]; job != nil {
		job.cancel()
		return job.view, nil
	}
	if view, ok := a.cancelQueueTaskLocked(id); ok {
		return view, nil
	}
	return TaskView{}, errors.New("unknown task")
}

func (a *App) configureTaskRouter(register opRegistrar) error {
	return errors.Join(
		register("jarvis.task.run", handler(func(ctx context.Context, p TaskRunRequest) (TaskView, error) {
			// Relative to the product root, as the agent gate checks it.
			if p.Fixture != "" {
				p.Fixture = a.resolve(p.Fixture)
			}
			p.operator = a.requestOperator(ctx)
			return a.StartTask(p)
		})),
		register("jarvis.task.get", handler(func(_ context.Context, p taskIDRequest) (TaskView, error) { return a.getTask(p.TaskID) })),
		register("jarvis.task.cancel", handler(func(_ context.Context, p taskIDRequest) (TaskView, error) { return a.cancelTask(p.TaskID) })),
		register("jarvis.task.list", handler(func(_ context.Context, p TaskListRequest) (TaskListView, error) { return a.ListTasks(p) })),
		register("jarvis.queue.start", handler(func(ctx context.Context, p QueueStartRequest) (QueueView, error) {
			if p.Fixture != "" {
				p.Fixture = a.resolve(p.Fixture)
			}
			p.operator = a.requestOperator(ctx)
			return a.StartQueue(p)
		})),
		register("jarvis.queue.get", handler(func(_ context.Context, p queueIDRequest) (QueueView, error) { return a.GetQueue(p.QueueID) })),
		register("jarvis.queue.cancel", handler(func(_ context.Context, p queueIDRequest) (QueueView, error) { return a.CancelQueue(p.QueueID) })),
	)
}
